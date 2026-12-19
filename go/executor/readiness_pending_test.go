package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func pendingReadinessFixture(t *testing.T, broken bool) (string, string, string, M) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires local Node for the fake launch")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	checkout, registry := filepath.Join(dir, "checkout"), filepath.Join(dir, "accounts.json")
	noErr(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o700))
	noErr(t, os.WriteFile(registry, []byte(enc(M{"fixture-account": M{"harness": "codex", "readiness": "ready", "home": dir}})), 0o600))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	binding := filepath.Join(dir, "binding")
	noErr(t, os.WriteFile(binding, []byte("{}"), 0o600))
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	module, starts, release := filepath.Join(dir, "fixture.cjs"), filepath.Join(dir, "starts"), filepath.Join(dir, "release")
	noErr(t, os.WriteFile(module, []byte(fmt.Sprintf(fakeLocalBrowserProbe, starts, release)), 0o600))
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	executable := filepath.Join(dir, "fake-pass")
	if broken {
		executable = filepath.Join(dir, "fake-fail")
	}
	noErr(t, os.WriteFile(executable, nil, 0o600))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", executable)
	cmd := M{"id": "ready-command", "executionId": "ready-execution", "kind": "readiness",
		"payload": M{"projectId": "fixture-project", "verifyBeforePlacement": true, "project": M{
			"agentSiteAccess": M{"mode": "web"}, "execution": M{"tools": []any{"browser"}}, "roles": M{"worker": "codex"},
			"environments": []any{M{"hostId": "h1", "checkoutPath": checkout}}}}}
	return filepath.Join(dir, "journal.sqlite"), starts, release, cmd
}

func openReadinessExecutor(t *testing.T, journal string) (*executor, func()) {
	t.Helper()
	db, err := openJournal(journal)
	noErr(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	host := &executor{db: db, ex: db, host: "h1", root: filepath.Dir(journal), stopCtx: ctx}
	done := false
	clean := func() {
		if !done {
			done = true
			cancel()
			host.stopReadinessWork()
			host.stopLocalBrowserProbe()
			noErr(t, db.Close())
		}
	}
	t.Cleanup(clean)
	return host, clean
}

func readinessTerminal(t *testing.T, e *executor, id string) bool {
	t.Helper()
	var terminal bool
	noErr(t, e.db.QueryRow("SELECT terminal FROM commands WHERE id=?", id).Scan(&terminal))
	return terminal
}

func readinessOutbox(t *testing.T, e *executor, route, needle string) int {
	t.Helper()
	var n int
	noErr(t, e.db.QueryRow("SELECT count(*) FROM outbox WHERE route=? AND instr(body,?)>0", route, needle).Scan(&n))
	return n
}

func waitReadiness(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("readiness fixture did not reach its awaited state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReadinessPendingResumesAndSettlesOnce(t *testing.T) {
	for _, broken := range []bool{false, true} {
		name, terminal := "working", "completed"
		if broken {
			name, terminal = "broken", "failed"
		}
		t.Run(name, func(t *testing.T) {
			path, starts, release, cmd := pendingReadinessFixture(t, broken)
			first, stopFirst := openReadinessExecutor(t, path)
			noErr(t, first.run(cmd))
			noErr(t, first.run(cmd))
			if readinessTerminal(t, first, "ready-command") {
				t.Fatal("readiness accepted files as terminal launch evidence")
			}
			noErr(t, first.tick())
			if first.readyCommands["ready-command"] == nil {
				var body string
				noErr(t, first.db.QueryRow("SELECT body FROM outbox WHERE route=? ORDER BY rowid LIMIT 1", contract.RouteEvents.Path).Scan(&body))
				t.Fatalf("settled without launch: %s", body)
			}
			waitReadiness(t, func() bool {
				b, _ := os.ReadFile(starts)
				return strings.Count(string(b), "\n") == 1
			})
			original := first.readyCommands["ready-command"]
			if original == nil || original.result != nil {
				t.Fatal("pending browser published an early completion")
			}
			idle, err := first.activateIdle(context.Background())
			noErr(t, err)
			if idle || readinessOutbox(t, first, contract.RouteReceipts.Path, `"status":"accepted"`) != 1 ||
				readinessOutbox(t, first, contract.RouteEvents.Path, "ready-command-0") != 0 {
				t.Fatal("unfinished check escaped into the outbox or update drain")
			}

			stopFirst()
			second, stopSecond := openReadinessExecutor(t, path)
			noErr(t, second.reconcile())
			if p := second.readyCommands["ready-command"]; p == nil || p.deadline != original.deadline || p.result != nil {
				t.Fatal("restart lost the original deadline or recovered a process-local result")
			}
			noErr(t, second.tick())
			waitReadiness(t, func() bool {
				b, _ := os.ReadFile(starts)
				return strings.Count(string(b), "\n") == 2
			})
			noErr(t, os.WriteFile(release, nil, 0o600))
			waitReadiness(t, func() bool {
				noErr(t, second.tick())
				return readinessTerminal(t, second, "ready-command")
			})
			if n := readinessOutbox(t, second, contract.RouteReceipts.Path, `"status":"`+terminal+`"`); n != 1 {
				t.Fatalf("terminal receipts = %d, want one %s", n, terminal)
			}
			if n := readinessOutbox(t, second, contract.RouteEvents.Path, "ready-command-0"); n != 1 {
				t.Fatalf("readiness events = %d", n)
			}
			if broken && (readinessOutbox(t, second, contract.RouteEvents.Path, "ready-command-1") != 1 ||
				readinessOutbox(t, second, contract.RouteEvents.Path, "browser-launch-failed: exit 3") == 0) {
				t.Fatal("broken runtime lost its fixed startup cause")
			}
			if readinessOutbox(t, second, contract.RouteEvents.Path, `"check":"checkout"`) != 1 ||
				readinessOutbox(t, second, contract.RouteEvents.Path, `"check":"account"`) != 1 {
				t.Fatal("terminal event lost existing checks")
			}
			stopSecond()
			third, _ := openReadinessExecutor(t, path)
			noErr(t, third.reconcile())
			noErr(t, third.run(cmd))
			noErr(t, third.tick())
			if len(third.readyCommands) != 0 || readinessOutbox(t, third, contract.RouteReceipts.Path, `"status":"`+terminal+`"`) != 1 ||
				readinessOutbox(t, third, contract.RouteReceipts.Path, `"status":"accepted"`) != 1 {
				t.Fatal("restart or redelivery repeated a durable terminal receipt")
			}
		})
	}
}

func TestReadinessPendingStopAndExpiredRestart(t *testing.T) {
	for _, stop := range []bool{true, false} {
		name := "expired"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			path, starts, release, cmd := pendingReadinessFixture(t, false)
			first, cleanup := openReadinessExecutor(t, path)
			noErr(t, first.run(cmd))
			status := "failed"
			if stop {
				noErr(t, first.tick())
				waitReadiness(t, func() bool { _, err := os.Stat(starts); return err == nil })
				stopCommand := M{"id": "stop-readiness", "executionId": "ready-execution", "kind": "stop"}
				noErr(t, first.run(stopCommand))
				noErr(t, first.run(stopCommand))
				noErr(t, os.WriteFile(release, nil, 0o600))
				status = "stopped"
			} else {
				pending := first.readyCommands["ready-command"]
				pending.deadline = nowMs() - 1
				_, err := first.db.Exec("UPDATE commands SET readiness_deadline_ms=? WHERE id=?", pending.deadline, "ready-command")
				noErr(t, err)
			}
			cleanup()
			restarted, _ := openReadinessExecutor(t, path)
			noErr(t, restarted.reconcile())
			noErr(t, restarted.tick())
			noErr(t, restarted.run(cmd))
			var receipts int
			noErr(t, restarted.db.QueryRow("SELECT count(*) FROM outbox WHERE route=? AND json_extract(body,'$.commandId')=? AND json_extract(body,'$.status')=?", contract.RouteReceipts.Path, "ready-command", status).Scan(&receipts))
			if !readinessTerminal(t, restarted, "ready-command") || receipts != 1 {
				t.Fatal("terminal receipt missing after stop/deadline replay")
			}
			if stop && readinessOutbox(t, restarted, contract.RouteEvents.Path, "ready-command-0") != 0 {
				t.Fatal("late readiness evidence completed a stopped command")
			}
			if !stop {
				if _, err := os.Stat(starts); !os.IsNotExist(err) ||
					readinessOutbox(t, restarted, contract.RouteEvents.Path, "readiness-check-deadline") == 0 {
					t.Fatal("expired command started browser work or lost the timeout cause")
				}
			}
		})
	}
}

func TestReadinessPendingSharesLaunchAndRetriesAtomicOutbox(t *testing.T) {
	path, starts, release, cmd := pendingReadinessFixture(t, false)
	host, _ := openReadinessExecutor(t, path)
	other := M{"id": "other-readiness", "executionId": "other-execution", "kind": "readiness", "payload": cmd["payload"]}
	noErr(t, host.run(cmd))
	noErr(t, host.run(other))
	noErr(t, host.tick())
	waitReadiness(t, func() bool { _, err := os.Stat(starts); return err == nil })
	stop := M{"id": "stop-readiness", "executionId": "ready-execution", "kind": "stop"}
	noErr(t, host.run(stop))
	_, err := host.db.Exec(`CREATE TRIGGER fail_readiness_receipt BEFORE INSERT ON outbox
		WHEN json_extract(NEW.body,'$.commandId')='other-readiness' AND json_extract(NEW.body,'$.status')='completed'
		BEGIN SELECT RAISE(ABORT,'fixture receipt rejected'); END`)
	noErr(t, err)
	noErr(t, os.WriteFile(release, nil, 0o600))
	waitReadiness(t, func() bool {
		err := host.tick()
		if err == nil {
			return false
		}
		if !strings.Contains(err.Error(), "fixture receipt rejected") {
			t.Fatal(err)
		}
		return true
	})
	if readinessTerminal(t, host, "other-readiness") ||
		readinessOutbox(t, host, contract.RouteEvents.Path, "other-readiness-0") != 0 {
		t.Fatal("failed receipt committed a partial readiness outcome")
	}
	_, err = host.db.Exec("DROP TRIGGER fail_readiness_receipt")
	noErr(t, err)
	waitReadiness(t, func() bool {
		noErr(t, host.tick())
		return readinessTerminal(t, host, "other-readiness")
	})
	b, err := os.ReadFile(starts)
	noErr(t, err)
	if strings.Count(string(b), "\n") != 1 ||
		readinessOutbox(t, host, contract.RouteEvents.Path, "other-readiness-0") != 1 ||
		readinessOutbox(t, host, contract.RouteEvents.Path, "ready-command-0") != 0 ||
		readinessOutbox(t, host, contract.RouteReceipts.Path, `"status":"completed"`) != 1 {
		t.Fatal("stop or atomic retry duplicated the shared probe, events or terminal result")
	}
}

func TestReadinessPendingRejectsOldSuccessAfterSamePathReplacement(t *testing.T) {
	for _, inflight := range []bool{false, true} {
		name := "completed"
		if inflight {
			name = "inflight"
		}
		t.Run(name, func(t *testing.T) {
			path, starts, release, cmd := pendingReadinessFixture(t, false)
			host, _ := openReadinessExecutor(t, path)
			if !inflight {
				noErr(t, os.WriteFile(release, nil, 0o600))
			}
			if host.browserCapabilityReady(false) {
				t.Fatal("passive probe did not wait for its first sample")
			}
			count := func() int {
				b, _ := os.ReadFile(starts)
				return strings.Count(string(b), "\n")
			}
			waitReadiness(t, func() bool { return count() == 1 })
			if !inflight {
				waitReadiness(t, func() bool { return host.browserCapabilityReady(false) })
				if !host.browserCapabilityReady(false) || count() != 1 {
					t.Fatal("unchanged runtime launched again before its passive refresh")
				}
			}
			module := os.Getenv("FLEET_PLAYWRIGHT_MODULE")
			failing := strings.Replace(fmt.Sprintf(fakeLocalBrowserProbe, starts, release), "exe.endsWith('fake-fail')", "true", 1)
			replacement := module + ".replacement"
			noErr(t, os.WriteFile(replacement, []byte(failing), 0o600))
			noErr(t, os.Rename(replacement, module))
			noErr(t, host.run(cmd))
			waitReadiness(t, func() bool {
				noErr(t, host.tick())
				return count() == 2
			})
			noErr(t, os.WriteFile(release, nil, 0o600))
			waitReadiness(t, func() bool {
				noErr(t, host.tick())
				return readinessTerminal(t, host, "ready-command")
			})
			if count() != 2 ||
				readinessOutbox(t, host, contract.RouteReceipts.Path, `"status":"failed"`) != 1 ||
				readinessOutbox(t, host, contract.RouteEvents.Path, "browser-launch-failed: exit 3") == 0 {
				t.Fatal("explicit readiness reused evidence for the previous runtime incarnation")
			}
		})
	}
}
