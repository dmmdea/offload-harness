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
	"strconv"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/modelaffinity"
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

// ServeHTTP enforces GPU leases on model-loading routes and forwards everything
// else transparently to upstream llama-swap.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	model, needsGate := extractTargetModel(r)
	if !needsGate {
		p.rp.ServeHTTP(w, r)
		return
	}

	if hdr := strings.TrimSpace(r.Header.Get(HeaderLeaseEpoch)); hdr != "" {
		if ep, err := strconv.ParseUint(hdr, 10, 64); err == nil && ep != 0 {
			if modelaffinity.AllBlockingLeasesMatchEpoch(model, ep) {
				p.rp.ServeHTTP(w, r)
				return
			}
		}
	}

	deadline := time.Now().Add(p.wait)
	if _, err := modelaffinity.AwaitModelRoute(r.Context(), p.upstream.String(), model, r.URL.Path, deadline); err != nil {
		writeBusyError(w, err)
		return
	}
	p.rp.ServeHTTP(w, r)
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

// extractTargetModel classifies whether r can cause llama-swap to load a model
// and, if so, extracts the model name without mutating the body seen by the
// upstream server.
func extractTargetModel(r *http.Request) (string, bool) {
	path := r.URL.Path
	if model, ok := modelaffinity.ParseUpstreamPath(path); ok {
		return model, true
	}
	if r.Method == http.MethodOptions || r.Method == http.MethodHead {
		return "", false
	}
	if r.Method == http.MethodGet {
		if qModel := strings.TrimSpace(r.URL.Query().Get("model")); qModel != "" && (path == "/props" || isModelDispatchedPath(path)) {
			return qModel, true
		}
		return "", false
	}
	if !isModelDispatchedPath(path) {
		return "", false
	}
	if qModel := strings.TrimSpace(r.URL.Query().Get("model")); qModel != "" && r.Body == nil {
		return qModel, true
	}
	model := peekModelFromBody(r)
	if model == "" {
		model = strings.TrimSpace(r.URL.Query().Get("model"))
	}
	return model, true
}

func peekModelFromBody(r *http.Request) string {
	if r.Body == nil || r.Body == http.NoBody {
		return ""
	}
	orig := r.Body
	limited := io.LimitReader(orig, maxInspectBytes+1)
	buf, err := io.ReadAll(limited)
	if err != nil {
		r.Body = io.NopCloser(bytes.NewReader(buf))
		return ""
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
		return ""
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
			mr := multipart.NewReader(bytes.NewReader(buf), boundary)
			for {
				part, perr := mr.NextPart()
				if perr != nil {
					break
				}
				if part.FormName() == "model" {
					val, _ := io.ReadAll(io.LimitReader(part, 4096))
					_ = part.Close()
					return strings.TrimSpace(string(val))
				}
				_ = part.Close()
			}
		}
		return ""
	}

	var envelope struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(buf, &envelope) == nil {
		return strings.TrimSpace(envelope.Model)
	}
	return ""
}

// isModelDispatchedPath matches llama-swap's model-dispatched routes (and their
// versionless /v/... aliases). Registered in upstream_fence_lint_test.go
// because every matched route is fenced by modelaffinity.AwaitModelRoute above.
func isModelDispatchedPath(path string) bool {
	if strings.HasPrefix(path, "/v/") {
		path = "/v1/" + strings.TrimPrefix(path, "/v/")
	}
	switch path {
	case "/v1/chat/completions",
		"/v1/responses",
		"/v1/completions",
		"/v1/messages",
		"/v1/messages/count_tokens",
		"/v1/embeddings",
		"/reranking",
		"/rerank",
		"/v1/rerank",
		"/v1/reranking",
		"/infill",
		"/completion",
		"/tokenize",
		"/v1/audio/speech",
		"/v1/audio/voices",
		"/v1/audio/transcriptions",
		"/v1/images/generations",
		"/v1/images/edits",
		"/sdapi/v1/txt2img",
		"/sdapi/v1/img2img",
		"/sdapi/v1/loras",
		"/audioapi/v1/tasks/run":
		return true
	}
	return false
}
