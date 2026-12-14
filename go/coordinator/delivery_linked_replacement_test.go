package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type linkedCase struct {
	name                           string
	retired, linked, publish, live bool
	retiredBeforeClose             time.Duration // retirement recorded this long before the forge's closure
	retiredHead                    string        // empty: the closed head
	wantCard                       bool
}

// A change Fleet closed whose slice moved to a linked live task raises no restart-or-cancel card; an ordinary closure,
// or one with an unlinked, unpublished, unrecorded or mismatched replacement, still does.
func TestDeliveryClosedLinkedReplacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	cases := []linkedCase{
		{name: "proven supersession", retired: true, linked: true, publish: true, live: true},
		{name: "ordinary closure", wantCard: true},
		{name: "no managed closure record", linked: true, publish: true, live: true, wantCard: true},
		{name: "no dependency link", retired: true, publish: true, live: true, wantCard: true},
		{name: "replacement published nothing", retired: true, linked: true, live: true, wantCard: true},
		{name: "replacement finished", retired: true, linked: true, publish: true, wantCard: true},
		{name: "retirement predates the forge closure", retired: true, linked: true, publish: true, live: true, retiredBeforeClose: 3 * time.Hour, wantCard: true},
		{name: "retirement after the forge closure", retired: true, linked: true, publish: true, live: true, retiredBeforeClose: -time.Second, wantCard: true},
		{name: "retirement of another head", retired: true, linked: true, publish: true, live: true, retiredHead: strings.Repeat("c", 40), wantCard: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			closedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			project, repo, taskID, _, _, head, branch, _, ref, read := setupClosedChangeFixture(t, e, "linked-"+strings.ReplaceAll(c.name, " ", "-"), "main", true)
			if c.retired {
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
				VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $8::bigint, 42, $4, 'main', 'fleet/', $5, $6, true, 'closed', $7, 'invented-bot')`,
					newID(), project, repo, branch, firstString(c.retiredHead, head),
					testOwnerEmail, closedAt.Add(-c.retiredBeforeClose).Format(time.RFC3339Nano), time.Now().UnixNano())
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
			publish := func() {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: &repRun, Number: 43, State: "OPEN",
						Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: strings.Repeat("b", 40), Branch: "fleet/" + repSid, BaseBranch: ptr("main"),
					}, auditExtra{ProjectID: ptr(project)})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if c.publish {
				publish()
			}
			// The forge reports its own closure time; the replacement's own change is outside this check, so its read defers.
			pass := func() {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, func(ctx context.Context, p, tool string, args map[string]string) ([]byte, error) {
					if args["number"] == "43" {
						return nil, fail(503, "temporary error")
					}
					out, err := read(ctx, p, tool, args)
					if tool == "pull_get" && err == nil {
						var pr map[string]any
						if err := json.Unmarshal(out, &pr); err != nil {
							t.Fatal(err)
						}
						pr["closed_at"] = closedAt.Format(time.RFC3339)
						return jsonBytes(pr), nil
					}
					return out, err
				})
			}
			openCards := func() (n int) {
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			pass()
			if got := openCards(); (got > 0) != c.wantCard {
				t.Fatalf("open cards = %d, want card %v", got, c.wantCard)
			}
			// A card raised before the replacement published is stale once the replacement and its retirement are recorded.
			if c.name == "ordinary closure" {
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
				VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $7::bigint, 42, $4, 'main', 'fleet/', $5, $6, true, 'closed', $8, 'invented-bot')`,
					newID(), project, repo, branch, head, testOwnerEmail, time.Now().UnixNano(), closedAt.Format(time.RFC3339Nano))
				lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=$1", repTask)
				lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", repTask, taskID, project)
				publish()
				var qid string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
					t.Fatal(err)
				}
				check := func() {
					err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						row, err := resolveQuestionForAnswer(q, qid)
						if err != nil {
							return err
						}
						reason, err := staleDeliveryQuestionReason(q, row)
						if reason != supersededClosedQuestion {
							t.Fatalf("stale reason = %q, err %v", reason, err)
						}
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				check()
				// A card open before closure times were recorded is guarded by the retirement recorded before it was asked.
				lifecycleSQL(t, e, `UPDATE question SET data = jsonb_set(data, '{closedChange}', (data->'closedChange') - 'closedAt') WHERE id=$1`, qid)
				check()
			}
		})
	}
}
