package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A blocked start reaches only its manager's pass, then HAL0, then the
// verified private inbox. Replaying an audit cannot duplicate the question.
func TestWorkStallEscalationReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	const manager = "d1111111-2222-4333-8444-555555555555"
	const hal0 = "d2222222-2222-4333-8444-555555555555"
	for _, bot := range []struct{ id, name string }{{manager, "Fleet PM"}, {hal0, "HAL0"}} {
		settings := doc{"name": bot.name, "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}
		if bot.id == hal0 {
			settings["duty"] = doc{"problems": doc{"system": true}}
		}
		e.opInto(t, "bot_settings_save", doc{"botId": bot.id, "projectId": "specq", "baseRevision": 0, "settings": settings}, headers, &doc{})
	}
	var code string
	const reason = "Blocked start: the fixture's working directory is read-only"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq',code=NULL WHERE id=$1`, id)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", id).Scan(&code); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET project_id='specq', started_at=NULL,ended_at=now(),
	  data=jsonb_build_object('report',jsonb_build_object('outcome','failed','summary',$2::text)) WHERE id=$1`, run, reason)
	lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by)
	 VALUES($1,$2,'specq','managed',$3)`, manager, id, testOwnerEmail)

	now := time.Now()
	pass := func(elapsed time.Duration) {
		t.Helper()
		if err := auditWorkStalls(e.ctx, e.app, now.Add(elapsed)); err != nil {
			t.Fatal(err)
		}
	}
	problem := func(stage, owner string) db.Problem {
		t.Helper()
		var out db.Problem
		err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			out, err = q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "worker_incomplete"))
			return err
		})
		if err != nil || deref(out.StallStage) != stage || deref(out.OwnerBotID) != owner {
			t.Fatalf("stall stage %q owner %q, want %q / %q: %v", deref(out.StallStage), deref(out.OwnerBotID), stage, owner, err)
		}
		return out
	}
	complete := func(p db.Problem) {
		t.Helper()
		if p.StallPassID == nil {
			t.Fatal("missing exact pass execution")
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, *p.StallPassID)
	}
	pass(0)
	select {
	case <-e.app.taskStallWake:
	default:
		t.Fatal("the manager with no Problems trigger received no immediate audit wake")
	}
	first := problem("manager", manager)
	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, headers, &live)
	index := slices.IndexFunc(live.Stalls, func(row contract.WorkStallRow) bool { return row.TaskId == id })
	if index < 0 || live.Stalls[index].Reason != reason || live.Stalls[index].Since != first.StallSince.UnixMilli() {
		t.Fatalf("Live missing blocked start and onset: %+v", live.Stalls)
	}
	pass(time.Minute)
	complete(problem("manager", manager))
	pass(2 * time.Minute)
	complete(problem("system", hal0))
	pass(3 * time.Minute)
	owner := problem("owner", "")
	pass(4 * time.Minute)
	if owner.QuestionID == nil || deref(problem("owner", "").QuestionID) != *owner.QuestionID {
		t.Fatal("the owner escalation was lost or duplicated")
	}
	var card string
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),max(text) FROM question WHERE state='open'
	 AND addressed_to=$1 AND data->>'problemId'=$2`, testOwnerEmail, owner.ID).Scan(&count, &card); err != nil ||
		count != 1 || !strings.Contains(card, code) || !strings.Contains(card, reason) || !strings.Contains(card, "Recommendation:") {
		t.Fatalf("owner inbox count=%d text=%q: %v", count, card, err)
	}
	// Verify the FLT-82 check against the private outbox, including the web
	// fallback during an outage, a confirmed rejection, retry and acknowledgement.
	const chat int64 = 918088 // invented
	previousOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = previousOrigin })
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	write := func(action func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{telegramWatchLock}, action); err != nil {
			t.Fatal(err)
		}
	}
	checkAt := now.Add(10 * time.Minute)
	write(func(q *Request) error { return telegramWatchStallsUnavailable(q, checkAt) })
	var questionCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM question WHERE id=$1", *owner.QuestionID).Scan(&questionCode); err != nil {
		t.Fatal(err)
	}
	checkDeliveryProblem := func(state string) {
		t.Helper()
		var seenState, notified string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(owner_bot_id,'') FROM problem
		    WHERE cause=$1 ORDER BY seq DESC LIMIT 1`, "telegram-card:"+questionCode).Scan(&seenState, &notified)
		if err != nil || seenState != state || notified != hal0 {
			t.Fatalf("delivery Problem state %q bot %q: %v", seenState, notified, err)
		}
	}
	checkDeliveryProblem("open")
	checkDelivery := func() {
		write(func(q *Request) error { return telegramCheckDecisionDelivery(q, checkAt) })
	}
	checkDelivery()
	outboxID := "qp:" + *owner.QuestionID + ":resend"
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='failed',sent_at=now()-interval '6 minutes' WHERE id=$1`, outboxID)
	checkDelivery()
	var pending, text string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,text FROM telegram_outbox WHERE id=$1 AND chat_id=$2`, outboxID, chat).Scan(&pending, &text); err != nil ||
		pending != "pending" || !strings.Contains(text, code) || !strings.Contains(text, reason) || !strings.Contains(text, "Recommendation:") {
		t.Fatalf("failed stall card did not retry with actionable copy: %q %q (%v)", pending, text, err)
	}
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='sent',sent_at=now(),telegram_message_id=26 WHERE id=$1`, outboxID)
	checkDelivery()
	checkDelivery()
	checkDeliveryProblem("closed")
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, id)
	pass(5 * time.Minute)
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id=$1`, *owner.QuestionID).Scan(&state); err != nil || state != "withdrawn" {
		t.Fatalf("cleared stall left an open owner escalation: %q (%v)", state, err)
	}
}

// No-work escalation requires a continuing eligible task. A future scheduled
// observation pauses eligibility, and subsequent audits preserve one incident.
func TestSystemWorkStallEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,directed_by,created_at,updated_at,state_at)
	  VALUES($1,'Eligible work','queued',$2,now()-interval '2 hours',now()-interval '2 hours',now()-interval '2 hours')`, id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)`, sid, id, testOwnerEmail)
	trigger := newID()
	e.opInto(t, "trigger_save", doc{"id": trigger, "sessionId": sid, "baseRevision": 0,
		"settings": doc{"name": "Observe release", "when": "every", "everyMs": 7200000, "text": "Check the named release", "enabled": true}}, e.ownerHeaders(), &doc{})
	now := time.Now()
	check := func(want int) {
		t.Helper()
		if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		var n int
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE cause=$1 AND state='open'", systemWorkStallCause).Scan(&n)
		if err != nil || n != want {
			t.Fatalf("system stalls = %d, want %d (%v)", n, want, err)
		}
	}
	check(0)
	lifecycleSQL(t, e, "UPDATE trigger SET enabled=false WHERE id=$1", trigger)
	check(1)
	check(1)
	lifecycleSQL(t, e, "UPDATE task SET state_at=now() WHERE id=$1", id)
	now = time.Now()
	check(0)
}
