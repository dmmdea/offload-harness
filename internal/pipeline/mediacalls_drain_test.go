package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/gpuactivity"
	"github.com/dmmdea/offload-harness/internal/gpulease"
	"github.com/dmmdea/offload-harness/internal/modelaffinity"
)

// TestMediaLeaseDrainsActiveAgentRunBeforeRaisingFence verifies the two-stage
// media drain (Draining=true -> Stage 1 ActiveRuns -> Draining=false + Clearing -> Stage 2):
//  1. While an active multi-step agent contract is running on a resident model that
//     a media lease will unload, the lease is acquired with Draining=true so the
//     running contract's next step STILL passes modelaffinity.Admit (not fenced) while
//     new runs are cordoned (BlocksNewRun=true).
//  2. As soon as the active run ends, awaitCallsOn lifts Draining=false and stamps
//     Clearing, so subsequent requests are fenced before ComfyUI unloads the seat.
//  3. An admission-phase waiter (PhaseAdmission) never deadlocks Stage 1.
func TestMediaLeaseDrainsActiveAgentRunBeforeRaisingFence(t *testing.T) {
	prevFloor, prevPoll := mediaCallsFloor, mediaCallsPoll
	mediaCallsFloor = 2 * time.Second
	mediaCallsPoll = 20 * time.Millisecond
	t.Cleanup(func() { mediaCallsFloor, mediaCallsPoll = prevFloor, prevPoll })

	root := t.TempDir()
	if err := modelaffinity.SetGPULease("", root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(modelaffinity.DisarmGPULease)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"running": []map[string]any{{"model": "qwen4-35b-a3b-strata-3card", "state": "ready"}},
			})
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "qwen4-35b-a3b-strata-3card", "aliases": []string{"agent-pool"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.StateDir = root
	cfg.Endpoint = srv.URL
	cfg.GPUWaitMs = 2000
	p := New(cfg, nil, nil, nil)

	reg, err := gpuactivity.Open("", root)
	if err != nil {
		t.Fatal(err)
	}
	// Active running multi-step agent contract on the resident seat.
	runningHandle, err := reg.Begin(gpuactivity.Run{
		Seat:  "qwen4-35b-a3b-strata-3card",
		Kind:  "contract",
		Phase: gpuactivity.PhaseRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A separate run still in PhaseAdmission must NOT deadlock Stage 1.
	admitHandle, err := reg.Begin(gpuactivity.Run{
		Seat:  "qwen4-35b-a3b-strata-3card",
		Kind:  "contract",
		Phase: gpuactivity.PhaseAdmission,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer admitHandle.End()

	// Start acquiring the whole-node media lease in the background.
	type acquireResult struct {
		release func()
		err     error
	}
	done := make(chan acquireResult, 1)
	go func() {
		_, rel, aerr := p.acquireWholeNodeWith(context.Background(), "image-gen batch", 5*time.Minute, 2*time.Second, "", 0, 0)
		done <- acquireResult{release: rel, err: aerr}
	}()

	// Wait until the media lease appears on disk with Draining=true.
	m, err := gpulease.OpenAt("", root)
	if err != nil {
		t.Fatal(err)
	}
	var sawDraining bool
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		info := m.Inspect()
		if info.Held && info.Class == gpulease.ClassMedia && info.Draining {
			sawDraining = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawDraining {
		t.Fatalf("expected media lease to appear with Draining=true while active agent run is in flight; inspect=%+v", m.Inspect())
	}

	// Verify NEW runs are cordoned (BlocksNewRun=true), while the ALREADY-RUNNING
	// agent contract's next step STILL passes modelaffinity.Admit without blocking!
	info := m.Inspect()
	if !modelaffinity.BlocksNewRun(info) {
		t.Fatalf("draining media lease must cordon new runs (BlocksNewRun=true), got false")
	}
	ticket, admitErr := modelaffinity.Admit(context.Background(), srv.URL, "qwen4-35b-a3b-strata-3card", time.Second)
	if admitErr != nil {
		t.Fatalf("running agent step must NOT be fenced while media lease is draining: %v", admitErr)
	}
	ticket.Release()

	// Ensure acquireWholeNodeWith is still waiting (not returning early while run is active).
	select {
	case res := <-done:
		if res.release != nil {
			res.release()
		}
		t.Fatalf("acquireWholeNodeWith returned while active agent contract was still running (err=%v)", res.err)
	case <-time.After(60 * time.Millisecond):
	}

	// Finish the active agent contract (admission waiter remains registered!).
	runningHandle.End()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("acquireWholeNodeWith failed after active run finished: %v", res.err)
		}
		defer res.release()
	case <-time.After(2 * time.Second):
		t.Fatal("acquireWholeNodeWith did not finish after active agent run ended (did PhaseAdmission deadlock Stage 1?)")
	}

	// Once granted, Draining MUST be false and Clearing MUST name the victim seat.
	after := m.Inspect()
	if !after.Held || after.Draining {
		t.Fatalf("granted media lease must have Draining=false, got Held=%v Draining=%v", after.Held, after.Draining)
	}
	if len(after.Clearing) == 0 {
		t.Fatalf("granted media lease must stamp Clearing for resident victim, got %v", after.Clearing)
	}
}

// TestMediaLeaseReleasesWithoutCuttingBusyAgentRunOnDrainTimeout verifies that
// when an active multi-step agent run does not finish before the media drain
// deadline, the media lease returns errGPUBusy and releases cleanly without ever
// flipping Draining=false or cutting the running work.
func TestMediaLeaseReleasesWithoutCuttingBusyAgentRunOnDrainTimeout(t *testing.T) {
	prevFloor, prevPoll := mediaCallsFloor, mediaCallsPoll
	mediaCallsFloor = 120 * time.Millisecond
	mediaCallsPoll = 15 * time.Millisecond
	t.Cleanup(func() { mediaCallsFloor, mediaCallsPoll = prevFloor, prevPoll })

	root := t.TempDir()
	if err := modelaffinity.SetGPULease("", root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(modelaffinity.DisarmGPULease)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"running": []map[string]any{{"model": "strata-3card", "state": "ready"}},
			})
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": "strata-3card"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.StateDir = root
	cfg.Endpoint = srv.URL
	cfg.GPUWaitMs = 100
	p := New(cfg, nil, nil, nil)

	reg, err := gpuactivity.Open("", root)
	if err != nil {
		t.Fatal(err)
	}
	runningHandle, err := reg.Begin(gpuactivity.Run{
		Seat:  "strata-3card",
		Kind:  "contract",
		Phase: gpuactivity.PhaseRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runningHandle.End()

	_, rel, aerr := p.acquireWholeNodeWith(context.Background(), "image-gen batch", 5*time.Minute, 100*time.Millisecond, "", 0, 0)
	if aerr == nil {
		rel()
		t.Fatal("expected busy error when active agent run outlasts media drain deadline")
	}
	var busy *errGPUBusy
	if !errors.As(aerr, &busy) {
		t.Fatalf("err = %T (%v), want *errGPUBusy", aerr, aerr)
	}
	m, err := gpulease.OpenAt("", root)
	if err != nil {
		t.Fatal(err)
	}
	if info := m.Inspect(); info.Held {
		t.Fatalf("failed media drain must release lease cleanly, still held: %+v", info)
	}
}

// TestMediaLeaseClearsDrainingWhenVictimUnloadsItself verifies that if a resident
// victim unloads on its own between Acquire (Draining=true) and awaitCallsOn,
// awaitCallsOn still unconditionally clears Draining=false before returning nil.
func TestMediaLeaseClearsDrainingWhenVictimUnloadsItself(t *testing.T) {
	prevFloor, prevPoll := mediaCallsFloor, mediaCallsPoll
	mediaCallsFloor = 500 * time.Millisecond
	mediaCallsPoll = 15 * time.Millisecond
	t.Cleanup(func() { mediaCallsFloor, mediaCallsPoll = prevFloor, prevPoll })

	root := t.TempDir()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/running":
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				// First read (clearingNames at Acquire): resident.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"running": []map[string]any{{"model": "strata-3card", "state": "ready"}},
				})
				return
			}
			// Second read (inside awaitCallsOn): already unloaded on its own.
			_ = json.NewEncoder(w).Encode(map[string]any{"running": []any{}})
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": "strata-3card"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.StateDir = root
	cfg.Endpoint = srv.URL
	cfg.GPUWaitMs = 500
	p := New(cfg, nil, nil, nil)

	_, rel, err := p.acquireWholeNodeWith(context.Background(), "image-gen", 5*time.Minute, 500*time.Millisecond, "", 0, 0)
	if err != nil {
		t.Fatalf("acquireWholeNodeWith failed: %v", err)
	}
	defer rel()

	m, err := gpulease.OpenAt("", root)
	if err != nil {
		t.Fatal(err)
	}
	if info := m.Inspect(); !info.Held || info.Draining {
		t.Fatalf("Draining must be cleared to false even when victim vanished, got Held=%v Draining=%v", info.Held, info.Draining)
	}
}
