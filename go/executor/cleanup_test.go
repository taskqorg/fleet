package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"
)

// Own test O3: cleanup, teardown and a new start delete no work that is in use, not stored elsewhere, or the only copy.
func TestCleanupKeepsWork(t *testing.T) {
	t.Run("session folders", sweepKeepsSessionsInUse)
	t.Run("worktrees made outside Fleet", foreignWorktreesGoWhenMerged)
	t.Run("busy session", preparingSessionIsBusy)
	t.Run("removed checkout", removedCheckoutKeepsDiskTotal)
	t.Run("results without proof", sweepKeepsUnstoredResults)
	t.Run("temporary folders", sweepTmpKeepsFreshFiles)
	t.Run("retention", teardownSavesSource)
	t.Run("lost registrations", registrationSweepKeepsProtectedSessions)
	t.Run("start over a lost worktree", startKeepsRegisteredBranch)
	t.Run("stale folder", staleWorktreeIsSetAside)
	t.Run("private checkout", privateCheckoutKeepsLocalWork)
	t.Run("script files", scriptStagingOutlivesUnknownExit)
	t.Run("stored digest", uploadProofIsTheStoredDigest)
	t.Run("volume trim", volumeTrimStartsNoBoundCall)
	t.Run("wsl exe fallback", wslExeFallbackThroughInit)
	t.Run("urgent sweep", urgentSweepWaitsForAChange)
	t.Run("refused transcript", refusedTranscriptNamesItsReason)
	t.Run("web build store", webBuildStoreIsKeptAndFilled)
}

// A transcript codex does not delete stays, and the error the log prints has what codex said, without credentials.
func refusedTranscriptNamesItsReason(t *testing.T) {
	home := t.TempDir()
	codex := filepath.Join(home, "codex")
	noErr(t, os.WriteFile(codex, []byte("#!/bin/sh\necho \"Error: failed to $1 session; Authorization: Bearer sk-abcdefghijklmnopqrstuvwxyz123456\" >&2\nexit 1\n"), 0o700))
	err := codexDelete(registryEntry{Harness: "codex", Home: home, NativeHome: home, Executable: codex}, "019b0000-0000-7000-8000-000000000001")
	if got := fmt.Sprint(err); !strings.Contains(got, "exit status 1: Error: failed to delete session") || strings.Contains(got, "abcdefghij") {
		t.Errorf("error %q, want the exit status and codex's own words without the credential", got)
	}
}

// A store that lacks the lockfile of origin/main gets one download a day; its failure is named, a check that waited for
// it passes, and no sweep removes it. The store of another project goes.
func webBuildStoreIsKeptAndFilled(t *testing.T) {
	checkout, bin := fixtureRepo(t), t.TempDir()
	root, err := canon(t.TempDir())
	noErr(t, err)
	runGit(t, checkout, "tag", "origin/main") // must not win over the remote branch
	mustWriteCleanup(t, filepath.Join(checkout, "package.json"), "{}")
	mustWriteCleanup(t, filepath.Join(checkout, "pnpm-lock.yaml"), "new")
	runGit(t, checkout, "add", ".")
	runGit(t, checkout, "commit", "-qm", "lock")
	runGit(t, checkout, "update-ref", "refs/remotes/origin/main", "HEAD")
	mustWriteCleanup(t, filepath.Join(checkout, "pnpm-lock.yaml"), "old")
	// The registry answers from its second call on.
	pnpm, calls := filepath.Join(bin, "pnpm"), filepath.Join(bin, "calls")
	noErr(t, os.WriteFile(pnpm, []byte("#!/bin/sh\nfor store; do :; done\n"+
		"case \"$*\" in *--offline*) [ -d \"$store/v10\" ]; exit;; esac\necho \"$(cat pnpm-lock.yaml) $*\" >> "+calls+
		"\n[ $(wc -l < "+calls+") -gt 1 ] || { echo ERR_PNPM_FETCH_503; exit 1; }\nmkdir -p \"$store/v10\"\n"), 0o700))
	tried := filepath.Join(root, "web-build-fill-"+sha([]byte("new")))
	for i, step := range []struct{ calls, failure string }{{"1", "ERR_PNPM_FETCH_503"}, {"1", "ERR_PNPM_FETCH_503"}, {"2", ""}, {"2", ""}} {
		if i == 2 {
			yesterday := time.Now().Add(-24 * time.Hour)
			noErr(t, os.Chtimes(tried, yesterday, yesterday))
		}
		err := verifyPnpmStore(root, webBuildProject, checkout, pnpm, nil)
		if (err == nil) != (step.failure == "") || err != nil && !strings.Contains(err.Error(), step.failure) {
			t.Errorf("check %d: %v, want %q", i+1, err, step.failure)
		}
		b, _ := os.ReadFile(calls)
		if got := strings.Count(string(b), "new install --frozen-lockfile --ignore-scripts"); strconv.Itoa(got) != step.calls {
			t.Errorf("check %d: %d downloads, want %s: %s", i+1, got, step.calls, b)
		}
	}
	other := filepath.Join(root, "go-cache", sha([]byte("other")), "pnpm-store", "v10")
	noErr(t, os.MkdirAll(other, 0o700))
	if units := boundedUnits(root, maxEvictionTier); len(units) != 1 || units[0].path != other {
		t.Errorf("the sweep may remove %v, want only %s", units, other)
	}
}

// When binfmt_misc has no WSLInterop entry, starting a Windows .exe fails with ENOEXEC and retries once through /init
// with the kernel's P-flag argument vector; repeated identical failures log only once per state change.
func wslExeFallbackThroughInit(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "powershell.exe")
	noErr(t, os.WriteFile(exe, []byte("not-an-elf\n"), 0o700))
	fakeInit := filepath.Join(dir, "init")
	noErr(t, os.WriteFile(fakeInit, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o700))

	prevInit := wslInit
	t.Cleanup(func() { wslInit = prevInit })
	wslInit = fakeInit

	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })

	cmd := newCmd(exe, "")
	cmd.Args = append(cmd.Args, "-NoProfile", "-Command", "ok")
	var out bytes.Buffer
	cmd.Stdout = &out
	proc, err := spawnWindowsExe(supervise.Spec{Cmd: cmd, Deadline: 4 * time.Second, KillLeftovers: true})
	noErr(t, err)
	noErr(t, proc.Wait())
	want := strings.Join([]string{exe, exe, "-NoProfile", "-Command", "ok"}, "\n") + "\n"
	if out.String() != want {
		t.Errorf("fallback args:\ngot:  %q\nwant: %q", out.String(), want)
	}
	if len(spans) != 1 || spans[0].Name != "exec.powershell.exe" || spans[0].Outcome != "ok" {
		t.Errorf("fallback spans = %+v, want single ok exec.powershell.exe span", spans)
	}

	wslInit = filepath.Join(dir, "missing-init")
	_, failErr := spawnWindowsExe(supervise.Spec{Cmd: newCmd(exe, ""), Deadline: 4 * time.Second, KillLeftovers: true})
	if failErr == nil {
		t.Fatal("expected error when both direct start and /init fail")
	}

	prevOut := log.Writer()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	hostDiskErrMu.Lock()
	prevErr := hostDiskErr
	hostDiskErr = ""
	hostDiskErrMu.Unlock()
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		hostDiskErrMu.Lock()
		hostDiskErr = prevErr
		hostDiskErrMu.Unlock()
	})

	noteHostDiskState(failErr)
	noteHostDiskState(failErr)
	if n := strings.Count(logs.String(), "host volume:"); n != 1 {
		t.Errorf("repeated failure logged %d times, want 1: %s", n, logs.String())
	}
	noteHostDiskState(nil)
	noteHostDiskState(failErr)
	if n := strings.Count(logs.String(), "host volume:"); n != 2 {
		t.Errorf("failure after recovery logged %d times total, want 2: %s", n, logs.String())
	}
}

// Below the reserve a sweep that did not restore it repeats after an hour or after a further loss, not on every pass.
func urgentSweepWaitsForAChange(t *testing.T) {
	const gb = 1e9
	e, free, tiers := &executor{}, 150*gb, []int{}
	for _, step := range []struct {
		name   string
		change func()
		want   []int // tiers of all sweeps so far
	}{
		{"low", func() {}, []int{0}},
		{"an hour later", func() { e.urgent.at = e.urgent.at.Add(-urgentEscalationEvery) }, []int{0, 1}},
		{"29 GB less", func() { free -= 29 * gb }, []int{0, 1}},
		{"30 GB less", func() { free -= gb }, []int{0, 1, 2}},
		{"restored", func() { free = 250 * gb }, []int{0, 1, 2}},
		{"low again", func() { free = 150 * gb }, []int{0, 1, 2, 0}},
	} {
		step.change()
		for range 3 {
			e.placementDisk(func() (*float64, *float64) { return new(free), new(2000 * gb) },
				func(_ int64, tier int) { tiers = append(tiers, tier) })
		}
		if !slices.Equal(tiers, step.want) {
			t.Errorf("%s: sweeps at tiers %v, want %v", step.name, tiers, step.want)
		}
	}
}

// fstrim runs where it is found and permitted; where it is missing or refused the ledger has the reason, and a call
// that is bound to fail is not started.
func volumeTrimStartsNoBoundCall(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	program := func(name, script string) string {
		p := filepath.Join(dir, name)
		noErr(t, os.WriteFile(p, []byte("#!/bin/sh\necho x >> '"+calls+"'\n"+script+"\n"), 0o700))
		return p
	}
	works := program("works", "exit 0")
	// The message of util-linux fstrim run without the capability on the WSL host; another locale words it differently.
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	refuses := program("refuses", `[ "$LC_ALL" = C ] && echo "fstrim: $2: FITRIM ioctl failed: Operation not permitted"; exit 1`)
	closed := mustWriteCleanup(t, filepath.Join(dir, "closed"), "") // installed, not executable
	root := mustWriteCleanup(t, filepath.Join(dir, "root"), "CapEff:\t000001ffffffffff\n")
	user := mustWriteCleanup(t, filepath.Join(dir, "user"), "CapEff:\t0000000000000000\n")
	for _, tc := range []struct {
		name, program, status, state, reason string
		calls                                int // after two sweeps
	}{
		{"found", works, root, "ok", "", 2},
		{"missing", filepath.Join(dir, "none"), root, "missing", "no fstrim program", 0},
		{"not executable", closed, root, "refused", "permission denied", 0},
		{"no capability", works, user, "refused", "CAP_SYS_ADMIN", 0},
		{"refused by the kernel", refuses, root, "refused", "Operation not permitted", 1},
	} {
		noErr(t, os.RemoveAll(calls))
		trim := &volumeTrim{places: []string{tc.program}, status: tc.status}
		for range 2 {
			if state, reason := trim.run(dir); state != tc.state || !strings.Contains(reason, tc.reason) {
				t.Errorf("%s: %s (%s)", tc.name, state, reason)
			}
		}
		if raw, _ := os.ReadFile(calls); strings.Count(string(raw), "x") != tc.calls {
			t.Errorf("%s: %d calls, want %d", tc.name, strings.Count(string(raw), "x"), tc.calls)
		}
	}
}

// A worktree goes when its code is in the default branch, also by a squash; an edit, an own ignored file or a
// change that differs in whitespace keeps it.
func foreignWorktreesGoWhenMerged(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "main")
	git := func(dir string, args ...string) {
		t.Helper()
		c := hardenedGit(append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatal(args, string(out))
		}
	}
	write := func(path, body string) { noErr(t, os.WriteFile(path, []byte(body), 0o600)) }
	noErr(t, os.Mkdir(main, 0o700))
	git(main, "init", "-b", "main")
	write(filepath.Join(main, ".gitignore"), "own\n")
	git(main, "add", ".")
	git(main, "commit", "-m", "base")
	for _, name := range []string{"merged", "squashed", "spaced", "changed", "ignored"} {
		w := filepath.Join(root, name)
		git(main, "worktree", "add", "-b", name, w)
		if name == "squashed" {
			write(filepath.Join(w, "a"), "one\n")
			git(w, "add", ".")
			git(w, "commit", "-m", "one")
			write(filepath.Join(w, "b"), "two\n")
			git(w, "add", ".")
			git(w, "commit", "-m", "two")
		}
		if name == "spaced" {
			write(filepath.Join(w, "s"), "'a b'\n")
			git(w, "add", ".")
			git(w, "commit", "-m", "spaced")
		}
	}
	git(main, "merge", "--squash", "squashed")
	git(main, "commit", "-m", "squash")
	write(filepath.Join(main, "s"), "'ab'\n") // the same line but for a space
	git(main, "add", "s")
	git(main, "commit", "-m", "other")
	write(filepath.Join(main, "own"), "mine") // the ignored copy differs by the last newline
	git(main, "update-ref", "refs/remotes/origin/main", "HEAD")
	git(main, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	write(filepath.Join(root, "changed", "a"), "edit\n")
	write(filepath.Join(root, "ignored", "own"), "mine\n")
	age(t, filepath.Join(main, ".git"), 72*time.Hour)
	t.Setenv("FLEET_PROJECT_ROOTS", root)
	e := &executor{db: journal(t), root: t.TempDir(), sessions: t.TempDir()}
	e.cleanupDB = e.db
	_, err := e.db.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c',json_object('payload',json_object('workingDirectory',?)),1)`, main)
	noErr(t, err)
	c := e.sweepForeignWorktrees(t.Context(), nil, e.knownRepositories(t.Context()))
	for name, kept := range map[string]bool{"merged": false, "squashed": false, "spaced": true, "changed": true, "ignored": true} {
		if exists(filepath.Join(root, name)) != kept {
			t.Errorf("%s kept = %t %v", name, !kept, c.worktreesKept)
		}
	}
}

func age(t *testing.T, root string, by time.Duration) {
	t.Helper()
	at := time.Now().Add(-by)
	noErr(t, filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, at, at)
	}))
}

func sweepKeepsSessionsInUse(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"done/input", "busy", "wt/worktree", "aside/worktree.stale-1", "ws/workspaces/k/worktree"} {
		noErr(t, os.MkdirAll(filepath.Join(root, d), 0o700))
	}
	age(t, root, 48*time.Hour)
	noErr(t, os.MkdirAll(filepath.Join(root, "fresh"), 0o700))
	c := sweepSessions([]string{root, filepath.Join(root, "missing")}, func(s string) contract.InventoryOutcome {
		if s == "busy" {
			return contract.InventoryOutcomeBusyLaunch
		}
		return ""
	}, 24*time.Hour, time.Now())
	if c.dirs != 1 {
		t.Errorf("%+v", c)
	}
	for d, want := range map[string]bool{"done": false, "fresh": true, "busy": true, "wt": true, "aside": true, "ws": true} {
		if exists(filepath.Join(root, d)) != want {
			t.Errorf("session %s kept = %t", d, !want)
		}
	}
}

// A declared folder that is not a Git checkout counts with its files and does not hide the host total; one that
// cannot be read still does, by name.
func removedCheckoutKeepsDiskTotal(t *testing.T) {
	root, err := canon(t.TempDir())
	noErr(t, err)
	live, old := filepath.Join(root, "live"), filepath.Join(root, "old")
	noErr(t, os.MkdirAll(old, 0o700))
	noErr(t, exec.Command("git", "init", "-q", live).Run())
	e := &executor{db: journal(t), root: t.TempDir(), sessions: t.TempDir(), host: "h"}
	e.cleanupDB = e.db
	own := filepath.Join(e.root, "checkouts", "own") // an earlier checkout in the executor's own directory
	noErr(t, exec.Command("git", "init", "-q", own).Run())
	declare := func(path string) {
		_, err := e.db.Exec(`INSERT INTO commands(id,body,terminal) VALUES(?1,json_object('payload',json_object('projectId',?1,'project',
			json_object('environments',json_array(json_object('hostId','h','checkoutPath',?1))))),1)`, path)
		noErr(t, err)
	}
	for _, path := range []string{live, old, own} {
		declare(path)
	}
	check := func(gap string, oldCounts bool) {
		t.Helper()
		scan := newDiskFileScan()
		projects, _, n, complete := e.measureCheckoutAllocation(e.knownRepositories(t.Context()), scan)
		if derefInt64(projects[live].BaseCheckouts) == 0 || derefInt64(projects[own].BaseCheckouts) == 0 || complete != (gap == "") || scan.gap != gap || (derefInt64(projects[old].BaseCheckouts) > 0) != oldCounts {
			t.Errorf("%d bytes, complete %t, gap %q, projects %+v", n, complete, scan.gap, projects)
		}
	}
	check("", false)
	noErr(t, os.WriteFile(filepath.Join(old, "left"), []byte("left"), 0o600))
	check("", true)
	linked, inner := filepath.Join(root, "linked"), filepath.Join(old, "inner")
	noErr(t, os.Mkdir(linked, 0o700))
	noErr(t, os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+filepath.Join(root, "gone")), 0o600))
	declare(linked)
	check(linked+": not a usable Git checkout", true) // the main repository of a linked worktree is missing
	noErr(t, os.RemoveAll(linked))
	check("", true) // a folder that is gone holds nothing
	if os.Geteuid() == 0 {
		return // root reads every folder
	}
	noErr(t, os.Mkdir(inner, 0o700))
	noErr(t, os.Chmod(old, 0))
	t.Cleanup(func() { _ = os.Chmod(old, 0o700) })
	check(old+": permission denied", false)
	declare(inner)
	check(inner+": permission denied", false) // its parent cannot be read
	e.readinessCache.setTargets(nil)
	check(old+": permission denied", false) // only a finished command names inner
	e.readinessCache.setTargets([]contract.HostReadinessTarget{{Project: "p", CheckoutPath: &inner}})
	check(inner+": permission denied", false) // a project has its checkout there
	e.readinessCache.setTargets(nil)
	_, err = e.db.Exec("UPDATE commands SET terminal=0 WHERE id=?", inner)
	noErr(t, err)
	check(inner+": permission denied", false) // a running command names it
}

func preparingSessionIsBusy(t *testing.T) {
	e := &executor{db: journal(t)}
	for _, q := range []string{
		`INSERT INTO commands(id,body,terminal) VALUES('c1','{"sessionId":"prep"}',0),('c2','{"sessionId":"done"}',1),('c4','{"executionId":"host-job"}',0)`,
		`INSERT INTO launches(execution,command,session) VALUES('x','c3','run')`,
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for s, want := range map[string]bool{"prep": true, "run": true, "host-job": true, "done": false, "none": false} {
		if (e.sessionCleanupBlock(s) != "") != want {
			t.Errorf("session %s busy = %t", s, !want)
		}
	}
	e.db.Close()
	if e.sessionCleanupBlock("none") != contract.InventoryOutcomeJournalReadError {
		t.Error("an unreadable journal reads as an idle session")
	}
}

func sweepKeepsUnstoredResults(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "journal.sqlite")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	noErr(t, err)
	t.Cleanup(func() { old.Close() })
	sections, err := journalSections()
	noErr(t, err)
	// Version 14 predates the cleanup indexes. Use the actual journal writers on that schema, then upgrade.
	_, err = old.Exec(strings.Join(sections[:14], "\n") + "\nPRAGMA user_version=14")
	noErr(t, err)
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: old}
	t.Setenv("FLEET_TMP_SWEEP_AGE_HOURS", "")
	t.Setenv("HOME", t.TempDir()) // the sweep trims the Go cache of the user
	for _, session := range []string{"stored", "missing-proof", "legacy", "verifying"} {
		mustWriteCleanup(t, filepath.Join(e.sessions, session, "output", "result.json"), "{}")
		noErr(t, e.run(M{"kind": "stop", "id": "command-" + session, "executionId": "run-" + session, "sessionId": session}))
	}
	for _, session := range []string{"stored", "legacy", "verifying"} {
		job := transferJob{ExecutionId: "run-" + session, Name: "result.json", Size: new(uint64(2))}
		if session != "legacy" {
			job.Digest = retainedFixtureDigest
		}
		state := "stored"
		if session == "verifying" {
			state = "verifying"
		}
		noErr(t, enqueue(old, session, "upload", job))
		noErr(t, settleJob(old, "local", session, "upload", job, 0, M{"state": state}, nil))
	}
	noErr(t, old.Close())
	db, err := openJournal(path)
	noErr(t, err)
	t.Cleanup(func() { db.Close() })
	reader, err := openJournalReader(path)
	noErr(t, err)
	t.Cleanup(func() { reader.Close() })
	e.db, e.ex, e.cleanupDB = db, db, reader
	age(t, e.sessions, 90*time.Minute)

	stored := filepath.Join(e.sessions, "stored")
	quarantine := filepath.Join(e.sessions, ".sweep-stored")
	observed, err := os.Lstat(stored)
	noErr(t, err)
	accepted, block := sessionCleanupState(t.Context(), reader, "stored", "")
	if block != "" {
		t.Fatal(block)
	}
	noErr(t, e.proveSessionOutputs(stored, "stored"))

	other := typedCommand(M{"kind": "start", "id": "other-command", "executionId": "other-run", "sessionId": "other"})
	wdir := workerDirFor(root, "other-run")
	noErr(t, os.MkdirAll(wdir, 0o700))
	events, err := os.Create(filepath.Join(wdir, "events.jsonl"))
	noErr(t, err)
	log := workerLogWriter{f: events}
	noErr(t, log.emit(workerRecord{Kind: "native", Native: "worker-session"}))
	noErr(t, events.Close())
	noErr(t, e.launch("other-run", "other-command", "other"))

	// Hold the sweep's reader so a real command and a detached worker's spool can advance before its read finishes.
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(t.Context())
	noErr(t, err)
	t.Cleanup(func() { conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.stopCtx = ctx
	swept := make(chan bool, 1)
	go func() { swept <- e.sweepSessionDirectory(stored, observed, quarantine) }()
	for reader.Stats().WaitCount == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	noErr(t, ctx.Err())

	advanced := make(chan error, 1)
	go func() {
		if err := e.run(M{"kind": "stop", "id": "new-command", "executionId": "new-run", "sessionId": "stored"}); err != nil {
			advanced <- err
			return
		}
		advanced <- e.drainWorkerEvents("other-run", &live{command: other, worker: &liveWorker{dir: wdir}})
	}()
	select {
	case err := <-advanced:
		noErr(t, err)
	case <-ctx.Done():
		t.Fatal("command or worker spool waited for cleanup")
	}
	var seq, delivered int
	noErr(t, db.QueryRow("SELECT worker_seq FROM launches WHERE execution='other-run'").Scan(&seq))
	noErr(t, db.QueryRow(`SELECT count(*) FROM outbox WHERE route=? AND json_extract(body,'$.executionId')='other-run'
		AND json_extract(body,'$.status')='started'`, contract.RouteReceipts.Path).Scan(&delivered))
	if seq != 1 || delivered != 1 {
		t.Fatalf("worker checkpoint = %d and started receipts = %d while cleanup was waiting", seq, delivered)
	}
	cancel()
	if <-swept || !exists(stored) {
		t.Fatal("cancelled sweep removed the directory")
	}
	noErr(t, conn.Close())
	e.stopCtx = t.Context()
	if e.quarantineIdleSession(stored, observed, quarantine, accepted, false) {
		t.Fatal("quarantine reused proof from before an accepted and completed command")
	}

	// The temporary Git folders of publishing servers: one a crash left goes, one in use and every other file stay, also
	// when an executor starts beside a running server.
	spool := func(name string) string { return filepath.Join(e.root, "spool", name) }
	for _, name := range []string{publishingTemp + "left", publishingTemp + "used", "upload"} {
		mustWriteCleanup(t, filepath.Join(spool(name), "HEAD"), "invented")
		age(t, spool(name), 48*time.Hour)
	}
	noErr(t, os.Chtimes(filepath.Join(spool(publishingTemp+"used"), "HEAD"), time.Now(), time.Now()))
	cleanupAtStart(e.root, nil)
	e.sweepLocal(e.sessionSweepRoots(), false, 0)
	if exists(stored) {
		t.Fatal("the sweep kept an idle directory with matching stored bytes")
	}
	if exists(spool(publishingTemp+"left")) || !exists(spool(publishingTemp+"used")) || !exists(spool("upload")) {
		t.Error("the sweep of the spool removed a wrong folder")
	}
	for _, session := range []string{"missing-proof", "legacy", "verifying"} {
		if !exists(filepath.Join(e.sessions, session, "output", "result.json")) {
			t.Fatalf("the sweep removed unproved output for %s", session)
		}
	}
}

func sweepTmpKeepsFreshFiles(t *testing.T) {
	dir := t.TempDir()
	mustWriteCleanup(t, filepath.Join(dir, "stale/a/f"), "12345")
	mustWriteCleanup(t, filepath.Join(dir, "fresh/a/f"), "")
	age(t, dir, 48*time.Hour)
	noErr(t, os.Chtimes(filepath.Join(dir, "fresh/a/f"), time.Now(), time.Now()))
	if c := sweepTmp(dir, "", 24*time.Hour, time.Now()); c.dirs != 1 || exists(filepath.Join(dir, "stale")) || !exists(filepath.Join(dir, "fresh")) {
		t.Fatalf("%+v", c)
	}
}

// fixtureRepo is a repository with one commit, which is also its origin/main.
func fixtureRepo(t *testing.T) string {
	t.Helper()
	top, err := canon(t.TempDir())
	noErr(t, err)
	runGit(t, top, "init", "-q", "-b", "main")
	runGit(t, top, "config", "user.name", "Fixture")
	runGit(t, top, "config", "user.email", "fixture@example.invalid")
	mustWriteCleanup(t, filepath.Join(top, "tracked"), "base")
	runGit(t, top, "add", ".")
	runGit(t, top, "commit", "-qm", "base")
	runGit(t, top, "update-ref", "refs/remotes/origin/main", "HEAD")
	return top
}

func teardownSavesSource(t *testing.T) {
	top := fixtureRepo(t)
	root, err := canon(t.TempDir())
	noErr(t, err)
	t.Setenv("FLEET_PROJECT_ROOTS", top)
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: journal(t)}
	const run = "01234567-1234-4234-a234-0123456789ab"
	var kept []string
	for _, tc := range []struct {
		session, reason           string
		stored, preserve, blocked bool
	}{
		{session: "saved", stored: true, preserve: true},
		{session: "result-not-stored", preserve: true, reason: "output-unverified"},
		{session: "source-not-saved", stored: true, reason: "uncommitted"},
		{session: "running", stored: true, preserve: true, blocked: true, reason: string(contract.InventoryOutcomeBusyLaunch)},
	} {
		w := filepath.Join(e.commandDir(tc.session, ""), "worktree")
		runGit(t, top, "worktree", "add", "-q", "-b", "fleet/"+tc.session, w)
		mustWriteCleanup(t, filepath.Join(w, "commit"), "committed")
		runGit(t, w, "add", "commit")
		runGit(t, w, "commit", "-qm", "unpublished")
		mustWriteCleanup(t, filepath.Join(w, "tracked"), "staged")
		runGit(t, w, "add", "tracked")
		mustWriteCleanup(t, filepath.Join(w, "tracked"), "working")
		mustWriteCleanup(t, filepath.Join(w, "new"), "untracked")
		mustWriteCleanup(t, filepath.Join(w, "output/result.json"), "{}")
		if tc.blocked {
			if _, err := e.db.Exec("INSERT INTO launches(execution,command,session) VALUES('unresolved','c-old',?)", tc.session); err != nil {
				t.Fatal(err)
			}
		}
		payload := M{"retentionTeardown": true, "releaseWorkspace": true, "keepBranch": true, "preserveSource": tc.preserve, "project": M{}, "workingDirectory": top}
		if tc.stored {
			payload["outputsStored"], payload["outputProof"] = true, []M{{"name": "result.json", "size": 2, "sha256": retainedFixtureDigest}}
		}
		got := e.teardownSession(typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": tc.session, "hostId": "local", "payload": payload}), "c", tc.session)
		if got.Removed != (tc.reason == "") || str0(got.Reason) != tc.reason {
			t.Errorf("%s: teardown = %+v, reason %q, want %q", tc.session, got, str0(got.Reason), tc.reason)
			continue
		}
		if tc.reason != "" {
			kept = append(kept, filepath.Join(w, "new"))
			if !tc.stored {
				kept = append(kept, filepath.Join(w, "output/result.json"))
			}
			continue
		}
		ref := "refs/fleet-kept/" + tc.session
		for object, want := range map[string]string{ref + ":tracked": "working", ref + "^2:tracked": "staged", ref + ":new": "untracked", "fleet/" + tc.session + ":commit": "committed"} {
			if got := runGit(t, top, "show", object); got != want {
				t.Errorf("%s = %q, want %q", object, got, want)
			}
		}
	}
	// An idle worktree of an open task goes only with empty output folders and no open launch; the next launch restores it.
	const idle = "0a1b2c3d-1234-4234-a234-0123456789ab"
	dir := e.commandDir(idle, "")
	w := filepath.Join(dir, "worktree")
	runGit(t, top, "worktree", "add", "-q", "-b", "fleet/"+idle, w)
	mustWriteCleanup(t, filepath.Join(w, "tracked"), "staged")
	runGit(t, w, "add", "tracked")
	mustWriteCleanup(t, filepath.Join(w, "new"), "untracked")
	result := mustWriteCleanup(t, filepath.Join(w, "output/sub/result.json"), "{}")
	dehydrate := func(session string) contract.Teardown {
		return e.teardownSession(typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": session, "hostId": "local",
			"payload": M{"retentionTeardown": true, "preserveSource": true, "dehydrate": true, "project": M{}, "workingDirectory": top}}), "c", session)
	}
	launch := func(session string) string { // the restored worktree's status, or the refusal
		w, _, _, _, err := worktree(e.commandDir(session, ""), session, top, true, []string{top}, nil, proj(M{"worktree": M{"startFromOrigin": false}}), "", false, false, false)
		if err != nil {
			return err.Error()
		}
		return runGit(t, w, "status", "--porcelain")
	}
	for _, tc := range []struct{ name, change, reason string }{
		{"file in output", "", "dehydrate-output-kept"},
		{"open launch", "INSERT INTO launches(execution,command,session) VALUES('idle','c-idle','" + idle + "')", string(contract.InventoryOutcomeBusyLaunch)},
		{"empty output", "DELETE FROM launches WHERE session='" + idle + "'", ""},
	} {
		if tc.change != "" {
			_ = os.Remove(result)
			_, err := e.db.Exec(tc.change)
			noErr(t, err)
		}
		got := dehydrate(idle)
		if str0(got.Reason) != tc.reason || got.Removed != (tc.reason == "") || exists(w) != (tc.reason != "") {
			t.Fatalf("%s: teardown = %+v, reason %q, want %q", tc.name, got, str0(got.Reason), tc.reason)
		}
	}
	if got := launch(idle); got != "M  tracked\n?? new" {
		t.Errorf("restored worktree status %q", got)
	}
	// The host can crash at each step after the marker; the next launch still has every file.
	for i, tc := range []struct {
		name      string
		restoring bool
		crash     func(session, w string)
	}{
		{"before the removal, asked again", false, func(session, _ string) { dehydrate(session) }},
		{"folder gone, still registered, swept", false, func(_, w string) {
			mustWriteCleanup(t, filepath.Join(filepath.Dir(w), ".sweep-worktree-1", "worktree", "left"), "")
			noErr(t, os.RemoveAll(w))
			e.sweepWorktreeRegistrations([]string{e.sessions}, []knownRepository{{common: filepath.Join(top, ".git")}})
		}},
		{"halfway through the restore", true, func(_, w string) {
			runGit(t, top, "worktree", "lock", "--reason", "initializing", w)
			noErr(t, os.Remove(filepath.Join(w, "tracked")))
		}},
	} {
		session := fmt.Sprintf("0a1b2c3d-1234-4234-a234-0123456789a%d", i)
		dir := e.commandDir(session, "")
		w := filepath.Join(dir, "worktree")
		runGit(t, top, "worktree", "add", "-q", "-b", "fleet/"+session, w)
		mustWriteCleanup(t, filepath.Join(w, "added"), "staged")
		runGit(t, w, "add", "added")
		mustWriteCleanup(t, filepath.Join(w, "new"), "untracked")
		status, err := dehydrateStatus(w, []string{"-C", w, "status", "--porcelain=v1", "-z", "--untracked-files=all"})
		noErr(t, err)
		ref, err := keepWorktreeSource(dir, w, session, status)
		noErr(t, err)
		noErr(t, writeDehydratedMarker(dir, filepath.Join(dir, dehydratedWorktreeFile), dehydratedWorktree{Repo: top, Commit: runGit(t, top, "rev-parse", ref), Restoring: tc.restoring}))
		tc.crash(session, w)
		if got := launch(session); got != "A  added\n?? new" {
			t.Errorf("crash %s: launch %q", tc.name, got)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, ".sweep-worktree-*")); len(left) != 0 {
			t.Errorf("crash %s: %v stays", tc.name, left)
		}
	}
	// A workspace without a worktree goes with its session directory, unless another workspace of it still has one.
	for session, detail := range map[string]string{"no-worktree": "", "source-not-saved": "directory-kept"} {
		dir := e.commandDir(session, "other")
		mustWriteCleanup(t, filepath.Join(dir, "marker"), "account")
		got := e.teardownSession(typedCommand(M{"kind": "teardown", "id": "c", "executionId": run, "sessionId": session, "hostId": "local",
			"payload": M{"retentionTeardown": true, "releaseWorkspace": true, "keepBranch": true, "preserveSource": true, "workspaceKey": "other", "project": M{}, "workingDirectory": top}}), "c", session)
		if str0(got.Reason) != "no-worktree" || str0(got.Detail) != detail || exists(dir) != (detail != "") {
			t.Errorf("%s: teardown = %+v, reason %q, detail %q, directory there %v", session, got, str0(got.Reason), str0(got.Detail), exists(dir))
		}
	}
	// Each teardown the coordinator hands out ends in a receipt, also of an attempt that failed preparing here; the
	// unsaved work stays.
	e.ex, e.host = e.db, "local"
	for _, tc := range []struct{ id, execution, status, reason string }{
		{"attempt", run + ":attempt:" + run, "completed", "uncommitted"},
		{"malformed", "../" + run, "failed", ""},
	} {
		noErr(t, e.runOrFail(M{"kind": "teardown", "id": tc.id, "executionId": tc.execution, "sessionId": "source-not-saved", "hostId": "local",
			"payload": M{"retentionTeardown": true, "releaseWorkspace": true, "keepBranch": true, "project": M{}, "workingDirectory": top,
				"outputsStored": true, "outputProof": []M{{"name": "result.json", "size": 2, "sha256": retainedFixtureDigest}}}}))
		var status, reason string
		noErr(t, e.db.QueryRow(`SELECT json_extract(body,'$.status'),
			coalesce((SELECT json_extract(body,'$.events[0].data.reason') FROM outbox WHERE route='/api/hosts/events' AND json_extract(body,'$.executionId')=?1),'')
			FROM outbox WHERE route='/api/hosts/receipts' AND json_extract(body,'$.executionId')=?1 ORDER BY id DESC LIMIT 1`, tc.execution).Scan(&status, &reason))
		if status != tc.status || reason != tc.reason {
			t.Errorf("teardown of %s ends %s (%s), want %s (%s)", tc.execution, status, reason, tc.status, tc.reason)
		}
	}
	for _, path := range kept { // the teardown of another session touches none of them
		if !exists(path) {
			t.Errorf("teardown removed %s", path)
		}
	}
}

func registrationSweepKeepsProtectedSessions(t *testing.T) {
	top := fixtureRepo(t)
	root, err := canon(t.TempDir())
	noErr(t, err)
	t.Setenv("FLEET_PROJECT_ROOTS", top)
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), db: journal(t)}
	add := func(n string) (session, work string) {
		session = "00000000-0000-0000-0000-00000000000" + n
		work = filepath.Join(e.sessions, session, "worktree")
		runGit(t, top, "worktree", "add", "-q", "-b", "fleet/"+session, work)
		mustWriteCleanup(t, filepath.Join(work, "staged"), "only staged")
		runGit(t, work, "add", "staged")
		return session, work
	}
	released, lost := add("1")
	_, locked := add("2")
	busy, busyWork := add("3")
	_, unmerged := add("4")
	_, present := add("5")
	runGit(t, top, "worktree", "lock", locked)
	blob := runGit(t, unmerged, "rev-parse", ":staged")
	cmd := exec.Command("git", "-C", unmerged, "update-index", "--index-info")
	cmd.Stdin = strings.NewReader("0 " + strings.Repeat("0", len(blob)) + "\tstaged\n100644 " + blob + " 1\tstaged\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mark index unmerged: %v: %s", err, out)
	}
	if _, err := e.db.Exec(`INSERT INTO commands(id, body) VALUES('busy', json_object('sessionId', ?))`, busy); err != nil {
		t.Fatal(err)
	}
	for i, work := range []string{lost, locked, busyWork, unmerged} { // the staged file is now only in Git's index
		noErr(t, os.Rename(work, filepath.Join(root, strconv.Itoa(i))))
	}
	e.cleanupDB = e.db
	e.sweepWorktreeRegistrations(e.sessionSweepRoots(), e.knownRepositories(t.Context()))
	if got := runGit(t, top, "show", "refs/fleet-kept/"+released+"^2:staged"); got != "only staged" {
		t.Fatalf("saved file = %q", got)
	}
	list := runGit(t, top, "worktree", "list", "--porcelain")
	for work, want := range map[string]bool{lost: false, locked: true, busyWork: true, unmerged: true, present: true} {
		if strings.Contains(list, work) != want {
			t.Errorf("registration of %s kept = %t", work, !want)
		}
	}
}

func startKeepsRegisteredBranch(t *testing.T) {
	e, root := scriptExecutor(t)
	repo := fixtureRepo(t)
	home := filepath.Join(root, "home")
	noErr(t, os.Mkdir(home, 0o700))
	registry := mustWriteCleanup(t, filepath.Join(root, "accounts.json"), enc(M{"fixture": M{
		"harness": "codex", "home": home, "nativeHome": home, "executable": "/usr/bin/false",
	}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_PROJECT_ROOTS", repo)
	const session = "lost"
	work := filepath.Join(t.TempDir(), "worktree")
	runGit(t, repo, "worktree", "add", "-qb", "fleet/"+session, work)
	mustWriteCleanup(t, filepath.Join(work, "staged"), "only copy")
	runGit(t, work, "add", "staged")
	index := runGit(t, work, "rev-parse", "--path-format=absolute", "--git-path", "index")
	noErr(t, os.Rename(work, work+".moved"))
	refs, staged := runGit(t, repo, "show-ref"), sha256File(t, index)
	noErr(t, e.run(M{"id": session, "executionId": session, "sessionId": session, "kind": "start", "payload": M{
		"workingDirectory": repo, "model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture", "project": M{"scripts": M{"setup": "exit 42"}}}}))
	got := failureReasons(t, e, session)
	if len(got) != 1 || !strings.HasPrefix(got[0], "worktree-registration-prunable: ") || lastReceipt(e, session) != "failed" {
		t.Fatalf("start over a lost worktree: %q", got)
	}
	if runGit(t, repo, "show-ref") != refs || sha256File(t, index) != staged || exists(filepath.Join(e.commandDir(session, ""), "worktree")) {
		t.Fatal("the start changed the saved Git state")
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	noErr(t, err)
	return sha(b)
}

func staleWorktreeIsSetAside(t *testing.T) {
	top, dir := fixtureRepo(t), t.TempDir()
	mustWriteCleanup(t, filepath.Join(dir, "worktree", "work.txt"), "only copy")
	w, _, created, ok, err := worktree(dir, "s1", top, true, []string{top}, nil, proj(M{"worktree": M{"startFromOrigin": false}}), "", false, false, false)
	if err != nil || !ok || !created || !exists(filepath.Join(w, ".git")) {
		t.Fatal(err, ok, created)
	}
	result := teardownWith(dir, "s1", top, proj(M{}), teardownOptions{deleteBranch: true, preserveSource: true, refSession: "s1"})
	if result.Removed || str0(result.Reason) != "stale-worktree-unverified" {
		t.Fatalf("teardown = %+v", result)
	}
	if kept, _ := filepath.Glob(filepath.Join(dir, "worktree.stale-*", "work.txt")); len(kept) != 1 {
		t.Fatalf("the only copy is gone: %v", kept)
	}
}

// Antigravity works in a private clone: the shared checkout moves there only without local work, and a run may write no
// other session's Git data.
func privateCheckoutKeepsLocalWork(t *testing.T) {
	const remoteURL = "https://github.com/invented/fleet-executor-fixture.git"
	top := fixtureRepo(t)
	remote := filepath.Join(t.TempDir(), "remote")
	runGit(t, top, "clone", "-q", "--bare", top, remote)
	// The checkout keeps a real remote URL; this git reads that URL from the fixture.
	realGit, err := exec.LookPath("git")
	noErr(t, err)
	bin := t.TempDir()
	noErr(t, os.Mkdir(filepath.Join(bin, "real"), 0o700))
	noErr(t, os.Symlink(realGit, filepath.Join(bin, "real", "git")))
	noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
for arg do
  if [ "$arg" = '`+remoteURL+`' ]; then
    exec "`+bin+`/real/git" -c protocol.file.allow=always -c "url.`+remote+`.insteadOf=$arg" "$@"
  fi
done
exec "`+bin+`/real/git" "$@"
`), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	runGit(t, top, "remote", "add", "origin", remoteURL)
	sibling := filepath.Join(t.TempDir(), "sibling")
	runGit(t, top, "worktree", "add", "-qb", "fleet/sibling", sibling)
	project := proj(M{"repos": []M{{"remote": remoteURL, "forge": "github"}}, "worktree": M{"baseRef": "origin/main"}})
	dir := t.TempDir()
	prepare := func(private bool) (string, error) {
		w, _, _, _, err := worktree(dir, "private-session", top, true, []string{top}, nil, project, "", false, false, private)
		return w, err
	}
	w, err := prepare(false)
	noErr(t, err)
	runGit(t, w, "push", "-q", remote, "HEAD:refs/heads/fleet/private-session")
	local := mustWriteCleanup(t, filepath.Join(w, "local"), "only copy")
	if _, err := prepare(true); err == nil || !exists(local) {
		t.Fatal("a checkout with uncommitted work was replaced")
	}
	runGit(t, w, "add", "local")
	runGit(t, w, "commit", "-qm", "local work")
	if _, err := prepare(true); err == nil || !exists(local) {
		t.Fatal("a checkout with an unpushed commit was replaced")
	}
	runGit(t, w, "reset", "-q", "--hard", "HEAD^")
	w, err = prepare(true)
	noErr(t, err)
	private := runGit(t, w, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd := &exec.Cmd{}
	if err := addAntigravityGitWorkspace(cmd, w); err != nil || !slices.Equal(cmd.Args, []string{"--add-dir", private}) ||
		under(runGit(t, sibling, "rev-parse", "--absolute-git-dir"), private) {
		t.Fatalf("writable Git folders %v, %v", cmd.Args, err)
	}
	link, err := os.ReadFile(filepath.Join(sibling, ".git"))
	noErr(t, err)
	noErr(t, os.WriteFile(filepath.Join(w, ".git"), link, 0o600))
	if err := addAntigravityGitWorkspace(&exec.Cmd{}, w); err == nil {
		t.Fatal("a run may write the Git data of another session")
	}
}

func scriptStagingOutlivesUnknownExit(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		kept          bool
	}{
		{"unknown exit", "unknown", true},
		{"dead process", "unknown", true},
		{"never launched", "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, root := scriptExecutor(t)
			const execution, cid = "script", "script-command"
			body := enc(M{"id": cid, "executionId": execution, "kind": "script", "payload": M{"command": "true", "project": M{"data": "personal"}}})
			if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cid, body); err != nil {
				t.Fatal(err)
			}
			staging := mustWriteCleanup(t, filepath.Join(e.sessionDir(execution), "input", "fixture"), "invented")
			if tc.kept {
				noErr(t, e.launch(execution, cid, execution))
			}
			switch tc.name {
			case "unknown exit":
				wdir := workerDirFor(root, execution)
				mustWriteCleanup(t, filepath.Join(wdir, "exit.json"), enc(workerExit{Status: "unknown", Seq: 5, CleanupUnknown: true}))
				e.live[execution] = &live{command: commandOf(body), worker: &liveWorker{dir: wdir}}
				settle(t, e, execution)
			case "dead process":
				noErr(t, e.own(execution, &live{owned: map[int]string{1<<22 + 7: "fixture-dead"}}))
			}
			noErr(t, e.reconcile())
			if got := lastReceipt(e, cid); got != tc.receipt || len(e.live) != 0 {
				t.Fatalf("receipt = %q, live %d", got, len(e.live))
			}
			sweepSessions([]string{e.sessions}, e.sessionCleanupBlock, 24*time.Hour, time.Now().Add(48*time.Hour))
			if exists(staging) != tc.kept {
				t.Fatalf("staged input kept = %t", !tc.kept)
			}
		})
	}
}

// The store answers that it holds other bytes: the proof that permits deletion names those, not the local file.
func uploadProofIsTheStoredDigest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, enc(M{"artifactId": "stored-before", "state": "stored", "sha256": retainedFixtureDigest, "size": 2}))
	}))
	defer server.Close()
	db := journal(t)
	body := transferJob{Path: mustWriteCleanup(t, filepath.Join(t.TempDir(), "output"), "changed after reservation"), Name: "result.json", ExecutionId: "run"}
	noErr(t, enqueue(db, "upload", "upload", body))
	if _, f := runUpload(newTransferClient(server.URL, "invented", "fixture", nil), db, "upload", &body); f != nil {
		t.Fatalf("upload retry: %+v", f)
	}
	var raw string
	noErr(t, db.QueryRow("SELECT body FROM transfers WHERE id='upload'").Scan(&raw))
	if got := readJob(raw); got.Digest != retainedFixtureDigest || got.Size == nil || *got.Size != 2 {
		t.Fatalf("stored proof = %+v", got)
	}
}

// failureReasons: the preparation.failed reasons the executor queued for an execution.
func failureReasons(t *testing.T, e *executor, execution string) []string {
	t.Helper()
	rows, err := e.db.Query("SELECT body FROM outbox WHERE route='/api/hosts/events'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		rows.Scan(&raw)
		b := decM(raw)
		if jStr(b, "executionId") != execution {
			continue
		}
		for _, ev := range jArr(b, "events") {
			if jStr(ev, "type") == "preparation.failed" {
				out = append(out, jStr(ev, "data", "reason"))
			}
		}
	}
	return out
}
