package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Requirement: Working areas in docs/execution-continuity.md. A missing Git worktree
// can still reserve the session branch and hold its only staged copy.
func TestNativeStartProtectsWorktreeRegistration(t *testing.T) {
	e, root := scriptExecutor(t)
	defer e.db.Close()
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := hardenedGit(append([]string{"-C", dir, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %v failed: %v", args[0], err)
		}
		return string(out)
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "codex-fixture")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := mustWriteCleanup(t, filepath.Join(root, "accounts.json"), enc(M{"fixture": M{
		"harness": "codex", "home": home, "nativeHome": home, "executable": harness,
	}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_PROJECT_ROOTS", repo)

	start := func(t *testing.T, id, session, want string) {
		t.Helper()
		payload := M{"workingDirectory": repo, "model": "gpt-6.1-sol", "effort": "low",
			"account": "fixture", "text": "fixture", "project": M{"scripts": M{"setup": "exit 42"}}}
		if err := e.run(M{"id": id, "executionId": id, "sessionId": session, "kind": "start", "payload": payload}); err != nil {
			t.Fatal(err)
		}
		got := failureReasons(t, e, id)
		if !slices.Equal(got, []string{want}) || lastReceipt(e, id) != "failed" || len(e.live) != 0 {
			t.Fatalf("want preparation failure %q before launch, got %q", want, got)
		}
	}
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct {
		name, want                string
		missing, locked, intended bool
	}{
		{name: "missing-legacy", missing: true, want: "worktree-registration-prunable: Git still reserves the session branch. Restore the registered worktree or verify recovery of its files and Git state before releasing the registration"},
		{name: "locked-missing", missing: true, locked: true, want: "worktree-registration-locked: Git protects the session branch with a worktree lock"},
		{name: "live", want: "worktree-registration-in-use: Git already registers the session branch"},
		{name: "registered-target", intended: true, want: "worktree-registration-prunable: Git still reserves the intended workspace. Restore the registered worktree or verify recovery of its files and Git state before releasing the registration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(e.commandDir(tc.name, ""), "worktree")
			legacy := filepath.Join(t.TempDir(), "legacy\nworktree")
			branch := "fleet/" + tc.name
			if tc.intended {
				legacy = target
				branch = "fixture/registered-at-target"
			}
			git(repo, "worktree", "add", "-qb", branch, legacy)
			git(legacy, "commit", "-q", "--allow-empty", "-m", "session commit")
			source := "staged-content"
			mustWriteCleanup(t, filepath.Join(legacy, source), "invented staged bytes")
			git(legacy, "add", source)
			mustWriteCleanup(t, filepath.Join(legacy, source), "invented working bytes")
			index := strings.TrimSuffix(git(legacy, "rev-parse", "--path-format=absolute", "--git-path", "index"), "\n")
			if tc.locked {
				git(repo, "worktree", "lock", "--reason", "invented lock\nreason", legacy)
			}
			kept := legacy
			if tc.missing {
				kept = legacy + ".retained"
				if err := os.Rename(legacy, kept); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intended {
				if err := os.Remove(filepath.Join(legacy, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			list := git(repo, "worktree", "list", "--porcelain", "-z")
			if (tc.missing && !tc.locked || tc.intended) && !strings.Contains(list, "\x00prunable gitdir file points to non-existent location\x00") {
				t.Fatal("fixture registration was not marked prunable")
			}
			refs := git(repo, "show-ref")
			staged := read(t, index)
			start(t, tc.name, tc.name, tc.want)
			if git(repo, "show-ref") != refs || git(repo, "worktree", "list", "--porcelain", "-z") != list ||
				!bytes.Equal(read(t, index), staged) || string(read(t, filepath.Join(kept, source))) != "invented working bytes" {
				t.Fatal("preparation changed the preserved Git or working state")
			}
			if exists(target) != tc.intended {
				t.Fatal("preparation changed the intended worktree path")
			}
		})
	}

	// A separate session can check out its branch while unrelated stale and locked registrations remain.
	git(repo, "branch", "fleet/control")
	start(t, "control", "control", "setup-failed")
	if got := git(filepath.Join(e.commandDir("control", ""), "worktree"), "symbolic-ref", "HEAD"); got != "refs/heads/fleet/control\n" {
		t.Fatal("normal branched preparation did not reach setup")
	}
}

// failureReasons: the preparation.failed reasons the executor queued for an execution.
func failureReasons(t *testing.T, e *executor, execution string) []string {
	t.Helper()
	rows, err := e.db.Query("SELECT body FROM outbox WHERE route='/api/hosts/events'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		rows.Scan(&raw)
		b := decM(raw)
		if jStr(b, "executionId") != execution {
			continue
		}
		for _, ev := range jArr(b, "events") {
			if jStr(ev, "type") == "preparation.failed" {
				out = append(out, jStr(ev, "data", "reason"))
			}
		}
	}
	return out
}

// Risk: a registry executable that is gone fails cmd.Start, and the execution failed with no reason (windows, 2026-11-17).
func TestStartMissingExecutableSaysWhy(t *testing.T) {
	e, _ := scriptExecutor(t)
	home, accountHome := t.TempDir(), t.TempDir()
	os.Chmod(home, 0o700)
	os.Chmod(accountHome, 0o700)
	gone := filepath.Join(t.TempDir(), "codex")
	registry := filepath.Join(t.TempDir(), "registry.json")
	os.WriteFile(registry, []byte(enc(M{"fixture": M{"harness": "codex", "home": home, "nativeHome": accountHome, "executable": gone}})), 0o600)
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	payload := M{"agentConfig": M{"id": "baseline", "model": "gpt-6.1-sol", "effort": "low", "instructions": "profile", "mcpServers": []any{}, "fleetTools": false, "collaborationTools": false}, "model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "hi"}
	c := M{"id": "gone-cmd", "executionId": "gone-execution", "sessionId": "gone-session", "kind": "start", "payload": payload}
	if err := e.start(typedCommand(c), "gone-cmd", "gone-execution", "gone-session", payload, ""); err != nil {
		t.Fatal(err)
	}
	if len(e.live) != 0 || lastReceipt(e, "gone-cmd") != "failed" {
		t.Fatal("start did not fail")
	}
	reasons := failureReasons(t, e, "gone-execution")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "harness did not start: ") || !strings.Contains(reasons[0], gone) {
		t.Fatalf("reasons %q", reasons)
	}
}

// Risk: a start whose run returns an error before the harness (here the session directory is not writable) failed with
// no reason; a teardown that errors stays without one, since its execution is the turn's.
func TestRunErrorBeforeHarnessSaysWhy(t *testing.T) {
	e, root := scriptExecutor(t)
	session := "locked-session"
	dir := filepath.Join(root, "sessions", session)
	os.MkdirAll(dir, 0o755)
	os.Chmod(dir, 0o500)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	c := M{"id": "locked-cmd", "executionId": "locked-execution", "sessionId": session, "kind": "start", "payload": M{"harness": "codex", "text": "hi"}}
	if err := e.runOrFail(c); err != nil {
		t.Fatal(err)
	}
	if lastReceipt(e, "locked-cmd") != "failed" {
		t.Fatal("start did not fail")
	}
	reasons := failureReasons(t, e, "locked-execution")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "executor error before the harness started: ") {
		t.Fatalf("reasons %q", reasons)
	}
	// The same command again is a duplicate: no second failure.
	if err := e.runOrFail(c); err != nil {
		t.Fatal(err)
	}
	if n := len(failureReasons(t, e, "locked-execution")); n != 1 {
		t.Fatalf("%d failures after a duplicate", n)
	}
}
