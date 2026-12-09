package main

import (
	"errors"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// rewakeTask makes the task's lifecycle wake due again, as a run's end or an answer does.
func rewakeTask(t *testing.T, e *testCoordEnv, task string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES ('task:'||$1,'task',$1,$1,'fleet')
		ON CONFLICT (id) DO UPDATE SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=task_wake.revision+1`, task)
}

type designDeadEndState struct {
	problem              string // the problem's state, "" when there is none
	turns                int    // requests for pictures sent to the designer
	disposition, lastErr string
	attempts             int
	nextAttempt          time.Time
}

func readDesignDeadEnd(t *testing.T, e *testCoordEnv, task, session string) designDeadEndState {
	t.Helper()
	var s designDeadEndState
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT state FROM problem WHERE cause=$1),''),
		(SELECT count(*) FROM message WHERE request_id=$2)+(SELECT count(*) FROM queued_message WHERE request_id=$2 AND session_id=$3),
		coalesce(w.disposition,''), coalesce(w.last_error,''), w.attempts, w.next_attempt_at
		FROM task_wake w WHERE w.id='task:'||$4`,
		designPicturesCause(task), "design-pictures:"+task, session, task).
		Scan(&s.problem, &s.turns, &s.disposition, &s.lastErr, &s.attempts, &s.nextAttempt)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The designer's one request for pictures ends without a card: after the bounded wait the owner sees one problem,
// and the card's arrival closes it. Nothing is cancelled or blocked on the way.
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
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now(),
		data=data||'{"report":{"outcome":"succeeded","summary":"Reviewed the drafts"}}' WHERE session_id=$1 AND state<>'succeeded'`, session)
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	s := readDesignDeadEnd(t, e, task.Id, session)
	if s.turns != 1 || s.problem != "" || s.disposition != "" || s.nextAttempt.Before(now.Add(designPicturesWait-time.Minute)) {
		t.Fatalf("within the wait the task is looked at again later, with no problem and no second request: %+v", s)
	}

	later := now.Add(designPicturesWait + time.Minute)
	runLifecycleWake(t, e, "task:"+task.Id, later)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "open" || s.turns != 1 {
		t.Fatalf("after the wait the owner sees one problem: %+v", s)
	}
	var count int
	var project string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count, coalesce(project_id,'') FROM problem WHERE cause=$1",
		designPicturesCause(task.Id)).Scan(&count, &project); err != nil {
		t.Fatal(err)
	}
	if project != "fleet" {
		t.Fatalf("the problem belongs to project %q", project)
	}
	// Another wake neither counts the same dead end again nor asks the designer twice.
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, later)
	var again int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count FROM problem WHERE cause=$1", designPicturesCause(task.Id)).Scan(&again); err != nil {
		t.Fatal(err)
	}
	if s := readDesignDeadEnd(t, e, task.Id, session); again != count || s.turns != 1 || s.problem != "open" {
		t.Fatalf("a repeated wake changed the problem: count %d then %d, %+v", count, again, s)
	}
	var state contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &state)
	if state.State == contract.TaskStateCancelled || state.State == contract.TaskStateFailed {
		t.Fatalf("the problem must not end the task: %s", state.State)
	}

	// The designer posts its card: the problem closes in the same transaction.
	request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	request.agent = "execution:" + designer
	const option = "draft"
	if _, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
		ProjectId: "fleet", RequestId: "dead-end-card", Text: "Use this layout?", Choice: &contract.ProductChoice{
			Decision: ptr("Use this layout?"), OnSilence: ptr("Implementation waits for a decision."), Options: []string{option},
			OptionDetails: map[string]contract.ProductChoiceOption{
				option: {Label: ptr("Accept this layout"), Effect: ptr("Build the proposed layout."), ImageArtifactIds: []string{picture}},
			},
			UnsealedArtifacts: map[string][]string{option: {picture}},
		},
	}), nil); err != nil {
		t.Fatal(err)
	}
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "closed" {
		t.Fatalf("the card did not close the problem: %+v", s)
	}
	// A wake with the card open keeps it closed.
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, later)
	if s := readDesignDeadEnd(t, e, task.Id, session); s.problem != "closed" {
		t.Fatalf("a wake reopened the problem while the card is open: %+v", s)
	}
}

// No problem for a paused task, a nonvisual task, a failed designer run or a designer that has not run yet.
func TestDesignDeadEndStaysQuietOutsideTheDeadEnd(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	later := time.Now().Add(designPicturesWait + time.Hour)
	quiet := func(name, task, session string) {
		t.Helper()
		rewakeTask(t, e, task)
		runLifecycleWake(t, e, "task:"+task, later)
		if s := readDesignDeadEnd(t, e, task, session); s.problem != "" {
			t.Fatalf("%s: unexpected problem %+v", name, s)
		}
	}

	paused, pausedSession, _, _ := designStageTask(t, e, "Paused design stage")
	lifecycleSQL(t, e, "UPDATE execution SET ended_at=now()-interval '2 hours' WHERE task_id=$1", paused.Id)
	e.opInto(t, "task_update", doc{"taskId": paused.Id, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	quiet("paused task", paused.Id, pausedSession)

	failed, failedSession, _, _ := designStageTask(t, e, "Designer run failed")
	lifecycleSQL(t, e, "UPDATE execution SET state='failed',ended_at=now()-interval '2 hours' WHERE task_id=$1", failed.Id)
	quiet("failed designer run", failed.Id, failedSession)

	var plain contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "No pictures needed", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &plain)
	quiet("nonvisual task", plain.Id, "")

	var fresh contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Designer not started", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &fresh)
	quiet("no designer run", fresh.Id, "")
}

// A designer conversation that refuses the request turn is no longer a silent dead end: the wake finishes, nothing is
// retried in a loop, and the owner sees the problem once the wait is over.
func TestDesignerRefusingTheRequestStillReachesTheOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, _, _ := designStageTask(t, e, "Designer conversation archived")
	lifecycleSQL(t, e, "UPDATE execution SET ended_at=now()-interval '2 hours' WHERE task_id=$1", task.Id)
	lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", session)
	rewakeTask(t, e, task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 0 || s.lastErr != "" || s.attempts != 0 || s.problem != "open" {
		t.Fatalf("refused request: %+v", s)
	}
}

// A failure while deciding is returned: the wake records the error, keeps no disposition and retries; it neither asks
// the designer nor opens a problem from a half-read state.
func TestDesignDecisionErrorRetriesTheWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, _ := designStageTask(t, e, "Unreadable designer run")
	lifecycleSQL(t, e, "UPDATE execution SET ended_at=now()-interval '2 hours' WHERE id=$1", designer)
	// The retained run no longer decodes: reading it fails with an error that is not a refusal.
	var retained string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT data::text FROM execution WHERE id=$1", designer).Scan(&retained); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET data='["unreadable"]' WHERE id=$1`, designer)
	rewakeTask(t, e, task.Id)

	err := e.appStore.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, nil, func(q *Request) error {
		_, err := askDesignerForPictures(q, mustTask(t, q, task.Id))
		return err
	})
	var refused *HTTPError
	if err == nil || errors.As(err, &refused) {
		t.Fatalf("askDesignerForPictures must return the read failure, got %v", err)
	}
	k := newWorkKit(e.app, func() time.Time { return time.Now().Add(time.Second) }, 1)
	if err := k.runOne(e.ctx, taskWakeQueue, dueWake(t, e, "task:"+task.Id)); err == nil {
		t.Fatal("the wake hid the decision's failure")
	}
	s := readDesignDeadEnd(t, e, task.Id, session)
	if s.disposition != "" || s.attempts != 1 || s.lastErr == "" || s.turns != 0 || s.problem != "" {
		t.Fatalf("a failed decision must stay due for a retry: %+v", s)
	}
	// Once the run reads again, the retry decides: the designer gets its one request.
	lifecycleSQL(t, e, "UPDATE execution SET data=$2::jsonb WHERE id=$1", designer, retained)
	runLifecycleWake(t, e, "task:"+task.Id, s.nextAttempt.Add(time.Second))
	if s := readDesignDeadEnd(t, e, task.Id, session); s.turns != 1 || s.disposition != "designer asked for pictures" {
		t.Fatalf("the retry did not decide: %+v", s)
	}
}

func dueWake(t *testing.T, e *testCoordEnv, id string) *kitClaim {
	t.Helper()
	var revision int64
	var attempts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT revision, attempts FROM task_wake WHERE id=$1", id).Scan(&revision, &attempts); err != nil {
		t.Fatal(err)
	}
	return &kitClaim{Key: id, Attempts: attempts, Guard: []any{revision}}
}

func mustTask(t *testing.T, q *Request, id string) db.Task {
	t.Helper()
	task, err := taskLoad(q, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}
