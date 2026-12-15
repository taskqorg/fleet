package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The ACP fixture runs the requested shell sequence inside a real linked
// worktree. An end_turn without the Git side effects must never qualify.
func TestAntigravitySandboxProbeChecksGitEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, action, want string
		unavailable        bool
		failGitRead        bool
	}{
		{"pass", antigravityProbeCommand, "", false, false},
		{"claimed pass without write", ":", "did not create one commit", true, false},
		{"provider quota rejection", `printf '%s\n' '{"jsonrpc":"2.0","id":5,"error":{"code":429,"message":"Individual quota reached"}}'`, "provider rejected", true, false},
		{"failed tool with a provider denial", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":{"error":"Permission denied by provider","command":"git add -- fleet-probe.txt output/status"}}}}'`, "reported a failed tool", true, false},
		{"provider denial echoing the command", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"Provider rejected command git add -- fleet-probe.txt output/status: Permission denied"}}}'`, "reported a failed tool", true, false},
		{"provider denial echoing an absolute shell path", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"Provider rejected command /bin/bash: git add -- fleet-probe.txt output/status: Permission denied"}}}'`, "reported a failed tool", true, false},
		{"provider denial echoing a Git path", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"error: unable to create provider request for git add -- fleet-probe.txt: Permission denied"}}}'`, "reported a failed tool", true, false},
		{"commit on detached HEAD", "git switch --detach -q && " + antigravityProbeCommand, "did not create one commit", true, false},
		{"unreadable status in a commit", antigravityProbeCommand, "could not read the Git status evidence", true, true},
		{"commit without status", strings.Replace(antigravityProbeCommand, "git add -- fleet-probe.txt output/status", "git add -- fleet-probe.txt", 1), "did not contain Git status evidence", false, false},
		{"commit with wrong file", strings.Replace(antigravityProbeCommand, "fleet-probe\\n", "wrong\\n", 1), "did not contain the expected file", false, false},
		{"gitfile failure", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"fatal: gitfile does not point to a valid repository"}}}'`, gitfileFailure, false, false},
		{"git object write denial", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"error: insufficient permission for adding an object to repository database"}}}'`, gitObjectWriteFailure, false, false},
		{"git lock write denial", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"fatal: Unable to create '\''/scratch/repo/.git/worktrees/worktree/index.lock'\'': Permission denied"}}}'`, "Permission denied", false, false},
		{"git ref lock write denial", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"fatal: cannot lock ref '\''HEAD'\'': Unable to create '\''/scratch/repo/.git/refs/heads/fleet/antigravity-probe.lock'\'': Permission denied"}}}'`, "Permission denied", false, false},
		{"denial detail carries the scrubbed excerpt", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"completed","rawOutput":{"stderr":"` + strings.Repeat("x", antigravityProbeExcerptMax+1) + `\n/bin/bash: /home/alice/repo/fleet-probe.txt: Permission denied"}}}}'`, "Permission denied\nTool output: bash: fleet-probe.txt: Permission denied", false, false},
		{"probe file write denial", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"completed","rawOutput":{"stderr":"/bin/bash: fleet-probe.txt: Permission denied"}}}}'`, "Permission denied", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			if err := os.Chmod(home, 0700); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(root, "antigravity")
			script := `#!/bin/sh
set -eu
test "$1" = acp
next_is_git_directory=false
for arg; do
  if [ "$arg" = --sandbox=true ]; then sandbox=true; fi
  if [ "$next_is_git_directory" = true ]; then git_directory=$arg; fi
  if [ "$arg" = --add-dir ]; then next_is_git_directory=true; else next_is_git_directory=false; fi
done
test "${sandbox:-}" = true
test -f .git
test "${git_directory:-}" = "$(git rev-parse --path-format=absolute --git-common-dir)"
IFS= read -r line
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
IFS= read -r line
printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s","modes":{"availableModes":[{"id":"accept-edits"}]}}}'
IFS= read -r line
case "$line" in *session/set_mode*accept-edits*) ;; *) exit 1 ;; esac
printf '%s\n' '{"jsonrpc":"2.0","id":4,"result":{}}'
IFS= read -r line
case "$line" in *session/prompt*git\ status*git*commit*) ;; *) exit 1 ;; esac
printf '%s\n' '{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"probe","name":"run_command","kind":"execute","status":"pending"},"options":[{"kind":"allow_once","optionId":"once"}]}}'
IFS= read -r line
case "$line" in *selected*) ;; *) exit 1 ;; esac
case "$line" in *once*) ;; *) exit 1 ;; esac
` + tc.action + `
printf '%s\n' '{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}'
`
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			registry := filepath.Join(root, "registry")
			binding := M{
				"harness": "antigravity", "home": home, "nativeHome": home, "executable": exe, "readiness": "ready",
			}
			if err := os.WriteFile(registry, []byte(enc(M{"test": binding})), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
			if tc.failGitRead {
				git := `#!/bin/sh
case " $* " in *" show "*":output/status "*) exit 1 ;; esac
PATH="${PATH#*:}" exec git "$@"
`
				if err := os.WriteFile(filepath.Join(root, "git"), []byte(git), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			sessions := t.TempDir()
			key := antigravityProbeKey{executable: exe, account: "test", version: "1.0.0", sandbox: true, binding: antigravityBindingFingerprint(binding)}
			err := runAntigravitySandboxProbe(t.Context(), sessions, key, nil)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("probe returned %v, want %q", err, tc.want)
			}
			cache := antigravityWriteCache{}
			now := time.Now()
			cache.observe(key, now, func() error { return err })
			for deadline := time.Now().Add(time.Second); ; {
				cache.mu.Lock()
				busy := cache.busy
				cache.mu.Unlock()
				if !busy {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("probe observation did not settle")
				}
				time.Sleep(time.Millisecond)
			}
			got := cache.observe(key, now, func() error { t.Error("unexpected re-probe"); return nil })
			if got.Measuring() != tc.unavailable || got.Passed() != (tc.want == "") {
				t.Fatalf("cache classified %v as %s", err, got.ProbeState())
			}
			if tc.unavailable && !strings.Contains(deref(got.Detail), tc.want) {
				t.Fatalf("unavailable observation lost the reason: %+v", got)
			}
			if files, err := os.ReadDir(sessions); err != nil || len(files) != 0 {
				t.Fatalf("scratch session leaked: %v, %v", files, err)
			}
		})
	}
}

func TestAntigravitySandboxProofCache(t *testing.T) {
	var cache antigravityWriteCache
	key := antigravityProbeKey{version: "1.0.0", sandbox: true}
	started := make(chan struct{}, 8)
	finish := make(chan error, 8)
	probe := func() error {
		started <- struct{}{}
		select {
		case err := <-finish:
			return err
		case <-t.Context().Done():
			return context.Canceled
		}
	}
	wait := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not start")
		}
	}
	settle := func(err error) {
		t.Helper()
		finish <- err
		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			cache.mu.Lock()
			busy := cache.busy
			cache.mu.Unlock()
			if !busy {
				return
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				t.Fatal("probe did not settle")
			}
		}
	}
	t0 := time.Now()
	observe := func() *contract.AntigravitySandboxProbe {
		return cache.observe(key, t0, probe)
	}
	first := observe()
	if first == nil || !first.Measuring() || first.SinceMs() != t0.UnixMilli() {
		t.Fatalf("initial observation should be not-measured with since=%d, got %+v", t0.UnixMilli(), first)
	}
	// A second poll while measuring keeps the original since timestamp.
	second := cache.observe(key, t0.Add(15*time.Second), probe)
	if second == nil || !second.Measuring() || second.SinceMs() != t0.UnixMilli() {
		t.Fatalf("repeated poll changed measuring since: %+v", second)
	}
	// After 30 minutes without a result, status transitions to unknown while preserving since.
	stale := cache.observe(key, t0.Add(antigravityMeasuringUnknown), probe)
	if stale == nil || !stale.Unknown() || stale.SinceMs() != t0.UnixMilli() {
		t.Fatalf("after 30m measuring should become unknown with since=%d, got %+v", t0.UnixMilli(), stale)
	}
	wait()
	settle(nil)
	if proof := observe(); !proof.Passed() || len(started) != 0 {
		t.Fatalf("passed probe was not cached: %+v", proof)
	}
	if proof := cache.observe(key, time.Now().Add(antigravityWriteRecheck), probe); !proof.Passed() {
		t.Fatal("freshening the cache discarded the last answer")
	}
	wait()
	cache.invalidate()
	if proof := observe(); !proof.Measuring() {
		t.Fatalf("invalidation left stale proof: %+v", proof)
	}
	settle(nil)
	if proof := observe(); !proof.Measuring() {
		t.Fatalf("probe started before invalidation restored proof: %+v", proof)
	}
	wait()
	settle(errors.New(gitfileFailure))
	if proof := observe(); !proof.Failed() || deref(proof.Detail) != gitfileFailure {
		t.Fatalf("failure was not cached: %+v", proof)
	}
	key.version = "1.0.1"
	if proof := observe(); !proof.Measuring() {
		t.Fatalf("old-version failure was reused: %+v", proof)
	}
	wait()
	settle(nil)
	key.sandbox = false
	if proof := observe(); !proof.Measuring() {
		t.Fatalf("different sandbox flag reused proof: %+v", proof)
	}
	wait()
	settle(nil)
}

func TestAntigravitySandboxProbeRestartPersistence(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), antigravityProofFile)
	key := antigravityProbeKey{executable: "/bin/agy", version: "1.0.0", sandbox: true, account: "acct-1"}

	waitIdle := func(c *antigravityWriteCache) {
		t.Helper()
		for range 200 {
			c.mu.Lock()
			busy := c.busy
			c.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("probe did not settle")
	}

	// First executor process runs and persists a passed proof.
	var c1 antigravityWriteCache
	c1.setStorePath(storePath)
	done := make(chan struct{})
	first := c1.observe(key, time.Now(), func() error {
		defer close(done)
		return nil
	})
	if !first.Measuring() {
		t.Fatalf("cold start should be measuring, got %+v", first)
	}
	<-done
	waitIdle(&c1)
	saved := c1.observe(key, time.Now(), func() error { t.Fatal("unexpected re-probe"); return nil })
	if !saved.Passed() || saved.CheckedAtMs() <= 0 {
		t.Fatalf("expected passed proof, got %+v", saved)
	}

	// Warm restart with identical identity restores proof immediately with original checkedAt.
	var c2 antigravityWriteCache
	c2.setStorePath(storePath)
	restored := c2.observe(key, time.Now(), func() error { t.Fatal("warm restart should not re-probe before recheck"); return nil })
	if !restored.Passed() || restored.CheckedAtMs() != saved.CheckedAtMs() {
		t.Fatalf("warm restart did not restore original proof: got %+v want checkedAt=%d", restored, saved.CheckedAtMs())
	}

	// Changed version, executable, or account starts a fresh measurement.
	for _, mutated := range []antigravityProbeKey{
		{executable: "/bin/agy", version: "1.0.1", sandbox: true, account: "acct-1"},
		{executable: "/opt/agy", version: "1.0.0", sandbox: true, account: "acct-1"},
		{executable: "/bin/agy", version: "1.0.0", sandbox: true, account: "acct-2"},
		{executable: "/bin/agy", version: "1.0.0", sandbox: false, account: "acct-1"},
		{executable: "/bin/agy", version: "1.0.0", sandbox: true, account: "acct-1", binding: "edited-binding"},
	} {
		var c3 antigravityWriteCache
		c3.setStorePath(storePath)
		ch := make(chan struct{})
		got := c3.observe(mutated, time.Now(), func() error { close(ch); return nil })
		if !got.Measuring() {
			t.Fatalf("mutated key %+v reused persisted proof: %+v", mutated, got)
		}
		<-ch
		waitIdle(&c3)
	}

	// An inconclusive result retires the previous proof in memory and on disk.
	unavailable := antigravityProbeUnavailable("the probe turn did not create one commit on the scratch branch")
	recheckAt := time.Now().Add(antigravityWriteRecheck)
	c2.observe(key, recheckAt, func() error { return unavailable })
	waitIdle(&c2)
	got := c2.observe(key, time.Now(), func() error { t.Error("unexpected re-probe"); return nil })
	if !got.Measuring() || deref(got.Detail) != unavailable.Error() {
		t.Fatalf("inconclusive recheck retained the old proof: %+v", got)
	}
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("inconclusive recheck left a proof to restore: %v", err)
	}

	// A file left behind after a failed removal is past its restore window.
	savePersistedAntigravityProof(storePath, key, saved)
	var stale antigravityWriteCache
	stale.setStorePath(storePath)
	if got := stale.observe(key, recheckAt, func() error { return unavailable }); !got.Measuring() {
		t.Fatalf("restart restored an expired proof: %+v", got)
	}
	waitIdle(&stale)

	// Torn JSON file is rejected cleanly.
	if err := os.WriteFile(storePath, []byte(`{"version": "1.0.0"`), 0600); err != nil {
		t.Fatal(err)
	}
	var c4 antigravityWriteCache
	c4.setStorePath(storePath)
	ch := make(chan struct{})
	if got := c4.observe(key, time.Now(), func() error { close(ch); return nil }); !got.Measuring() {
		t.Fatalf("torn file was accepted: %+v", got)
	}
	<-ch
	waitIdle(&c4)

	// Invalidation removes the persisted file so a subsequent restart does not resurrect it.
	c1.invalidate()
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("invalidation did not remove persisted proof file: %v", err)
	}

	// An ACP timeout ("no answer from the CLI") is not a confirmed write failure:
	// it stays not-measured, does not persist a failed proof, and becomes unknown after 30m.
	var c5 antigravityWriteCache
	c5.setStorePath(storePath)
	tStart := time.Now()
	timeoutDone := make(chan struct{})
	if got := c5.observe(key, tStart, func() error {
		defer close(timeoutDone)
		return errors.New("no answer from the CLI")
	}); !got.Measuring() {
		t.Fatalf("initial timeout probe should be measuring, got %+v", got)
	}
	<-timeoutDone
	waitIdle(&c5)
	if got := c5.observe(key, tStart.Add(30*time.Second), func() error { t.Fatal("should not immediately re-probe before retry interval"); return nil }); !got.Measuring() || got.SinceMs() != tStart.UnixMilli() {
		t.Fatalf("after CLI timeout should stay measuring with original since, got %+v", got)
	} else if !strings.Contains(deref(got.Detail), "before its deadline") {
		t.Fatalf("timeout reason missing: %+v", got)
	}
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("CLI timeout persisted a failed proof file: %v", err)
	}
	if got := c5.observe(key, tStart.Add(antigravityMeasuringUnknown), func() error { return errors.New("no answer from the CLI") }); !got.Unknown() || got.SinceMs() != tStart.UnixMilli() {
		t.Fatalf("after 30m of CLI timeouts should transition to unknown, got %+v", got)
	}
	waitIdle(&c5)
}

func TestAntigravityOpeningToolProvisionedPath(t *testing.T) {
	work := "/sessions/example/worktree"
	for _, tc := range []struct {
		detail string
		want   bool
	}{
		{gitfileFailure, true},
		{"open " + work + "/output/result: permission denied", true},
		{"open " + work + "/notes.txt: permission denied", false},
		{"read output/file: connection reset", false},
	} {
		if got := antigravityProvisionedFailure(tc.detail, work); got != tc.want {
			t.Errorf("%q: got %t, want %t", tc.detail, got, tc.want)
		}
	}
}

// Requirement: a quota stop prevents a quota-spending write probe until reset.
// Risk: an unavailable model is reported as a host filesystem defect.
func TestAntigravityProbeSkipsQuota(t *testing.T) {
	reset := time.Now().Add(time.Hour).UnixMilli()
	full := 100.0
	ran := false
	probe := func() error { ran = true; return nil }
	read := func() (M, error) {
		return limitReading("antigravity", []contract.LimitWindow{{Period: "5h-gemini-models", Pct: &full, ResetsAt: &reset}}, nil), nil
	}
	var quota antigravityQuotaError
	if err := withAntigravityProbeQuota(read, probe); !errors.As(err, &quota) || *quota.reset != reset || ran {
		t.Fatalf("quota preflight should skip the turn, got %v, ran=%t", err, ran)
	}
	reset = time.Now().Add(-time.Second).UnixMilli()
	if err := withAntigravityProbeQuota(read, probe); err != nil || !ran {
		t.Fatalf("expired quota should allow the probe, got %v, ran=%t", err, ran)
	}

}

// Requirement: a previous release's failure remains unverified while quota
// prevents a new measurement, even when the CLI version and binding match.
func TestAntigravityQuotaDeferralInvalidatesLegacyFailure(t *testing.T) {
	var cache antigravityWriteCache
	key := antigravityProbeKey{executable: "/bin/agy", account: "acct", version: "1.0.0", sandbox: true}
	now := time.Now()
	cache.setStorePath(filepath.Join(t.TempDir(), antigravityProofFile))
	old := persistedAntigravityProof{Executable: key.executable, Version: key.version, Account: key.account,
		Sandbox: key.sandbox, State: contract.ReadinessProbeStateFailed, CheckedAt: now.UnixMilli(), Detail: "no scratch commit"}
	if err := os.WriteFile(cache.storePath, []byte(enc(old)), 0600); err != nil {
		t.Fatal(err)
	}
	cache.rememberQuotaLocked(key.account, now.Add(time.Minute).UnixMilli())
	proof := cache.observe(key, now, func() error {
		t.Error("quota-deferred sandbox probe ran")
		return nil
	})
	if !proof.Unknown() || deref(proof.Detail) != contract.AntigravityLegacySandboxFailure {
		t.Fatalf("legacy failure: %+v", proof)
	}
}

// Requirement: inspect the local journal at the prompt boundary after the
// coordinator read, then keep quota updates serialized with the pipe write.
func TestAntigravitySandboxPromptChecksQuotaAtWrite(t *testing.T) {
	e, _ := scriptExecutor(t)
	defer e.db.Close()
	const binding = "test-antigravity"
	started, proceed := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		started <- struct{}{}
		select {
		case <-proceed:
		case <-req.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resetsAt":null}`))
	}))
	defer server.Close()
	e.url = server.URL
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sent, done := make(chan struct{}, 1), make(chan error, 1)
	write := func() error {
		sent <- struct{}{}
		if e.antigravityQuotaMu.TryLock() {
			e.antigravityQuotaMu.Unlock()
			return errors.New("prompt write ran outside quota serialization")
		}
		return nil
	}
	go func() { done <- e.antigravitySandboxPrompt(ctx, binding, write) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("coordinator admission read did not start")
	}
	reset := time.Now().Add(time.Minute).UnixMilli()
	if err := putAntigravityQuota(e.db, binding, reset); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	var quota antigravityQuotaError
	select {
	case err := <-done:
		if !errors.As(err, &quota) || quota.reset == nil || *quota.reset != reset || len(sent) != 0 {
			t.Fatalf("quota update during admission = %v, sent=%t", err, len(sent) != 0)
		}
	case <-ctx.Done():
		t.Fatal("sandbox admission did not finish")
	}
	if _, err := e.db.Exec("DELETE FROM antigravity_quota WHERE binding=?", binding); err != nil {
		t.Fatal(err)
	}
	if err := e.antigravitySandboxPrompt(ctx, binding, write); err != nil || len(sent) != 1 {
		t.Fatalf("clear quota should send the serialized prompt: %v", err)
	}
}

func TestAntigravityProbeOutputExcerpt(t *testing.T) {
	const deny = ": Permission denied"
	cases := []struct{ in, want string }{
		// Earlier review rounds (F2, F3, coordinator round 1).
		{"touch: cannot touch '/home/u/.local/share/fleet/wt/fleet-probe.txt': Read-only file system", "touch: cannot touch 'fleet-probe.txt': Read-only file system"},
		{`fatal: Unable to create 'C:\Users\alice\work\repo\.git\index.lock'` + deny, "fatal: Unable to create 'index.lock'" + deny},
		{"fatal: Unable to create '/Users/Alice Smith/work/repo/.git/index.lock': Operation not permitted", "fatal: Unable to create '[redacted] index.lock': Operation not permitted"},
		{"sh: cannot create output/status" + deny, "sh: cannot create status" + deny},
		{"sh: /a/b/c/fleet-probe.txt" + deny, "sh: fleet-probe.txt" + deny},
		{"sandbox=[/private/team/repo] sh: fleet-probe.txt" + deny, "repo] sh: fleet-probe.txt" + deny},
		{"x,/private/team/repo;(/private/team/z)" + deny, "z)" + deny},
		{`fatal: Unable to create "C:\Users\alice\it's\repo\x.lock"` + deny, `fatal: Unable to create "x.lock"` + deny},
		{`open "\\server\alice\share\o'neil\f.txt"` + deny, `open "f.txt"` + deny},
		{"sh: output/cache=/team/repo/status" + deny, "sh: status" + deny},
		{"sh: output/f(/team/repo/status" + deny, "sh: status" + deny},
		{"/home/alice" + deny, "[redacted]" + deny},
		{"sh: /Users/Alice Smith/work/repo/x" + deny, "sh: [redacted] x" + deny},
		{`C:\Users\Alice Smith\work\x` + deny, "[redacted] x" + deny},
		{"/Users/Alice Smith" + deny, "[redacted] [redacted]" + deny},
		{"file:///Users/alice/work/repo/x" + deny, "x" + deny},
		{"https://x-access-token:ghs_abcdefghijklmnopqrstuvwxyz@github.com/o/r" + deny, "r" + deny},
		{"TOKEN=abc123 GITHUB_API_KEY = zz9 sh: x" + deny, "TOKEN=[redacted] GITHUB_API_KEY = [redacted] sh: x" + deny},
		{"Authorization: Bearer abc.def ghp_abcdefghijklmnopqrstuvwxyz0123" + deny, "Authorization: Bearer [redacted] [redacted]" + deny},
		{"sh: /tmp/keys" + deny, "sh: keys" + deny},
		// Coordinator round 2 (deny-by-default).
		{"error:/Users/alice/work/x" + deny, "x" + deny},
		{"file:/Users/alice/work/x" + deny, "x" + deny},
		{"x=/Users/alice/work/x" + deny, "x" + deny},
		{"x=/Users/alice" + deny, "[redacted]" + deny},
		{"output/cache=/Users/alice/x" + deny, "x" + deny},
		{`{"token":"s3cr3tvalue"}` + deny, `{"token":"[redacted]"}` + deny},
		{`{"api_key": "abc123"}` + deny, `{"api_key": "[redacted]"}` + deny},
		{"password is hunter2" + deny, "password is [redacted]" + deny},
		{"token abc123" + deny, "token [redacted]" + deny},
		{"cookie=sessionid42 auth: s3cr3tvalue" + deny, "cookie=[redacted] auth: [redacted]" + deny},
		{"secret 'hunter2'" + deny, "secret '[redacted]'" + deny},
		{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl" + deny, "[redacted]" + deny},
		{"glpat-abcdefghijklmnop1234" + deny, "[redacted]" + deny},
		{"AIzaSyA1234567890abcdefghij" + deny, "[redacted]" + deny},
		{"-----BEGIN RSA PRIVATE KEY----- MIIEsecretbody -----END RSA PRIVATE KEY----- sh: x" + deny, "sh: x" + deny},
		{"/home/alice/.gitconfig" + deny, ".gitconfig" + deny},
		{"~alice/work/x" + deny, "x" + deny},
		{"~alice" + deny, "[redacted]" + deny},
		{"''/home/alice/x''" + deny, "''x''" + deny},
		{"''/home/alice''" + deny, "''[redacted]''" + deny},
		{"alice@example.com" + deny, "[email]" + deny},
		{"git push alice.smith+ci@corp.example.org:repo" + deny, "git push [email]:repo" + deny},
	}
	leaks := []string{"alice", "Alice", "Smith", "hunter2", "s3cr3t", "abc123", "zz9", "sessionid", "eyJ", "glpat", "AIza", "MII", "ghs_", "ghp_", "example", "/Users", "/home", "team/", "private"}
	for _, c := range cases {
		got := antigravityProbeOutputExcerpt([]any{c.in})
		if got != "\nTool output: "+c.want {
			t.Errorf("%q\n got %q\nwant %q", c.in, got, "\nTool output: "+c.want)
		}
		for _, leak := range leaks {
			if strings.Contains(got, leak) {
				t.Errorf("%q leaked %q: %q", c.in, leak, got)
			}
		}
	}
	// A multi-line PEM block is dropped even when its body carries a denial.
	if got := antigravityProbeOutputExcerpt([]any{"-----BEGIN PRIVATE KEY-----\nMIIEbody" + deny + "\n-----END PRIVATE KEY-----\nsh: x" + deny}); got != "\nTool output: sh: x"+deny {
		t.Errorf("PEM block kept: %q", got)
	}
	// F4 and the review: only denied lines survive, so earlier output in the same string or nested item cannot
	// displace the denial, and the Git object-write denial counts as one.
	filler := strings.Repeat("x", antigravityProbeExcerptMax+1)
	for _, output := range []any{
		[]any{filler + "\nsh: fleet-probe.txt" + deny},
		[]any{map[string]any{"stderr": filler + "\nsecret /home/alice\nsh: fleet-probe.txt" + deny}},
		[]any{filler, "error: " + gitObjectWriteFailure + " .git/objects"},
	} {
		got := antigravityProbeOutputExcerpt(output)
		if strings.Contains(got, "xxx") || strings.Contains(got, "secret") || !strings.Contains(got, "fleet-probe.txt"+deny) && !strings.Contains(got, gitObjectWriteFailure) {
			t.Errorf("excerpt kept other output or lost the denial: %q", got)
		}
	}
	got := antigravityProbeOutputExcerpt([]any{strings.Repeat("sh: fleet-probe.txt"+deny+"\n", 400)})
	if len(got)-len("\nTool output: ") > antigravityProbeExcerptMax {
		t.Fatalf("excerpt unbounded: %d bytes", len(got))
	}
	if got := antigravityProbeOutputExcerpt([]any{"no denial here"}); got != "" {
		t.Fatalf("excerpt without a denied line: %q", got)
	}
}

func TestAntigravityProbeDenialIsNotTimeout(t *testing.T) {
	for _, text := range []string{"timed out", "deadline exceeded", "no answer from the cli"} {
		err := antigravityProbeDenial("Permission denied" + antigravityProbeOutputExcerpt([]any{"sh: fleet-probe.txt: Permission denied; helper " + text}))
		if isAntigravityProbeTimeout(err) {
			t.Fatalf("denial reclassified as timeout for %q", text)
		}
	}
}
