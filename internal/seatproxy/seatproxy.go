// Package seatproxy provides a lease-enforcing HTTP reverse proxy fronting
// llama-swap so non-harness callers (OpenCode, OpenWebUI, curl, external
// scripts) cannot reload a model onto cards held by a media or exclusive GPU
// lease.
//
// Read-only routes (/running, /health, /v1/models, /metrics, /ui, /logs) and
// requests targeting models pinned to unleased cards — or models already
// resident and not named in Meta.Clearing — pass straight through. Model-
// loading routes wait (queue, never immediately refuse) until the blocking
// lease releases or the configured wait window expires, returning HTTP 503
// with Retry-After and an OpenAI-shaped JSON error naming the lease holder.
package seatproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/seatinflight"
)

// HeaderLeaseEpoch lets a caller running inside a live GPU lease prove its
// fencing epoch to the proxy without spoofing a stale or foreign lease.
const HeaderLeaseEpoch = "X-Offload-Lease-Epoch"

// DefaultWait bounds how long a model-loading request waits in line behind an
// active GPU lease before the proxy answers 503 Service Unavailable.
const DefaultWait = 120 * time.Second

// maxInspectBytes caps how much of a request body the proxy buffers while
// extracting the "model" field; larger uploads stream directly with an empty
// model name (fail-closed if any lease is active).
const maxInspectBytes = 32 << 20

// Config configures a seat reverse proxy.
type Config struct {
	Upstream  string        // upstream llama-swap base URL (e.g. http://127.0.0.1:11437)
	Wait      time.Duration // max wait behind a blocking GPU lease (<= 0 uses DefaultWait)
	Transport http.RoundTripper
}

// Proxy is an http.Handler that fronts llama-swap with gpulease enforcement.
type Proxy struct {
	upstream *url.URL
	wait     time.Duration
	rp       *httputil.ReverseProxy
}

// New constructs a lease-enforcing reverse proxy targeting cfg.Upstream.
func New(cfg Config) (*Proxy, error) {
	raw := strings.TrimSpace(cfg.Upstream)
	if raw == "" {
		return nil, errors.New("seatproxy: upstream URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("seatproxy: invalid upstream URL %q", raw)
	}
	wait := cfg.Wait
	if wait <= 0 {
		wait = DefaultWait
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	// Negative FlushInterval streams SSE chunks immediately as llama-swap writes them.
	rp.FlushInterval = -1
	if cfg.Transport != nil {
		rp.Transport = cfg.Transport
	}
	return &Proxy{
		upstream: u,
		wait:     wait,
		rp:       rp,
	}, nil
}

var (
	errInvalidPath       = errors.New("seatproxy: request path must be canonical")
	errAmbiguousModelKey = errors.New("seatproxy: ambiguous model field in request")
)

// ServeHTTP enforces GPU leases on model-loading routes and forwards everything
// else transparently to upstream llama-swap.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cleanPath, err := canonicalRequestPath(r)
	if err != nil {
		writeBadRequestError(w, err)
		return
	}

	model, needsGate, err := extractTargetModel(r, cleanPath)
	if err != nil {
		writeBadRequestError(w, err)
		return
	}
	if !needsGate {
		p.rp.ServeHTTP(w, r)
		return
	}

	if hdr := strings.TrimSpace(r.Header.Get(HeaderLeaseEpoch)); hdr != "" {
		if ep, perr := strconv.ParseUint(hdr, 10, 64); perr == nil && ep != 0 {
			if modelaffinity.AllBlockingLeasesMatchEpoch(model, ep) {
				end := seatinflight.Begin(model)
				defer end()
				p.rp.ServeHTTP(w, r)
				return
			}
		}
	}

	deadline := time.Now().Add(p.wait)
	for {
		if _, err := modelaffinity.AwaitModelRoute(r.Context(), p.upstream.String(), model, cleanPath, deadline); err != nil {
			writeBusyError(w, err)
			return
		}
		end := seatinflight.Begin(model)
		if modelaffinity.WouldBlockUpstream(r.Context(), p.upstream.String(), model) {
			end()
			if r.Context().Err() != nil || !time.Now().Before(deadline) {
				if _, aerr := modelaffinity.AwaitModelRoute(r.Context(), p.upstream.String(), model, cleanPath, deadline); aerr != nil {
					writeBusyError(w, aerr)
					return
				}
			}
			continue
		}
		defer end()
		p.rp.ServeHTTP(w, r)
		return
	}
}

func writeBadRequestError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": err.Error(),
			"type":    "invalid_request_error",
			"code":    "invalid_request",
		},
	})
}

func writeBusyError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "15")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": err.Error(),
			"type":    "gpu_lease_busy",
			"code":    "gpu_busy",
		},
	})
}

// canonicalRequestPath rejects non-canonical paths (double slashes, dot
// segments, backslashes, or percent-encoded path separators) so seatproxy and
// upstream llama-swap can never disagree on which route a request hits.
func canonicalRequestPath(r *http.Request) (string, error) {
	raw := r.URL.Path
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return "", errInvalidPath
	}
	if strings.Contains(raw, "//") || strings.Contains(raw, "\\") || strings.ContainsRune(raw, 0) {
		return "", errInvalidPath
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return "", errInvalidPath
		}
	}
	if rp := r.URL.RawPath; rp != "" {
		low := strings.ToLower(rp)
		if strings.Contains(low, "%2f") || strings.Contains(low, "%5c") || strings.Contains(low, "%00") {
			return "", errInvalidPath
		}
	}
	return path.Clean(raw), nil
}

// extractTargetModel classifies whether r can cause llama-swap to load a model
// and, if so, extracts the model name without mutating the body seen by the
// upstream server. Unknown or mutating routes fail closed (needsGate = true).
func extractTargetModel(r *http.Request, cleanPath string) (string, bool, error) {
	if model, ok := modelaffinity.ParseUpstreamPath(cleanPath); ok {
		return model, true, nil
	}
	if cleanPath == "/upstream" {
		return "", true, nil
	}
	if r.Method == http.MethodOptions || r.Method == http.MethodHead {
		return "", false, nil
	}
	qModel, hasQueryModel, err := extractQueryModel(r.URL.Query())
	if err != nil {
		return "", false, err
	}
	if r.Method == http.MethodGet {
		if cleanPath == "/props" {
			if hasQueryModel && qModel != "" {
				return qModel, true, nil
			}
			return "", false, nil
		}
		if isReadOnlyGetPath(cleanPath) {
			return "", false, nil
		}
		return qModel, true, nil
	}
	if r.Method == http.MethodPost && isUnloadOnlyPath(cleanPath) {
		return "", false, nil
	}
	// Fail closed for all other POST/PUT/PATCH/DELETE and non-read-only methods.
	if r.Body == nil || r.Body == http.NoBody {
		return qModel, true, nil
	}
	bodyModel, hasBodyModel, err := peekModelFromBody(r)
	if err != nil {
		return "", false, err
	}
	if hasBodyModel && hasQueryModel && bodyModel != "" && qModel != "" && bodyModel != qModel {
		return "", false, fmt.Errorf("%w: query model %q conflicts with body model %q", errAmbiguousModelKey, qModel, bodyModel)
	}
	if bodyModel != "" {
		return bodyModel, true, nil
	}
	return qModel, true, nil
}

func extractQueryModel(q url.Values) (string, bool, error) {
	var found string
	var seen bool
	for k, vals := range q {
		if !strings.EqualFold(k, "model") {
			continue
		}
		if k != "model" {
			return "", false, fmt.Errorf("%w: non-canonical query key %q", errAmbiguousModelKey, k)
		}
		for _, v := range vals {
			v = strings.TrimSpace(v)
			if seen && v != found {
				return "", false, fmt.Errorf("%w: duplicate query key \"model\"", errAmbiguousModelKey)
			}
			found = v
			seen = true
		}
	}
	return found, seen, nil
}

func peekModelFromBody(r *http.Request) (string, bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return "", false, nil
	}
	orig := r.Body
	limited := io.LimitReader(orig, maxInspectBytes+1)
	buf, err := io.ReadAll(limited)
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(buf))
		return "", false, nil
	}
	if int64(len(buf)) > maxInspectBytes {
		// Stream the full original body without buffering unbounded uploads.
		r.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(buf), orig),
			Closer: orig,
		}
		return "", false, nil
	}
	_ = orig.Close()
	r.Body = io.NopCloser(bytes.NewReader(buf))
	r.ContentLength = int64(len(buf))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf)), nil
	}

	ct := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(ct)
	if strings.HasPrefix(mediaType, "multipart/") {
		if boundary := params["boundary"]; boundary != "" {
			return parseMultipartModel(buf, boundary)
		}
		return "", false, nil
	}
	if mediaType == "application/x-www-form-urlencoded" {
		vals, perr := url.ParseQuery(string(buf))
		if perr != nil {
			return "", false, nil
		}
		return extractQueryModel(vals)
	}

	return parseStrictJSONModel(buf)
}

func parseMultipartModel(buf []byte, boundary string) (string, bool, error) {
	mr := multipart.NewReader(bytes.NewReader(buf), boundary)
	var model string
	seen := false
	for {
		part, perr := mr.NextPart()
		if perr != nil {
			break
		}
		name := part.FormName()
		if strings.EqualFold(name, "model") {
			val, _ := io.ReadAll(io.LimitReader(part, 4096))
			_ = part.Close()
			if name != "model" {
				return "", false, fmt.Errorf("%w: non-canonical multipart key %q", errAmbiguousModelKey, name)
			}
			if seen {
				return "", false, fmt.Errorf("%w: duplicate multipart key \"model\"", errAmbiguousModelKey)
			}
			model = strings.TrimSpace(string(val))
			seen = true
			continue
		}
		_ = part.Close()
	}
	return model, seen, nil
}

// parseStrictJSONModel extracts the top-level exact-case "model" string field
// from a JSON object and rejects duplicate or case-variant keys ("MODEL", etc.)
// so seatproxy and upstream llama-swap (gjson first-key-wins) cannot diverge.
func parseStrictJSONModel(buf []byte) (string, bool, error) {
	trimmed := bytes.TrimSpace(buf)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return "", false, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return "", false, nil
	}
	var model string
	seen := false
	for dec.More() {
		ktok, kerr := dec.Token()
		if kerr != nil {
			return "", false, nil
		}
		key, ok := ktok.(string)
		if !ok {
			return "", false, nil
		}
		if strings.EqualFold(key, "model") {
			if key != "model" {
				return "", false, fmt.Errorf("%w: case-variant JSON key %q", errAmbiguousModelKey, key)
			}
			if seen {
				return "", false, fmt.Errorf("%w: duplicate JSON key \"model\"", errAmbiguousModelKey)
			}
			var raw json.RawMessage
			if derr := dec.Decode(&raw); derr != nil {
				return "", false, nil
			}
			var s string
			if json.Unmarshal(raw, &s) == nil {
				model = strings.TrimSpace(s)
			}
			seen = true
			continue
		}
		var skip json.RawMessage
		if derr := dec.Decode(&skip); derr != nil {
			return "", false, nil
		}
	}
	return model, seen, nil
}

// isReadOnlyGetPath is the explicit allowlist of GET routes on llama-swap that
// can never trigger a model load. Everything else fails closed through the gate.
func isReadOnlyGetPath(cleanPath string) bool {
	switch cleanPath {
	case "/",
		"/health",
		"/healthz",
		"/ready",
		"/running",
		"/v1/models",
		"/v/models",
		"/models",
		"/metrics",
		"/api/events",
		"/favicon.ico",
		"/robots.txt",
		"/unload",
		"/ui",
		"/log",
		"/logs":
		return true
	}
	return strings.HasPrefix(cleanPath, "/ui/") ||
		strings.HasPrefix(cleanPath, "/log/") ||
		strings.HasPrefix(cleanPath, "/logs/")
}

// isUnloadOnlyPath matches llama-swap endpoints that strictly unload models and
// can never load one, so drain/unload calls from a lease holder never deadlock.
func isUnloadOnlyPath(cleanPath string) bool {
	return cleanPath == "/unload" ||
		cleanPath == "/api/models/unload" ||
		strings.HasPrefix(cleanPath, "/api/models/unload/")
}
