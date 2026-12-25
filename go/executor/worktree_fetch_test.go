package main

import (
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

// unreachableOrigin: a checkout whose origin, one commit ahead of it, has moved away; restore brings it back.
func unreachableOrigin(t *testing.T) (top, ahead string, restore func()) {
	origin := fixtureRepo(t)
	top = filepath.Join(t.TempDir(), "checkout")
	runGit(t, origin, "clone", "-q", origin, top)
	top, err := canon(top)
	noErr(t, err)
	runGit(t, origin, "commit", "-q", "--allow-empty", "-m", "ahead")
	runGit(t, top, "remote", "set-url", "origin", origin+"-moved")
	return top, runGit(t, origin, "rev-parse", "HEAD"), func() { runGit(t, top, "remote", "set-url", "origin", origin) }
}

func setFetchPause(t *testing.T, f func()) {
	old := fetchRetryPause
	fetchRetryPause = f
	t.Cleanup(func() { fetchRetryPause = old })
}

var fromOrigin = M{"worktree": M{"startFromOrigin": true}}

func startRefusedWithoutOrigin(t *testing.T) {
	setFetchPause(t, func() {})
	top, _, _ := unreachableOrigin(t)
	roots := []string{filepath.Dir(top)}
	_, _, created, _, err := worktree(t.TempDir(), "writer", top, true, roots, nil, proj(fromOrigin), "", false, false, false)
	if err == nil || created || !strings.HasPrefix(err.Error(), remoteReadinessFailure) {
		t.Fatalf("a start without an answer from origin: %v", err)
	}
	notice := ""
	_, _, created, _, err = worktreeWithCheckoutOrigin(t.TempDir(), "reader", top, true, roots, nil, proj(fromOrigin), "", false, false, false, nil, &notice)
	if head := runGit(t, top, "rev-parse", "HEAD"); err != nil || !created || !strings.Contains(notice, head) || !strings.Contains(notice, " ago ") {
		t.Errorf("a run that only reads: %v, told %q", err, notice)
	}
}

func startAfterShortOutage(t *testing.T) {
	top, ahead, restore := unreachableOrigin(t)
	setFetchPause(t, restore)
	w, _, _, _, err := worktree(t.TempDir(), "writer", top, true, []string{filepath.Dir(top)}, nil, proj(fromOrigin), "", false, false, false)
	noErr(t, err)
	if got := runGit(t, w, "rev-parse", "HEAD"); got != ahead {
		t.Errorf("started at %s, want the fetched %s", got, ahead)
	}
}
