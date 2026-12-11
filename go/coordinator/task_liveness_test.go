package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Replay the fixed blocker, stranded acceptance and idle task through real coordinator duty routing.
// The fixture scripts HAL0’s decisions through its bound tool identity after each automatic wake.
func TestTaskLivenessHAL0Replay(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const bot = "11111111-2222-4333-8444-555555555555"
	const fixURL = "https://github.com/example/fixture/pull/1412"
	e.opInto(t, "bot_settings_save", map[string]any{"botId": bot, "projectId": "specq", "baseRevision": 0,
		"settings": map[string]any{"name": "HAL0", "purpose": "ops", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
			"duty": map[string]any{"problems": map[string]any{"system": true, "projects": []string{"specq"}}}}}, h, &map[string]any{})
	e.opInto(t, "trigger_save", map[string]any{"id": "22222222-3333-4444-8555-666666666666", "baseRevision": 0, "botId": bot, "presetId": "needs-you"}, h, &map[string]any{})
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	call := func(run, op string, args doc) any {
		t.Helper()
		var result any
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = "execution:" + run
			var err error
			result, err = e.app.runOp(q, op, jsonBytes(args), nil)
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return result
	}
	nextPass := time.Now().Add(time.Minute)
	pass := func() {
		t.Helper()
		if err := triggerPass(e.ctx, e.app, nextPass); err != nil {
			t.Fatal(err)
		}
		nextPass = nextPass.Add(time.Minute)
	}
	readRun := func(subject, signal string) string {
		t.Helper()
		var run string
		var text string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.execution_id,m.text FROM message m JOIN session s ON s.id=m.session_id
			WHERE s.bot_id=$1 AND s.subject=$2 AND m.source='trigger' AND strpos(m.text,$3)>0
			ORDER BY m.seq DESC LIMIT 1`, bot, subject, signal).Scan(&run, &text)
		if err != nil || run == "" {
			t.Fatalf("HAL0 trigger receipt for %s / %s: %q, %v", subject, signal, text, err)
		}
		return run
	}
	finish := func(run string) {
		t.Helper()
		write(func(q *Request) error {
			_, err := executionTransition(q, run, executionEvent{To: "running", Observation: "confirmed"})
			if err != nil {
				return err
			}
			_, err = executionTransition(q, run, executionEvent{To: "succeeded", Observation: "confirmed"})
			return err
		})
	}
	task := func(state string) (string, string, string) {
		id, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, run, state)
		lifecycleSQL(t, e, "UPDATE task SET project_id='specq',updated_at=now()-interval '5 hours' WHERE id=$1", id)
		lifecycleSQL(t, e, "UPDATE session SET project_id='specq' WHERE id=$1", sid)
		lifecycleSQL(t, e, "UPDATE execution SET project_id='specq',updated_at=now()-interval '5 hours' WHERE id=$1", run)
		return id, sid, run
	}
	problem := func(cause string) db.Problem {
		t.Helper()
		var row db.Problem
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			row, err = q.db().ProblemOpenGet(q.ctx(), cause)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return row
	}

	write(func(q *Request) error {
		return problemRaise(q, "direct", Problem{Cause: "replay-publisher", ProjectID: "specq", Text: "Publisher command is inactive"})
	})
	blocker := problem("replay-publisher")
	code := problemCode(blocker.Seq)
	var affected []string
	var lateRun string
	for i := range 4 {
		id, _, old := task("failed")
		report := code
		if i == 3 {
			report += "0"
		} else {
			affected = append(affected, id)
			if i == 2 {
				lateRun, report = old, "a report added after landing"
			}
		}
		lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome','failed','summary',$2::text)),
			updated_at=now()-interval '5 hours' WHERE id=$1`, old, "Waiting on "+report+".")
		if i == 3 {
			t.Cleanup(func() {
				var n int
				err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task_wake WHERE task_id=$1 AND kind='problem-task'", id).Scan(&n)
				if err != nil || n != 0 {
					t.Errorf("prefix collision produced %d wakes (%v)", n, err)
				}
			})
		}
	}
	pass()
	blockerBotRun := readRun("problems", code+" ×")
	call(blockerBotRun, "problem_update", doc{"id": code, "work": fixURL, "phase": "watching"})
	landedAt := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	const release = "v1.260101.1"
	rollout := taskDeliveryRollout{coordinator: releaseVersionOf(release), coordinatorHealthy: true, hasHostObservation: true}
	landing := func() bool {
		t.Helper()
		sha := strings.Repeat("a", 40)
		prs := []deliveryMergedPR{{Number: 1412, Repo: githubPublicRepo, URL: fixURL, Delivered: true,
			DeliveredAt: landedAt, Release: release, MergeSHA: sha, ReleaseTarget: sha}}
		if err := qualifyFleetTaskDeliveries(e.ctx, e.app, []string{"specq"}, prs, rollout); err != nil {
			t.Fatal(err)
		}
		write(func(q *Request) error {
			return observeTaskDeliveries(q, map[string]*deliveryRepo{"fixture": {projects: []string{"specq"}, delivered: prs}})
		})
		return prs[0].Delivered
	}
	if !landing() {
		t.Fatal("a directly linked Problem fix must qualify even without a matching open task")
	}
	problemWake := "problem:" + blocker.ID + ":0"
	runLifecycleWake(t, e, problemWake+":landed", time.Now().Add(time.Second))
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',
		jsonb_build_object('outcome','failed','summary',$2::text)) WHERE id=$1`, lateRun, "Waiting on "+code+".")
	call(blockerBotRun, "problem_update", doc{"id": code, "close": "fixed"})
	finish(blockerBotRun)
	runLifecycleWake(t, e, problemWake+":closed", time.Now().Add(time.Second))
	for _, id := range affected {
		key := "problem-task:" + blocker.ID + ":0:" + id
		runLifecycleWake(t, e, key, time.Now().Add(time.Second))
		var n int
		var disposition, text string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT w.disposition,
			(SELECT count(*) FROM message WHERE request_id=w.id),
			coalesce((SELECT min(text) FROM message WHERE request_id=w.id),'') FROM task_wake w WHERE w.id=$1`, key).Scan(&disposition, &n, &text)
		if err != nil || disposition != "ordinary message admitted" || n != 1 || !strings.Contains(text, code) {
			t.Fatalf("wrong resolution for %s: %q, %d, %q, %v", key, disposition, n, text, err)
		}
	}
	t.Logf("fixed blocker %s picked up by HAL0 run %s, 3 distinct task wakes after landing and closure", code, blockerBotRun)

	// The same Problem row can return. Prior landing evidence cannot settle the later occurrence.
	write(func(q *Request) error {
		return problemRaise(q, "direct", Problem{Cause: "replay-publisher", ProjectID: "specq", Text: "Publisher command is inactive again"})
	})
	pass()
	reopenBotRun := readRun("problems", code+" ×")
	if landing() {
		t.Fatal("a prior release cannot qualify as the fix of this occurrence")
	}
	var oldLandings int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM task_wake WHERE id=$1", "problem:"+blocker.ID+":1:landed").Scan(&oldLandings); err != nil || oldLandings != 0 {
		t.Fatalf("earlier landing evidence settled a reopened Problem: %d, %v", oldLandings, err)
	}
	reopenedID, _, reopenedRun := task("failed")
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',
		jsonb_build_object('outcome','failed','summary',$2::text)) WHERE id=$1`, reopenedRun, "Waiting on "+code+".")
	call(reopenBotRun, "problem_update", doc{"id": code, "close": "fixed"})
	finish(reopenBotRun)
	runLifecycleWake(t, e, "problem:"+blocker.ID+":1:closed", time.Now().Add(time.Second))
	runLifecycleWake(t, e, "problem-task:"+blocker.ID+":1:"+reopenedID, time.Now().Add(time.Second))
	var disposition string
	err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT disposition FROM task_wake WHERE id=$1", "problem-task:"+blocker.ID+":1:"+reopenedID).Scan(&disposition)
	if err != nil || disposition != "ordinary message admitted" {
		t.Fatalf("second occurrence did not wake affected work: %q, %v", disposition, err)
	}
	t.Logf("reopened blocker %s picked up by HAL0 run %s, one second-occurrence task notice", code, reopenBotRun)

	ask := func(id, run string, stale bool) string {
		qid := newID()
		at := time.Now()
		if stale {
			at = at.Add(-3 * time.Hour)
		}
		lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}',
			updated_at=now()-interval '5 hours' WHERE id=$1`, run)
		write(func(q *Request) error {
			_, err := askQuestionAs(q, questionAsk{ID: qid, Kind: "acceptance", ProjectID: "specq", TaskID: id,
				ExecutionID: &run, AskedAt: &at, Text: "Accept the exact retained result", Data: []byte(`{"artifactIds":[]}`)})
			if err != nil {
				return err
			}
			return q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{ID: qid, Holder: "bot:" + bot})
		})
		return qid
	}
	acceptID, _, acceptRun := task("succeeded")
	qid := ask(acceptID, acceptRun, false)
	pass()
	acceptBotRun := readRun("task:"+acceptID, "question "+qid+" on task")
	finish(acceptBotRun)
	assertOffer := func(qid, run string) {
		t.Helper()
		var human bool
		var selected string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to IS NULL AND NOT (data ? 'humanOnly'),execution_id
			FROM question WHERE id=$1 AND state='open'`, qid).Scan(&human, &selected)
		if err != nil || !human || selected != run {
			t.Fatalf("same offer should remain open for people with same result: %v, %q, %v", human, selected, err)
		}
	}
	assertOffer(qid, acceptRun)
	t.Logf("bot-addressed acceptance %s picked up by HAL0 run %s and re-addressed on turn closure", qid, acceptBotRun)

	// Advance the trigger cursor past an unprocessed offer to model a legacy stranded question.
	oldID, _, oldRun := task("succeeded")
	oldQuestion := ask(oldID, oldRun, true)
	write(func(q *Request) error {
		return q.db().TaskProblemDependentWake(q.ctx(), db.TaskProblemDependentWakeParams{WakeID: "problem:" + blocker.ID + ":1:closed", TaskID: oldID})
	})
	runLifecycleWake(t, e, "problem-task:"+blocker.ID+":1:"+oldID, time.Now().Add(time.Second))
	lifecycleSQL(t, e, "UPDATE trigger SET change_cursor=(SELECT max(seq) FROM change) WHERE bot_id=$1", bot)
	stalledID, _, _ := task("cancelled")
	missingID, _, missingRun := task("succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}',
		updated_at=now()-interval '5 hours' WHERE id=$1`, missingRun)
	lifecycleSQL(t, e, "UPDATE task SET state='waiting',wait_reason='awaiting result' WHERE id=$1", missingID)
	for _, state := range []string{"held", "permission", "active", "pending", "human", "dependency"} {
		id, _, run := task("cancelled")
		switch state {
		case "held":
			lifecycleSQL(t, e, "UPDATE task SET state='paused',held_by=$2 WHERE id=$1", id, testOwnerEmail)
		case "permission", "human":
			kind := "secret"
			if state == "human" {
				kind = "acceptance"
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,project_id,text)
				VALUES($1,$2::question_kind,$3,'specq','Waiting for a person')`, newID(), kind, id)
		case "active":
			lifecycleSQL(t, e, "UPDATE execution SET state='preparing' WHERE id=$1", run)
		case "pending":
			write(func(q *Request) error { return wakeTask(q, id) })
		case "dependency":
			lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind) VALUES($1,$2,'blocks')", id, stalledID)
		}
		t.Cleanup(func() {
			var n int
			err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE cause=$1", taskRecoveryCause(id, "stalled")).Scan(&n)
			if err != nil || n != 0 {
				t.Errorf("legitimate wait %s raised %d Problems (%v)", state, n, err)
			}
		})
	}
	for range 2 {
		if err := auditTaskLiveness(e.ctx, e.app, time.Now().Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	oldProblem := problem(taskRecoveryCause(oldID, "stalled"))
	missingProblem := problem(taskRecoveryCause(missingID, "stalled"))
	stalledProblem := problem(taskRecoveryCause(stalledID, "stalled"))
	pass()
	dutyRun := readRun("problems", problemCode(stalledProblem.Seq)+" ×")
	for _, item := range []db.Problem{oldProblem, missingProblem, stalledProblem} {
		if got := readRun("problems", problemCode(item.Seq)+" ×"); got != dutyRun {
			t.Fatalf("HAL0 did not pick up %s in the same batch: %s", item.ID, got)
		}
	}
	assertDelivered := func(taskID, wantRun string) {
		t.Helper()
		var execID string
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(delivered_state->>'executionId','') FROM task WHERE id=$1", taskID).Scan(&execID)
		if err != nil || execID != wantRun {
			t.Fatalf("task %s delivered_state executionId = %q, want %q (%v)", taskID, execID, wantRun, err)
		}
	}
	call(dutyRun, "problem_recover", doc{"id": missingProblem.ID, "action": "offer", "reason": "Replay retained result evidence"})
	assertDelivered(missingID, missingRun)
	retried := call(dutyRun, "problem_recover", doc{"id": stalledProblem.ID, "action": "retry", "reason": "Replay confirmed idle session"}).(contract.ProblemRecoverReply)
	if retried.ExecutionId == nil {
		t.Fatal("HAL0 did not admit a bounded continuation")
	}
	call(dutyRun, "problem_recover", doc{"id": oldProblem.ID, "action": "offer", "reason": "Replay stranded offer and deferred blocker"})
	finish(dutyRun)
	assertDelivered(oldID, oldRun)
	t.Logf("legacy acceptance %s moved to delivered, missing acceptance on %s delivered, and in_progress task %s retried as %s by HAL0 run %s",
		oldQuestion, missingID, stalledID, *retried.ExecutionId, dutyRun)
	t.Log("active/preparing, pending wake, hold, permission, human acceptance, and dependency exclusions checked")

	// A stalled task that gets its first execution can have a later, independent stall.
	unstarted := newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'in_progress','specq',$2)", unstarted, testOwnerEmail)
	if err := auditTaskLiveness(e.ctx, e.app, time.Now().Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	first := problem(taskRecoveryCause(unstarted, "stalled"))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,directed_by)
		VALUES($1,'agent_run','cancelled','confirmed','specq',$2,$3)`, newID(), unstarted, testOwnerEmail)
	write(func(q *Request) error { return clearSupersededTaskRecovery(q, unstarted) })
	var firstState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE id=$1", first.ID).Scan(&firstState); err != nil || firstState != "closed" {
		t.Fatalf("first execution did not supersede the old stall: %q, %v", firstState, err)
	}
}

// A green PR can still be idle when neither auto-merge nor the merge queue carries it.
func TestGreenOpenPRRemainsEligibleForLiveness(t *testing.T) {
	now := time.Now().UTC()
	const head = "invented-head"
	repo := ghRepo{
		open:     []ghPull{{Number: 42, Head: ghPullHead{SHA: head}, CreatedAt: now.Add(-3 * time.Hour).Format(time.RFC3339)}},
		finished: []ghRun{{HeadSHA: head, Event: "pull_request", Conclusion: "success", UpdatedAt: now.Add(-3 * time.Hour).Format(time.RFC3339)}},
	}
	items, _, _ := deliveryStagesWithMerged("fleet", "taskqorg/fleet", repo, taskDeliveryRollout{}, now)
	if len(items) != 1 || items[0].Stage != contract.DeliveryStagePrOpen {
		t.Fatalf("expected one idle pr_open delivery item, got %+v", items)
	}
	if deliveryInFlight(items[0].Stage) {
		t.Fatal("liveness would skip the green PR with no auto-merge")
	}
}
