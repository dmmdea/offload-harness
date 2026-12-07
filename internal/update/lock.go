package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Lock is <home>/update.lock: one update at a time per node, serialized via an
// OS kernel advisory lock (LockFileEx on Windows, flock on Unix) so concurrent
// runs cannot race on stale-lock breaks and crashed holders release immediately.
type Lock struct {
	path  string
	file  *os.File
	stamp string
}

var errUpdateLockHeld = errors.New("update lock held by another process")

// AcquireLock takes the per-node update lock. busy is true (with holder info)
// when another live run currently holds it.
func AcquireLock(home string) (l *Lock, busy bool, holder string, err error) {
	p := filepath.Join(home, "update.lock")
	if err := os.MkdirAll(home, 0o755); err != nil {
		return nil, false, "", err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, "", err
	}
	if lerr := tryLockUpdateHandle(f); lerr != nil {
		_ = f.Close()
		if errors.Is(lerr, errUpdateLockHeld) {
			b, _ := os.ReadFile(p)
			h := strings.TrimSpace(string(b))
			if h == "" {
				h = "another update process"
			}
			return nil, true, h, nil
		}
		return nil, false, "", lerr
	}
	stamp := fmt.Sprintf("%d %s", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintln(f, stamp)
	_ = f.Sync()
	return &Lock{path: p, file: f, stamp: stamp}, false, "", nil
}

// Release drops the OS advisory lock owned by this Lock handle and clears its
// holder line without unlinking a lock file another process may have opened.
func (l *Lock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Truncate(0)
	unlockUpdateHandle(l.file)
	_ = l.file.Close()
	l.file = nil
}
