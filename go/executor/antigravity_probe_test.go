package main

import (
	"context"
	"errors"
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
	}{
		{"pass", antigravityProbeCommand, ""},
		{"claimed pass without write", ":", "did not create one commit"},
		{"gitfile failure", `printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","status":"failed","rawOutput":"fatal: gitfile does not point to a valid repository"}}}'`, gitfileFailure},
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
for arg; do
  if [ "$arg" = --sandbox=true ]; then sandbox=true; fi
done
test "${sandbox:-}" = true
test -f .git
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
			if err := os.WriteFile(registry, []byte(enc(M{"test": M{
				"harness": "antigravity", "home": home, "nativeHome": home, "executable": exe, "readiness": "ready",
			}})), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
			sessions := t.TempDir()
			key := antigravityProbeKey{executable: exe, account: "test", version: "1.0.0", sandbox: true}
			err := runAntigravitySandboxProbe(t.Context(), root, sessions, key)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("probe returned %v, want %q", err, tc.want)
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
	observe := func() *contract.AntigravitySandboxProbe {
		return cache.observe(key, time.Now(), probe)
	}
	if observe() != nil {
		t.Fatal("missing observation qualified")
	}
	wait()
	settle(nil)
	if proof := observe(); proof == nil || !proof.Ok || len(started) != 0 {
		t.Fatalf("passed probe was not cached: %+v", proof)
	}
	if proof := cache.observe(key, time.Now().Add(antigravityWriteRecheck), probe); proof == nil || !proof.Ok {
		t.Fatal("freshening the cache discarded the last answer")
	}
	wait()
	cache.invalidate()
	if observe() != nil {
		t.Fatal("invalidation left stale proof")
	}
	settle(nil)
	if observe() != nil {
		t.Fatal("probe started before invalidation restored proof")
	}
	wait()
	settle(errors.New(gitfileFailure))
	if proof := observe(); proof == nil || proof.Ok || deref(proof.Detail) != gitfileFailure {
		t.Fatalf("failure was not cached: %+v", proof)
	}
	key.version = "1.0.1"
	if observe() != nil {
		t.Fatal("old-version failure was reused")
	}
	wait()
	settle(nil)
	key.sandbox = false
	if observe() != nil {
		t.Fatal("different sandbox flag reused proof")
	}
	wait()
	settle(nil)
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
