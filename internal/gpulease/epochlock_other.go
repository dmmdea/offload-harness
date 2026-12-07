//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package gpulease

import "os"

const epochLockHasKernelLock = false

func tryLockEpochHandle(*os.File) error { return nil }
func unlockEpochHandle(*os.File)        {}
