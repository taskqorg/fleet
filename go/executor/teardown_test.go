package main

import (
	"bytes"
	"encoding/binary"
	"fleet/contract"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fleet/projectpublisher"

	"golang.org/x/sys/unix"
)

func TestPrivateAntigravityWorktreeLifecycle(t *testing.T) {
	root, err := canon(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	top, remote := filepath.Join(root, "source"), filepath.Join(root, "remote")
	git := func(args ...string) string {
		t.Helper()
		out, err := hardenedGit(append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatal(args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--bare", "-q", "-b", "main", remote)
	git("-c", "protocol.file.allow=always", "clone", "-q", remote, top)
	git("-C", top, "config", "user.name", "Source Author")
	git("-C", top, "config", "user.email", "author@example.invalid")
	git("-C", top, "commit", "-qm", "base", "--allow-empty")
	git("-C", top, "-c", "protocol.file.allow=always", "push", "-q", "origin", "main")
	// Keep a production-shaped bound URL. The test transport rewrites that
	// exact URL to the fixture, without putting the rewrite in checkout config.
	const remoteURL = "https://github.com/invented/fleet-executor-fixture.git"
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(filepath.Join(bin, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGit, filepath.Join(bin, "real", "git")); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
bin="${0%/*}"
for arg do
  if [ "$arg" = '` + remoteURL + `' ]; then
    exec "$bin/real/git" -c protocol.file.allow=always -c "url.$bin/../remote.insteadOf=$arg" "$@"
  fi
done
exec "$bin/real/git" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	git("-C", top, "remote", "set-url", "origin", remoteURL)
	git("-C", top, "config", "remote.origin.uploadpack", "fleet-test-unused-upload-pack")
	sibling := filepath.Join(root, "sibling")
	git("-C", top, "worktree", "add", "-qb", "fleet/sibling", sibling)
	siblingLink, err := os.ReadFile(filepath.Join(sibling, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	session := "private-session"
	project := proj(M{"repos": []M{{"remote": remoteURL, "forge": "github"}}, "worktree": M{"baseRef": "origin/main"}})
	prepare := func(private bool) (string, bool, error) {
		w, _, created, _, err := worktree(dir, session, top, true, []string{root}, nil, project, "", false, false, private)
		return w, created, err
	}
	w, created, err := prepare(false)
	if err != nil || !created {
		t.Fatal("legacy checkout", created, err)
	}
	if _, _, _, _, err := worktree(t.TempDir(), session, top, true, []string{root}, nil, project, "", false, false, true); err == nil {
		t.Fatal("private checkout bypassed the existing branch registration")
	}
	local := filepath.Join(w, "local")
	if err := os.WriteFile(local, []byte("only local copy"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepare(true); err == nil || !exists(local) {
		t.Fatal("dirty legacy checkout was eligible for migration")
	}
	git("-C", w, "add", "local")
	git("-C", w, "commit", "-qm", "local work")
	if _, _, err := prepare(true); err == nil || !exists(local) {
		t.Fatal("unpushed legacy checkout was eligible for migration")
	}
	branch := "fleet/" + session
	branchRef, trackingRef := "refs/heads/"+branch, "refs/remotes/origin/"+branch
	base := git("-C", w, "rev-parse", "HEAD^")
	published := git("-C", w, "rev-parse", "HEAD")
	git("-C", remote, "update-ref", branchRef, base)
	git("-C", top, "update-ref", trackingRef, published)
	if _, _, err := prepare(true); err == nil || !strings.Contains(err.Error(), branchRef) ||
		!strings.Contains(err.Error(), "origin:"+branchRef) || !exists(local) {
		t.Fatal("behind published branch did not retain the worktree with both refs", err)
	}
	git("-C", top, "update-ref", trackingRef, base)

	// Publish the execution pack from a separate repository, as the managed
	// publisher does. A push here cannot update the source's origin ref.
	publisher := t.TempDir()
	sourcePack, err := createPublishingPack(forgeContext{Workdir: w, Branch: branch}, published, publisher)
	if err != nil {
		t.Fatal("shared worktree publication pack", err)
	}
	defer sourcePack.Close()
	git("init", "--bare", "-q", publisher)
	index := hardenedGit("-C", publisher, "index-pack", "--strict", "--stdin")
	index.Stdin = sourcePack
	if out, err := index.CombinedOutput(); err != nil {
		t.Fatal("publisher pack import", err, string(out))
	}
	git("-C", publisher, "-c", "protocol.file.allow=always", "push", "-q", "--", remote, published+":"+branchRef)
	if got := git("-C", top, "rev-parse", trackingRef); got != base {
		t.Fatal("publication updated the source tracking ref", got)
	}
	w, created, err = prepare(true)
	if err != nil || !created || !exists(local) {
		t.Fatal("published legacy workspace did not migrate", created, err)
	}
	if got := git("-C", w, "rev-parse", "HEAD"); got != published {
		t.Fatal("migration changed the published worktree head", got)
	}
	cmd := &exec.Cmd{}
	if err := addAntigravityGitWorkspace(cmd, w); err != nil {
		t.Fatal(err)
	}
	privateRepo := git("-C", w, "rev-parse", "--path-format=absolute", "--git-common-dir")
	siblingGit := git("-C", sibling, "rev-parse", "--absolute-git-dir")
	if len(cmd.Args) != 2 || cmd.Args[0] != "--add-dir" || cmd.Args[1] != privateRepo || under(siblingGit, privateRepo) {
		t.Fatal("wrong writable Git scope", cmd.Args)
	}
	special := filepath.Join(privateRepo, "objects", "pack", "pack-"+strings.Repeat("a", 40)+".idx")
	if err := unix.Mkfifo(special, 0600); err != nil {
		t.Fatal(err)
	}
	if _, cleanup, err := privatePublishingCheckout(forgeContext{Workdir: w, Branch: branch}); err == nil {
		cleanup()
		t.Fatal("publication snapshot accepted a special object file")
	}
	if err := os.Remove(special); err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(privateRepo, "objects")
	if err := os.Rename(objects, objects+"-fixture"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(objects, 0600); err != nil {
		t.Fatal(err)
	}
	if _, cleanup, err := privatePublishingCheckout(forgeContext{Workdir: w, Branch: branch}); err == nil {
		cleanup()
		t.Fatal("publication snapshot accepted a special object directory")
	}
	if err := os.Remove(objects); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(objects+"-fixture", objects); err != nil {
		t.Fatal(err)
	}
	workLink := filepath.Join(w, ".git")
	linkBackup := workLink + "-fixture"
	if err := os.Rename(workLink, linkBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(linkBackup), workLink); err != nil {
		t.Fatal(err)
	}
	if err := addAntigravityGitWorkspace(&exec.Cmd{}, w); err == nil {
		t.Fatal("symlinked Git registration was accepted")
	}
	if err := os.Remove(workLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(linkBackup, workLink); err != nil {
		t.Fatal(err)
	}
	ownLink, err := os.ReadFile(workLink)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workLink, siblingLink, 0600); err != nil {
		t.Fatal(err)
	}
	if err := addAntigravityGitWorkspace(&exec.Cmd{}, w); err == nil {
		t.Fatal("sibling Git registration was accepted")
	}
	if err := os.WriteFile(workLink, ownLink, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := hardenedGit("-C", w, "commit", "-qm", "private commit", "--allow-empty").CombinedOutput(); err != nil {
		t.Fatal("commit with the source repository identity", err, string(out))
	}
	head := git("-C", w, "rev-parse", "HEAD")
	if author := git("-C", w, "show", "-s", "--format=%an <%ae>", head); author != "Source Author <author@example.invalid>" {
		t.Fatal("private commit author", author)
	}
	pack, err := createPublishingPack(forgeContext{Workdir: w, Branch: branch}, head, t.TempDir())
	if err != nil {
		t.Fatal("publication pack", err)
	}
	if err := pack.Close(); err != nil {
		t.Fatal(err)
	}
	stage, cleanStage, err := privatePublishingCheckout(forgeContext{Workdir: w, Branch: branch, Remote: remote})
	if err != nil {
		t.Fatal("provider publication checkout", err)
	}
	defer cleanStage()
	packBase := publishingPackBase(stage, head)
	if packBase != base {
		t.Fatalf("pack base = %s, want %s", packBase, base)
	}
	incremental, err := createPublishingPackWithBase(stage, head, t.TempDir(), packBase)
	if err != nil {
		t.Fatal("incremental private pack", err)
	}
	if err := incremental.Close(); err != nil {
		t.Fatal(err)
	}
	framed, err := os.ReadFile(incremental.Name())
	if err != nil {
		t.Fatal(err)
	}
	body, ok := bytes.CutPrefix(framed, []byte(projectpublisher.IncrementalPackV1+packBase+"\n"))
	if !ok || len(body) < 12 || string(body[:4]) != "PACK" || binary.BigEndian.Uint32(body[8:12]) != 4 {
		t.Fatal("incremental private pack should contain the two unmerged commits, their new tree and blob")
	}
	git("-C", w, "config", "filter.private-check.clean", "invented-filter")
	if err := forgeVerifyBranchHead(stage, head); err != nil {
		t.Fatal("provider publication lost its staged head", err)
	}
	if _, err := teardownGit(stage.Workdir, "config", "--get", "filter.private-check.clean"); err == nil {
		t.Fatal("host publication inherited mutable private config")
	}
	git("-C", w, "config", "--unset", "filter.private-check.clean")
	git("-C", w, "commit", "-qm", "advanced during publication", "--allow-empty")
	if err := forgeVerifyBranchHead(stage, head); err == nil {
		t.Fatal("provider publication accepted a stale snapshot")
	}
	if err := checkAppLocalHead(stage, head, true); err == nil {
		t.Fatal("App publication accepted a stale snapshot")
	}
	git("-C", w, "update-ref", "refs/heads/"+branch, head)
	git("-C", w, "-c", "protocol.file.allow=always", "push", "-q", "--", remote, branch)
	if got := git("-C", remote, "rev-parse", "refs/heads/"+branch); got != head {
		t.Fatal("pushed branch has wrong head", got)
	}
	if continued, created, err := prepare(true); err != nil || created || git("-C", continued, "rev-parse", "HEAD") != head {
		t.Fatal("continuation did not reuse private work", created, err)
	}
	for _, ref := range []string{"refs/stash", "refs/heads/local-extra", "refs/worktree/local-extra"} {
		git("-C", w, "update-ref", ref, head)
		if result := teardownWith(dir, session, top, project, teardownOptions{}); result.Removed || str0(result.Reason) != "unpushed" {
			t.Fatal("teardown did not preserve an additional local ref", ref, result)
		}
		git("-C", w, "update-ref", "-d", ref)
	}
	git("-C", w, "config", "filter.private-check.clean", "invented-filter")
	if result := teardownWith(dir, session, top, project, teardownOptions{}); result.Removed || str0(result.Reason) != "worktree-ownership-unknown" {
		t.Fatal("teardown used unverified Git configuration", result)
	}
	git("-C", w, "config", "--unset", "filter.private-check.clean")
	if err := os.WriteFile(local, []byte("retained edit"), 0600); err != nil {
		t.Fatal(err)
	}
	stopped := teardownWith(dir, session, top, project, teardownOptions{})
	if stopped.Removed || str0(stopped.Reason) != "uncommitted" {
		t.Fatal("ordinary teardown failed to protect dirty work", stopped)
	}
	other := filepath.Join(root, "other")
	git("-C", top, "worktree", "add", "-q", other, branch)
	opts := teardownOptions{release: true, preserveSource: true, keepBranch: true, refSession: session}
	if result := teardownWith(dir, session, top, project, opts); result.Removed || str0(result.Reason) != "source-unverified" {
		t.Fatal("teardown wrote to a branch owned by another worktree", result)
	}
	git("-C", top, "worktree", "remove", other)
	result := teardownWith(dir, session, top, project, opts)
	if !result.Removed || exists(privateRepo) || !exists(filepath.Join(sibling, ".git")) {
		t.Fatal("guarded private teardown", result)
	}
	if got := git("-C", top, "show", str0(result.KeptRef)+":local"); got != "retained edit" {
		t.Fatal("retained source mismatch", got)
	}
	reopened, created, err := prepare(true)
	if err != nil || !created || git("-C", reopened, "rev-parse", "HEAD") != head {
		t.Fatal("fresh workspace did not restore the session branch", created, err)
	}
	git("-C", reopened, "update-ref", str0(result.KeptRef), head)
	discarded := teardownWith(dir, session, top, project, teardownOptions{release: true, discardSource: true, refSession: session})
	if !discarded.Removed {
		t.Fatal("authorized discard attempted to export the divergent local recovery ref", discarded)
	}
}

// Requirement: execution-continuity.md session project selection. Risk: cleaning an old workspace removes the new
// project's checkout, or returning to a dirty project reuses its branch and native cwd.
func TestTransitionWorkspacesPreserveDirtyOldCheckout(t *testing.T) {
	top, root := t.TempDir(), t.TempDir()
	top, _ = filepath.EvalSymlinks(top)
	root, _ = filepath.EvalSymlinks(root)
	git := func(d string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", d, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	git(top, "init", "-q", "-b", "main")
	git(top, "commit", "-q", "--allow-empty", "-m", "base")
	e := &executor{root: root, sessions: filepath.Join(root, "sessions")}
	old, newer := "old", "new"
	oldDir, newDir := e.commandDir("session", old), e.commandDir("session", newer)
	os.MkdirAll(oldDir, 0o755)
	os.MkdirAll(newDir, 0o755)
	w, _, _, ok, err := worktree(oldDir, workspaceSession("session", old), top, true, []string{top}, nil, proj(M{}), "", false, false, false)
	if err != nil || !ok {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(w, "dirty"), []byte("keep"), 0o600)
	fresh, _, _, ok, err := worktree(newDir, workspaceSession("session", newer), top, true, []string{top}, nil, proj(M{}), "", false, false, false)
	if err != nil || !ok || fresh == w {
		t.Fatal(err, fresh, w)
	}
	if result := teardown(oldDir, workspaceSession("session", old), top, proj(M{}), false, false); result.Removed || str0(result.Reason) != "uncommitted" {
		t.Fatal(result)
	}
	if !exists(filepath.Join(fresh, ".git")) || !exists(filepath.Join(w, "dirty")) {
		t.Fatal("cleanup crossed workspace identity")
	}
	if e.commandDir("session", "") != e.sessionDir("session") {
		t.Fatal("legacy directory changed")
	}
}

// Requirement: docs/execution-continuity.md Working areas cleanup removes the session worktree, including read-only
// directory trees (such as Go module caches) created inside it, without traversing symlinks outside the worktree.
// Risk: permission-denied errors on 0555/0444 tool caches leave orphaned session worktrees behind after teardown.
func TestTeardownReadOnlyTree(t *testing.T) {
	top, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	outsideFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o755)
		_ = os.Chmod(outsideFile, 0o644)
	})

	git := func(d string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", d, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	git(top, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(top, ".gitignore"), []byte("go/.cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(top, "add", ".gitignore")
	git(top, "commit", "-q", "-m", "base")
	git(top, "remote", "add", "origin", "https://example.invalid/r.git")
	git(top, "update-ref", "refs/remotes/origin/main", "main")

	w := filepath.Join(dir, "worktree")
	git(top, "worktree", "add", "-q", "--no-track", "-b", "fleet/s1", w, "main")

	modDir := filepath.Join(w, "go", ".cache", "modules", "golang.org", "x", "crypto@v0.37.0")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module golang.org/x/crypto\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(w, "go", ".cache", "outside-link")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{
		modDir,
		filepath.Join(w, "go", ".cache", "modules", "golang.org", "x"),
		filepath.Join(w, "go", ".cache", "modules", "golang.org"),
		filepath.Join(w, "go", ".cache", "modules"),
	} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}

	r := teardown(dir, "s1", top, proj(M{}), false, false)
	if !r.Removed || r.Reason != nil {
		t.Fatalf("teardown failed on read-only tree: removed=%v reason=%q", r.Removed, str0(r.Reason))
	}
	if _, err := os.Stat(w); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists after teardown: err=%v", err)
	}
	st, err := os.Lstat(outside)
	if err != nil {
		t.Fatalf("external symlink target missing: %v", err)
	}
	if st.Mode().Perm() != 0o555 {
		t.Fatalf("external symlink target permissions modified: got %o want 0555", st.Mode().Perm())
	}
	if !exists(outsideFile) {
		t.Fatal("external symlink target file missing")
	}
}

// Requirement: a session's next start recovers from an interrupted teardown. Risk: 2026-11-24 a worktree directory
// whose .git link was gone (files left behind) failed every later start with "git worktree add failed".
func TestWorktreeSetsAsideStaleDirectory(t *testing.T) {
	top, dir := t.TempDir(), t.TempDir()
	top, _ = filepath.EvalSymlinks(top)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base"}} {
		if out, err := exec.Command("git", append([]string{"-C", top}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	stale := filepath.Join(dir, "worktree")
	if err := os.MkdirAll(filepath.Join(stale, "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(stale, "app", "work.txt"), []byte("only copy"), 0o600)
	w, _, created, ok, err := worktree(dir, "s1", top, true, []string{top}, nil, proj(M{"worktree": M{"startFromOrigin": false}}), "", false, false, false)
	if err != nil || !ok || !created || !exists(filepath.Join(w, ".git")) {
		t.Fatal(err, ok, created)
	}
	kept, _ := filepath.Glob(filepath.Join(dir, "worktree.stale-*", "app", "work.txt"))
	if len(kept) != 1 {
		t.Fatalf("the stale files were not kept aside: %v", kept)
	}
	// FLT-89 requires recovery evidence before deleting the only known
	// copy, including after task acceptance and for branchless sessions.
	for _, options := range []teardownOptions{
		{deleteBranch: true, preserveSource: true, refSession: "s1"},
		{detached: true, preserveSource: true, refSession: "s1"},
	} {
		result := teardownWith(dir, "s1", top, proj(M{}), options)
		if result.Removed || str0(result.Reason) != "stale-worktree-unverified" {
			t.Fatalf("unverified stale copy was eligible: %+v", result)
		}
		if b, err := os.ReadFile(kept[0]); err != nil || string(b) != "only copy" {
			t.Fatalf("unproven source was changed: %v", err)
		}
	}
}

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

func TestWorktreeRepoPathPrefersLabelledPrimaryRepo(t *testing.T) {
	project := proj(M{
		"repos": []M{
			{"id": "secondary", "remote": "https://github.com/invented/secondary.git"},
			{"id": "primary", "remote": "https://github.com/invented/primary.git"},
		},
		"environments": []M{
			{"hostId": "h1", "repo": "primary", "checkoutPath": "/srv/primary"},
			{"hostId": "h1", "checkoutPath": "/srv/unlabelled"},
			{"hostId": "h1", "repo": "secondary", "checkoutPath": "/srv/secondary"},
		},
	})
	got, ok := repoPath(nil, project, "h1")
	if !ok || got != "/srv/secondary" {
		t.Fatalf("repoPath = (%q, %v), want (/srv/secondary, true)", got, ok)
	}
	en, repo := hostEnvironment(project, "h1")
	if en == nil || str0(en.CheckoutPath) != "/srv/secondary" || repo == nil || str0(repo.Id) != "secondary" {
		t.Fatalf("hostEnvironment = (%+v, %+v), want secondary checkout and repo", en, repo)
	}

	// An explicit working directory in another configured repository binds credentials and publishing to that checkout.
	enExplicit, repoExplicit := hostEnvironmentForCheckout(project, "h1", "/srv/primary", true)
	if enExplicit == nil || str0(enExplicit.CheckoutPath) != "/srv/primary" || repoExplicit == nil || str0(repoExplicit.Id) != "primary" {
		t.Fatalf("hostEnvironmentForCheckout(/srv/primary) = (%+v, %+v), want primary checkout and repo", enExplicit, repoExplicit)
	}

	// An unlabelled environment on a multi-repo host whose git origin points to a secondary repo binds to that repo.
	top := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", top},
		{"-C", top, "remote", "add", "origin", "https://github.com/invented/primary.git"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	projectWithUnlabelled := proj(M{
		"repos": []M{
			{"id": "secondary", "remote": "https://github.com/invented/secondary.git"},
			{"id": "primary", "remote": "https://github.com/invented/primary.git"},
		},
		"environments": []M{
			{"hostId": "h1", "checkoutPath": top},
			{"hostId": "h1", "repo": "secondary", "checkoutPath": "/srv/secondary"},
		},
	})
	enUnlabelled, repoUnlabelled := hostEnvironmentForCheckout(projectWithUnlabelled, "h1", top, true)
	if enUnlabelled == nil || repoUnlabelled == nil || str0(repoUnlabelled.Id) != "primary" {
		t.Fatalf("hostEnvironmentForCheckout(unlabelled origin) = (%+v, %+v), want primary repo", enUnlabelled, repoUnlabelled)
	}

	// Self-hosted forge origin resolves using the configured repo's forge/host hints.
	selfHosted := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", selfHosted},
		{"-C", selfHosted, "remote", "add", "origin", "https://git.internal.example/team/svc.git"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	projectSelfHosted := proj(M{
		"repos": []M{
			{"id": "primary", "remote": "https://github.com/invented/primary.git"},
			{"id": "svc", "remote": "https://git.internal.example/team/svc.git", "forge": "github", "host": "git.internal.example"},
		},
	})
	_, repoSelfHosted := hostEnvironmentForCheckout(projectSelfHosted, "h1", selfHosted, true)
	if repoSelfHosted == nil || str0(repoSelfHosted.Id) != "svc" {
		t.Fatalf("hostEnvironmentForCheckout(self-hosted) = %+v, want svc repo", repoSelfHosted)
	}

	// An explicit checkout pointing to an unconfigured repository returns (nil, nil) and never fetches.
	// Back the unknown checkout with a real local bare remote so a real git fetch would succeed if invoked.
	unknownBare := filepath.Join(t.TempDir(), "unrelated.git")
	unknown := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "--bare", unknownBare},
		{"init", "-q", unknown},
		{"-C", unknown, "remote", "add", "origin", unknownBare},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
	}
	if enUnknown, repoUnknown := hostEnvironmentForCheckout(project, "h1", unknown, true); enUnknown != nil || repoUnknown != nil {
		t.Fatalf("hostEnvironmentForCheckout(unknown explicit) = (%+v, %+v), want (nil, nil)", enUnknown, repoUnknown)
	}
	if gitFetch(unknown, project, nil, true) {
		t.Fatal("gitFetch invoked fetch for unbound explicit checkout, want false")
	}

	// fetchOriginBranch refuses a checkout whose origin points to a different repository.
	if err := fetchOriginBranch(top, project, "main"); err == nil || !strings.Contains(err.Error(), "does not match requested repository") {
		t.Fatalf("fetchOriginBranch wrong origin err = %v, want mismatch error", err)
	}
	// A custom checkout directory not listed in environments still resolves its repository via git origin.
	_, repoByOrigin := hostEnvironmentForCheckout(project, "h1", top, true)
	if repoByOrigin == nil || str0(repoByOrigin.Id) != "primary" {
		t.Fatalf("hostEnvironmentForCheckout(origin) = %+v, want primary repo", repoByOrigin)
	}
}
