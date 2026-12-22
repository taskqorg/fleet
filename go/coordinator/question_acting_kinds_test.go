package main

import (
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"slices"
	"testing"
	"time"
)

// Every question's answer changes work (T-FLT-1224): the allowed kinds, and each creation shape that has no handler.
func TestQuestionAnswerActsAtCreation(t *testing.T) {
	want := []string{"operator_decision", "agent_question", "acceptance", "rating", "secret"}
	if !slices.Equal(actingQuestionKinds, want) {
		t.Fatalf("allowed kinds = %v, want %v", actingQuestionKinds, want)
	}
	run, session := "run-1", "session-1"
	asked := "execution:" + run
	for _, c := range []struct {
		name string
		ask  questionAsk
		acts bool
	}{
		{"unknown kind", questionAsk{Kind: "notice", TaskID: "task-1"}, false},
		{"empty kind", questionAsk{Kind: "", TaskID: "task-1"}, false},
		{"project decision without task, asker or action", questionAsk{Kind: "operator_decision", ProjectID: "specq", AskedBy: new("owner@test")}, false},
		{"project decision with empty data", questionAsk{Kind: "operator_decision", ProjectID: "specq", Data: []byte(`{}`)}, false},
		{"host override notice", questionAsk{Kind: "operator_decision", Options: jsonBytes([]string{"ok"}), Data: []byte(`{"notice":"owner-override"}`)}, false},
		{"project-only product choice", questionAsk{Kind: "operator_decision", ProjectID: "specq", AskedBy: new("owner@test"),
			Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, false},
		{"project-only choice with same pictures", questionAsk{Kind: "operator_decision", ProjectID: "specq",
			Data: []byte(`{"productChoice":{"options":["A"]},"samePicturesAs":"Q-1"}`)}, false},
		{"task product choice", questionAsk{Kind: "operator_decision", TaskID: "task-1", Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, true},
		{"product choice asked from a run", questionAsk{Kind: "agent_question", ExecutionID: &run, SessionID: &session, AskedBy: &asked,
			Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, true},
		{"taskless launch flag alone", questionAsk{Kind: "agent_question", ProjectID: "specq", Data: []byte(`{"taskLaunch":true}`)}, false},
		{"session without its asking run", questionAsk{Kind: "agent_question", ProjectID: "specq", SessionID: &session, AskedBy: new("owner@test")}, false},
		{"task decision", questionAsk{Kind: "operator_decision", TaskID: "task-1"}, true},
		{"asked from a run", questionAsk{Kind: "agent_question", ExecutionID: &run, SessionID: &session, AskedBy: &asked}, true},
		{"Problem decision", questionAsk{Kind: "operator_decision", Data: []byte(`{"problemId":"p-1"}`)}, true},
		{"approval", questionAsk{Kind: "operator_decision", ProjectID: "specq", Data: []byte(`{"approval":{"requestId":"r"}}`)}, true},
		{"acceptance", questionAsk{Kind: "acceptance", TaskID: "task-1"}, true},
		{"rating", questionAsk{Kind: "rating"}, true},
		{"secret", questionAsk{Kind: "secret", ProjectID: "specq"}, true},
	} {
		err := checkQuestionAnswerActs(c.ask)
		var refusal *HTTPError
		if c.acts && err != nil {
			t.Errorf("%s refused: %v", c.name, err)
		}
		if !c.acts && (!errors.As(err, &refusal) || refusal.Code != 400) {
			t.Errorf("%s created without an acting answer: %v", c.name, err)
		}
	}
}

// A signed-in owner's project question with no task, run or typed action is refused at creation (T-FLT-1224).
func TestQuestionAskRefusesAnswerThatDoesNothing(t *testing.T) {
	e := openTestCoordinator(t, false)
	status, reply := e.callJSON(t, "POST", "/api/ops/question_ask", doc{"projectId": "specq", "requestId": "no-target", "text": "Should we?"}, e.ownerHeaders())
	if status != 400 {
		t.Fatalf("a question whose answer does nothing was created: %d %v", status, reply)
	}
	// A product choice with no task and no asking run changes no work either (review of PR #2463, item 2).
	status, reply = e.callJSON(t, "POST", "/api/ops/question_ask", doc{"projectId": "specq", "requestId": "no-target-choice", "text": "Which one?",
		"choice": doc{"options": []string{"A", "B"}}}, e.ownerHeaders())
	if status != 400 {
		t.Fatalf("a project-only choice whose answer does nothing was created: %d %v", status, reply)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE request_id IN ('no-target','no-target-choice')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused question stored: %d (%v)", n, err)
	}
}

// The stall card offers Diagnose when any duty or PM bot would take the turn now, else Master investigates, whose
// answer queues an addressed item to the task's master; Cancel stays alone when nothing else is eligible (T-FLT-1224).
func TestStallCardChoicesFollowAdmission(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	const manager = "d9999999-2222-4333-8444-555555555556" // sorts after the duty bots
	const dutyA = "d2222222-2222-4333-8444-555555555556"
	const dutyB = "d3333333-2222-4333-8444-555555555556"
	for _, bot := range []struct{ id, name string }{{manager, "Fleet PM"}, {dutyA, "Duty A"}, {dutyB, "Duty B"}} {
		settings := doc{"name": bot.name, "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}
		if bot.id != manager {
			settings["duty"] = doc{"problems": doc{"projects": []string{"specq"}}}
		}
		e.opInto(t, "bot_settings_save", doc{"botId": bot.id, "projectId": "specq", "baseRevision": 0, "settings": settings}, headers, &doc{})
	}
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq',title='Verify the workspace',code=NULL WHERE id=$1`, id)
	lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, sid)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='specq', started_at=NULL,ended_at=now(),
	  data=jsonb_build_object('report',jsonb_build_object('outcome','failed','summary','Invented failure')) WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by)
	 VALUES($1,$2,'specq','managed',$3)`, manager, id, testOwnerEmail)
	now := time.Now()
	pass := func() {
		t.Helper()
		if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	var automatic string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM task_recovery WHERE task_id=$1 AND turns=1`, id).Scan(&automatic); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='confirmed',started_at=NULL,ended_at=now(),
	  data=data||jsonb_build_object('report',jsonb_build_object('outcome','failed','summary','Invented failure')) WHERE id=$1`, automatic)
	pass()
	problem := func(q *Request) (db.Problem, error) {
		return q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "worker_incomplete"))
	}
	write := func(f func(q *Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, f); err != nil {
			t.Fatal(err)
		}
	}
	choices := func(candidates ...string) []string {
		t.Helper()
		var out []string
		write(func(q *Request) error {
			p, err := problem(q)
			if err != nil {
				return err
			}
			_, _, d, _, err := stallDecisionContext(q, p, "", false)
			if err != nil {
				return err
			}
			recipient := *q
			recipient.person = q.peopleSnapshot().person(ownerEmail(q))
			_, out, err = eligibleWorkStallActions(&recipient, p, d, candidates)
			return err
		})
		return out
	}
	// card asks a fresh owner card (withdrawing an open one) and returns its id and stored actions.
	card := func() (string, []string) {
		t.Helper()
		var qid string
		write(func(q *Request) error {
			p, err := problem(q)
			if err != nil {
				return err
			}
			if p.QuestionID != nil {
				if err := questionsWithdraw(q, []string{*p.QuestionID}); err != nil {
					return err
				}
				if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true}); err != nil {
					return err
				}
			}
			return nil
		})
		// Earlier cards of this stall are settled: retire them so the next ask is a new card.
		lifecycleSQL(t, e, `UPDATE question SET data=data-'stallEscalation' WHERE data->>'problemId'=(SELECT id FROM problem WHERE cause=$1 AND state='open')`,
			taskRecoveryCause(id, "worker_incomplete"))
		write(func(q *Request) error {
			p, err := problem(q)
			if err != nil {
				return err
			}
			qid, err = askWorkStallDecision(q, p, "")
			return err
		})
		if qid == "" {
			t.Fatal("no stall card was asked")
		}
		return qid, cardActions(t, e, qid)
	}
	pause := func(paused bool, bots ...string) {
		for _, bot := range bots {
			e.opInto(t, "bot_pause", doc{"botId": bot, "paused": paused}, headers, &contract.BotPauseReply{})
		}
	}
	queuedTo := func(request string) string {
		t.Helper()
		var bot string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT s.bot_id FROM (SELECT session_id FROM message WHERE request_id=$1
		 UNION SELECT session_id FROM queued_message WHERE request_id=$1) m JOIN session s ON s.id=m.session_id`, request).Scan(&bot); err != nil {
			t.Fatalf("%s queued nothing: %v", request, err)
		}
		return bot
	}
	answer := func(qid, label string) {
		t.Helper()
		e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": label}, headers, &doc{})
	}
	all := []string{"retry", "diagnose", "master", "cancel"}
	// botRun: a request from a run of the bot, as the Problem tools see a bot caller (problemCaller).
	botRun := func(bot string) *Request {
		t.Helper()
		session, run := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,'specq',$2)`, session, bot)
		lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id, data)
		 VALUES ($1,'specq','agent_run','running',$2,$3,'{"botContext":{"cause":"problem"}}'::jsonb)`, run, session, bot)
		req := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
		req.agent = "execution:" + run
		return req
	}
	ownerBot := func() string {
		t.Helper()
		var owner *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE cause=$1 AND state='open'`,
			taskRecoveryCause(id, "worker_incomplete")).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		return deref(owner)
	}
	problemID := func() string {
		t.Helper()
		var pid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
			taskRecoveryCause(id, "worker_incomplete")).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	// acts: the bot may use problem_update and problem_escalate on the Problem (neither answers 403).
	acts := func(bot, stage string) {
		t.Helper()
		if _, err := e.app.runOp(botRun(bot), "problem_update", jsonBytes(doc{"id": problemID(), "note": stage + ": investigating"}), nil); err != nil {
			t.Fatalf("%s: problem_update by %s refused: %v", stage, bot, err)
		}
		// An empty text is refused after the owner check: a 403 means the bot does not own the Problem.
		_, err := e.app.runOp(botRun(bot), "problem_escalate", jsonBytes(doc{"id": problemID(), "kind": "only-you", "text": ""}), nil)
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 403 {
			t.Fatalf("%s: problem_escalate by %s refused as not the owner: %v", stage, bot, err)
		}
	}

	// Every bot admitted: Diagnose, no master choice.
	if got := choices(all...); !slices.Contains(got, "diagnose") || slices.Contains(got, "master") {
		t.Fatalf("an admitted duty bot offers Diagnose and no master choice, got %v", got)
	}
	// The first duty bot paused: the second duty bot on the same duty takes Diagnose, and the answer queues to it.
	var first string
	write(func(q *Request) error {
		owner, err := problemOwner(q, "specq")
		first = deref(owner)
		return err
	})
	second := map[string]string{dutyA: dutyB, dutyB: dutyA}[first]
	if second == "" {
		t.Fatalf("problemOwner chose %q, not a duty bot", first)
	}
	pause(true, first)
	qid, actions := card()
	if !slices.Contains(actions, "diagnose") || slices.Contains(actions, "master") {
		t.Fatalf("a second admitted duty bot offers Diagnose, got %v", actions)
	}
	answer(qid, say("en", "stall_diagnose", ""))
	if bot := queuedTo("stall-diagnose:" + qid); bot != second {
		t.Fatalf("Diagnose queued to %s, want the admitted duty bot %s", bot, second)
	}

	// Both duty bots paused, the project's own PM bot active: Diagnose goes to the PM rung, which then owns the Problem
	// and acts on it with problem_update and problem_recover's duty check (review of PR #2463, item 3).
	pause(true, second)
	qid, actions = card()
	if !slices.Contains(actions, "diagnose") || slices.Contains(actions, "master") {
		t.Fatalf("an active project PM bot offers Diagnose, got %v", actions)
	}
	answer(qid, say("en", "stall_diagnose", ""))
	if bot := queuedTo("stall-diagnose:" + qid); bot != manager {
		t.Fatalf("Diagnose queued to %s, want the project PM %s", bot, manager)
	}
	if owner := ownerBot(); owner != manager {
		t.Fatalf("Diagnose by the PM rung left the Problem owned by %q", owner)
	}
	acts(manager, "pm diagnose")
	write(func(q *Request) error {
		p, err := problem(q)
		if err != nil {
			return err
		}
		return checkRecoveryDuty(q, p, manager) // problem_recover's duty check for the assigned (owner) bot
	})
	pause(false, second)

	// Every bot paused: no Diagnose; Master investigates is offered on Home and Live, and its answer queues an addressed
	// item to the paused master.
	pause(true, second, manager)
	if got := choices(all...); slices.Contains(got, "diagnose") || !slices.Contains(got, "master") || !slices.Contains(got, "cancel") {
		t.Fatalf("with all bots paused: no Diagnose, Master investigates, Cancel kept; got %v", got)
	}
	qid, actions = card()
	if slices.Contains(actions, "diagnose") || !slices.Contains(actions, "master") {
		t.Fatalf("all-paused card: %v", actions)
	}
	master := say("en", "stall_master", "")
	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, headers, &live)
	var home contract.HomeViewReply
	e.opInto(t, "home_view", doc{"projectIds": []string{"specq"}}, headers, &home)
	for name, rows := range map[string][]contract.WorkStallRecovery{"Live": live.Recovery, "Home": home.Recovery} {
		i := slices.IndexFunc(rows, func(r contract.WorkStallRecovery) bool { return r.DecisionId == qid })
		if i < 0 || !slices.Contains(rows[i].Choices, contract.WorkStallChoice{Action: "master", Answer: master}) {
			t.Fatalf("%s recovery lacks Master investigates: %+v", name, rows)
		}
	}
	// The Problem was last owned by a duty bot (as after Diagnose by duty), not by the master.
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$1 WHERE id=$2`, first, problemID())
	answer(qid, master)
	if bot := queuedTo("stall-master:" + qid); bot != manager {
		t.Fatalf("Master investigates queued to %s, want the paused master %s", bot, manager)
	}
	// The master owns the Problem, so the tools its instructions name admit it (review of PR #2463, item 1).
	if owner := ownerBot(); owner != manager {
		t.Fatalf("Master investigates left the Problem owned by %q, want the master %s", owner, manager)
	}
	acts(manager, "master")

	// Duty resumes: a young Master investigates card keeps its choices (a flapping bot does not re-ask it each audit);
	// once the card is old enough it is regenerated with Diagnose (review of PR #2463, item 5).
	qid, _ = card()
	pause(false, second)
	repair := func() string {
		t.Helper()
		write(func(q *Request) error {
			p, err := problem(q)
			if err != nil {
				return err
			}
			return repairLegacyStallCard(q, p)
		})
		var current string
		write(func(q *Request) error {
			p, err := problem(q)
			current = deref(p.QuestionID)
			return err
		})
		return current
	}
	if current := repair(); current != qid {
		t.Fatalf("a young master card was re-asked when duty resumed: %q, want %q", current, qid)
	}
	lifecycleSQL(t, e, `UPDATE question SET asked_at=now()-interval '11 minutes' WHERE id=$1`, qid)
	current := repair()
	if current == "" || current == qid {
		t.Fatalf("the master card was not regenerated after duty resumed: %q", current)
	}
	if got := cardActions(t, e, current); !slices.Contains(got, "diagnose") || slices.Contains(got, "master") {
		t.Fatalf("regenerated card: %v", got)
	}

	// An unpaused duty bot whose Problem conversation waits on another profile would refuse the wake: not offered.
	conflict := func(bot string) {
		lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"pendingTransition":{"profileId":"claude-worker"}}'::jsonb
		 WHERE bot_id=$1 AND subject IS NOT NULL`, bot)
	}
	conflict(second)
	if got := choices(all...); slices.Contains(got, "diagnose") || !slices.Contains(got, "master") {
		t.Fatalf("a conflicting duty conversation still offered Diagnose: %v", got)
	}
	// The same conflict on the master's conversation: Master investigates is not offered either.
	conflict(manager)
	if got := choices("diagnose", "master", "cancel"); !slices.Equal(got, []string{"cancel"}) {
		t.Fatalf("a conflicting master conversation still offered Master investigates: %v", got)
	}

	// No managing-bot link: the project's PM bot is the master, paused or not.
	lifecycleSQL(t, e, `DELETE FROM bot_task WHERE task_id=$1`, id)
	lifecycleSQL(t, e, `UPDATE session SET payload=payload-'pendingTransition' WHERE bot_id=$1`, manager)
	qid, actions = card()
	if !slices.Contains(actions, "master") {
		t.Fatalf("a task without a managing bot offers its project's PM as master, got %v", actions)
	}
	answer(qid, master)
	if bot := queuedTo("stall-master:" + qid); bot != manager {
		t.Fatalf("Master investigates queued to %s, want the project's own PM %s before the duty bots", bot, manager)
	}

	// Nobody to diagnose and no master: Cancel stays alone.
	lifecycleSQL(t, e, `UPDATE bot SET tombstoned_at=now()`)
	if got := choices("diagnose", "master", "cancel"); !slices.Equal(got, []string{"cancel"}) {
		t.Fatalf("Cancel must stay alone, got %v", got)
	}
}

func cardActions(t *testing.T, e *testCoordEnv, qid string) []string {
	t.Helper()
	var raw []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qid).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var d workStallDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d.Actions
}
