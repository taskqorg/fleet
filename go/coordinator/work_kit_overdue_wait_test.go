package main

import (
	"context"
	"testing"
	"time"
)

// Requirement: publishing-gc and service-grant claims more than taskWakeOverdueAfter overdue wait (bounded) for GLOBAL
// instead of skipping on a held lock; claims that are not overdue still skip at once.
// Risk: steady write contention starves these queues' try-lock indefinitely (P-3118).
func TestOverdueGCAndServiceGrantClaimsWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	lifecycleSQL(t, e, `INSERT INTO publishing_gc_work(project_id,provider,host,repo,number,id,branch,head_sha,task_id,reason,attempts,next_attempt_at,created_at)
		VALUES('no-such-project','github','github.com','invented/repo',1,'gc-overdue','fleet/x','`+
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"+`','t','abandoned',0,now()-interval '2 minutes',now()),
		('no-such-project','github','github.com','invented/repo',2,'gc-fresh','fleet/y','`+
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"+`','t','abandoned',0,now()-interval '2 seconds',now())`)

	k := newWorkKit(e.app, time.Now, 1)
	gc := k.queue(publishingGCQueue)
	var claims []*kitClaim
	if err := k.read(ctx, func(r *Request) error {
		var err error
		claims, err = gc.Due(r, time.Now(), 16)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waits := map[string]time.Duration{}
	for _, c := range claims {
		waits[c.Key] = c.WaitLock
	}
	if waits["gc-overdue"] != taskWakeLockTimeout || waits["gc-fresh"] != 0 {
		t.Fatalf("gc waits = %v, want overdue %s and fresh 0", waits, taskWakeLockTimeout)
	}
	lifecycleSQL(t, e, `INSERT INTO service_grant(name,project_id,request_id,asked_by,role,project_ids,approved_at,next_attempt_at)
		VALUES('sg-overdue','fleet','r1','a@b.c','viewer',ARRAY['fleet'],now(),now()-interval '2 minutes'),
		('sg-fresh','fleet','r2','a@b.c','viewer',ARRAY['fleet'],now(),now()-interval '2 seconds')`)
	var grants []*kitClaim
	if err := k.read(ctx, func(r *Request) error {
		var err error
		grants, err = k.queue(serviceGrantQueue).Due(r, time.Now(), 16)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	gw := map[string]time.Duration{}
	for _, c := range grants {
		gw[c.Key] = c.WaitLock
	}
	if gw["sg-overdue"] != taskWakeLockTimeout || gw["sg-fresh"] != 0 {
		t.Fatalf("service-grant waits = %v", gw)
	}

	// GLOBAL is held for a bounded time; the overdue item is processed once it is released, the fresh one is skipped.
	ready, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(ready)
			<-release
			return nil
		})
	}()
	<-ready
	time.AfterFunc(300*time.Millisecond, func() { close(release) })
	start := time.Now()
	if err := k.passQueue(ctx, gc); err != nil {
		t.Fatal(err)
	}
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatalf("pass did not wait for the held lock")
	}
	var left []string
	if err := k.read(ctx, func(r *Request) error {
		rows, err := r.tx.Query(context.Background(), `SELECT id FROM publishing_gc_work ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			left = append(left, id)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	// The overdue item is finished once; the fresh one is processed by the same pass (lock free after the wait) or kept.
	for _, id := range left {
		if id == "gc-overdue" {
			t.Fatalf("overdue item still queued: %v", left)
		}
	}
}
