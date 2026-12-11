package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"fleet/contract"
)

func TestLateStartReceiptCanCorrectAbandonment(t *testing.T) {
	for _, tc := range []struct {
		command agentCommand
		status  string
		want    bool
	}{
		{agentCommand{Kind: "start", Status: "started"}, "completed", true},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned", HandedOut: ptr(true)}, "failed", true},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned"}, "completed", false},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "expired", HandedOut: ptr(true)}, "completed", false},
		{agentCommand{Kind: "start", Status: "completed", HandedOut: ptr(true)}, "failed", false},
		{agentCommand{Kind: "start", Status: "completed"}, "completed", true},
		{agentCommand{Kind: "start", Status: "unknown"}, "accepted", false},
		{agentCommand{Kind: "stop", Status: "started"}, "stopped", false},
		{agentCommand{Kind: "teardown", Status: "started"}, "completed", false},
	} {
		if got := lateStartReceiptCandidate(tc.command, tc.status); got != tc.want {
			t.Errorf("command %+v, status %q: got %t, want %t", tc.command, tc.status, got, tc.want)
		}
	}
}

func TestLateStartReceiptRestoresRunAndRespectsTaskCustody(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	for _, tc := range []struct {
		name, taskState, continuation, wantContinuation, wantRun, lateReport string
		settledArtifact                                                      string
		receipt                                                              contract.ReceiptStatus
		retired, replayRecorded, processClose, missingArtifact, offer        bool
	}{
		{name: "idle task gets normal offer", receipt: "completed", wantRun: "succeeded", processClose: true, offer: true},
		{name: "queued recovery is superseded before a late report", receipt: "completed", continuation: "queued",
			wantContinuation: "cancelled", wantRun: "succeeded", lateReport: "report after superseding recovery", offer: true},
		{name: "handoff without start acknowledgement", receipt: "completed", continuation: "handed out", wantContinuation: "preparing", wantRun: "succeeded"},
		{name: "running recovery keeps custody", receipt: "completed", continuation: "running", wantContinuation: "running", wantRun: "succeeded", lateReport: "reported after the continuation started"},
		{name: "completed task stays completed", taskState: "completed", receipt: "completed", wantRun: "succeeded"},
		{name: "duty failure stays failed", taskState: "failed", receipt: "completed", wantRun: "succeeded"},
		{name: "cancelled task stays cancelled", taskState: "cancelled", receipt: "completed", wantRun: "succeeded"},
		{name: "already recorded terminal receipt can be replayed", receipt: "completed", wantRun: "succeeded", replayRecorded: true, offer: true},
		{name: "retired start confirms failure", receipt: "failed", wantRun: "failed", retired: true},
		{name: "retired start confirms cancellation", receipt: "stopped", wantRun: "cancelled", retired: true},
		{name: "required artifact gate still applies", receipt: "completed", missingArtifact: true, wantRun: "waiting"},
		{name: "historical artifact wait does not hold the session", receipt: "completed", missingArtifact: true,
			continuation: "running", wantContinuation: "running", wantRun: "waiting"},
		{name: "historical artifact succeeds after handoff reassignment", receipt: "completed", missingArtifact: true,
			continuation: "running", wantContinuation: "running", wantRun: "succeeded", settledArtifact: "stored"},
		{name: "historical artifact fails after handoff reassignment", receipt: "completed", missingArtifact: true,
			continuation: "running", wantContinuation: "running", wantRun: "failed", settledArtifact: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run, start := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"acceptance":"human"}' WHERE id=$1`, task)
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,
				data=jsonb_build_object('startedAt',(extract(epoch FROM started_at)*1000)::bigint) WHERE id=$1`, run, host)
			if tc.lateReport == "" {
				lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('report',
					jsonb_build_object('outcome','succeeded','summary','retained worker report','at',1)) WHERE id=$1`, run)
			}
			status := "started"
			if tc.retired {
				status = "unknown"
			}
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out)
				VALUES($1,$2,$3,$4,'start',$5::command_status,true)`, start, run, sid, host, status)
			lossReason := "fixture host offline"
			if tc.processClose {
				lossReason = "reconciled (process_closed_no_receipt): " + lossReason
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, func(q *Request) error {
				_, err := executionAbandon(q, run, lossReason)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			problem := assertTaskRecoveryProblem(t, e, task, "abandoned", "outcome is unknown")
			if tc.replayRecorded {
				lifecycleSQL(t, e, `UPDATE command SET status='completed' WHERE id=$1`, start)
			}
			decision := newID()
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text)
				VALUES ($1,'operator_decision','open',$2,$3,$4,'fleet','Decide what to do with the abandoned run')`, decision, task, sid, run)
			lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, decision)
			if tc.taskState != "" {
				lifecycleSQL(t, e, `UPDATE task SET state=$2::task_state,wait_reason=NULL WHERE id=$1`, task, tc.taskState)
			}
			var next string
			if tc.continuation != "" {
				next = newID()
				state := "preparing"
				if tc.continuation == "running" {
					state = "running"
				}
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id,host_id)
					VALUES($1,'agent_run',$2::execution_state,$3,$4,$5)`, next, state, task, sid, host)
				lifecycleSQL(t, e, `INSERT INTO message(id,session_id,execution_id,source,sent_by,request_id,text)
					VALUES($1,$2,$3,'wake','Fleet','recover:host-loss:'||$4,'Continue from retained work')`, newID(), sid, next, run)
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out)
					VALUES($1,$2,$3,$4,'start','pending',$5)`, newID(), next, sid, host, tc.continuation != "queued")
			}

			r := contract.Receipt{HostId: host, ExecutionId: run, CommandId: start, Status: tc.receipt, Artifacts: []string{}}
			if next != "" && tc.receipt == "completed" {
				r.NativeSessionId = ptr("old-native")
			}
			if tc.receipt == "failed" {
				r.Error = ptr("confirmed fixture failure")
			}
			if tc.processClose {
				r.ProcessClosed = &contract.HostEvent{Id: start + "-1", Seq: 1, Type: "process.closed",
					Timestamp: nowMs(), Data: json.RawMessage(`{"exitCode":0,"stdoutClosed":true,"cleanupUnknown":false}`)}
			}
			if tc.missingArtifact {
				r.Artifacts = []string{"required.txt"}
			}
			for range 2 {
				if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, r, headers); code != http.StatusOK {
					t.Fatalf("late receipt HTTP %d: %v", code, body)
				}
			}

			if tc.settledArtifact != "" {
				handoff := newID()
				lifecycleSQL(t, e, `INSERT INTO handoff(id,session_id,state,payload)
					VALUES($1,$2,'sent',jsonb_build_object('executionId',$3::text))`, handoff, sid, next)
				lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('handoffId',$2::text) WHERE id=$1`, run, handoff)
				lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,scope,content_hash,size,name,media_type,role,state,required)
					VALUES ($1,$2,$3,'prod',$4,5,'required.txt','text/plain','original',$5,true)`,
					newID(), run, task, sha256hex([]byte("bytes")), tc.settledArtifact)
				if err := settleWaiting(e.ctx, e.app, run); err != nil {
					t.Fatal(err)
				}
				var state string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM handoff WHERE id=$1`, handoff).Scan(&state); err != nil || state != "sent" {
					t.Fatalf("older artifact settlement changed a newer turn's handoff to %q: %v", state, err)
				}
			}

			wantReport := "retained worker report"
			if tc.lateReport != "" {
				wantReport = tc.lateReport
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					q.agent = "execution:" + run
					reply, err := workerDone(q, &contract.WorkerDoneRequest{ExecutionId: run,
						Outcome: jsonBytes("succeeded"), Summary: jsonBytes(wantReport)})
					if err == nil && reply.Action != "accepted" {
						t.Errorf("late work report: %+v", reply)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			var state, observation, cause, command, report, closeReason string
			var duration, offer, withdrawn, relabelled, originalDay bool
			var restored, abandoned int
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.state,x.observation,coalesce(x.problem,''),c.status,
				coalesce(x.data->'report'->>'summary',''),
				coalesce((SELECT payload->>'reason' FROM audit_log WHERE target='problem:'||p.id
				 AND field='close' AND p.state='closed' AND p.close_reason='cleared'),''),
				EXISTS (SELECT 1 FROM execution_totals WHERE execution_id=x.id AND wall_ms_basis='measured' AND wall_ms>0),
				EXISTS (SELECT 1 FROM task WHERE id=x.task_id AND delivered_result->>'executionId'=x.id AND wait_reason='delivered'),
				EXISTS (SELECT 1 FROM question WHERE id=$4 AND state='withdrawn' AND data->'withdrawal'->>'reason'=$5),
				(SELECT count(*) FROM audit_log WHERE target='execution:'||x.id AND field='terminalReceiptRestored'),
				(SELECT count(*) FROM audit_log WHERE target='execution:'||x.id AND field='state' AND payload->>'reason'=$6),
				x.data ? 'abandonedWithoutReceipt', x.data ? 'abandonedAt'
				FROM execution x JOIN command c ON c.id=$2 JOIN problem p ON p.id=$3 WHERE x.id=$1`, run, start, problem, decision, lateStartReceiptReason, lossReason).
				Scan(&state, &observation, &cause, &command, &report, &closeReason, &duration, &offer, &withdrawn, &restored, &abandoned, &relabelled, &originalDay)
			if err != nil || state != tc.wantRun || observation != "confirmed" || cause == "unknown:abandoned" ||
				command != string(tc.receipt) || report != wantReport || closeReason != lateStartReceiptReason ||
				duration != tc.processClose || offer != tc.offer || !withdrawn || restored != 1 || abandoned != 1 || relabelled != tc.processClose || !originalDay {
				t.Fatalf("run=%s/%s/%q command=%s report=%q Problem close=%q duration=%t offer=%t withdrawn=%t audit=%d/%d err=%v",
					state, observation, cause, command, report, closeReason, duration, offer, withdrawn, restored, abandoned, err)
			}
			if next != "" {
				if tc.continuation != "queued" {
					if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
						active, err := agentActive(q, sid)
						if err == nil && (active == nil || active.ID != next) {
							t.Error("the late receipt took session custody from the continuation")
						}
						sess, err := sessionByID(q, sid)
						if err == nil && sess.NativeSessionID == "old-native" {
							t.Error("the late receipt replaced the continuation's native binding")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id=$1`, next).Scan(&state); err != nil || state != tc.wantContinuation {
					t.Fatalf("continuation state %q, want %q: %v", state, tc.wantContinuation, err)
				}
			}
			if tc.taskState != "" {
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, task).Scan(&state); err != nil || state != tc.taskState {
					t.Fatalf("task state %q, want %q: %v", state, tc.taskState, err)
				}
			}
		})
	}
}

func TestLateReceiptCannotReplaceConfirmedEnd(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	task, sid, run, start := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,problem='confirmed-failure' WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status)
		VALUES($1,$2,$3,$4,'start','started')`, start, run, sid, host)
	replayLaunchReceipt(t, e, headers, host, start, run, "completed", "")
	var state, cause string
	var restored bool
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,problem,data ? 'receiptRestoredAt' FROM execution WHERE id=$1`, run).
		Scan(&state, &cause, &restored)
	if err != nil || state != "failed" || cause != "confirmed-failure" || restored {
		t.Fatalf("confirmed end changed: %s/%q restored=%t err=%v", state, cause, restored, err)
	}
}
