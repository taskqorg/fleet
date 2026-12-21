package main

import (
	"strings"
	"testing"
	"time"
)

func seedUnownedProblem(t *testing.T, e *testCoordEnv, source, project, data string, phaseAt time.Time) string {
	t.Helper()
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at)
		VALUES ($1,$2,$3,$4,'Nobody moves this.',$5::jsonb,'working',$6)`,
		id, "invented-deadline:"+id, source, project, data, phaseAt)
	return id
}

// sinceDeploy lets rows older than the test process count toward their limits.
func sinceDeploy(t *testing.T) {
	t.Helper()
	before := coordinatorStart
	coordinatorStart = time.Time{}
	t.Cleanup(func() { coordinatorStart = before })
}

func runOwnerDeadlines(t *testing.T, e *testCoordEnv, now time.Time) {
	t.Helper()
	if err := assignDueProblemOwners(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}
}

func problemActor(t *testing.T, e *testCoordEnv, id string) (owner string, card bool) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(p.owner_bot_id,''),
		EXISTS (SELECT 1 FROM question q WHERE q.id=p.question_id AND q.state='open')
		FROM problem p WHERE p.id=$1`, id).Scan(&owner, &card); err != nil {
		t.Fatal(err)
	}
	return owner, card
}

// P-2568: an unowned Problem with no live run had no one who could act on it.
// Past its limit the chain names an actor: the owner when no bot exists, the
// project's bot, then the Problems duty bot.
func TestProblemOwnerDeadlineWalksTheChain(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	old := now.Add(-problemOwnerLimit - time.Minute)

	young := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, now.Add(-time.Minute))
	nobody := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, old)
	watchdog := seedUnownedProblem(t, e, "watchdog", "", `{}`, old)
	replan := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, old)
	lifecycleSQL(t, e, "UPDATE problem SET cause=$2 WHERE id=$1", replan, reviewReplanCause(newID()))
	// A Problem whose own run is still live has a mover.
	host := "deadline-live-host"
	e.registerHost(t, host)
	live := newID()
	lifecycleTask(t, e, newID(), newID(), live, "running")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, live, host)
	moving := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{"executionId":"`+live+`"}`, old)

	runOwnerDeadlines(t, e, now)
	if owner, card := problemActor(t, e, nobody); owner != "" || !card {
		t.Fatalf("no bot at all: owner=%q card=%v, want an owner card", owner, card)
	}
	for name, id := range map[string]string{"young": young, "watchdog": watchdog, "moving": moving, "replan": replan} {
		if owner, card := problemActor(t, e, id); owner != "" || card {
			t.Fatalf("%s Problem got an actor: owner=%q card=%v", name, owner, card)
		}
	}
	runOwnerDeadlines(t, e, now)
	var cards int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE state='open' AND data->>'problemId'=$1`, nobody).Scan(&cards); err != nil || cards != 1 {
		t.Fatalf("owner cards after a second pass = %d (%v), want 1", cards, err)
	}

	// A bot of the project that is not its PM is no rung.
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-a-helper','hello-world',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul)
		VALUES ('deadline-a-helper',1,'helper','Helper','claude','','')`)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-a-pm','hello-world','departed@example.invalid',1)`)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul)
		VALUES ('deadline-a-pm',1,'departed-pm','PM','pm','','')`)
	lifecycleSQL(t, e, `INSERT INTO person_group(id,name) VALUES ('deadline-operators','Deadline operators')`)
	lifecycleSQL(t, e, `INSERT INTO person_group_member(group_id,email) VALUES ('deadline-operators','outsider@trial.test')`)
	lifecycleSQL(t, e, `INSERT INTO project_person_group(project_id,group_id) VALUES ('hello-world','deadline-operators')`)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-pm','hello-world','outsider@trial.test',1)`)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul)
		VALUES ('deadline-pm',1,'pm','PM','pm','','')`)
	projectOnly := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old)
	// Task recovery acts only through a duty bot: without one it goes to the owner.
	recovery := seedUnownedProblem(t, e, "task-recovery", "hello-world", `{}`, old)
	runOwnerDeadlines(t, e, now)
	if owner, card := problemActor(t, e, projectOnly); owner != "deadline-pm" || card {
		t.Fatalf("PM bot rung: owner=%q card=%v", owner, card)
	}
	var pmRuns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE bot_id='deadline-pm'").Scan(&pmRuns); err != nil || pmRuns != 1 {
		t.Fatalf("PM wake without a Problems trigger = %d (%v), want 1", pmRuns, err)
	}
	if owner, card := problemActor(t, e, recovery); owner != "" || !card {
		t.Fatalf("task recovery without duty: owner=%q card=%v, want an owner card", owner, card)
	}

	seedFleetReviewProject(t, e)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-duty','fleet',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
		VALUES ('deadline-duty',1,'deadline-duty','Duty','pm','','','{"problems":{"system":true}}'::jsonb)`)
	withDuty := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old)
	runOwnerDeadlines(t, e, now)
	if owner, _ := problemActor(t, e, withDuty); owner != "deadline-duty" {
		t.Fatalf("duty rung: owner=%q, want deadline-duty", owner)
	}
	var dutyRuns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE bot_id='deadline-duty'").Scan(&dutyRuns); err != nil || dutyRuns != 1 {
		t.Fatalf("duty wake without a Problems trigger = %d (%v), want 1", dutyRuns, err)
	}
}

// P-2568: retry and offer on a review-convergence Problem answered a 403 that
// named nobody. The refusal now names the control and actor that apply.
func TestProblemRecoverOnOtherSourceNamesNextActor(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, time.Now().UTC())
	for _, action := range []string{"retry", "offer"} {
		status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": id, "action": action, "reason": "Unblock the task"}, e.ownerHeaders())
		text := string(jsonBytes(body))
		if status != 409 || !strings.Contains(text, "task recovery actions do not apply") || !strings.Contains(text, "after 30m0s without an actor") {
			t.Fatalf("%s on a review-convergence Problem = %d %s", action, status, text)
		}
	}
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('recover-owner','hello-world',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='recover-owner' WHERE id=$1`, id)
	status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": id, "action": "retry", "reason": "Unblock the task"}, e.ownerHeaders())
	if text := string(jsonBytes(body)); status != 409 || !strings.Contains(text, "owner bot recover-owner acts on it with problem_update or problem_escalate") {
		t.Fatalf("retry on an owned review-convergence Problem = %d %s", status, text)
	}
}

// A row whose hand-off is refused is skipped for one limit and never fails
// the pass; one pass hands off at most limitPassCap rows.
func TestProblemOwnerDeadlineRefusalAndCap(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	old := now.Add(-problemOwnerLimit - time.Hour)
	refused := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old.Add(-time.Hour))
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,cause,asked_at)
		VALUES ($1,'operator_decision','hello-world','An older card for this cause','["Other"]',$2,now())`,
		newID(), "invented-deadline:"+refused)
	var rest []string
	for range limitPassCap + 2 {
		rest = append(rest, seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old))
	}
	runOwnerDeadlines(t, e, now)
	var rung string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'ownerDeadlineRung','') FROM problem WHERE id=$1`, refused).Scan(&rung); err != nil || rung != "failed" {
		t.Fatalf("refused hand-off rung = %q (%v), want failed", rung, err)
	}
	handled := 0
	for _, id := range rest {
		if _, card := problemActor(t, e, id); card {
			handled++
		}
	}
	if handled != limitPassCap-1 {
		t.Fatalf("one pass handed off %d other rows, want %d", handled, limitPassCap-1)
	}
	runOwnerDeadlines(t, e, now)
	handled = 0
	for _, id := range rest {
		if _, card := problemActor(t, e, id); card {
			handled++
		}
	}
	if handled != len(rest) {
		t.Fatalf("second pass: %d of %d handed off", handled, len(rest))
	}
}

// Rows older than the coordinator's start count from the start: no burst on deploy.
func TestProblemOwnerDeadlineCountsFromDeploy(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-48*time.Hour))
	runOwnerDeadlines(t, e, now)
	if owner, card := problemActor(t, e, id); owner != "" || card {
		t.Fatalf("a deploy handed off an old row at once: owner=%q card=%v", owner, card)
	}
	runOwnerDeadlines(t, e, coordinatorStart.Add(problemOwnerLimit+time.Minute))
	if _, card := problemActor(t, e, id); !card {
		t.Fatal("the row did not reach its owner card one limit after the deploy")
	}
}

// answerDeadlineCard answers the Problem's open card through the same hook the owner's answer runs.
func answerDeadlineCard(t *testing.T, e *testCoordEnv, id string) {
	t.Helper()
	var qid string
	var data []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, q.data FROM question q JOIN problem p ON p.question_id=q.id WHERE p.id=$1`, id).Scan(&qid, &data); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='answered', answer='Other', answered_at=now() WHERE id=$1`, qid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemAnswerAfter(q, qid, data, false, "Other") }); err != nil {
		t.Fatal(err)
	}
}

func deadlineCards(t *testing.T, e *testCoordEnv, id string) int {
	t.Helper()
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE data->>'problemId'=$1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// T-FLT-1222: an answered owner card is not asked again after further limits; new evidence asks once.
func TestProblemOwnerDeadlineKeepsAnsweredCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-problemOwnerLimit-time.Hour))
	runOwnerDeadlines(t, e, now)
	if deadlineCards(t, e, id) != 1 {
		t.Fatal("no first owner card")
	}
	answerDeadlineCard(t, e, id)
	var phase string
	lifecycleSQL(t, e, `UPDATE problem SET phase_at=$2 WHERE id=$1`, id, now.Add(-time.Minute))
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT phase FROM problem WHERE id=$1`, id).Scan(&phase); err != nil || phase != "working" {
		t.Fatalf("phase after the answer = %q (%v), want working: the row must stay selectable", phase, err)
	}
	for i := 2; i <= 5; i++ {
		runOwnerDeadlines(t, e, now.Add(time.Duration(i)*problemOwnerLimit+time.Minute))
	}
	if n := deadlineCards(t, e, id); n != 1 {
		t.Fatalf("cards after an answered card and 4 more limits = %d, want 1", n)
	}
	// A routine refresh with the same evidence keeps the hold.
	lifecycleSQL(t, e, `UPDATE problem SET data = data - 'ownerDeadlineAt' WHERE id=$1`, id)
	runOwnerDeadlines(t, e, now.Add(7*problemOwnerLimit))
	if n := deadlineCards(t, e, id); n != 1 {
		t.Fatalf("cards after a deadline clock reset = %d, want 1", n)
	}
	lifecycleSQL(t, e, `UPDATE problem SET note='new evidence', phase='stuck', phase_at=now() WHERE id=$1`, id)
	later := now.Add(10*problemOwnerLimit + time.Hour)
	runOwnerDeadlines(t, e, later)
	if n := deadlineCards(t, e, id); n != 2 {
		t.Fatalf("cards after new evidence = %d, want 2", n)
	}
	answerDeadlineCard(t, e, id)
	runOwnerDeadlines(t, e, later.Add(3*problemOwnerLimit))
	if n := deadlineCards(t, e, id); n != 2 {
		t.Fatalf("cards after the second answer = %d, want 2", n)
	}
}

// A card answered before the snapshot existed is held, not asked again.
func TestProblemOwnerDeadlineHoldsLegacyAnsweredCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-problemOwnerLimit-time.Hour))
	runOwnerDeadlines(t, e, now)
	answerDeadlineCard(t, e, id)
	lifecycleSQL(t, e, `UPDATE problem SET data = data - 'answeredDeadline' WHERE id=$1`, id)
	for i := 2; i <= 4; i++ {
		runOwnerDeadlines(t, e, now.Add(time.Duration(i)*problemOwnerLimit+time.Minute))
	}
	if n := deadlineCards(t, e, id); n != 1 {
		t.Fatalf("cards for a legacy answered card = %d, want 1", n)
	}
}

func seedPausedPM(t *testing.T, e *testCoordEnv) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO person_group(id,name) VALUES ('unpause-operators','Unpause operators')`)
	lifecycleSQL(t, e, `INSERT INTO person_group_member(group_id,email) VALUES ('unpause-operators','outsider@trial.test')`)
	lifecycleSQL(t, e, `INSERT INTO project_person_group(project_id,group_id) VALUES ('hello-world','unpause-operators')`)
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision,paused) VALUES ('unpause-pm','hello-world','outsider@trial.test',1,true)`)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul)
		VALUES ('unpause-pm',1,'pm','PM','pm','','')`)
}

// Unpausing a bot changes the actor state: the ladder restarts (the bot takes the Problem, or admission refuses it
// and a fresh owner card follows). Pausing it again afterwards does not ask the owner again.
func TestProblemOwnerDeadlineRestartsOnUnpause(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	seedPausedPM(t, e)
	id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-problemOwnerLimit-time.Hour))
	runOwnerDeadlines(t, e, now)
	answerDeadlineCard(t, e, id)
	runOwnerDeadlines(t, e, now.Add(2*problemOwnerLimit+time.Minute))
	if owner, _ := problemActor(t, e, id); owner != "" || deadlineCards(t, e, id) != 1 {
		t.Fatalf("paused bot: owner=%q cards=%d, want none and 1", owner, deadlineCards(t, e, id))
	}
	lifecycleSQL(t, e, "UPDATE bot SET paused=false,resumed_at=now() WHERE id='unpause-pm'")
	runOwnerDeadlines(t, e, now.Add(4*problemOwnerLimit+time.Minute))
	owner, _ := problemActor(t, e, id)
	if owner == "" && deadlineCards(t, e, id) != 2 {
		t.Fatalf("after unpause owner=%q cards=%d, want the bot to take it or a second card", owner, deadlineCards(t, e, id))
	}
}

// A legacy answered card whose phase moved after the answer is new evidence: it asks again.
func TestProblemOwnerDeadlineLegacyCardReasksAfterPhaseMove(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-problemOwnerLimit-time.Hour))
	runOwnerDeadlines(t, e, now)
	answerDeadlineCard(t, e, id)
	lifecycleSQL(t, e, `UPDATE problem SET data = data - 'answeredDeadline', phase='stuck', phase_at=now() + interval '2 minutes' WHERE id=$1`, id)
	runOwnerDeadlines(t, e, now.Add(3*problemOwnerLimit))
	if n := deadlineCards(t, e, id); n != 2 {
		t.Fatalf("cards after a phase move on a legacy card = %d, want 2", n)
	}
}
