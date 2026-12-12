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

func runOwnerDeadlines(t *testing.T, e *testCoordEnv, now time.Time) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		return assignDueProblemOwners(q, now)
	}); err != nil {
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
	now := time.Now().UTC()
	old := now.Add(-problemOwnerLimit - time.Minute)

	young := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, now.Add(-time.Minute))
	nobody := seedUnownedProblem(t, e, "review-convergence", "hello-world", `{}`, old)
	watchdog := seedUnownedProblem(t, e, "watchdog", "", `{}`, old)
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
	for name, id := range map[string]string{"young": young, "watchdog": watchdog, "moving": moving} {
		if owner, card := problemActor(t, e, id); owner != "" || card {
			t.Fatalf("%s Problem got an actor: owner=%q card=%v", name, owner, card)
		}
	}
	runOwnerDeadlines(t, e, now)
	var cards int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE state='open' AND data->>'problemId'=$1`, nobody).Scan(&cards); err != nil || cards != 1 {
		t.Fatalf("owner cards after a second pass = %d (%v), want 1", cards, err)
	}

	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-project-bot','hello-world',$1,1)`, testOwnerEmail)
	projectOnly := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old)
	runOwnerDeadlines(t, e, now)
	if owner, card := problemActor(t, e, projectOnly); owner != "deadline-project-bot" || card {
		t.Fatalf("project bot rung: owner=%q card=%v", owner, card)
	}

	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('deadline-duty','fleet',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
		VALUES ('deadline-duty',1,'deadline-duty','Duty','pm','','','{"problems":{"system":true}}'::jsonb)`)
	withDuty := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, old)
	runOwnerDeadlines(t, e, now)
	if owner, _ := problemActor(t, e, withDuty); owner != "deadline-duty" {
		t.Fatalf("duty rung: owner=%q, want deadline-duty", owner)
	}
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wake_reason,'') FROM problem WHERE id=$1`, withDuty).Scan(&reason); err != nil || reason != "owner-deadline" {
		t.Fatalf("assigned Problem wake reason = %q (%v)", reason, err)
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
