//go:build windows

package gpulease

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const epochLockHasKernelLock = true

// tryLockEpochHandle takes a non-blocking exclusive OS advisory lock on f.
// LockFileEx locks belong to the handle and are released automatically by the
// kernel when the handle closes or its process dies, eliminating stale-lock
// break races between concurrent processes.
func tryLockEpochHandle(f *os.File) error {
	ol := new(windows.Overlapped)
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return errEpochOSLockHeld
	}
	return err
}

func unlockEpochHandle(f *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
}
