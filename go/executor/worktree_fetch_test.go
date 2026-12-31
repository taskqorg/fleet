package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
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

// The settings of the checkout take no part in a fetch, and what the fetch adds stays whole when two fetches meet, when
// Git holds the ref, and when an object of the checkout is damaged.
func fetchLeavesCheckoutOut(t *testing.T) {
	setFetchPause(t, func() {})
	top, ahead, restore := unreachableOrigin(t)
	restore()
	data := t.TempDir()
	t.Setenv("FLEET_DATA_DIR", data)
	ran := filepath.Join(t.TempDir(), "ran")
	for _, setting := range [][2]string{{"hook.invented.command", "touch " + ran}, {"hook.invented.event", "reference-transaction"}, {"core.sshCommand", "touch " + ran},
		{"core.alternateRefsCommand", "touch " + ran}, {"credential.helper", "!touch " + ran}, {"url.ext::touch " + ran + " .insteadOf", "/"}} {
		runGit(t, top, "config", setting[0], setting[1])
	}
	tip := func() string {
		b, _ := os.ReadFile(filepath.Join(top, ".git", "refs", "remotes", "origin", "main"))
		return strings.TrimSpace(string(b))
	}
	fetch := func() error { return fetchOriginBranch(top, contract.ProjectContext{}, "main") }

	lock := filepath.Join(top, ".git", "refs", "remotes", "origin", "main.lock")
	noErr(t, os.WriteFile(lock, nil, 0o644))
	if before := tip(); fetch() == nil || tip() != before {
		t.Error("a ref that Git holds was changed")
	}
	noErr(t, os.Remove(lock))

	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			if err := fetch(); err != nil {
				t.Error(err)
			}
		})
	}
	both.Wait()
	if tip() != ahead || exists(ran) {
		t.Errorf("origin/main is %s, want %s; a setting of the checkout ran: %v", tip(), ahead, exists(ran))
	}
	origin := runGit(t, top, "config", "--file", filepath.Join(top, ".git", "config"), "remote.origin.url")
	noErr(t, os.WriteFile(filepath.Join(top, ".git", "config"), []byte("[core]\n\tbare = false\n[remote \"origin\"]\n\turl = "+origin+"\n"), 0o644))
	runGit(t, top, "fsck", "--connectivity-only")

	object := filepath.Join(top, ".git", "objects", ahead[:2], ahead[2:])
	noErr(t, os.Chmod(object, 0o644))
	noErr(t, os.WriteFile(object, []byte("damaged"), 0o644))
	runGit(t, origin, "commit", "-q", "--allow-empty", "-m", "after the damage")
	if err, next := fetch(), runGit(t, origin, "rev-parse", "HEAD"); err != nil || tip() != next || runGit(t, top, "rev-parse", next+"^") != ahead {
		t.Errorf("a damaged object of the checkout stopped a fetch at %s, want %s: %v", tip(), next, err)
	}
	alternates, pack := filepath.Join(top, ".git", "objects", "info", "alternates"), filepath.Join(top, ".git", "objects", "pack")
	noErr(t, os.WriteFile(alternates, nil, 0o644))
	if err := fetch(); err == nil || !strings.HasPrefix(err.Error(), contract.CheckoutLayout+": ") {
		t.Errorf("a checkout that borrows objects: %v", err)
	}
	noErr(t, os.Remove(alternates))
	noErr(t, os.Rename(pack, pack+"-moved"))
	noErr(t, os.Symlink(pack+"-moved", pack))
	if err := fetch(); err == nil || !strings.HasPrefix(err.Error(), contract.CheckoutLayout+": ") {
		t.Errorf("a checkout with a link for its packs: %v", err)
	}
	project := contract.ProjectContext{Repos: []contract.ProjectRepo{{Remote: new("https://github.com/invented/other.git")}}}
	if err := fetchOriginBranch(top, project, "main"); err == nil || !strings.HasPrefix(err.Error(), contract.CheckoutLayout+": ") {
		t.Errorf("a checkout of another repository: %v", err)
	}
	notice := ""
	other := proj(M{"repos": []M{{"remote": "https://github.com/invented/other.git"}}, "worktree": M{"startFromOrigin": true}})
	_, _, _, _, err := worktreeWithCheckoutOrigin(t.TempDir(), "reader", top, true, []string{filepath.Dir(top)}, nil, other, "", false, false, false, nil, &notice)
	if err == nil || !strings.HasPrefix(err.Error(), contract.CheckoutLayout+": ") || notice != "" {
		t.Errorf("a run that only reads goes on in a checkout of another repository: %v, %q", err, notice)
	}
	left, _ := filepath.Glob(filepath.Join(data, "shell-guard", "captures", "*"))
	if len(left) > 0 || !exists(filepath.Join(data, "shell-guard", "captures")) {
		t.Errorf("temporary repositories left: %v", left)
	}
}

// A turn can stop in the middle of a rebase. Its checkout keeps the branch name, so the next start is not refused.
func branchKeptDuringRebase(t *testing.T) {
	top := fixtureRepo(t)
	write := func(text string) {
		noErr(t, os.WriteFile(filepath.Join(top, "conflict"), []byte(text), 0o644))
		runGit(t, top, "add", "conflict")
		runGit(t, top, "commit", "-q", "-m", text)
	}
	base := runGit(t, top, "symbolic-ref", "--short", "HEAD")
	runGit(t, top, "checkout", "-q", "-b", "fleet/work")
	write("work")
	runGit(t, top, "checkout", "-q", base)
	write("another change")
	runGit(t, top, "checkout", "-q", "fleet/work")
	if exec.Command("git", "-C", top, "-c", "user.name=t", "-c", "user.email=t@t", "rebase", base).Run() == nil {
		t.Fatal("the rebase did not stop on its conflict")
	}
	if got := checkoutBranch(top); got != "fleet/work" {
		t.Errorf("branch during a rebase: %q", got)
	}
	runGit(t, top, "rebase", "--abort")
	runGit(t, top, "checkout", "-q", "--detach")
	if got := checkoutBranch(top); got != "" {
		t.Errorf("branch of a detached checkout: %q", got)
	}
}
