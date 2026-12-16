package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestReportOnlyTaskNeedsNoDelivery(t *testing.T) {
	for _, tc := range []struct {
		outcome, destination string
		want                 bool
	}{
		{"Investigation task with no code change. Report answers the task.", "", true},
		{"", "Fleet artifact attached to this task (report-only; no merge request).", true},
		{"Fix the crash and ship a reviewed pull request.", "", false},
		{"Investigation task with no code change.", "The reviewed pull request", false},
		{"report-only\nLanding: wait", "", false},
		{"Add the retry button.", "", false},
	} {
		task := db.Task{ExpectedOutcome: &tc.outcome, ResultDestination: &tc.destination}
		if got := reportOnlyTask(task); got != tc.want {
			t.Errorf("reportOnlyTask(%q, %q) = %v, want %v", tc.outcome, tc.destination, got, tc.want)
		}
	}
}

// T-FLT-1114 item 1: a report-only task with a stored report and a typed live
// check is never left waiting for delivery proof by the real wake.
func TestReportOnlyTaskSkipsDeliveryProofWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET expected_outcome='Investigation task, no code change; the report answers it.',
		completion_requirements='{"visualImpact":"nonvisual","liveCheck":"Verify the installed result","acceptance":"human"}' WHERE id=$1`, task)
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	storeOriginal(t, e, task, run)
	wakeReportTask(t, e, task)
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
	if deref(detail.WaitReason) == awaitingDeliveryProof || deref(detail.WaitReason) == awaitingLiveCheckProof {
		t.Fatalf("report-only task waits on %q", deref(detail.WaitReason))
	}
}

// T-FLT-1114 item 2: problem_recover complete_with_gap finishes a task the wake left
// waiting for delivery proof from its stored original, and records the gap text.
// It refuses while a run is live or while the task has an open, unmerged PR.
func TestStoredOriginalCompletesWithGapThroughProblemRecover(t *testing.T) {
	e := openTestCoordinator(t, false)
	const reason = "No delivery exists; the stored report answers the task."
	const project = "stored-gap"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"integration": doc{"mode": "pr"},
			"repos":       []doc{{"remote": "https://gitlab.example.com/cs/app.git"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Stored gap fixture."}},
	}}, e.ownerHeaders(), &doc{})
	setup := func(t *testing.T) (task, run, art, problem string) {
		t.Helper()
		task, session := newID(), newID()
		run, art = newID(), newID()
		lifecycleTask(t, e, task, session, run, "succeeded")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"liveCheck":"Verify the installed result","acceptance":"human"}' WHERE id=$1`, task, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, project)
		art = storeOriginal(t, e, task, run)
		lifecycleSQL(t, e, `UPDATE artifact SET project_id=$2 WHERE id=$1`, art, project)
		wakeReportTask(t, e, task)
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
		if detail.State != "waiting" || deref(detail.WaitReason) != awaitingDeliveryProof {
			t.Fatalf("task = %s (%q), want waiting for delivery proof", detail.State, deref(detail.WaitReason))
		}
		if err := e.appStore.Write(e.ctx, nil, []string{"task:" + task}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			return taskRecoveryProblem(q, row, run, session, "Delivery proof never arrived.", "delivery")
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
			taskRecoveryCause(task, "delivery")).Scan(&problem); err != nil {
			t.Fatal(err)
		}
		return task, run, art, problem
	}
	recoverGap := func(t *testing.T, problem string) (int, map[string]any) {
		t.Helper()
		return e.callJSON(t, "POST", "/api/ops/problem_recover",
			doc{"id": problem, "action": "complete_with_gap", "reason": reason}, e.ownerHeaders())
	}

	t.Run("completes", func(t *testing.T) {
		task, _, art, problem := setup(t)
		if status, body := recoverGap(t, problem); status != 200 {
			t.Fatalf("problem_recover = %d %v, want 200", status, body)
		}
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
		if detail.State != "completed" || !slices.Equal(detail.AcceptedArtifactIds, []string{art}) {
			t.Fatalf("task = %s, accepted %v; want completed with %s", detail.State, detail.AcceptedArtifactIds, art)
		}
		var recorded int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
			WHERE target='task:'||$1 AND position($2 in coalesce(payload::text,'')||coalesce(value::text,''))>0`,
			task, reason).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if recorded == 0 {
			t.Fatalf("gap text %q not recorded for task %s", reason, task)
		}
	})

	t.Run("refuses-live-run", func(t *testing.T) {
		task, _, _, problem := setup(t)
		// A session-linked run still running (task_id unset) is live work on the task.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at,project_id)
			SELECT $2,'agent_run','running','confirmed',session_id,directed_by,now(),project_id FROM execution WHERE task_id=$1 LIMIT 1`, task, newID())
		status, body := recoverGap(t, problem)
		if status != 409 || !strings.Contains(fmt.Sprint(body), "running or queued") {
			t.Fatalf("problem_recover = %d %v, want 409 for a live run", status, body)
		}
	})

	t.Run("refuses-open-pr", func(t *testing.T) {
		task, _, _, problem := setup(t)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,project_id,target,field,actor,value)
			VALUES($2,$3,'forge:fixture','code-review','fixture',jsonb_build_object('taskId',$1::text,'repo','cs/app','branch','fleet/x','headSha',repeat('a',40)))`,
			task, newID(), project)
		status, body := recoverGap(t, problem)
		if status != 409 || !strings.Contains(fmt.Sprint(body), "open, unmerged PR or MR") {
			t.Fatalf("problem_recover = %d %v, want 409 for an open PR", status, body)
		}
	})

	// T-FLT-1116 item 4: a PR or MR closed without merging no longer blocks complete_with_gap.
	t.Run("completes-closed-pr", func(t *testing.T) {
		task, _, _, problem := setup(t)
		head := strings.Repeat("a", 40)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,project_id,target,field,actor,value)
			VALUES($2,$3,'forge:fixture','code-review','fixture',jsonb_build_object('taskId',$1::text,'repo','cs/app','branch','fleet/closed','headSha',$4::text))`,
			task, newID(), project, head)
		deliveryMu.Lock()
		previous := deliveryLast
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/cs/app": {
			projects: []string{project},
			ci:       deliveryEvidence{ReadAt: time.Now(), Changes: map[int64]deliveryRevision{9: {Branch: "fleet/closed", Head: head, Closed: true}}},
		}}}
		deliveryMu.Unlock()
		t.Cleanup(func() {
			deliveryMu.Lock()
			deliveryLast = previous
			deliveryMu.Unlock()
		})
		if status, body := recoverGap(t, problem); status != 200 {
			t.Fatalf("problem_recover = %d %v, want 200 for a closed PR", status, body)
		}
	})

	// T-FLT-1116: the same repository path on another GitLab host is another change; its closure unblocks nothing.
	t.Run("closed-same-path-other-host", func(t *testing.T) {
		head := strings.Repeat("b", 40)
		for _, tc := range []struct {
			name       string
			closedHost string
			want       int
		}{
			{"other host closed", "gitlab.other.example", 409},
			{"own host closed", "gitlab.example.com", 200},
		} {
			t.Run(tc.name, func(t *testing.T) {
				task, _, _, problem := setup(t)
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,project_id,target,field,actor,value)
					VALUES($2,$3,'forge:fixture','code-review','fixture',jsonb_build_object('taskId',$1::text,'provider','gitlab',
					'host','gitlab.example.com','repo','cs/app','branch','fleet/hosts','headSha',$4::text))`, task, newID(), project, head)
				repos := map[string]*deliveryRepo{}
				for _, h := range []string{"gitlab.example.com", "gitlab.other.example"} {
					repos["gitlab:"+h+"/cs/app"] = &deliveryRepo{projects: []string{project}, ci: deliveryEvidence{ReadAt: time.Now(),
						Changes: map[int64]deliveryRevision{9: {Branch: "fleet/hosts", Head: head, Closed: h == tc.closedHost}}}}
				}
				deliveryMu.Lock()
				previous := deliveryLast
				deliveryLast = deliveryState{repos: repos}
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
				if status, body := recoverGap(t, problem); status != tc.want {
					t.Fatalf("problem_recover = %d %v, want %d", status, body, tc.want)
				}
			})
		}
	})
}

func storeOriginal(t *testing.T, e *testCoordEnv, task, run string) string {
	t.Helper()
	art := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact (id,task_id,execution_id,scope,content_hash,size,media_type,name,state,role)
		VALUES ($1,$2,$3,'prod',$4,6,'text/plain','report.md','stored','original')`,
		art, task, run, sha256hex([]byte("result")))
	return art
}

func wakeReportTask(t *testing.T, e *testCoordEnv, task string) {
	t.Helper()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
}
