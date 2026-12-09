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

	start := observeRunWorktree(repo, true, "start")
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
	first := observeRunWorktree(repo, true, "turn")
	write("revised draft\n")
	revised := observeRunWorktree(repo, true, "turn")
	if first.State != "observed" || revised.State != "observed" || *first.Head != *start.Head || *first.ChangedFiles != 1 ||
		*revised.ChangedFiles != 1 || *revised.WorktreeDigest == *first.WorktreeDigest {
		t.Fatalf("edit observations: %+v %+v", first, revised)
	}
	git(repo, "add", "example.txt")
	git(repo, "commit", "-q", "-m", "Change")
	git(repo, "push", "-q", "-u", "origin", "main")
	exit := observeRunWorktree(repo, true, "exit")
	if exit.State != "observed" || *exit.Head == *start.Head || *exit.ChangedFiles != 0 || exit.Pushed == nil || !*exit.Pushed {
		t.Fatalf("exit observation: %+v", exit)
	}
}
