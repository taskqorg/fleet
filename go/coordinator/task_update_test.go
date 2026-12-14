package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Callers need the project and writer preconditions, plus every supported priority, before sending an update.
func TestTaskUpdateDiscoveryPreconditions(t *testing.T) {
	for _, tool := range fleetOperations(&Person{Owner: true}) {
		if tool.Name != "task_update" {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Enum        []string `json:"enum"`
				Description string   `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		visual := schema.Properties["visualImpact"]
		if !strings.Contains(tool.Description, "Fleet tasks only") ||
			!strings.Contains(visual.Description, "Fleet tasks only") ||
			!strings.Contains(visual.Description, "at intake") ||
			!strings.Contains(visual.Description, "before the first implementation writer") ||
			!slices.Equal(visual.Enum, []string{"visual", "unknown", "minor-ui", "nonvisual"}) {
			t.Errorf("tool description %q, visualImpact schema %+v", tool.Description, visual)
		}
		priority := schema.Properties["priority"]
		if !slices.Equal(priority.Enum, []string{"urgent", "normal", "background", "p0", "p1", "p2"}) ||
			!strings.Contains(priority.Description, "p0 = urgent, p1 = normal, p2 = background") {
			t.Errorf("priority schema %+v", priority)
		}
		return
	}
	t.Fatal("task_update is missing from discovery")
}

// The published limits must match what task_update accepts, including multi-byte text.
func TestTaskUpdateTextLimits(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			MaxLength   int    `json:"maxLength"`
			Description string `json:"description"`
		}
	}
	for _, tool := range fleetOperations(&Person{Owner: true}) {
		if tool.Name == "task_update" {
			if !strings.Contains(tool.Description, "4,000 Unicode code points") {
				t.Errorf("missing task_update limit in description: %q", tool.Description)
			}
			for _, want := range []string{"must not be longer than the original task text", "object-valued or legacy array", "cannot be lowered"} {
				if !strings.Contains(tool.Description+string(tool.InputSchema), want) {
					t.Errorf("task_update discovery lacks %q", want)
				}
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			break
		}
	}

	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Task update limit fixture", "held": true}, headers, &task)
	atLimit := strings.Repeat("🧪", 4000)
	for _, field := range []string{"title", "expectedOutcome", "resultDestination"} {
		t.Run(field, func(t *testing.T) {
			if p := schema.Properties[field]; p.MaxLength != 4000 || p.Description == "" {
				t.Errorf("tool schema for %s: %+v", field, p)
			}
			path := "/api/ops/task_update"
			status, got := e.callJSON(t, "POST", path, doc{"taskId": task.Id, field: atLimit}, headers)
			if status != 200 || got[field] != atLimit {
				t.Fatalf("%s at 4000 code points: status %d, exact round trip %t", field, status, got[field] == atLimit)
			}
			status, got = e.callJSON(t, "POST", path, doc{"taskId": task.Id, field: atLimit + "🧪"}, headers)
			if status != 400 || got["message"] != field+" has 4001 Unicode code points (maximum 4000)" {
				t.Fatalf("%s at 4001 code points: status %d, message %q", field, status, got["message"])
			}
			status, got = e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": task.Id}, headers)
			if status != 200 || got[field] != atLimit || got["state"] != string(task.State) {
				t.Fatalf("%s read after refusal: status %d, stored value preserved %t, state %q", field, status, got[field] == atLimit, got["state"])
			}
		})
	}
}

// A stale confirmation must leave the task and work intact. A valid Stop
// cancels the task and keeps the owned run active until the host acknowledges.
func TestPausedRunStop(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "paused-run-stop-fixture"
	hostAuth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	owner := e.ownerHeaders()
	for _, tc := range []struct {
		kind   string
		status contract.ReceiptStatus
		want   string
	}{
		{kind: "agent_run", status: "stopped", want: "stopped"},
		{kind: "host_job", status: "stopped", want: "stopped"},
		{kind: "host_job", status: "completed", want: "ended"},
		{kind: "host_job", status: "failed", want: "ended"},
	} {
		t.Run(tc.kind+"/"+string(tc.status), func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "running")
			// A session-owned run belongs to the stop scope even without its own task ID.
			lifecycleSQL(t, e, "UPDATE execution SET task_id=NULL, host_id=$2 WHERE id=$1", run, host)

			var script string
			if tc.kind == "host_job" {
				script = newID()
				lifecycleSQL(t, e, "UPDATE execution SET kind='host_job', task_id=$2 WHERE id=$1", run, task)
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out)
			VALUES($1,$2,$3,$4,'script','started',true)`, script, run, session, host)
			}

			var detail contract.TaskDetail
			e.opInto(t, "task_update", doc{"taskId": task, "action": "pause"}, owner, &detail)
			if detail.State != "paused" || detail.PausedActiveRuns == nil || *detail.PausedActiveRuns != 1 {
				t.Fatalf("pause: state %s, active runs %v", detail.State, detail.PausedActiveRuns)
			}

			stop := func(count int) doc { return doc{"taskId": task, "action": "cancel", "expectedPausedRuns": count} }
			assertCommandsAndAudit := func(want int) {
				t.Helper()
				var commands, audits int
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM command WHERE execution_id=$1 AND kind='stop'),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='paused_run_stop'
			 AND value=jsonb_build_array($1::text) AND actor=$3)`, run, task, testOwnerEmail).Scan(&commands, &audits)
				if err != nil || commands != want || audits != want {
					t.Fatalf("stop commands=%d, actor-audited requests=%d, want %d: %v", commands, audits, want, err)
				}
			}

			if code, body := e.callJSON(t, "POST", "/api/ops/task_update", stop(2), owner); code != 409 {
				t.Fatalf("stale stop: HTTP %d %v", code, body)
			}
			detail = contract.TaskDetail{}
			e.opInto(t, "task_get", doc{"taskId": task}, owner, &detail)
			if detail.State != "paused" || detail.PausedActiveRuns == nil || *detail.PausedActiveRuns != 1 || detail.PausedRunStop != nil {
				t.Fatalf("stale stop changed the paused task: %+v", detail)
			}
			assertCommandsAndAudit(0)

			detail = contract.TaskDetail{}
			e.opInto(t, "task_update", stop(1), owner, &detail)
			if status := detail.PausedRunStop; detail.State != "cancelled" || status == nil || status.Outcome != "pending" || status.ActiveRuns != 1 {
				t.Fatalf("confirmed request: task=%s stop=%+v", detail.State, status)
			}
			if code, body := e.callJSON(t, "POST", "/api/ops/task_update", stop(1), owner); code != 409 {
				t.Fatalf("repeated stop: HTTP %d %v", code, body)
			}
			assertCommandsAndAudit(1)

			var command string
			var fenced bool
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.id, (e.data->>'taskStopRequested')::boolean
		FROM command c JOIN execution e ON e.id=c.execution_id WHERE c.execution_id=$1 AND c.kind='stop'`, run).Scan(&command, &fenced)
			if err != nil || !fenced {
				t.Fatalf("expected the existing task-stop fence: %v", err)
			}
			// A lost observation can end the stored execution without proving that
			// the active process stopped. The actual late receipt supplies that proof.
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				_, err := executionAbandon(q, run, "invented host observation lost")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			detail = contract.TaskDetail{}
			e.opInto(t, "task_get", doc{"taskId": task}, owner, &detail)
			if status := detail.PausedRunStop; detail.State != "cancelled" || status == nil || status.Outcome != "unconfirmed" || status.ActiveRuns != 1 {
				t.Fatalf("lost host observation: task=%s stop=%+v", detail.State, status)
			}
			if script != "" {
				command = script
			}
			receipt := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: tc.status, Artifacts: []string{}}
			if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, hostAuth); code != 200 {
				t.Fatalf("stop receipt: HTTP %d %v", code, body)
			}
			detail = contract.TaskDetail{}
			e.opInto(t, "task_get", doc{"taskId": task}, owner, &detail)
			if status := detail.PausedRunStop; detail.State != "cancelled" || status == nil || status.Outcome != tc.want || status.ActiveRuns != 0 {
				t.Fatalf("after receipt: task=%s stop=%+v", detail.State, status)
			}
			assertCommandsAndAudit(1)
			var receiptCommand, receiptStatus, state string
			err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->'taskStopReceipt'->>'commandId',
				data->'taskStopReceipt'->>'status', state FROM execution WHERE id=$1`, run).Scan(&receiptCommand, &receiptStatus, &state)
			if err != nil || receiptCommand != command || receiptStatus != string(tc.status) || state != string(db.ExecutionStateFailed) {
				t.Fatalf("late evidence changed execution custody: receipt=%q status=%q state=%q err=%v", receiptCommand, receiptStatus, state, err)
			}
		})
	}
}
