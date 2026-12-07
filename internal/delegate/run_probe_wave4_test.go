package delegate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
)

func TestFetchViewsSingleflightAndPreservesInFlightDispatches(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id":             "node-sf",
			"agent_lane":          true,
			"agent_seat_resident": true,
			"agent_seat":          "seat-a",
			"agent_ctx_tokens":    32768,
			"max_concurrent_jobs": 2,
			"jobs_running":        0,
			"jobs_queued":         0,
		})
	}))
	defer srv.Close()

	r := &runner{
		cfg:     config.Config{},
		remotes: []string{srv.URL},
	}

	const waiters = 6
	var wg sync.WaitGroup
	queuedSeen := make([]int, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			views, _, _, _ := r.fetchViewsDetailed(context.Background())
			if len(views) == 1 {
				queuedSeen[idx] = views[0].JobsQueued
			}
		}(i)
	}

	<-entered
	// Give sibling goroutines time to join the singleflight latch, then record
	// a dispatch while the probe is in flight.
	time.Sleep(40 * time.Millisecond)
	r.noteDispatched(srv.URL)
	close(release)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("remote health hits = %d, want 1 under singleflight", got)
	}
	for i, q := range queuedSeen {
		if q != 1 {
			t.Errorf("waiter %d saw JobsQueued=%d, want 1 (in-flight noteDispatched must survive publish)", i, q)
		}
	}
}
