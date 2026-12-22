package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

const retainedFixtureDigest = "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"

// Teardown must prove the current bytes and workspace identity. Verify the
// working bytes and staged versions directly from the saved ref.
func TestRetentionTeardown(t *testing.T) {
	top, _ := filepath.EvalSymlinks(t.TempDir())
	root, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("FLEET_PROJECT_ROOTS", top)
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: db}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=fixture@localhost", "-c", "user.name=Fixture"}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		return string(b)
	}
	git(top, "init", "-q", "-b", "main")
	mustWriteCleanup(t, filepath.Join(top, "tracked"), "base")
	mustWriteCleanup(t, filepath.Join(top, "deleted"), "base")
	git(top, "add", ".")
	git(top, "commit", "-qm", "base")
	git(top, "update-ref", "refs/remotes/origin/main", "HEAD")
	const run = "01234567-1234-4234-a234-0123456789ab"
	t.Run("branch-retry", func(t *testing.T) {
		const sid, key = "branch-retry-fixture", "keyed-workspace"
		dir := e.commandDir(sid, key)
		w := filepath.Join(dir, "worktree")
		expected := "custom/" + contract.WorkspaceSession(sid, key)
		git(top, "branch", expected)
		git(top, "worktree", "add", "-q", "-b", "follow-up", w)
		cmd := typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": sid, "hostId": "local", "payload": M{
			"retentionTeardown": true, "workingDirectory": top, "workspaceKey": key, "deleteBranch": true,
			"project": M{"worktree": M{"branchPrefix": "custom"}},
		}})
		keep := func(t *testing.T, reason string) {
			t.Helper()
			got := e.teardownSession(cmd, "c", sid)
			if got.Removed || str0(got.Reason) != reason || !exists(w) {
				t.Fatalf("teardown = %+v, reason %q, want kept for %q", got, str0(got.Reason), reason)
			}
		}
		keep(t, "worktree-branch-mismatch")
		git(w, "switch", "--detach")
		keep(t, "worktree-branch-mismatch")
		git(w, "switch", expected)
		t.Run("transient-probe", func(t *testing.T) {
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			wrapper := filepath.Join(bin, "git")
			if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
for arg do
  if [ "$arg" = symbolic-ref ]; then exit 128; fi
done
exec "${0%/*}/real/git" "$@"
`), 0700); err != nil {
				t.Fatal(err)
			}
			realBin := filepath.Join(bin, "real")
			if err := os.Mkdir(realBin, 0700); err != nil {
				t.Fatal(err)
			}
			// Keep the executable name for Git launchers such as macOS's xcrun.
			if err := os.Symlink(realGit, filepath.Join(realBin, "git")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			keep(t, "worktree-branch-probe-failed")
		})

		requests := make(chan contract.HostInventoryRequest, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req contract.HostInventoryRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad fixture request", http.StatusBadRequest)
				return
			}
			requests <- req
			w.Write([]byte(`{"keep":1,"teardown":[],"unknown":[]}`))
		}))
		defer server.Close()
		e.url = server.URL
		defer func() { e.url = "" }()
		e.inventoryPass([]string{e.sessions}, false, nil)
		select {
		case req := <-requests:
			want := contract.InventoryBranchRef{Workspace: contract.WorkspaceDirectory(key), Sha256: sha([]byte("refs/heads/" + expected))}
			if len(req.Sessions) != 1 || req.Sessions[0].Id != sid || req.Sessions[0].Branches == nil ||
				req.Sessions[0].Branches.StartedAt <= 0 || !slices.Equal(req.Sessions[0].Branches.Refs, []contract.InventoryBranchRef{want}) {
				t.Fatalf("inventory = %+v, want branch evidence %+v", req.Sessions, want)
			}
		default:
			t.Fatal("inventory request was not observed")
		}
		if got := e.teardownSession(cmd, "c", sid); !got.Removed || exists(w) || got.BranchDeleted == nil || !*got.BranchDeleted {
			t.Fatalf("corrected teardown = %+v", got)
		}
		git(top, "show-ref", "--verify", "refs/heads/follow-up")
	})
	for _, cancel := range []bool{false, true} {
		sid := "per-turn-release"
		if cancel {
			sid = "cancelled-release"
		}
		t.Run(sid, func(t *testing.T) {
			dir := e.commandDir(sid, "")
			w := filepath.Join(dir, "worktree")
			branch, kept := "fleet/"+sid, "refs/fleet-kept/"+sid
			git(top, "worktree", "add", "-q", "-b", branch, w)
			mustWriteCleanup(t, filepath.Join(w, "commit.txt"), "committed")
			git(w, "add", "commit.txt")
			git(w, "commit", "-qm", "unpublished")
			mustWriteCleanup(t, filepath.Join(w, "uncommitted.txt"), "working")
			git(w, "update-ref", kept, "HEAD")
			cmd := typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": sid, "hostId": "local", "payload": M{
				"retentionTeardown": true, "preserveSource": true, "releaseWorkspace": true,
				"keepBranch": !cancel, "discardSource": cancel, "project": M{}, "workingDirectory": top,
			}})
			if got := e.teardownSession(cmd, "c", sid); !got.Removed || got.Reason != nil || exists(dir) {
				t.Fatalf("release = %+v, directory exists: %v", got, exists(dir))
			}
			if cancel {
				if got := e.teardownSession(cmd, "c", sid); str0(got.Reason) != "no-worktree" {
					t.Fatalf("repeat cancellation: %+v", got)
				}
				if refs := git(top, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch, kept); refs != "" {
					t.Fatalf("cancelled refs remain: %s", refs)
				}
			} else {
				if git(top, "show", branch+":commit.txt") != "committed" || git(top, "show", kept+":uncommitted.txt") != "working" {
					t.Fatal("release lost recoverable source")
				}
				git(top, "worktree", "add", "-q", w, branch)
				if got, err := os.ReadFile(filepath.Join(w, "commit.txt")); err != nil || string(got) != "committed" {
					t.Fatalf("fresh worktree lost session branch: %q, %v", got, err)
				}
			}
		})
	}
	for _, tc := range []struct {
		session       string
		output        string
		bot           bool
		blocked       bool
		trackedOutput bool
		reason        string
	}{
		{session: "proved", output: "{}"},
		{session: "mixed-output", output: "{}", trackedOutput: true},
		{session: "changed-output", output: "changed after upload", reason: "output-unverified"},
		{session: "bot-conversation", output: "private", bot: true, reason: "bot-retained"},
		{session: "active-journal", output: "{}", blocked: true, reason: string(contract.InventoryOutcomeBusyLaunch)},
	} {
		t.Run(tc.session, func(t *testing.T) {
			dir := e.commandDir(tc.session, "")
			w := filepath.Join(dir, "worktree")
			git(top, "worktree", "add", "-q", "-b", "fleet/"+tc.session, w)
			mustWriteCleanup(t, filepath.Join(w, "tracked"), "staged")
			git(w, "add", "tracked")
			mustWriteCleanup(t, filepath.Join(w, "tracked"), "working")
			mustWriteCleanup(t, filepath.Join(w, "new/filename"), "untracked")
			if err := os.Remove(filepath.Join(w, "deleted")); err != nil {
				t.Fatal(err)
			}
			connected := mustWriteCleanup(t, filepath.Join(w, ".egm/connected/session.json"), "connected")
			draft := mustWriteCleanup(t, filepath.Join(w, ".egm/draft"), "draft")
			if tc.trackedOutput {
				mustWriteCleanup(t, filepath.Join(w, "output/source.txt"), "tracked source")
				git(w, "add", "output/source.txt")
			}
			output := mustWriteCleanup(t, filepath.Join(w, "output/result.json"), tc.output)
			cache := mustWriteCleanup(t, filepath.Join(dir, "go-cache/modules/file"), "cache")
			input := mustWriteCleanup(t, filepath.Join(dir, "input/file"), "input")
			log := mustWriteCleanup(t, filepath.Join(dir, run+".stderr"), "stderr")
			if tc.blocked {
				if _, err := db.Exec("INSERT INTO launches(execution,command,session) VALUES('unresolved','c-old',?)", tc.session); err != nil {
					t.Fatal(err)
				}
			}
			cmd := typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": tc.session, "hostId": "local", "payload": M{
				"retentionTeardown": true, "preserveSource": true, "botConversation": tc.bot,
				"project": M{}, "workingDirectory": top, "outputsStored": true,
				"outputProof": []M{{"name": "result.json", "size": 2, "sha256": retainedFixtureDigest}},
			}})
			got := e.teardownSession(cmd, "c", tc.session)
			if got.Removed != (tc.reason == "") || str0(got.Reason) != tc.reason {
				t.Fatalf("teardown = %+v, reason %q", got, str0(got.Reason))
			}
			switch {
			case got.Removed:
				for _, p := range []string{w, cache, input, log} {
					if exists(p) {
						t.Fatalf("teardown left %s", p)
					}
				}
				ref := "refs/fleet-kept/" + tc.session
				if str0(got.KeptRef) != ref || git(top, "show", ref+":tracked") != "working" ||
					git(top, "show", ref+"^2:tracked") != "staged" || git(top, "show", ref+":new/filename") != "untracked" ||
					git(top, "ls-tree", "-r", ref, "deleted", "output/result.json") != "" {
					t.Fatalf("working tree, index, or output exclusion could not be recovered from %s", ref)
				}
				if tc.trackedOutput && git(top, "show", ref+":output/source.txt") != "tracked source" {
					t.Fatal("tracked source in output was discarded")
				}
			case tc.bot:
				if exists(cache) || exists(log) || exists(connected) || !exists(w) || !exists(input) || !exists(output) || !exists(draft) {
					t.Fatal("bot cleanup removed conversation files or left disposable data")
				}
			default:
				for _, p := range []string{w, output, cache, input, log} {
					if !exists(p) {
						t.Fatalf("unverified teardown removed %s", p)
					}
				}
			}
		})
	}
}

// Run logs compact at confirmed completion. The one-hour sweep cannot discard
// the last local files of an upload whose bytes have not been verified.
func TestSessionSweepAndRunLogs(t *testing.T) {
	root := t.TempDir()
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: db}
	t.Setenv("FLEET_TMP_SWEEP_AGE_HOURS", "")
	for _, session := range []string{"stored", "missing-proof"} {
		dir := filepath.Join(e.sessions, session, "output")
		mustWriteCleanup(t, filepath.Join(dir, "result.json"), "{}")
	}
	mustWriteCleanup(t, filepath.Join(e.sessions, "recent", "input", "file"), "input")
	query := "INSERT INTO commands(id,body,terminal) VALUES('c',?,1)"
	if _, err := db.Exec(query, enc(M{"sessionId": "stored", "executionId": "run"})); err != nil {
		t.Fatal(err)
	}
	query = "INSERT INTO transfers(id,kind,state,body,response,created_at) VALUES('artifact','upload','done',?,?,0)"
	if _, err := db.Exec(query, enc(M{"executionId": "run", "name": "result.json", "size": 2, "sha256": retainedFixtureDigest}), enc(M{"state": "stored"})); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-90 * time.Minute)
	for _, session := range []string{"stored", "missing-proof"} {
		if err := filepath.Walk(filepath.Join(e.sessions, session), func(path string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(path, at, at)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"idle-checkout", "busy-checkout"} {
		mustWriteCleanup(t, filepath.Join(e.sessions, id, "worktree", "source"), "source")
		mustWriteCleanup(t, filepath.Join(e.sessions, id, "go-cache", "module"), "cache")
	}
	if _, err := db.Exec("INSERT INTO launches(execution,command,session) VALUES('busy','start','busy-checkout')"); err != nil {
		t.Fatal(err)
	}
	e.sweepLocal(e.sessionSweepRoots(), false, nil, 0)
	if exists(filepath.Join(e.sessions, "stored")) || !exists(filepath.Join(e.sessions, "missing-proof")) || !exists(filepath.Join(e.sessions, "recent")) {
		t.Fatal("one-hour sweep did not respect the artifact proof and file age")
	}
	if exists(filepath.Join(e.sessions, "idle-checkout", "go-cache")) ||
		!exists(filepath.Join(e.sessions, "idle-checkout", "worktree", "source")) ||
		!exists(filepath.Join(e.sessions, "busy-checkout", "go-cache")) {
		t.Fatal("legacy cache sweep lost active work or kept an idle cache")
	}
	dir := filepath.Join(e.sessions, "recent")
	for _, suffix := range []string{".native.jsonl", ".protocol-out.jsonl"} {
		mustWriteCleanup(t, filepath.Join(dir, "run"+suffix), "raw")
	}
	tail := strings.Repeat("b", runStderrTailBytes)
	mustWriteCleanup(t, filepath.Join(dir, "run.stderr"), "cut"+tail)
	e.compactRunLogs(dir, "run")
	got, err := os.ReadFile(filepath.Join(dir, "run.stderr"))
	if err != nil || string(got) != tail || exists(filepath.Join(dir, "run.native.jsonl")) || exists(filepath.Join(dir, "run.protocol-out.jsonl")) {
		t.Fatalf("uncompacted logs or incorrect tail: %v (%d bytes)", err, len(got))
	}
}

func mustWriteCleanup(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHostVolumeAndUrgentSweep(t *testing.T) {
	free, total := parseWindowsVolume("19000000000 1000000000000\r\n")
	if !contract.HostDiskLow(free, total) || *free != 19e9 || *total != 1e12 {
		t.Fatalf("Windows volume readback = %v / %v", free, total)
	}
	for _, invalid := range []string{"", "111 100", "0 0", "garbage 123", "1 100 2 100"} {
		free, total := parseWindowsVolume(invalid)
		if free != nil || total != nil {
			t.Fatalf("invalid reading %q produced a reading", invalid)
		}
	}
	var e executor
	sweepCount := 0
	got, capacity := e.placementDisk(func() (*float64, *float64) {
		if sweepCount == 0 {
			return free, total
		}
		return new(70e9), total
	}, func(int64, int) { sweepCount++ })
	if sweepCount != 1 || contract.HostDiskLow(got, capacity) || *got != 70e9 {
		t.Fatal("placement used the observation from before the urgent sweep")
	}
}

func TestSessionDiskCensus(t *testing.T) {
	root := t.TempDir()
	mustWriteCleanup(t, filepath.Join(root, "s", "go-cache", "modules", "x"), "123")
	mustWriteCleanup(t, filepath.Join(root, "s", "01234567-1234-4234-a234-0123456789ab.stderr"), "4567")
	mustWriteCleanup(t, filepath.Join(root, "s", "workspaces", "key", "worktree", "src"), "abcde")
	mustWriteCleanup(t, filepath.Join(root, "s", "workspaces", "key", "worktree", ".egm", "connected", "x"), "abcdef")
	mustWriteCleanup(t, filepath.Join(root, "s", "workspaces", "key", "input", "x"), "1234567")
	if err := os.MkdirAll(filepath.Join(root, "s", "workspaces", "key", "go-cache"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "old-without-worktree"), 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, "old-without-worktree"), old, old); err != nil {
		t.Fatal(err)
	}
	_, d := takeInventory([]string{root}, nil)
	for _, item := range []struct {
		got  *float64
		want float64
	}{
		{d.SessionsGoCache, 3}, {d.SessionsLogs, 4}, {d.SessionsWorktreeFiles, 5}, {d.SessionsEgm, 6}, {d.SessionsInput, 7},
	} {
		if item.got == nil || *item.got != item.want {
			t.Fatalf("disk census = %+v, want %v", d, item.want)
		}
	}
	if d.SessionGoCacheCount == nil || *d.SessionGoCacheCount != 2 ||
		d.SessionsWithoutWorktreeOlderThanTwoHours == nil || *d.SessionsWithoutWorktreeOlderThanTwoHours != 1 {
		t.Fatalf("directory counts = %+v", d)
	}
	_, d = takeInventory([]string{filepath.Join(root, "unreadable")}, nil)
	if d.SessionGoCacheCount != nil || d.SessionsLogs != nil {
		t.Fatalf("missing census presented as known: %+v", d)
	}
}
