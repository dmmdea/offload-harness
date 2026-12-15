package sttremote

import (
	"context"
	"strings"
	"testing"

	"github.com/dmmdea/offload-harness/internal/config"
)

// TestAutoSpillsWhenLocalSTTWouldEvictLoadedSeat pins the production incident where an
// auto-routed transcription landed on a box holding a loaded multi-card agent seat and
// evicted it repeatedly while an idle fleet node with an STT lane sat free.
func TestAutoSpillsWhenLocalSTTWouldEvictLoadedSeat(t *testing.T) {
	setBusy(t, false)
	prevSeat := seatBusy
	seatBusy = func(context.Context, config.Config, bool) (bool, string) {
		return true, "loading it would evict the loaded vLLM seat flagship-3card"
	}
	t.Cleanup(func() { seatBusy = prevSeat })

	node := newFakeNode(t, "node-b", sttTasks, okResult(sampleSegments, false))
	node.capMB = 100
	cfg := askerCfg(t, node, fakeFFmpeg(t, false))

	local := &localRunner{res: okResult(sampleSegments, false)}
	res := Run(context.Background(), cfg, local, sttReq(srcAudio(t), nil), "auto")
	if !res.OK || res.Meta.Node != "node-b" || !strings.HasPrefix(res.Meta.Placement, "remote: local stt seat busy (") {
		t.Fatalf("result = %+v, want remote placement citing stt seat busy", res)
	}
	if local.count() != 0 {
		t.Fatalf("local ran %d time(s), want 0 when an idle remote took the transcription", local.count())
	}
}
