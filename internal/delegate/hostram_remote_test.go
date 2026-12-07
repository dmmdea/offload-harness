package delegate

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/core"
)

func TestRemoteHostRAMBlockedExcludesNodeAndCircuitBreaks(t *testing.T) {
	// 1. A remote advertising host_ram_blocked=true is ineligible before dispatch.
	v := eligibleRemote()
	v.HostRAMBlocked = true
	v.HostRAMBlockReason = "host RAM: needs 21.0 GiB, only 17.7 GiB available"
	st := Subtask{
		Contract: core.AgentContract{
			Goal:         "summarize",
			OutputSchema: json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string"}}}`),
		},
		EstTokens: 1000,
	}
	ok, word, detail := eligibilityVerdict(st, v)
	if ok || word != "host_ram" || detail == "" {
		t.Fatalf("HostRAMBlocked remote: got ok=%v word=%q detail=%q, want ineligible host_ram", ok, word, detail)
	}

	// 2. A remote HostRAMDefer refusal sets a firm (unliftable) cooldown + cross-call block.
	base := "http://ram-tight-peer:18811"
	t.Cleanup(func() { clearRemoteHostRAMBlock(base) })
	r := &runner{}
	r.noteCooldown(PlacedResult{
		ranBase: base,
		Result: core.AgentWireResult{
			Deferred:   true,
			DeferClass: core.DeferClassCapacity,
			Reason:     core.HostRAMReason + "cannot take cold seat",
		},
	})
	if _, held := r.cool.heldUntil(base, time.Now()); !held {
		t.Fatal("expected remote HostRAMDefer to hold node on cooldown")
	}
	free := NodeView{MaxConcurrentJobs: 1, JobsRunning: 0, JobsQueued: 0}
	if _, lifted := r.cool.lift(base, free, time.Now().Add(time.Second), time.Now()); lifted {
		t.Fatal("host-RAM cooldown must be firm and not lifted by 0/1 running workers")
	}
	if why, blocked := remoteHostRAMBlock(base); !blocked || why == "" {
		t.Fatalf("expected cross-call host-RAM block for %s, got blocked=%v why=%q", base, blocked, why)
	}
}

// End-to-end test via delegate.Run: a remote node that acks a job (202) and
// returns a terminal HostRAMDefer via state=="done" must trip the cross-call
// circuit breaker, and a subsequent Run against only that node must skip
// dispatch and defer with DeferClassCapacity (not DeferClassConfig / bug alarm).
func TestRemoteHostRAMDeferEndToEndCircuitBreaksViaRun(t *testing.T) {
	compressPolls(t, 5*time.Millisecond, time.Second)
	f, base := acceptingNode(t, "ram-tight-node", "", func(f *fakeNode) {
		f.pollByJob = nil
		f.pollState = func(int64) (map[string]any, int) {
			return map[string]any{
				"state": "done",
				"data": core.AgentWireResult{
					NodeID:     "ram-tight-node",
					Deferred:   true,
					DeferClass: core.DeferClassCapacity,
					Reason:     core.HostRAMReason + "cold seat needs 21.0 GiB, only 16.0 GiB available",
				},
			}, http.StatusOK
		}
	})
	t.Cleanup(func() { clearRemoteHostRAMBlock(base) })

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// First run: dispatches once, receives HostRAMDefer via state=="done", trips breaker.
	res1, _, err := Run(ctx, testCfg(t), neverLocal(t), []core.AgentContract{plainContract()}, "remote", []string{base})
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if len(res1) != 1 || !res1[0].Result.Deferred || !HostRAMDefer(res1[0].Result) {
		t.Fatalf("first Run result = %+v, want HostRAMDefer", res1)
	}
	if got := f.dispatches.Load(); got != 1 {
		t.Fatalf("first Run dispatches = %d, want 1", got)
	}
	if why, blocked := remoteHostRAMBlock(base); !blocked || why == "" {
		t.Fatalf("expected end-to-end Run to arm cross-call host-RAM block for %s, got blocked=%v why=%q", base, blocked, why)
	}

	// Second run: node is excluded before dispatch and noEligibleRemoteAmong
	// reports DeferClassCapacity (never the "placement and gate disagree" alarm).
	res2, _, err := Run(ctx, testCfg(t), neverLocal(t), []core.AgentContract{plainContract()}, "remote", []string{base})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got := f.dispatches.Load(); got != 1 {
		t.Fatalf("second Run dispatched to host-RAM-blocked node (dispatches=%d, want still 1)", got)
	}
	if len(res2) != 1 || !res2[0].Result.Deferred {
		t.Fatalf("second Run result = %+v, want deferred", res2)
	}
	if res2[0].Result.DeferClass != core.DeferClassCapacity {
		t.Fatalf("second Run DeferClass = %q (reason %q), want %q", res2[0].Result.DeferClass, res2[0].Result.Reason, core.DeferClassCapacity)
	}
	if strings.Contains(res2[0].Result.Reason, "disagree") {
		t.Fatalf("second Run emitted bogus bug alarm: %q", res2[0].Result.Reason)
	}
}
