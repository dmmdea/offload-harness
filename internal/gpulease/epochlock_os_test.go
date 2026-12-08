package gpulease

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEpochLockReclaimsOrphanedOSLockSentinelImmediately verifies that a leftover
// oslock-marked epoch.lock from a crashed (e.g. SIGKILLed) holder is reclaimed
// immediately once the kernel lock on epoch.lock.os is free, while an unmarked
// legacy/test sentinel is still respected until cleared or aged past epochLockStale.
func TestEpochLockReclaimsOrphanedOSLockSentinelImmediately(t *testing.T) {
	if !epochLockHasKernelLock {
		t.Skip("platform has no kernel advisory lock")
	}
	m, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lock := m.epochLockPath()
	if err := os.MkdirAll(filepath.Dir(lock), 0o777); err != nil {
		t.Fatal(err)
	}
	// Simulate a SIGKILLed holder: epoch.lock carries the oslock marker with a fresh
	// mtime, while epoch.lock.os is unlocked because the kernel dropped it on death.
	if err := os.WriteFile(lock, []byte(epochLockOSMarker+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	ran := false
	if err := m.withEpochLock(func() error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("withEpochLock did not reclaim crashed oslock sentinel: %v", err)
	}
	if !ran {
		t.Fatal("callback did not run")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("reclaim took %s, expected immediate", d)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Errorf("epoch.lock still present after release: %v", err)
	}

	// Unmarked (legacy/test) sentinel must still block until cleared.
	if err := os.WriteFile(lock, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- m.withEpochLock(func() error { return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("unmarked legacy sentinel was broken early: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("withEpochLock failed after legacy sentinel cleared: %v", err)
	}
}
