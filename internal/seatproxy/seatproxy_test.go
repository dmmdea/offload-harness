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
