package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInboxListsSkipQuestionEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	const session, question = "inbox-session", "inbox-question"
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id) VALUES ($1, 'hello-world')`, session)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, session_id, text, options, data)
		VALUES ($1, 'operator_decision', 'hello-world', $2, 'Invented decision', '["Yes","No"]',
		'{"approval":{"action":"invented approval"}}')`, question, session)
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	for _, tc := range []struct {
		name        string
		op          string
		args        doc
		eligibility bool
	}{
		{"queue", "questions_list", doc{"state": "open", "includeEligibility": false}, false},
		{"content only", "questions_list", doc{"questionId": question, "includeEligibility": false}, false},
		{"legacy list", "questions_list", doc{"state": "open", "forPeople": true}, true},
		{"Home card", "home_view", doc{}, true},
		{"Projects cards", "projects_view", doc{}, true},
		{"project card", "project_view", doc{"projectId": "hello-world"}, true},
		{"session card", "session_view", doc{"sessionId": session}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := e.appStore.Read(e.ctx, q, func(q *Request) error {
				rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
				sub := *q
				sub.tx = rec
				reply, err := e.app.runOp(&sub, tc.op, jsonBytes(tc.args), nil)
				if err != nil {
					return err
				}
				body := string(jsonBytes(reply))
				if !strings.Contains(body, question) || strings.Contains(body, `"answerEligibility"`) != tc.eligibility {
					t.Fatalf("question missing or unexpected eligibility: %s", body)
				}
				if !tc.eligibility && strings.Contains(body, `"blockedAnswers"`) {
					t.Fatalf("content-only read carries blocked answers: %s", body)
				}
				checked := slices.ContainsFunc(rec.order, func(sql string) bool {
					return strings.HasPrefix(sql, "-- name: TaskQuestion :one")
				})
				if checked != tc.eligibility {
					t.Fatalf("ran exact eligibility query = %v, want %v", checked, tc.eligibility)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}

	var exact contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"questionId": question, "includeEligibility": true}, e.ownerHeaders(), &exact)
	if len(exact.Questions) != 1 || deref(exact.Questions[0].AnswerEligibility) != "eligible" {
		t.Fatalf("single-question eligibility = %+v", exact)
	}
	// A previously eligible question can change between the read and the answer.
	lifecycleSQL(t, e, `UPDATE question SET data = '{"idle":true}' WHERE id=$1`, question)
	status, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": question, "answer": "Yes"}, e.ownerHeaders())
	if status != 400 || body["message"] != "Choose one of the listed recovery options" {
		t.Fatalf("answer must check current recovery options, got %d %v", status, body)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM question WHERE id=$1", question).Scan(&state); err != nil || state != "open" {
		t.Fatalf("refused answer changed the question: %q (%v)", state, err)
	}
}

type deliveryPublicationTracer struct {
	t     *testing.T
	store *Store
	write func(*Request) error
}

func (p *deliveryPublicationTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.HasPrefix(data.SQL, "-- name: DeliveryTaskNewerChange ") {
		return ctx
	}
	// This is the real query, called synchronously. A separate transaction must
	// be able to take GLOBAL while the query is in progress.
	if err := p.store.Write(ctx, nil, nil, func(q *Request) error {
		locked, err := tryAdvisoryLock(q.ctx(), q.tx, GLOBAL)
		if err != nil {
			return err
		}
		if !locked {
			p.t.Error("GLOBAL is held during publication supersession read")
			return nil
		}
		if p.write != nil {
			write := p.write
			p.write = nil
			return write(q)
		}
		return nil
	}); err != nil {
		p.t.Error(err)
	}
	return ctx
}

func (*deliveryPublicationTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestDeliveryPublicationReadReleasesGlobalAndRevalidates(t *testing.T) {
	e := openTestCoordinator(t, false)
	const task, session, run = "delivery-inbox-task", "delivery-inbox-session", "delivery-inbox-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='hello-world' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='hello-world' WHERE id=$1", run)
	const repo = "invented/inbox"
	params := db.DeliveryTaskNewerChangeParams{
		TaskID: task, ProjectID: "hello-world", Repo: repo, Provider: "github", Host: "github.com", Number: 1,
	}
	store := e.appStore
	for _, ptr := range []**pgxpool.Pool{&store.readPool, &store.pool} {
		original := *ptr
		cfg := original.Config()
		cfg.ConnConfig.Tracer = &deliveryPublicationTracer{t: t, store: store, write: func(q *Request) error {
			return audit(q, "publishing:"+repo, "status", nil, doc{
				"sourceExecutionId": run, "provider": "github", "host": "github.com", "number": 2, "state": "open",
			}, auditExtra{ProjectID: &params.ProjectID})
		}}
		// Keep a second checkout available for the lock assertion.
		cfg.MaxConns = 4
		pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		*ptr = pool
		t.Cleanup(func() { *ptr = original; pool.Close() })
	}
	var admitted []bool
	err := store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		newer, err := deliveryTaskNewerChange(q, params)
		if err == nil {
			admitted = append(admitted, newer)
		}
		return err
	})
	if err != nil || !slices.Equal(admitted, []bool{true}) {
		t.Fatalf("write admitted a stale publication observation: %v, %v", admitted, err)
	}
}

// T-FLT-1190: an eligibility list read loads each task's proof and record once, and returns what unmemoized reads return.
func TestQuestionsListEligibilityReadsRepeatedStatementsOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	const tasks = 6
	for i := 0; i < tasks; i++ {
		task, session, run := newID(), newID(), newID()
		lifecycleTask(t, e, task, session, run, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world' WHERE id=$1`, task)
		lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, session_id, execution_id, text, options, data)
			VALUES ($1,'acceptance','hello-world',$2,$3,$4,'Invented','["Accept","Rework"]','{}')`, newID(), task, session, run)
	}
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	err := e.appStore.Read(e.ctx, q, func(q *Request) error {
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		sub := *q
		sub.tx = rec
		params := db.TaskQuestionsParams{State: ptr("open")}
		got, err := questionRows(&sub, params, nil, nil, true)
		if err != nil {
			return err
		}
		for sql, st := range rec.by {
			if strings.HasPrefix(sql, "-- name: TaskDeliveryProof ") && st.calls > tasks {
				t.Errorf("delivery proof read %d times for %d tasks", st.calls, tasks)
			}
		}
		want, err := questionRowsRead(q, params, nil, nil, true)
		if err != nil {
			return err
		}
		if string(jsonBytes(got)) != string(jsonBytes(want)) || len(got) != tasks {
			t.Fatalf("memoized rows differ from direct reads: %d rows", len(got))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
