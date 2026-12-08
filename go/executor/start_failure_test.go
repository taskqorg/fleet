package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/harnessrelease"
	"fleet/obs"
)

// Requirement: Working areas in docs/execution-continuity.md. A missing Git worktree
// can still reserve the session branch and hold its only staged copy.
func TestNativeStartProtectsWorktreeRegistration(t *testing.T) {
	e, root := scriptExecutor(t)
	defer e.db.Close()
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := hardenedGit(append([]string{"-C", dir, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %v failed: %v", args[0], err)
		}
		return string(out)
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "codex-fixture")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := mustWriteCleanup(t, filepath.Join(root, "accounts.json"), enc(M{"fixture": M{
		"harness": "codex", "home": home, "nativeHome": home, "executable": harness,
	}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_PROJECT_ROOTS", repo)

	start := func(t *testing.T, id, session, want string) {
		t.Helper()
		payload := M{"workingDirectory": repo, "model": "gpt-6.1-sol", "effort": "low",
			"account": "fixture", "text": "fixture", "project": M{"scripts": M{"setup": "exit 42"}}}
		if err := e.run(M{"id": id, "executionId": id, "sessionId": session, "kind": "start", "payload": payload}); err != nil {
			t.Fatal(err)
		}
		got := failureReasons(t, e, id)
		if !slices.Equal(got, []string{want}) || lastReceipt(e, id) != "failed" || len(e.live) != 0 {
			t.Fatalf("want preparation failure %q before launch, got %q", want, got)
		}
	}
	read := func(t *testing.T, path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct {
		name, want                string
		missing, locked, intended bool
	}{
		{name: "missing-legacy", missing: true, want: "worktree-registration-prunable: Git still reserves the session branch. Restore the registered worktree or verify recovery of its files and Git state before releasing the registration"},
		{name: "locked-missing", missing: true, locked: true, want: "worktree-registration-locked: Git protects the session branch with a worktree lock"},
		{name: "live", want: "worktree-registration-in-use: Git already registers the session branch"},
		{name: "registered-target", intended: true, want: "worktree-registration-prunable: Git still reserves the intended workspace. Restore the registered worktree or verify recovery of its files and Git state before releasing the registration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(e.commandDir(tc.name, ""), "worktree")
			legacy := filepath.Join(t.TempDir(), "legacy\nworktree")
			branch := "fleet/" + tc.name
			if tc.intended {
				legacy = target
				branch = "fixture/registered-at-target"
			}
			git(repo, "worktree", "add", "-qb", branch, legacy)
			git(legacy, "commit", "-q", "--allow-empty", "-m", "session commit")
			source := "staged-content"
			mustWriteCleanup(t, filepath.Join(legacy, source), "invented staged bytes")
			git(legacy, "add", source)
			mustWriteCleanup(t, filepath.Join(legacy, source), "invented working bytes")
			index := strings.TrimSuffix(git(legacy, "rev-parse", "--path-format=absolute", "--git-path", "index"), "\n")
			if tc.locked {
				git(repo, "worktree", "lock", "--reason", "invented lock\nreason", legacy)
			}
			kept := legacy
			if tc.missing {
				kept = legacy + ".retained"
				if err := os.Rename(legacy, kept); err != nil {
					t.Fatal(err)
				}
			}
			if tc.intended {
				if err := os.Remove(filepath.Join(legacy, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			list := git(repo, "worktree", "list", "--porcelain", "-z")
			if (tc.missing && !tc.locked || tc.intended) && !strings.Contains(list, "\x00prunable gitdir file points to non-existent location\x00") {
				t.Fatal("fixture registration was not marked prunable")
			}
			refs := git(repo, "show-ref")
			staged := read(t, index)
			start(t, tc.name, tc.name, tc.want)
			if git(repo, "show-ref") != refs || git(repo, "worktree", "list", "--porcelain", "-z") != list ||
				!bytes.Equal(read(t, index), staged) || string(read(t, filepath.Join(kept, source))) != "invented working bytes" {
				t.Fatal("preparation changed the preserved Git or working state")
			}
			if exists(target) != tc.intended {
				t.Fatal("preparation changed the intended worktree path")
			}
		})
	}

	// A separate session can check out its branch while unrelated stale and locked registrations remain.
	git(repo, "branch", "fleet/control")
	start(t, "control", "control", "setup-failed")
	if got := git(filepath.Join(e.commandDir("control", ""), "worktree"), "symbolic-ref", "HEAD"); got != "refs/heads/fleet/control\n" {
		t.Fatal("normal branched preparation did not reach setup")
	}
}

// A real kernel rejection crosses the detached worker reply and is retained on the terminal outbox receipt.
func TestNativeSpawnE2BIGReceipt(t *testing.T) {
	e, root := scriptExecutor(t)
	home, nativeHome := filepath.Join(root, "home"), filepath.Join(root, "native-home")
	for _, dir := range []string{home, nativeHome} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	harness, registry := filepath.Join(root, "codex-fixture"), filepath.Join(root, "accounts.json")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Exercise the Linux per-argument and macOS aggregate limits with the same fixture.
	account := M{"harness": "codex", "home": home, "nativeHome": nativeHome, "executable": harness,
		"mcpServers": M{"fixture": M{"transport": "stdio", "command": exe(), "args": []string{strings.Repeat("x", 2<<20)}}}}
	if err := os.WriteFile(registry, []byte(enc(M{"fixture": account})), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	for _, negotiated := range []bool{false, true} {
		cid := "legacy-start"
		if negotiated {
			cid = "typed-start"
		}
		payload := M{"model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture", "readOnly": true,
			"agentConfig": M{"id": "baseline", "model": "gpt-6.1-sol", "effort": "low", "instructions": "fixture",
				"mcpServers": []any{M{"id": "fixture", "data": M{"tools": []string{"inspect"}}}}, "fleetTools": false, "collaborationTools": false}}
		if negotiated {
			payload["observeNativeSpawn"] = true
		}
		if err := e.run(M{"id": cid, "executionId": cid, "sessionId": cid, "kind": "start", "payload": payload}); err != nil {
			t.Fatal(err)
		}
		var body string
		if err := e.db.QueryRow(`SELECT body FROM outbox WHERE route=? AND json_extract(body,'$.commandId')=?
			AND json_extract(body,'$.status')='failed'`, contract.RouteReceipts.Path, cid).Scan(&body); err != nil {
			t.Fatalf("%s: %v (reasons %v)", cid, err, failureReasons(t, e, cid))
		}
		var receipt contract.Receipt
		if err := json.Unmarshal([]byte(body), &receipt); err != nil {
			t.Fatal(err)
		}
		reasons := failureReasons(t, e, cid)
		if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "harness did not start: ") {
			t.Fatalf("want native spawn failure, got %v", reasons)
		}
		if !negotiated {
			if receipt.NativeSpawn != nil {
				t.Fatalf("legacy coordinator received spawn evidence: %+v", receipt.NativeSpawn)
			}
			continue
		}
		got := receipt.NativeSpawn
		if got == nil || got.Stage != contract.NativeSpawnStageNativeProcessSpawn || got.Errno == nil ||
			*got.Errno != contract.NativeSpawnErrnoE2BIG || got.Generation != nil {
			t.Fatalf("want typed E2BIG with unknown build, got %+v (reasons %v)", got, reasons)
		}
	}
}

func TestNativeSpawnGenerationUsesSizeAndBuild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("comparable direct ELF launch is measured on Linux")
	}
	t.Setenv("TMPDIR", "/tmp") // the native worker launches with a short base for Unix sockets
	root := t.TempDir()
	asset := harnessrelease.Asset{SHA256: strings.Repeat("a", 64)}
	path := filepath.Join(root, asset.Executable("codex"))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe(), path); err != nil {
		t.Fatal(err)
	}
	executorVersion := "1.261130.0"
	release := harnessRelease{root: root, assets: map[string]harnessrelease.Asset{"codex": asset}}
	generation := func(path, arg, env string) string {
		o, err := newLocalMCPOwner(&workerMCPStore{}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		defer removeMCPOwnerDir(o.dir)
		defer o.close()
		if got := len(filepath.Base(o.dir)); got != len("fleet-mcp-")+10 {
			t.Fatalf("variable owner path width: %d", got)
		}
		servers, err := wrapMCPServers(M{"fixture": M{"command": exe(), "args": []any{"fixture"}}}, o.socket, root)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(path, "exec", "-c", arg)
		cmd.Env = []string{env}
		Harnesses["codex"].WireMCP(cmd, nil, servers, nil)
		cmd, _ = Harnesses["codex"].Protocol(cmd, root, "", nil, servers)
		return str0(nativeLaunchGeneration(cmd, "codex", release, executorVersion))
	}
	first := generation(path, "turn-a", "NAME=first")
	if first == "" || generation(path, "turn-b", "NAME=other") != first {
		t.Fatal("same build and shape should compare across distinct turn content")
	}
	if generation(path, "turn-with-different-size", "NAME=first") == first ||
		generation(path, "turn-a", "NAME=different-size") == first {
		t.Fatal("material size change was ignored")
	}
	if generation(exe(), "turn-a", "NAME=first") != "" {
		t.Fatal("unmanaged entry was assigned a comparable generation")
	}
	executorVersion = "1.261130.1"
	if generation(path, "turn-a", "NAME=first") == first {
		t.Fatal("executor generation change was ignored")
	}
}

func TestClaudeSpawnGenerationWithStagedPrompt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("comparable direct ELF launch is measured on Linux")
	}
	root := t.TempDir()
	asset := harnessrelease.Asset{SHA256: strings.Repeat("a", 64)}
	path := filepath.Join(root, asset.Executable("claude"))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe(), path); err != nil {
		t.Fatal(err)
	}
	release := harnessRelease{root: root, assets: map[string]harnessrelease.Asset{"claude": asset}}
	prompt := func() string {
		t.Helper()
		p, err := stageClaudeSystemPrompt(root, M{"agentConfig": M{"instructions": "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(filepath.Base(p)) != len("claude-system-prompt-")+10 {
			t.Fatalf("expected a fixed-width prompt path, got %q", filepath.Base(p))
		}
		return p
	}
	first, second := prompt(), prompt()
	if first == second {
		t.Fatal("prompt paths must remain independently owned")
	}
	generation := func(prompt string) string {
		cmd := exec.Command(path, "--system-prompt-file", prompt)
		cmd.Env = []string{"NAME=first"}
		return str0(nativeLaunchGeneration(cmd, "claude", release, "1.261130.0"))
	}
	if want, got := generation(first), generation(second); want == "" || want != got {
		t.Fatalf("otherwise identical Claude launches must compare: %q, %q", want, got)
	}
}

func TestNativeSpawnReceiptRollsBackToLegacyCoordinator(t *testing.T) {
	for _, status := range []contract.ReceiptStatus{contract.ReceiptStatusStarted, contract.ReceiptStatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			db := journal(t)
			defer db.Close()
			receipt := contract.Receipt{HostId: "fixture", CommandId: "cmd", ExecutionId: "run", Status: status}
			receipt.NativeSpawn = &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn}
			if status == contract.ReceiptStatusFailed {
				errno := contract.NativeSpawnErrnoE2BIG
				receipt.NativeSpawn.Errno = &errno
			}
			if err := queueTo(db, contract.RouteReceipts, receipt); err != nil {
				t.Fatal(err)
			}
			attempts := make(chan contract.Receipt, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got contract.Receipt
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				attempts <- got
				w.Header().Set("Content-Type", "application/json")
				if got.NativeSpawn != nil {
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(`{"statusCode":400,"error":"Bad Request","message":"Invalid body"}`))
					return
				}
				var durable string
				if err := db.QueryRow("SELECT body FROM outbox").Scan(&durable); err != nil || jAt(decM(durable), "nativeSpawn") != nil {
					t.Errorf("legacy attempt began before its journal write: %v", err)
				}
				w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()
			if err := flush(db, srv.URL, "token", receipt.HostId); err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 2 {
				t.Fatalf("expected two attempts, got %d", len(attempts))
			}
			typed, legacy := <-attempts, <-attempts
			if typed.NativeSpawn == nil || legacy.NativeSpawn != nil ||
				legacy.CommandId != receipt.CommandId || legacy.ExecutionId != receipt.ExecutionId ||
				legacy.Status != receipt.Status || count(db, "outbox") != 0 || count(db, "outbox_failed") != 0 {
				t.Fatalf("original lifecycle did not settle through legacy retry: %+v / %+v", typed, legacy)
			}
		})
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

// Browser readiness runs after staging is created. A refusal must not leave
// fresh empty output in inventory or remove output owned by another run.
func TestPersonalOutputAfterBrowserPreparationFailure(t *testing.T) {
	_, repo, _ := contextFixture(t)
	e, root := scriptExecutor(t)
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "codex")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := mustWriteCleanup(t, filepath.Join(root, "accounts.json"), enc(M{"fixture": M{
		"harness": "codex", "home": home, "nativeHome": home, "executable": harness,
	}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_PROJECT_ROOTS", repo)
	t.Setenv("FLEET_BROWSER_BINDINGS", "")
	const populated = "44444444-4444-4444-8444-444444444444"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req contract.BrowserAccessRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		if str0(req.ExecutionId) == populated {
			result := filepath.Join(e.commandDir(populated, ""), "worktree", "output", "result")
			if err := os.WriteFile(result, []byte("synthetic retained output"), 0o600); err != nil {
				t.Error(err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"managed":false}`))
	}))
	defer srv.Close()
	e.url = srv.URL
	var cleanup []*obs.Span
	obs.SetSink(func(span *obs.Span) {
		if span.Name == "personal-output.cleanup" {
			cleanup = append(cleanup, span)
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })

	for _, tc := range []struct {
		session  string
		retained bool
		busy     bool
	}{
		{session: "11111111-1111-4111-8111-111111111111"},
		{session: "22222222-2222-4222-8222-222222222222", retained: true},
		{session: "33333333-3333-4333-8333-333333333333", retained: true, busy: true},
		{session: populated, retained: true},
	} {
		t.Run(tc.session, func(t *testing.T) {
			cleanup = nil
			work := filepath.Join(e.commandDir(tc.session, ""), "worktree")
			output := filepath.Join(work, "output")
			if tc.retained && tc.session != populated {
				cmd := hardenedGit("-C", repo, "worktree", "add", "--detach", work)
				if result, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("worktree fixture: %v %s", err, result)
				}
				mustWriteCleanup(t, filepath.Join(output, "result"), "synthetic retained output")
			}
			if tc.busy {
				if err := e.launch("previous-run", "previous-command", tc.session); err != nil {
					t.Fatal(err)
				}
			}
			payload := M{
				"projectId": "personal-fixture", "workingDirectory": repo, "branch": false,
				"project": M{"data": "personal", "execution": M{"tools": []string{"browser"}}},
				"model":   "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture",
			}
			if err := e.run(M{"id": tc.session, "executionId": tc.session, "sessionId": tc.session, "kind": "start", "payload": payload}); err != nil {
				t.Fatal(err)
			}
			want := "browser-project-not-granted"
			if tc.busy {
				want = "session busy"
			}
			if reasons := failureReasons(t, e, tc.session); len(reasons) != 1 || !strings.Contains(reasons[0], want) {
				t.Fatalf("wanted %s, got %v", want, reasons)
			}
			if tc.busy {
				var active string
				err := e.db.QueryRow("SELECT execution FROM launches WHERE session=?", tc.session).Scan(&active)
				if err != nil || active != "previous-run" || len(cleanup) != 0 {
					t.Fatalf("active launch was affected: %q, %v, %d cleanup spans", active, err, len(cleanup))
				}
			} else {
				outcome := "absent"
				if tc.retained {
					outcome = "skipped"
				}
				secret, err := inventorySecret(e.root)
				if err != nil {
					t.Fatal(err)
				}
				if len(cleanup) != 1 || cleanup[0].TraceID != personalOutputKey(secret, e.host, work) ||
					cleanup[0].Attrs["fleet.cleanup.trigger"] != "preparation" || cleanup[0].Attrs["fleet.cleanup.outcome"] != outcome {
					t.Fatalf("missing workspace cleanup observation for outcome %s", outcome)
				}
			}
			if !exists(filepath.Join(work, ".git")) {
				t.Fatal("checkout was removed")
			}
			if tc.retained {
				got, err := os.ReadFile(filepath.Join(output, "result"))
				if err != nil || string(got) != "synthetic retained output" {
					t.Fatalf("retained output changed: %q, %v", got, err)
				}
			}
			entries, _ := takeInventory([]string{e.sessions}, nil)
			for _, entry := range entries {
				if entry.id == tc.session {
					if entry.output != tc.retained {
						t.Fatalf("inventory output = %v, want %v", entry.output, tc.retained)
					}
					return
				}
			}
			t.Fatal("checkout missing from inventory")
		})
	}
}

// Risk: a registry executable that is gone fails cmd.Start, and the execution failed with no reason (windows, 2026-11-17).
func TestStartMissingExecutableSaysWhy(t *testing.T) {
	e, _ := scriptExecutor(t)
	home, accountHome := t.TempDir(), t.TempDir()
	os.Chmod(home, 0o700)
	os.Chmod(accountHome, 0o700)
	gone := filepath.Join(t.TempDir(), "codex")
	registry := filepath.Join(t.TempDir(), "registry.json")
	os.WriteFile(registry, []byte(enc(M{"fixture": M{"harness": "codex", "home": home, "nativeHome": accountHome, "executable": gone}})), 0o600)
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	payload := M{"agentConfig": M{"id": "baseline", "model": "gpt-6.1-sol", "effort": "low", "instructions": "profile", "mcpServers": []any{}, "fleetTools": false, "collaborationTools": false}, "model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "hi"}
	c := M{"id": "gone-cmd", "executionId": "gone-execution", "sessionId": "gone-session", "kind": "start", "payload": payload}
	if err := e.start(typedCommand(c), "gone-cmd", "gone-execution", "gone-session", payload, ""); err != nil {
		t.Fatal(err)
	}
	if len(e.live) != 0 || lastReceipt(e, "gone-cmd") != "failed" {
		t.Fatal("start did not fail")
	}
	reasons := failureReasons(t, e, "gone-execution")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "harness did not start: ") || !strings.Contains(reasons[0], gone) {
		t.Fatalf("reasons %q", reasons)
	}
}

// Risk: a start whose run returns an error before the harness (here the session directory is not writable) failed with
// no reason; a teardown that errors stays without one, since its execution is the turn's.
func TestRunErrorBeforeHarnessSaysWhy(t *testing.T) {
	e, root := scriptExecutor(t)
	session := "locked-session"
	dir := filepath.Join(root, "sessions", session)
	os.MkdirAll(dir, 0o755)
	os.Chmod(dir, 0o500)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	c := M{"id": "locked-cmd", "executionId": "locked-execution", "sessionId": session, "kind": "start", "payload": M{"harness": "codex", "text": "hi"}}
	if err := e.runOrFail(c); err != nil {
		t.Fatal(err)
	}
	if lastReceipt(e, "locked-cmd") != "failed" {
		t.Fatal("start did not fail")
	}
	reasons := failureReasons(t, e, "locked-execution")
	if len(reasons) != 1 || !strings.HasPrefix(reasons[0], "executor error before the harness started: ") {
		t.Fatalf("reasons %q", reasons)
	}
	// The same command again is a duplicate: no second failure.
	if err := e.runOrFail(c); err != nil {
		t.Fatal(err)
	}
	if n := len(failureReasons(t, e, "locked-execution")); n != 1 {
		t.Fatalf("%d failures after a duplicate", n)
	}
}
