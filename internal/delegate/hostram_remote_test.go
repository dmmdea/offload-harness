package delegate

import (
	"encoding/json"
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
