package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func scriptExecutor(t *testing.T) (*executor, string) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	db := journal(t)
	os.MkdirAll(filepath.Join(root, "spool"), 0o755)
	return &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}, root
}

func lastReceipt(e *executor, cid string) string {
	rs, _ := e.db.Query("SELECT body FROM outbox WHERE route='/api/hosts/receipts'")
	defer rs.Close()
	last := ""
	for rs.Next() {
		var b string
		rs.Scan(&b)
		if v := decM(b); jStr(v, "commandId") == cid {
			last = jStr(v, "status")
		}
	}
	return last
}

func settle(t *testing.T, e *executor, execution string) {
	for i := 0; i < 400; i++ {
		if err := e.tick(); err != nil {
			t.Fatal(err)
		}
		if _, ok := e.live[execution]; !ok {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("script did not settle")
}

// Requirement: an owned pid that is still running but whose identity cannot be read is unknown, never confirmed gone;
// only a pid missing from a new snapshot is gone (W3-3). Risk: a permission or transient read failure frees a session
// while its original process keeps running.
func TestIdentityReadFailureIsNotTermination(t *testing.T) {
	defer func(f func(int) (string, error)) { identity = f }(identity)
	identity = func(int) (string, error) { return "", errors.New("permission denied") }
	l := &live{owned: map[int]string{os.Getpid(): "x"}}
	if alive, err := l.aliveOwned(); err == nil || alive {
		t.Fatal("unreadable running process reported gone")
	}
	// A recorded pid no process holds any more is gone, with or without a readable identity.
	l = &live{owned: map[int]string{1<<22 + 7: "x"}}
	if alive, err := l.aliveOwned(); err != nil || alive {
		t.Fatal("a pid nobody holds is not reported gone", err)
	}
}

// Requirement: a signal that fails because the owned process exited between the check and the signal is not a cleanup
// failure; a live process with its recorded identity still is. Risk: a script that ends while being cleaned up is
// reported unknown (the CI flake of TestScriptOutputTimeoutAndGroupKill under -race).
func TestSignalRaceWithExit(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	me, err := identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !gone(cmd.Process.Pid, "x") || !gone(os.Getpid(), me+"-other") || gone(os.Getpid(), me) {
		t.Fatal("gone misjudged an exited, a reused or a live process")
	}
}
