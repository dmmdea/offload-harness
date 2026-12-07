//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package update

import "os"

func tryLockUpdateHandle(*os.File) error { return nil }
func unlockUpdateHandle(*os.File)        {}
