package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Dirty worktree content, commits and published refs are distinct facts. An
// existing dirty file can change again without changing the file count.
func TestWorktreeObservationReadsGitEffects(t *testing.T) {
	repo, remote := t.TempDir(), t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Fleet Test", "-c", "user.email=fleet@example.invalid"}, args...)...)
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "Initial")
	git(remote, "init", "--bare", "-q")
	git(repo, "remote", "add", "origin", remote)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	start := observeRunWorktree(gitPath, repo, true, "start")
	if start.State != "observed" || *start.ChangedFiles != 0 || start.Pushed != nil {
		t.Fatalf("initial observation: %+v", start)
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "example.txt"), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("first draft\n")
	first := observeRunWorktree(gitPath, repo, true, "turn")
	write("revised draft\n")
	revised := observeRunWorktree(gitPath, repo, true, "turn")
	if first.State != "observed" || revised.State != "observed" || *first.Head != *start.Head || *first.ChangedFiles != 1 ||
		*revised.ChangedFiles != 1 || *revised.WorktreeDigest == *first.WorktreeDigest {
		t.Fatalf("edit observations: %+v %+v", first, revised)
	}
	git(repo, "add", "example.txt")
	git(repo, "commit", "-q", "-m", "Change")
	git(repo, "push", "-q", "-u", "origin", "main")
	exit := observeRunWorktree(gitPath, repo, true, "exit")
	if exit.State != "observed" || *exit.Head == *start.Head || *exit.ChangedFiles != 0 || exit.Pushed == nil || !*exit.Pushed {
		t.Fatalf("exit observation: %+v", exit)
	}
}

// The run worker starts with an empty environment. Its worktree samples must
// still run Git, or every agent run on every host reads as unobserved.
func TestWorkerObservesWorktreeWithoutPath(t *testing.T) {
	e, root := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid = "observed-run", "observe-cmd", "session"
	dir := e.commandDir(sid, "")
	repo := filepath.Join(root, "worktree")
	for _, d := range []string{dir, repo} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "-q", "--allow-empty", "-m", "Initial"}} {
		c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Fleet Test", "-c", "user.email=fleet@example.invalid"}, args...)...)
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
	}
	harness := filepath.Join(root, "fake-claude")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\"}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": M{"harness": "claude"}})
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	cmd := newCmd(harness, repo)
	l, err := e.spawnWorker(command, workerSpec{Kind: "harness", Execution: execution, CommandId: cid, Session: sid,
		DataDir: root, Dir: dir, Work: repo, Root: repo, Harness: "claude",
		CmdPath: cmd.Path, CmdArgs: cmd.Args, CmdDir: cmd.Dir, Profile: M{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.live[execution] = l
	t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	settle(t, e, execution)

	rows, err := e.db.Query(`SELECT json_extract(event.value,'$.data.phase'), json_extract(event.value,'$.data.state')
	 FROM outbox, json_each(body,'$.events') AS event
	 WHERE route='/api/hosts/events' AND json_extract(event.value,'$.type')='worktree.observation'`)
	if err != nil {
		t.Fatal(err)
	}
	samples := map[string]string{}
	for rows.Next() {
		var phase, state string
		if err := rows.Scan(&phase, &state); err != nil {
			t.Fatal(err)
		}
		samples[phase] = state
	}
	rows.Close()
	var exit string
	if err := e.db.QueryRow(`SELECT json_extract(body,'$.processClosed.data.worktreeObservation.state')
	 FROM outbox WHERE route='/api/hosts/receipts' AND json_extract(body,'$.commandId')=?`, cid).Scan(&exit); err != nil {
		t.Fatal(err)
	}
	if samples["start"] != "observed" || samples["turn"] != "observed" || exit != "observed" {
		t.Fatalf("worker samples = %v, exit = %q; want every phase observed", samples, exit)
	}
}
