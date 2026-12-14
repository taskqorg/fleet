package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A newer review placement failure must neither create a worker stall nor hide a primary start failure.
func TestWorkStallSelectsPrimaryAttempt(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, primaryState, reviewPayload string
		parented, directorStarted         bool
	}{
		{"managed review beside running writer", "running", `{"role":"reviewer","preset":"review","reviewChoice":"codex","access":"read","branch":false}`, true, false},
		{"same-task child without review metadata", "running", `{}`, true, false},
		{"legacy parentless role beside running writer", "running", `{"role":"reviewer","access":"read","branch":false}`, false, false},
		{"legacy primary start failure beside parentless review preset", "failed", `{"preset":"review","access":"read","branch":false}`, false, false},
		{"director-started primary failure beside newer review", "failed", `{"reviewChoice":"auto","access":"read","branch":false}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, primary := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, primary, tc.primaryState)
			if tc.directorStarted {
				director := newID()
				lifecycleTask(t, e, newID(), newID(), director, "running")
				lifecycleSQL(t, e, `UPDATE execution SET parent_execution_id=$2 WHERE id=$1`, primary, director)
			}
			if tc.primaryState == "failed" {
				lifecycleSQL(t, e, `UPDATE execution SET started_at=NULL,ended_at=now() WHERE id=$1`, primary)
			}
			var parent *string
			if tc.parented {
				parent = &primary
			}
			reviewSession, review := newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,payload) VALUES($1,$2,$3)`, reviewSession, task, tc.reviewPayload)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,parent_execution_id,ended_at)
				VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,now())`, review, task, reviewSession, parent)

			var signals []db.TaskStallSignalsRow
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				signals, err = q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(time.Now(), &task))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if tc.primaryState == "running" {
				if len(signals) != 0 {
					t.Fatalf("running writer has a stall: %+v", signals)
				}
			} else if len(signals) != 1 || signals[0].ExecutionID != primary || signals[0].Blocker != "start" ||
				signals[0].Reason != "The worker failed to start" || signals[0].RecoveryKind != "run_failed" {
				t.Fatalf("want primary start failure for %s, got %+v", primary, signals)
			}
		})
	}
}

func TestAwaitingRecoveryWorkStall(t *testing.T) {
	e := openTestCoordinator(t, false)
	const manager = "d1111111-2222-4333-8444-555555555555"
	for _, id := range []string{manager, "d2222222-2222-4333-8444-555555555555"} {
		settings := doc{"name": id, "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}
		if id != manager {
			settings["duty"] = doc{"problems": doc{"system": true}}
		}
		e.opInto(t, "bot_settings_save", doc{"botId": id, "projectId": "specq", "baseRevision": 0, "settings": settings}, e.ownerHeaders(), &doc{})
	}
	id, run := newID(), newID()
	lifecycleTask(t, e, id, newID(), run, "cancelled")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id)
	lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by)
		VALUES($1,$2,'specq','managed',$3)`, manager, id, testOwnerEmail)
	var blockedCode string
	for _, child := range []struct{ title, state, project string }{
		{"Open dependent", "queued", "specq"}, {"Completed dependent", "completed", "specq"}, {"Other project dependent", "queued", "fleet"},
	} {
		childID := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id) VALUES($1,$2,$3,$4)`, childID, child.title, child.state, child.project)
		lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,project_id,kind) VALUES($1,$2,$3,'blocks')`, childID, id, child.project)
		if child.title == "Open dependent" {
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, childID).Scan(&blockedCode); err != nil {
				t.Fatal(err)
			}
		}
	}
	const refusal = "The retained execution requires operator review before retry."
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, task, run, "", refusal, recoveryRetryRefused)
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(taskIdleInterval() + time.Hour)
	audit := func() {
		t.Helper()
		if err := auditTaskLiveness(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
	}
	checkStage := func(want string) db.Problem {
		t.Helper()
		var p db.Problem
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			p, err = q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "stalled"))
			return err
		}); err != nil || deref(p.StallStage) != want {
			t.Fatalf("want %s stall, got %s (%v)", want, deref(p.StallStage), err)
		}
		return p
	}
	for _, tc := range []struct{ name, start, finish string }{
		{"active run", "UPDATE execution SET state='running' WHERE task_id=$1", "UPDATE execution SET state='cancelled' WHERE task_id=$1"},
		{"pending wake", "INSERT INTO task_wake(id,kind,source_id,task_id) VALUES('fixture-wake','task',$1,$1)", "UPDATE task_wake SET disposition='settled' WHERE task_id=$1"},
		{"human decision", "INSERT INTO question(id,kind,task_id,text) VALUES('fixture-question','operator_decision',$1,'Waiting for a person')", "UPDATE question SET state='withdrawn' WHERE task_id=$1"},
	} {
		lifecycleSQL(t, e, tc.start, id)
		audit()
		var stalls int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE data->>'taskId'=$1 AND stall_since IS NOT NULL`, id).Scan(&stalls); err != nil || stalls != 0 {
			t.Fatalf("%s should carry the task: found %d stalls (%v)", tc.name, stalls, err)
		}
		lifecycleSQL(t, e, tc.finish, id)
	}
	audit()
	p := checkStage("manager")
	if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
	admitted := checkStage("manager")
	if admitted.StallPassID == nil {
		t.Fatal("expected one manager pass")
	}
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id) VALUES('temporary-reconcile','task',$1,$1)`, id)
	if err := auditWorkStalls(e.ctx, e.app, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if current := checkStage("manager"); current.Reopened != admitted.Reopened ||
		deref(current.StallPassID) != *admitted.StallPassID {
		t.Fatal("a temporary reducer wake restarted duty on the same stall")
	}
	lifecycleSQL(t, e, `UPDATE task_wake SET disposition='settled' WHERE id='temporary-reconcile'`)
	var evidence workStallEvidence
	if err := lenientDecode(p.Data, &evidence); err != nil || !strings.Contains(p.Text, refusal) ||
		!strings.Contains(p.Text, blockedCode) || !slices.Equal(evidence.BlockedTaskCodes, []string{blockedCode}) {
		t.Fatalf("wrong recovery or dependency evidence: %s / %s (%v)", p.Text, p.Data, err)
	}
	for i, stage := range []string{"system", "diagnosis"} {
		if err := auditWorkStalls(e.ctx, e.app, now.Add(time.Duration(i+1)*(workStallPassWindow+time.Second))); err != nil {
			t.Fatal(err)
		}
		p = checkStage(stage)
	}
	assertFocusedStallDiagnosis(t, e, p)
	assertTaskRecoveryProblem(t, e, id, recoveryRetryRefused, refusal)
}

// A blocked start gets one automatic continuation without verified progress,
// then goes to its manager, HAL0 and focused diagnosis. Existing owner cards
// still support authorized recovery controls and idempotent answers.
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
	const reason = "Blocked start: fixture SHA-256 1234567890"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq',title='Verify the workspace',code=NULL WHERE id=$1`, id)
	lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, sid)
	const chat int64 = 918088 // invented
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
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
	pass(0)
	var automatic string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM task_recovery WHERE task_id=$1 AND turns=1`, id).Scan(&automatic); err != nil || automatic == run {
		t.Fatalf("missing automatic continuation: %q (%v)", automatic, err)
	}
	var stalls int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND data->>'taskId'=$1`, id).Scan(&stalls); err != nil || stalls != 0 {
		t.Fatalf("automatic continuation left %d open Problems (%v)", stalls, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='confirmed',started_at=NULL,ended_at=now(),
	  data=data||jsonb_build_object('report',jsonb_build_object('outcome','failed','summary',$2::text)) WHERE id=$1`, automatic, reason)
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
	// The refused automatic retry travels with the stall to its next actor.
	if index < 0 || live.Stalls[index].Reason != reason+" Automatic retry refused: The same blocker was already retried without new verified progress" ||
		live.Stalls[index].Since != first.StallSince.UnixMilli() {
		t.Fatalf("Live missing blocked start and onset: %+v", live.Stalls)
	}
	pass(time.Minute)
	complete(problem("manager", manager))
	pass(2 * time.Minute)
	system := problem("system", hal0)
	const dutyNote = "The workspace needs an owner decision."
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": problemCode(system.Seq), "phase": "watching"}, headers); status != 409 {
		t.Fatalf("task recovery accepted watching: %d %s", status, body)
	}
	e.opInto(t, "problem_update", doc{"id": problemCode(system.Seq), "note": dutyNote}, headers, &doc{})
	complete(system)
	pass(3 * time.Minute)
	focused := problem("diagnosis", hal0)
	assertFocusedStallDiagnosis(t, e, focused)
	complete(focused)
	pass(4 * time.Minute)
	if again := problem("diagnosis", hal0); deref(again.StallPassID) != deref(focused.StallPassID) {
		t.Fatalf("the focused diagnosis replayed: %+v", again)
	}
	assertFocusedStallDiagnosis(t, e, problem("diagnosis", hal0))

	// Exercise the retained card flow as if an earlier coordinator had already
	// moved this incident to its owner stage.
	legacyOwnerStage := func(p db.Problem) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return workStallStage(q, p.ID, deref(p.ProjectID), nil, "owner", *p.StallSince, now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	legacyOwnerStage(focused)
	owner := problem("owner", hal0)
	legacyWait := deref(owner.QuestionID)
	const wait = "Продолжить ждать"
	lifecycleSQL(t, e, `UPDATE question SET options=jsonb_build_array($2::text, 'Отменить задачу'), data=data||'{"stallActions":["wait","cancel"]}',
		state='answered',answer=$2,answered_at=now(),answered_by=$3 WHERE id=$1`, legacyWait, wait, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox (id, chat_id, kind, text, state, sent_at)
		VALUES ('qp:' || $1, $2, 'text', 'Legacy wait card', 'sent', now())`, legacyWait, chat)
	lifecycleSQL(t, e, `UPDATE problem SET question_id=NULL WHERE id=$1`, owner.ID)
	pass(4 * time.Minute)
	owner = problem("owner", hal0)
	pass(4 * time.Minute)
	if owner.QuestionID == nil || *owner.QuestionID == legacyWait || deref(problem("owner", hal0).QuestionID) != *owner.QuestionID {
		t.Fatal("the legacy wait did not yield exactly one actionable owner escalation")
	}
	var card string
	var options []byte
	const retry = "Повторить запуск"
	const diagnose = "Диагностировать и починить причину"
	const cancel = "Отменить задачу"
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text,options FROM question WHERE state='open'
	 AND addressed_to=$1 AND id=$2`, testOwnerEmail, *owner.QuestionID).Scan(&card, &options); err != nil ||
		!strings.HasPrefix(card, code+" Verify the workspace. Не удалось запустить исполнителя.") ||
		strings.Contains(card, reason) ||
		!slices.Equal(tgChoices(options), []string{retry, diagnose, cancel}) {
		t.Fatalf("owner inbox text=%q options=%s: %v", card, options, err)
	}
	// Both views project only the addressed card's typed actions, even when its answers are localized.
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, headers, &live)
	wantRecovery := []contract.WorkStallChoice{
		{Action: "retry", Answer: retry}, {Action: "diagnose", Answer: diagnose}, {Action: "cancel", Answer: cancel},
	}
	findRecovery := func(rows []contract.WorkStallRecovery) contract.WorkStallRecovery {
		for _, row := range rows {
			if row.DecisionId == *owner.QuestionID {
				return row
			}
		}
		return contract.WorkStallRecovery{}
	}
	var home contract.HomeViewReply
	e.opInto(t, "home_view", doc{"projectIds": []string{"specq"}}, headers, &home)
	for _, rows := range [][]contract.WorkStallRecovery{live.Recovery, home.Recovery} {
		item := findRecovery(rows)
		if item.TaskCode != code || item.Title != "Verify the workspace" || !slices.Equal(item.Choices, wantRecovery) {
			t.Fatalf("wrong recovery choices: %+v", item)
		}
	}
	live = contract.WorkStallsViewReply{}
	e.opInto(t, "work_stalls_view", doc{"excludeProjectIds": []string{"specq"}}, headers, &live)
	if len(live.Recovery) != 0 {
		t.Fatalf("ignored project leaked recovery actions: %+v", live.Recovery)
	}
	lifecycleSQL(t, e, `UPDATE question SET options=jsonb_build_array($2::text,$3::text),
		data=data||'{"stallActions":["diagnose","cancel"]}' WHERE id=$1`, *owner.QuestionID, diagnose, cancel)
	live = contract.WorkStallsViewReply{}
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, headers, &live)
	if item := findRecovery(live.Recovery); !slices.Equal(item.Choices, wantRecovery[1:]) {
		t.Fatalf("unavailable retry leaked into recovery actions: %+v", item)
	}
	lifecycleSQL(t, e, `UPDATE question SET options=$2::jsonb,
		data=data||'{"stallActions":["retry","diagnose","cancel"]}' WHERE id=$1`, *owner.QuestionID, options)
	operator := e.ownerHeaders()
	operator["X-Fleet-Person"] = "agents@trial.test"
	live = contract.WorkStallsViewReply{}
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{"specq"}}, operator, &live)
	if len(live.Stalls) == 0 || len(live.Recovery) != 1 {
		t.Fatalf("project writer should see the stall and its actions: %+v", live)
	}
	lifecycleSQL(t, e, `UPDATE question SET addressed_to=NULL WHERE id=$1`, *owner.QuestionID)
	home = contract.HomeViewReply{}
	e.opInto(t, "home_view", doc{"projectIds": []string{"specq"}}, headers, &home)
	if len(home.Recovery) != 1 {
		t.Fatalf("the routing addressee changed recovery eligibility: %+v", home.Recovery)
	}
	lifecycleSQL(t, e, `UPDATE question SET addressed_to=$2 WHERE id=$1`, *owner.QuestionID, testOwnerEmail)
	// Existing stall recovery remains visible on the web. Generic operational
	// stalls may no longer open or resend a Telegram owner card.
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	write := func(action func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{telegramWatchLock}, action); err != nil {
			t.Fatal(err)
		}
	}
	checkAt := now.Add(10 * time.Minute)
	write(func(q *Request) error { return telegramWatchStallsUnavailable(q, checkAt) })
	write(func(q *Request) error { return telegramCheckDecisionDelivery(q, checkAt) })
	var attempted bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM telegram_outbox WHERE id LIKE 'qp:' || $1 || '%')
		OR EXISTS (SELECT 1 FROM problem p JOIN question q ON p.cause='telegram-card:' || q.code WHERE q.id=$1)`,
		*owner.QuestionID).Scan(&attempted); err != nil || attempted {
		t.Fatalf("generic stall produced an owner delivery attempt: %t (%v)", attempted, err)
	}
	qid := *owner.QuestionID
	machine := siteAgentsTestHeaders(t, e)
	for _, op := range []string{"question_answer", "questions_answer"} {
		e.opInto(t, op, doc{"questionId": qid, "answer": diagnose}, machine, &doc{})
	}
	var diagnoses int
	var manualDiagnosis *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), max(x.id) FROM message m JOIN execution x ON x.id=m.execution_id
		WHERE m.request_id=$1 AND x.bot_id=$2 AND m.text LIKE '%diagnosis and repair%'`, "stall-diagnose:"+qid, hal0).Scan(&diagnoses, &manualDiagnosis); err != nil || diagnoses != 1 {
		t.Fatalf("diagnose admitted %d duty turns (%v)", diagnoses, err)
	}
	closeAndEscalate := func() {
		t.Helper()
		write(func(q *Request) error { return problemsCloseIDs(q, []string{owner.ID}, "cleared") })
		pass(5 * time.Minute)
		pass(6 * time.Minute)
		complete(problem("manager", manager))
		pass(7 * time.Minute)
		complete(problem("system", hal0))
		pass(8 * time.Minute)
		p := problem("diagnosis", hal0)
		if manualDiagnosis != nil {
			if p.StallPassID != nil || p.QuestionID != nil {
				t.Fatalf("the busy Problem conversation admitted a diagnosis or escalated: %+v", p)
			}
			complete(db.Problem{StallPassID: manualDiagnosis})
			manualDiagnosis = nil
			pass(8 * time.Minute)
			p = problem("diagnosis", hal0)
		}
		assertFocusedStallDiagnosis(t, e, p)
		complete(p)
		legacyOwnerStage(p)
	}
	closeAndEscalate()
	if problem("owner", hal0).QuestionID != nil {
		t.Fatal("answer did not suppress a new card for the same stall after reopening the Problem")
	}
	checkEscalationConflict := func(questionID string, linked bool, nextAction string) {
		t.Helper()
		p := problem("owner", hal0)
		var questionCode string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id=$1`, questionID).Scan(&questionCode); err != nil {
			t.Fatal(err)
		}
		var link *string
		if linked {
			link = &questionID
		}
		lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$2,question_id=$3 WHERE id=$1`, p.ID, hal0, link)
		q := &Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + *focused.StallPassID}
		_, err := e.app.runOp(q, "problem_escalate", jsonBytes(doc{
			"id": problemCode(p.Seq), "kind": "product", "text": "Choose the workspace baseline.",
		}), nil)
		var conflict *HTTPError
		if !errors.As(err, &conflict) || conflict.Code != 409 ||
			!strings.Contains(conflict.Msg, questionCode) || !strings.Contains(conflict.Msg, nextAction) {
			t.Fatalf("stall conflict should name %s and explain the next action, got %v", questionCode, err)
		}
		lifecycleSQL(t, e, `UPDATE problem SET question_id=NULL WHERE id=$1`, p.ID)
	}
	checkEscalationConflict(qid, false, "Read the recorded answer")
	lifecycleSQL(t, e, `UPDATE question SET data=data-'stallKey'-'stallActions' WHERE id=$1`, qid)
	closeAndEscalate()
	if problem("owner", hal0).QuestionID != nil {
		t.Fatal("a legacy answer did not suppress a repeat of the same stall")
	}
	newFailure := func() string {
		t.Helper()
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,session_id,directed_by,ended_at,data)
		 VALUES($1,'agent_run','failed','confirmed',$2,'specq',$3,$4,now(),'{"report":{"outcome":"failed"}}')`, run, id, sid, testOwnerEmail)
		closeAndEscalate()
		p := problem("owner", hal0)
		if p.QuestionID == nil || *p.QuestionID == qid {
			t.Fatal("a new failed run did not get its own escalation")
		}
		return *p.QuestionID
	}
	qid = newFailure()
	write(func(q *Request) error { return questionsWithdraw(q, []string{qid}) })
	closeAndEscalate()
	if problem("owner", hal0).QuestionID != nil {
		t.Fatal("withdrawal did not suppress a new card for the same stall after reopening the Problem")
	}
	newerAnswer := newID()
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,task_id,text,options,asked_by,state,answer,data)
		SELECT $2,kind,project_id,task_id,text,options,asked_by,'answered',$3,data FROM question WHERE id=$1`, qid, newerAnswer, diagnose)
	checkEscalationConflict(newerAnswer, false, "Read the recorded answer")
	checkEscalationConflict(qid, true, "was withdrawn. Recheck the current Problem and question history")
	qid = newFailure()
	for range 2 {
		e.opInto(t, "question_answer", doc{"questionId": qid, "answer": retry}, headers, &doc{})
	}
	var admitted int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM message WHERE session_id=$1 AND request_id LIKE 'recover:%'`, sid).Scan(&admitted); err != nil || admitted != 2 {
		t.Fatalf("retry admitted %d task continuations (%v)", admitted, err)
	}

	lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='confirmed',ended_at=now()
	  WHERE id=(SELECT execution_id FROM task_recovery WHERE task_id=$1)`, id)
	qid = newFailure()
	e.opInto(t, "question_answer", doc{"questionId": qid, "answer": cancel}, headers, &doc{})
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, id).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("cancel did not cancel the task: %q (%v)", state, err)
	}
	pass(9 * time.Minute)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id=$1`, qid).Scan(&state); err != nil || state != "answered" {
		t.Fatalf("cancel choice lost its answer: %q (%v)", state, err)
	}
}

func assertFocusedStallDiagnosis(t *testing.T, e *testCoordEnv, p db.Problem) {
	t.Helper()
	var subject, prompt, bot string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT s.subject, m.text, x.bot_id
		FROM execution x JOIN session s ON s.id=x.session_id JOIN message m ON m.execution_id=x.id
		WHERE x.id=$1 AND m.request_id=$2`, p.StallPassID, fmt.Sprintf("stall:%s:%d:diagnosis", p.ID, p.Reopened)).Scan(&subject, &prompt, &bot)
	if err != nil || subject != problemSubject(p.ID) || bot != deref(p.OwnerBotID) ||
		!strings.Contains(prompt, problemCode(p.Seq)) || !strings.Contains(prompt, "problem_recover") {
		t.Fatalf("wrong diagnosis subject=%q bot=%q prompt=%q (%v)", subject, bot, prompt, err)
	}
	var cards int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question
		WHERE state='open' AND data->>'problemId'=$1`, p.ID).Scan(&cards); err != nil || cards != 0 || p.QuestionID != nil {
		t.Fatalf("focused diagnosis has an owner card (%d, %v)", cards, err)
	}
}

func TestWorkStallKeepsOpenHumanQuestionAsOnlyDecision(t *testing.T) {
	e := openTestCoordinator(t, false)
	const taskID, questionID = "waiting-human", "waiting-human-question"
	now := time.Now()
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by)
		VALUES ($1,'hello-world','Approve restricted access','waiting','question','site-agents')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,options,data,asked_at)
		VALUES ($1,'operator_decision','hello-world',$2,'Approve the project account','["approved","declined"]','{"blocker":"access"}',$3)`,
		questionID, taskID, now.Add(-31*time.Minute))

	pass := func(at time.Time) {
		t.Helper()
		if err := auditWorkStalls(e.ctx, e.app, at); err != nil {
			t.Fatal(err)
		}
	}
	pass(now)
	pass(now.Add(26 * time.Minute))
	pass(now.Add(27 * time.Minute))

	var kind, stage string
	var linked *string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'stallKind', stall_stage, question_id
		FROM problem WHERE data->>'taskId'=$1 AND state='open'`, taskID).Scan(&kind, &stage, &linked)
	if err != nil || kind != "question" || stage != "system" || linked != nil {
		t.Errorf("want visible question stall without second decision, got kind=%q stage=%q linked=%q, error=%v", kind, stage, deref(linked), err)
	}
	var originalOpen bool
	var decisions int
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		EXISTS (SELECT 1 FROM question WHERE id=$1 AND state='open'),
		(SELECT count(*) FROM question WHERE data->'stallKey'->>'TaskID'=$2 AND state='open')`, questionID, taskID).
		Scan(&originalOpen, &decisions)
	if err != nil || !originalOpen || decisions != 0 {
		t.Fatalf("want only original question open, got original=%t recovery=%d, error=%v", originalOpen, decisions, err)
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

// Installed delivery clears an existing pre-merge signal and prevents reopening it.
func TestWorkStallAuditSupersedesPreMergeStall(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, kind := range []string{"blocked", "idle"} {
		t.Run(kind, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			now := time.Now().UTC()
			pr := installedRecoveryTestPR(sid, now.Add(-time.Hour).Truncate(time.Second))
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3,data='{"report":{"outcome":"failed"}}' WHERE id=$1`, run, project, now.Add(-2*time.Hour))
			cause := "stalled"
			if kind == "blocked" {
				cause = "worker_incomplete"
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := recordWorkStall(q, now, now.Add(-30*time.Minute), project, "Invented pre-merge stall", workStallEvidence{
					TaskID: id, ExecutionID: run, Kind: kind, RecoveryKind: cause, Reason: "Invented incomplete work",
				}); err != nil {
					return err
				}
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, task, pr)
			}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
					t.Fatal(err)
				}
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE cause=$1 ORDER BY seq DESC LIMIT 1`,
				taskRecoveryCause(id, cause)).Scan(&state); err != nil || state != "closed" {
				t.Fatalf("stall state = %q, error = %v", state, err)
			}
		})
	}
}

// Requirement: Live can read stalls with production-sized execution history.
// Risk: finding the latest attempt for each open task scans unrelated agent runs.
func TestWorkStallsViewProductionHistory(t *testing.T) {
	e := openTestCoordinator(t, false)
	// PDS18 had about 134,000 executions, including 19,000 agent runs, at the incident.
	lifecycleSQL(t, e, `
		SET CONSTRAINTS ALL IMMEDIATE;
		ALTER TABLE task DISABLE TRIGGER USER;
		ALTER TABLE session DISABLE TRIGGER USER;
		ALTER TABLE execution DISABLE TRIGGER USER;
		INSERT INTO task(id, title, state)
		SELECT 'scale-task-' || n, 'Scale', CASE WHEN n <= 8 THEN 'in_progress' ELSE 'completed' END::task_state
		FROM generate_series(1, 1210) n;
		INSERT INTO session(id, task_id)
		SELECT 'scale-session-' || n, 'scale-task-' || (1 + (n - 1) % 1210)
		FROM generate_series(1, 5163) n;
		INSERT INTO execution(id, kind, state, task_id, session_id, updated_at)
		SELECT 'scale-open-' || n, 'agent_run', 'preparing',
		       CASE WHEN n % 2 = 0 THEN 'scale-task-' || n END,
		       'scale-session-' || n, now() - interval '1 hour'
		FROM generate_series(1, 8) n;
		INSERT INTO execution(id, kind, state, task_id, session_id)
		SELECT 'scale-history-' || n, CASE WHEN n <= 19228 THEN 'agent_run' ELSE 'tool_run' END::execution_kind,
		       'succeeded', CASE WHEN n BETWEEN 14243 AND 19228 OR n > 95600
		                         THEN 'scale-task-' || (9 + n % 1202) END,
		       'scale-session-' || (9 + n % 1202)
		FROM generate_series(1, 133832) n;
		ALTER TABLE execution ENABLE TRIGGER USER;
		ALTER TABLE session ENABLE TRIGGER USER;
		ALTER TABLE task ENABLE TRIGGER USER;
		ANALYZE execution;
		ANALYZE session;
		ANALYZE task;
	`)
	err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		probe := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		rows, err := db.New(probe).WorkStallsView(q.ctx(), db.WorkStallsViewParams{
			Include: []string{}, Exclude: []string{},
			DispatchWaitSecs: executionDispatchWaitLimit.Seconds(), WaitingSecs: executionSilentLimit.Seconds(),
		})
		if err != nil {
			return err
		}
		if len(rows) != 8 {
			t.Fatalf("want stalls for all eight directly or indirectly linked attempts, got %d", len(rows))
		}
		stmt := probe.by[probe.order[0]]
		plan, err := explainOne(q, stmt.sql, stmt.args)
		if err != nil {
			return err
		}
		if line := strings.LastIndex(plan, "Execution Time:"); line >= 0 {
			t.Log(plan[line:])
		}
		if !strings.Contains(plan, "Index Cond: (task_id = ") ||
			!strings.Contains(plan, "Index Cond: (session_id = ") {
			t.Errorf("stall view must look up attempts by task or session:\n%s", plan)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An open bot-addressed question already routes the stalled task's prerequisite:
// the owner gets no second generic card. An idle task without one still does.
func TestIdleStallReusesBotRoutedQuestion(t *testing.T) {
	for _, routed := range []bool{true, false} {
		e := openTestCoordinator(t, false)
		id, run := newID(), newID()
		lifecycleTask(t, e, id, newID(), run, "cancelled")
		lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting recovery' WHERE id=$1`, id)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return taskRecoveryProblem(q, task, run, "", "needs a member", recoveryRetryRefused)
		}); err != nil {
			t.Fatal(err)
		}
		if err := auditTaskLiveness(e.ctx, e.app, time.Now().Add(taskIdleInterval()+time.Hour)); err != nil {
			t.Fatal(err)
		}
		if routed {
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,addressed_to)
				VALUES('routed-q','agent_question','specq',$1,'Installed check needs a member','agent','bot:pm')`, id)
		}
		var p db.Problem
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			p, err = q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "stalled"))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var card string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
			card, err = askWorkStallDecision(q, p, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if routed == (card != "") {
			t.Errorf("routed=%t: unexpected owner card %q", routed, card)
		}
	}
}

// Reads and the answer guard share one premise check, so a card whose Problem
// lost its stall (or whose system episode moved on) advertises no action.
func TestStallPremiseCurrent(t *testing.T) {
	since := time.Now()
	key := &workStallKey{Kind: "system", SystemIncident: "p1", SystemEpisode: 2}
	cases := []struct {
		name string
		p    db.Problem
		d    workStallDecision
		want bool
	}{
		{"current", db.Problem{ID: "p1", Reopened: 2, StallSince: &since}, workStallDecision{Key: key}, true},
		{"cleared stall", db.Problem{ID: "p1", Reopened: 2}, workStallDecision{Key: key}, false},
		{"new episode", db.Problem{ID: "p1", Reopened: 3, StallSince: &since}, workStallDecision{Key: key}, false},
		{"other incident", db.Problem{ID: "p2", Reopened: 2, StallSince: &since}, workStallDecision{Key: key}, false},
		{"task stall", db.Problem{ID: "p3", StallSince: &since}, workStallDecision{Key: &workStallKey{Kind: "idle"}}, true},
		{"no key", db.Problem{ID: "p3", StallSince: &since}, workStallDecision{}, false},
	}
	for _, c := range cases {
		if got := stallPremiseCurrent(c.p, c.d); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// A card whose Problem lost its stall can never be answered; the stale-decision
// audit withdraws it with a recorded reason while a current card stays open.
func TestStaleDecisionAuditWithdrawsClearedStallCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	task := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,'Open work','in_progress','hello-world',$2)`, task, testOwnerEmail)
	seed := func(since any) string {
		problem, card := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','hello-world','Invented stall','["Cancel task"]','fleet',$2,
				jsonb_build_object('problemId',$3::text,'stallEscalation',true,'escalation','work-stall',
					'stallKey',jsonb_build_object('TaskID',$4::text,'Kind','idle')))`, card, testOwnerEmail, problem, task)
		lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,question_id,stall_since,stall_stage)
			VALUES($1,'hello-world',$2,'work-stall','Invented stall',jsonb_build_object('taskId',$3::text,'stallKind','idle'),$4,$5,'owner')`,
			problem, "invented:"+problem, task, card, since)
		return card
	}
	stale, current := seed(nil), seed(time.Now())
	if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	state := func(id string) (s string) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return
	}
	if got := state(stale); got != "withdrawn" {
		t.Errorf("stale card is %s", got)
	}
	if got := state(current); got != "open" {
		t.Errorf("current card is %s", got)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='question:'||$1
		AND payload->>'reason'='The work stall is no longer current'`, stale).Scan(&n); err != nil || n != 1 {
		t.Errorf("withdrawal audits = %d (%v)", n, err)
	}
}

// Stale or non-authoritative failed attempts must neither open nor retain a
// last-worker-failed owner card after a newer succeeded execution, while
// genuine latest-run failures, holds and recovery_exhausted copy stay accurate.
func TestWorkStallUsesCurrentWorkerOutcome(t *testing.T) {
	e := openTestCoordinator(t, false)
	const dutyBot = "d3333333-2222-4333-8444-555555555555"
	e.opInto(t, "bot_settings_save", doc{
		"botId": dutyBot, "projectId": "specq", "baseRevision": 0,
		"settings": doc{
			"name": "Duty", "purpose": "fixture", "profileId": "pm",
			"instructions": "fixture", "soul": "fixture",
			"duty": doc{"problems": doc{"system": true}},
		},
	}, e.ownerHeaders(), &doc{})

	insertExec := func(task, session, id, state string, started bool, data string) {
		t.Helper()
		var startedAt any
		if started {
			startedAt = time.Now().Add(-2 * time.Minute)
		}
		if data == "" {
			data = `{}`
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,started_at,ended_at,data)
			VALUES($1,'agent_run',$2,'confirmed',$3,$4,'specq',$5,now(),$6::jsonb)`, id, state, task, session, startedAt, data)
	}
	seedBlockedProblem := func(task, execID string) db.Problem {
		t.Helper()
		pid := newID()
		since := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
		lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage)
			VALUES($1,'specq',$2,'task-recovery','Failed worker',
				jsonb_build_object('taskId',$3::text,'executionId',$4::text,'stallKind','blocked','blocker','failed','reason','The last worker execution failed'),
				$5,'owner')`,
			pid, taskRecoveryCause(task, "run_failed"), task, execID, since)
		var p db.Problem
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			p, err = q.db().ProblemGet(q.ctx(), pid)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	readSignals := func(task string) []db.TaskStallSignalsRow {
		t.Helper()
		var signals []db.TaskStallSignalsRow
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			signals, err = q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(time.Now(), &task))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return signals
	}

	t.Run("failed then succeeded neither opens nor retains a last-worker-failed card", func(t *testing.T) {
		task, session, failedExec, succeededExec := newID(), newID(), newID(), newID()
		lifecycleTask(t, e, task, session, failedExec, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, task)
		lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
		lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, failedExec)
		insertExec(task, session, succeededExec, "succeeded", true, `{}`)

		if signals := readSignals(task); len(signals) != 0 {
			t.Fatalf("stale failed execution raised stall signal: %+v", signals)
		}
		p := seedBlockedProblem(task, failedExec)
		var card string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
			card, err = askWorkStallDecision(q, p, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if card != "" {
			t.Fatalf("stale blocked stall opened owner card %q", card)
		}

		// A previously opened last-worker-failed card must be withdrawn once a newer execution succeeded.
		retainedCard := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','specq','Task. The last worker run failed.','["Diagnose and fix the cause","Cancel task"]','fleet',$2,
				jsonb_build_object('problemId',$3::text,'stallEscalation',true,'escalation','work-stall',
					'stallActions',jsonb_build_array('diagnose','cancel'),
					'stallKey',jsonb_build_object('TaskID',$4::text,'ExecutionID',$5::text,'Kind','blocked','Blocker','failed','State','waiting','WaitReason','awaiting delivery proof (project delivery observer)')))`,
			retainedCard, testOwnerEmail, p.ID, task, failedExec)
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, p.ID, retainedCard)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			cur, err := q.db().ProblemGet(q.ctx(), p.ID)
			if err != nil {
				return err
			}
			return repairLegacyStallCard(q, cur)
		}); err != nil {
			t.Fatal(err)
		}
		var qState, fault string
		var linked *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state, p.question_id, coalesce(p.data->>'cardFault','')
			FROM question q JOIN problem p ON p.id=$2 WHERE q.id=$1`, retainedCard, p.ID).Scan(&qState, &linked, &fault); err != nil {
			t.Fatal(err)
		}
		if qState != "withdrawn" || linked != nil || fault != "" {
			t.Fatalf("stale card after repair: state=%q linked=%v fault=%q, want withdrawn/nil/empty", qState, linked, fault)
		}
	})

	t.Run("succeeded then failed preserves genuine failure and respects hold", func(t *testing.T) {
		task, session, succeededExec, failedExec := newID(), newID(), newID(), newID()
		lifecycleTask(t, e, task, session, succeededExec, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='in_progress',directed_by=$2 WHERE id=$1`, task, testOwnerEmail)
		lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
		lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, succeededExec)
		insertExec(task, session, failedExec, "failed", true, `{}`)

		signals := readSignals(task)
		if len(signals) != 1 || signals[0].StallKind != "blocked" || signals[0].ExecutionID != failedExec || signals[0].Blocker != "failed" {
			t.Fatalf("want genuine blocked failure for %s, got %+v", failedExec, signals)
		}
		p := seedBlockedProblem(task, failedExec)
		// Held task must not open an owner card.
		lifecycleSQL(t, e, `UPDATE task SET held_by=$2 WHERE id=$1`, task, testOwnerEmail)
		var heldCard string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
			heldCard, err = askWorkStallDecision(q, p, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if heldCard != "" {
			t.Fatalf("held task opened owner card %q", heldCard)
		}
		lifecycleSQL(t, e, `UPDATE task SET held_by=NULL WHERE id=$1`, task)

		var card string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
			card, err = askWorkStallDecision(q, p, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if card == "" {
			t.Fatal("genuine latest-run failure did not open an owner card")
		}
		var text string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question WHERE id=$1`, card).Scan(&text); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "The last worker run failed.") {
			t.Fatalf("genuine failure card text = %q, want last-worker-failed wording", text)
		}
	})

	t.Run("technical stall follows the latest worker run, never a detached review", func(t *testing.T) {
		quiet := func(task string) bool {
			t.Helper()
			var got bool
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				got, err = technicalRecoveryStall(q, workStallEvidence{Kind: recoveryExhaustedStall, TaskID: task, OwnerOnlyReason: ownerOnlyNone})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return got
		}
		seed := func(workerState, reviewState string) string {
			task, session, workerExec := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, workerExec, workerState)
			lifecycleSQL(t, e, `UPDATE task SET project_id='specq' WHERE id=$1`, task)
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, workerExec)
			reviewSession := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,payload) VALUES($1,$2,$3,'{"access":"read","branch":false,"role":"reviewer"}'::jsonb)`, reviewSession, task, testOwnerEmail)
			insertExec(task, reviewSession, newID(), reviewState, true, "")
			return task
		}
		if !quiet(seed("succeeded", "failed")) {
			t.Fatal("worker succeeded then review failed must stay technical (no owner card)")
		}
		if quiet(seed("failed", "succeeded")) {
			t.Fatal("worker failed then review succeeded must not be technical")
		}
	})

	t.Run("coordinator path: worker failed then review succeeded opens the card; legacy card withdrawn then typed decision", func(t *testing.T) {
		recovery := func(task, exec string) db.Problem {
			pid := newID()
			since := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
			lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage,owner_bot_id,phase)
				VALUES($1,'specq',$2,'task-recovery','Recovery lease expired',
					jsonb_build_object('taskId',$3::text,'executionId',$4::text,'stallKind','recovery_exhausted','reason','The recovery lease expired'),
					$5,'owner',$6,'new')`, pid, taskRecoveryCause(task, recoveryExhaustedStall), task, exec, since, dutyBot)
			var p db.Problem
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				p, err = q.db().ProblemGet(q.ctx(), pid)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return p
		}
		ask := func(pid string) string {
			t.Helper()
			var card string
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				cur, err := q.db().ProblemGet(q.ctx(), pid)
				if err != nil {
					return err
				}
				card, err = askWorkStallDecision(q, cur, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return card
		}
		prep := func(workerState, reviewState string) (string, string) {
			task, session, workerExec := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, workerExec, workerState)
			lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting delivery proof (project delivery observer)',directed_by=$2 WHERE id=$1`, task, testOwnerEmail)
			lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, workerExec)
			reviewSession := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,payload) VALUES($1,$2,$3,'{"access":"read","branch":false,"role":"reviewer"}'::jsonb)`, reviewSession, task, testOwnerEmail)
			insertExec(task, reviewSession, newID(), reviewState, true, "")
			return task, workerExec
		}
		openCards := func(pid string) (n int) {
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE data->>'problemId'=$1 AND state='open'`, pid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}

		// Worker failed, review succeeded: not technical, one card, repeats add none.
		task, exec := prep("failed", "succeeded")
		p := recovery(task, exec)
		if first := ask(p.ID); first == "" {
			t.Fatal("worker failed then review succeeded must open an owner card")
		}
		ask(p.ID)
		if n := openCards(p.ID); n != 1 {
			t.Fatalf("open cards = %d, want 1 (repeat must not duplicate)", n)
		}

		// Worker succeeded, review failed: technical. A legacy card without stallKey is
		// withdrawn with the marker, repeats stay quiet, and a typed decision then opens one card.
		task, exec = prep("succeeded", "failed")
		p = recovery(task, exec)
		legacy := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','specq','Recovery lease expired','["Diagnose","Cancel"]','fleet',$2,
				jsonb_build_object('problemId',$3::text,'stallEscalation',true,'escalation','work-stall','stallActions',jsonb_build_array('diagnose','cancel')))`,
			legacy, testOwnerEmail, p.ID)
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2,phase='escalated' WHERE id=$1`, p.ID, legacy)
		for i := 0; i < 2; i++ {
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				cur, err := q.db().ProblemGet(q.ctx(), p.ID)
				if err != nil {
					return err
				}
				if err := repairLegacyStallCard(q, cur); err != nil {
					return err
				}
				_, err = askWorkStallDecision(q, cur, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		var kind, phase string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(q.data->'withdrawal'->>'kind',''), p.phase FROM question q, problem p WHERE q.id=$1 AND p.id=$2`, legacy, p.ID).Scan(&kind, &phase); err != nil {
			t.Fatal(err)
		}
		if kind != "technical_recovery" || phase != "stuck" || openCards(p.ID) != 0 {
			t.Fatalf("legacy card: withdrawal=%q phase=%q open=%d, want technical_recovery/stuck/0", kind, phase, openCards(p.ID))
		}
		// A cardless technical stall asked for the owner stage stays stuck in diagnosis for duty.
		task2, exec2 := prep("succeeded", "failed")
		p2 := recovery(task2, exec2)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return workStallStage(q, p2.ID, "specq", nil, "owner", *p2.StallSince, time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		var stage2, phase2 string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT stall_stage, phase FROM problem WHERE id=$1`, p2.ID).Scan(&stage2, &phase2); err != nil ||
			stage2 != "diagnosis" || phase2 != "stuck" || openCards(p2.ID) != 0 {
			t.Fatalf("technical owner stage: stage=%q phase=%q err=%v, want diagnosis/stuck", stage2, phase2, err)
		}
		// A duty decision that reused the generated card in place stays open through repair.
		task3, exec3 := prep("succeeded", "failed")
		p3 := recovery(task3, exec3)
		duty := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','specq','Duty decision','["Yes","No"]','fleet',$2,
				jsonb_build_object('problemId',$3::text,'stallEscalation',true,'escalation','product','stallActions',jsonb_build_array('diagnose','cancel'),
				'stallKey',jsonb_build_object('TaskID',$4::text,'ExecutionID',$5::text,'Kind','recovery_exhausted','State','waiting')))`, duty, testOwnerEmail, p3.ID, task3, exec3)
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, p3.ID, duty)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			cur, err := q.db().ProblemGet(q.ctx(), p3.ID)
			if err != nil {
				return err
			}
			return repairLegacyStallCard(q, cur)
		}); err != nil {
			t.Fatal(err)
		}
		if n := openCards(p3.ID); n != 1 {
			t.Fatalf("duty decision withdrawn by repair: open=%d, want 1", n)
		}
		// The same holds for an explicit only-you decision without a stallKey (duty reused the card in place).
		task4, exec4 := prep("succeeded", "failed")
		p4 := recovery(task4, exec4)
		onlyYou := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','specq','Only you','["Yes","No"]','fleet',$2,
				jsonb_build_object('problemId',$3::text,'stallEscalation',true,'escalation','only-you'))`, onlyYou, testOwnerEmail, p4.ID)
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, p4.ID, onlyYou)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			cur, err := q.db().ProblemGet(q.ctx(), p4.ID)
			if err != nil {
				return err
			}
			return repairLegacyStallCard(q, cur)
		}); err != nil {
			t.Fatal(err)
		}
		if n := openCards(p4.ID); n != 1 {
			t.Fatalf("only-you decision withdrawn by repair: open=%d, want 1", n)
		}
		// The audit moves a typed owner-only stall back to the owner stage.
		lifecycleSQL(t, e, `UPDATE problem SET data=data||'{"ownerOnlyReason":"access"}'::jsonb,stall_stage='owner' WHERE id=$1`, p.ID)
		if card := ask(p.ID); card == "" || openCards(p.ID) != 1 {
			t.Fatalf("typed owner-only decision after withdrawal: card=%q open=%d, want one card", card, openCards(p.ID))
		}
		ask(p.ID)
		if n := openCards(p.ID); n != 1 {
			t.Fatalf("typed repeat opened %d cards, want 1", n)
		}
	})

	t.Run("failed placement attempt after succeeded execution is non-authoritative", func(t *testing.T) {
		task, session, succeededExec := newID(), newID(), newID()
		attemptExec := succeededExec + ":attempt:" + newID()
		lifecycleTask(t, e, task, session, succeededExec, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, task)
		lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
		lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, succeededExec)
		insertExec(task, session, attemptExec, "failed", false, fmt.Sprintf(`{"hostFaultOf":%q,"resumeReplacedBy":%q}`, succeededExec, succeededExec))

		if signals := readSignals(task); len(signals) != 0 {
			t.Fatalf("failed placement attempt raised stall signal: %+v", signals)
		}
		p := seedBlockedProblem(task, attemptExec)
		var card string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) (err error) {
			card, err = askWorkStallDecision(q, p, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if card != "" {
			t.Fatalf("failed placement attempt opened owner card %q", card)
		}
	})

	t.Run("recovery_exhausted after succeeded execution uses recovery copy and repairs false failed card", func(t *testing.T) {
		task, session, succeededExec := newID(), newID(), newID()
		attemptExec := succeededExec + ":attempt:" + newID()
		lifecycleTask(t, e, task, session, succeededExec, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id='specq',state='waiting',wait_reason='awaiting delivery proof (project delivery observer)',directed_by=$2 WHERE id=$1`, task, testOwnerEmail)
		lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, session)
		lifecycleSQL(t, e, `UPDATE execution SET project_id='specq',started_at=now()-interval '5 minutes',ended_at=now()-interval '4 minutes' WHERE id=$1`, succeededExec)
		insertExec(task, session, attemptExec, "failed", false, fmt.Sprintf(`{"hostFaultOf":%q,"resumeReplacedBy":%q}`, succeededExec, succeededExec))

		deadline := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
		lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline) VALUES($1,'specq',$2)`, task, deadline)
		pid := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,'specq',$2,'task-recovery','Recovery lease expired',
				jsonb_build_object('taskId',$3::text,'executionId',$4::text,'stallKind','recovery_exhausted','reason','The 90-minute recovery lease expired without an eligible result. awaiting delivery proof (project delivery observer)'),
				$5,'owner',$6)`,
			pid, taskRecoveryCause(task, recoveryExhaustedStall), task, succeededExec, deadline, dutyBot)

		var tRow db.Task
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
			tRow, err = taskLoad(q, task)
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Both EN and RU card copy must describe expired recovery, not a failed worker run.
		for lang, forbidden := range map[string]string{"en": "last worker run failed", "ru": "завершился ошибкой"} {
			got := workStallCardText(workStallEvidence{Kind: recoveryExhaustedStall, ExecutionID: succeededExec}, tRow, lang)
			if strings.Contains(strings.ToLower(got), forbidden) || got == "" {
				t.Errorf("lang=%s recovery_exhausted card text = %q, must not claim worker failed", lang, got)
			}
		}

		// Seed a legacy false last-worker-failed card (matching Q-FLT-1724) and confirm repair replaces it once.
		falseCard := newID()
		falseText := say("ru", "stall_failed", stallTaskName(tRow))
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,asked_by,addressed_to,data)
			VALUES($1,'operator_decision','specq',$2,'["Диагностировать и починить причину","Отменить задачу"]','fleet',$3,
				jsonb_build_object('problemId',$4::text,'stallEscalation',true,'escalation','work-stall',
					'stallActions',jsonb_build_array('diagnose','cancel'),
					'stallKey',jsonb_build_object('TaskID',$5::text,'ExecutionID',$6::text,'Kind','recovery_exhausted','Blocker','','QuestionID','','SystemIncident','','SystemEpisode',0,'State','waiting','WaitReason','awaiting delivery proof (project delivery observer)','IdleSince',$7::bigint)))`,
			falseCard, falseText, testOwnerEmail, pid, task, succeededExec, deadline.UnixMicro())
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, pid, falseCard)
		// A newer failed detached review (recorded as the lease's execution) is not the worker's outcome.
		reviewSession, reviewExec := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by,payload) VALUES($1,$2,$3,'{"access":"read","branch":false,"role":"reviewer"}'::jsonb)`, reviewSession, task, testOwnerEmail)
		insertExec(task, reviewSession, reviewExec, "failed", true, "")
		lifecycleSQL(t, e, `UPDATE problem SET data=data||jsonb_build_object('executionId',$2::text) WHERE id=$1`, pid, reviewExec)

		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			cur, err := q.db().ProblemGet(q.ctx(), pid)
			if err != nil {
				return err
			}
			return repairLegacyStallCard(q, cur)
		}); err != nil {
			t.Fatal(err)
		}

		var oldState, newCard, newText string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT oldq.state, coalesce(p.question_id,''), coalesce(newq.text,'')
			FROM problem p
			JOIN question oldq ON oldq.id=$2
			LEFT JOIN question newq ON newq.id=p.question_id
			WHERE p.id=$1`, pid, falseCard).Scan(&oldState, &newCard, &newText); err != nil {
			t.Fatal(err)
		}
		// The execution succeeded and the blocker is technical: the false card is
		// withdrawn and no owner card replaces it. The Problem stays visible to duty.
		if oldState != "withdrawn" || newCard != "" {
			t.Fatalf("repair must withdraw the false card without a replacement: oldState=%q newCard=%q", oldState, newCard)
		}
		var open bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state='open' AND stall_stage IS NOT NULL FROM problem WHERE id=$1`, pid).Scan(&open); err != nil || !open {
			t.Fatalf("stall Problem must stay open for duty: open=%v err=%v", open, err)
		}
		// Repeated passes stay quiet (duplicate suppression).
		for i := 0; i < 2; i++ {
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				cur, err := q.db().ProblemGet(q.ctx(), pid)
				if err != nil {
					return err
				}
				return repairLegacyStallCard(q, cur)
			}); err != nil {
				t.Fatal(err)
			}
		}
		var cards int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE data->>'problemId'=$1 AND state='open'`, pid).Scan(&cards); err != nil || cards != 0 {
			t.Fatalf("open owner cards = %d err=%v, want 0", cards, err)
		}
		// A genuine typed owner-only blocker still reaches the owner.
		lifecycleSQL(t, e, `UPDATE problem SET data=data||'{"ownerOnlyReason":"access"}'::jsonb WHERE id=$1`, pid)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			cur, err := q.db().ProblemGet(q.ctx(), pid)
			if err != nil {
				return err
			}
			_, err = askWorkStallDecision(q, cur, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE data->>'problemId'=$1 AND state='open'`, pid).Scan(&cards); err != nil || cards != 1 {
			t.Fatalf("owner-only stall cards = %d err=%v, want 1", cards, err)
		}
	})
}
