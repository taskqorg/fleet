package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func runWorkSample(phase, head, digest string) *contract.WorktreeObservation {
	return &contract.WorktreeObservation{Phase: phase, State: "observed", Head: &head, WorktreeDigest: &digest, ChangedFiles: new(int64)}
}

// Retained production runs predate worktree sampling. Reconstruct the supplied
// unchanged Windows state and use the recorded Fleet errors and ordinary exits.
func TestRunWorkDecemberReplay(t *testing.T) {
	rules := shippedGapRules(t)
	const read = "Fleet read could not complete. Retry the read."
	const delegation = "Coordinator rejected delegation: Director fleet-machine-tight is not a person of this project."
	for _, tc := range []struct {
		name, tool, output string
		repeats            int
		wantGap            bool
	}{
		{"T-FLT-764", "commandExecution", "FAIL tests/ui/example.test.ts\nAssertionError", 17, false},
		{"Windows Codex at 10:46:16, 3 calls", "execution_status", read, 3, true},
		{"Windows Codex at 10:46:16, 6 calls", "task_get", read, 5, true},
		{"Windows Codex at 10:50:42", "execution_status", read, 7, true},
		{"Windows Codex at 10:50:47", "execution_status", read, 6, true},
		{"C-FLT-1465 at 02:17:45, failed", "session_view", read, 2, true},
		{"C-FLT-592 at 02:17:43, failed", "session_view", read, 3, true},
		{"Codex, repeated director rejection", "session_start", delegation, 2, true},
		{"P-1920 closed problem_update race", "problem_update", `{"error":"Coordinator rejected delegation","message":"The problem is closed","statusCode":409}`, 2, false},
		{"problem_update owner refusal", "problem_update", `{"error":"Coordinator rejected delegation","message":"Only the problem's owner bot or the owner acts on it","statusCode":403}`, 2, true},
		{"problem_update unrelated 409", "problem_update", `{"error":"Coordinator rejected delegation","message":"Resolve the task blocker. Fleet clears the stall when it observes recovery.","statusCode":409}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, _, ok := rules.classify(gapFailure{Source: "agent", Tool: tc.tool, Text: tc.output})
			if got := ok && liveGapClass(class) && liveGapRepeated(tc.repeats); got != tc.wantGap {
				t.Fatalf("gap %q repeated %d times: alert=%v", class, tc.repeats, got)
			}
		})
	}
	for _, name := range []string{"T-FLT-750", "T-FLT-754"} {
		t.Run(name, func(t *testing.T) {
			var h runHealth
			head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
			h.observe(runWorkSample("start", head, digest), 1000)
			h.CommitClaim = true
			if got := h.observe(runWorkSample("turn", head, digest), 2000); got != "commit" {
				t.Fatalf("no commit mismatch: %q", got)
			}
			h.observe(runWorkSample("exit", head, digest), 3000)
			if !h.emptyExit() {
				t.Fatal("unchanged worktree yielded a deliverable")
			}
		})
	}
}

func TestRunWorkHostReceipt(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	host := "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for _, tc := range []struct{ name, expected string }{
		{"empty", "failed"}, {"review-paper-only", "failed"}, {"open-question", "succeeded"}, {"answered-question", "failed"},
		{"diagnostic-result", "succeeded"}, {"diagnostic-review-result", "succeeded"}, {"diagnostic-edit-only", "failed"}, {"host-edit", "succeeded"}, {"host-commit", "succeeded"},
		{"host-unavailable", "failed"}, {"legacy-host", "succeeded"},
		{"open-handoff", "succeeded"}, {"finished-handoff", "failed"},
		{"session-delivered", "succeeded"}, {"other-session-delivered", "failed"}, {"session-rework", "failed"},
		{"session-failed-report", "failed"}, {"session-rejected", "failed"}, {"handoff-chain", "failed"},
		{"earlier-helper-open", "succeeded"}, {"earlier-helper-new-helper", "failed"},
		{"earlier-helper-owner-message", "failed"}, {"earlier-helper-defect", "failed"},
		{"session-delivered-pr-task", "failed"}, {"session-delivered-artifact-rules", "succeeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "running")
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,harness='codex' WHERE id=$1`, run, host)
			command := "start-" + run
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status)
				VALUES($1,$2,$3,'start','started')`, command, run, host)
			event := func(seq int64, kind string, data any) {
				t.Helper()
				b := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
					Id: fmt.Sprint(seq), Seq: seq, Type: kind, Timestamp: 1000 + seq, Data: jsonBytes(data),
				}}}
				if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, b, headers); code != 200 {
					t.Fatalf("event %s: %d %v", kind, code, body)
				}
			}
			var exit *contract.WorktreeObservation
			if tc.name != "legacy-host" {
				event(1, "worktree.observation", runWorkSample("start", head, digest))
				exit = runWorkSample("exit", head, digest)
			}
			switch tc.name {
			case "empty":
				failed := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__execution_status","state":"failed","output":"Fleet read could not complete. Retry the read."}]}}`)
				event(2, "item.completed", failed)
				event(2, "item.completed", failed)
				var count int
				readProblems := func(class string) int {
					t.Helper()
					err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "gap:run:"+run+":"+class).Scan(&count)
					if err != nil {
						t.Fatal(err)
					}
					return count
				}
				readDefectProblems := func(cause string) int {
					t.Helper()
					err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&count)
					if err != nil {
						t.Fatal(err)
					}
					return count
				}
				if readDefectProblems("gap:fleet-read:execution_status") != 0 {
					t.Fatal("transport retry opened a fleet-read Problem")
				}
				event(3, "item.completed", failed)
				event(3, "item.completed", failed)
				if readDefectProblems("gap:fleet-read:execution_status") != 1 {
					t.Fatal("distinct calls did not open exactly one per-tool gap:fleet-read Problem")
				}
				var fleetReadData []byte
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM problem WHERE cause='gap:fleet-read:execution_status' AND state='open'`).Scan(&fleetReadData); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(fleetReadData), run) {
					t.Fatalf("execution id missing from gap:fleet-read data: %s", string(fleetReadData))
				}
				closedUpdate := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__problem_update","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"The problem is closed\",\"statusCode\":409}"}]}}]}}`)
				event(4, "item.completed", closedUpdate)
				event(5, "item.completed", closedUpdate)
				closedLookup := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__agent_tool_result","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"The problem is closed\",\"statusCode\":409,\"tool\":\"problem_update\"}"}]}}]}}`)
				event(6, "item.completed", closedLookup)
				event(7, "item.completed", closedLookup)
				if readProblems("fleet-refused:problem_update") != 0 || readProblems("fleet-refused:agent_tool_result") != 0 {
					t.Fatal("closed problem_update conflict opened a run Problem")
				}
				forbiddenUpdate := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__problem_update","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"Only the problem's owner bot or the owner acts on it\",\"statusCode\":403}"}]}}]}}`)
				event(8, "item.completed", forbiddenUpdate)
				event(9, "item.completed", forbiddenUpdate)
				if readProblems("fleet-refused:problem_update") != 1 {
					t.Fatal("repeated owner refusal on problem_update did not open a run Problem")
				}
				event(10, "item.completed", json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"fileChange","state":"completed"}]}}`))
				event(11, "worktree.observation", runWorkSample("turn", head, digest))
				if readProblems("unobserved-edit") != 1 {
					t.Fatal("claimed edit without a host effect did not open a Problem")
				}
			case "open-question", "answered-question":
				state := "open"
				if tc.name == "answered-question" {
					state = "answered"
				}
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,session_id,text,asked_by,state)
					VALUES($1,'agent_question',$2,$3,$4,'Continue?','agent',$5)`, newID(), task, run, session, state)
			case "diagnostic-result", "diagnostic-review-result", "review-paper-only":
				name := "diagnosis.md"
				if tc.name != "diagnostic-result" {
					name = "code-review-T-FLT-754.md"
				}
				if tc.name == "diagnostic-review-result" {
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"resultOnly":true}' WHERE id=$1`, task)
				}
				lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,content_hash,media_type,size)
					VALUES($1,$2,$3,$5,'prod','stored','original',$4,'text/markdown',1)`, newID(), run, task, digest, name)
			case "diagnostic-edit-only":
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"resultOnly":true}' WHERE id=$1`, task)
				fallthrough
			case "host-edit":
				exit.WorktreeDigest = new(strings.Repeat("c", 64))
				exit.ChangedFiles = new(int64(1))
			case "host-commit":
				exit.Head = new(strings.Repeat("d", 40))
			case "host-unavailable":
				exit.State = "unavailable"
			case "open-handoff", "finished-handoff", "handoff-chain":
				// The worker started a helper conversation and ended its turn waiting for it.
				state := "running"
				if tc.name == "finished-handoff" {
					state = "succeeded"
				}
				if tc.name == "handoff-chain" {
					// The previous turn of this conversation already passed on its own helper.
					previous := newID()
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
						VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
						'{"runHealth":{"handoff":true}}')`, previous, task, session, testOwnerEmail)
					lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				}
				helper := newID()
				lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, run)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at)
					VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,now())`, newID(), state, helper, testOwnerEmail)
			case "earlier-helper-open", "earlier-helper-new-helper", "earlier-helper-owner-message", "earlier-helper-defect":
				// The worker passed on its helper conversation; this child-result wake
				// acknowledges another helper while that one still works.
				worker := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
					'{"runHealth":{"handoff":true}}')`, worker, task, session, testOwnerEmail)
				lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				if tc.name != "earlier-helper-owner-message" {
					// An owner's message answered with no change carries no automation source.
					lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"automationSource":"builtin:child-result"}' WHERE id=$1`, run)
				}
				starters := []string{worker}
				if tc.name == "earlier-helper-new-helper" {
					starters = append(starters, run) // this wake starts yet another helper
				}
				helperState, helperWait, helperData := "running", "", `{}`
				if tc.name == "earlier-helper-defect" {
					// The other helper cannot place until someone repairs its host.
					helperState, helperWait, helperData = "preparing", "placement", `{"placementDefect":true}`
				}
				for _, by := range starters {
					helper := newID()
					lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, by)
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at,wait_reason,data)
						VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,now(),nullif($5,''),$6::jsonb)`,
						newID(), helperState, helper, testOwnerEmail, helperWait, helperData)
				}
			case "session-delivered", "other-session-delivered", "session-rework", "session-failed-report", "session-rejected",
				"session-delivered-pr-task", "session-delivered-artifact-rules":
				switch tc.name {
				case "session-delivered-pr-task":
					lifecycleSQL(t, e, `UPDATE task SET result_destination='The reviewed pull request' WHERE id=$1`, task)
				case "session-delivered-artifact-rules":
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"artifacts":["walkthrough*.md"]}' WHERE id=$1`, task)
				}
				// An earlier run stored the result; this follow-up turn only acknowledged.
				where, outcome := session, "succeeded"
				if tc.name == "other-session-delivered" {
					where = newID()
					lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", where, task, testOwnerEmail)
				}
				if tc.name == "session-failed-report" {
					outcome = "failed"
				}
				earlier := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
					jsonb_build_object('report',jsonb_build_object('outcome',$5::text)))`, earlier, task, where, testOwnerEmail, outcome)
				lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				if tc.name != "session-rework" {
					// A wake turn; an owner's rework message carries no automation source.
					lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"automationSource":"builtin:wake"}' WHERE id=$1`, run)
				}
				lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,content_hash,media_type,size)
					VALUES($1,$2,$3,'walkthrough.md','prod','stored','original',$4,'text/markdown',1)`, newID(), earlier, task, digest)
				if tc.name == "session-rejected" {
					lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,text,asked_by,state,answer)
						VALUES($1,'acceptance',$2,$3,'Accept?','fleet','answered','rejected')`, newID(), task, earlier)
				}
			}
			b := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{},
				ProcessClosed: &contract.HostEvent{Id: command + "-12", Seq: 12, Type: "process.closed", Timestamp: 1012,
					Data: jsonBytes(contract.ProcessClosed{ExitCode: new(int64), StdoutClosed: true, WorktreeObservation: exit})}}
			if status, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers); status != 200 {
				t.Fatalf("finish: %d %v", status, body)
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", run).Scan(&state); err != nil || state != tc.expected {
				t.Fatalf("state = %q, want %q (%v)", state, tc.expected, err)
			}
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
			if tc.name != "legacy-host" && (detail.RunWork == nil || !isTrue(detail.RunWork.Ended)) {
				t.Fatalf("task detail lost worktree evidence: %+v", detail.RunWork)
			}
			var page contract.TaskPageReply
			e.opInto(t, "task_page", doc{"limit": 100}, e.ownerHeaders(), &page)
			found := false
			for _, row := range page.Tasks {
				if row.Id == task {
					found = true
					if !same(row.RunWork, detail.RunWork) {
						t.Fatalf("Live and task detail disagree: %+v and %+v", row.RunWork, detail.RunWork)
					}
				}
			}
			if !found {
				t.Fatal("task did not appear in task_page")
			}
			if state == "failed" && tc.name != "host-unavailable" {
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					signals, err := q.db().TaskStallSignals(q.ctx(), db.TaskStallSignalsParams{TaskID: &task, NowAt: tsOf(new(time.Now()))})
					if err == nil && (len(signals) != 1 || signals[0].Blocker != nothingDelivered || signals[0].Reason != "Nothing delivered") {
						return fmt.Errorf("wrong work-stall signal: %+v", signals)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// T-CBZ-150 (J1): the worker hands the walkthroughs to helper conversations
// and ends its turn, a wake turn stores the required report, and two more wake
// turns only acknowledge the helpers' results. The task offers the stored
// report for acceptance instead of waiting for recovery.
func TestRunWorkAcknowledgeTurnsKeepDeliveredResult(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	host := "pds18-native"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	task, session, worker := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, worker, "running")
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"visualImpact":"nonvisual"}',
		result_destination='Fleet artifact attached to this task (report-only; no merge request).' WHERE id=$1`, task)
	finish := func(run string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,harness='antigravity',data=data||'{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, host)
		command := "start-" + run
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status) VALUES($1,$2,$3,'start','started')`, command, run, host)
		start := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
			Id: run + "-1", Seq: 1, Type: "worktree.observation", Timestamp: 1001, Data: jsonBytes(runWorkSample("start", head, digest)),
		}}}
		if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, start, headers); code != 200 {
			t.Fatalf("start sample: %d %v", code, body)
		}
		b := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{},
			ProcessClosed: &contract.HostEvent{Id: command + "-2", Seq: 2, Type: "process.closed", Timestamp: 1002,
				Data: jsonBytes(contract.ProcessClosed{ExitCode: new(int64), StdoutClosed: true, WorktreeObservation: runWorkSample("exit", head, digest)})}}
		if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers); code != 200 {
			t.Fatalf("finish %s: %d %v", run, code, body)
		}
	}
	state := func(run string) string {
		t.Helper()
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	turn := func() string {
		t.Helper()
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,data)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now(),'{"automationSource":"builtin:wake"}')`, run, task, session, testOwnerEmail)
		return run
	}

	var helpers []string
	for range 2 {
		helper, helperRun := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, worker)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,parent_execution_id,directed_by,started_at)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now())`, helperRun, helper, worker, testOwnerEmail)
		helpers = append(helpers, helperRun)
	}
	finish(worker)
	if got := state(worker); got != "succeeded" {
		t.Fatalf("worker waiting on its helpers = %q, want succeeded", got)
	}
	// The open handoff is pending work: no acceptance while the helpers run.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	var early int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND kind='acceptance'`, task).Scan(&early); err != nil || early != 0 {
		t.Fatalf("acceptance offered while helpers run: %d, %v", early, err)
	}
	for _, helper := range helpers {
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1`, helper)
	}
	report := turn()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size)
		VALUES($1,$2,$3,'J1 signed-in walkthrough on next.md','prod','stored','original',true,$4,'text/markdown',1)`, newID(), report, task, digest)
	finish(report)
	acknowledged := []string{turn()}
	finish(acknowledged[0])
	acknowledged = append(acknowledged, turn())
	finish(acknowledged[1])
	for _, run := range append([]string{report}, acknowledged...) {
		if got := state(run); got != "succeeded" {
			t.Fatalf("turn %s = %q, want succeeded", run, got)
		}
	}

	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	var waitReason *string
	var offered string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.wait_reason, coalesce((SELECT q.execution_id FROM question q
		WHERE q.task_id=t.id AND q.kind='acceptance' AND q.state='open' LIMIT 1),'') FROM task t WHERE t.id=$1`, task).Scan(&waitReason, &offered); err != nil {
		t.Fatal(err)
	}
	if offered != report || deref(waitReason) == awaitingRecovery {
		t.Fatalf("acceptance offers %q (want the report run %q), wait reason %q", offered, report, deref(waitReason))
	}
}

// The acknowledged result stands only while nothing contradicts it: not after a
// rejection, a failed report, an owner's rework turn or a task that delivers
// through a branch or PR. Artifact rules on the task do not block it.
func TestSessionDeliveredResultSelection(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name     string
		selected bool
	}{
		{"acknowledged", true}, {"artifact-rules", true}, {"rejected", false},
		{"failed-report", false}, {"rework-turn", false}, {"pr-task-later-commit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, report := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, report, "succeeded")
			requirements, destination, outcome := `{"visualImpact":"nonvisual"}`, "Fleet artifact attached to this task.", "succeeded"
			switch tc.name {
			case "artifact-rules":
				requirements = `{"visualImpact":"nonvisual","artifacts":["walkthrough-*.md"]}`
			case "pr-task-later-commit":
				destination = "The reviewed pull request"
			case "failed-report":
				outcome = "failed"
			}
			lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2,result_destination=$3 WHERE id=$1`, task, requirements, destination)
			lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome',$2::text)) WHERE id=$1`, report, outcome)
			lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size)
				VALUES($1,$2,$3,'walkthrough-j1.md','prod','stored','original',true,$4,'text/markdown',1)`, newID(), report, task, strings.Repeat("b", 64))
			if tc.name == "rejected" {
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,text,asked_by,state,answer)
					VALUES($1,'acceptance',$2,$3,'Accept?','fleet','answered','rejected')`, newID(), task, report)
			}
			source, health := `"builtin:wake"`, `{}`
			if tc.name == "rework-turn" {
				source = `null`
			}
			if tc.name == "pr-task-later-commit" {
				health = `{"work":{"state":"observed","lastChange":"commit"}}`
			}
			follow := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now(),jsonb_build_object('report','{"outcome":"succeeded"}'::jsonb,
				'automationSource',$5::jsonb,'runHealth',$6::jsonb))`, follow, task, session, testOwnerEmail, source, health)
			var got taskAcceptanceResult
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				got, _ = acceptanceResult(q, task, false, false, true)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if (got.id == report) != tc.selected {
				t.Fatalf("selected %q; want the report run selected=%v", got.id, tc.selected)
			}
		})
	}
}

// A helper conversation a task run started holds back the task's offer while
// it is preparing, running or waiting, however long a passing placement wait
// lasts. Only a run held by a defect-class placement cause releases it.
func TestHelperConversationPendingWork(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, state, wait string
		defect            bool
		pending           bool
	}{
		{"running", "running", "", false, true}, {"waiting", "waiting", "", false, true},
		{"preparing-passing-wait", "preparing", "placement", false, true},
		{"preparing-defect-wait", "preparing", "placement", true, false},
		{"finished", "succeeded", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			helper := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, run)
			data := `{}`
			if tc.defect {
				data = `{"placementDefect":true}`
			}
			// A passing wait can last for hours: the run was created long ago.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,wait_reason,data,started_at)
				VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,nullif($5,''),$6::jsonb,now()-interval '3 hours')`,
				newID(), tc.state, helper, testOwnerEmail, tc.wait, data)
			var pending bool
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				pending, err = q.db().TaskHasPendingWork(q.ctx(), &task)
				return err
			}); err != nil || pending != tc.pending {
				t.Fatalf("pending = %v, want %v (%v)", pending, tc.pending, err)
			}
		})
	}
}

// Only a defect-class placement cause marks a wait as needing a fix: every
// registered code, by its class.
func TestPlacementDefectWait(t *testing.T) {
	defects := 0
	for _, def := range refusalRegistryList {
		want := def.Class == ClassDefect
		if want {
			defects++
		}
		if got := placementDefectCode(def.Code); got != want {
			t.Errorf("placementDefectCode(%s) = %v, want %v (class %s)", def.Code, got, want, def.Class)
		}
	}
	if defects == 0 {
		t.Fatal("no defect-class refusal codes registered")
	}
}

// The defect rule reads the same routes as the stall: no route at all needs a
// fix, and a held continuation home is the only route that counts. The held
// case is tested here, not through dispatchRun: the fixture has no executor
// that keeps a conversation home across turns, so dispatchChoice never holds one.
func TestPlacementDefectWaitRoutes(t *testing.T) {
	defect := func(host string) *candidate {
		return &candidate{Host: host, Cause: "host:" + host + ":start-access", Skipped: host + " lacks start-access-v1"}
	}
	offline := &candidate{Host: "other", Cause: "host:other:offline", Skipped: "other is offline"}
	if !placementDefectWait(nil) {
		t.Error("no candidate is not a defect wait")
	}
	home := defect("home")
	home.isHome = true
	cs := []*candidate{offline, home}
	_, _, held := dispatchChoice(cs)
	if held != home {
		t.Fatalf("dispatchChoice held %v, want the home", held)
	}
	if !placementDefectWait(stallCandidates(cs, held)) {
		t.Error("a held home refused for a defect is not a defect wait")
	}
	if placementDefectWait(stallCandidates(cs, nil)) {
		t.Error("an offline route counts as a defect wait")
	}
}

func TestRunWorkFileChangeClaims(t *testing.T) {
	const (
		execID  = "dde5070a-3130-424e-a837-d36e181e71be"
		otherID = "11111111-2222-3333-4444-555555555555"
		sessID  = "1e48607b-7200-4224-a0b1-e340ac4cf04e"
		root    = "/home/fleet-agent/data/executor-pds18"
	)
	worktree := root + "/sessions/" + sessID + "/worktree"
	runTmp := root + "/run-tmp/" + execID
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)

	keyedData := jsonBytes(doc{"dispatch": doc{"workspaceKey": "worker-1"}})
	keyedWorktree := root + "/sessions/" + sessID + "/workspaces/" + contract.WorkspaceDirectory("worker-1") + "/worktree"

	mkEvent := func(input any) rawObject {
		return rawObject{
			"fleetNormalized": jsonBytes(doc{
				"blocks": []doc{{
					"kind":  "tool",
					"name":  "fileChange",
					"state": "completed",
					"input": input,
				}},
			}),
		}
	}

	for _, tc := range []struct {
		name     string
		project  string
		execID   string
		data     []byte
		input    any
		wantEdit bool
	}{
		{
			name:     "P-2076 run-tmp diagnosis (cs)",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": runTmp + "/cbz159.iUGAnv/T-CBZ-159-diagnosis.md", "kind": doc{"type": "add"}}},
			wantEdit: false,
		},
		{
			name:     "T-FLT-838 fleet .egm working paper",
			project:  "fleet",
			execID:   execID,
			input:    []doc{{"path": worktree + "/.egm/host-body-check.mjs", "kind": doc{"type": "update", "move_path": nil}}},
			wantEdit: false,
		},
		{
			name:     "T-FLT-838 fleet keyed workspace .egm",
			project:  "fleet",
			execID:   execID,
			data:     keyedData,
			input:    []doc{{"path": keyedWorktree + "/.egm/notes.md", "kind": doc{"type": "add"}}},
			wantEdit: false,
		},
		{
			name:     "non-fleet .egm path",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": worktree + "/.egm/notes.md", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
		{
			name:     "worktree source edit",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": worktree + "/app/entry.server.tsx", "kind": doc{"type": "update", "move_path": nil}}},
			wantEdit: true,
		},
		{
			name:     "other execution run-tmp",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": root + "/run-tmp/" + otherID + "/diag.md", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
		{
			name:     "relative run-tmp path",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": "run-tmp/" + execID + "/diag.md", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
		{
			name:     "worktree subdir named run-tmp",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": worktree + "/run-tmp/" + execID + "/diag.md", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
		{
			name:     "run-tmp path traversal into worktree",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": runTmp + "/../../sessions/" + sessID + "/worktree/app/entry.server.tsx", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
		{
			name:     "move from run-tmp into worktree",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": runTmp + "/diag.md", "kind": doc{"type": "update", "move_path": worktree + "/app/diag.md"}}},
			wantEdit: true,
		},
		{
			name:     "move from worktree into run-tmp",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": worktree + "/app/diag.md", "kind": doc{"type": "update", "move_path": runTmp + "/diag.md"}}},
			wantEdit: true,
		},
		{
			name:     "move within run-tmp",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": runTmp + "/a.md", "kind": doc{"type": "update", "move_path": runTmp + "/b.md"}}},
			wantEdit: false,
		},
		{
			name:    "mixed run-tmp and worktree edit",
			project: "cs",
			execID:  execID,
			input: []doc{
				{"path": runTmp + "/diag.md", "kind": doc{"type": "add"}},
				{"path": worktree + "/app/entry.server.tsx", "kind": doc{"type": "update", "move_path": nil}},
			},
			wantEdit: true,
		},
		{
			name:     "empty fileChange input",
			project:  "cs",
			execID:   execID,
			input:    nil,
			wantEdit: true,
		},
		{
			name:     "unknown kind type in run-tmp",
			project:  "cs",
			execID:   execID,
			input:    []doc{{"path": runTmp + "/diag.md", "kind": doc{"type": "rename"}}},
			wantEdit: true,
		},
		{
			name:     "empty execution ID with run-tmp path",
			project:  "cs",
			execID:   "",
			input:    []doc{{"path": runTmp + "/diag.md", "kind": doc{"type": "add"}}},
			wantEdit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proj, sess := tc.project, sessID
			exec := db.Execution{ID: tc.execID, ProjectID: &proj, SessionID: &sess, Data: tc.data}
			edit, commit := workClaims(exec, mkEvent(tc.input))
			if commit {
				t.Fatal("unexpected commit claim")
			}
			if edit != tc.wantEdit {
				t.Fatalf("workClaims edit = %v, want %v", edit, tc.wantEdit)
			}
			var h runHealth
			h.observe(runWorkSample("start", head, digest), 1000)
			h.EditClaim = edit
			gotMissing := h.observe(runWorkSample("turn", head, digest), 2000)
			wantMissing := ""
			if tc.wantEdit {
				wantMissing = "edit"
			}
			if gotMissing != wantMissing {
				t.Fatalf("observe missing = %q, want %q", gotMissing, wantMissing)
			}
		})
	}
}

// Reproduces P-2076 (T-CBZ-159): a blocked diagnostic run writes its report under
// run-tmp/<execution>, retains a required original, and reports outcome=failed.
// Verifies no unobserved-edit Problem is opened, real source-edit claims and
// missing-artifact exits still alert, and diagnostic work existence stays
// separate from task acceptance.
func TestRunWorkBlockedDiagnosticReplay(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	host := "pds18-native"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)

	for _, tc := range []struct {
		name           string
		editInWorktree bool
		storeArtifact  bool
		wantProblems   int
		wantState      string
	}{
		{"blocked-diagnostic-retained", false, true, 0, "succeeded"},
		{"run-tmp-only-no-artifact", false, false, 0, "failed"},
		{"claimed-source-edit-unchanged", true, true, 1, "succeeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "running")
			lifecycleSQL(t, e, `UPDATE task SET project_id='cs',completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task)
			lifecycleSQL(t, e, `UPDATE session SET project_id='cs' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='cs',host_id=$2,harness='codex',
				data=data||'{"report":{"outcome":"failed","summary":"Historical correlation unavailable"}}' WHERE id=$1`, run, host)
			command := "start-" + run
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status)
				VALUES($1,$2,$3,'start','started')`, command, run, host)
			event := func(seq int64, kind string, data any) {
				t.Helper()
				b := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
					Id: fmt.Sprint(seq), Seq: seq, Type: kind, Timestamp: 1000 + seq, Data: jsonBytes(data),
				}}}
				if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, b, headers); code != 200 {
					t.Fatalf("event %s: %d %v", kind, code, body)
				}
			}

			event(1, "worktree.observation", runWorkSample("start", head, digest))
			targetPath := "/home/fleet-agent/data/executor-pds18/run-tmp/" + run + "/cbz159.iUGAnv/T-CBZ-159-diagnosis.md"
			if tc.editInWorktree {
				targetPath = "/home/fleet-agent/data/executor-pds18/sessions/" + session + "/worktree/app/entry.server.tsx"
			}
			event(2, "item.completed", doc{
				"fleetNormalized": doc{
					"blocks": []doc{{
						"kind":  "tool",
						"name":  "fileChange",
						"state": "completed",
						"input": []doc{{"path": targetPath, "kind": doc{"type": "add"}}},
					}},
				},
			})
			event(3, "worktree.observation", runWorkSample("turn", head, digest))

			var problems int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
				"gap:run:"+run+":unobserved-edit").Scan(&problems); err != nil {
				t.Fatal(err)
			}
			if problems != tc.wantProblems {
				t.Fatalf("unobserved-edit problems = %d, want %d", problems, tc.wantProblems)
			}

			if tc.storeArtifact {
				lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size)
					VALUES($1,'cs',$2,$3,'T-CBZ-159 P-2068 and P-2070 incident diagnosis','prod','stored','original',true,$4,'text/markdown',6893)`,
					newID(), run, task, digest)
			}

			b := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{},
				ProcessClosed: &contract.HostEvent{Id: command + "-4", Seq: 4, Type: "process.closed", Timestamp: 1004,
					Data: jsonBytes(contract.ProcessClosed{ExitCode: new(int64), StdoutClosed: true, WorktreeObservation: runWorkSample("exit", head, digest)})}}
			if status, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers); status != 200 {
				t.Fatalf("finish: %d %v", status, body)
			}

			var state, reportOutcome string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(data->'report'->>'outcome','') FROM execution WHERE id=$1`, run).Scan(&state, &reportOutcome); err != nil {
				t.Fatal(err)
			}
			if state != tc.wantState {
				t.Fatalf("state = %q, want %q", state, tc.wantState)
			}
			if reportOutcome != "failed" {
				t.Fatalf("report.outcome = %q, want failed", reportOutcome)
			}

			// Failed/blocked diagnostic work is never selected for task acceptance.
			var accepted taskAcceptanceResult
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				accepted, _ = acceptanceResult(q, task, false, false, true)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if accepted.id != "" {
				t.Fatalf("blocked diagnostic run unexpectedly selected for acceptance: %q", accepted.id)
			}
		})
	}
}
