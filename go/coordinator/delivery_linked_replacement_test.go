package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type linkedReplacementCase struct {
	name                 string
	retired              bool
	linked               bool
	reverseLink          bool
	publish              bool
	live                 bool
	absentForgeClosedAt  bool
	retiredBeforeClose   time.Duration // retirement recorded this long before the forge's closure
	retiredHead          string        // empty: the closed head
	retiredBranch        string        // empty: the closed branch
	repLaterAttemptState string        // if set, a second attempt records this state on #43
	repClosePR           bool          // if true, close_pr audit row records #43 CLOSED (sourceExecutionId nil)
	repRetired           bool          // if true, forge_retirement closes #43
	repDeliveryStage     string        // if set, task_delivery_result records #43 at this stage
	wantCard             bool
}

// TestDeliveryClosedLinkedReplacement verifies the single linked-task supersession predicate
// (docs/contracts/task-lifecycle.md#recovery-and-reconciliation) across the delivery poll,
// card action eligibility, and the question_answer guard (including stale and pre-rollout cards).
func TestDeliveryClosedLinkedReplacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	cases := []linkedReplacementCase{
		{name: "proof", retired: true, linked: true, publish: true, live: true},
		{name: "proof reverse dependency", retired: true, linked: true, reverseLink: true, publish: true, live: true},
		{name: "ordinary closure", wantCard: true},
		{name: "no managed closure record", linked: true, publish: true, live: true, wantCard: true},
		{name: "absent forge closure time", retired: true, linked: true, publish: true, live: true, absentForgeClosedAt: true, wantCard: true},
		{name: "no dependency link", retired: true, publish: true, live: true, wantCard: true},
		{name: "replacement published nothing", retired: true, linked: true, live: true, wantCard: true},
		{name: "replacement task finished", retired: true, linked: true, publish: true, live: false, wantCard: true},
		{name: "reopened and reclosed later", retired: true, linked: true, publish: true, live: true, retiredBeforeClose: time.Minute, wantCard: true},
		{name: "retirement after forge closure", retired: true, linked: true, publish: true, live: true, retiredBeforeClose: -time.Second, wantCard: true},
		{name: "retirement of another head", retired: true, linked: true, publish: true, live: true, retiredHead: strings.Repeat("c", 40), wantCard: true},
		{name: "retirement of another branch", retired: true, linked: true, publish: true, live: true, retiredBranch: "fleet/other-branch", wantCard: true},
		{name: "closed replacement on later attempt", retired: true, linked: true, publish: true, live: true, repLaterAttemptState: "CLOSED", wantCard: true},
		{name: "merged replacement on later attempt", retired: true, linked: true, publish: true, live: true, repLaterAttemptState: "MERGED", wantCard: true},
		{name: "closed replacement via close-pr", retired: true, linked: true, publish: true, live: true, repClosePR: true, wantCard: true},
		{name: "closed replacement via retirement", retired: true, linked: true, publish: true, live: true, repRetired: true, wantCard: true},
		{name: "merged replacement via delivery proof", retired: true, linked: true, publish: true, live: true, repDeliveryStage: "merged", wantCard: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			closedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			slug := "linked-" + strings.ReplaceAll(c.name, " ", "-")
			project, repo, taskID, _, _, head, branch, _, ref, read := setupClosedChangeFixture(t, e, slug, "main", true)

			insertRetirement := func(reqNum int64, srcBranch, sha string, at time.Time) {
				lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
				VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $8::bigint, $9, $4, 'main', 'fleet/', $5, $6, true, 'closed', $7, 'invented-bot')`,
					newID(), project, repo, srcBranch, sha,
					testOwnerEmail, at.Format(time.RFC3339Nano), time.Now().UnixNano(), reqNum)
			}

			if c.retired {
				insertRetirement(42, firstString(c.retiredBranch, branch), firstString(c.retiredHead, head), closedAt.Add(-c.retiredBeforeClose))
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
				if c.reverseLink {
					lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", taskID, repTask, project)
				} else {
					lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", repTask, taskID, project)
				}
			}

			repHead := strings.Repeat("b", 40)
			repBranch := "fleet/" + repSid
			writePubAudit := func(field string, execID *string, pubState string) {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return audit(q, "publishing:"+repo, field, nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: execID, Number: 43, State: pubState,
						Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: repHead, Branch: repBranch, BaseBranch: ptr("main"),
					}, auditExtra{ProjectID: ptr(project)})
				}); err != nil {
					t.Fatal(err)
				}
			}

			if c.publish {
				writePubAudit("publish_draft", &repRun, "OPEN")
			}
			if c.repLaterAttemptState != "" {
				repRun2 := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id,started_at,ended_at)
				VALUES ($1,'agent_run','succeeded',$2,$3,$4,now()-interval '20 seconds',now()-interval '10 seconds')`,
					repRun2, project, repTask, repSid)
				writePubAudit("status", &repRun2, c.repLaterAttemptState)
			}
			if c.repClosePR {
				writePubAudit("close_pr", nil, "CLOSED")
			}
			if c.repRetired {
				insertRetirement(43, repBranch, repHead, time.Now().UTC().Add(time.Second))
			}
			if c.repDeliveryStage != "" {
				proof := jsonBytes(deliverySnapPR{deliveryMergedPR: deliveryMergedPR{
					Repo: repo, Number: 43, URL: "https://" + ref.Host + "/" + repo + "/pull/43", Stage: c.repDeliveryStage,
				}})
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES ($1,$2,$3::jsonb,'k1')`,
					repTask, project, string(proof))
			}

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
						if c.absentForgeClosedAt {
							delete(pr, "closed_at")
						} else {
							pr["closed_at"] = closedAt.Format(time.RFC3339)
						}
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
			if c.name == "proof" {
				var skipReason string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reason' FROM audit_log WHERE target=$1 AND field='delivery-recovery-skip' ORDER BY seq DESC LIMIT 1`,
					"task:"+taskID).Scan(&skipReason); err != nil {
					t.Fatal(err)
				}
				if skipReason != "change-superseded-by-linked-task" {
					t.Fatalf("skip reason = %q, want change-superseded-by-linked-task", skipReason)
				}
			}
		})
	}
}

// TestDeliveryClosedLinkedReplacementAnswerGuard verifies that an already-open closed-change card
// (both current cards with closedAt and pre-rollout cards without closedAt) loses eligible actions
// and is withdrawn with 409 on question_answer once linked-task supersession is proven, while
// remaining answerable if the replacement request is closed.
func TestDeliveryClosedLinkedReplacementAnswerGuard(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, preRollout := range []bool{false, true} {
		name := "stale card"
		if preRollout {
			name = "pre-rollout card"
		}
		t.Run(name, func(t *testing.T) {
			closedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			slug := "guard-" + strings.ReplaceAll(name, " ", "-")
			project, repo, taskID, _, _, head, branch, _, ref, read := setupClosedChangeFixture(t, e, slug, "main", true)

			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, func(ctx context.Context, p, tool string, args map[string]string) ([]byte, error) {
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

			var qid string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
				t.Fatal(err)
			}
			if preRollout {
				lifecycleSQL(t, e, `UPDATE question SET data = jsonb_set(data, '{closedChange}', (data->'closedChange') - 'closedAt') WHERE id=$1`, qid)
			}

			// Record matching Fleet retirement and linked live replacement task with open PR #43.
			lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
			VALUES ($1, $2, $1, 'github', 'github.com', $3, $2, $7::bigint, 42, $4, 'main', 'fleet/', $5, $6, true, 'closed', $8, 'invented-bot')`,
				newID(), project, repo, branch, head, testOwnerEmail, time.Now().UnixNano(), closedAt.Format(time.RFC3339Nano))
			repTask, repSid, repRun := newID(), newID(), newID()
			lifecycleTask(t, e, repTask, repSid, repRun, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='in_progress' WHERE id=$1", repTask, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", repRun, project)
			lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks',$3)", repTask, taskID, project)
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
					ProjectId: ptr(project), SourceExecutionId: &repRun, Number: 43, State: "OPEN",
					Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: strings.Repeat("b", 40), Branch: "fleet/" + repSid, BaseBranch: ptr("main"),
				}, auditExtra{ProjectID: ptr(project)})
			}); err != nil {
				t.Fatal(err)
			}

			// Card advertises no eligible actions once superseded.
			var listed contract.QuestionsListReply
			e.opInto(t, "questions_list", doc{"questionId": qid, "includeEligibility": true}, e.ownerHeaders(), &listed)
			if len(listed.Questions) != 1 || deref(listed.Questions[0].AnswerEligibility) != "unavailable" {
				t.Fatalf("superseded card eligibility = %+v, want unavailable", listed.Questions)
			}

			// Answering the card through question_answer refuses with 409, withdraws the card, and leaves the task open.
			code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
				"questionId": qid, "answer": closedChangeCancel,
			}, e.ownerHeaders())
			if code != 409 || body["message"] != supersededClosedQuestion {
				t.Fatalf("question_answer on superseded card: %d %v", code, body)
			}
			var qState, tState string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state::text, t.state::text FROM question q JOIN task t ON t.id=q.task_id WHERE q.id=$1`, qid).Scan(&qState, &tState); err != nil {
				t.Fatal(err)
			}
			if qState != "withdrawn" || tState == "cancelled" {
				t.Fatalf("after refused answer: question=%s task=%s, want withdrawn and not cancelled", qState, tState)
			}
		})
	}
}
