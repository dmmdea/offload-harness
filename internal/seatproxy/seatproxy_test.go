package seatproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/gpuprobe"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
	"github.com/dmmdea/offload-harness/internal/seatinflight"
)

// Wave 3 earned test: a non-harness caller talking to the seat proxy cannot
// reload a model onto cards held by a media lease. Read-only routes and models
// pinned to unleased cards pass immediately; leased-card requests queue until
// release and then forward with the original body intact, or return 503 JSON
// without touching upstream if the wait expires.
func TestSeatProxyEnforcesGPULasesWithoutBreakingReadOnlyOrUnleasedCards(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := modelaffinity.SetGPULease("", dir); err != nil {
		t.Fatalf("SetGPULease: %v", err)
	}
	t.Cleanup(func() {
		_ = modelaffinity.SetGPULease("", "")
		modelaffinity.SetSeatPins(nil)
	})
	m, err := gpulease.OpenAt("", dir)
	if err != nil {
		t.Fatalf("OpenAt: %v", err)
	}
	m.SetCardScoped(true)

	// Two-card synthetic topology: card 0 runs utility-embed, card 1 runs big-seat.
	restoreCards := modelaffinity.SetCardTableReader(func(context.Context, string) ([]gpuprobe.Card, string, error) {
		return []gpuprobe.Card{
			{NvidiaIndex: 0, UUID: "GPU-aaaa0000", Name: "Card0", VRAMTotalGiB: 16, VRAMFreeGiB: 16},
			{NvidiaIndex: 1, UUID: "GPU-bbbb0000", Name: "Card1", VRAMTotalGiB: 16, VRAMFreeGiB: 16},
		}, "", nil
	})
	t.Cleanup(restoreCards)
	modelaffinity.SetSeatPins(func(model string) ([]string, bool) {
		switch model {
		case "utility-embed":
			return []string{"0"}, true
		case "big-seat":
			return []string{"1"}, true
		default:
			return nil, false
		}
	})

	var bigHits atomic.Int32
	var lastBigBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"running":[]}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"big-seat"},{"id":"utility-embed"}]}`))
		default:
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte("big-seat")) {
				bigHits.Add(1)
				lastBigBody.Store(string(body))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(upstream.Close)

	proxy, err := New(Config{Upstream: upstream.URL, Wait: 300 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)

	// Lease card 1 (big-seat's card) for a media render; card 0 stays free.
	lease, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:  "render on card 1",
		Devices: []string{"GPU-bbbb0000"},
	})
	if err != nil {
		t.Fatalf("TryAcquire card 1: %v", err)
	}
	defer func() { _ = lease.Release() }()

	// 1. Read-only /v1/models passes immediately during the lease.
	resp, err := http.Get(front.URL + "/v1/models")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models during lease: status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 2. Model pinned to unleased card 0 passes immediately during card 1's lease.
	resp, err = http.Post(front.URL+"/v1/embeddings", "application/json", bytes.NewBufferString(`{"model":"utility-embed","input":"hi"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST unleased card model: status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// 3. External caller targeting leased card 1 waits and gets 503 without hitting upstream.
	resp, err = http.Post(front.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(`{"model":"big-seat","messages":[]}`))
	if err != nil {
		t.Fatalf("POST leased card model: %v", err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while card 1 is leased", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("503 response missing Retry-After header")
	}
	var errBody struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if derr := json.NewDecoder(resp.Body).Decode(&errBody); derr != nil {
		t.Fatalf("decode 503 JSON: %v", derr)
	}
	_ = resp.Body.Close()
	if errBody.Error.Code != "gpu_busy" || errBody.Error.Message == "" {
		t.Fatalf("unexpected 503 error payload: %+v", errBody)
	}
	if got := bigHits.Load(); got != 0 {
		t.Fatalf("upstream received %d request(s) for leased model, want 0", got)
	}

	// 4. Caller proving the live lease epoch via header passes through.
	req, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"big-seat","tag":"epoch-pass"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderLeaseEpoch, strconv.FormatUint(lease.Epoch(), 10))
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST with live lease epoch: status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()
	if got, _ := lastBigBody.Load().(string); got != `{"model":"big-seat","tag":"epoch-pass"}` {
		t.Fatalf("forwarded body = %q, want exact original payload", got)
	}

	// 5. Release the lease while a queued external caller is waiting -> request succeeds transparently!
	longProxy, _ := New(Config{Upstream: upstream.URL, Wait: 5 * time.Second})
	longFront := httptest.NewServer(longProxy)
	t.Cleanup(longFront.Close)

	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = lease.Release()
	}()
	payload := `{"model":"big-seat","tag":"queued-after-release"}`
	resp, err = http.Post(longFront.URL+"/v1/chat/completions", "application/json", bytes.NewBufferString(payload))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("queued POST after lease release: status=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()
	if got, _ := lastBigBody.Load().(string); got != payload {
		t.Fatalf("queued forwarded body = %q, want %q", got, payload)
	}
}

// Earned security test (C-1): seatproxy rejects non-canonical paths and
// duplicate/case-variant JSON "model" keys (which diverge between encoding/json
// and llama-swap's gjson), fails closed on previously unlisted model routes,
// and records in-flight requests in seatinflight while proxying.
func TestSeatProxyClosesPathAllowlistJSONAndInflightBypassBoundaries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := modelaffinity.SetGPULease("", dir); err != nil {
		t.Fatalf("SetGPULease: %v", err)
	}
	inflightDir := filepath.Join(dir, "seat-inflight")
	seatinflight.ArmAt(inflightDir)
	t.Cleanup(func() {
		_ = modelaffinity.SetGPULease("", "")
		modelaffinity.SetSeatPins(nil)
		seatinflight.Disarm()
	})
	m, err := gpulease.OpenAt("", dir)
	if err != nil {
		t.Fatalf("OpenAt: %v", err)
	}
	m.SetCardScoped(true)
	restoreCards := modelaffinity.SetCardTableReader(func(context.Context, string) ([]gpuprobe.Card, string, error) {
		return []gpuprobe.Card{
			{NvidiaIndex: 0, UUID: "GPU-aaaa0000", Name: "Card0", VRAMTotalGiB: 16, VRAMFreeGiB: 16},
			{NvidiaIndex: 1, UUID: "GPU-bbbb0000", Name: "Card1", VRAMTotalGiB: 16, VRAMFreeGiB: 16},
		}, "", nil
	})
	t.Cleanup(restoreCards)
	modelaffinity.SetSeatPins(func(model string) ([]string, bool) {
		switch model {
		case "utility-embed":
			return []string{"0"}, true
		case "big-seat":
			return []string{"1"}, true
		default:
			return nil, false
		}
	})

	var upstreamHits atomic.Int32
	var seenInflight atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"running":[]}`))
			return
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"big-seat"},{"id":"utility-embed"}]}`))
			return
		case "/v1/embeddings":
			if counts := seatinflight.CountLive(); counts["utility-embed"] > 0 {
				seenInflight.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		t.Logf("unexpected upstream hit: %s %s", r.Method, r.URL.Path)
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)

	proxy, err := New(Config{Upstream: upstream.URL, Wait: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	lease, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:  "render on card 1",
		Devices: []string{"GPU-bbbb0000"},
	})
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	defer func() { _ = lease.Release() }()

	do := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:11436"+target, bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		return rec
	}

	// 1. Non-canonical paths rejected 400 before touching upstream.
	for _, badPath := range []string{"//v1/chat/completions", "/v1/./chat/completions", "/v1/x/../chat/completions"} {
		if rec := do(http.MethodPost, badPath, `{"model":"big-seat"}`); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", badPath, rec.Code)
		}
	}

	// 2. Trailing slash and previously unlisted model routes fail closed (503 while leased).
	for _, gatedPath := range []string{"/v1/chat/completions/", "/v1/audio/translations", "/detokenize", "/embeddings", "/score"} {
		if rec := do(http.MethodPost, gatedPath, `{"model":"big-seat"}`); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("POST %s while leased = %d, want 503", gatedPath, rec.Code)
		}
	}

	// 3. JSON parser differential (duplicate or case-variant "model" key) rejected 400.
	for _, payload := range []string{
		`{"model":"big-seat","MODEL":"utility-embed"}`,
		`{"model":"big-seat","model":"utility-embed"}`,
	} {
		if rec := do(http.MethodPost, "/v1/chat/completions", payload); rec.Code != http.StatusBadRequest {
			t.Errorf("POST ambiguous payload %s = %d, want 400", payload, rec.Code)
		}
	}

	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("upstream received %d blocked/invalid request(s), want 0", got)
	}

	// 4. Allowed unleased request records seatinflight while proxied and clears after.
	if rec := do(http.MethodPost, "/v1/embeddings", `{"model":"utility-embed"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST unleased /v1/embeddings = %d, want 200", rec.Code)
	}
	if seenInflight.Load() != 1 {
		t.Fatalf("seatinflight did not record active proxied request (seen=%d)", seenInflight.Load())
	}
	if counts := seatinflight.CountLive(); counts["utility-embed"] != 0 {
		t.Fatalf("seatinflight marker leaked after proxy return: %+v", counts)
	}
}
