package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fetchOriginBranch (the startFromOrigin baseRef path that failed 31 Windows preparations) repairs a broken local ref
// like gitFetchBase: origin/main arrives, the broken ref stays as it was.
func TestFetchOriginBranchBrokenLocalRef(t *testing.T) {
	_, top, want, broken, bad := brokenSetup(t, "origin.git", "../origin.git")
	skipIfTolerant(t, top)
	if err := fetchOriginBranch(top, proj(map[string]any{}), "main"); err != nil {
		t.Fatalf("fetchOriginBranch: %v", err)
	}
	if got := runGit(t, top, "rev-parse", "refs/remotes/origin/main"); got != want {
		t.Fatalf("origin/main = %s, want %s", got, want)
	}
	brokenUnchanged(t, broken, bad)
}

// The Windows case: an unclean shutdown kept a new branch ref and emptied the loose object of the fetched commit it
// names. The plain fetch fails; fetchOriginBranch still brings the next origin/main in and reads its history.
func TestFetchOriginBranchEmptyLooseObject(t *testing.T) {
	root := t.TempDir()
	origin, top, seed := filepath.Join(root, "origin.git"), filepath.Join(root, "top"), filepath.Join(root, "seed")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	runGit(t, root, "clone", "-q", origin, seed)
	commit := func(name string) string {
		os.WriteFile(filepath.Join(seed, name), []byte(name), 0o644)
		runGit(t, seed, "add", name)
		runGit(t, seed, "commit", "-qm", name)
		runGit(t, seed, "push", "-q", "origin", "HEAD:main")
		return runGit(t, seed, "rev-parse", "HEAD")
	}
	commit("a")
	runGit(t, root, "clone", "-q", origin, top)
	lost := commit("b")
	runGit(t, top, "fetch", "-q", "origin") // small fetch: unpacked into loose objects
	runGit(t, top, "branch", "fleet/x", lost)
	object := filepath.Join(top, ".git", "objects", lost[:2], lost[2:])
	if err := os.Chmod(object, 0o644); err != nil {
		t.Fatalf("fetched commit is not loose: %v", err)
	}
	if err := os.Truncate(object, 0); err != nil {
		t.Fatal(err)
	}
	want := commit("c")
	if exec.Command("git", "-C", top, "fetch", "--quiet", "origin").Run() == nil {
		t.Skip("this git tolerates an empty loose object")
	}
	if err := fetchOriginBranch(top, proj(map[string]any{}), "main"); err != nil {
		t.Fatalf("fetchOriginBranch: %v", err)
	}
	if got := runGit(t, top, "rev-parse", "refs/remotes/origin/main"); got != want {
		t.Fatalf("origin/main = %s, want %s", got, want)
	}
	if got := runGit(t, top, "rev-list", "--count", want); got != "3" {
		t.Fatalf("history of origin/main = %s commits, want 3", got)
	}
	if got := runGit(t, top, "rev-parse", "refs/heads/fleet/x"); got != lost {
		t.Fatalf("damaged branch moved to %s", got)
	}
}

// A fetch that fails for another reason (no such remote branch) is reported as before, without an isolated re-fetch.
func TestFetchOriginBranchOtherFailureUnchanged(t *testing.T) {
	_, top, _, _, _ := brokenSetup(t, "origin.git", "../origin.git")
	os.RemoveAll(filepath.Join(top, ".git", "refs", "heads", "fleet"))
	err := fetchOriginBranch(top, proj(map[string]any{}), "absent")
	if err == nil || strings.Contains(err.Error(), "isolated") {
		t.Fatalf("fetchOriginBranch(absent) = %v, want the plain fetch failure", err)
	}
}

// Executor Git fsyncs loose objects and refs, so a host crash cannot keep a ref and lose its object.
func TestExecutorGitFsyncsObjects(t *testing.T) {
	if !slices.Contains(hardenedGit("status").Args, "core.fsync=committed") {
		t.Fatalf("hardenedGit args lack core.fsync=committed: %v", hardenedGit("status").Args)
	}
	c := cleanCmd("git", "status")
	gitApply(c, nil)
	if !slices.Contains(c.Env, "GIT_CONFIG_KEY_2=core.fsync") || !slices.Contains(c.Env, "GIT_CONFIG_VALUE_2=committed") || !slices.Contains(c.Env, "GIT_CONFIG_COUNT=3") {
		t.Fatalf("gitApply env lacks core.fsync=committed: %v", c.Env)
	}
	out, err := c.Output()
	_ = out
	if err != nil && !strings.Contains(err.Error(), "exit status") {
		t.Fatal(err)
	}
}
