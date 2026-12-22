package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
)

func readinessHungGitFixture(t *testing.T) (string, string, string, M) {
	t.Helper()
	path, _, _, cmd := pendingReadinessFixture(t, false)
	gitPath, entered, release := filepath.Join(filepath.Dir(path), "bin"), filepath.Join(filepath.Dir(path), "git-entered"), filepath.Join(filepath.Dir(path), "git-release")
	noErr(t, os.Mkdir(gitPath, 0o700))
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$$\" > %q\nwhile [ ! -f %q ]; do /bin/sleep 0.02; done\n", entered, release)
	noErr(t, os.WriteFile(filepath.Join(gitPath, "git"), []byte(script), 0o700))
	t.Setenv("PATH", gitPath+string(os.PathListSeparator)+os.Getenv("PATH"))
	payload := cmd["payload"].(M)
	project := payload["project"].(M)
	project["repos"] = []any{M{"id": "fixture", "remote": "https://git.example.invalid/example/fixture"}}
	return path, entered, release, cmd
}

func TestReadinessHungGitKeepsOwnerLoopResponsive(t *testing.T) {
	path, entered, release, cmd := readinessHungGitFixture(t)
	host, _ := openReadinessExecutor(t, path)
	done := make(chan error, 1)
	go func() {
		if err := host.run(cmd); err != nil {
			done <- err
			return
		}
		done <- host.tick()
	}()
	finished := false
	defer func() {
		noErr(t, os.WriteFile(release, nil, 0o600))
		if !finished {
			noErr(t, <-done)
		}
	}()
	waitReadiness(t, func() bool { _, err := os.Stat(entered); return err == nil })
	select {
	case err := <-done:
		finished = true
		noErr(t, err)
	case <-time.After(300 * time.Millisecond):
		t.Fatal("hung git ls-remote blocked the readiness owner loop")
	}
}

func readinessFakeGitPID(t *testing.T, marker string) int {
	t.Helper()
	var pid int
	waitReadiness(t, func() bool {
		b, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		_, err = fmt.Sscan(string(b), &pid)
		return err == nil && pid > 0
	})
	return pid
}

func TestReadinessHungGitStopAndRestartDeadline(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		path, entered, _, cmd := readinessHungGitFixture(t)
		host, _ := openReadinessExecutor(t, path)
		noErr(t, host.run(cmd))
		noErr(t, host.tick())
		pid := readinessFakeGitPID(t, entered)
		stop := M{"id": "stop-readiness", "executionId": "ready-execution", "kind": "stop"}
		noErr(t, host.run(stop))
		noErr(t, host.run(stop))
		waitReadiness(t, func() bool {
			noErr(t, host.tick())
			return host.readinessWork == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		})
		if !readinessTerminal(t, host, "ready-command") ||
			readinessOutbox(t, host, contract.RouteReceipts.Path, `"status":"stopped"`) != 2 ||
			readinessOutbox(t, host, contract.RouteEvents.Path, "ready-command-0") != 0 {
			t.Fatal("stop did not settle the exact command and discard the hung work")
		}
	})
	t.Run("deadline after restart", func(t *testing.T) {
		path, entered, _, cmd := readinessHungGitFixture(t)
		first, shutdown := openReadinessExecutor(t, path)
		noErr(t, first.run(cmd))
		pending := first.readyCommands["ready-command"]
		pending.deadline = nowMs() + 1200 // room for the start, shutdown and restart below; then the restarted Git runs into it
		_, err := first.db.Exec("UPDATE commands SET readiness_deadline_ms=? WHERE id=?", pending.deadline, "ready-command")
		noErr(t, err)
		noErr(t, first.tick())
		firstPID := readinessFakeGitPID(t, entered)
		shutdown()
		if !errors.Is(syscall.Kill(firstPID, 0), syscall.ESRCH) {
			t.Fatal("shutdown did not reap the fake Git process")
		}
		noErr(t, os.Remove(entered))
		restarted, _ := openReadinessExecutor(t, path)
		noErr(t, restarted.reconcile())
		next := restarted.readyCommands["ready-command"]
		if next == nil || next.deadline != pending.deadline {
			t.Fatal("restart changed the command deadline")
		}
		noErr(t, restarted.tick())
		restartedPID := readinessFakeGitPID(t, entered)
		waitReadiness(t, func() bool {
			noErr(t, restarted.tick())
			return restarted.readinessWork == nil && readinessTerminal(t, restarted, "ready-command")
		})
		noErr(t, restarted.run(cmd))
		if !errors.Is(syscall.Kill(restartedPID, 0), syscall.ESRCH) ||
			readinessOutbox(t, restarted, contract.RouteReceipts.Path, `"status":"failed"`) != 1 ||
			readinessOutbox(t, restarted, contract.RouteEvents.Path, "readiness-check-deadline") == 0 {
			t.Fatal("deadline did not reap the restarted Git and emit exactly one failure")
		}
	})
}

func TestReadinessHungForgeStopsCredentialAndProviderRead(t *testing.T) {
	for _, blocked := range []string{"auth", "api"} {
		t.Run(blocked, func(t *testing.T) {
			path, entered, release, cmd := readinessHungGitFixture(t)
			root := filepath.Dir(path)
			noErr(t, os.WriteFile(filepath.Join(root, "bin", "git"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			store := filepath.Join(root, "forge")
			noErr(t, os.Mkdir(store, 0o700))
			noErr(t, os.WriteFile(filepath.Join(store, "hosts.yml"), []byte("github.example.test: {}\n"), 0o600))
			t.Setenv("FLEET_FORGE_CONFIG_DIR", store)
			t.Setenv("FLEET_FORGE_REPOSITORIES", "github.example.test/example/fixture")
			program := fmt.Sprintf(`#!/bin/sh
if [ "$1" = %q ]; then
  printf '%%s\n' "$$" > %q
  while [ ! -f %q ]; do /bin/sleep 0.02; done
fi
printf 'fixture-no-authority\n'
`, blocked, entered, release)
			noErr(t, os.WriteFile(filepath.Join(root, "bin", "gh"), []byte(program), 0o700))
			project := cmd["payload"].(M)["project"].(M)
			project["execution"].(M)["forge"] = true
			project["repos"] = []any{M{"id": "fixture", "forge": "github", "remote": "https://github.example.test/example/fixture"}}
			host, _ := openReadinessExecutor(t, path)
			noErr(t, host.run(cmd))
			noErr(t, host.tick())
			pid := readinessFakeGitPID(t, entered)
			noErr(t, host.run(M{"id": "stop-readiness", "executionId": "ready-execution", "kind": "stop"}))
			waitReadiness(t, func() bool {
				noErr(t, host.tick())
				return host.readinessWork == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
			if !readinessTerminal(t, host, "ready-command") ||
				readinessOutbox(t, host, contract.RouteEvents.Path, "ready-command-0") != 0 {
				t.Fatal("cancelled forge probe yielded terminal readiness evidence")
			}
		})
	}
}
