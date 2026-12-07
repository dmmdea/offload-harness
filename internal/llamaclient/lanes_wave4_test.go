package llamaclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithLaneResolveIsAtomicAcrossTTLExpiry(t *testing.T) {
	var healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case fleetHealthPath:
			healthHits.Add(1)
			_ = json.NewEncoder(w).Encode(fleetHealthWire{
				NodeID:       "node-a",
				ChatLane:     true,
				ServedModels: []string{"model-x"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	resident, resolve := FleetLaneResolver("tok-1")
	c := New("http://127.0.0.1:1", "/v1/chat/completions", "model-x", time.Second).
		WithRemoteLanes(map[string]string{"model-x": srv.URL}, func() bool { return true }, nil, resident).
		WithLaneResolve(resolve)

	ep := c.resolveEndpoint("model-x")
	if ep.err != nil {
		t.Fatalf("resolveEndpoint err = %v", ep.err)
	}
	if ep.base != srv.URL || ep.path != FleetChatPath || ep.token != "tok-1" || !ep.offBox {
		t.Fatalf("unexpected endpointChoice: %+v", ep)
	}
	if got := healthHits.Load(); got != 1 {
		t.Fatalf("health hits = %d, want 1 (atomic resolve must read once)", got)
	}
}

func TestLocalSwapBusySingleflightDeduplicatesConcurrentProbes(t *testing.T) {
	var runningHits atomic.Int32
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"seat-a"}]}`))
		case "/running":
			runningHits.Add(1)
			<-gate
			_, _ = w.Write([]byte(`{"running":[{"model":"seat-a","state":"starting"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	busyFor := LocalSwapBusy(srv.URL)
	var wg sync.WaitGroup
	results := make([]bool, 6)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			b, _ := busyFor("other-seat")
			results[idx] = b
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i, b := range results {
		if !b {
			t.Errorf("caller %d got busy=false, want true", i)
		}
	}
	if got := runningHits.Load(); got != 1 {
		t.Fatalf("/running hits = %d, want 1 under concurrent singleflight", got)
	}
}

func TestStreamRefusedAtMatchesClientLookup(t *testing.T) {
	base := "http://127.0.0.1:19999"
	seat := "wave4-stream-test-seat"
	t.Cleanup(func() { streamRefusals.Delete(streamRefusalKey(base, seat)) })

	if StreamRefusedAt("http://127.0.0.1:1", "default", map[string]string{seat: base + "/"}, seat) {
		t.Fatal("expected false before refusal recorded")
	}
	noteStreamRefused(base, seat, http.ErrHandlerTimeout)
	if !StreamRefusedAt("http://127.0.0.1:1", "default", map[string]string{seat: base + "/"}, seat) {
		t.Fatal("expected true after refusal recorded")
	}
}
