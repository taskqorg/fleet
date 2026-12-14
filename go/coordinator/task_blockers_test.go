package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const blockerProject = "hello-world"

func taskBlockerFixture(t *testing.T, e *testCoordEnv, project, bot, director string, at time.Time) (task, session, run, question string) {
	t.Helper()
	task, session, run, question = newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,directed_by=$3,state='waiting',wait_reason='question' WHERE id=$1`, task, project, director)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,asked_by,asked_at,text,addressed_to,data)
		VALUES ($1,'operator_decision',$2,$3,$4,$5,'execution:'||$5,$6,'Invented CI blocker',$7,'{"blocker":"technical"}')`,
		question, project, task, session, run, at, "bot:"+bot)
	return task, session, run, question
}

func TestTaskBlockerWithdrawalReleasesWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, sameSession := range []bool{false, true} {
		task, session, asker, question := taskBlockerFixture(t, e, blockerProject, "fixture-pm", testOwnerEmail, time.Now())
		otherTask, _, unrelated, _ := taskBlockerFixture(t, e, blockerProject, "fixture-pm", testOwnerEmail, time.Now())
		later := newID()
		lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,session_id,task_id)
			VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4)`, later, blockerProject, session, task)
		reassigned := newID()
		lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,session_id,task_id)
			VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4)`, reassigned, blockerProject, session, otherTask)
		try := func(run string) error {
			return e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
				q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
				_, err := e.app.runOp(q, "questions_withdraw", jsonBytes(doc{"ids": []string{question}, "reason": "CI passed"}), nil)
				return err
			})
		}
		for _, wrong := range []string{unrelated, reassigned} {
			var denied *HTTPError
			if err := try(wrong); !errors.As(err, &denied) || denied.Code != 403 {
				t.Fatalf("unrelated run withdrawal = %v, want 403", err)
			}
		}
		actorID := asker
		if sameSession {
			actorID = later
		}
		if err := try(actorID); err != nil {
			t.Fatal(err)
		}
		if err := try(actorID); err != nil {
			t.Fatal(err)
		}
		runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
		var state, by, why, wait string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,q.data->'withdrawal'->>'actor',
			q.data->'withdrawal'->>'reason',coalesce(t.wait_reason,'') FROM question q JOIN task t ON t.id=q.task_id WHERE q.id=$1`,
			question).Scan(&state, &by, &why, &wait); err != nil || state != "withdrawn" || by != "execution:"+actorID || why != "CI passed" || wait == "question" {
			t.Fatalf("withdrawal = %q %q %q, wait = %q, error = %v", state, by, why, wait, err)
		}
	}
}

func TestTaskBlockerPrerequisiteWaitStaysWithPM(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pm = "fixture-pm"
	const watchReason = "Prerequisite installation is still unverified. The project PM is watching for proof."
	const chat int64 = 918004 // invented
	now := time.Now().UTC().Add(-62 * time.Minute)
	task, _, _, question := taskBlockerFixture(t, e, blockerProject, pm, testOwnerEmail, now)
	lifecycleSQL(t, e, `UPDATE question SET text='Wait for verified prerequisite installation',
		data=data||jsonb_build_object('unansweredReason',$2::text) WHERE id=$1`, question, watchReason)
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	const decision = "invented-owner-decision"
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,addressed_to,asked_at,data)
		VALUES($1,'operator_decision',$2,'Choose the product direction','["A","B"]',$3,$4,'{"humanOnly":true,"escalation":"product"}')`,
		decision, blockerProject, testOwnerEmail, now)

	for _, elapsed := range []time.Duration{31 * time.Minute, 62 * time.Minute} {
		at := now.Add(elapsed)
		if err := auditTaskBlockers(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramCheckDecisionDelivery(q, at)
		}); err != nil {
			t.Fatal(err)
		}
	}

	var got contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &got)
	if got.State != contract.TaskStateWaiting || deref(got.WaitReason) != "question" || len(got.Questions) != 1 ||
		got.Questions[0].State != "open" || deref(got.Questions[0].AddressedTo) != "bot:"+pm ||
		deref(got.Questions[0].UnansweredReason) != watchReason {
		t.Fatalf("prerequisite wait = %s/%s, questions = %+v", got.State, deref(got.WaitReason), got.Questions)
	}
	var technicalCards, ownerCards int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		count(*) FILTER (WHERE id IN ('q:'||$1,'qp:'||$1,'qp:'||$1||':resend')),
		count(*) FILTER (WHERE id='qp:'||$2||':resend')
		FROM telegram_outbox WHERE chat_id=$3`, question, decision, chat).Scan(&technicalCards, &ownerCards); err != nil {
		t.Fatal(err)
	}
	if technicalCards != 0 || ownerCards != 1 {
		t.Fatalf("Telegram cards: technical=%d owner=%d, want 0 and 1", technicalCards, ownerCards)
	}
}

func TestTaskBlockerUnansweredPassAndDeliveryWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "invented-blocker-project"
	const repo = "group/project"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://git.example.test/" + repo + ".git", "forge": "gitlab"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Blocker fixture."}},
	}}, e.ownerHeaders(), &doc{})
	const pm, director = "invented-pm", "invented-director@trial.test"
	const reason = "The retry is outside my authority."
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,'Director',ARRAY['operator'])`, director)
	lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, project)
	lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision) VALUES ($1,$2,$3,1)`, pm, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul)
		VALUES($1,1,'PM','Routing','pm','','')`, pm)

	now := time.Now().UTC()
	task, askingSession, _, question := taskBlockerFixture(t, e, project, pm, director, now)
	botSession, botRun := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,bot_id,subject) VALUES($1,$2,$3,$4,$5)`,
		botSession, project, testOwnerEmail, pm, "task:"+task)
	lifecycleSQL(t, e, `INSERT INTO execution(id,project_id,session_id,bot_id,kind,state,observation,started_at,ended_at,data)
		VALUES ($1,$2,$3,$4,'agent_run','succeeded','confirmed',$5,$6,$7)`,
		botRun, project, botSession, pm, now.Add(time.Second), now.Add(2*time.Second), jsonBytes(doc{"report": doc{"summary": reason}}))
	lifecycleSQL(t, e, `INSERT INTO message(id,project_id,session_id,execution_id,request_id,source,text)
		VALUES($1,$2,$3,$4,$5,'trigger','Invented blocker wake')`, newID(), project, botSession, botRun, "blocker:"+question)

	if err := auditTaskBlockers(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var got contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &got)
	if len(got.Questions) != 1 || deref(got.Questions[0].AddressedTo) != "bot:"+pm ||
		deref(got.Questions[0].UnansweredReason) != reason || !strings.Contains(got.Questions[0].Text, reason) ||
		got.Questions[0].State != "open" || deref(got.WaitReason) != "question" {
		t.Fatalf("task blocker readback = %+v, wait = %q", got.Questions, deref(got.WaitReason))
	}

	// A confirmed merge still wakes the original PM for questions routed under the previous policy.
	legacyTechnicalRoute(t, e, `UPDATE question SET addressed_to=$2,data=data||jsonb_build_object('blockerBot',$3::text)
		WHERE id=$1`, question, director, pm)
	head := strings.Repeat("b", 40)
	pr := deliveryMergedPR{Repo: repo, Number: 116, HeadSHA: head, Branch: "fleet/" + askingSession,
		URL:      "https://git.example.test/" + repo + "/-/merge_requests/116",
		MergedAt: now.Add(time.Minute).Format(time.RFC3339), Stage: string(contract.DeliveryStageMerged)}
	fact, _ := taskBlockerDeliveryFact(pr, deliveryEvidence{})
	repos := map[string]*deliveryRepo{"gitlab:git.example.test/" + repo: {projects: []string{project}, delivered: []deliveryMergedPR{pr}}}
	for range 2 {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return observeTaskDeliveries(q, repos)
		}); err != nil {
			t.Fatal(err)
		}
	}
	var wakes int
	var wakeRun, text string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*)::int,coalesce(min(m.execution_id),''),coalesce(min(m.text),'')
		FROM message m JOIN session s ON s.id=m.session_id WHERE s.bot_id=$1 AND s.subject=$2 AND m.request_id LIKE $3`,
		pm, "task:"+task, "blocker-delivery:"+question+":%").Scan(&wakes, &wakeRun, &text)
	if err != nil || wakes != 1 || wakeRun == "" || !strings.Contains(text, fact) || !strings.Contains(text, pr.URL) {
		t.Fatalf("delivery wake: %d %q %v", wakes, text, err)
	}

	// The earlier PM run cannot use the follow-up's authority. The exact wake can settle.
	withdraw := func(run string) error {
		return e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
			_, err := e.app.runOp(q, "questions_withdraw", jsonBytes(doc{"ids": []string{question}, "reason": "The MR merged"}), nil)
			return err
		})
	}
	var denied *HTTPError
	if err := withdraw(botRun); !errors.As(err, &denied) || denied.Code != 403 {
		t.Fatalf("earlier bot pass withdrawal = %v, want 403", err)
	}
	if err := withdraw(wakeRun); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, now.Add(time.Hour))
	var readback contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &readback)
	if len(readback.Questions) != 1 || readback.Questions[0].State != "withdrawn" || deref(readback.WaitReason) == "question" {
		t.Fatalf("delivery settlement = %+v, wait = %q", readback.Questions, deref(readback.WaitReason))
	}
}

func TestTaskBlockerPreviouslyRoutedDirectorCanAnswer(t *testing.T) {
	e := openTestCoordinator(t, false)
	const director = "invented-director@trial.test"
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,'Director',ARRAY['operator'])`, director)
	lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, blockerProject)
	_, _, _, question := taskBlockerFixture(t, e, blockerProject, "fixture-pm", director, time.Now().Add(-time.Hour))
	legacyTechnicalRoute(t, e, `UPDATE question SET addressed_to=$2,data=data||'{"blockerBot":"fixture-pm"}'::jsonb
		WHERE id=$1`, question, director)
	if err := auditTaskBlockers(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		var err error
		q.person, err = resolveAccessTx(q.ctx(), q.tx, director)
		if err != nil {
			return err
		}
		_, err = e.app.runOp(q, "questions_answer", jsonBytes(doc{"questionId": question, "answer": "The merge is confirmed"}), nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var state db.QuestionState
	var holder string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,addressed_to FROM question WHERE id=$1`, question).
		Scan(&state, &holder); err != nil || state != db.QuestionStateAnswered || holder != director {
		t.Fatalf("legacy blocker = %q addressed to %q, error = %v", state, holder, err)
	}
}

func TestTaskBlockerDeliveryEvidence(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	stamp := at.Format(time.RFC3339)
	pr := deliveryMergedPR{Number: 42, Branch: "fleet/invented", HeadSHA: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name, want string
		update     func(*deliveryMergedPR, *deliveryEvidence)
	}{
		{"closed", "the change request closed", func(p *deliveryMergedPR, _ *deliveryEvidence) { p.Stage, p.ClosedAt = "closed", stamp }},
		{"exact pipeline success", "the required pipeline passed", func(p *deliveryMergedPR, e *deliveryEvidence) {
			e.Changes[p.Number] = deliveryRevision{Head: p.HeadSHA, Branch: p.Branch, Pipeline: &glMRPipeline{SHA: p.HeadSHA, Status: "success", UpdatedAt: stamp}}
		}},
		{"pipeline for another head", "", func(p *deliveryMergedPR, e *deliveryEvidence) {
			e.Changes[p.Number] = deliveryRevision{Head: p.HeadSHA, Branch: p.Branch, Pipeline: &glMRPipeline{SHA: "old head", Status: "success", UpdatedAt: stamp}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, evidence := pr, deliveryEvidence{Changes: map[int64]deliveryRevision{}}
			tc.update(&p, &evidence)
			got, observed := taskBlockerDeliveryFact(p, evidence)
			if got != tc.want || tc.want != "" && !observed.Equal(at) {
				t.Fatalf("delivery fact = %q at %s, want %q", got, observed, tc.want)
			}
		})
	}
}

// Model rows written by earlier versions without weakening the running guard.
func legacyTechnicalRoute(t *testing.T, e *testCoordEnv, sql string, args ...any) {
	t.Helper()
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err = tx.Exec(e.ctx, "ALTER TABLE question DISABLE TRIGGER assign_question_class"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, "ALTER TABLE question ENABLE TRIGGER assign_question_class"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
}

// inventedStallCard records a Fleet-issued work-stall card backed by its stall Problem.
func inventedStallCard(t *testing.T, e *testCoordEnv, project, task, run, by, kind, escalation string, ownerOnly OwnerOnlyReason) string {
	t.Helper()
	problem, card := newID(), newID()
	key := workStallKey{TaskID: task, ExecutionID: run, Kind: kind, State: "waiting", WaitReason: "question"}
	evidence := workStallEvidence{TaskID: task, ExecutionID: run, Kind: kind, Reason: "Invented stall", Key: &key, OwnerOnlyReason: ownerOnly}
	d := workStallDecision{ProblemID: problem, StallEscalation: true, Key: &key, Escalation: escalation, Actions: []string{"diagnose", "cancel"}}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage)
		VALUES($1,$2,'task-recovery',$3,'Invented stall',$4,now(),'owner')`, problem, "invented:"+problem, project, jsonBytes(evidence))
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options)
		VALUES ($1,'operator_decision',$2,$3,$4,now(),'Invented diagnose or cancel',$5,'["Diagnose","Cancel"]'::jsonb)`,
		card, project, task, by, jsonBytes(d))
	lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)
	return card
}

func TestPMBotWithdrawsFleetIssuedQuestion(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, _, run, _ := taskBlockerFixture(t, e, blockerProject, "x", testOwnerEmail, time.Now())
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('invented-pm',$1,$2,1)`, blockerProject, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,profile_id,purpose,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you)
		VALUES ('invented-pm',1,'PM','pm','','','','','UTC',false)`)
	lifecycleSQL(t, e, `UPDATE execution SET bot_id='invented-pm' WHERE id=$1`, run)
	other := newID()
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id) VALUES ($1,'agent_run','running','confirmed','recovery')`, other)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('invented-other','recovery',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,profile_id,purpose,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you)
		VALUES ('invented-other',1,'PM','pm','','','','','UTC',false)`)
	lifecycleSQL(t, e, `UPDATE execution SET bot_id='invented-other' WHERE id=$1`, other)
	ask := func(data string) string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data)
			VALUES ($1,'operator_decision',$2,$3,'fleet:stall',now(),'Invented diagnose or cancel',$4::jsonb)`, id, blockerProject, task, data)
		return id
	}
	try := func(run, id, reason string) error {
		return e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
			_, err := e.app.runOp(q, "questions_withdraw", jsonBytes(doc{"ids": []string{id}, "reason": reason}), nil)
			return err
		})
	}
	code := func(err error) int {
		var h *HTTPError
		if errors.As(err, &h) {
			return h.Code
		}
		return 0
	}
	system := inventedStallCard(t, e, blockerProject, task, run, "fleet", recoveryExhaustedStall, "work-stall", ownerOnlyNone)
	if c := code(try(other, system, "false positive")); c != 403 {
		t.Fatalf("other project bot = %d, want 403", c)
	}
	if c := code(try(newID(), system, "false positive")); c != 403 {
		t.Fatalf("unknown execution = %d, want 403", c)
	}
	if c := code(try(run, ask(`{}`), "no")); c != 403 {
		t.Fatalf("unlisted Fleet card = %d, want 403", c)
	}
	if c := code(try(run, ask(`{"designOffer":{"x":1}}`), "no")); c != 403 {
		t.Fatalf("design card = %d, want 403", c)
	}
	if c := code(try(run, system, " ")); c != 400 {
		t.Fatalf("empty reason = %d, want 400", c)
	}
	lifecycleSQL(t, e, `UPDATE bot SET paused=true WHERE id='invented-pm'`)
	if c := code(try(run, system, "paused")); c != 403 {
		t.Fatalf("paused PM = %d, want 403", c)
	}
	lifecycleSQL(t, e, `UPDATE bot SET paused=false WHERE id='invented-pm'`)
	if err := try(run, system, "false positive"); err != nil {
		t.Fatal(err)
	}
	var state, by, why string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,data->'withdrawal'->>'actor',data->'withdrawal'->>'reason' FROM question WHERE id=$1`, system).Scan(&state, &by, &why); err != nil ||
		state != "withdrawn" || by != "execution:"+run || why != "false positive" {
		t.Fatalf("withdrawal = %q %q %q %v", state, by, why, err)
	}
}

func TestFleetIssuedWithdrawalAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", doc{"requestId": "withdraw-authority", "id": "withdraw-map", "content": doc{
		"settings":     doc{"id": "withdraw-map", "name": "Map", "roles": doc{"pm": "claude-worker"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
	const project = "withdraw-map"
	task, _, run, _ := taskBlockerFixture(t, e, project, "x", testOwnerEmail, time.Now())
	bot := func(id, profile, duty string) {
		lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, id, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,profile_id,purpose,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ($1,1,'B',$2,'','','','','UTC',false,$3::jsonb)`, id, profile, duty)
	}
	use := func(id string) {
		lifecycleSQL(t, e, `UPDATE execution SET bot_id=$2 WHERE id=$1`, run, id)
	}
	ask := func(by, data, options string) string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options)
			VALUES ($1,'operator_decision',$2,$3,$4,now(),'Invented card',$5::jsonb,$6::jsonb)`, id, project, task, by, data, options)
		return id
	}
	stall := func(by, kind string) string {
		return inventedStallCard(t, e, project, task, run, by, kind, "work-stall", ownerOnlyNone)
	}
	code := func(id string) int {
		err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
			_, err := e.app.runOp(q, "questions_withdraw", jsonBytes(doc{"ids": []string{id}, "reason": "condition gone"}), nil)
			return err
		})
		var h *HTTPError
		if errors.As(err, &h) {
			return h.Code
		}
		return 0
	}
	// A profile mapped to the pm role is accepted; the default "pm" name is not.
	bot("mapped", "claude-worker", `{}`)
	bot("plain-pm", "pm", `{}`)
	use("plain-pm")
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 403 {
		t.Fatalf("unmapped pm profile = %d, want 403", c)
	}
	use("mapped")
	// Allowlist: technical work-stall cards only.
	for _, kind := range withdrawableStallKinds {
		for _, by := range []string{"fleet", "fleet:stall", "system:x"} {
			if c := code(stall(by, kind)); c != 0 {
				t.Fatalf("mapped PM on %s %s card = %d, want 200", by, kind, c)
			}
		}
	}
	if c := code(stall("execution:other", recoveryExhaustedStall)); c != 403 {
		t.Fatalf("agent-asked card = %d, want 403", c)
	}
	if c := code(stall("fleet", "question")); c != 403 {
		t.Fatalf("question stall card = %d, want 403", c)
	}
	if c := code(inventedStallCard(t, e, project, task, run, "fleet", "blocked", "work-stall", ownerOnlyBilling)); c != 403 {
		t.Fatalf("owner-only blocked stall = %d, want 403", c)
	}
	if c := code(inventedStallCard(t, e, project, task, run, "fleet", recoveryExhaustedStall, "only-you", ownerOnlyNone)); c != 403 {
		t.Fatalf("only-you stall card = %d, want 403", c)
	}
	stallData := func(escalation string, extra doc) string {
		// Backed by a clean stall Problem, so only the card's own terms refuse it.
		problem := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage)
			VALUES($1,$2,'task-recovery',$3,'Invented stall','{"stallKind":"recovery_exhausted"}',now(),'owner')`, problem, "invented:"+problem, project)
		d := doc{"problemId": problem, "stallEscalation": true, "escalation": escalation,
			"stallKey": doc{"Kind": recoveryExhaustedStall}, "stallActions": []string{"cancel"}}
		for k, v := range extra {
			d[k] = v
		}
		return string(jsonBytes(d))
	}
	for _, m := range []struct{ name, data, options string }{
		{"unlisted", `{}`, `{}`},
		{"authority escalation", `{"escalation":"authority"}`, `{}`},
		{"product escalation", `{"escalation":"product"}`, `{}`},
		{"only-you escalation", `{"escalation":"only-you"}`, `{}`},
		{"delivery cancel decision", stallData("authority", nil), `{}`},
		{"deliveryAuthority", stallData("work-stall", doc{"deliveryAuthority": doc{"authority": "merge"}}), `{}`},
		{"closedChange", stallData("work-stall", doc{"closedChange": doc{"actions": []string{"cancel"}}}), `{}`},
		{"productChoice", stallData("work-stall", doc{"productChoice": doc{"x": 1}}), `{}`},
		{"access", stallData("work-stall", doc{"access": doc{"x": 1}}), `{}`},
		{"budgetAsk", stallData("work-stall", doc{"budgetAsk": doc{"x": 1}}), `{}`},
		{"ownerAction", `{}`, `{"ownerAction":{"kind":"promote_visual_impact"}}`},
		{"designOffer", `{"designOffer":{"x":1}}`, `{}`},
		{"siteAccessKeys", `{"siteAccessKeys":["k"]}`, `{}`},
		{"approval", `{"approval":{"x":1}}`, `{}`},
		{"humanOnly", `{"humanOnly":true}`, `{}`},
		{"reviewConvergence", `{"reviewConvergence":{"x":1}}`, `{}`},
	} {
		if c := code(ask("fleet", m.data, m.options)); c != 403 {
			t.Fatalf("owner-only %s = %d, want 403", m.name, c)
		}
	}
	// A task failure triage card is never withdrawn by this route: it is skipped and stays open.
	triage := ask("fleet", stallData("work-stall", doc{"taskFailureTriage": doc{"x": 1}}), `{}`)
	if c := code(triage); c != 0 {
		t.Fatalf("taskFailureTriage = %d, want skipped", c)
	}
	var triageState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id=$1`, triage).Scan(&triageState); err != nil || triageState != "open" {
		t.Fatalf("taskFailureTriage state = %q %v, want open", triageState, err)
	}
	// A clean backed card with the same shape is withdrawn, so the refusals above come from the card's terms.
	if c := code(ask("fleet", stallData("work-stall", nil), `{}`)); c != 0 {
		t.Fatalf("clean backed stall card = %d, want 200", c)
	}
	// Duty bots: project duty, paused, and system duty only without an explicit project duty.
	bot("duty", "coding-worker", `{"problems":{"projects":["`+project+`"]}}`)
	use("duty")
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 0 {
		t.Fatalf("project duty bot = %d, want 200", c)
	}
	if c := code(ask("fleet", `{"escalation":"authority"}`, `{}`)); c != 403 {
		t.Fatalf("duty bot on authority card = %d, want 403", c)
	}
	lifecycleSQL(t, e, `UPDATE bot SET paused=true WHERE id='duty'`)
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 403 {
		t.Fatalf("paused duty bot = %d, want 403", c)
	}
	bot("duty2", "coding-worker", `{"problems":{"projects":["`+project+`"]}}`)
	use("duty2")
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 0 {
		t.Fatalf("second duty bot behind a paused one = %d, want 200", c)
	}
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty='{}' WHERE bot_id='duty2'`)
	bot("sys", "coding-worker", `{"problems":{"system":true}}`)
	use("sys")
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 403 {
		t.Fatalf("system duty with explicit duty = %d, want 403", c)
	}
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty='{}' WHERE bot_id='duty'`)
	if c := code(stall("fleet", recoveryExhaustedStall)); c != 0 {
		t.Fatalf("system duty without explicit duty = %d, want 200", c)
	}
}

func TestWithdrawnStallCardReachesTaskHistory(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, _, run, _ := taskBlockerFixture(t, e, blockerProject, "x", testOwnerEmail, time.Now())
	lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, data) VALUES ('stall-p','stall-cause','work-stall','',$1,'Stall',$2::jsonb)`,
		blockerProject, `{"taskId":"`+task+`"}`)
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,asked_by,asked_at,text,cause,data) VALUES ($1,'operator_decision',$2,'fleet',now(),'Invented stall','stall-cause','{}')`, id, blockerProject)
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn', data='{"withdrawal":{"reason":"cleared"}}' WHERE id=$1`, id)
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM activity WHERE task_id=$1 AND subject='question:'||$2 AND detail->>'reason'='cleared'`, task, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("task history rows = %d, %v", n, err)
	}
	_ = run
}
