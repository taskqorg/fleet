package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/obs"
)

// The real inventory and cleanup paths use the same opaque workspace identity.
// An overlapping launch protects the output, and unverified paths stay unknown.
func TestPersonalOutputWorkspaceTrace(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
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
	t.Cleanup(server.Close)
	e := &executor{root: root, sessions: filepath.Join(root, "sessions"), host: "fixture-host", url: server.URL, db: journal(t)}
	const session, execution, workspace = "fixture-session", "fixture-execution", "fixture-workspace"
	dir := e.commandDir(session, workspace)
	worktree := filepath.Join(dir, "worktree")
	mustWriteCleanup(t, filepath.Join(worktree, ".git"), "fixture registration")
	mustWriteCleanup(t, filepath.Join(worktree, "source"), "source fixture")
	output := mustWriteCleanup(t, filepath.Join(worktree, "output", "private-result"), "output fixture")
	input := mustWriteCleanup(t, filepath.Join(dir, "input", "private-input"), "input fixture")

	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "personal-output.cleanup" {
			spans = append(spans, s)
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	e.inventoryPass([]string{e.sessions}, false, nil)
	var req contract.HostInventoryRequest
	select {
	case req = <-requests:
	default:
		t.Fatal("inventory request was not observed")
	}
	var keys map[string]map[string]string
	if err := json.Unmarshal(req.PersonalOutputKeys, &keys); err != nil {
		t.Fatal(err)
	}
	key := keys[session][contract.WorkspaceDirectory(workspace)]
	if len(key) != 32 || len(req.Sessions) != 1 || req.Sessions[0].Output == nil || !*req.Sessions[0].Output {
		t.Fatal("missing key for the workspace counted by inventory")
	}

	if err := e.launch(execution, "fixture-start", session); err != nil {
		t.Fatal(err)
	}
	project := M{"data": "personal"}
	teardown := typedCommand(M{"kind": "teardown", "id": "fixture-teardown", "executionId": execution,
		"sessionId": session, "payload": M{"project": project, "workspaceKey": workspace, "retentionTeardown": true}})
	if result := e.teardownSession(teardown, "fixture-teardown", session); str0(result.Reason) != string(contract.InventoryOutcomeBusyLaunch) || !exists(output) || !exists(input) {
		t.Fatal("the overlapping launch did not protect staging")
	}
	run := typedCommand(M{"kind": "start", "id": "fixture-start", "executionId": execution,
		"sessionId": session, "payload": M{"project": project, "workspaceKey": workspace}})
	e.personalOutputCollectionSkipped(run, dir)
	if !exists(output) || !exists(input) {
		t.Fatal("a skipped collection removed staging")
	}
	e.dropPersonalOutput(run, dir, []string{"worktree", "output"})
	if exists(output) || exists(input) || !exists(filepath.Join(worktree, "source")) {
		t.Fatal("run-end staging cleanup changed")
	}
	link := filepath.Join(root, "unverified")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if got := e.observePersonalOutput(link, "skipped"); got != "unknown" {
		t.Fatalf("unverified workspace read as %q", got)
	}
	want := []string{"skipped", "skipped", "absent"}
	if len(spans) != len(want) {
		t.Fatalf("cleanup observations = %d, want %d", len(spans), len(want))
	}
	for i, span := range spans {
		if span.TraceID != key || span.Attrs["fleet.cleanup.outcome"] != want[i] || str0(span.ExecutionID) != execution {
			t.Fatalf("cleanup observation %d did not match the scan key and outcome", i)
		}
		for _, private := range []string{root, session, workspace, "private-result", "private-input", "output fixture", "input fixture"} {
			if strings.Contains(enc(span), private) {
				t.Fatal("cleanup observation exposed fixture data")
			}
		}
	}
}

// Requirement: docs/designs/fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind: a run's stored outputs
// are not work, so a teardown with outputs stored removes the worktree that only output/ made dirty, and an unknown
// session's output remains until its retention can be verified. Risk: untracked output/ keeps every pipeline worktree forever
// (2026-11-26: 502 left on three hosts).
func TestTeardownDropsStoredOutput(t *testing.T) {
	top, root := t.TempDir(), t.TempDir()
	top, _ = filepath.EvalSymlinks(top)
	root, _ = filepath.EvalSymlinks(root)
	git := func(d string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", d, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatal(args, err, string(out))
		}
	}
	git(top, "init", "-q", "-b", "main")
	git(top, "commit", "-q", "--allow-empty", "-m", "base")
	git(top, "remote", "add", "origin", "https://example.invalid/r.git")
	git(top, "update-ref", "refs/remotes/origin/main", "main")
	add := func(session string) string {
		dir := filepath.Join(root, "sessions", session)
		w := filepath.Join(dir, "worktree")
		git(top, "worktree", "add", "-q", "--no-track", "-b", "fleet/"+session, w, "main")
		os.MkdirAll(filepath.Join(w, "output"), 0o755)
		os.WriteFile(filepath.Join(w, "output", "result.json"), []byte("{}"), 0o600)
		return dir
	}
	const id = "00000000-0000-4000-8000-000000000001" // invented session ID
	kept := add(id)
	if r := teardownWith(kept, id, top, proj(M{}), teardownOptions{}); r.Removed || str0(r.Reason) != "output-unverified" {
		t.Fatal("output must keep the worktree without outputsStored", r)
	}
	stored := add("stored")
	if r := teardownWith(stored, "stored", top, proj(M{}), teardownOptions{outputProof: []contract.TeardownOutput{{
		Name: "result.json", Size: 2, Sha256: "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
	}}, deleteBranch: true}); !r.Removed {
		t.Fatal("stored outputs kept the worktree", str0(r.Reason))
	}
	unknown := add("unknown")
	key, err := inventorySecret(root)
	if err != nil {
		t.Fatal(err)
	}
	diagnostic := &inventoryDiagnostic{host: "windows-fixture", secret: key}
	entries, disk := takeInventory([]string{filepath.Join(root, "sessions")}, diagnostic)
	if len(entries) != 2 || *disk.SessionsWorktreeCount != 2 || !entries[0].output {
		t.Fatal("inventory", len(entries), *disk.SessionsWorktreeCount)
	}
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	worktree := filepath.Join(kept, "worktree")
	if err := os.WriteFile(filepath.Join(worktree, "dirty"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	const brokenID = "00000000-0000-4000-8000-000000000002"
	broken := filepath.Join(root, "legacy", brokenID, "workspaces", "fixture", "worktree")
	if err := os.MkdirAll(broken, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".git"), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries = append(entries, inventoryEntry{id: brokenID, root: filepath.Join(root, "legacy"), legacy: true, worktrees: []string{broken}})
	e := &executor{db: db}
	a := answer{kind: answerOK, value: json.RawMessage(`{"keep":1,"teardown":[],"unknown":["unknown","00000000-0000-4000-8000-000000000001","00000000-0000-4000-8000-000000000002"],"inventoryAt":456}`)}
	report, c := e.reconcileInventory(123, entries, a, diagnostic)
	if err := report.Validate(); err != nil {
		t.Fatal(err)
	}
	if report.Response != contract.InventoryResponseReceived || report.StartedAt != 123 || report.InventoryAt == nil || *report.InventoryAt != 456 {
		t.Fatalf("uncorrelated report: %+v", report)
	}
	if c.dirs != 0 || !exists(filepath.Join(unknown, "worktree")) || !exists(worktree) {
		t.Fatal("unexpected removal", c)
	}
	if len(report.Candidates) != 3 {
		t.Fatalf("candidates: %+v", report.Candidates)
	}
	protected, removed := report.Candidates[0], report.Candidates[1]
	if removed.Outcome != contract.InventoryOutcomeOwnershipUnverified || removed.SessionId != nil || removed.Root != contract.InventoryRootEffective ||
		protected.Outcome != contract.InventoryOutcomeOwnershipUnverified || str0(protected.SessionId) != id || protected.Root != contract.InventoryRootEffective ||
		protected.Layout != contract.InventoryLayoutDirect {
		t.Fatalf("outcomes: %+v", report.Candidates)
	}
	if got := report.Candidates[2]; got.Outcome != contract.InventoryOutcomeGitCommonDirError ||
		got.Layout != contract.InventoryLayoutWorkspace || got.Root != contract.InventoryRootLegacy || str0(got.SessionId) != brokenID {
		t.Fatalf("broken workspace: %+v", got)
	}
	reloaded, err := inventorySecret(root)
	if err != nil {
		t.Fatal(err)
	}
	next := &inventoryDiagnostic{host: diagnostic.host, secret: reloaded}
	otherHost := &inventoryDiagnostic{host: "other-fixture", secret: reloaded}
	if k := diagnostic.key(unknown); k != next.key(unknown) || k == otherHost.key(unknown) {
		t.Fatal("diagnostic keys must survive a restart and stay host-scoped")
	}
	if diagnostic.incomplete || len(diagnostic.sample.Directories) != 3 ||
		len(diagnostic.sample.Reconciled) != 3 ||
		diagnostic.sample.Reconciled[1].Key != diagnostic.key(unknown) ||
		diagnostic.sample.Reconciled[1].Outcome != contract.InventoryOutcomeOwnershipUnverified ||
		diagnostic.sample.Reconciled[2].Outcome != contract.InventoryOutcomeGitCommonDirError {
		t.Fatalf("invalid projected outcome: %+v", diagnostic.sample)
	}
	if wire := enc(diagnostic.sample); strings.Contains(wire, root) || strings.Contains(wire, id) {
		t.Fatal("diagnostic exposed a directory path or session identifier")
	}
}

// Failed scheduled exchanges expose a class even when no candidate can be evaluated.
func TestInventoryResponseFailure(t *testing.T) {
	e := &executor{}
	last := &pendingInventoryDiagnostic{at: 122}
	e.inventorySend.Store(last)
	d := &inventoryDiagnostic{}
	const rawDetail = "/fixture/private/path"
	for _, tc := range []struct {
		answer answer
		want   contract.InventoryResponse
	}{
		{answer{kind: answerRetry, text: rawDetail}, contract.InventoryResponseResponseFailed},
		{answer{kind: answerEdge, status: 200, text: rawDetail}, contract.InventoryResponseDecodeFailed},
		{answer{kind: answerOK, value: json.RawMessage(`{"unknown":false}`)}, contract.InventoryResponseDecodeFailed},
		{answer{kind: answerOK, value: json.RawMessage(`null`)}, contract.InventoryResponseDecodeFailed},
	} {
		report, c := e.reconcileInventory(123, nil, tc.answer, d)
		if report.Response != tc.want || report.InventoryAt != nil || len(report.Candidates) != 0 || c.dirs != 0 {
			t.Fatalf("failed inventory: %+v, %+v", report, c)
		}
		if e.inventorySend.Load() != last {
			t.Fatal("failed inventory replaced pending evidence")
		}
		if b, err := json.Marshal(report); err != nil || strings.Contains(string(b), rawDetail) {
			t.Fatal("failed inventory must expose only classified fields")
		}
	}
	d.incomplete = true
	e.retainInventoryDiagnostic(d, 123)
	if e.inventorySend.Load() != last {
		t.Fatal("incomplete census replaced pending evidence")
	}
}

// Requirement: docs/designs/fleet-host-cleanup.md#5-readings: a top consumer names its whole program even when its
// path has spaces. Risk: "Google Chrome Helper" shows as "Google".
func TestPsConsumer(t *testing.T) {
	p, ok := psConsumer(" 812 fleet-ci-vm  16721196   13-11:57:19 1:23 /Applications/Google Chrome.app/Contents/MacOS/Google Chrome Helper")
	if !ok || p.Pid != 812 || p.User != "fleet-ci-vm" || p.MemBytes != 16721196*1024 || p.Command != "Google Chrome Helper" || p.cpuSeconds != 83 {
		t.Fatalf("consumer = %+v, ok=%v", p, ok)
	}
	if _, ok := psConsumer("812 kirs 10"); ok {
		t.Fatal("short row parsed")
	}
}

func TestInventoryReportsAccountGoCacheByOwner(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".cache", "go-build"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(home, ".cache", "go-build", "f"), []byte("1234"), 0o600)
	reg := filepath.Join(t.TempDir(), "accounts.json")
	os.WriteFile(reg, []byte(`{"claude":{"harness":"claude","home":"`+home+`"}}`), 0o600)
	t.Setenv("FLEET_NATIVE_ACCOUNTS", reg)
	e := &executor{}
	e.sweepAccountGoCaches(accountHomes()) // removes it; the reading still shows the size found
	if r := e.accountGoCacheReading(accountHomes()); r["claude"] != 4 {
		t.Fatalf("reading = %v", r)
	}
}
