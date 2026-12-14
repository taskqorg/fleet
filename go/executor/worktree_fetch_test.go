package main

import (
	"fleet/contract"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always"}, args...)...)
	c.Dir = dir
	o, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, o)
	}
	return strings.TrimSpace(string(o))
}

// A local branch ref whose object is missing breaks a plain fetch; gitFetch still brings origin/main in and leaves the
// broken ref, its branch and the objects untouched.
func TestGitFetchBrokenLocalRef(t *testing.T) {
	root := t.TempDir()
	origin, top := filepath.Join(root, "origin.git"), filepath.Join(root, "top")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	runGit(t, root, "clone", "-q", origin, seed)
	os.WriteFile(filepath.Join(seed, "a"), []byte("1"), 0o644)
	runGit(t, seed, "add", "a")
	runGit(t, seed, "commit", "-qm", "one")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")
	runGit(t, root, "clone", "-q", origin, top)

	os.WriteFile(filepath.Join(seed, "b"), []byte("2"), 0o644)
	runGit(t, seed, "add", "b")
	runGit(t, seed, "commit", "-qm", "two")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")
	want := runGit(t, seed, "rev-parse", "HEAD")

	runGit(t, top, "remote", "set-url", "origin", "../origin.git") // relative origin

	broken := filepath.Join(top, ".git", "refs", "heads", "fleet", "x")
	bad := strings.Repeat("ab", 20)
	os.MkdirAll(filepath.Dir(broken), 0o755)
	os.WriteFile(broken, []byte(bad+"\n"), 0o644)

	pre := exec.Command("git", "-C", top, "fetch", "--quiet", "origin")
	if pre.Run() == nil {
		t.Skip("this git tolerates a broken local ref; nothing to repair")
	}
	ref, ok := gitFetchBase(top, proj(map[string]any{}), nil, false, "main")
	if !ok || ref != want {
		t.Fatalf("gitFetch = %q %v, want %q", ref, ok, want)
	}
	runGit(t, top, "cat-file", "-e", want+"^{commit}")
	if b, _ := os.ReadFile(broken); strings.TrimSpace(string(b)) != bad {
		t.Fatalf("broken ref changed: %q", b)
	}
}

func TestGitFetchHealthy(t *testing.T) {
	root := t.TempDir()
	origin, top := filepath.Join(root, "origin.git"), filepath.Join(root, "top")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	runGit(t, root, "clone", "-q", origin, seed)
	os.WriteFile(filepath.Join(seed, "a"), []byte("1"), 0o644)
	runGit(t, seed, "add", "a")
	runGit(t, seed, "commit", "-qm", "one")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")
	runGit(t, root, "clone", "-q", origin, top)
	if ref, ok := gitFetchBase(top, proj(map[string]any{}), nil, false, "main"); !ok || ref != "origin/main" {
		t.Fatalf("gitFetch = %q %v", ref, ok)
	}
}

// brokenSetup builds origin (bare) + top clone with a newer commit on origin, a broken local ref and the given origin url.
func brokenSetup(t *testing.T, originName, url string) (root, top, want, broken, bad string) {
	t.Helper()
	root = t.TempDir()
	origin := filepath.Join(root, originName)
	top = filepath.Join(root, "top")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	runGit(t, root, "clone", "-q", origin, seed)
	os.WriteFile(filepath.Join(seed, "a"), []byte("1"), 0o644)
	runGit(t, seed, "add", "a")
	runGit(t, seed, "commit", "-qm", "one")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")
	runGit(t, root, "clone", "-q", origin, top)
	os.WriteFile(filepath.Join(seed, "b"), []byte("2"), 0o644)
	runGit(t, seed, "add", "b")
	runGit(t, seed, "commit", "-qm", "two")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")
	want = runGit(t, seed, "rev-parse", "HEAD")
	runGit(t, top, "remote", "set-url", "origin", url)
	broken = filepath.Join(top, ".git", "refs", "heads", "fleet", "x")
	bad = strings.Repeat("ab", 20)
	os.MkdirAll(filepath.Dir(broken), 0o755)
	os.WriteFile(broken, []byte(bad+"\n"), 0o644)
	return
}

func startFromOrigin() contract.ProjectContext {
	return proj(map[string]any{"worktree": map[string]any{"startFromOrigin": true}, "repos": []any{map[string]any{"defaultBranch": "main"}}})
}

func runWorktree(t *testing.T, root, top string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	w, _, _, ok, err := worktree(dir, "s1", top, true, []string{root}, nil, startFromOrigin(), "", false, false, false)
	if err != nil || !ok {
		t.Fatalf("worktree: ok=%v err=%v", ok, err)
	}
	return runGit(t, w, "rev-parse", "HEAD"), nil
}

func brokenUnchanged(t *testing.T, broken, bad string) {
	t.Helper()
	if b, _ := os.ReadFile(broken); strings.TrimSpace(string(b)) != bad {
		t.Fatalf("broken ref changed: %q", b)
	}
}

func skipIfTolerant(t *testing.T, top string) {
	if exec.Command("git", "-C", top, "fetch", "--quiet", "--no-prune", "origin").Run() == nil {
		t.Skip("this git tolerates a broken local ref")
	}
}

func TestWorktreeBrokenRefRelativeOrigin(t *testing.T) {
	root, top, want, broken, bad := brokenSetup(t, "origin.git", "../origin.git")
	skipIfTolerant(t, top)
	if got, _ := runWorktree(t, root, top); got != want {
		t.Fatalf("base = %s, want %s", got, want)
	}
	brokenUnchanged(t, broken, bad)
}

func TestWorktreeBrokenRefColonOrigin(t *testing.T) {
	root, top, want, broken, bad := brokenSetup(t, "origin:archive.git", "../origin:archive.git")
	runGit(t, top, "remote", "set-url", "origin", "./../origin:archive.git")
	skipIfTolerant(t, top)
	if got, _ := runWorktree(t, root, top); got != want {
		t.Fatalf("base = %s, want %s", got, want)
	}
	brokenUnchanged(t, broken, bad)
}

// An scp-style origin is never mapped to a local path: even though a directory of that name exists, the fetch targets
// the host, fails, and the worktree falls back to HEAD.
func TestWorktreeBrokenRefScpOriginNotLocal(t *testing.T) {
	root, top, want, broken, bad := brokenSetup(t, "origin.git", "git@127.0.0.1.invalid:origin.git")
	runGit(t, root, "clone", "-q", "--bare", filepath.Join(root, "origin.git"), filepath.Join(top, "git@127.0.0.1.invalid:origin.git")) // fetchable local lookalike must not be used
	skipIfTolerant(t, top)
	got, _ := runWorktree(t, root, top)
	if got == want {
		t.Fatalf("base reached origin content through a local path")
	}
	brokenUnchanged(t, broken, bad)
}

func TestWorktreeBrokenRefPruneConfigured(t *testing.T) {
	root, top, want, broken, bad := brokenSetup(t, "origin.git", "../origin.git")
	runGit(t, top, "config", "fetch.prune", "true")
	stale := runGit(t, top, "rev-parse", "HEAD")
	runGit(t, top, "update-ref", "refs/remotes/origin/stale", stale)
	skipIfTolerant(t, top)
	if got, _ := runWorktree(t, root, top); got != want {
		t.Fatalf("base = %s, want %s", got, want)
	}
	runGit(t, top, "rev-parse", "--verify", "refs/remotes/origin/stale")
	brokenUnchanged(t, broken, bad)
}

func TestWorktreeBrokenRefGlobalAlternateRefsCommand(t *testing.T) {
	root, top, want, broken, bad := brokenSetup(t, "origin.git", "../origin.git")
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n\talternateRefsCommand = false\n"), 0o644)
	t.Setenv("HOME", home)
	skipIfTolerant(t, top)
	if got, _ := runWorktree(t, root, top); got != want {
		t.Fatalf("base = %s, want %s", got, want)
	}
	brokenUnchanged(t, broken, bad)
}

func TestWorktreeHealthyUsesOriginMain(t *testing.T) {
	root, top, _, _, _ := brokenSetup(t, "origin.git", "../origin.git")
	os.Remove(filepath.Join(top, ".git", "refs", "heads", "fleet", "x"))
	got, _ := runWorktree(t, root, top)
	if got != runGit(t, top, "rev-parse", "origin/main") {
		t.Fatalf("healthy base %s is not origin/main", got)
	}
}
