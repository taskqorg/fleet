package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Own test O9: the host keeps reporting while a command, a disk, the journal or a remote hangs.
func TestHostKeepsAnswering(t *testing.T) {
	t.Run("hung command", hungCommandEnds)
	t.Run("poll without file access", pollReachesNoFileAccess)
	t.Run("journal writer", pollDoesNotWaitForWriter)
	t.Run("unknown activity", unknownActivityIsNotIdle)
	t.Run("heartbeat", heartbeatTakesNoCommands)
	t.Run("hung remote", readinessDoesNotWaitForGit)
}

func hungCommandEnds(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	if _, err := boundedOutput(c, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("a hung command held its caller for %s: %v", time.Since(started), err)
	}
}

func readinessDoesNotWaitForGit(t *testing.T) {
	dir := t.TempDir()
	entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	bin := filepath.Join(dir, "bin")
	noErr(t, os.Mkdir(bin, 0o700))
	noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n: > '"+entered+"'\nwhile [ ! -f '"+release+"' ]; do /bin/sleep 0.02; done\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	checkout := filepath.Join(dir, "checkout")
	noErr(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o700))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", mustWriteCleanup(t, filepath.Join(dir, "accounts.json"),
		enc(M{"fixture": M{"harness": "codex", "readiness": "ready", "home": dir}})))
	none := filepath.Join(dir, "none") // the browser half of the check ends at once
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", none)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", none)
	ctx, cancel := context.WithCancel(t.Context())
	db := journal(t)
	host := &executor{db: db, ex: db, host: "h1", root: dir, stopCtx: ctx}
	t.Cleanup(func() {
		noErr(t, os.WriteFile(release, nil, 0o600))
		cancel()
		host.stopReadinessWork()
		host.stopLocalBrowserProbe()
	})
	done := make(chan error, 1)
	go func() {
		if err := host.run(M{"id": "ready", "executionId": "ready", "kind": "readiness", "payload": M{"projectId": "fixture", "verifyBeforePlacement": true,
			"project": M{"agentSiteAccess": M{"mode": "web"}, "execution": M{"tools": []any{"browser"}}, "roles": M{"worker": "codex"}, "repos": []any{M{"id": "fixture", "remote": "https://git.example.invalid/example/fixture"}},
				"environments": []any{M{"hostId": "h1", "checkoutPath": checkout}}}}}); err != nil {
			done <- err
			return
		}
		done <- host.tick()
	}()
	select {
	case err := <-done:
		noErr(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a hung git ls-remote blocked the owner loop")
	}
	for until := time.Now().Add(5 * time.Second); !exists(entered); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the readiness check never asked the remote")
		}
	}
}
