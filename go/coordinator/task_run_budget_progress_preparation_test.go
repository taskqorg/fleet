package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTaskProgressReviewPreparationFailureAtBudget(t *testing.T) {
	for _, tc := range []struct {
		name                                    string
		spend, started, unconfirmed, writerTurn bool
	}{
		{name: "writer_after_failed_preparation", writerTurn: true},
		{name: "failed_preparation_no_spend"},
		{name: "failed_preparation_with_spend", spend: true},
		{name: "failed_after_confirmed_start", started: true},
		{name: "unconfirmed_preparation_failure", unconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, task, writer, author, hostHeaders := budgetReviewFixtureWithLimit(t, testOwnerEmail, 15)
			const (
				project = fleetReviewProject
				head    = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
				host    = "gitlab.ufobe.com"
				repo    = "gradus/cyprusbz-next"
			)
			branch := "fleet/" + author
			lifecycleSQL(t, e, `INSERT INTO audit_log (id,actor,target,field,value,project_id)
				VALUES($1,'fixture',$2,'publish_draft',$3,$4)`, newID(), "publishing:"+repo,
				jsonBytes(doc{"provider": "gitlab", "host": host, "repo": repo, "number": 216, "branch": branch, "baseBranch": "main",
					"headSha": head, "state": "OPEN", "outcome": "completed", "sourceExecutionId": writer}), project)
			now := time.Now().UTC()
			deliveryMu.Lock()
			saved := deliveryLast
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"fixture": {
				projects: []string{project}, ci: deliveryEvidence{ReadProject: project, OpenListStartedAt: now, OpenListReadAt: now, ReadAt: now},
				items: []contract.DeliveryItem{{ProjectId: project, Provider: ptr("gitlab"), Host: ptr(host), Repo: repo, Number: 216,
					Branch: &branch, HeadSha: ptr(head), Stage: contract.DeliveryStagePrOpen, IsDraft: ptr(true)}},
			}}}
			deliveryMu.Unlock()
			t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
			seedOther := func(n int) {
				t.Helper()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at)
					SELECT 'progress-counted-'||g,'agent_run','succeeded','confirmed',$1,$2,$3,$4,now()-interval '3 minutes',now()-interval '2 minutes'
					FROM generate_series(1,$5::int) g`, task, author, project, testOwnerEmail, n)
			}
			start := func(id string) (int, map[string]any) {
				t.Helper()
				return e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": project, "requestId": id,
					"role": "reviewer", "access": "read", "branch": false, "reviewBranch": branch, "reviewHeadSha": head,
					"callerSessionId": author, "callerExecutionId": writer, "text": "Review the exact published head."}, e.ownerHeaders())
			}
			counts := func() (count, spends, reviewRows int64) {
				t.Helper()
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					var err error
					count, err = taskRunBudgetCount(q, task, false)
					if err != nil {
						return err
					}
					spends, err = q.db().TaskAutomaticProgressSpends(q.ctx(), task)
					if err != nil {
						return err
					}
					reviewRows, err = q.db().TaskProgressExistingReview(q.ctx(), db.TaskProgressExistingReviewParams{ProjectID: project, TaskID: task, Head: head})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			expect := func(wantCount, wantSpends, wantReviewRows int64) {
				t.Helper()
				n, s, r := counts()
				t.Logf("ordinary count=%d progress spends=%d existing exact-head reviewers=%d", n, s, r)
				if n != wantCount || s != wantSpends || r != wantReviewRows {
					t.Fatalf("budget evidence got %d/%d/%d, want %d/%d/%d", n, s, r, wantCount, wantSpends, wantReviewRows)
				}
			}
			if tc.spend {
				seedOther(14)
			}
			status, first := start("prior-review-request")
			run := astr(first["executionId"])
			if status != http.StatusOK || run == "" {
				t.Fatalf("first request: %d %+v", status, first)
			}
			const machine = "sr-start-host"
			var command dispatchStartCommand
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				x, err := executionGetAs[dispatchExecution](q, run)
				if err != nil {
					return err
				}
				x.HostID = ptr(machine)
				command, err = e.app.startCommand(q, &x, machine, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			payload := contract.PollRequest{HostId: machine, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
				Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"}}
			if c, b := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", payload, hostHeaders); c != http.StatusOK {
				t.Fatalf("local host poll: %d %+v", c, b)
			}
			if tc.started {
				replayLaunchReceipt(t, e, hostHeaders, machine, command.ID, run, contract.ReceiptStatusStarted, "")
			}
			// Use the same problem text for both controls so only the start or observation evidence can distinguish them.
			replayLaunchReceipt(t, e, hostHeaders, machine, command.ID, run, contract.ReceiptStatusFailed,
				"preparation failed: fixture instruction source unavailable")
			if tc.unconfirmed {
				lifecycleSQL(t, e, `UPDATE execution SET observation='unconfirmed' WHERE id=$1`, run)
			}
			if tc.started {
				seedOther(13)
			} else if !tc.spend {
				seedOther(14)
			}
			var startRecorded bool
			var terminal string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, started_at IS NOT NULL FROM execution WHERE id=$1`, run).Scan(&terminal, &startRecorded); err != nil || terminal != "failed" || startRecorded != tc.started {
				t.Fatalf("prior reviewer state=%s started=%t (%v)", terminal, startRecorded, err)
			}
			wantSpends := int64(0)
			if tc.spend {
				wantSpends = 1
			}
			eligible := !tc.spend && !tc.started && !tc.unconfirmed
			wantReviewRows := int64(1)
			if eligible {
				wantReviewRows = 0
			}
			expect(15, wantSpends, wantReviewRows)
			if status, body := start("prior-review-request"); status != http.StatusOK || astr(body["executionId"]) != run {
				t.Fatalf("old request did not return old execution: %d %+v", status, body)
			}
			expect(15, wantSpends, wantReviewRows)
			writerRequest := func(id string) error {
				return e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					session, err := sessionByID(q, author)
					if err != nil {
						return err
					}
					_, err = agentEnqueue(q, &session, "Request independent review.", id, nil, nil, "",
						&agentProvenance{Source: "wake", AutomationSource: "task-recovery"})
					return err
				})
			}
			if tc.writerTurn {
				if err := writerRequest("request-review-after-preparation"); err != nil {
					t.Fatal(err)
				}
				var kind string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'kind' FROM audit_log WHERE target=$1 AND field='run-budget-progress'`, "task:"+task).Scan(&kind); err != nil || kind != "writer-request-review" {
					t.Fatalf("writer did not spend its one exact-head request: %q (%v)", kind, err)
				}
				if err := writerRequest("second-request-review-after-preparation"); err == nil || !strings.Contains(err.Error(), "run budget reached (16 runs)") {
					t.Fatalf("second writer request must hit the budget, got %v", err)
				}
				expect(16, 1, 0)
				return
			}
			if eligible {
				code, reply := start("new-review-request")
				replacement := astr(reply["executionId"])
				if code != http.StatusOK || replacement == "" || replacement == run {
					t.Fatalf("new request must admit a new reviewer: %d %+v", code, reply)
				}
				if code, reply := start("new-review-request"); code != http.StatusOK || astr(reply["executionId"]) != replacement {
					t.Fatalf("new request replay must return that reviewer: %d %+v", code, reply)
				}
				expect(16, 1, 2)
				// Resolve the replacement before retrying. A waiting review can be reused by a different request ID.
				lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='confirmed',ended_at=now(),
					problem='preparation failed: fixture again' WHERE id=$1`, replacement)
				expect(15, 1, 2)
				if code, reply := start("third-review-request"); code != http.StatusConflict || !strings.Contains(astr(reply["message"]), "run budget reached (15 runs)") {
					t.Fatalf("same-head spend must prevent a loop: %d %+v", code, reply)
				}
				expect(15, 1, 2)
				return
			}
			if status, body := start("new-review-request"); status != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached (15 runs)") {
				t.Fatalf("new request must hit the budget: %d %+v", status, body)
			}
			if err := writerRequest("request-review-after-blocking-review"); err == nil || !strings.Contains(err.Error(), "run budget reached (15 runs)") {
				t.Fatalf("writer must hit the same budget stop, got %v", err)
			}
			expect(15, wantSpends, 1)
			if tc.spend {
				// A reviewer bound to a different head leaves this head with only its immutable review spend.
				lifecycleSQL(t, e, `UPDATE session SET payload=jsonb_set(payload,'{reviewHead}',to_jsonb($2::text))
					WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, run, strings.Repeat("f", 40))
				expect(15, 1, 0)
				if code, reply := start("review-after-different-review-binding"); code != http.StatusConflict || !strings.Contains(astr(reply["message"]), "run budget reached (15 runs)") {
					t.Fatalf("the review spend alone must keep blocking admission: %d %+v", code, reply)
				}
				if err := writerRequest("writer-without-visible-reviewer"); err != nil {
					t.Fatalf("a review spend alone does not consume the writer's request-review turn: %v", err)
				}
				expect(16, 2, 0)
			}
		})
	}
}
