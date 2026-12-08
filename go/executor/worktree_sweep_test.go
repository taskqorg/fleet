package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSweepMissingWorktreeRegistrations(t *testing.T) {
	top, root := t.TempDir(), t.TempDir()
	top, _ = canon(top)
	root, _ = canon(root)
	t.Setenv("FLEET_PROJECT_ROOTS", top)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=test@example.invalid", "-c", "user.name=Test"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(top, "init", "-q", "-b", "main")
	git(top, "commit", "-q", "--allow-empty", "-m", "base")
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: artifactJournal(t)}
	common := git(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	type fixture struct{ session, work, admin, staged string }
	add := func(session string) fixture {
		t.Helper()
		work := filepath.Join(e.sessions, session, "worktree")
		git(top, "worktree", "add", "-q", "-b", "fleet/"+session, work)
		if err := os.WriteFile(filepath.Join(work, "staged"), []byte("only staged\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git(work, "add", "staged")
		return fixture{session, work, git(work, "rev-parse", "--absolute-git-dir"), git(work, "write-tree")}
	}
	releasable := add("00000000-0000-0000-0000-000000000001")
	locked := add("00000000-0000-0000-0000-000000000002")
	busy := add("00000000-0000-0000-0000-000000000003")
	present := add("00000000-0000-0000-0000-000000000004")
	unmerged := add("00000000-0000-0000-0000-000000000005")
	git(top, "worktree", "lock", locked.work)
	blob := git(unmerged.work, "rev-parse", ":staged")
	cmd := exec.Command("git", "-C", unmerged.work, "update-index", "--index-info")
	cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", len(blob)) + "\tstaged\n100644 " + blob + " 1\tstaged\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mark index unmerged: %v: %s", err, out)
	}
	if _, err := e.db.Exec(`INSERT INTO commands(id, body) VALUES('busy', json_object('sessionId', ?))`, busy.session); err != nil {
		t.Fatal(err)
	}
	for _, f := range []fixture{releasable, locked, busy, unmerged} {
		// Move the directory outside the sweep layout and leave the Git
		// registration behind. The staged blob is only in Git's index.
		if err := os.Rename(f.work, filepath.Join(root, f.session)); err != nil {
			t.Fatal(err)
		}
	}
	index, err := os.ReadFile(filepath.Join(releasable.admin, "index"))
	if err != nil {
		t.Fatal(err)
	}

	ledger := e.sweepWorktreeRegistrations(e.sessionSweepRoots())
	if ledger.registrationsReleased != 1 || ledger.registrationsKept != 3 {
		t.Fatalf("registration cleanup = %+v", ledger)
	}
	ref := "refs/fleet-kept/" + releasable.session
	if got := git(top, "rev-parse", ref+"^2^{tree}"); got != releasable.staged {
		t.Fatalf("retained stage = %s, want %s", got, releasable.staged)
	}
	if got := git(top, "show", ref+"^2:staged"); got != "only staged" {
		t.Fatalf("retained file = %q", got)
	}
	id := git(top, "rev-parse", ref)
	saved, err := os.ReadFile(filepath.Join(common, "fleet-kept-worktrees", id, "index"))
	if err != nil || !bytes.Equal(saved, index) {
		t.Fatalf("original index recovery copy: %v", err)
	}
	list := git(top, "worktree", "list", "--porcelain")
	if strings.Contains(list, releasable.work) {
		t.Fatal("missing registration still blocks the branch")
	}
	for _, f := range []fixture{locked, busy, present, unmerged} {
		if !strings.Contains(list, f.work) {
			t.Fatalf("registration released for protected session %s", f.session)
		}
	}
	if got := e.sweepWorktreeRegistrations(e.sessionSweepRoots()); got.registrationsReleased != 0 {
		t.Fatalf("repeat sweep released registrations: %+v", got)
	}
	if got := git(top, "rev-parse", "refs/heads/fleet/"+releasable.session); got != git(top, "rev-parse", ref+"^1") {
		t.Fatal("released worktree's branch moved")
	}
}
