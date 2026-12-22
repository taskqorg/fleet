package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

// The external_handoff tables themselves, on one database: the generation compare-and-set and the request receipt's
// unique key, row-level security by project, and two concurrent reopens of one generation (one wins, one reads no row).
func TestExternalHandoffStorage(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	t.Run("cas and receipts", func(t *testing.T) { externalHandoffCASAndReceipts(t, e, project) })
	t.Run("project rls", func(t *testing.T) { externalHandoffProjectRLS(t, e, project) })
	t.Run("concurrent reopen", func(t *testing.T) { externalHandoffReopenConcurrentCAS(t, e, project) })
}

func externalHandoffCASAndReceipts(t *testing.T, e *testCoordEnv, project string) {
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)", task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", run, task, session, project, testOwnerEmail)
	at := tsOf(new(time.Now().UTC()))
	head := strings.Repeat("a", 40)
	hash := strings.Repeat("b", 64)
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
			return err
		}
		row, err := q.db().ExternalHandoffCreate(q.ctx(), db.ExternalHandoffCreateParams{
			ProjectID: project, TaskID: task, ExecutionID: run, Provider: "github", Host: "github.com",
			Repository: "org/repo", PullNumber: 3, Branch: "branch", HeadSha: head, ObservedAt: at,
		})
		if err != nil {
			return err
		}
		if row.Generation != 1 || !row.Active {
			t.Fatalf("created %+v", row)
		}
		_, err = q.db().ExternalHandoffRequestInsert(q.ctx(), db.ExternalHandoffRequestInsertParams{
			ProjectID: project, RequestID: "req1", TaskID: task, PayloadSha: hash, Generation: 1, Actor: testOwnerEmail,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		got, err := q.db().ExternalHandoffRequestGet(q.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: project, RequestID: "req1"})
		if err != nil {
			return err
		}
		if got.PayloadSha != hash || got.TaskID != task || got.Generation != 1 {
			t.Fatalf("receipt %+v", got)
		}
		p := db.ExternalHandoffUpdateParams{ProjectID: project, TaskID: task, ExecutionID: run, ExpectedGeneration: 1, HeadSha: head, ObservedAt: at, Active: false}
		updated, err := q.db().ExternalHandoffUpdate(q.ctx(), p)
		if err != nil {
			return err
		}
		if updated.Generation != 2 || updated.Active {
			t.Fatalf("update %+v", updated)
		}
		_, err = q.db().ExternalHandoffUpdate(q.ctx(), p)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("stale generation accepted: %v", err)
		}
		_, err = q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: "another-project", TaskID: task})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("cross project read: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	newRun := newID()
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", newRun, task, session, project, testOwnerEmail)
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		p := db.ExternalHandoffReopenParams{
			ProjectID: project, TaskID: task, PreviousExecutionID: run, ExecutionID: newRun,
			ExpectedGeneration: 1, Provider: "github", Host: "github.com", Repository: "org/repo",
			PullNumber: 3, Branch: "branch", HeadSha: head, ObservedAt: at,
		}
		_, err := q.db().ExternalHandoffReopen(q.ctx(), p)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("stale reopen accepted: %v", err)
		}
		p.ExpectedGeneration = 2
		updated, err := q.db().ExternalHandoffReopen(q.ctx(), p)
		if err != nil {
			return err
		}
		if updated.Generation != 3 || !updated.Active || updated.ExecutionID != newRun {
			t.Fatalf("reopen %+v", updated)
		}
		_, err = q.db().ExternalHandoffReopen(q.ctx(), p)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("duplicate reopen accepted: %v", err)
		}
		old, err := q.db().ExternalHandoffRequestGet(q.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: project, RequestID: "req1"})
		if err != nil {
			return err
		}
		if old.Generation != 1 || old.PayloadSha != hash {
			t.Fatalf("old receipt changed: %+v", old)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, "SELECT set_config('fleet.project_ids', $1, true)", "unrelated-project"); err != nil {
		t.Fatal(err)
	}
	var visible int
	if err := tx.QueryRow(e.ctx, "SELECT count(*) FROM external_handoff WHERE task_id=$1", task).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if visible != 0 {
		t.Fatalf("RLS exposed handoff to unrelated project: %d", visible)
	}
	if err := tx.QueryRow(e.ctx, "SELECT count(*) FROM external_handoff_request WHERE request_id='req1'").Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if visible != 0 {
		t.Fatalf("RLS exposed receipt to unrelated project: %d", visible)
	}
	if err := tx.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("test rollback")
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := q.db().ExternalHandoffRequestInsert(q.ctx(), db.ExternalHandoffRequestInsertParams{
			ProjectID: project, RequestID: "rolled-back", TaskID: task, PayloadSha: hash, Generation: 3, Actor: testOwnerEmail,
		})
		if err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("expected rollback: %v", err)
	}
	err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
		_, err := q.db().ExternalHandoffRequestGet(q.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: project, RequestID: "rolled-back"})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("rolled-back receipt persisted: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The storage constraint fences a repeated request, including reuse with a different body.
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := q.db().ExternalHandoffRequestInsert(q.ctx(), db.ExternalHandoffRequestInsertParams{
			ProjectID: project, RequestID: "req1", TaskID: task, PayloadSha: strings.Repeat("c", 64), Generation: 2, Actor: testOwnerEmail,
		})
		return err
	})
	if err == nil {
		t.Fatal("reused request ID accepted")
	}
}

func externalHandoffProjectRLS(t *testing.T, e *testCoordEnv, project string) {
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)", task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", run, task, session, project, testOwnerEmail)
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := q.db().ExternalHandoffCreate(q.ctx(), db.ExternalHandoffCreateParams{ProjectID: project, TaskID: task, ExecutionID: run, Provider: "github", Host: "github.com", Repository: "org/repo", PullNumber: 3, Branch: "branch", HeadSha: strings.Repeat("a", 40), ObservedAt: tsOf(new(time.Now().UTC()))})
		if err != nil {
			return err
		}
		_, err = q.db().ExternalHandoffRequestInsert(q.ctx(), db.ExternalHandoffRequestInsertParams{ProjectID: project, TaskID: task, RequestID: "req", PayloadSha: strings.Repeat("b", 64), Generation: 1, Actor: testOwnerEmail})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), "select set_config('fleet.project_ids', 'other-project', true)"); err != nil {
			return err
		}
		_, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: project, TaskID: task})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("row visible outside project: %v", err)
		}
		_, err = q.db().ExternalHandoffRequestGet(q.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: project, RequestID: "req"})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("receipt visible outside project: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func externalHandoffReopenConcurrentCAS(t *testing.T, e *testCoordEnv, project string) {
	task, session, first, a, b := newID(), newID(), newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)", task, project, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", session, task, project, testOwnerEmail)
	for _, run := range []string{first, a, b} {
		lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5)", run, task, session, project, testOwnerEmail)
	}
	at, head := tsOf(new(time.Now().UTC())), strings.Repeat("a", 40)
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
			return err
		}
		_, err := q.db().ExternalHandoffCreate(q.ctx(), db.ExternalHandoffCreateParams{ProjectID: project, TaskID: task, ExecutionID: first, Provider: "github", Host: "github.com", Repository: "org/repo", PullNumber: 3, Branch: "branch", HeadSha: head, ObservedAt: at})
		if err != nil {
			return err
		}
		_, err = q.db().ExternalHandoffUpdate(q.ctx(), db.ExternalHandoffUpdateParams{ProjectID: project, TaskID: task, ExecutionID: first, ExpectedGeneration: 1, HeadSha: head, ObservedAt: at, Active: false})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, run := range []string{a, b} {
		go func(run string) {
			<-start
			results <- e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
					return err
				}
				_, err := q.db().ExternalHandoffReopen(q.ctx(), db.ExternalHandoffReopenParams{ProjectID: project, TaskID: task, PreviousExecutionID: first, ExecutionID: run, ExpectedGeneration: 2, Provider: "github", Host: "github.com", Repository: "org/repo", PullNumber: 3, Branch: "branch", HeadSha: head, ObservedAt: at})
				return err
			})
		}(run)
	}
	close(start)
	x, y := <-results, <-results
	if !((x == nil && errors.Is(y, pgx.ErrNoRows)) || (y == nil && errors.Is(x, pgx.ErrNoRows))) {
		t.Fatalf("expected one winner and one stale CAS: %v, %v", x, y)
	}
}
