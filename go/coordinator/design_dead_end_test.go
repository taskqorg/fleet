package main

import (
	"testing"
	"time"

	"fleet/contract"
)

// rewakeTask makes the task's lifecycle wake due again, as a run's end or an answer does.
func rewakeTask(t *testing.T, e *testCoordEnv, task string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES ('task:'||$1,'task',$1,$1,'fleet')
		ON CONFLICT (id) DO UPDATE SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=task_wake.revision+1`, task)
}

func auditDesign(t *testing.T, e *testCoordEnv, at time.Time) {
	t.Helper()
	if err := auditDesignPictures(e.ctx, e.app, at); err != nil {
		t.Fatal(err)
	}
}

type designDeadEndState struct {
	problem     string // the problem's state, "" when there is none
	count       int    // the problem's occurrences
	turns       int    // requests for pictures sent to the designer
	disposition string // the task wake's
}

func readDesignDeadEnd(t *testing.T, e *testCoordEnv, task, session string) designDeadEndState {
	t.Helper()
	var s designDeadEndState
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT state FROM problem WHERE cause=$1),''),
		coalesce((SELECT count FROM problem WHERE cause=$1),0),
		(SELECT count(*) FROM message WHERE request_id=$2)+(SELECT count(*) FROM queued_message WHERE request_id=$2 AND session_id=$3),
		coalesce((SELECT disposition FROM task_wake WHERE id='task:'||$4),'')`,
		designPicturesCause(task), "design-pictures:"+task, session, task).Scan(&s.problem, &s.count, &s.turns, &s.disposition)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// postDesignCard is the designer's decision card with its one stored picture.
func postDesignCard(t *testing.T, e *testCoordEnv, designer, picture string) string {
	t.Helper()
	request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	request.agent = "execution:" + designer
	const option = "draft"
	asked, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
		ProjectId: "fleet", RequestId: "dead-end-card:" + designer, Text: "Use this layout?", Choice: &contract.ProductChoice{
			Decision: ptr("Use this layout?"), OnSilence: ptr("Implementation waits for a decision."), Options: []string{option},
			OptionDetails: map[string]contract.ProductChoiceOption{
				option: {Label: ptr("Accept this layout"), Effect: ptr("Build the proposed layout."), ImageArtifactIds: []string{picture}},
			},
			UnsealedArtifacts: map[string][]string{option: {picture}},
		},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return asked.(contract.QuestionAskReply).Id
}

// The designer's one request for pictures ends without a card: the task wake finishes as before, the lifecycle audit
// opens one problem after the bounded wait, and the card's arrival closes it. Nothing is cancelled or blocked.
func TestDesignStageWithoutCardOpensProblemUntilTheCardArrives(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, picture := designStageTask(t, e, "Designer never posts the card")
	rewakeTask(t, e, task.Id)
	now := time.Now().Add(time.Second)

	runLifecycleWake(t, e, "task:"+task.Id, now)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 1 || s.problem != "" || s.disposition != "designer asked for pictures" {
		t.Fatalf("first wake: %+v", s)
	}
	// The request turn ends without a card.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',started_at=coalesce(started_at,now()),ended_at=now(),
		data=data||'{"report":{"outcome":"succeeded","summary":"Reviewed the drafts"}}' WHERE session_id=$1 AND state<>'succeeded'`, session)
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	auditDesign(t, e, now)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 1 || s.problem != "" || s.disposition == "" {
		t.Fatalf("within the wait: the wake finishes with its disposition, no problem, no second request: %+v", s)
	}

	later := now.Add(designPicturesWait + time.Minute)
	auditDesign(t, e, later)
	first := readDesignDeadEnd(t, e, task.Id, session)
	if first.problem != "open" || first.turns != 1 {
		t.Fatalf("after the wait the owner sees one problem: %+v", first)
	}
	// Another pass and another wake neither count the same dead end again nor ask the designer twice.
	auditDesign(t, e, later.Add(time.Minute))
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, later)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.count != first.count || s.turns != 1 || s.problem != "open" {
		t.Fatalf("a repeated pass changed the problem: %+v then %+v", first, s)
	}
	var state contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &state)
	if state.State == contract.TaskStateCancelled || state.State == contract.TaskStateFailed {
		t.Fatalf("the problem must not end the task: %s", state.State)
	}

	postDesignCard(t, e, designer, picture)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "closed" {
		t.Fatalf("the card did not close the problem: %+v", s)
	}
	auditDesign(t, e, later.Add(2*time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "closed" {
		t.Fatalf("a pass reopened the problem while the card is open: %+v", s)
	}
}

// No problem for a paused task, a failed designer run, a running designer turn, a nonvisual task or a designer that
// has not run yet.
func TestDesignDeadEndStaysQuietOutsideTheDeadEnd(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	type quiet struct{ name, task, session string }
	var tasks []quiet

	paused, pausedSession, _, _ := designStageTask(t, e, "Paused design stage")
	e.opInto(t, "task_update", doc{"taskId": paused.Id, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	tasks = append(tasks, quiet{"paused task", paused.Id, pausedSession})

	failed, failedSession, _, _ := designStageTask(t, e, "Designer run failed")
	lifecycleSQL(t, e, "UPDATE execution SET state='failed' WHERE task_id=$1", failed.Id)
	tasks = append(tasks, quiet{"failed designer run", failed.Id, failedSession})

	running, runningSession, _, _ := designStageTask(t, e, "Designer still working")
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id,started_at,data)
		VALUES ($1,'agent_run','running','confirmed','fleet',$2,$3,$4,now(),'{}')`, newID(), running.Id, runningSession, designProfileID)
	tasks = append(tasks, quiet{"running designer turn", running.Id, runningSession})

	var plain, fresh contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "No pictures needed", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &plain)
	tasks = append(tasks, quiet{"nonvisual task", plain.Id, ""})
	e.opInto(t, "task_create", doc{"title": "Designer not started", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &fresh)
	tasks = append(tasks, quiet{"no designer run", fresh.Id, ""})

	auditDesign(t, e, time.Now().Add(designPicturesWait+time.Hour))
	for _, q := range tasks {
		if s := readDesignDeadEnd(t, e, q.task, q.session); s.problem != "" {
			t.Errorf("%s: unexpected problem %+v", q.name, s)
		}
	}
}

// Paused time does not count toward the wait: it starts again at the resume.
func TestDesignDeadEndWaitStartsAtResume(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, _ := designStageTask(t, e, "Paused for hours")
	lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '3 hours', ended_at=now()-interval '2 hours' WHERE id=$1", designer)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
	now := time.Now()
	auditDesign(t, e, now.Add(time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "" {
		t.Fatalf("the problem opened right after the resume: %+v", s)
	}
	auditDesign(t, e, now.Add(designPicturesWait+time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "open" {
		t.Fatalf("no problem 30 minutes after the resume: %+v", s)
	}
}

// A request turn that is queued and never starts is the same dead end: the wait counts from the request.
func TestDesignDeadEndQueuedRequestThatNeverRuns(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, _ := designStageTask(t, e, "Request never placed")
	lifecycleSQL(t, e, "UPDATE execution SET started_at=now()-interval '3 hours', ended_at=now()-interval '2 hours' WHERE id=$1", designer)
	rewakeTask(t, e, task.Id)
	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	var queued int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1 AND state IN ('preparing','running','waiting')
		AND started_at IS NULL`, session).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 1 || queued != 1 {
		t.Fatalf("the request turn was not queued: %d unstarted, %+v", queued, s)
	}
	auditDesign(t, e, now.Add(time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "" {
		t.Fatalf("the problem opened while the request is fresh: %+v", s)
	}
	auditDesign(t, e, now.Add(designPicturesWait+time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "open" {
		t.Fatalf("a request that never started stayed silent: %+v", s)
	}
}

// Closing the task closes its problem in the same transaction: nothing wakes a closed task.
func TestDesignDeadEndClosesWithTheTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	later := time.Now().Add(designPicturesWait + time.Minute)
	for _, how := range []string{"cancel", "accept"} {
		task, session, _, _ := designStageTask(t, e, "Closed by "+how)
		auditDesign(t, e, later)
		if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "open" {
			t.Fatalf("%s: no problem to close: %+v", how, s)
		}
		if how == "cancel" {
			e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "cancel"}, e.ownerHeaders(), &contract.TaskDetail{})
		} else if err := e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, func(q *Request) error {
			_, err := taskTransition(q, task.Id, "accepted", "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "closed" {
			t.Fatalf("%s left the problem %+v", how, s)
		}
	}
}

// A designer conversation that refuses the request turn is no longer a silent dead end: the wake finishes without an
// error or a retry, and the owner sees the problem once the wait is over.
func TestDesignerRefusingTheRequestStillReachesTheOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, _, _ := designStageTask(t, e, "Designer conversation archived")
	lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", session)
	rewakeTask(t, e, task.Id)
	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	var attempts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT attempts FROM task_wake WHERE id='task:'||$1", task.Id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 0 || attempts != 0 || s.disposition == "" {
		t.Fatalf("refused request: %d attempts, %+v", attempts, s)
	}
	auditDesign(t, e, now.Add(designPicturesWait+time.Minute))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "open" {
		t.Fatalf("the refusal stayed silent: %+v", s)
	}
}
