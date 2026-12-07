//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package gpulease

import "os"

func tryLockEpochHandle(*os.File) error { return nil }
func unlockEpochHandle(*os.File)        {}
