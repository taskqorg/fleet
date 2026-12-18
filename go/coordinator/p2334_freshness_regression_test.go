package main

import (
	"errors"
	"testing"
	"time"

	"fleet/contract"
)

// The detached review's budget extension requires a current source-backed PR
// observation, not merely an old publish audit or a freshly received old read.
// This regression is intentionally not connected to production.
func TestP2334ProgressRequiresFreshExactPRSource(t *testing.T) {
	e, taskID, writer, session, _ := budgetReviewFixture(t, testOwnerEmail)
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	const repo, provider, host = "gradus/cyprusbz-next", "gitlab", "gitlab.ufobe.com"
	branch := "fleet/" + session
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,at,actor,target,field,value,project_id) VALUES ('p2334-old-publish',now()-interval '1 day','system','publishing:gradus/cyprusbz-next','publish_draft',$1::jsonb,$2)`, jsonBytes(doc{"provider": provider, "host": host, "repo": repo, "number": 216, "branch": branch, "headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}), fleetReviewProject)
	s := agentSession{ID: "p2334-review", ProjectID: fleetReviewProject, ReviewTaskID: taskID, ReviewHead: head, Role: "reviewer", CreatedBySessionID: session}
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{}}
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	check := func() *taskProgressAdmission {
		t.Helper()
		var result *taskProgressAdmission
		err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, err = taskProgressReviewAdmission(q, &s, task)
			return err
		})
		var pending *progressObservationPending
		if err != nil && !errors.As(err, &pending) {
			t.Fatal(err)
		}
		return result
	}
	t.Run("old publication is not fresh observation", func(t *testing.T) {
		if got := check(); got != nil {
			t.Fatalf("old receipt authorized budget extension: %+v", got)
		}
	})
	setObservation := func(started, read time.Time, stage contract.DeliveryStage, observedHead string) {
		deliveryMu.Lock()
		defer deliveryMu.Unlock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"p2334": {
			projects: []string{fleetReviewProject},
			ci:       deliveryEvidence{OpenListStartedAt: started, OpenListReadAt: read, ReadAt: read},
			items:    []contract.DeliveryItem{{ProjectId: fleetReviewProject, Provider: ptr(provider), Host: ptr(host), Repo: repo, Number: 216, Branch: &branch, HeadSha: &observedHead, Stage: stage}},
		}}}
	}
	now := time.Now().UTC()
	t.Run("late or cached old response is stale", func(t *testing.T) {
		setObservation(now.Add(-24*time.Hour), now, contract.DeliveryStagePrOpen, head)
		if got := check(); got != nil {
			t.Fatalf("old source with recent response authorized: %+v", got)
		}
	})
	t.Run("fresh exact open observation", func(t *testing.T) {
		setObservation(time.Now().Add(-time.Second), time.Now(), contract.DeliveryStagePrOpen, head)
		got := check()
		if got == nil || got.Kind != "review" || got.Head != head {
			t.Fatalf("fresh exact open observation refused: %+v", got)
		}
	})
	t.Run("moved head is refused", func(t *testing.T) {
		setObservation(time.Now().Add(-time.Second), time.Now(), contract.DeliveryStagePrOpen, "b2bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90")
		if got := check(); got != nil {
			t.Fatalf("changed head authorized: %+v", got)
		}
	})
	t.Run("closed is refused", func(t *testing.T) {
		setObservation(time.Now().Add(-time.Second), time.Now(), contract.DeliveryStageMerged, head)
		if got := check(); got != nil {
			t.Fatalf("closed PR authorized: %+v", got)
		}
	})
}

// A previously refused admission must be reconsidered after a new poll even
// when the source reports the same head and stage. This regression documents
// the liveness requirement; no production operation is performed.
func TestP2334FreshPollWithoutPendingDoesNotWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='fleet',state='waiting' WHERE id=$1`, id)
	pr := installedRecoveryTestPR(sid, time.Now())
	pr.Stage = "mq_wait"
	pr.Delivered = false
	pr.MergedAt = ""
	pr.MergeSHA = ""
	pr.Release = ""
	pr.ReleaseTarget = ""
	pr.InstalledOn = nil
	retain := func(at time.Time) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, task, pr, at)
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	retain(now.Add(-2 * time.Minute))
	lifecycleSQL(t, e, `DELETE FROM task_wake WHERE id=$1`, "task:"+id)
	retain(now)
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE id=$1`, "task:"+id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("fresh poll without a pending request scheduled an unrelated wake")
	}
}
