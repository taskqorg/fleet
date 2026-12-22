package main

import (
	"fleet/contract"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Requirement: a reviewer's checkout starts at the writer's pushed head, fetched by the host before the worktree exists.
// Risk: the reviewer reviews the base it was checked out at, or an unpushed head, and attests a head it never saw.
func TestWorktreeAtPushedReviewHead(t *testing.T) {
	root := t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	remote, top, writer, dir := filepath.Join(root, "remote.git"), filepath.Join(root, "checkout"), filepath.Join(root, "writer"), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatal(args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--bare", "-b", "main", remote)
	git("clone", "-q", remote, top)
	git("-C", top, "commit", "-q", "--allow-empty", "-m", "base")
	git("-C", top, "push", "-q", "origin", "main")
	git("clone", "-q", remote, writer)
	git("-C", writer, "checkout", "-q", "-b", "fleet/writer-session")
	git("-C", writer, "commit", "-q", "--allow-empty", "-m", "the change under review")
	head := git("-C", writer, "rev-parse", "HEAD")
	git("-C", writer, "push", "-q", "origin", "fleet/writer-session")

	w, _, created, ok, err := worktree(dir, "reviewer", top, true, []string{root}, nil, proj(M{"worktree": M{"baseRef": head}}), "", false, true, false)
	if err != nil || !ok || !created {
		t.Fatalf("reviewer checkout at the pushed head failed: %v, ok %v, created %v", err, ok, created)
	}
	if got := git("-C", w, "rev-parse", "HEAD"); got != head {
		t.Fatalf("reviewer checkout is at %s, want the pushed head %s", got, head)
	}

	unpushed := strings.Repeat("e", 40)
	_, _, _, _, err = worktree(t.TempDir(), "reviewer-2", top, true, []string{root}, nil, proj(M{"worktree": M{"baseRef": unpushed}}), "", false, true, false)
	if err == nil || !strings.Contains(err.Error(), "review-head-unreachable") || !strings.Contains(err.Error(), unpushed) {
		t.Fatalf("an unpushed review head did not fail the preparation clearly: %v", err)
	}
}

func TestScopedReviewWorktreeVerifiesRepository(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=probe@fixture.invalid", "-c", "user.name=probe"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ALLOW_PROTOCOL=file")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v, %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	const remoteA = "https://github.com/fixture/c22-repo-a.git"
	const remoteB = "https://github.com/fixture/c22-repo-b.git"
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	git("init", "-q", "-b", "main", a)
	git("-C", a, "commit", "-q", "--allow-empty", "-m", "shared commit")
	git("clone", "-q", "--", a, b)
	git("-C", a, "remote", "add", "origin", remoteA)
	git("-C", b, "remote", "set-url", "origin", remoteB)
	for _, dir := range []string{a, b} {
		// Keep Git fetch off the network independently of the Go child environment.
		git("-C", dir, "config", "--local", "protocol.https.allow", "never")
	}
	head := git("-C", a, "rev-parse", "HEAD")
	if got := git("-C", b, "rev-parse", "HEAD"); got != head {
		t.Fatalf("fixture checkout B starts at %s, want the shared commit %s", got, head)
	}
	const host = "fixture"
	projectFor := func(id, remote, path, sha string) contract.ProjectContext {
		return proj(M{
			"repos":        []M{{"id": id, "remote": remote}},
			"environments": []M{{"hostId": host, "repo": id, "checkoutPath": path}},
			"integration":  M{"staleBaseDays": 0},
			"worktree":     M{"baseRef": sha},
		})
	}
	wantA := projectFor("repo-a", remoteA, a, head)
	wantB := projectFor("repo-b", remoteB, b, head)
	makeWorktree := func(t *testing.T, dir, checkout string, hasCheckout bool, project contract.ProjectContext) (string, bool, error) {
		t.Helper()
		w, _, created, ok, err := worktree(dir, "c22-reviewer", checkout, hasCheckout, []string{root}, nil, project, host, true, true, false)
		if err == nil && !ok {
			t.Fatal("worktree returned no checkout or refusal")
		}
		return w, created, err
	}
	_, bound := hostEnvironmentForCheckout(wantA, host, a, true)
	if bound == nil || gitFetch(a, wantA, bound, true) {
		t.Fatal("fixture must resolve repo A and refuse HTTPS fetch")
	}

	requireCheckoutFault := func(t *testing.T, err error, detail string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), detail) {
			t.Fatalf("want checkout refusal containing %q, got %v", detail, err)
		}
		cause := contract.PlainCause("preparation failed: "+err.Error(), "")
		if cause == nil || cause.Cause != "host-checkout" {
			t.Fatalf("checkout refusal must classify as host-checkout: %v (%+v)", err, cause)
		}
	}
	t.Run("same SHA cannot substitute for the selected repository", func(t *testing.T) {
		_, _, err := makeWorktree(t, t.TempDir(), b, true, wantA)
		requireCheckoutFault(t, err, "checkout origin does not match requested repository")
	})
	t.Run("matching repository keeps the exact cached commit", func(t *testing.T) {
		dir := t.TempDir()
		w, created, err := makeWorktree(t, dir, a, true, wantA)
		if err != nil || !created || git("-C", w, "rev-parse", "HEAD") != head {
			t.Fatalf("matching repo must allow the cached review head: created=%v err=%v", created, err)
		}
		if resumed, created, err := makeWorktree(t, dir, a, true, wantA); err != nil || created || resumed != w {
			t.Fatalf("verified shared worktree must be reusable: created=%v err=%v", created, err)
		}
	})
	t.Run("missing checkout is a host checkout fault", func(t *testing.T) {
		_, _, err := makeWorktree(t, t.TempDir(), "", false, wantA)
		requireCheckoutFault(t, err, "no checkout for the requested repository")
		nonGit := filepath.Join(root, "not-git")
		if err := os.Mkdir(nonGit, 0o700); err != nil {
			t.Fatal(err)
		}
		_, _, err = makeWorktree(t, t.TempDir(), nonGit, true, wantA)
		requireCheckoutFault(t, err, "no Git checkout for the requested repository")
	})
	t.Run("missing origin is a host checkout fault", func(t *testing.T) {
		noOrigin := filepath.Join(root, "no-origin")
		git("clone", "-q", "--", a, noOrigin)
		git("-C", noOrigin, "remote", "remove", "origin")
		_, _, err := makeWorktree(t, t.TempDir(), noOrigin, true, wantA)
		requireCheckoutFault(t, err, "could not read checkout origin remote")
	})
	t.Run("retained checkout from another repository is refused", func(t *testing.T) {
		dir := t.TempDir()
		w, _, err := makeWorktree(t, dir, b, true, wantB)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := makeWorktree(t, dir, a, true, wantA); err == nil || !strings.Contains(err.Error(), "different Git checkout") {
			t.Fatalf("retained repo B must not satisfy repo A: %v", err)
		}
		if got := git("-C", w, "remote", "get-url", "origin"); got != remoteB {
			t.Fatalf("refusal changed retained checkout: %s", got)
		}
	})
	t.Run("retained HEAD must remain detached at the exact commit", func(t *testing.T) {
		dir := t.TempDir()
		w, _, err := makeWorktree(t, dir, a, true, wantA)
		if err != nil {
			t.Fatal(err)
		}
		git("-C", w, "switch", "-q", "-c", "wrong-kind")
		if _, _, err := makeWorktree(t, dir, a, true, wantA); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
			t.Fatalf("attached HEAD at the exact SHA must be refused: %v", err)
		}
		git("-C", w, "commit", "-q", "--allow-empty", "-m", "different commit")
		git("-C", w, "switch", "-q", "--detach", "HEAD")
		if _, _, err := makeWorktree(t, dir, a, true, wantA); err == nil || !strings.Contains(err.Error(), "differs from the requested commit") {
			t.Fatalf("detached HEAD at a different SHA must be refused: %v", err)
		}
	})
}
