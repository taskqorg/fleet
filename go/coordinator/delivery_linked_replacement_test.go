package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A change Fleet closed whose slice moved to a linked live task raises no restart-or-cancel card; an ordinary closure,
// or one with an unlinked, unpublished or unrecorded replacement, still does.
func TestDeliveryClosedLinkedReplacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	cases := []struct {
		name                           string
		retired, linked, publish, live bool
		wantCard                       bool
	}{
		{"proven supersession", true, true, true, true, false},
		{"ordinary closure", false, false, false, false, true},
		{"no managed closure record", false, true, true, true, true},
		{"no dependency link", true, false, true, true, true},
		{"replacement published nothing", true, true, false, true, true},
		{"replacement finished", true, true, true, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			project, repo, taskID, _, _, head, branch, _, ref, read := setupClosedChangeFixture(t, e, "linked-"+strings.ReplaceAll(c.name, " ", "-"), "main", true)
			if c.retired {
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
				VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $8::bigint, 42, $4, 'main', 'fleet/', $5, $6, true, 'closed', $7, 'invented-bot')`,
					newID(), project, repo, branch, head, testOwnerEmail, time.Now().Format(time.RFC3339), time.Now().UnixNano())
			}
			repTask, repSid, repRun := newID(), newID(), newID()
			lifecycleTask(t, e, repTask, repSid, repRun, "succeeded")
			state := "in_progress"
			if !c.live {
				state = "cancelled"
			}
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state=$3::task_state WHERE id=$1", repTask, project, state)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", repRun, project)
			if c.linked {
				lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", repTask, taskID, project)
			}
			if c.publish {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: &repRun, Number: 43, State: "OPEN",
						Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: strings.Repeat("b", 40), Branch: "fleet/" + repSid, BaseBranch: ptr("main"),
					}, auditExtra{ProjectID: ptr(project)})
				}); err != nil {
					t.Fatal(err)
				}
			}
			// The replacement's own change is outside this check; its read defers.
			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, func(ctx context.Context, p, tool string, args map[string]string) ([]byte, error) {
				if args["number"] == "43" {
					return nil, fail(503, "temporary error")
				}
				return read(ctx, p, tool, args)
			})
			var cards int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&cards); err != nil {
				t.Fatal(err)
			}
			if (cards > 0) != c.wantCard {
				t.Fatalf("open cards = %d, want card %v", cards, c.wantCard)
			}
		})
	}
}
