//go:build unix

package obs

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// lockWait bounds the wait for a spool lock: a holder that is stuck never stops a writer.
const lockWait = time.Second

// LockSpool takes the lock that writers and the reader of a spool directory share. Each holds it for one short file step,
// so a busy lock is waited for: without that, a span written beside another was lost. nil after lockWait.
func LockSpool(dir string) *os.File {
	if dir == "" {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(dir, "span.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	for deadline := time.Now().Add(lockWait); ; time.Sleep(200 * time.Microsecond) {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return lock
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) || time.Now().After(deadline) {
			lock.Close()
			return nil
		}
	}
}
