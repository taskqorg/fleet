package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The native project-tool route must use the asking execution and expose terminal refusals without creating questions.
func TestNativeQuestionAsk(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, project = "windows", "hello-world"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state) VALUES
		('blocker-task','hello-world','Blocker fixture','in_progress'),
		('sandbox-task','hello-world','Sandbox fixture','in_progress'),
		('choice-task','hello-world','Choice fixture','in_progress');
		UPDATE task SET directed_by='outsider@trial.test' WHERE id='choice-task';
		INSERT INTO session (id,project_id,task_id) VALUES
		('blocker','hello-world','blocker-task'), ('sandbox','hello-world','sandbox-task'), ('choice','hello-world','choice-task'),
		('unbound','hello-world',NULL), ('denied','hello-world',NULL);`)
	lifecycleSQL(t, e, `UPDATE session SET directed_by=$1 WHERE id IN ('blocker','sandbox','choice','unbound')`, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE session SET payload='{"role":"worker"}' WHERE id IN ('blocker','sandbox')`)
	lifecycleSQL(t, e, `UPDATE session SET directed_by='outsider@trial.test' WHERE id='denied'`)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,session_id,project_id,task_id,host_id,directed_by)
		SELECT id,'agent_run','running',id,project_id,task_id,$1,directed_by FROM session WHERE id IN ('blocker','sandbox','choice','unbound','denied')`, host)
	lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,session_id,host_id,kind,status)
		SELECT id||'-cmd',id,id,host_id,'start','started' FROM execution WHERE id IN ('blocker','sandbox','choice','unbound','denied')`)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('fixture-pm',$1,$2,1)`, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you)
		VALUES ('fixture-pm',1,'PM','Routing','pm','','','','UTC',false)`)

	ask := func(run, id, projectID string, args doc) (int, map[string]any) {
		t.Helper()
		arguments := contract.ProjectArguments{"text": jsonBytes("What should the fixture do?"), "requestId": jsonBytes(id)}
		for key, value := range args {
			arguments[key] = jsonBytes(value)
		}
		return e.callJSON(t, "POST", contract.RouteProjectOperations.Path, contract.ProjectReceipt{
			HostId: host, ExecutionId: run, CommandId: run + "-cmd",
			Delegation: contract.ProjectRequest{Operation: "question_ask", Arguments: arguments, RequestId: id, ProjectId: projectID},
		}, headers)
	}
	choice := doc{"options": []string{"first", "second"}}
	for _, tc := range []struct {
		name, run, project, guidance string
		status                       int
		args                         doc
	}{
		{"unbound", "unbound", project, "Continue in the task's worker execution", 400, doc{"blocker": "technical", "taskId": "blocker-task"}},
		{"wrong task", "blocker", project, "Omit taskId to use the asking execution's task", 400, doc{"blocker": "technical", "taskId": "choice-task"}},
		{"decision on another task", "choice", project, "use its authorized task handoff", 400, doc{"choice": choice, "taskId": "blocker-task"}},
		{"wrong project", "blocker", "other-project", "Project grant rejected", 403, doc{"blocker": "technical"}},
		{"missing project grant", "denied", project, "Unknown project", 404, doc{"choice": choice}},
		{"ineligible explicit addressee", "choice", project, "Set addressedTo to the email of an authorized Fleet person", 400, doc{"choice": choice, "addressedTo": "outsider@trial.test"}},
		{"owner choice needs consequences", "choice", project, "each option's consequence", 400, doc{"choice": choice, "addressedTo": testOwnerEmail}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reply := ask(tc.run, newID(), tc.project, tc.args)
			if status != tc.status || !strings.Contains(fmt.Sprint(reply["message"]), tc.guidance) {
				t.Fatalf("refusal = %d %v, want %d with %q", status, reply, tc.status, tc.guidance)
			}
		})
	}

	choice["decision"] = "Choose the rollout scope."
	choice["onSilence"] = "The current rollout stays paused."
	choice["optionDetails"] = doc{"first": doc{"label": "Pilot", "effect": "Only the test project receives the change."},
		"second": doc{"label": "All projects", "effect": "Every project receives the change immediately."}}
	for _, tc := range []struct {
		run, task, holder string
		args              doc
	}{
		{"blocker", "blocker-task", "bot:fixture-pm", doc{"blocker": "technical", "resumePlacement": "linux"}},
		{"sandbox", "sandbox-task", "bot:fixture-pm", doc{"blocker": "technical", "resumePlacement": "avoid_current_host"}},
		{"choice", "choice-task", testOwnerEmail, doc{"choice": choice, "addressedTo": testOwnerEmail}},
	} {
		status, reply := ask(tc.run, newID(), project, tc.args)
		if status != 200 || reply["addressedTo"] != tc.holder {
			t.Fatalf("%s = %d %v, want 200 addressed to %q", tc.run, status, reply, tc.holder)
		}
		var task, run string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT task_id, execution_id FROM question WHERE id=$1`, reply["id"]).Scan(&task, &run)
		if err != nil || task != tc.task || run != tc.run {
			t.Fatalf("stored binding = (%q, %q), %v, want (%q, %q)", task, run, err, tc.task, tc.run)
		}
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		reports, err := q.db().TaskEnvironmentBlockers(q.ctx(), ptr("blocker-task"))
		if err != nil {
			return err
		}
		if code, _, _ := environmentHostRefusal(reports, host, string(contract.PlatformDarwin)); code != RefusalHostRequiredPlatform {
			t.Fatalf("worker Linux report did not exclude the Mac: %v", reports)
		}
		if code, _, _ := environmentHostRefusal(reports, "other-host", string(contract.PlatformLinux)); code != "" {
			t.Fatalf("worker Linux report excluded Linux: %v", reports)
		}
		reports, err = q.db().TaskEnvironmentBlockers(q.ctx(), ptr("sandbox-task"))
		if err != nil {
			return err
		}
		if code, _, _ := environmentHostRefusal(reports, host, string(contract.PlatformLinux)); code != RefusalHostAvoided {
			t.Fatalf("sandbox report did not exclude its reporting host: %v", reports)
		}
		if code, _, _ := environmentHostRefusal(reports, "other-host", string(contract.PlatformDarwin)); code != "" {
			t.Fatalf("sandbox report excluded another host: %v", reports)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE text='What should the fixture do?'`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("stored %d fixture questions, want the three valid requests only: %v", count, err)
	}
}

// A workspace teardown on a reused execution ID owns only its command status.
// An early busy refusal must leave the turn and its eventual start receipt in control.
func TestTeardownReceiptPreservesActiveTurn(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, run, start, teardown = "windows", "fixture-run", "fixture-start", "fixture-teardown"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO session (id) VALUES ('fixture-session');
	 INSERT INTO execution (id,kind,state,observation,session_id,host_id,harness,started_at,data)
	 VALUES ('fixture-run','agent_run','running','confirmed','fixture-session','windows','codex',now(),'{}');
	 INSERT INTO command (id,execution_id,session_id,host_id,kind,status) VALUES
	 ('fixture-start','fixture-run','fixture-session','windows','start','started'),
	 ('fixture-teardown','fixture-run','fixture-session','windows','teardown','pending');`)
	check := func(stage, wantState, wantCommand string, wantEnded bool) {
		t.Helper()
		var state, observation, problem, command string
		var ended, endEvent bool
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.state::text,e.observation::text,coalesce(e.problem,''),c.status::text,
		 e.ended_at IS NOT NULL, EXISTS (SELECT 1 FROM event WHERE id='ended:'||e.id)
		 FROM execution e JOIN command c ON c.execution_id=e.id WHERE e.id=$1 AND c.id=$2`, run, teardown).
			Scan(&state, &observation, &problem, &command, &ended, &endEvent)
		if err != nil {
			t.Fatal(err)
		}
		if state != wantState || observation != "confirmed" || problem != "" || command != wantCommand || ended != wantEnded || endEvent != wantEnded {
			t.Errorf("%s: state=%s observation=%s problem=%q teardown=%s ended=%t endEvent=%t", stage, state, observation, problem, command, ended, endEvent)
		}
	}
	replayLaunchReceipt(t, e, headers, host, teardown, run, contract.ReceiptStatusAccepted, "")
	check("teardown accepted", "running", "accepted", false)
	replayNativeEvent(t, e, headers, host, run, "teardown", 1000, `{"reason":"busy-launch-and-command","removed":false}`)
	for range 2 {
		replayLaunchReceipt(t, e, headers, host, teardown, run, contract.ReceiptStatusFailed, "")
		check("teardown refused", "running", "failed", false)
	}
	replayNativeEvent(t, e, headers, host, run, "turn.completed", 1, `{"type":"turn.completed","fleetNormalized":{"lifecycle":"turn.completed","completed":true}}`)
	replayNativeEvent(t, e, headers, host, run, "process.closed", 2, `{"exitCode":0,"stdoutClosed":true,"cleanupUnknown":false,"observedOwnedProcessesRemaining":false}`)
	check("terminal events ingested", "running", "failed", false)
	replayLaunchReceipt(t, e, headers, host, start, run, contract.ReceiptStatusCompleted, "")
	check("start completed", "succeeded", "failed", true)
}

// T-FLT-141: after an unbound host move, dispatch must hand off the retained
// context. The new thread binds to its own primary run and fences subsequent receipts.
func TestHostMoveNativeReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, session = "windows", "moved"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO task (id,title,state) VALUES ('moved-task','Moved task','in_progress');
	 INSERT INTO session (id,task_id,payload) VALUES
	 ('moved','moved-task','{"nativeSessionId":"prior-thread","nativeSessions":{"codex::::":{"nativeSessionId":"prior-thread","executionId":"prior-run","seen":1}}}');
	 INSERT INTO execution (id,kind,state,observation,session_id,task_id,host_id,harness,started_at,data)
	 VALUES ('prior-run','agent_run','succeeded','confirmed','moved','moved-task','pds18-native','codex',now(),'{"startedAt":1}'),
	        ('abandoned-run','agent_run','failed','unconfirmed','moved','moved-task','windows','codex',now(),'{"startedAt":2}')`); err != nil {
		t.Fatal(err)
	}
	start := func(text, wantNative string) dispatchStartCommand {
		t.Helper()
		var command dispatchStartCommand
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s, err := sessionByID(q, session)
			if err != nil {
				return err
			}
			turn, err := agentEnqueue(q, &s, text, newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, turn.ID)
			if err != nil {
				return err
			}
			command, err = e.app.startCommand(q, &run, host, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		payload := agentView[contract.StartPayload](command.Payload)
		if got := deref(payload.NativeSessionId); got != wantNative {
			t.Fatalf("start native ID = %q, want %q", got, wantNative)
		}
		if wantNative == "" && (!strings.Contains(deref(payload.Text), "Current request:\nTask ") || !strings.HasSuffix(deref(payload.Text), "\n"+text) ||
			strings.Count(deref(payload.Text), text) != 1) {
			t.Fatalf("fresh start lost the handoff or repeated the new request: %q", deref(payload.Text))
		}
		return command
	}
	receipt := func(c dispatchStartCommand, status contract.ReceiptStatus, native string, problem *string, want int) {
		t.Helper()
		r := contract.Receipt{HostId: host, CommandId: c.ID, ExecutionId: c.ExecutionID, Status: status, Artifacts: []string{}, NativeSessionId: strPtr(native), Error: problem}
		if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != want {
			t.Fatalf("%s %q: HTTP %d %v, want %d", status, native, code, body, want)
		}
	}
	moved := start("continue on Windows", "")
	receipt(moved, contract.ReceiptStatusStarted, "", nil, 200)
	receipt(moved, contract.ReceiptStatusStarted, "windows-thread", nil, 200)
	receipt(moved, contract.ReceiptStatusCompleted, "wrong-thread", nil, 409)
	// A fresh run started before the fix has only the session capture.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE execution SET data=data-'nativeSessionId' WHERE id=$1`, moved.ExecutionID); err != nil {
		t.Fatal(err)
	}
	receipt(moved, contract.ReceiptStatusCompleted, "wrong-thread", nil, 409)
	receipt(moved, contract.ReceiptStatusCompleted, "windows-thread", nil, 200)
	var state, native string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,s.payload->>'nativeSessionId'
	 FROM execution e JOIN session s ON s.id=e.session_id WHERE e.id=$1`, moved.ExecutionID).Scan(&state, &native); err != nil {
		t.Fatal(err)
	}
	if state != "succeeded" || native != "windows-thread" {
		t.Fatalf("got %s / %s, want succeeded / windows-thread", state, native)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		primary, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: ptr("moved-task")})
		if err != nil {
			return err
		}
		if primary.ID != moved.ExecutionID {
			t.Fatalf("primary task run = %s, want the moved turn %s", primary.ID, moved.ExecutionID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sameHost := start("resume the Windows thread", "windows-thread")
	receipt(sameHost, contract.ReceiptStatusStarted, "wrong-thread", nil, 409)
	reason := "thread/resume rejected by Codex"
	receipt(sameHost, contract.ReceiptStatusFailed, "windows-thread", &reason, 200)
	var observation, problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,observation::text,problem
	 FROM execution WHERE id=$1`, sameHost.ExecutionID).Scan(&state, &observation, &problem); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || observation != "confirmed" || problem != reason {
		t.Fatalf("got %s / %s / %s, want confirmed resume failure", state, observation, problem)
	}

	// C-FLT-941: the host reports the rejected resume. The session forgets the thread, so the next run starts a fresh
	// native session with the handoff instead of failing on the same resume; the same event again changes nothing.
	rejected := contract.HostEvents{HostId: host, ExecutionId: sameHost.ExecutionID, Events: []contract.HostEvent{{
		Id: sameHost.ID + "-1", Seq: 1, Type: string(contract.FleetEventTypeProtocolFailed), Timestamp: nowMs(),
		Data: json.RawMessage(`{"type":"protocol.failed","error":"native resume failed before the turn started","reason":"thread/resume rejected by Codex (RPC -32600)","resumeRejected":true}`)}}}
	for range 2 {
		if code, body := e.callJSON(t, "POST", "/api/hosts/events", rejected, headers); code != 200 {
			t.Fatalf("rejected resume event: HTTP %d %v", code, body)
		}
	}
	fresh := start("start over", "")
	receipt(fresh, contract.ReceiptStatusStarted, "", nil, 200)
	const queuedText = "inspect the current state"
	queued := agentQueued{ID: "queued-after-reset", SessionID: session, RequestID: "req-after-reset",
		Text: queuedText, SentBy: testOwnerEmail, State: "queued", CreatedAt: nowMs()}
	write := func(f func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, f); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error { return queuedMessagePut(q, &queued) })
	write(func(q *Request) error { return agentPromoteOnly(q, session) })
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM queued_message WHERE id=$1", queued.ID).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("next request moved before the fresh attempt settled: %s, %v", state, err)
	}
	receipt(fresh, contract.ReceiptStatusUnknown, "", nil, 200)
	write(func(q *Request) error {
		_, err := executionAbandon(q, fresh.ExecutionID, "fixture: worker ended without a turn outcome")
		return err
	})
	write(func(q *Request) error { return agentPromoteOnly(q, session) })
	var queuedRun string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state,execution_id FROM queued_message WHERE id=$1", queued.ID).Scan(&state, &queuedRun); err != nil || state != "started" || queuedRun == fresh.ExecutionID {
		t.Fatalf("next request was not independently promoted: %s, %s, %v", state, queuedRun, err)
	}
	var recovered dispatchStartCommand
	write(func(q *Request) error {
		run, err := executionGetAs[dispatchExecution](q, queuedRun)
		if err != nil {
			return err
		}
		recovered, err = e.app.startCommand(q, &run, host, nil)
		return err
	})
	payload := agentView[contract.StartPayload](recovered.Payload)
	text := deref(payload.Text)
	if deref(payload.NativeSessionId) != "" || !strings.Contains(text, "[codex, unconfirmed]\nUser: start over") ||
		!strings.Contains(text, "[codex, failed]\nUser: resume the Windows thread") ||
		!strings.Contains(text, "\n\nCurrent request:\nTask ") || !strings.HasSuffix(text, "\n"+queuedText) || strings.Count(text, queuedText) != 1 {
		t.Fatalf("fresh dispatch lost or replayed history: %q", text)
	}
	receipt(recovered, contract.ReceiptStatusStarted, "fresh-thread", nil, 200)
	receipt(recovered, contract.ReceiptStatusCompleted, "fresh-thread", nil, 200)
	start("resume the fresh thread", "fresh-thread")
}

func TestCodexForkRecoveryRetainsHistory(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO session (id,payload) VALUES
	 ('fork-parent','{}'),
	 ('context-child','{"forkOf":{"sessionId":"fork-parent","strategy":"context_transfer"}}'),
	 ('native-child','{"forkOf":{"sessionId":"fork-parent","strategy":"native"},"forkNativeSessionId":"parent-thread"}');
	 INSERT INTO execution (id,kind,state,observation,session_id,host_id,harness,started_at,data) VALUES
	 ('parent-before','agent_run','succeeded','confirmed','fork-parent','windows','codex',now(),'{"startedAt":1}'),
	 ('parent-after','agent_run','succeeded','confirmed','fork-parent','windows','codex',now(),'{"startedAt":2}'),
	 ('context-unknown','agent_run','failed','unconfirmed','context-child','windows','codex',now(),'{"startedAt":3}'),
	 ('native-unknown','agent_run','failed','unconfirmed','native-child','windows','codex',now(),'{"startedAt":4}');
	 INSERT INTO message (id,session_id,execution_id,text,payload) VALUES
	 ('m-before','fork-parent','parent-before','source context at fork','{}'),
	 ('m-after','fork-parent','parent-after','private later source turn','{}'),
	 ('m-context','context-child','context-unknown','uncertain side effect','{}'),
	 ('m-native','native-child','native-unknown','uncertain side effect','{}');
	 INSERT INTO event (id,execution_id,session_id,delta,type,event_seq,payload)
	 VALUES ('late-reply','parent-before','fork-parent',false,'item.completed',1,
	  '{"data":{"fleetNormalized":{"blocks":[{"kind":"text","role":"agent","markdown":"private reply retained after fork"}]}}}');`); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		h := agentHandoff{ID: "initial-fork-context", SessionID: "context-child", Strategy: "fork_summary", Text: "source context at fork",
			Turns: []string{"parent-before"}, State: "delivered", ExecutionID: "context-unknown"}
		if err := handoffPut(q, &h); err != nil {
			return err
		}
		fork := agentForkRecord{ID: "context-fork-record", SourceSessionID: "fork-parent", SessionID: "context-child",
			RequestID: "context-fork", Strategy: "context_transfer", HandoffID: &h.ID}
		if err := sessionForkPut(q, &fork, ""); err != nil {
			return err
		}
		for _, id := range []string{"context-child", "native-child"} {
			s, err := sessionByID(q, id)
			if err != nil {
				return err
			}
			turn, err := agentEnqueue(q, &s, "new request", "recover-"+id, nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, turn.ID)
			if err != nil {
				return err
			}
			command, err := e.app.startCommand(q, &run, host, nil)
			if err != nil {
				return err
			}
			p := agentView[contract.StartPayload](command.Payload)
			text := deref(p.Text)
			if deref(p.NativeSessionId) != "" || strings.Contains(text, "private later source turn") ||
				strings.Contains(text, "private reply retained after fork") ||
				!strings.Contains(text, "[codex, unconfirmed]\nUser: uncertain side effect") ||
				!strings.HasSuffix(text, "Current request:\nnew request") ||
				strings.Contains(text, "source context") != (id == "context-child") ||
				(len(p.Fork) != 0) != (id == "native-child") {
				t.Errorf("%s fork lost or replayed history: %q, fork %s", id, text, p.Fork)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Requirement: a run under another subscription than the one its native session lives under starts a fresh native
// session with the whole bounded handoff; the same subscription resumes; a binding mismatch resets the thread, and so
// does a teardown that removed the worktree since the last run (T-FLT-197: the host swept the session directory with
// the binding marker and refused seven launches).
// Risk: the run resumes the other account's session and the executor refuses it on every launch ("native
// account/session binding mismatch": 42 failed launches in 48 hours), or the fresh session starts from a session
// transition's pending delta alone.
func TestAccountChangeStartsFreshNative(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, session = "windows", "accounts"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO session (id,payload) VALUES
	 ('accounts','{"nativeSessionId":"thread-a","nativeSessions":{"codex::::":{"nativeSessionId":"thread-a","executionId":"run-a","seen":1}}}');
	 INSERT INTO execution (id,kind,state,observation,session_id,host_id,harness,started_at,data)
	 VALUES ('run-a','agent_run','succeeded','confirmed','accounts','windows','codex',now(),
	  '{"startedAt":1,"effectiveAccount":{"accountId":"a","accountName":"acct-a"}}')`); err != nil {
		t.Fatal(err)
	}
	turn := func(account, wantNative, wantHandoff, reports string) {
		t.Helper()
		var command dispatchStartCommand
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s, err := sessionByID(q, session)
			if err != nil {
				return err
			}
			queued, err := agentEnqueue(q, &s, "next for "+account, newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, queued.ID)
			if err != nil {
				return err
			}
			command, err = e.app.startCommand(q, &run, host, &resolvedAccount{AccountID: account, AccountName: "acct-" + account, Binding: ptr("bind-" + account), HostID: host})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		payload := agentView[contract.StartPayload](command.Payload)
		if got := deref(payload.NativeSessionId); got != wantNative {
			t.Fatalf("account %s: start native ID = %q, want %q", account, got, wantNative)
		}
		if text := deref(payload.Text); strings.Contains(text, "Fleet context handoff (") != (wantHandoff != "") || !strings.Contains(text, "Fleet context handoff ("+wantHandoff+")") && wantHandoff != "" {
			t.Fatalf("account %s: want handoff %q, got %q", account, wantHandoff, text)
		}
		if wantHandoff == pmRolloverStrategy {
			text := deref(payload.Text)
			handoff, request, ok := strings.Cut(text, "\n\nCurrent request:\n")
			if !ok || request != "next for "+account || len([]rune(handoff)) > hostMoveRunes || payload.Fork != nil {
				t.Fatalf("rollover launch did not carry one current request and a compact handoff: %q", text)
			}
		}
		statuses := []contract.ReceiptStatus{contract.ReceiptStatusStarted, contract.ReceiptStatusCompleted}
		if reports == "" { // the executor refuses the launch: the account's binding marker for this session is gone
			refused := contract.HostEvents{HostId: host, ExecutionId: command.ExecutionID, Events: []contract.HostEvent{{
				Id: command.ID + "-1", Seq: 1, Type: string(contract.FleetEventTypePreparationFailed), Timestamp: nowMs(),
				Data: json.RawMessage(`{"reason":"native account/session binding mismatch"}`)}}}
			if code, body := e.callJSON(t, "POST", "/api/hosts/events", refused, headers); code != 200 {
				t.Fatalf("account %s binding mismatch event: HTTP %d %v", account, code, body)
			}
			statuses = []contract.ReceiptStatus{contract.ReceiptStatusFailed}
		}
		for _, status := range statuses {
			r := contract.Receipt{HostId: host, CommandId: command.ID, ExecutionId: command.ExecutionID, Status: status, Artifacts: []string{}, NativeSessionId: strPtr(reports)}
			if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
				t.Fatalf("account %s %s: HTTP %d %v", account, status, code, body)
			}
		}
	}
	// A session transition left a delta pending for thread-a; the run goes to account b instead.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		s, err := sessionLocked(q, session)
		if err != nil {
			return err
		}
		turns, err := transcript(q, session)
		if err != nil {
			return err
		}
		if h, err := makeHandoff(q, &s, turns, "delta_since_target_last_seen", "a transition"); err != nil || h == nil {
			return fmt.Errorf("pending delta: %v %v", h, err)
		}
		return sessionPut(q, &s)
	}); err != nil {
		t.Fatal(err)
	}
	turn("b", "", "account_change", "thread-b") // another account: fresh, the whole handoff, not the pending delta
	turn("b", "thread-b", "", "thread-b")       // the same account resumes
	turn("b", "thread-b", "", "")               // the executor refuses the binding: the session forgets the thread
	turn("b", "", "native_reset", "thread-b2")
	// A teardown that kept the worktree changes nothing; one that removed it after the last run does: the next run
	// does not ask the host to resume thread-b2.
	teardown := func(id, data string) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO event (id,execution_id,session_id,delta,type,event_seq,payload)
		 SELECT $1,id,session_id,false,'teardown',99,jsonb_build_object('data',$2::jsonb)
		 FROM execution WHERE session_id='accounts' AND started_at IS NOT NULL ORDER BY started_at DESC LIMIT 1`, id, data); err != nil {
			t.Fatal(err)
		}
	}
	teardown("kept", `{"removed":false,"reason":"uncommitted"}`)
	turn("b", "thread-b2", "", "thread-b2")
	teardown("torn-down", `{"removed":true}`)
	turn("b", "", "native_reset", "thread-b3")
	turn("b", "thread-b3", "", "thread-b3") // the new worktree's thread resumes

	// A PM rotates even when its host and account stay the same.
	t.Setenv("FLEET_PM_ROLLOVER_TURNS", "2")
	if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE session SET payload = payload ||
		'{"role":"pm"}'::jsonb WHERE id = 'accounts'`); err != nil {
		t.Fatal(err)
	}
	turn("b", "", pmRolloverStrategy, "thread-b4")
	turn("b", "thread-b4", "", "thread-b4") // below the fresh threshold
	turn("b", "", pmRolloverStrategy, "")   // the rollover launch fails to bind a thread
	turn("b", "", pmRolloverStrategy, "thread-b5")
	turn("b", "thread-b5", "", "thread-b5")

	// Recorded input usage can rotate earlier than the turn threshold. A cache read is still model input.
	t.Setenv("FLEET_PM_ROLLOVER_TURNS", "100")
	t.Setenv("FLEET_PM_ROLLOVER_INPUT_TOKENS", "100")
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO execution_totals (execution_id, tokens_input, tokens_cache_read)
		SELECT id, 20, 80 FROM execution WHERE session_id = 'accounts' AND started_at IS NOT NULL ORDER BY seq DESC LIMIT 1
		ON CONFLICT (execution_id) DO UPDATE SET tokens_input = 20, tokens_cache_read = 80`); err != nil {
		t.Fatal(err)
	}
	turn("b", "", pmRolloverStrategy, "thread-b6")
}

// Requirement: a bounded handoff (native_reset at ingest, host_move and account_change at dispatch) reads the reply
// text of the turns it keeps only, and renders the same text as one made from the whole transcript.
// Risk: the handoff for a refused resume reads every reply of a long conversation inside the host's event request, the
// request outlasts the executor's delivery deadline, and the batch is rolled back and resent without end (C-FLT-941:
// 961 runs, the run's end held in the host's outbox for two hours).
func TestBoundedHandoffReadsRecentRepliesOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	const session, runs = "long", hostMoveTurns + 3
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO session (id,project_id,payload) VALUES ('long','specq','{}')`); err != nil {
		t.Fatal(err)
	}
	for i := range runs {
		id := fmt.Sprintf("long-%02d", i)
		if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO execution (id,kind,state,observation,session_id,project_id,host_id,harness,started_at,data)
		 VALUES ($1,'agent_run','succeeded','confirmed','long','specq','windows','codex',now()+make_interval(secs => $2),jsonb_build_object('startedAt',$2::int))`, id, i); err != nil {
			t.Fatal(err)
		}
		if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO event (id,execution_id,session_id,project_id,delta,type,event_seq,payload)
		 VALUES ($1,$2,'long','specq',false,'item.completed',1,
		  jsonb_build_object('data',jsonb_build_object('fleetNormalized',jsonb_build_object('blocks',jsonb_build_array(jsonb_build_object('kind','text','role','agent','markdown','reply of '||$2))))))`,
			"event:"+id+":1", id); err != nil {
			t.Fatal(err)
		}
	}
	var whole, recent []agentTurn
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		if whole, err = transcriptForProject(q, session, "specq"); err != nil {
			return err
		}
		recent, err = transcriptRecent(q, session, "specq", "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(whole) != runs || len(recent) != runs || len(whole[0].assistant) != 1 {
		t.Fatalf("turns: whole %d, recent %d, first reply %v", len(whole), len(recent), whole[0].assistant)
	}
	for i, turn := range recent {
		if kept := i >= runs-hostMoveTurns; kept != (len(turn.assistant) == 1) || turn.executionID != whole[i].executionID {
			t.Fatalf("turn %d (%s): reply read %v, want %v", i, turn.executionID, turn.assistant, kept)
		}
	}
	for _, strategy := range []string{"native_reset", "account_change", "host_move"} {
		if got, want := renderHandoff(recent, strategy, "s"), renderHandoff(whole, strategy, "s"); got != want || !strings.Contains(got, fmt.Sprintf("reply of long-%02d", runs-1)) {
			t.Fatalf("%s handoff differs from the whole transcript's:\n%s", strategy, got)
		}
	}
}

func TestWorkReceiptCommitsProcessCloseAtomically(t *testing.T) {
	e := openTestCoordinator(t, false)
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
func TestStandaloneJobTerminalReceiptUnderSharedLocks(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,data) VALUES
		('verify-job','host_job','running','windows','{"actor":"program-worker"}'),
		('status-job','host_job','running','windows','{"actor":"program-worker"}');
		INSERT INTO command(id,execution_id,host_id,kind,status,payload) VALUES
		('verify-command','verify-job','windows','artifact-verify','started','{}'),
		('status-command','status-job','windows','account-inspect','started','{"payload":{"mode":"status"}}')`)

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

func TestDispatchWakeBurstDuringTerminalReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, run = "windows", "finishing-run"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO session(id) VALUES ('finishing-session');
		INSERT INTO execution(id,kind,state,host_id,session_id)
		VALUES ('finishing-run','agent_run','running','windows','finishing-session');
		INSERT INTO command(id,execution_id,host_id,kind,status)
		VALUES ('finishing-start','finishing-run','windows','start','started')`)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by,requested_by)
		SELECT 'wake-'||i,'Wake '||i,'desiign','queued',$1,$1 FROM generate_series(1,20) i`, testOwnerEmail)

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
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT count(DISTINCT task_id) FROM session WHERE task_id LIKE 'wake-%'`).Scan(&started); err != nil || started != 20 {
		t.Fatalf("task starts = %d, want 20: %v", started, err)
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
}

func TestTaskResumeRejectionContinuesVerification(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, sid, taskID = "windows", "resume-task-session", "resume-task"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO task (id,title,state) VALUES ('resume-task','Verify delivery','in_progress');
	 INSERT INTO session (id,task_id,payload) VALUES ('resume-task-session','resume-task','{"nativeSessionId":"rejected-thread"}');
	 INSERT INTO execution (id,kind,state,observation,session_id,task_id,host_id,harness,started_at,data)
	 VALUES ('prior-verification','agent_run','succeeded','confirmed','resume-task-session','resume-task','windows','codex',now(),'{"startedAt":1}');
	 INSERT INTO message (id,session_id,execution_id,text,payload)
	 VALUES ('prior-message','resume-task-session','prior-verification','The merge request has merged.','{}');`); err != nil {
		t.Fatal(err)
	}
	write := func(f func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, f); err != nil {
			t.Fatal(err)
		}
	}
	start := func(q *Request, id string) (dispatchStartCommand, error) {
		run, err := executionGetAs[dispatchExecution](q, id)
		if err != nil {
			return dispatchStartCommand{}, err
		}
		return e.app.startCommand(q, &run, host, nil)
	}
	const input = "Verify the installed merge request."
	var initial dispatchStartCommand
	write(func(q *Request) error {
		s, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		run, err := agentEnqueue(q, &s, input, "verify", nil, nil, host, nil)
		if err != nil {
			return err
		}
		initial, err = start(q, run.ID)
		return err
	})
	if got := deref(agentView[contract.StartPayload](initial.Payload).NativeSessionId); got != "rejected-thread" {
		t.Fatalf("initial native thread = %q", got)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO task_delivery_verification
	 (verification_key,task_id,execution_id,deadline,attempt) VALUES ('install-check',$1,$2,now()+interval '1 hour',1)`, taskID, initial.ExecutionID); err != nil {
		t.Fatal(err)
	}
	replayLaunchReceipt(t, e, headers, host, initial.ID, initial.ExecutionID, contract.ReceiptStatusStarted, "")
	rejected := contract.HostEvents{HostId: host, ExecutionId: initial.ExecutionID, Events: []contract.HostEvent{{
		Id: initial.ID + "-1", Seq: 1, Type: "protocol.failed", Timestamp: nowMs(),
		Data: json.RawMessage(`{"type":"protocol.failed","error":"native resume failed before the turn started","reason":"thread/resume rejected by Codex (RPC -32603)","resumeRejected":true,"detail":"Internal error: rollout store busy"}`),
	}}}
	if code, body := e.callJSON(t, "POST", "/api/hosts/events", rejected, headers); code != 200 {
		t.Fatalf("protocol event: HTTP %d %v", code, body)
	}
	var active, history int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE state IN ('preparing','running')),count(*)
	 FROM execution WHERE task_id=$1`, taskID).Scan(&active, &history); err != nil || active != 1 || history != 2 {
		t.Fatalf("before process close: active=%d history=%d error=%v", active, history, err)
	}
	// The close the executor really sends after a pre-turn refusal: its reader stops at protocol.failed, so stdout is not
	// confirmed closed (go/executor TestWorkerReportsCodexPreTurnFailure). Risk: owner-mac run 7f07975f (2026-12-09)
	// reported exactly this and the task dead-ended without the fresh-thread restart.
	close := contract.HostEvent{Id: initial.ID + "-2", Seq: 2, Type: "process.closed", Timestamp: nowMs(),
		Data: json.RawMessage(`{"exitCode":0,"stdoutClosed":false,"turnCompleted":false,"cleanupUnknown":false,"observedOwnedProcessesRemaining":false}`)}
	r := contract.Receipt{HostId: host, CommandId: initial.ID, ExecutionId: initial.ExecutionID, Status: contract.ReceiptStatusFailed,
		Error: ptr("native resume failed before the turn started"), Artifacts: []string{}, ProcessClosed: &close}
	for range 2 {
		if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
			t.Fatalf("failed receipt: HTTP %d %v", code, body)
		}
	}
	var next, state string
	var attempt, attempts, viewCount int
	var retained, teardown bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state::text,v.execution_id,v.attempt,d.executions,tv.execution_count,
	 EXISTS (SELECT 1 FROM execution WHERE id=$2 AND state='failed' AND data->>'resumeReplacedBy'=v.execution_id),
	 EXISTS (SELECT 1 FROM command WHERE session_id=$3 AND kind='teardown')
	 FROM task t JOIN task_delivery_verification v ON v.task_id=t.id JOIN task_derived d ON d.task_id=t.id
	 JOIN task_view tv ON tv.task_id=t.id WHERE t.id=$1`, taskID, initial.ExecutionID, sid).
		Scan(&state, &next, &attempt, &attempts, &viewCount, &retained, &teardown); err != nil {
		t.Fatal(err)
	}
	if state != "in_progress" || next == initial.ExecutionID || attempt != 1 || attempts != 2 || viewCount != 2 || !retained || teardown {
		t.Fatalf("task=%s verification=%s attempt=%d task attempts=%d view=%d retained=%t teardown=%t", state, next, attempt, attempts, viewCount, retained, teardown)
	}
	var problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT problem FROM execution WHERE id=$1`, initial.ExecutionID).Scan(&problem); err != nil ||
		problem != "harness protocol failed: thread/resume rejected by Codex (RPC -32603): Internal error: rollout store busy" {
		t.Fatalf("rejected run problem = %q, %v: want the code and Codex's message", problem, err)
	}
	var fresh dispatchStartCommand
	write(func(q *Request) error {
		var err error
		fresh, err = start(q, next)
		return err
	})
	payload := agentView[contract.StartPayload](fresh.Payload)
	if got := deref(payload.Text); payload.NativeSessionId != nil ||
		!strings.Contains(got, "The merge request has merged.") ||
		!strings.Contains(got, "Current request:\nTask ") ||
		!strings.HasSuffix(got, ": Verify delivery\nTask UUID (taskId): "+taskID+"\n\n"+input) || strings.Count(got, input) != 1 {
		t.Fatalf("fresh start has native identity or lost the retained request: %q", got)
	}
}

func TestTerminalReceiptRejectsStaleLockScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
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
				INSERT INTO execution(id,kind,state,host_id,session_id) VALUES ('receipt-run','agent_run','running','windows','receipt-session')
				ON CONFLICT (id) DO UPDATE SET state='running',session_id='receipt-session',data='{}';
				INSERT INTO command(id,execution_id,host_id,kind,status) VALUES ('receipt-start','receipt-run','windows','start','started')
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
}

func TestAccountStatusReceiptRejectsStaleCommandMode(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,data)
		VALUES ('status-job','host_job','running','windows','{"actor":"program-worker"}');
		INSERT INTO command(id,execution_id,host_id,kind,status,payload)
		VALUES ('inspect','status-job','windows','account-inspect','started','{"payload":{"mode":"status"}}')`)
	b := contract.Receipt{HostId: "windows", ExecutionId: "status-job", CommandId: "inspect", Status: contract.ReceiptStatusFailed}
	q := &Request{app: e.app, host: &authHost{HostID: b.HostId}, r: httptest.NewRequest(http.MethodPost, contract.RouteReceipts.Path, nil).WithContext(e.ctx)}
	locks, err := hostReceiptLocks(q, &b)
	if err != nil || len(locks) != 1 || locks[0] != "execution:status-job" {
		t.Fatalf("status lock plan: %v, %v", locks, err)
	}
	lifecycleSQL(t, e, `UPDATE command SET payload='{"payload":{"mode":"limits"}}' WHERE id='inspect'`)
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
}
