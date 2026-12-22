package main

import (
	"context"
	"errors"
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

func TestNativeBunScopeAndRollback(t *testing.T) {
	dir := t.TempDir()
	bun := filepath.Join(dir, "bun")
	if err := os.WriteFile(bun, []byte("#!/bin/sh\nprintf '1.3.13\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	usualPath := t.TempDir()
	nativePath := t.TempDir()
	t.Setenv("PATH", usualPath)
	host, otherHost, version := "pds18-native", "owner-mac", "1.3.13"
	active := contract.ProjectContext{Environments: []contract.ProjectEnvironment{
		{HostId: &host, NativeBun: &version},
		{HostId: &otherHost},
	}}
	rolledBack := contract.ProjectContext{Environments: []contract.ProjectEnvironment{
		{HostId: &host},
	}}
	native := func(toolDir string) []string {
		cmd := newCmd("/bin/sh", "")
		setEnv(cmd, "PATH", nativePath)
		if toolDir != "" {
			applyNativeToolPath(cmd, toolDir)
		}
		return cmd.Env
	}
	code := func(toolDir string) []string {
		return shellEnv(nil, &codeShell{ToolDir: toolDir})
	}
	check := func(env []string, want bool) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", "command -v bun && bun --version")
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if want {
			if err != nil || string(out) != bun+"\n1.3.13\n" {
				t.Fatalf("pinned shell lookup: %q, %v", out, err)
			}
		} else if err == nil || strings.TrimSpace(string(out)) != "" {
			t.Fatalf("a nonmatching shell found Bun: %q, %v", out, err)
		}
	}
	activeEnv := native(dir)
	for _, tc := range []struct {
		name, project, host, profile string
		eligible, lab                bool
		settings                     contract.ProjectContext
		want                         bool
	}{
		{"matched", "cs", "pds18-native", "coding-worker", true, false, active, true},
		{"other project", "fleet", "pds18-native", "coding-worker", true, false, active, false},
		{"other host", "cs", "owner-mac", "coding-worker", true, false, active, false},
		{"other profile", "cs", "pds18-native", "reviewer", true, false, active, false},
		{"lab qualification", "cs", "pds18-native", "coding-worker", true, true, active, false},
		{"pipeline omitted eligibility", "cs", "pds18-native", "coding-worker", false, false, active, false},
		{"rolled back", "cs", "pds18-native", "coding-worker", true, false, rolledBack, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := M{"kind": "start", "id": "test-start", "executionId": "test-run", "payload": M{
				"projectId": tc.project, "agentConfig": M{"id": tc.profile}, "project": tc.settings,
			}}
			if tc.eligible {
				cmd["payload"].(M)["nativeBun"] = true
			}
			if tc.lab {
				cmd["run"] = M{"experimentId": "test-experiment"}
			}
			var toolDir string
			e := executor{host: tc.host}
			if e.selectsNativeBun(typedCommand(cmd)) {
				toolDir = dir
			}
			for _, entry := range []struct {
				env  []string
				path string
			}{{native(toolDir), nativePath}, {code(toolDir), usualPath}} {
				check(entry.env, tc.want)
				if tc.want {
					entry.path = dir + string(os.PathListSeparator) + entry.path
				}
				if !slices.Contains(entry.env, "PATH="+entry.path) {
					t.Fatalf("shell lost its inherited PATH %q", entry.path)
				}
			}
		})
	}
	// An already prepared worker still resolves its cached Bun after a fresh launch rolls back.
	check(activeEnv, true)
	if os.Getenv("PATH") != usualPath {
		t.Fatal("executor PATH changed")
	}
}

func TestNativeBunPreparationKeepsWorkerControlsResponsive(t *testing.T) {
	e, _ := scriptExecutor(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.runOrFail(M{"kind": "script", "id": "active-start", "executionId": "active", "payload": M{"command": "exec /bin/sleep 30"}}))
	if l := e.live["active"]; l != nil {
		t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	} else {
		t.Fatal("unrelated worker did not start")
	}
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	e.stopCtx = ctx
	provision := func(ctx context.Context) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "", errors.New("invented download failure")
		}
	}
	for _, id := range []string{"cancelled", "failed"} {
		body := M{"kind": "start", "id": id + "-start", "executionId": id, "sessionId": id}
		_, err := e.db.Exec("INSERT INTO commands(id, body) VALUES(?,?)", id+"-start", enc(body))
		must(err)
		must(e.prepareNativeBun(nativeBunStart{body, id, id}, provision))
	}
	must(e.runOrFail(M{"kind": "stop", "id": "active-stop", "executionId": "active"}))
	settle(t, e, "active")
	if lastReceipt(e, "active-stop") != "stopped" {
		t.Fatal("unrelated stop did not settle while provisioning was pending")
	}
	must(e.runOrFail(M{"kind": "stop", "id": "cancelled-stop", "executionId": "cancelled", "sessionId": "cancelled"}))
	close(release)
	for e.nativeBun.result != nil && ctx.Err() == nil {
		must(e.finishNativeBunPreparation(ctx))
		time.Sleep(time.Millisecond)
	}
	if lastReceipt(e, "cancelled-start") != "stopped" || lastReceipt(e, "cancelled-stop") != "stopped" ||
		lastReceipt(e, "failed-start") != "failed" {
		t.Fatal("pending launches did not keep their cancellation and failure outcomes")
	}
}

func TestNativeBunPreparationDoesNotLaunchDuringShutdown(t *testing.T) {
	e, _ := scriptExecutor(t)
	body := M{"kind": "start", "id": "pending-start", "executionId": "pending", "sessionId": "session"}
	if _, err := e.db.Exec("INSERT INTO commands(id, body) VALUES(?,?)", "pending-start", enc(body)); err != nil {
		t.Fatal(err)
	}
	result := make(chan nativeBunResult, 1)
	result <- nativeBunResult{dir: t.TempDir()}
	if !e.updateDrain.Enter(true) {
		t.Fatal("admission fence refused")
	}
	e.nativeBun = nativeBunPreparation{starts: []nativeBunStart{{body, "pending", "session"}}, result: result}
	ctx, cancel := context.WithCancel(t.Context())
	e.stopCtx = ctx
	cancel()
	if err := e.finishNativeBunPreparation(ctx); err != nil {
		t.Fatal(err)
	}
	if _, open := e.commandBody("pending-start", true); !open || exists(e.commandDir("session", "")) || len(e.live) != 0 {
		t.Fatal("the executor processed a ready start during shutdown")
	}
}

func TestNativeBunSettlementErrorRequiresJournalRecovery(t *testing.T) {
	e, _ := scriptExecutor(t)
	for _, id := range []string{"first", "second"} {
		body := M{"kind": "start", "id": id, "executionId": id, "sessionId": id}
		if _, err := e.db.Exec("INSERT INTO commands(id, body) VALUES(?,?)", id, enc(body)); err != nil {
			t.Fatal(err)
		}
		if !e.updateDrain.Enter(true) {
			t.Fatal("admission fence refused")
		}
		e.nativeBun.starts = append(e.nativeBun.starts, nativeBunStart{body, id, id})
	}
	if _, err := e.db.Exec(`CREATE TRIGGER fail_event BEFORE INSERT ON outbox WHEN NEW.route = '/api/hosts/events'
		BEGIN SELECT RAISE(FAIL, 'invented journal error'); END`); err != nil {
		t.Fatal(err)
	}
	result := make(chan nativeBunResult, 1)
	result <- nativeBunResult{err: errors.New("invented download failure")}
	e.nativeBun.result = result
	var recovery tickFailed
	if err := e.finishNativeBunPreparation(t.Context()); !errors.As(err, &recovery) {
		t.Fatalf("journal failure did not require executor recovery: %v", err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if lastReceipt(e, "first") != "unknown" || lastReceipt(e, "second") != "unknown" {
		t.Fatal("recovery left an accepted command unaccounted for")
	}
}

type heartbeatNativeBunHarness struct {
	Harness
	heartbeat <-chan struct{}
}

func (h heartbeatNativeBunHarness) Command(string, string, map[string]any) (*exec.Cmd, []byte, error) {
	select {
	case <-h.heartbeat:
		return nil, nil, errors.New("invented preparation observed heartbeat")
	case <-time.After(4 * time.Second):
		return nil, nil, errors.New("heartbeat missing during preparation")
	}
}

func TestNativeBunStartKeepsHostPollingDuringPreparation(t *testing.T) {
	e, _ := scriptExecutor(t)
	heartbeat := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != pollRoute {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if req.URL.Query().Get("wait") == "" {
			select {
			case heartbeat <- struct{}{}:
			default:
			}
		}
		_, _ = w.Write([]byte(`{"commands":[]}`))
	}))
	t.Cleanup(server.Close)
	e.url, e.token = server.URL, "fixture"
	e.firstPollSent.Store(true) // distinguish the held command poll from the short heartbeat
	prevEvery := commandHeartbeatEvery
	commandHeartbeatEvery = 20 * time.Millisecond
	t.Cleanup(func() { commandHeartbeatEvery = prevEvery })
	const harness = "test-bun-heartbeat"
	Harnesses[harness] = heartbeatNativeBunHarness{heartbeat: heartbeat}
	t.Cleanup(func() { delete(Harnesses, harness) })

	body := M{"kind": "start", "id": "pending-start", "executionId": "pending", "sessionId": "session", "payload": M{"harness": harness}}
	if _, err := e.db.Exec("INSERT INTO commands(id, body) VALUES(?,?)", "pending-start", enc(body)); err != nil {
		t.Fatal(err)
	}
	result := make(chan nativeBunResult, 1)
	result <- nativeBunResult{dir: t.TempDir()}
	if !e.updateDrain.Enter(true) {
		t.Fatal("admission fence refused")
	}
	e.nativeBun = nativeBunPreparation{starts: []nativeBunStart{{body, "pending", "session"}}, result: result}
	if err := e.exchange(); err != nil {
		t.Fatal(err)
	}
	if got := failureReasons(t, e, "pending"); !slices.Equal(got, []string{"invented preparation observed heartbeat"}) {
		t.Fatalf("slow start did not see its heartbeat: %v", got)
	}
}
