//go:build unix

package obs

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// LockSpool takes the lock that writers and the reader of a spool directory share; nil when it is busy.
func LockSpool(dir string) *os.File {
	if dir == "" {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(dir, "span.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return nil
	}
	return lock
}
