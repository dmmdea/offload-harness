package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMonitorBurstProgressDoesNotSpikeTokPerSec(t *testing.T) {
	_, m := NewMonitor(context.Background(), msPolicy(), 5*time.Second)
	defer m.Stop()
	m.Phase(PhaseDecoding, 0)
	// Simulate 20 SSE chunks arriving back-to-back within <1 ms (TCP coalescing).
	for i := 1; i <= 20; i++ {
		m.Progress(i)
	}
	_, tokS, _, _ := m.Snapshot()
	if tokS > 1000 {
		t.Fatalf("burst SSE chunks produced bogus tokS=%.1f, want 0 (buffered until window >=100ms)", tokS)
	}
	// Now stream steadily for ~150 ms (10 tokens at ~15 ms each -> ~66 tok/s).
	for i := 21; i <= 30; i++ {
		time.Sleep(15 * time.Millisecond)
		m.Progress(i)
	}
	_, tokS, _, _ = m.Snapshot()
	if tokS <= 0 || tokS > 500 {
		t.Fatalf("steady stream tokS=%.1f, want realistic rate in (0, 500]", tokS)
	}
}

func TestColdLoadProbeNotResidentDoesNotClaimReady(t *testing.T) {
	pol := StallPolicy{
		Admission:    500 * time.Millisecond,
		Floor:        500 * time.Millisecond,
		ColdLoad:     5 * time.Second,
		ColdLoadPoll: 20 * time.Millisecond,
		PostReady:    500 * time.Millisecond,
	}
	_, m := NewMonitor(context.Background(), pol, 10*time.Second)
	defer m.Stop()

	calls := 0
	m.WithSeatProbe(func(ctx context.Context) (bool, string, error) {
		calls++
		if calls == 1 {
			return true, "starting", nil
		}
		return false, "not resident, nothing loading", nil
	}, nil)
	m.Phase(PhaseRepack, 100)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		st := m.holdState
		pr := m.postReady
		rs := m.readySeen
		m.mu.Unlock()
		if pr {
			if rs || strings.Contains(strings.ToLower(st), "ready") {
				t.Fatalf("post-ready falsely claimed ready: state=%q readySeen=%v", st, rs)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for probe transition")
}

func TestFinalReaskTurnDoesNotEchoToolCallMarkup(t *testing.T) {
	raw := "<tool_call>\n<function=read_file>\n<parameter=path>foo.txt</parameter>\n</function>\n</tool_call>"
	_, quoted, ok := finalOffence(Msg{Content: raw})
	if !ok {
		t.Fatal("expected unparsed tool call offence")
	}
	reask := finalReaskTurn(quoted)
	for _, bad := range []string{"<tool_call>", "<function=", "read_file"} {
		if strings.Contains(reask, bad) {
			t.Fatalf("finalReaskTurn echoed %q back into prompt: %q", bad, reask)
		}
	}
}
