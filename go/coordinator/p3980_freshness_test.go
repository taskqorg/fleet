package main

import (
	"context"
	"fleet/contract"
	"fleet/coordinator/db"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestP3980ObservationFence(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	task, sid := newID(), newID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)`, task, project, testOwnerEmail)
	old := installedRecoveryTestPR(sid, now.Add(-time.Hour))
	old.Stage = "pr_failed"
	old.Delivered = false
	old.MergedAt = ""
	old.MergeSHA = ""
	newer := old
	newer.Stage = "mq_wait"
	newer.HeadSHA = strings.Repeat("c", 40)
	write := func(pr deliveryMergedPR, at time.Time) {
		t.Helper()
		err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, row, pr, at)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(old, now.Add(-time.Minute))
	for _, stage := range []string{"pr_open", "pr_ci", "mq_wait", "mq_ci"} {
		lifecycleSQL(t, e, `UPDATE task_wake SET disposition='fixture completed' WHERE id=$1`, "task:"+task)
		pending := newer
		pending.Stage = stage
		write(pending, now)
		var head string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'headSha' FROM task_delivery_result WHERE task_id=$1`, task).Scan(&head); err != nil || head != old.HeadSHA {
			t.Fatalf("unconfirmed %s erased the failed confirmation premise: head=%s err=%v", stage, head, err)
		}
		var runnable bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition IS NULL FROM task_wake WHERE id=$1`, "task:"+task).Scan(&runnable); err != nil || !runnable {
			t.Fatalf("unconfirmed %s did not wake exact-head recovery: runnable=%t err=%v", stage, runnable, err)
		}
	}
	newerFailed := newer
	newerFailed.Stage = "pr_failed"
	write(newerFailed, now)
	var failedHead string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'headSha' FROM task_delivery_result WHERE task_id=$1`, task).Scan(&failedHead); err != nil || failedHead != newer.HeadSHA {
		t.Fatalf("new failure did not replace the old head: head=%s err=%v", failedHead, err)
	}
	write(newer, now)
	write(old, now.Add(-time.Minute))
	// An older open-list request can return a pending A after B has been retained.
	// Its request-start lower bound, not its later response time, fences that write.
	old.Stage = "mq_wait"
	write(old, now.Add(-time.Minute))
	var head, stage string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'headSha',proof->>'stage' FROM task_delivery_result WHERE task_id=$1`, task).Scan(&head, &stage); err != nil || head != newer.HeadSHA || stage != "mq_wait" {
		t.Fatalf("stale write replaced new head=%s stage=%s err=%v", head, stage, err)
	}
	var before, after string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'observationAt' FROM task_delivery_result WHERE task_id=$1`, task).Scan(&before); err != nil {
		t.Fatal(err)
	}
	write(newer, now.Add(time.Minute))
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'observationAt' FROM task_delivery_result WHERE task_id=$1`, task).Scan(&after); err != nil || before != after {
		t.Fatalf("unnecessary write before=%s after=%s err=%v", before, after, err)
	}
}

func TestP3980LegacyWriteDoesNotProveFreshness(t *testing.T) {
	now := time.Now().UTC()
	proof := db.TaskDeliveryResult{Proof: []byte(`{"stage":"mq_wait"}`), StageSince: now}
	if deliveryProofObservationFresh(now, proof) {
		t.Fatal("recent database write falsely proved source freshness")
	}
	proof.Proof = []byte(`{"stage":"mq_wait","observationAt":"` + now.Add(-48*time.Hour).Format(time.RFC3339Nano) + `"}`)
	if deliveryProofObservationFresh(now, proof) {
		t.Fatal("stale source observation reported fresh")
	}
	proof.Proof = []byte(`{"stage":"mq_wait","observationAt":"` + now.Format(time.RFC3339Nano) + `"}`)
	if !deliveryProofObservationFresh(now, proof) {
		t.Fatal("current source observation not fresh")
	}
}

func TestP3980RecentlyWrittenLegacyPendingIsUnknown(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	now := time.Now().UTC().Truncate(time.Microsecond)
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-time.Minute))
	pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
	pr.Delivered = false
	pr.Stage = "mq_wait"
	pr.MergedAt = ""
	pr.MergeSHA = ""
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, task, pr)
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&reason); err != nil || !strings.Contains(reason, "status is unknown") {
		t.Fatalf("legacy missing unknown status: %s %v", reason, err)
	}
}

func TestP3980LegacyPendingConfirmedRollbackWins(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	now := time.Now().UTC()
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-time.Minute))
	pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
	pr.Delivered = false
	pr.Stage = "mq_wait"
	pr.MergedAt = ""
	pr.MergeSHA = ""
	pr.RollbackConfirmed = true
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		if err := retainTaskDelivery(q, task, pr); err != nil {
			return err
		}
		proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
		if err != nil {
			return err
		}
		got, _, err := decideDeliveredTask(q, now, task, nil, proof, pr, db.TaskAcceptanceExecutionRow{}, false)
		if err != nil || got != "delivery rolled back" {
			t.Fatalf("rollback lost priority: disposition=%q err=%v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A recent exact-head provider observation may establish freshness separately
// from a legacy row; the row's own write timestamp is never used as proof.
func TestP3980LegacyReceiptWithFreshExactHeadKeepsCustody(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	now := time.Now().UTC().Truncate(time.Microsecond)
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-time.Minute))
	pr := installedRecoveryTestPR(sid, now.Add(-time.Hour))
	pr.Delivered = false
	pr.Stage = "mq_wait"
	pr.MergedAt = ""
	pr.MergeSHA = ""
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		return retainTaskDelivery(q, task, pr)
	}); err != nil {
		t.Fatal(err)
	}
	branch, head := pr.Branch, pr.HeadSHA
	swapDelivery(t,
		map[string]*deliveryRepo{githubPublicRepo: {projects: []string{project}, ci: deliveryEvidence{OpenListReadAt: now, OpenListStartedAt: now, ReadAt: now}, items: []contract.DeliveryItem{{Repo: githubPublicRepo, Number: pr.Number, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStageMqWait}}}},
		map[string]cachedPublishingRecord{"older": {PublishingRecord: contract.PublishingRecord{
			ProjectId: project, Provider: contract.PublishingProviderGithub, Host: "github.com", Repo: githubPublicRepo,
			Number: pr.Number, Branch: &branch, HeadSha: &head, Stage: string(contract.DeliveryStageMqWait), State: ptr("OPEN"),
		}, observedAt: now.Add(-time.Hour)}})
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&n); err != nil || n != 0 {
		t.Fatalf("fresh matching observation suppressed: problems=%d err=%v", n, err)
	}
}

// A cache hit preserves the actual source request's start rather than inventing
// a new one when the caller reads a cached reply.
func TestP3980CachedReadRetainsSourceStart(t *testing.T) {
	key := "p3980-cache-" + newID()
	sourceStart := time.Now().Add(-2 * time.Minute)
	githubMu.Lock()
	githubCache[key] = githubCached{at: time.Now(), startedAt: sourceStart, body: []byte("pending A")}
	githubMu.Unlock()
	t.Cleanup(func() { githubMu.Lock(); delete(githubCache, key); githubMu.Unlock() })
	var got time.Time
	ctx := context.WithValue(context.Background(), forgeStartedAtKey{}, &got)
	b, err := githubOnce(ctx, key, time.Minute, func() ([]byte, error) { return nil, fmt.Errorf("unexpected fetch") }, func(error) bool { return true })
	if err != nil || string(b) != "pending A" || !got.Equal(sourceStart) {
		t.Fatalf("cached source start: got=%v want=%v body=%q err=%v", got, sourceStart, b, err)
	}
}

// An unknown open-list timestamp cannot discard independently established merge evidence.
func TestP3980MergeWithoutOpenListStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://gitlab.example.com/taskqorg/fleet.git", "forge": "gitlab"})
	for _, gitlab := range []bool{false, true} {
		t.Run(fmt.Sprintf("gitlab=%v", gitlab), func(t *testing.T) {
			id, sid := newID(), newID()
			now := time.Now().UTC().Truncate(time.Microsecond)
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting',$2,$3)`, id, project, testOwnerEmail)
			old := installedRecoveryTestPR(sid, now.Add(-time.Hour))
			old.Delivered, old.MergedAt, old.MergeSHA, old.Stage = false, "", "", "mq_wait"
			if gitlab {
				old.URL = "https://gitlab.example.com/taskqorg/fleet/-/merge_requests/42"
			}
			merged := old
			merged.Stage, merged.MergedAt, merged.MergeSHA = "releasing", now.Format(time.RFC3339), strings.Repeat("d", 40)
			err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, task, old, now.Add(-time.Minute)); err != nil {
					return err
				}
				return retainTaskDelivery(q, task, merged, time.Time{})
			})
			if err != nil {
				t.Fatal(err)
			}
			var sha, stage string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'mergeSha', proof->>'stage' FROM task_delivery_result WHERE task_id=$1`, id).Scan(&sha, &stage); err != nil || sha != merged.MergeSHA || stage != merged.Stage {
				t.Fatalf("merge lost: sha=%q stage=%q err=%v", sha, stage, err)
			}
		})
	}
}
