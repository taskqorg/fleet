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

func TestTaskBlockerUnansweredPassEscalatesAndDeliveryWakesOnce(t *testing.T) {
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

	read := func(at time.Time, holder string) {
		t.Helper()
		if err := auditTaskBlockers(e.ctx, e.app, at); err != nil {
			t.Fatal(err)
		}
		var got contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &got)
		if len(got.Questions) != 1 || deref(got.Questions[0].AddressedTo) != holder ||
			deref(got.Questions[0].UnansweredReason) != reason || !strings.Contains(got.Questions[0].Text, reason) ||
			got.Questions[0].State != "open" || deref(got.WaitReason) != "question" {
			t.Fatalf("task blocker readback = %+v, wait = %q", got.Questions, deref(got.WaitReason))
		}
	}
	read(now.Add(blockerQuestionTimeout()-time.Second), "bot:"+pm)
	read(now.Add(blockerQuestionTimeout()+time.Second), director)

	// A confirmed GitLab merge wakes the original PM, even after re-addressing.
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

func TestTaskBlockerEscalatedDirectorCanAnswerAndOwnerIsFallback(t *testing.T) {
	e := openTestCoordinator(t, false)
	const director = "invented-director@trial.test"
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles) VALUES ($1,'Director',ARRAY['operator'])`, director)
	lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, blockerProject)
	now := time.Now().UTC()
	_, _, _, answered := taskBlockerFixture(t, e, blockerProject, "fixture-pm", director, now)
	_, _, _, fallback := taskBlockerFixture(t, e, blockerProject, "fixture-pm", director, now)
	_, _, _, missing := taskBlockerFixture(t, e, blockerProject, "fixture-pm", "invented-missing@trial.test", now)
	expired := now.Add(blockerQuestionTimeout() + time.Second)
	if err := auditTaskBlockers(e.ctx, e.app, expired); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		var err error
		q.person, err = resolveAccessTx(q.ctx(), q.tx, director)
		if err != nil {
			return err
		}
		_, err = e.app.runOp(q, "questions_answer", jsonBytes(doc{"questionId": answered, "answer": "The merge is confirmed"}), nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := auditTaskBlockers(e.ctx, e.app, expired.Add(blockerQuestionTimeout())); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]db.QuestionState{answered: db.QuestionStateAnswered, fallback: db.QuestionStateOpen, missing: db.QuestionStateOpen} {
		var state db.QuestionState
		var holder string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,addressed_to FROM question WHERE id=$1`, id).Scan(&state, &holder)
		if err != nil || state != want || state == db.QuestionStateOpen && holder != testOwnerEmail {
			t.Fatalf("question %s = %q addressed to %q, error = %v", id, state, holder, err)
		}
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
