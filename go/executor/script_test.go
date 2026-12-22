package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// Requirement: a launch whose process identity was never recorded survives restart and refuses its session until an
// explicit stop (W3-1). Risk: a surviving paid process keeps writing while the same session is admitted again.
func TestLaunchWindowKeepsSessionUntilStop(t *testing.T) {
	e, root := scriptExecutor(t)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.db.Exec("INSERT INTO commands(id,body,terminal) VALUES('c20','{}',1)")
	must(err)
	must(e.launch("x20", "c20", "s20"))
	must(os.MkdirAll(filepath.Join(root, "runs"), 0o700))
	must(os.WriteFile(filepath.Join(root, "runs", "x20.env"), []byte("FLEET_RUN_TOKEN=t\n"), 0o600))
	must(e.reconcile())
	must(e.run(M{"id": "c21", "executionId": "x21", "sessionId": "s20", "kind": "start", "payload": M{}}))
	if count(e.db, "launches") != 1 || lastReceipt(e, "c21") != "failed" || !exists(filepath.Join(root, "runs", "x20.env")) {
		t.Fatal("launch window released or its session admitted")
	}
	// A stop naming another session does not release it.
	must(e.run(M{"id": "c22", "executionId": "x20", "sessionId": "s99", "kind": "stop", "payload": M{}}))
	if count(e.db, "launches") != 1 {
		t.Fatal("a stop for another session released the launch window")
	}
	must(e.run(M{"id": "c23", "executionId": "x20", "sessionId": "s20", "kind": "stop", "payload": M{}}))
	if count(e.db, "launches") != 0 || lastReceipt(e, "c23") != "unknown" || exists(filepath.Join(root, "runs", "x20.env")) {
		t.Fatal("stop did not release the launch window as unknown")
	}
}

func assertScriptStagingGone(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"input", "output"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("run staging %s was not removed: %v", name, err)
		}
	}
}

// An unresolved process may still use its staging. Keep the files and ownership
// fence even when the worker can report that its result is unknown.
func TestPersonalScriptPreservesUnconfirmedStaging(t *testing.T) {
	e, root := scriptExecutor(t)
	const execution, cid = "unconfirmed-script", "unconfirmed-cmd"
	body := enc(M{"id": cid, "executionId": execution, "kind": "script", "payload": M{"command": "true", "project": M{"data": "personal"}}})
	if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cid, body); err != nil {
		t.Fatal(err)
	}
	if err := e.launch(execution, cid, execution); err != nil {
		t.Fatal(err)
	}
	dir := e.sessionDir(execution)
	for _, name := range []string{"input", "output"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "fixture"), []byte("invented"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wdir := workerDirFor(root, execution)
	if err := os.MkdirAll(wdir, 0o700); err != nil {
		t.Fatal(err)
	}
	exit := workerExit{Status: "unknown", Seq: 5, CleanupUnknown: true}
	if err := os.WriteFile(filepath.Join(wdir, "exit.json"), []byte(enc(exit)), 0o600); err != nil {
		t.Fatal(err)
	}
	e.live[execution] = &live{command: commandOf(body), worker: &liveWorker{dir: wdir}}
	settle(t, e, execution)
	if got := lastReceipt(e, cid); got != "unknown" || count(e.db, "launches") != 1 || count(e.db, "transfers") != 1 {
		t.Fatalf("uncertain exit: receipt=%q launches=%d uploads=%d", got, count(e.db, "launches"), count(e.db, "transfers"))
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if !e.sessionBusy(execution) || len(e.live) != 0 {
		t.Fatal("restart lost the staging fence or reattached a reported exit")
	}
	for _, name := range []string{"input", "output"} {
		if !exists(filepath.Join(dir, name, "fixture")) {
			t.Errorf("unconfirmed %s staging removed", name)
		}
	}
}

// Recovery distinguishes interrupted staging from a worker that may have started.
func TestPersonalScriptReconcilesInterruptedPreparation(t *testing.T) {
	e, _ := scriptExecutor(t)
	const execution, cid = "interrupted-prep", "interrupted-cmd"
	body := enc(M{"id": cid, "executionId": execution, "kind": "script", "payload": M{"command": "true", "project": M{"data": "personal"}}})
	if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cid, body); err != nil {
		t.Fatal(err)
	}
	dir := e.sessionDir(execution)
	if err := os.MkdirAll(filepath.Join(dir, "input"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "input", "fixture"), []byte("invented"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := lastReceipt(e, cid); got != "failed" {
		t.Fatalf("interrupted preparation receipt = %q", got)
	}
	assertScriptStagingGone(t, dir)
}

// A dead worker without an exit cannot prove the script's result. The
// staging hold must still let startup remove resolved process-owned files.
func TestPersonalScriptResolvedProcessCleanupKeepsStaging(t *testing.T) {
	e, root := scriptExecutor(t)
	const execution, cid = "resolved-process", "resolved-cmd"
	body := enc(M{"id": cid, "executionId": execution, "kind": "script", "payload": M{"command": "true", "project": M{"data": "personal"}}})
	if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cid, body); err != nil {
		t.Fatal(err)
	}
	if err := e.launch(execution, cid, execution); err != nil {
		t.Fatal(err)
	}
	if err := e.own(execution, &live{owned: map[int]string{1<<22 + 7: "fixture-dead"}}); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(e.sessionDir(execution), "input")
	runTmp := runTempDir(root, execution)
	runFiles := filepath.Join(root, "runs")
	for _, dir := range []string{staging, runTmp, runFiles} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runFile := filepath.Join(runFiles, execution+".env")
	if err := os.WriteFile(runFile, []byte("invented fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := lastReceipt(e, cid); got != "unknown" || count(e.db, "launches") != 0 || exists(runTmp) || exists(runFile) {
		t.Fatalf("process cleanup: receipt=%q launches=%d tmp=%t run-file=%t", got, count(e.db, "launches"), exists(runTmp), exists(runFile))
	}
	sweepSessions([]string{e.sessions}, e.sessionCleanupBlock, 24*time.Hour, time.Now().Add(48*time.Hour), nil)
	if !exists(staging) {
		t.Fatal("resolved process cleanup lost unconfirmed staging")
	}
}

// Requirement: automatic output collection uploads only regular single-link files inside the output folder, the same
// policy as artifact_save (K2-7, K2-8). Risk: a hard link or a link at any level uploads bytes from outside the working area.
func TestOutputCollectionSkipsLinks(t *testing.T) {
	e, root := scriptExecutor(t)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	out, outside := filepath.Join(root, "s", "output"), filepath.Join(root, "secret")
	must(os.MkdirAll(filepath.Join(out, "sub"), 0o755))
	must(os.MkdirAll(outside, 0o755))
	must(os.WriteFile(filepath.Join(outside, "key"), []byte("k"), 0o600))
	must(os.WriteFile(filepath.Join(out, "sub", "a.txt"), []byte("a"), 0o644))
	must(os.Link(filepath.Join(outside, "key"), filepath.Join(out, "hard")))
	must(os.Symlink(outside, filepath.Join(out, "dir")))
	must(os.Symlink(filepath.Join(outside, "key"), filepath.Join(out, "file")))
	var declared []string
	must(e.artifacts(filepath.Join(root, "s"), []string{"output"}, "x1", &declared))
	if strings.Join(declared, ",") != "sub/a.txt" || count(e.db, "transfers") != 1 {
		t.Fatalf("declared %v", declared)
	}
	// The output folder itself swapped for a link: refused, nothing read through it.
	must(os.Symlink(outside, filepath.Join(root, "s", "linked")))
	if err := e.artifacts(filepath.Join(root, "s"), []string{"linked"}, "x2", &declared); err == nil {
		t.Fatal("linked output folder collected")
	}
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
