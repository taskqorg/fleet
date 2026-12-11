package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDarwinDrainReapsPIDReusedByAnotherUser(t *testing.T) {
	child := exec.Command("/bin/sleep", "60")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	pid := child.Process.Pid
	oldLibproc, oldSysctl, oldProcesses := procPidinfo, sysctlKinfoProc, processes
	t.Cleanup(func() { procPidinfo, sysctlKinfoProc, processes = oldLibproc, oldSysctl, oldProcesses })
	// libproc's binding returns zero bytes on EPERM for another user's process.
	procPidinfo = func(int32, int32, uint64, *byte, int32) int32 { return 0 }
	processes = func() ([]proc, error) { return []proc{{pid: pid, stat: "S"}}, nil }

	for _, c := range []struct {
		name       string
		start      unix.Timeval
		err        error
		otherGroup bool
		reaped     bool
	}{
		{name: "reused PID", start: unix.Timeval{Sec: 1700000000, Usec: 2}, reaped: true},
		{name: "same incarnation", start: unix.Timeval{Sec: 1700000000, Usec: 1}},
		{name: "reused PID belongs to another group", start: unix.Timeval{Sec: 1700000000, Usec: 2}, otherGroup: true},
		{name: "unreadable start time", err: unix.EPERM},
	} {
		t.Run(c.name, func(t *testing.T) {
			sysctlKinfoProc = func(name string, args ...int) (*unix.KinfoProc, error) {
				if name != "kern.proc.pid" || len(args) != 1 || args[0] != pid {
					t.Fatalf("unexpected sysctl: %s %v", name, args)
				}
				if c.err != nil {
					return nil, c.err
				}
				info := &unix.KinfoProc{Proc: unix.ExternProc{P_pid: int32(pid), P_starttime: c.start}}
				info.Eproc.Pcred.P_ruid = uint32(os.Getuid()) + 1
				info.Eproc.Pgid = int32(pid)
				if c.otherGroup {
					info.Eproc.Pgid = int32(syscall.Getpgrp())
				}
				return info, nil
			}
			db := journal(t)
			defer db.Close()
			e := &executor{db: db, ex: db, root: t.TempDir()}
			if _, err := db.Exec("INSERT INTO commands(id,body,terminal) VALUES('cmd','{}',1)"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO launches(execution,command,session,grp) VALUES('run','cmd','session',?)", pid); err != nil {
				t.Fatal(err)
			}
			const oldIdentity = "1700000000-1"
			if _, err := db.Exec("INSERT INTO owned VALUES('run',?,?)", pid, oldIdentity); err != nil {
				t.Fatal(err)
			}
			wdir := workerDirFor(e.root, "run")
			if err := os.MkdirAll(wdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wdir, "owned.jsonl"), []byte(enc(M{"pid": pid, "identity": oldIdentity})+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wdir, "exit.json"), []byte(`{"processesUnresolved":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := e.reapOrphanedLaunches(); err != nil {
				t.Fatal(err)
			}
			for _, table := range []string{"launches", "owned"} {
				if empty := count(db, table) == 0; empty != c.reaped {
					t.Errorf("%s empty=%t, want %t", table, empty, c.reaped)
				}
			}
			if idle, err := e.activateIdle(context.Background()); err != nil || idle != c.reaped {
				t.Errorf("activateIdle=%t, want %t, err=%v", idle, c.reaped, err)
			}
		})
	}
}
