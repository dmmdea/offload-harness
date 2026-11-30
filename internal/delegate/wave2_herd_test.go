package delegate

import (
	"context"
	"testing"
	"time"
)

func TestNoteDispatchedUpdatesMemoisedQueueDepth(t *testing.T) {
	wait := 0.0
	r := &runner{
		probeMemo: &probeSnapshot{
			at: time.Now(),
			bases: []string{"http://node-a:18811"},
			views: []NodeView{{
				NodeID:             "node-a",
				MaxConcurrentJobs:  1,
				MaxQueueDepth:      2,
				RecentAgentWallSec: 60,
				NewJobWaitSec:      &wait,
			}},
		},
	}
	r.noteDispatched("http://node-a:18811")
	views, _, _ := r.fetchViews(context.Background())
	if len(views) != 1 || views[0].JobsQueued != 1 {
		t.Fatalf("JobsQueued = %d, want 1 after noteDispatched", views[0].JobsQueued)
	}
	if views[0].NewJobWaitSec == nil || *views[0].NewJobWaitSec != 60 {
		t.Fatalf("NewJobWaitSec = %v, want 60", views[0].NewJobWaitSec)
	}
}

func TestCooldownNoteAcceptedPreventsPermanentFirmLockout(t *testing.T) {
	var c cooldowns
	base := "http://node-a:18811"
	now := time.Now()
	c.hold(base, now.Add(time.Minute))
	v := NodeView{NodeID: "node-a", MaxConcurrentJobs: 1, JobsRunning: 0, JobsQueued: 0}
	if _, ok := c.lift(base, v, now.Add(time.Second), now.Add(2*time.Second)); !ok {
		t.Fatal("expected initial lift")
	}
	// A dispatch succeeds (202): node's health was truthful.
	c.noteAccepted(base)
	// A later sibling gets 503 and sets a new hold; it must remain liftable, not permanently firm.
	later := now.Add(3 * time.Second)
	c.hold(base, later.Add(time.Minute))
	if _, ok := c.lift(base, v, later.Add(time.Second), later.Add(2*time.Second)); !ok {
		t.Fatal("healthy node that accepted work was permanently locked firm")
	}
}
