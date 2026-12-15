package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Requirement: the pinned push source is the commit, never a local ref that merely carries its name.
// Risk: a tag named with commit A's SHA pointing at B made git push B while the receipt recorded A (P-3278).
func TestPinnedPushSourceIgnoresRefNamedLikeTheCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	run := func(args ...string) string {
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "base")
	run("checkout", "-q", "-b", "fleet/x")
	run("commit", "-q", "--allow-empty", "-m", "a")
	a := run("rev-parse", "HEAD")
	run("checkout", "-q", "-b", "other", "main")
	run("commit", "-q", "--allow-empty", "-m", "b")
	run("tag", a) // a local ref named with A's full SHA now points to B
	run("checkout", "-q", "fleet/x")
	remote := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	run(forgePushArgs("fleet/x", remote, "", a)...)
	out, _ := exec.Command("git", "-C", remote, "rev-parse", "refs/heads/fleet/x").CombinedOutput()
	if got := strings.TrimSpace(string(out)); got != a {
		t.Fatalf("remote branch = %s, want the pinned commit %s", got, a)
	}
	if got := forgePushArgs("fleet/x", "r", "", ""); got[len(got)-1] != "HEAD:refs/heads/fleet/x" {
		t.Fatalf("unpinned push = %v", got)
	}
}

// Requirement: an unreadable head refuses before any push; neither HEAD nor the provider's head is a fallback.
func TestPublishDraftRefusesUnreadableHead(t *testing.T) {
	binDir, credDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()
	pushed := filepath.Join(t.TempDir(), "pushed")
	gitScript := `#!/bin/sh
if [ "$1" = "config" ]; then exit 1; fi
if [ "$1" = "symbolic-ref" ]; then echo "fleet/t-cbz-169"; exit 0; fi
if [ "$1" = "rev-parse" ]; then echo "not-a-sha"; exit 0; fi
for arg in "$@"; do [ "$arg" = push ] && touch "` + pushed + `"; done
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(gitScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(credDir, "glab-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "glab-cli", "config.yml"), []byte("hosts: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.ufobe.com/gradus/cyprusbz-next")
	t.Chdir(workDir)
	ctx := forgeContext{
		Repositories: "gitlab.ufobe.com/gradus/cyprusbz-next", CredentialHome: credDir, Store: credDir,
		GlabStore: filepath.Join(credDir, "glab-cli"), Workdir: workDir, Repo: "gradus/cyprusbz-next",
		Provider: "gitlab", Host: "gitlab.ufobe.com", Remote: "https://gitlab.ufobe.com/gradus/cyprusbz-next.git",
		Branch: "fleet/t-cbz-169", SessionBranch: "fleet/t-cbz-169", Prefix: "fleet", Base: "main", MergeMethod: "merge",
		StaleBaseDays: new(int64),
	}
	title, body := "feat: x", "y"
	_, err := executePublishingAction(ctx, "publish_draft", publishingArgs{Title: &title, Body: &body})
	if err == nil || !strings.Contains(err.Error(), "head unreadable") {
		t.Fatalf("unreadable head: got %v", err)
	}
	if _, statErr := os.Stat(pushed); statErr == nil {
		t.Fatal("git push ran despite an unreadable head")
	}
}
