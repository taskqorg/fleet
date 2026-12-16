package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"fleet/updatedrain"
)

func TestUpdateDrainReapsOrphanedLaunch(t *testing.T) {
	for _, name := range []string{"missing command", "terminal command", "open command", "live worker", "unresolved exit", "surviving MCP group", "unrecorded launch"} {
		t.Run(name, func(t *testing.T) {
			db := journal(t)
			defer db.Close()
			root, err := os.MkdirTemp("/tmp", "fleet-drain-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			t.Setenv("HOME", root)
			e := &executor{db: db, ex: db, root: root}
			insert := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if name != "missing command" {
				insert("INSERT INTO commands(id,body,terminal) VALUES('command','{}',?)", name != "open command")
			}
			insert("INSERT INTO launches(execution,command,session) VALUES('execution','command','session')")
			// No supported host assigns this PID or process group ID.
			const deadPID = 1 << 30
			if !errors.Is(syscall.Kill(deadPID, 0), syscall.ESRCH) {
				t.Fatal("fixture PID is not absent")
			}
			if name != "unrecorded launch" {
				insert("INSERT INTO owned VALUES('execution',?,'dead')", deadPID)
				insert("INSERT INTO mcp_groups VALUES('execution',?,'dead')", deadPID)
			}
			wdir := workerDirFor(root, "execution")
			if err := os.MkdirAll(wdir, 0o700); err != nil {
				t.Fatal(err)
			}
			write := func(file, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(wdir, file), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "terminal command":
				write("exit.json", `{"processesUnresolved":true}`)
			case "live worker":
				f, err := os.Create(filepath.Join(wdir, "worker.lock"))
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
					t.Fatal(err)
				}
			case "unresolved exit":
				write("exit.json", `{"processesUnresolved":true}`)
				id, err := identity(os.Getpid())
				if err != nil {
					t.Fatal(err)
				}
				write("owned.jsonl", enc(M{"pid": os.Getpid(), "identity": id})+"\n")
			case "surviving MCP group":
				// A surviving group still fences even if the recorded guardian died.
				insert("INSERT INTO mcp_groups VALUES('execution',?,'old guardian')", syscall.Getpgrp())
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := updatedrain.Listen(ctx, "executor", &e.updateDrain, e.updateIdle, e.activateIdle); err != nil {
				t.Fatal(err)
			}
			if idle, err := e.updateIdle(ctx); err != nil || idle {
				t.Fatalf("before drain: idle=%t, err=%v", idle, err)
			}
			conn, err := net.Dial("unix", filepath.Join(root, ".fleet-update", "executor.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			wire := bufio.NewReader(conn)
			if ack, err := wire.ReadString('\n'); err != nil || ack != "draining\n" {
				t.Fatalf("drain acknowledgement %q, err=%v", ack, err)
			}
			if err := e.tick(); err != nil {
				t.Fatal(err)
			}
			wantIdle := name == "missing command" || name == "terminal command"
			if idle, err := e.updateIdle(ctx); err != nil || idle != wantIdle {
				t.Fatalf("after tick: idle=%t, want %t, err=%v", idle, wantIdle, err)
			}
			if wantIdle {
				if result, err := wire.ReadString('\n'); err != nil || result != "ready\n" {
					t.Fatalf("drain result %q, err=%v", result, err)
				}
				for _, table := range []string{"launches", "owned", "mcp_groups"} {
					if n := count(db, table); n != 0 {
						t.Errorf("%s retains %d rows", table, n)
					}
				}
			}
		})
	}
}

func TestUpdateDrainReportsRepeatedOrphanedLaunch(t *testing.T) {
	db := journal(t)
	defer db.Close()
	e := &executor{db: db, ex: db, root: t.TempDir()}
	ctx := context.Background()
	pid := os.Getpid()
	id, err := identity(pid)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(run string) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO launches(execution,command,session) VALUES(?,'cmd','session')", run); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO owned VALUES(?,?,?)", run, pid, id); err != nil {
			t.Fatal(err)
		}
	}
	insert("abandoned")
	insert("unreadable")
	if _, err := db.Exec("UPDATE owned SET pid='corrupt' WHERE execution='unreadable'"); err != nil {
		t.Fatal(err)
	}
	insert("lock-error")
	wdir := workerDirFor(e.root, "lock-error")
	if err := os.MkdirAll(wdir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(wdir, "worker.lock")
	if err := os.Symlink("worker.lock", lockPath); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		finish := e.observeLaunchDrain(ctx)
		if n == 1 {
			insert("late")
			if err := os.Remove(lockPath); err != nil {
				t.Fatal(err)
			}
		}
		finish(ctx, true)
		detail := e.updateDrainBlocker(ctx, e.db)
		if (detail != nil) != (n >= 3) {
			t.Fatalf("attempt %d: unexpected blocker %v", n, detail)
		}
		if n >= 3 && (!strings.Contains(*detail, "Launch abandoned") ||
			strings.Count(*detail, fmt.Sprintf("PIDs [%d]", pid)) != 3*n-8 ||
			strings.Contains(*detail, "Launch late") != (n == 4) ||
			strings.Contains(*detail, "Launch lock-error") != (n == 4)) {
			t.Fatalf("attempt %d: wrong launch or PID evidence: %s", n, *detail)
		}
		if n == 3 {
			if !strings.Contains(*detail, "Launch unreadable still blocks the executor update after three drain timeouts. Recorded PID details unavailable.") {
				t.Fatalf("attempt %d: missing unavailable PID evidence: %s", n, *detail)
			}
			dir := workerDirFor(e.root, "unreadable")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "owned.jsonl"), []byte(enc(M{"pid": pid, "identity": id})+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if n == 4 && !strings.Contains(*detail, "Launch unreadable still blocks the executor update after three drain timeouts. Some recorded PID details are unavailable. "+fmt.Sprintf("Unresolved PIDs [%d].", pid)) {
			t.Fatalf("attempt %d: missing readable PID evidence: %s", n, *detail)
		}
	}
	if err := e.release("abandoned"); err != nil {
		t.Fatal(err)
	}
	if detail := e.updateDrainBlocker(ctx, e.db); detail == nil || strings.Contains(*detail, "Launch abandoned") || !strings.Contains(*detail, "Launch late") {
		t.Fatalf("wrong remaining blocker: %v", detail)
	}
	for _, run := range []string{"late", "lock-error", "unreadable"} {
		if err := e.release(run); err != nil {
			t.Fatal(err)
		}
	}
	if detail := e.updateDrainBlocker(ctx, e.db); detail == nil || *detail != "" {
		t.Fatalf("removed launch still blocks: %v", detail)
	}
}

func TestPollSignal(t *testing.T) {
	for _, c := range []struct {
		a    answer
		ok   bool
		perr string
	}{
		{answer{kind: answerOK, status: 200}, true, ""},
		{answer{kind: answerRetry}, false, "network"},
		{answer{kind: answerEdge, status: 302}, false, "network"},
		{answer{kind: answerRetry, status: 503}, false, "http-503"},
		{answer{kind: answerEdge, status: 401}, false, "http-401"},
	} {
		if ok, perr := pollSignal(c.a); ok != c.ok || perr != c.perr {
			t.Errorf("%+v: %v %q", c.a, ok, perr)
		}
	}
}

func TestUpdateSignalWrittenOnChange(t *testing.T) {
	root := t.TempDir()
	lastSignal = nil
	t.Cleanup(func() { lastSignal = nil })
	file := filepath.Join(root, "update", "update.json")
	target := "1.261112.0"
	s := updateSignal{Target: &target, AutoUpdate: "on", Running: "1.261111.0", PollOk: true}
	if err := writeUpdateSignal(root, s); err != nil {
		t.Fatal(err)
	}
	os.Remove(file)
	same := "1.261112.0"
	s.Target = &same
	writeUpdateSignal(root, s)
	if _, err := os.Stat(file); err == nil {
		t.Fatal("rewritten without a change")
	}
	s.PollOk, s.PollError = pollFields(answer{kind: answerRetry})
	writeUpdateSignal(root, s)
	if _, err := os.Stat(file); err != nil {
		t.Fatal("not written on change")
	}
}

func TestLocalUpdateState(t *testing.T) {
	root := t.TempDir()
	if st := localUpdateState(root); st.Last != nil || st.FirstExecutorProbe != nil {
		t.Fatal("no state file")
	}
	os.MkdirAll(filepath.Join(root, "update"), 0o700)
	file := filepath.Join(root, "update", "update-state.json")
	for _, c := range []struct {
		probe string
		known bool
	}{
		{`null`, false},
		{`{"release":"1.261111.0","attemptAt":1,"at":"invalid","outcome":"poll-ok"}`, false},
		{`{"release":"1.261111.0","attemptAt":1,"at":2,"outcome":"poll-ok"}`, true},
	} {
		if err := os.WriteFile(file, []byte(`{"last":{"version":"1.261111.0","state":"ok","at":"x"},"firstExecutorProbe":`+c.probe+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		st := localUpdateState(root)
		if st.Last == nil || st.Last.State != "ok" || st.Last.Version != "1.261111.0" || (st.FirstExecutorProbe != nil) != c.known {
			t.Fatalf("update state for probe %s: %+v", c.probe, st)
		}
	}
}

// A running turn lives in a detached worker and must not hold in-place replacement; work a restart would lose must.
func TestActivateIdleKeepsLiveRuns(t *testing.T) {
	const open = `{"executionId":"execution"}`
	for _, c := range []struct {
		name              string
		command           string // "" for no command row
		terminal          bool
		launch, worker    bool
		extra             string
		activate, restart bool
	}{
		{name: "running turn", command: open, launch: true, worker: true, activate: true},
		{name: "turn finished, worker still up", command: open, terminal: true, launch: true, worker: true, activate: true},
		{name: "undelivered events of a running turn", command: open, launch: true, worker: true, extra: "INSERT INTO outbox(route,body) VALUES('/events','{}')", activate: true},
		{name: "command still preparing", command: open},
		{name: "worker gone", command: open, launch: true},
		{name: "launch without command", launch: true, worker: true},
		{name: "required transfer", command: open, launch: true, worker: true, extra: "INSERT INTO transfers(id,kind,body,created_at) VALUES('t','artifact','{}',0)"},
		{name: "nothing open", activate: true, restart: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := journal(t)
			defer db.Close()
			root, err := os.MkdirTemp("/tmp", "fleet-activate-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			t.Setenv("HOME", root)
			e := &executor{db: db, ex: db, root: root}
			insert := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if c.command != "" {
				insert("INSERT INTO commands(id,body,terminal) VALUES('command',?,?)", c.command, c.terminal)
			}
			if c.launch {
				insert("INSERT INTO launches(execution,command,session) VALUES('execution','command','session')")
				wdir := workerDirFor(root, "execution")
				if err := os.MkdirAll(wdir, 0o700); err != nil {
					t.Fatal(err)
				}
				f, err := os.Create(filepath.Join(wdir, "worker.lock"))
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if c.worker {
					if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
						t.Fatal(err)
					}
				}
			}
			if c.extra != "" {
				insert(c.extra)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if got, err := e.activateIdle(ctx); err != nil || got != c.activate {
				t.Errorf("activateIdle=%t, want %t, err=%v", got, c.activate, err)
			}
			if got, err := e.updateIdle(ctx); err != nil || got != c.restart {
				t.Errorf("updateIdle=%t, want %t, err=%v", got, c.restart, err)
			}
			if err := updatedrain.Listen(ctx, "executor", &e.updateDrain, e.updateIdle, e.activateIdle); err != nil {
				t.Fatal(err)
			}
			if !c.activate || c.restart {
				return
			}
			// The activation lease seals with the turn still running; the restart lease does not.
			conn, err := net.Dial("unix", filepath.Join(root, ".fleet-update", "activate.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			wire := bufio.NewReader(conn)
			if ack, err := wire.ReadString('\n'); err != nil || ack != "draining\n" {
				t.Fatalf("drain acknowledgement %q, err=%v", ack, err)
			}
			if result, err := wire.ReadString('\n'); err != nil || result != "ready\n" {
				t.Fatalf("drain result %q, err=%v", result, err)
			}
			if !e.updateDrain.CanSelfExec() {
				t.Error("sealed activation lease does not permit self-exec")
			}
		})
	}
}
