package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func checkWorkReceiptCommitsProcessCloseAtomically(t *testing.T, e *testCoordEnv) {
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,host_id)
		VALUES ('bundled-run','host_job','running','confirmed','windows');
		INSERT INTO command (id,execution_id,host_id,kind,status)
		VALUES ('bundled-script','bundled-run','windows','script','started')`)
	receipt := contract.Receipt{
		HostId: host, ExecutionId: "bundled-run", CommandId: "bundled-script",
		Status: contract.ReceiptStatusCompleted, Artifacts: []string{},
		ProcessClosed: &contract.HostEvent{Id: "bundled-script-3", Seq: 3, Timestamp: nowMs(),
			Type: string(contract.FleetEventTypeProcessClosed), Data: jsonBytes(contract.ProcessClosed{ExitCode: ptr(int64(0)), StdoutClosed: true})},
	}
	read := func(wantState string, wantCount int) {
		t.Helper()
		var state string
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,
			(SELECT count(*) FROM event WHERE execution_id='bundled-run' AND type='process.closed')
			FROM execution WHERE id='bundled-run'`).Scan(&state, &count); err != nil {
			t.Fatal(err)
		}
		if state != wantState || count != wantCount {
			t.Fatalf("state=%s close events=%d, want %s and %d", state, count, wantState, wantCount)
		}
	}
	// Native ID validation happens after ingest. A refused receipt rolls the close back too.
	receipt.NativeSessionId = ptr(strings.Repeat("x", 301))
	if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, headers); code != 400 {
		t.Fatalf("invalid receipt %d %v", code, body)
	}
	read("running", 0)
	receipt.NativeSessionId = nil
	for range 2 {
		if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, headers); code != 200 {
			t.Fatalf("receipt %d %v", code, body)
		}
		read("succeeded", 1)
	}
}

// These standalone jobs settle independently of shared writes. A replay under
// the same contention must leave the first terminal transition intact.
func checkStandaloneJobTerminalReceiptUnderSharedLocks(t *testing.T, e *testCoordEnv) {
	const host = "receipts-shared"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,data) VALUES
		('verify-job','host_job','running','receipts-shared','{"actor":"program-worker"}'),
		('status-job','host_job','running','receipts-shared','{"actor":"program-worker"}');
		INSERT INTO command(id,execution_id,host_id,kind,status,payload) VALUES
		('verify-command','verify-job','receipts-shared','artifact-verify','started','{}'),
		('status-command','status-job','receipts-shared','account-inspect','started','{"payload":{"mode":"status"}}')`)

	blocker, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(e.ctx)
	for _, lock := range []string{GLOBAL, DISPATCH} {
		if err := db.New(blocker).AdvisoryXactLock(e.ctx, lock); err != nil {
			t.Fatal(err)
		}
	}
	serve := e.app.routes()
	for _, kind := range []string{"verify", "status"} {
		b := contract.Receipt{HostId: host, ExecutionId: kind + "-job", CommandId: kind + "-command", Status: contract.ReceiptStatusCompleted}
		send := func(want int) {
			t.Helper()
			ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
			defer cancel()
			r := httptest.NewRequest(http.MethodPost, contract.RouteReceipts.Path, bytes.NewReader(jsonBytes(b))).WithContext(ctx)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+secret)
			resp := httptest.NewRecorder()
			serve.ServeHTTP(resp, r)
			if resp.Code != want {
				t.Fatalf("%s receipt %s: got %d, want %d: %s", kind, b.Status, resp.Code, want, resp.Body)
			}
		}
		send(http.StatusOK)
		var firstEnd time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT ended_at FROM execution WHERE id=$1`, b.ExecutionId).Scan(&firstEnd); err != nil {
			t.Fatal(err)
		}
		send(http.StatusOK)
		b.Status = contract.ReceiptStatusFailed
		send(http.StatusConflict)
		var state, status string
		var end time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.state::text,c.status::text,e.ended_at FROM execution e
			JOIN command c ON c.execution_id=e.id WHERE e.id=$1 AND c.id=$2`, b.ExecutionId, b.CommandId).Scan(&state, &status, &end); err != nil {
			t.Fatal(err)
		}
		if state != "succeeded" || status != "completed" || !end.Equal(firstEnd) {
			t.Fatalf("%s job after replay: execution=%s command=%s end=%s, want succeeded/completed at %s", kind, state, status, end, firstEnd)
		}
	}
}

func checkDispatchWakeBurstDuringTerminalReceipt(t *testing.T, e *testCoordEnv) {
	const host, run = "receipts-burst", "finishing-run"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO session(id) VALUES ('finishing-session');
		INSERT INTO execution(id,kind,state,host_id,session_id)
		VALUES ('finishing-run','agent_run','running','receipts-burst','finishing-session');
		INSERT INTO command(id,execution_id,host_id,kind,status)
		VALUES ('finishing-start','finishing-run','receipts-burst','start','started')`)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
		SELECT 'wake-'||i,'Wake '||i,'desiign','queued',$1,$1 FROM generate_series(1,3) i`, testOwnerEmail)

	ctx := e.ctx
	blocker, err := e.ownerStore.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(e.ctx)
	var pid int
	if err := blocker.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if err := db.New(blocker).HostReceiptLockExecution(ctx, run); err != nil {
		t.Fatal(err)
	}
	request := func(path string, body any) *http.Request {
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(jsonBytes(body))).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+secret)
		return r
	}
	serve := e.app.routes()
	receipt := request(contract.RouteReceipts.Path, contract.Receipt{
		HostId: host, ExecutionId: run, CommandId: "finishing-start", Status: contract.ReceiptStatusCompleted,
		ProcessClosed: &contract.HostEvent{Id: "finishing-start-1", Seq: 1, Timestamp: nowMs(),
			Type: string(contract.FleetEventTypeProcessClosed), Data: jsonBytes(contract.ProcessClosed{ExitCode: ptr(int64(0)), StdoutClosed: true})},
	})
	settled := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resp := httptest.NewRecorder()
		serve.ServeHTTP(resp, receipt)
		settled <- resp
	}()
	waitCaptureTestBlocker(t, e, pid)
	var sharedLocks int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks
		WHERE locktype='advisory' AND granted AND objsubid=1
		AND classid IN ((hashtextextended($1,0)>>32 & 4294967295)::oid, (hashtextextended($2,0)>>32 & 4294967295)::oid)
		AND $3=ANY(pg_blocking_pids(pg_locks.pid))`, GLOBAL, DISPATCH, pid).Scan(&sharedLocks); err != nil || sharedLocks != 0 {
		t.Fatalf("terminal receipt holds %d shared locks while blocked: %v", sharedLocks, err)
	}
	if err := e.app.dispatchPass(ctx, true); err != nil {
		t.Fatalf("dispatch while terminal receipt waits: %v", err)
	}
	var started int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT count(DISTINCT task_id) FROM session WHERE task_id LIKE 'wake-%'`).Scan(&started); err != nil || started != 3 {
		t.Fatalf("task starts = %d, want 3: %v", started, err)
	}
	poll := httptest.NewRecorder()
	serve.ServeHTTP(poll, request("/api/hosts/poll?wait=1ms", doc{"hostId": host}))
	if poll.Code != http.StatusOK {
		t.Fatalf("host poll while terminal receipt waits: %d %s", poll.Code, poll.Body)
	}
	select {
	case resp := <-settled:
		t.Fatalf("terminal receipt returned before the row unlocked: %d %s", resp.Code, resp.Body)
	default:
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if resp := <-settled; resp.Code != http.StatusOK {
		t.Fatalf("terminal receipt: %d %s", resp.Code, resp.Body)
	}

	// A teardown the host never answers goes out at once a few times, in case a reply was lost, then ends no held poll.
	// A stop and a start always do: a draining executor drops them without a receipt.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,session_id)
		VALUES ('finishing-run:attempt:one','agent_run','failed','receipts-burst','finishing-session');
		INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload)
		VALUES ('unanswered','finishing-run:attempt:one','finishing-session','receipts-burst','teardown','pending','{"payload":{}}')`)
	for _, kind := range []string{"teardown", "stop", "start"} {
		lifecycleSQL(t, e, `UPDATE command SET kind=$1 WHERE id='unanswered'`, kind)
		for i := range pollPromptSends + 1 {
			held := kind == "teardown" && i == pollPromptSends
			wait := time.Minute
			if held {
				wait = 300 * time.Millisecond
			}
			start, poll := time.Now(), httptest.NewRecorder()
			serve.ServeHTTP(poll, request("/api/hosts/poll?wait="+wait.String(), doc{"hostId": host}))
			took := time.Since(start)
			if poll.Code != http.StatusOK || !strings.Contains(poll.Body.String(), `"unanswered"`) || (took >= wait) != held {
				t.Fatalf("poll %d with an unanswered %s: %d after %s of %s: %s", i, kind, poll.Code, took, wait, poll.Body)
			}
		}
	}
}

// A receipt plans its locks before its transaction. When what decided the plan changed meanwhile (the session's creator,
// the run's session or pipeline, an account-status command's mode), the receipt changes nothing and answers a retryable
// 503, and a fresh receipt plans again.
func checkReceiptRejectsStaleLockPlan(t *testing.T, e *testCoordEnv) {
	const host = "receipts-stale"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	for _, tc := range []struct {
		name   string
		change string
	}{
		{"creator", `UPDATE session SET created_by_session_id='new-parent' WHERE id='receipt-session'`},
		{"session", `UPDATE execution SET session_id='new-parent' WHERE id='receipt-run'`},
		{"pipeline", `UPDATE execution SET data='{"pipelineRunId":"fixture-pipeline"}' WHERE id='receipt-run'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycleSQL(t, e, `INSERT INTO session(id) VALUES ('old-parent'), ('new-parent') ON CONFLICT DO NOTHING;
				INSERT INTO session(id,created_by_session_id) VALUES ('receipt-session','old-parent')
				ON CONFLICT (id) DO UPDATE SET created_by_session_id='old-parent';
				INSERT INTO execution(id,kind,state,host_id,session_id) VALUES ('receipt-run','agent_run','running','receipts-stale','receipt-session')
				ON CONFLICT (id) DO UPDATE SET state='running',session_id='receipt-session',data='{}';
				INSERT INTO command(id,execution_id,host_id,kind,status) VALUES ('receipt-start','receipt-run','receipts-stale','start','started')
				ON CONFLICT (id) DO UPDATE SET status='started'`)
			b := contract.Receipt{HostId: host, ExecutionId: "receipt-run", CommandId: "receipt-start", Status: contract.ReceiptStatusCompleted}
			q := &Request{app: e.app, host: &authHost{HostID: host}, r: httptest.NewRequest(http.MethodPost, contract.RouteReceipts.Path, nil).WithContext(e.ctx)}
			locks, err := hostReceiptLocks(q, &b)
			if err != nil || len(locks) != 3 {
				t.Fatalf("initial lock plan: %v, %v", locks, err)
			}
			lifecycleSQL(t, e, tc.change)
			err = e.appStore.Write(e.ctx, q, locks, func(q *Request) error {
				_, _, err := e.app.statusReceiptIn(q, &b, locks)
				return err
			})
			var he *HTTPError
			if !errors.As(err, &he) || he.Code != http.StatusServiceUnavailable {
				t.Fatalf("receipt under stale locks returned %v, want retryable HTTP 503", err)
			}
			var state, status string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.state::text, c.status::text FROM execution e
				JOIN command c ON c.execution_id=e.id WHERE e.id='receipt-run' AND c.id='receipt-start'`).Scan(&state, &status); err != nil || state != "running" || status != "started" {
				t.Fatalf("stale plan changed execution=%s or command=%s: %v", state, status, err)
			}
			if tc.name == "creator" {
				if code, reply := e.callJSON(t, http.MethodPost, contract.RouteReceipts.Path, b, headers); code != http.StatusOK {
					t.Fatalf("fresh receipt returned %d: %v", code, reply)
				}
			}
		})
	}
	// An account-status receipt's plan depends on its command's mode: a changed mode is a stale plan too.
	t.Run("command mode", func(t *testing.T) {
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,data)
			VALUES ('mode-job','host_job','running','receipts-stale','{"actor":"program-worker"}');
			INSERT INTO command(id,execution_id,host_id,kind,status,payload)
			VALUES ('mode-inspect','mode-job','receipts-stale','account-inspect','started','{"payload":{"mode":"status"}}')`)
		b := contract.Receipt{HostId: "receipts-stale", ExecutionId: "mode-job", CommandId: "mode-inspect", Status: contract.ReceiptStatusFailed}
		q := &Request{app: e.app, host: &authHost{HostID: b.HostId}, r: httptest.NewRequest(http.MethodPost, contract.RouteReceipts.Path, nil).WithContext(e.ctx)}
		locks, err := hostReceiptLocks(q, &b)
		if err != nil || len(locks) != 1 || locks[0] != "execution:mode-job" {
			t.Fatalf("status lock plan: %v, %v", locks, err)
		}
		lifecycleSQL(t, e, `UPDATE command SET payload='{"payload":{"mode":"limits"}}' WHERE id='mode-inspect'`)
		err = e.appStore.Write(e.ctx, q, locks, func(q *Request) error {
			_, _, err := e.app.statusReceiptIn(q, &b, locks)
			return err
		})
		var he *HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusServiceUnavailable {
			t.Fatalf("receipt under stale locks returned %v, want retryable HTTP 503", err)
		}
		locks, err = hostReceiptLocks(q, &b)
		if err != nil || len(locks) != 2 || locks[0] != GLOBAL || locks[1] != DISPATCH {
			t.Fatalf("quota probe lock plan: %v, %v", locks, err)
		}
	})
}

// One GLOBAL transaction for a whole inventory held every other write for seconds (P-5664). A session whose turn is
// being admitted (its lock is held) keeps its workspace.
func checkInventoryReleasesOneSessionPerTransaction(t *testing.T, e *testCoordEnv) {
	const host = "inventory-host"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now(),jsonb_build_object('capabilities',jsonb_build_array($2::text)))
		ON CONFLICT (id) DO UPDATE SET payload=excluded.payload`, host, string(contract.CapabilityWorkspaceReleaseV1))
	req := contract.HostInventoryRequest{}
	for _, sid := range []string{"settled-a", "settled-b", "settled-c"} {
		lifecycleSQL(t, e, `INSERT INTO session(id,archived_at) VALUES ($1,now())`, sid)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,session_id,data)
			VALUES ($1||'-run','agent_run','succeeded',$2,$1,'{"dispatch":{"workspaceKey":""}}')`, sid, host)
		req.Sessions = append(req.Sessions, contract.HostInventorySession{Id: sid, Bytes: 1})
	}
	turn, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer turn.Rollback(e.ctx)
	if err := db.New(turn).AdvisoryXactLock(e.ctx, "session:settled-b"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.callJSON(t, "POST", contract.RouteInventory.Path, req, headers); code != 200 || body["deferred"] != float64(1) {
		t.Fatalf("inventory %d %v, want settled-b deferred", code, body)
	}
	var released string
	var transactions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(session_id,' ' ORDER BY session_id),''),count(DISTINCT xmin::text)
		FROM command WHERE host_id=$1 AND kind='teardown'`, host).Scan(&released, &transactions); err != nil {
		t.Fatal(err)
	}
	if released != "settled-a settled-c" || transactions != 2 {
		t.Fatalf("released %q in %d transactions, want settled-a and settled-c in one each", released, transactions)
	}
	// "unknown" is an executor's word after its restart: that teardown runs no more, and the next turn may start.
	lifecycleSQL(t, e, `UPDATE command SET status='unknown', payload='{"payload":{"dehydrate":true}}' WHERE session_id='settled-a'`)
	settled := "settled-a"
	if held, err := db.New(e.ownerStore.pool).SessionReleasePending(e.ctx, &settled); err != nil || held {
		t.Fatalf("an interrupted teardown holds the session: %v, %v", held, err)
	}
}

// Host routes share one database: each check seeds executions, commands and projects of its own ids.
func TestHostReceiptsUnderLocks(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, c := range []struct {
		name  string
		check func(*testing.T, *testCoordEnv)
	}{
		{"process close commits with the receipt", checkWorkReceiptCommitsProcessCloseAtomically},
		{"standalone job receipt under shared locks", checkStandaloneJobTerminalReceiptUnderSharedLocks},
		{"stale lock plan", checkReceiptRejectsStaleLockPlan},
		{"dispatch while a terminal receipt waits", checkDispatchWakeBurstDuringTerminalReceipt},
		{"inventory releases one session per transaction", checkInventoryReleasesOneSessionPerTransaction},
		{"site pass", sitePassKeepsTheKey},
		{"Fleet browser capture grant", fleetBrowserCaptureGrant},
		{"MCP GET latency", mcpGetLatency},
		{"CI test report shapes", checkDeliveryTestReport},
		{"local usage receipt replaces day", checkLocalUsageReceiptReplacesDay},
	} {
		t.Run(c.name, func(t *testing.T) { c.check(t, e) })
	}
}

func checkLocalUsageReceiptReplacesDay(t *testing.T, e *testCoordEnv) {
	first := []contract.LocalUsageRow{
		{Harness: "claude", Day: "2026-12-30", Model: "claude-opus-4-6", InputTokens: 100, CacheReadTokens: 200, CacheWriteTokens: 10, OutputTokens: 50},
		{Harness: "codex", Day: "2026-12-30", Model: ""},
	}
	second := []contract.LocalUsageRow{
		{Harness: "claude", Day: "2026-12-30", Model: "claude-opus-4-6", InputTokens: 250, CacheReadTokens: 400, CacheWriteTokens: 20, OutputTokens: 75},
	}
	for _, batch := range [][]contract.LocalUsageRow{first, second} {
		if err := e.ownerStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return settleLocalUsage(q, "owner-mac", batch)
		}); err != nil {
			t.Fatal(err)
		}
	}
	var lu *contract.WorkReportLocalUsage
	if err := e.ownerStore.Read(e.ctx, nil, func(q *Request) (err error) {
		lu, err = readLocalUsage(q, time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if lu.InputTokens != 250 || lu.CacheReadTokens != 400 || lu.CacheWriteTokens != 20 || lu.OutputTokens != 75 || len(lu.Rows) != 1 || !slices.Equal(lu.MissingDays, []string{"2026-12-29"}) {
		t.Fatalf("second sending did not replace day cleanly: %+v", lu)
	}
}
