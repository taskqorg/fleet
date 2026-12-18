package main

import (
	"context"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"sync"
	"testing"
	"time"
)

func TestCIPollProviderReadDoesNotHoldGlobal(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	other, osid, orun := newID(), newID(), newID()
	lifecycleTask(t, e, other, osid, orun, "succeeded")
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo}, worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/" + sid, BaseBranch: "main", ProjectID: &project, TaskID: &id, SessionID: &sid, ExecutionID: run}, sole: true}
	ctx, cancel := context.WithCancel(e.ctx)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var enterOnce, releaseOnce sync.Once
	started := false
	t.Cleanup(func() {
		cancel()
		releaseOnce.Do(func() { close(release) })
		if started {
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Error("poll cleanup timed out")
			}
		}
	})
	read := func(ctx context.Context, p, tool string, args map[string]string) ([]byte, error) {
		if p != project || tool != "pull_get" || args["number"] != "42" {
			return nil, errors.New("unexpected provider target")
		}
		enterOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return nil, errors.New("fixture unavailable")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	started = true
	go func() { finished <- deliveryCIWorkerPoll(ctx, e.app, target, nil, read) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("pull_get not reached")
	}
	writer := make(chan error, 1)
	wctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	go func() {
		writer <- e.appStore.Write(wctx, nil, []string{GLOBAL}, func(q *Request) error {
			var got string
			return q.tx.QueryRow(q.ctx(), `UPDATE task SET updated_at=now() WHERE id=$1 RETURNING id`, other).Scan(&got)
		})
	}()
	select {
	case err := <-writer:
		if err != nil {
			t.Fatal(err)
		}
	case <-wctx.Done():
		cancel()
		select {
		case <-writer:
		case <-time.After(5 * time.Second):
			t.Error("writer cleanup timed out")
		}
		t.Fatalf("writer: %v", wctx.Err())
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-finished:
		started = false
	case <-time.After(10 * time.Second):
		t.Fatal("poll did not finish")
	}
}
