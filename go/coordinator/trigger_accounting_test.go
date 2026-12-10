package main

import (
	"math"
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

// T-FLT-772: a conversation rule must retain a no-action verdict even if it
// re-saves itself. A person's switch must survive that agent's next save.
func TestConversationTriggerAccounting(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "specq", "profileId": "pm", "requestId": newID()}, owner, &session)
	id := newID()
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": id, "sessionId": session.SessionId, "baseRevision": 0,
		"settings": doc{"name": "Invented wake", "when": "every", "everyMs": 60000, "enabled": true}}, owner, &saved)
	now := time.Now().UTC()
	pass := func(at time.Time) {
		t.Helper()
		if err := triggerPass(e.ctx, e.app, at); err != nil {
			t.Fatal(err)
		}
	}
	pass(now.Add(2 * time.Minute))
	var run string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM execution WHERE data->>'launchTriggerId'=$1", id).Scan(&run); err != nil {
		t.Fatal(err)
	}
	saveAsRun := func(base int64, name string) contract.TriggerRecord {
		t.Helper()
		var reply contract.TriggerSaveReply
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			q.agent = "execution:" + run
			var err error
			reply, err = triggerSaveOp(q, &contract.TriggerSaveRequest{
				Id: id, BaseRevision: base, Settings: &contract.TriggerSettingsInput{Name: &name, Enabled: ptr(true)},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return reply.Trigger
	}
	resaved := saveAsRun(saved.Trigger.Revision, "Invented wake again")
	lifecycleSQL(t, e, "UPDATE execution SET state='running', started_at=$2, model='invented-model' WHERE id=$1", run, now)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		_, err := executionTransition(q, run, executionEvent{To: "succeeded", Observation: "confirmed"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution_totals SET billing_basis='subscription', api_ms=2400, api_ms_basis='measured',
		tokens_input=100, tokens_input_basis='subscription' WHERE execution_id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO price_entry(id,subject,unit,price,currency,source,observed_at,effective_from)
		VALUES($1,'invented-model','input_tokens',0.001,'USD','owner',now(),$2)`, newID(), now.Add(-time.Hour))

	rowFor := func(day time.Time) contract.TriggerOverviewRow {
		t.Helper()
		var view contract.TriggerOverviewReply
		e.opInto(t, "trigger_overview", doc{"period": day.Format(time.DateOnly)}, owner, &view)
		i := slices.IndexFunc(view.Rows, func(row contract.TriggerOverviewRow) bool { return row.Id == id })
		if i < 0 {
			t.Fatal("trigger missing from overview")
		}
		return view.Rows[i]
	}
	row := rowFor(now)
	if u := row.Usage; u == nil || u.Runs != 1 || u.NoAction != 1 || u.UnknownVerdicts != 0 ||
		u.ModelMs == nil || *u.ModelMs != 2400 || u.SubscriptionUsd == nil || math.Abs(*u.SubscriptionUsd-0.1) > 1e-9 {
		t.Fatalf("usage = %+v, want one no-action run, 2400 ms, and USD 0.10", u)
	}
	if row := rowFor(now.AddDate(0, 0, -1)); row.Usage == nil || row.Usage.Runs != 0 {
		t.Fatalf("another day includes the run: %+v", row.Usage)
	}
	e.opInto(t, "trigger_save", doc{"id": id, "baseRevision": resaved.Revision,
		"settings": doc{"enabled": false}}, owner, &saved)
	paused := saveAsRun(saved.Trigger.Revision, "Invented wake after pause")
	if paused.Settings.Enabled {
		t.Fatal("agent save reversed the person's switch")
	}
	pass(now.Add(4 * time.Minute))
	row = rowFor(now)
	if row.Enabled || !row.CanEnable || row.SetBy == nil || *row.SetBy != personName(e.app.peopleSnapshot().person(testOwnerEmail)) ||
		row.Usage == nil || row.Usage.Runs != 1 {
		t.Fatalf("switch readback after the next pass = %+v", row)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE data->>'launchTriggerId'=$1", id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("disabled rule caused another run: count = %d, error = %v", count, err)
	}
}

// R-FLT-36565: System › Triggers is a read. A task-bound conversation rule must
// not make that read take a row lock, which PostgreSQL refuses in a read-only
// transaction. The enable switch still follows the task: off once it is cancelled.
func TestTriggerOverviewTaskBoundRuleReadsWithoutLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "specq", "profileId": "pm", "requestId": newID()}, owner, &session)
	task := "T-" + newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'in_progress','specq',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "UPDATE session SET task_id=$2 WHERE id=$1", session.SessionId, task)
	id := newID()
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": id, "sessionId": session.SessionId, "baseRevision": 0,
		"settings": doc{"name": "Task wake", "when": "every", "everyMs": 60000, "enabled": true}}, owner, &saved)
	row := func() contract.TriggerOverviewRow {
		t.Helper()
		var view contract.TriggerOverviewReply
		e.opInto(t, "trigger_overview", doc{}, owner, &view)
		i := slices.IndexFunc(view.Rows, func(row contract.TriggerOverviewRow) bool { return row.Id == id })
		if i < 0 {
			t.Fatal("trigger missing from overview")
		}
		return view.Rows[i]
	}
	if r := row(); !r.CanEnable {
		t.Fatalf("open task: canEnable = false, want true: %+v", r)
	}
	lifecycleSQL(t, e, "UPDATE task SET state='cancelled' WHERE id=$1", task)
	if r := row(); r.CanEnable {
		t.Fatalf("cancelled task: canEnable = true, want false: %+v", r)
	}
	// The conversation's own trigger list is the other read on this target.
	var list contract.TriggerListReply
	e.opInto(t, "trigger_list", doc{"sessionId": session.SessionId}, owner, &list)
	if len(list.Triggers) != 1 || list.Triggers[0].Id != id || !list.CanManage {
		t.Fatalf("trigger_list = %+v, want the one rule, manageable", list)
	}
}
