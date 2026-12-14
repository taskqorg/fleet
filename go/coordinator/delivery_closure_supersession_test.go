package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type supersessionFixture struct {
	project, repo, taskID, linkedID string
	linkedRun, head, branch         string
	ref                             contract.RepoRef
	read                            deliveryRecoveryRead
	closedAt                        time.Time
}

// supersessionScenario closes request 42 of taskID at closedAt on the forge and moves its slice to a linked live task
// that publishes request 2167 (invented numbers). Each case then changes one part of the proof.
func supersessionScenario(t *testing.T, e *testCoordEnv, slug string) supersessionFixture {
	t.Helper()
	project, repo, taskID, _, _, head, branch, _, ref, base := setupClosedChangeFixture(t, e, slug, "main", false)
	f := supersessionFixture{project: project, repo: repo, taskID: taskID, head: head, branch: branch, ref: ref,
		closedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)}
	f.read = func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		out, err := base(ctx, projectID, tool, args)
		if tool == "pull_get" && err == nil {
			var pr ghPull
			if jerr := json.Unmarshal(out, &pr); jerr != nil {
				return nil, jerr
			}
			pr.ClosedAt = f.closedAt.Format(time.RFC3339Nano)
			return jsonBytes(pr), nil
		}
		return out, err
	}
	f.linkedID, f.linkedRun = newID(), newID()
	lifecycleTask(t, e, f.linkedID, newID(), f.linkedRun, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='in_progress' WHERE id=$1", f.linkedID, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", f.linkedRun, project)
	lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'revision_of',$3)",
		f.linkedID, taskID, project)
	return f
}

func (f supersessionFixture) retire(t *testing.T, e *testCoordEnv, number int64, head string, closedAt time.Time) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
		provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
		VALUES ($1, $2, $1, 'github', 'github.com', $3, $3, $9, $4, $5, 'main', 'fleet/', $6, $7, true, 'closed', $8, 'test')`,
		newID(), f.project, f.repo, number, f.branch, head, testOwnerEmail, closedAt.Format(time.RFC3339Nano), time.Now().UnixNano())
}

func (f supersessionFixture) publish(t *testing.T, e *testCoordEnv, number, state string) {
	t.Helper()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+f.repo, "status", nil, map[string]any{
			"provider": "github", "host": "github.com", "repo": f.repo, "number": number, "branch": "fleet/linked",
			"baseBranch": "main", "headSha": strings.Repeat("b", 40), "state": state, "sourceExecutionId": f.linkedRun,
		}, auditExtra{ProjectID: &f.project})
	}); err != nil {
		t.Fatal(err)
	}
}

func (f supersessionFixture) counts(t *testing.T, e *testCoordEnv) (open int, skipped bool) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, f.taskID).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM audit_log WHERE target='task:'||$1
		AND field='delivery-recovery-skip' AND value->>'reason'='change-superseded-by-linked-task')`, f.taskID).Scan(&skipped); err != nil {
		t.Fatal(err)
	}
	return
}

func TestDeliveryClosureSupersededByLinkedTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	poll := func(f supersessionFixture) {
		deliveryCIWorkerPass(e.ctx, e.app, f.ref, []string{f.project}, nil, f.read)
	}

	t.Run("proof raises no card", func(t *testing.T) {
		f := supersessionScenario(t, e, "proven")
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		poll(f)
		if open, skipped := f.counts(t, e); open != 0 || !skipped {
			t.Fatalf("proven closure: open questions %d, skip audited %t", open, skipped)
		}
	})

	t.Run("ordinary closure keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "ordinary")
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("ordinary closure: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("reopened and reclosed keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "reclosed")
		f.retire(t, e, 42, f.head, f.closedAt.Add(-30*time.Minute)) // the earlier closure
		f.publish(t, e, "2167", "open")
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("reclosed request: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("closed replacement keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "closed-replacement")
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		f.publish(t, e, "2167", "closed")
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("closed replacement: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("unlinked task keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "unlinked")
		lifecycleSQL(t, e, "DELETE FROM task_dependency WHERE task_id=$1", f.linkedID)
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("unlinked task: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("replacement closed by Fleet retirement keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "retired-replacement")
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
			provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
			VALUES ($1, $2, $1, 'github', 'github.com', $3, $3, $4, 2167, 'fleet/linked', 'main', 'fleet/', $5, $6, true, 'closed', $7, 'test')`,
			newID(), f.project, f.repo, time.Now().UnixNano()+1, strings.Repeat("b", 40), testOwnerEmail, time.Now().Format(time.RFC3339Nano))
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("retired replacement: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("replacement reopened after its retirement supersedes", func(t *testing.T) {
		f := supersessionScenario(t, e, "reopened-replacement")
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
			provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
			VALUES ($1, $2, $1, 'github', 'github.com', upper($3), $3, $4, 2167, 'fleet/linked', 'main', 'fleet/', $5, $6, true, 'closed', $7, 'test')`,
			newID(), f.project, f.repo, time.Now().UnixNano()+2, strings.Repeat("b", 40), testOwnerEmail, time.Now().Add(-time.Minute).Format(time.RFC3339Nano))
		f.publish(t, e, "2167", "open")
		poll(f)
		if open, skipped := f.counts(t, e); open != 0 || !skipped {
			t.Fatalf("reopened replacement: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("late-delivered open receipt predating retirement keeps the card", func(t *testing.T) {
		f := supersessionScenario(t, e, "late-open")
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		lifecycleSQL(t, e, `UPDATE audit_log SET value=jsonb_set(value,'{result}',jsonb_build_object('observedAt',$2::text))
			WHERE target=$1 AND value->>'number'='2167'`, "publishing:"+f.repo, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339Nano))
		lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
			provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
			VALUES ($1, $2, $1, 'github', 'github.com', $3, $3, $4, 2167, 'fleet/linked', 'main', 'fleet/', $5, $6, true, 'closed', $7, 'test')`,
			newID(), f.project, f.repo, time.Now().UnixNano()+3, strings.Repeat("b", 40), testOwnerEmail, time.Now().Add(-time.Hour).Format(time.RFC3339Nano))
		poll(f)
		if open, skipped := f.counts(t, e); open != 1 || skipped {
			t.Fatalf("late open receipt: open questions %d, skipped %t", open, skipped)
		}
	})

	t.Run("a later retained closure time than the card is not proven", func(t *testing.T) {
		f := supersessionScenario(t, e, "later-closure")
		poll(f)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, f.taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `DELETE FROM task_delivery_result WHERE task_id=$1`, f.taskID)
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key,stage_since)
			VALUES ($1,$2,$3::jsonb,'invented-key',now())`,
			f.taskID, f.project, string(jsonBytes(map[string]any{"repo": f.repo, "number": 42, "url": "https://github.com/" + f.repo + "/pull/42",
				"branch": f.branch, "headSha": f.head, "stage": "closed", "closedAt": f.closedAt.Add(10 * time.Minute).Format(time.RFC3339Nano)})))
		f.retire(t, e, 42, f.head, f.closedAt)
		f.publish(t, e, "2167", "open")
		if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": qid, "answer": closedChangeCancel}, e.ownerHeaders()); code == 409 &&
			reply["message"] == supersededByLinkedTaskQuestion {
			t.Fatalf("reclosed request treated as superseded: %d %v", code, reply)
		}
	})

	for _, pre := range []bool{false, true} {
		name := "stale card is refused and withdrawn"
		if pre {
			name = "pre-rollout stale card is refused and withdrawn"
		}
		t.Run(name, func(t *testing.T) {
			f := supersessionScenario(t, e, strings.ReplaceAll(name, " ", "-"))
			poll(f) // no proof yet: the card is raised
			var qid string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, f.taskID).Scan(&qid); err != nil {
				t.Fatal(err)
			}
			if pre {
				lifecycleSQL(t, e, `UPDATE question SET data=data #- '{closedChange,closedAt}' WHERE id=$1`, qid)
				lifecycleSQL(t, e, `DELETE FROM task_delivery_result WHERE task_id=$1`, f.taskID)
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key,stage_since)
					VALUES ($1,$2,$3::jsonb,'invented-key',$4)`,
					f.taskID, f.project, string(jsonBytes(map[string]any{"repo": f.repo, "number": 42, "url": "https://github.com/" + f.repo + "/pull/42",
						"branch": f.branch, "headSha": f.head, "stage": "closed", "closedAt": f.closedAt.Format(time.RFC3339Nano)})), f.closedAt)
			}
			f.retire(t, e, 42, f.head, f.closedAt)
			f.publish(t, e, "2167", "open")
			if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": qid, "answer": closedChangeCancel}, e.ownerHeaders()); code != 409 ||
				reply["message"] != supersededByLinkedTaskQuestion {
				t.Fatalf("answer = %d %v", code, reply)
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, f.taskID).Scan(&state); err != nil || state == "cancelled" {
				t.Fatalf("task state %q, err %v", state, err)
			}
		})
	}
}
