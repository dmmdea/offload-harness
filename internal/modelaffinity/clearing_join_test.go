package modelaffinity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/gpulease"
)

// Wave 3 earned test: a media lease stamped atomically with Options.Clearing
// closes BOTH the post-acquire Restamp race and the tryJoin bypass. A newcomer
// naming a resident model that already has an in-flight request must NOT slip
// past the fence via tryJoin while a media lease is actively clearing it.
func TestTryJoinRefusesModelNamedInAtomicClearingLease(t *testing.T) {
	m := armLease(t)
	const base = "http://gate-clearing-join"

	first := admitFast(t, base, "resident-seat")
	defer first.Release()

	lease, err := m.TryAcquire(gpulease.ClassMedia, gpulease.Options{
		Reason:   "render clearing seat",
		Clearing: []string{"resident-seat", "  RESIDENT-SEAT ", ""},
	})
	if err != nil {
		t.Fatalf("acquire media with Clearing: %v", err)
	}
	defer func() { _ = lease.Release() }()

	info := m.Inspect()
	if len(info.Clearing) != 1 || info.Clearing[0] != "resident-seat" {
		t.Fatalf("atomic Clearing = %v, want [resident-seat]", info.Clearing)
	}

	// Newcomer for the clearing model must NOT join first's in-flight batch.
	tk, aerr := Admit(context.Background(), base, "resident-seat", 150*time.Millisecond)
	if aerr == nil {
		tk.Release()
		t.Fatal("tryJoin bypassed a media lease that atomically stamped the model in Clearing")
	}
	var le *LeaseError
	if !errors.As(aerr, &le) {
		t.Fatalf("Admit error = %v (%T), want *LeaseError", aerr, aerr)
	}

	// Once the lease releases, joining the still-in-flight batch succeeds immediately.
	if err := lease.Release(); err != nil {
		t.Fatalf("release media: %v", err)
	}
	second := admitFast(t, base, "resident-seat")
	second.Release()
}
