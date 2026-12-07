package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

type concurrentStubClient struct{}

func (concurrentStubClient) Chat(_ context.Context, msgs []Msg, _ []ToolSpec, _ int) (Completion, error) {
	return Completion{
		Msg:          Msg{Role: "assistant", Content: "done"},
		FirstDeltaMS: 12.5,
		Serve: &ServeStats{
			UsagePromptTokens: 120,
			UsageCachedTokens: 20,
		},
	}, nil
}

// TestLoopConcurrentRunsIsolatePrefillSamplesAndWindowRefresh pins C-7: a shared *Loop
// driven concurrently (as under --serve) must not race on prefillSamples, ctxTokens,
// windowRefresh, or TokenCalibrator, and must not accumulate prefillSamples across runs.
func TestLoopConcurrentRunsIsolatePrefillSamplesAndWindowRefresh(t *testing.T) {
	loop := NewLoop(concurrentStubClient{}, nil, 2).
		WithTokenCalibration(true).
		WithWindowRefresh(func(context.Context) (int, bool) { return 16384, true })

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	samples := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := loop.Run(context.Background(), "hello")
			if err != nil {
				errs <- err
				return
			}
			samples <- len(res.PrefillSamples)
		}()
	}
	wg.Wait()
	close(errs)
	close(samples)
	for err := range errs {
		t.Fatalf("concurrent Run error: %v", err)
	}
	for n := range samples {
		if n != 1 {
			t.Errorf("got %d prefill samples for a 1-step run, want 1 (cross-run leakage)", n)
		}
	}
}

// TestDispatchRecoversToolPanic verifies an unexpected panic in a tool handler turns into
// an error tool observation instead of crashing the server process.
func TestDispatchRecoversToolPanic(t *testing.T) {
	boom := Tool{
		ToolSpec: ToolSpec{Name: "boom", Schema: json.RawMessage(`{"type":"object"}`)},
		Exec: func(context.Context, string) (string, error) {
			panic("kaboom")
		},
	}
	loop := NewLoop(concurrentStubClient{}, []Tool{boom}, 2)
	out, isErr, eff, gone := loop.dispatch(context.Background(), ToolCall{ID: "c1", Name: "boom", Args: `{}`})
	if !isErr || eff != EffectFailed || gone != nil || !strings.Contains(out, "panicked") {
		t.Fatalf("dispatch panic = (%q, isErr=%v, eff=%v, gone=%v); want recovered EffectFailed", out, isErr, eff, gone)
	}
}

// TestCompactionNeverOrphansToolReplyAcrossRecentBoundary pins that the legacy drop rung
// never drops an assistant(ToolCalls) message while keeping its tool reply in the recent tail.
func TestCompactionNeverOrphansToolReplyAcrossRecentBoundary(t *testing.T) {
	msgs := []Msg{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "goal"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call-1", Name: "read_file", Args: `{}`}}},
		{Role: "tool", ToolCallID: "call-1", Content: strings.Repeat("x", 4000)},
		{Role: "user", Content: "next"},
	}
	out, _ := compactWithVerdict(context.Background(), msgs, 60, 2, 2, compactOpts{})
	seenCalls := map[string]bool{}
	for _, m := range out {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				seenCalls[tc.ID] = true
			}
		}
		if m.Role == "tool" && !seenCalls[m.ToolCallID] {
			t.Fatalf("orphaned tool reply %q after compaction: %+v", m.ToolCallID, out)
		}
	}
}
