package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestProblemObservationPreservesOwnerDeadlineCooldown(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	const class = "gateway-provider-down:invented"
	seen := now.Add(-time.Hour).Truncate(time.Microsecond)
	id := seedUnownedProblem(t, e, gapSource, "hello-world", `{"class":"gateway-provider-down:invented","count":47,"executions":[]}`, now.Add(-problemOwnerLimit-time.Minute))
	lifecycleSQL(t, e, `UPDATE problem SET cause=$2,count=47,seen_at=$3 WHERE id=$1`, id, gapCause(class), seen)
	runOwnerDeadlines(t, e, now)

	type state struct {
		at, rung, questionID, questionState string
		reopened, events                    int
		seen, phaseAt                       time.Time
	}
	read := func() state {
		t.Helper()
		var s state
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(p.data->>'ownerDeadlineAt',''),
			coalesce(p.data->>'ownerDeadlineRung',''), q.id, q.state, p.reopened, (p.data->>'count')::int, p.seen_at, p.phase_at
			FROM problem p JOIN question q ON q.id=p.question_id WHERE p.id=$1 AND p.state='open'`, id).
			Scan(&s.at, &s.rung, &s.questionID, &s.questionState, &s.reopened, &s.events, &s.seen, &s.phaseAt); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// The initial seed's source data remains present when the real deadline records its attempt.
	before := read()
	if before.at == "" || before.rung != "owner" || before.questionState != "open" || before.events != 47 {
		t.Fatalf("first hand-off did not record a deadline and open card: %+v", before)
	}
	e.opInto(t, "question_answer", doc{"questionId": before.questionID, "answer": "Technical observation reviewed"}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
	answered := read()
	if answered.questionState != "answered" || answered.at != before.at || answered.rung != before.rung || answered.phaseAt.Before(before.phaseAt) {
		t.Fatalf("the existing card was not answered while preserving the deadline: %+v", answered)
	}

	beforeCooldown := now.Add(time.Minute)
	runOwnerDeadlines(t, e, beforeCooldown)
	if control := read(); control.questionID != before.questionID || control.questionState != "answered" {
		t.Fatal("control: scheduler repeated a question while the original deadline was still recorded")
	}

	// Refresh the same source, evidence and open occurrence through the production agent-gap path.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		observed, err := gapProblem(q, contract.AgentGapClass{Class: class, Count: 47, LastAt: seen.Format(time.RFC3339Nano)}, "Nobody moves this.")
		if err == nil && deref(observed) != id {
			t.Fatal("observation changed the Problem identity")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := read()
	if after.questionID != before.questionID || after.questionState != "answered" || after.reopened != before.reopened || after.events != 47 || !after.seen.Equal(before.seen) {
		t.Fatalf("observation changed the open episode, evidence or answered card: %+v", after)
	}
	if after.at != before.at || after.rung != before.rung {
		t.Errorf("same-episode observation changed deadline evidence: timestamp retained=%v rung=%q (want owner)", after.at == before.at, after.rung)
	}
	runOwnerDeadlines(t, e, beforeCooldown)
	if afterPass := read(); afterPass.questionID != before.questionID || afterPass.questionState != "answered" {
		t.Errorf("second owner card admitted 1 minute after the first: %s", afterPass.questionState)
	} else {
		t.Log("the answered working phase still prevents a repeat inside 30 minutes")
	}
	// T-FLT-1222: the answered card keeps holding after the answered phase reaches its deadline; the refresh above
	// brought no new evidence and no actor appeared.
	runOwnerDeadlines(t, e, answered.phaseAt.Add(problemOwnerLimit+time.Minute))
	if later := read(); later.questionID != before.questionID || later.questionState != "answered" || later.rung != "answered" {
		t.Errorf("the answered card did not hold past the deadline: %+v", later)
	}
}

func TestProblemRefreshPreservesRefusedOwnerDeadline(t *testing.T) {
	for _, kind := range []string{"observation", "miss"} {
		t.Run(kind, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			sinceDeploy(t)
			now := time.Now().UTC()
			oldPhase := now.Add(-time.Hour).Truncate(time.Microsecond)
			id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{"evidence":"original"}`, oldPhase)
			conflict := newID()
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,text,options,cause,asked_at)
				VALUES ($1,'operator_decision','hello-world','Conflicting open decision','["Other"]',$2,now())`,
				conflict, "invented-deadline:"+id)
			runOwnerDeadlines(t, e, now)
			var marked time.Time
			var rung string
			var phase time.Time
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (data->>'ownerDeadlineAt')::timestamptz,
				data->>'ownerDeadlineRung',phase_at FROM problem WHERE id=$1`, id).Scan(&marked, &rung, &phase); err != nil || rung != "failed" || !phase.Equal(oldPhase) {
				t.Fatalf("fixture did not produce a refused attempt without phase progress: rung=%q err=%v", rung, err)
			}
			e.opInto(t, "question_answer", doc{"questionId": conflict, "answer": "Other"}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				data := []byte(`{"evidence":"refreshed"}`)
				if kind == "miss" {
					return q.db().ProblemMissed(q.ctx(), db.ProblemMissedParams{ID: id, Misses: 1, Data: data})
				}
				return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: id, Data: data})
			}); err != nil {
				t.Fatal(err)
			}
			var retained, evidence string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'ownerDeadlineRung',''),
				data->>'evidence' FROM problem WHERE id=$1`, id).Scan(&retained, &evidence); err != nil || evidence != "refreshed" {
				t.Fatalf("source evidence did not refresh: %v", err)
			}
			if retained != "failed" {
				t.Errorf("refresh erased refused rung: got %q, want failed", retained)
			}
			if kind == "miss" {
				var before, after string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT xmin::text FROM problem WHERE id=$1`, id).Scan(&before); err != nil {
					t.Fatal(err)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return q.db().ProblemMissed(q.ctx(), db.ProblemMissedParams{
						ID: id, Misses: 1, Data: []byte(`{"evidence":"refreshed"}`),
					})
				}); err != nil {
					t.Fatal(err)
				}
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT xmin::text FROM problem WHERE id=$1`, id).Scan(&after); err != nil || after != before {
					t.Fatalf("identical missed observation rewrote the Problem: %v", err)
				}
			}
			runOwnerDeadlines(t, e, marked.Add(time.Minute))
			if _, card := problemActor(t, e, id); card {
				t.Error("refused hand-off retried before the recorded cooldown expired")
			}
			runOwnerDeadlines(t, e, marked.Add(problemOwnerLimit+time.Minute))
			if _, card := problemActor(t, e, id); !card {
				t.Error("refused hand-off did not retry after its cooldown expired")
			}
		})
	}
}

func TestProblemOwnerDeadlineDoesNotCrossReopenOrCriticalRise(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now().UTC()
	for _, critical := range []bool{false, true} {
		name := "reopen"
		if critical {
			name = "critical rise"
		}
		t.Run(name, func(t *testing.T) {
			id := seedUnownedProblem(t, e, "bugsink", "hello-world", `{}`, now.Add(-time.Hour))
			cause := "invented-deadline:" + id
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := q.db().ProblemMarkOwnerDeadline(q.ctx(), db.ProblemMarkOwnerDeadlineParams{ID: id, Rung: "failed"}); err != nil {
					return err
				}
				if critical {
					return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
						ID: id, Severity: ptr("critical"), Data: []byte(`{"evidence":"fresh"}`),
					})
				}
				if err := problemClose(q, cause); err != nil {
					return err
				}
				_, err := problemRaiseID(q, "bugsink", Problem{Cause: cause, Text: "Cause returned", Unowned: true})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var inherited bool
			var reopened, rise int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data ?| ARRAY['ownerDeadlineAt','ownerDeadlineRung'],
				reopened, coalesce((data->>'criticalRiseSeq')::int,0) FROM problem WHERE id=$1 AND state='open'`, id).
				Scan(&inherited, &reopened, &rise); err != nil || inherited || (critical && (reopened != 0 || rise != 1)) ||
				(!critical && (reopened != 1 || rise != 0)) {
				t.Fatalf("episode transition inherited cooldown or lost its identity: inherited=%v reopened=%d rise=%d err=%v", inherited, reopened, rise, err)
			}
			runOwnerDeadlines(t, e, now.Add(time.Minute))
			if _, card := problemActor(t, e, id); card != critical {
				t.Fatalf("card present=%v, want %v under the unchanged phase clock", card, critical)
			}
		})
	}
}
