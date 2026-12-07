//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package gpulease

import (
	"errors"
	"os"
	"syscall"
)

const epochLockHasKernelLock = true

// tryLockEpochHandle takes a non-blocking exclusive flock on f. The kernel
// drops the lock automatically when the descriptor closes or its process dies,
// eliminating stale-lock break races between concurrent processes.
func tryLockEpochHandle(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return errEpochOSLockHeld
		}
		return err
	}
}

func unlockEpochHandle(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
