package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func TestOwnerQuestionExecutesVisualPromotion(t *testing.T) {
	e := openTestCoordinator(t, false)
	createOwnerActionFixtureProject(t, e)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "running")
	lifecycleSQL(t, e, `UPDATE task SET project_id='fleet', completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task)
	lifecycleSQL(t, e, `UPDATE session SET project_id='fleet' WHERE id=$1`, session)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='fleet' WHERE id=$1`, run)

	const pm = "invented-fleet-pm"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, pm, testOwnerEmail)
	pmSession, pmRun := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, task_id, directed_by, bot_id) VALUES ($1,'fleet',$2,$3,$4)`, pmSession, task, testOwnerEmail, pm)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, task_id, bot_id)
		VALUES ($1,'fleet','agent_run','succeeded',$2,$3,$4)`, pmRun, pmSession, task, pm)
	blocker := newID()
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, execution_id, session_id, text, addressed_to, data)
		VALUES ($1,'operator_decision','fleet',$2,$3,$4,'Visual work was discovered',$5,'{"blocker":"technical"}')`,
		blocker, task, run, session, "bot:"+pm)

	ask := doc{"projectId": "fleet", "taskId": task, "requestId": "invented-visual-promotion", "text": "The visual work needs a design selection.",
		"ownerAction": doc{"kind": promoteVisualImpact, "visualImpact": "visual", "blockerQuestionId": blocker}}
	var card contract.QuestionAskReply
	asPM := func(operation string, args doc) (any, error) {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + pmRun
		return e.app.runOp(q, operation, jsonBytes(args), nil)
	}
	for range 2 {
		reply, err := asPM("question_ask", ask)
		if err != nil {
			t.Fatal(err)
		}
		got := reply.(contract.QuestionAskReply)
		if got.Id == blocker || got.OwnerAction == nil || deref(got.AddressedTo) != testOwnerEmail ||
			!strings.Contains(got.Text, "retires earlier implementation writers") || card.Id != "" && card.Id != got.Id {
			t.Fatalf("typed question or replay was wrong: %+v", got)
		}
		card = got
	}
	args := doc{"questionId": card.Id, "answer": approveVisualPromotion}
	_, err := asPM("questions_answer", args)
	var refusal *HTTPError
	if !asHTTP(err, &refusal) || refusal.Code != 403 {
		t.Fatalf("the asking execution answered its own action: %v", err)
	}
	check := func(wantImpact, wantCard, wantBlocker string, auditCount int) {
		t.Helper()
		var impact, state, sourceState string
		var count int
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.completion_requirements->>'visualImpact', q.state::text, b.state::text,
			(SELECT count(*) FROM audit_log WHERE target='question:'||q.id AND field='ownerAction' AND actor=$4)
			FROM task t, question q, question b WHERE t.id=$1 AND q.id=$2 AND b.id=$3`, task, card.Id, blocker, siteAgentsTestActor).
			Scan(&impact, &state, &sourceState, &count)
		if err != nil || impact != wantImpact || state != wantCard || sourceState != wantBlocker || count != auditCount {
			t.Fatalf("impact=%s, card=%s, blocker=%s, audit=%d, err=%v", impact, state, sourceState, count, err)
		}
	}
	status, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": card.Id, "answer": "ok"}, e.ownerHeaders())
	if status != 400 {
		t.Fatalf("free text accepted: %d %v", status, body)
	}
	status, body = e.callJSON(t, "POST", "/api/ops/questions_answer", args, e.ownerHeaders())
	if status != 409 || !strings.Contains(js(body), "confirmed closure") {
		t.Fatalf("active writer refusal was not returned: %d %v", status, body)
	}
	check("nonvisual", "open", "open", 0)

	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, run)
	var answer contract.QuestionRow
	if _, err := asPM("questions_answer", args); !asHTTP(err, &refusal) || refusal.Code != 403 {
		t.Fatalf("the asking execution passed the fence after the prior writer stopped: %v", err)
	}
	siteHeaders := siteAgentsTestHeaders(t, e)
	e.opInto(t, "questions_answer", args, siteHeaders, &answer)
	if deref(answer.AnsweredBy) != siteAgentsTestActor {
		t.Fatalf("visual action has wrong answer actor: %v", answer.AnsweredBy)
	}
	check("visual", "answered", "withdrawn", 1)
	e.opInto(t, "questions_answer", args, siteHeaders, &answer)
	check("visual", "answered", "withdrawn", 1)

	var retired bool
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM audit_log
		WHERE target='task:'||$1 AND field='designImpactPromotion' AND value->'retiredSessions' ? $2)`, task, session).Scan(&retired)
	if err != nil || !retired {
		t.Fatalf("Earlier writer retirement was not recorded: %t %v", retired, err)
	}
}

func TestFleetTaskCreateRequiresVisualImpact(t *testing.T) {
	e := openTestCoordinator(t, false)
	const title = "Invented Fleet classification fixture"
	for _, requirements := range []doc{nil, {"completionRequirements": nil}, {"completionRequirements": doc{}},
		{"completionRequirements": doc{"visualImpact": ""}}, {"completionRequirements": doc{"visualImpact": "invalid"}}} {
		args := doc{"projectId": "fleet", "title": title}
		for key, value := range requirements {
			args[key] = value
		}
		status, body := e.callJSON(t, "POST", "/api/ops/task_create", args, e.ownerHeaders())
		if status != 400 || !strings.Contains(js(body), "completionRequirements.visualImpact") {
			t.Fatalf("classification refusal = %d %v", status, body)
		}
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task WHERE title=$1", title).Scan(&count); err != nil || count != 0 {
		t.Fatalf("Invalid classifications wrote %d tasks: %v", count, err)
	}

	createOwnerActionFixtureProject(t, e)
	for _, impact := range []string{"nonvisual", "minor-ui", "visual", "unknown"} {
		var created contract.TaskDetail
		e.opInto(t, "task_create", doc{"projectId": "fleet", "title": title, "completionRequirements": doc{"visualImpact": impact}, "held": true}, e.ownerHeaders(), &created)
		if got := designImpactOf(created.CompletionRequirements); got != impact {
			t.Fatalf("classification %s saved as %s", impact, got)
		}
	}
}

func createOwnerActionFixtureProject(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "invented-classification-project", "id": "fleet",
		"content": doc{"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented classification fixture."}}}}, e.ownerHeaders(), &project)
}
