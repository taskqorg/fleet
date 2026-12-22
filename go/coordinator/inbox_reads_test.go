package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
