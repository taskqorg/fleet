package main

import (
	"errors"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A live roster grant does not widen the caller's already narrowed credential.
func TestQueueWithdrawRequiresLiveAndCallerWrite(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Scoped withdrawal", "Result")
	id := newID()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: task, RequestID: "narrowed", Text: "retain", State: "queued", SentBy: testOwnerEmail})
	}); err != nil {
		t.Fatal(err)
	}
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	readOnly := copyPerson(owner)
	readOnly.Owner = false
	readOnly.Roles = []string{"viewer"}
	viewer := scopedPerson(readOnly, fleetReviewProject)
	if !mayAccessProjectID(viewer, fleetReviewProject) || mayWriteProject(viewer) {
		t.Fatal("fixture must see the project without write authority")
	}
	request := contract.QueueWithdrawRequest{SessionId: session, MessageId: id, Reason: "verified"}
	q := &Request{app: e.app, person: viewer}
	err := e.app.store.Write(e.ctx, q, []string{"session:" + session}, func(q *Request) error {
		_, err := queueWithdraw(q, &request)
		return err
	})
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 403 {
		t.Fatalf("narrowed caller: got %v, want 403", err)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM queued_message WHERE id=$1", id).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("refusal changed message: %s %v", state, err)
	}
	q = &Request{app: e.app, person: scopedPerson(owner, fleetReviewProject)}
	if err := e.app.store.Write(e.ctx, q, []string{"session:" + session}, func(q *Request) error {
		_, err := queueWithdraw(q, &request)
		return err
	}); err != nil {
		t.Fatalf("write caller: %v", err)
	}
}

func TestQueueWithdrawOwnMessageRetainsAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Withdraw queued message", "Result")
	id := newID()
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: task, RequestID: "withdraw-fixture", Text: "preserve the original instruction", State: "queued", SentBy: testOwnerEmail, Error: "run budget reached (16 runs)"})
	})
	if err != nil {
		t.Fatal(err)
	}
	args := doc{"sessionId": session, "messageId": id, "reason": "already completed and independently verified"}
	// Another person with project access cannot withdraw the sender's message.
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": "other@example.test", "name": "Other", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": fleetReviewProject}}},
	}}, e.ownerHeaders(), &doc{})
	other := e.ownerHeaders()
	other["X-Fleet-Person"] = "other@example.test"
	code, _ := e.callJSON(t, "POST", "/api/ops/queue_withdraw", args, other)
	if code != 403 {
		t.Fatalf("other person code=%d", code)
	}
	code, body := e.callJSON(t, "POST", "/api/ops/queue_withdraw", args, e.ownerHeaders())
	if code != 200 {
		t.Fatalf("withdraw code=%d body=%v", code, body)
	}
	var state, text, sender, request string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,text,sent_by,request_id FROM queued_message WHERE id=$1`, id).Scan(&state, &text, &sender, &request); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || text != "preserve the original instruction" || sender != testOwnerEmail || request != "withdraw-fixture" {
		t.Fatalf("row %s %s %s %s", state, text, sender, request)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='withdraw' AND actor=$2 AND payload->>'reason'=$3`, "queued-message:"+id, testOwnerEmail, "already completed and independently verified").Scan(&count); err != nil || count != 1 {
		t.Fatalf("audit %d %v", count, err)
	}
	code, _ = e.callJSON(t, "POST", "/api/ops/queue_withdraw", args, e.ownerHeaders())
	if code != 409 {
		t.Fatalf("replay code=%d", code)
	}
	_ = e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &session})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID == id && !strings.Contains(row.Error, "withdrawn") {
				t.Fatalf("reason: %+v", row)
			}
		}
		return nil
	})
}

func TestQueueWithdrawRefusesAssignedSystemAndLostGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Withdrawal refusals", "Result")
	for _, tc := range []struct {
		name, state, sender, source, execution, project string
		want                                            int
	}{
		{"assigned", "queued", testOwnerEmail, "", "already-assigned", fleetReviewProject, 409},
		{"system", "queued", "Fleet", "wake", "", fleetReviewProject, 403},
		{"steering", "steering", testOwnerEmail, "", "", "fleet", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := newID()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: tc.project, TaskID: task, RequestID: "case-" + tc.name, Text: "retain", State: tc.state, SentBy: tc.sender, Source: tc.source, ExecutionID: tc.execution})
			}); err != nil {
				t.Fatal(err)
			}
			code, body := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": session, "messageId": id, "reason": "reason"}, e.ownerHeaders())
			if code != tc.want {
				t.Fatalf("code=%d body=%v want=%d", code, body, tc.want)
			}
			var state, text string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,text FROM queued_message WHERE id=$1`, id).Scan(&state, &text); err != nil || state != tc.state || text != "retain" {
				t.Fatalf("row %s %s %v", state, text, err)
			}
		})
	}
}

func TestQueueWithdrawRacesPromotion(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Race withdrawal", "Result")
	id := newID()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: task, RequestID: "race", Text: "do work", State: "queued", SentBy: testOwnerEmail})
	}); err != nil {
		t.Fatal(err)
	}
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.app.store.Write(e.ctx, nil, []string{"session:" + session}, func(q *Request) error {
			close(locked)
			<-release
			rows, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &session})
			if err != nil {
				return err
			}
			for _, m := range rows {
				if m.ID == id {
					m.State = "running"
					m.ExecutionID = "promoted"
					return queuedMessagePut(q, &m)
				}
			}
			return nil
		})
	}()
	<-locked
	result := make(chan int, 1)
	go func() {
		code, _ := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": session, "messageId": id, "reason": "race"}, e.ownerHeaders())
		result <- code
	}()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code := <-result; code != 409 {
		t.Fatalf("promotion race code=%d", code)
	}
	var state, text string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state,text FROM queued_message WHERE id=$1", id).Scan(&state, &text); err != nil || state != "running" || text != "do work" {
		t.Fatalf("row %s %s %v", state, text, err)
	}
}

func TestQueueWithdrawRequiresCurrentGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Current grant", "Result")
	id := newID()
	setPerson := func(grants []doc) {
		e.opInto(t, "people_set", doc{"people": []doc{
			{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
			{"email": "sender@example.test", "name": "Sender", "roles": []string{"operator"}, "grants": grants},
		}}, e.ownerHeaders(), &doc{})
	}
	setPerson([]doc{{"kind": "project", "id": fleetReviewProject}})
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: task, RequestID: "revoked-grant", Text: "retain", State: "queued", SentBy: "sender@example.test"})
	}); err != nil {
		t.Fatal(err)
	}
	setPerson([]doc{})
	sender := e.ownerHeaders()
	sender["X-Fleet-Person"] = "sender@example.test"
	code, _ := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": session, "messageId": id, "reason": "already done"}, sender)
	if code != 403 && code != 404 {
		t.Fatalf("revoked grant code=%d", code)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM queued_message WHERE id=$1", id).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("state %s %v", state, err)
	}
}

func TestQueueWithdrawRequeuedAfterTerminalSteer(t *testing.T) {
	for _, tc := range []struct {
		name, state, scope, command string
		want                        int
	}{
		{"prior succeeded", "succeeded", "same", "failed", 200},
		{"prior failed", "failed", "same", "failed", 200},
		{"active assignment", "running", "same", "failed", 409},
		{"wrong session", "succeeded", "session", "failed", 409},
		{"wrong task", "succeeded", "task", "failed", 409},
		{"wrong project", "succeeded", "project", "failed", 409},
		{"pending steer", "succeeded", "same", "pending", 409},
		{"accepted steer", "succeeded", "same", "accepted", 409},
		{"unknown steer", "succeeded", "same", "unknown", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			task, session, _ := seedWriterTask(t, e, "prior steer", "Result")
			id, run := newID(), newID()
			priorSession, priorTask, priorProject := session, task, fleetReviewProject
			otherTask, otherSession, _ := seedWriterTask(t, e, "other", "Result")
			switch tc.scope {
			case "session":
				priorSession = otherSession
			case "task":
				priorTask = otherTask
			case "project":
				priorProject = "other"
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := executionWrite(q, &agentExecution{ID: run, SessionID: priorSession, TaskID: priorTask, ProjectID: priorProject, State: tc.state, CreatedAt: nowMs()}); err != nil {
					return err
				}
				if err := commandPut(q, &agentCommand{ID: newID(), ExecutionID: run, SessionID: priorSession, ProjectID: priorProject, Kind: "steer", Status: tc.command, HandedOut: ptr(true)}); err != nil {
					return err
				}
				return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: task, RequestID: "failed-steer", Text: "original requested work", State: "queued", SentBy: testOwnerEmail, ExecutionID: run, Error: "run budget reached (16 runs)"})
			}); err != nil {
				t.Fatal(err)
			}
			if tc.scope == "task" {
				lifecycleSQL(t, e, `UPDATE execution SET task_id=$2 WHERE id=$1`, run, otherTask)
			}
			code, body := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": session, "messageId": id, "reason": "outcome verified separately"}, e.ownerHeaders())
			if code != tc.want {
				t.Fatalf("got %d want %d %v", code, tc.want, body)
			}
			var state, text string
			var exec string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state,text,execution_id FROM queued_message WHERE id=$1", id).Scan(&state, &text, &exec); err != nil {
				t.Fatal(err)
			}
			if text != "original requested work" || exec != run || (tc.want == 200 && state != "cancelled") || (tc.want != 200 && state != "queued") {
				t.Fatalf("row %s %s %s", state, text, exec)
			}
			if tc.want == 200 {
				var n int
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM audit_log WHERE target=$1 AND field='withdraw' AND value->>'priorExecutionId'=$2 AND value->>'priorExecutionState'=$3", "queued-message:"+id, run, tc.state).Scan(&n); err != nil || n != 1 {
					t.Fatalf("audit %d %v", n, err)
				}
			}
		})
	}
}

func TestQueueWithdrawChannelSourcesAndTaskScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, _ := seedWriterTask(t, e, "Withdrawal channels", "Result")
	for _, tc := range []struct {
		name, source, task string
		want               int
	}{
		{"telegram", "telegram", task, 200},
		{"web", "web", task, 200},
		{"agent", "agent", task, 200},
		{"other-task", "", "T-other", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := newID()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return queuedMessagePut(q, &agentQueued{ID: id, SessionID: session, ProjectID: fleetReviewProject, TaskID: tc.task, RequestID: "chan-" + tc.name, Text: "retain", State: "queued", SentBy: testOwnerEmail, Source: tc.source})
			}); err != nil {
				t.Fatal(err)
			}
			code, body := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": session, "messageId": id, "reason": "reason"}, e.ownerHeaders())
			if code != tc.want {
				t.Fatalf("code=%d body=%v want=%d", code, body, tc.want)
			}
		})
	}
}
