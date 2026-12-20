package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTaskRunBudgetProjectSetting(t *testing.T) {
	// Absent defaults to 15.
	s, unknown, err := projectSettings(json.RawMessage(`{}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("default projectSettings: err=%v unknown=%v", err, unknown)
	}
	if got := string(s["taskRunBudget"]); got != "15" {
		t.Fatalf("default taskRunBudget = %s, want 15", got)
	}

	// Whole numbers in any JSON form normalize to canonical integers.
	validCases := []struct {
		raw  string
		want string
	}{
		{`0`, "0"},
		{`0.0`, "0"},
		{`-0.0`, "0"},
		{`2`, "2"},
		{`2.0`, "2"},
		{`2e0`, "2"},
		{`2E+0`, "2"},
		{`1.5e1`, "15"},
		{`100`, "100"},
		{`2147483648`, "2147483648"},
		{`2147483648.0`, "2147483648"},
		{`2147483648e0`, "2147483648"},
		{`1e12`, "1000000000000"},
		{`9007199254740991`, "9007199254740991"},
	}
	for _, tc := range validCases {
		in := json.RawMessage(`{"taskRunBudget":` + tc.raw + `}`)
		got, unknown, err := projectSettings(in)
		if err != nil || len(unknown) != 0 {
			t.Fatalf("taskRunBudget=%s: unexpected err=%v unknown=%v", tc.raw, err, unknown)
		}
		if string(got["taskRunBudget"]) != tc.want {
			t.Fatalf("taskRunBudget=%s: normalized=%s want=%s", tc.raw, string(got["taskRunBudget"]), tc.want)
		}
	}

	// Invalid values fail with 400 Invalid project setting taskRunBudget.
	invalidCases := []string{
		`-1`, `-2.0`, `2.5`, `0.1`, `1e-1`, `null`, `"15"`, `true`, `false`, `[]`, `{}`, `1e309`, `9007199254740992`, `99999999999999999999`,
	}
	for _, raw := range invalidCases {
		in := json.RawMessage(`{"taskRunBudget":` + raw + `}`)
		_, _, err := projectSettings(in)
		var he *HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusBadRequest || !strings.Contains(he.Msg, "taskRunBudget") {
			t.Fatalf("taskRunBudget=%s: got err=%v, want 400 mentioning taskRunBudget", raw, err)
		}
	}
}

func TestTaskRunBudgetCountsAndEnforces(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", json.RawMessage(`{
		"requestId":"budget-proj-create",
		"id":"budget-proj",
		"content":{
			"settings":{
				"id":"budget-proj",
				"name":"Budget Project",
				"contextFiles":["rules.md"],
				"roles":{"worker":"coding-worker","reviewer":"claude-reviewer","pm":"pm"},
				"taskRunBudget":4.0
			},
			"contextFiles":[{"path":"rules.md","text":"Invented budget fixture."}]
		}
	}`), e.ownerHeaders(), &proj)

	var created struct {
		ID   string `json:"id"`
		Code string `json:"code"`
	}
	e.opInto(t, "task_create", doc{
		"requestId":       "budget-task-1",
		"projectId":       pid,
		"title":           "Budgeted task",
		"expectedOutcome": "Verify per-task run budget.",
	}, e.ownerHeaders(), &created)
	taskID := created.ID
	if taskID == "" {
		t.Fatal("expected created task id")
	}

	// Non-agent_run rows and tombstoned agent_run rows on this task must not count toward the budget.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data)
		VALUES ('budget-host-job','host_job','succeeded',$1,$2,'{}'),
		       ('budget-tool-run','tool_run','succeeded',$1,$2,'{}')`, pid, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,tombstoned_at,data)
		VALUES ('budget-tombstoned','agent_run','failed',$1,$2,now(),'{}')`, pid, taskID)

	// 1. Writer run (unpriced).
	var writerSession contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": pid,
		"taskId":    taskID,
		"requestId": "budget-writer-1",
		"profileId": "coding-worker",
		"text":      "First writer turn.",
	}, e.ownerHeaders(), &writerSession)
	writerExec1, _ := jsonText(writerSession.ExecutionId)
	if writerExec1 == "" {
		t.Fatal("expected writer execution id")
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, writerExec1)

	// 2. Reviewer run attributed via review_task_id (unpriced).
	var reviewRunID string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		rs := agentSession{
			ID:           "budget-review-session",
			CreatedAt:    nowMs(),
			ProjectID:    pid,
			ReviewTaskID: taskID,
			Access:       "read",
			Branch:       ptr(false),
			Role:         "reviewer",
			DirectedBy:   testOwnerEmail,
			AgentConfig:  jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"}),
		}
		if err := sessionPut(q, &rs); err != nil {
			return err
		}
		run, err := agentEnqueue(q, &rs, "Review round 1.", "budget-review-1", nil, nil, "", nil)
		if err != nil {
			return err
		}
		reviewRunID = run.ID
		return nil
	}); err != nil {
		t.Fatalf("enqueue reviewer run: %v", err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, reviewRunID)

	// 3. Replan run (read-only task-bound PM run).
	var replanSession contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": pid,
		"taskId":    taskID,
		"requestId": "budget-replan-1",
		"profileId": "pm",
		"access":    "read",
		"branch":    false,
		"text":      "Replan the task.",
	}, e.ownerHeaders(), &replanSession)
	replanExec, _ := jsonText(replanSession.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, replanExec)

	// Before reaching budget (3 < 4), no budget Problem or audit exists.
	var problemCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&problemCount); err != nil || problemCount != 0 {
		t.Fatalf("before budget: problemCount=%d err=%v, want 0", problemCount, err)
	}

	// 4. Recovery run (reaches budget = 4).
	var recoveryExec string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + writerSession.SessionId}, func(q *Request) error {
		s, err := sessionLocked(q, writerSession.SessionId)
		if err != nil {
			return err
		}
		run, err := agentEnqueue(q, &s, "Recovery continuation.", "budget-recovery-1", nil, nil, "", &agentProvenance{Source: "wake", AutomationSource: "task-recovery"})
		if err != nil {
			return err
		}
		recoveryExec = run.ID
		return nil
	}); err != nil {
		t.Fatalf("enqueue recovery run at budget: %v", err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, recoveryExec)

	// Verify audit recorded "run budget reached (4 runs)".
	var auditReason string
	var auditNext json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT coalesce(payload->>'reason',''), value FROM audit_log WHERE target=$1 AND field='run-budget' ORDER BY seq DESC LIMIT 1`,
		"task:"+taskID).Scan(&auditReason, &auditNext); err != nil {
		t.Fatalf("read run-budget audit: %v", err)
	}
	if auditReason != "run budget reached (4 runs)" {
		t.Fatalf("audit reason = %q, want %q", auditReason, "run budget reached (4 runs)")
	}
	var auditVal taskRunBudgetAudit
	if err := json.Unmarshal(auditNext, &auditVal); err != nil || auditVal.Count != 4 || auditVal.Budget != 4 || auditVal.ExecutionID != recoveryExec {
		t.Fatalf("audit next = %s (err=%v), want count=4 budget=4 executionId=%s", string(auditNext), err, recoveryExec)
	}

	// Verify exactly one open Problem with count and budget.
	var probText string
	var probData json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&problemCount); err != nil || problemCount != 1 {
		t.Fatalf("at budget: problemCount=%d err=%v, want 1", problemCount, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT text, data FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&probText, &probData); err != nil {
		t.Fatalf("read budget problem: %v", err)
	}
	if !strings.Contains(probText, "run budget reached (4 runs)") {
		t.Fatalf("problem text = %q, want substring %q", probText, "run budget reached (4 runs)")
	}
	var pd taskRunBudgetProblemData
	if err := json.Unmarshal(probData, &pd); err != nil || pd.Count != 4 || pd.Budget != 4 || pd.TaskID != taskID || pd.ExecutionID != recoveryExec {
		t.Fatalf("problem data = %s (err=%v), want count=4 budget=4 taskId=%s executionId=%s", string(probData), err, taskID, recoveryExec)
	}

	// 5. At the budget, no new writer or reviewer run is admitted.
	code, body := e.callJSON(t, "POST", "/api/ops/message_send", doc{
		"sessionId": writerSession.SessionId,
		"requestId": "budget-writer-over",
		"text":      "Should be refused.",
	}, e.ownerHeaders())
	if code != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached (4 runs)") {
		t.Fatalf("over-budget message_send = %d %+v, want 409 run budget reached (4 runs)", code, body)
	}

	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		rs, err := sessionByID(q, "budget-review-session")
		if err != nil {
			return err
		}
		_, err = agentEnqueue(q, &rs, "Review round 2.", "budget-review-over", nil, nil, "", nil)
		return err
	}); err == nil || !strings.Contains(err.Error(), "run budget reached (4 runs)") {
		t.Fatalf("over-budget reviewer enqueue = %v, want run budget reached (4 runs)", err)
	}

	// Count remains 4 and Problem count remains 1.
	var totalRuns int64
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM execution WHERE (task_id=$1 OR review_task_id=$1) AND kind='agent_run' AND tombstoned_at IS NULL`,
		taskID).Scan(&totalRuns); err != nil || totalRuns != 4 {
		t.Fatalf("totalRuns=%d err=%v, want 4", totalRuns, err)
	}

	// The Problem carries runs by kind and a ready proposal; a task text too short to narrow gets one owner question.
	var full struct {
		Kinds    []taskRunBudgetKind    `json:"kinds"`
		Proposal *taskRunBudgetProposal `json:"proposal"`
	}
	if err := json.Unmarshal(probData, &full); err != nil || full.Proposal == nil || full.Proposal.Kind != "question" || full.Proposal.Text == "" {
		t.Fatalf("problem proposal = %+v err=%v, want one owner question", full.Proposal, err)
	}
	byKind := map[string]int64{}
	for _, k := range full.Kinds {
		byKind[k.Kind] += k.Runs
	}
	if byKind["reviewer"] != 1 || byKind["writer"] != 3 {
		t.Fatalf("runs by kind = %v, want writer 3 reviewer 1", byKind)
	}

	// The server states the reached budget on the task and on its task_page row while no non-tool run is active.
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
	if detail.RunBudgetRuns == nil || *detail.RunBudgetRuns != 4 {
		t.Fatalf("task_get runBudgetRuns = %v, want 4", detail.RunBudgetRuns)
	}
	var page contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"projectId": []string{pid}}, "limit": 10}, e.ownerHeaders(), &page)
	var seen bool
	for _, r := range page.Tasks {
		if r.Id == taskID {
			seen = true
			if r.RunBudgetRuns == nil || *r.RunBudgetRuns != 4 {
				t.Fatalf("task_page runBudgetRuns = %v, want 4", r.RunBudgetRuns)
			}
		}
	}
	if !seen {
		t.Fatal("task_page lacks the budgeted task")
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='running',task_id=$2 WHERE id=$1`, writerExec1, taskID)
	var active contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &active)
	if active.RunBudgetRuns != nil {
		t.Fatalf("task_get runBudgetRuns with an active run = %d, want absent", *active.RunBudgetRuns)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, writerExec1)
	// A reviewer run attributed only by review_task_id also counts as active.
	lifecycleSQL(t, e, `UPDATE execution SET state='running' WHERE id=$1`, reviewRunID)
	var reviewing contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &reviewing)
	if reviewing.RunBudgetRuns != nil {
		t.Fatalf("task_get runBudgetRuns with an active reviewer run = %d, want absent", *reviewing.RunBudgetRuns)
	}
	var reviewingPage contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"projectId": []string{pid}}, "limit": 10}, e.ownerHeaders(), &reviewingPage)
	for _, r := range reviewingPage.Tasks {
		if r.Id == taskID && r.RunBudgetRuns != nil {
			t.Fatalf("task_page runBudgetRuns with an active reviewer run = %d, want absent", *r.RunBudgetRuns)
		}
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, reviewRunID)
	var openState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&openState); err != nil {
		t.Fatal(err)
	}
	pageBudget := func(state string) (*int64, bool) {
		var p contract.TaskPageReply
		e.opInto(t, "task_page", doc{"filter": doc{"projectId": []string{pid}, "state": []string{state}}, "limit": 10}, e.ownerHeaders(), &p)
		for _, r := range p.Tasks {
			if r.Id == taskID {
				return r.RunBudgetRuns, true
			}
		}
		return nil, false
	}
	// An active pipeline run of the task hides the label; a tombstoned one does not.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id) VALUES('budget-pipeline-run','pipeline_run','running',$1,$2)`, pid, taskID)
	var piping contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &piping)
	if piping.RunBudgetRuns != nil {
		t.Fatalf("task_get runBudgetRuns with an active pipeline run = %d, want absent", *piping.RunBudgetRuns)
	}
	if n, ok := pageBudget(openState); !ok || n != nil {
		t.Fatalf("task_page runBudgetRuns with an active pipeline run = %v (row %v), want absent", n, ok)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET tombstoned_at=now() WHERE id='budget-pipeline-run'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, ok := pageBudget(openState); !ok || n == nil || *n != 4 {
		t.Fatalf("task_page runBudgetRuns with a tombstoned pipeline run = %v (row %v), want 4", n, ok)
	}
	// A completed task shows no label, though its budget Problem is still open.
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, taskID)
	var done contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &done)
	if done.RunBudgetRuns != nil {
		t.Fatalf("task_get runBudgetRuns on a completed task = %d, want absent", *done.RunBudgetRuns)
	}
	if n, ok := pageBudget("completed"); !ok || n != nil {
		t.Fatalf("task_page runBudgetRuns on a completed task = %v (row %v), want absent", n, ok)
	}
	lifecycleSQL(t, e, `UPDATE task SET state=$2::task_state WHERE id=$1`, taskID, openState)

	// The budget is a hard stop for the task's lifetime (owner decision 2026-12-15): a narrowing edit, an owner
	// "Continue" answer on the Problem's question, a replan, restart_replan, or a baseline recorded by an earlier
	// Fleet build reset nothing. The Problem stays open and the same count still refuses.
	stillRefused := func(step, requestID string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx,
			`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&problemCount); err != nil || problemCount != 1 {
			t.Fatalf("after %s: open problems=%d err=%v, want 1", step, problemCount, err)
		}
		// Admission itself is checked: a message_send may only queue behind an answer reply.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			rs, err := sessionByID(q, "budget-review-session")
			if err != nil {
				return err
			}
			_, err = agentEnqueue(q, &rs, "Refused after "+step+".", requestID, nil, nil, "", nil)
			return err
		}); err == nil || !strings.Contains(err.Error(), "run budget reached (4 runs)") {
			t.Fatalf("run admission after %s = %v, want run budget reached (4 runs)", step, err)
		}
	}
	e.opInto(t, "task_update", doc{"taskId": taskID, "expectedOutcome": "Verify budget."}, e.ownerHeaders(), &contract.TaskDetail{})
	stillRefused("narrowing", "budget-writer-after-narrow")

	const continueQ = "budget-continue-question"
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, data)
		VALUES ($1,'operator_decision','open','Continue with a fresh budget, or stop?',$2,$3,$4,'["Continue","Stop"]'::jsonb,'{"escalation":"authority"}')`,
		continueQ, pid, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID), continueQ)
	e.opInto(t, "question_answer", doc{"questionId": continueQ, "answer": "Continue"}, e.ownerHeaders(), &doc{})
	stillRefused("an owner Continue answer", "budget-writer-after-continue")

	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('budget-legacy-applied', now(), $1, $2, 'run-budget-applied', $3::jsonb, $4)`, testOwnerEmail, "task:"+taskID,
		jsonBytes(doc{"count": 4, "outcome": "narrowed", "executionIds": []string{writerExec1, reviewRunID, replanExec, recoveryExec}}), pid)
	stillRefused("a legacy budget baseline", "budget-writer-after-legacy-baseline")

	if n := func() (n int) {
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget-applied' AND id<>'budget-legacy-applied'`,
			"task:"+taskID).Scan(&n)
		return n
	}(); n != 0 {
		t.Fatalf("run-budget-applied audits written = %d, want 0", n)
	}
}

func TestTaskRunBudgetProposal(t *testing.T) {
	long := strings.Repeat("Deliver the whole feature end to end. ", 10)
	code := "T-X-1"
	for _, text := range []string{long, "Short."} {
		tk := db.Task{ID: "t1", Code: &code, ExpectedOutcome: &text}
		p := taskRunBudgetProposalFor(tk, 15, 15)
		// The budget is a hard stop: the proposal never offers a replan or a fresh budget.
		if p.Kind != "question" || !strings.Contains(p.Text, "T-X-1") || !strings.Contains(p.Text, "hard stop") ||
			strings.Contains(p.Text, "fresh budget") {
			t.Fatalf("proposal for %q = %+v, want one owner question naming the task and the hard stop", text, p)
		}
	}
}

func TestTaskRunBudgetZeroDisables(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-off-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{
		"requestId": "budget-off-create",
		"id":        pid,
		"content": doc{
			"settings": doc{
				"id":            pid,
				"name":          "Budget Off",
				"contextFiles":  []string{"rules.md"},
				"roles":         doc{"worker": "coding-worker"},
				"taskRunBudget": 0,
			},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented."}},
		},
	}, e.ownerHeaders(), &proj)

	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{
		"requestId":       "budget-off-task",
		"projectId":       pid,
		"title":           "Unlimited task",
		"expectedOutcome": "Runs without limit when taskRunBudget is 0.",
	}, e.ownerHeaders(), &created)
	taskID := created.ID

	var sess contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": pid,
		"taskId":    taskID,
		"requestId": "budget-off-run-1",
		"profileId": "coding-worker",
		"text":      "Run 1",
	}, e.ownerHeaders(), &sess)
	exec1, _ := jsonText(sess.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, exec1)

	for i := 2; i <= 3; i++ {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sess.SessionId}, func(q *Request) error {
			s, err := sessionLocked(q, sess.SessionId)
			if err != nil {
				return err
			}
			run, err := agentEnqueue(q, &s, "Next run", "budget-off-run-"+itoa(i), nil, nil, "", nil)
			if err != nil {
				return err
			}
			_, err = executionTransition(q, run.ID, executionEvent{To: "succeeded"})
			return err
		}); err != nil {
			t.Fatalf("run %d with taskRunBudget=0 failed: %v", i, err)
		}
	}
	var probs int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1`, taskRunBudgetCause(taskID)).Scan(&probs); err != nil || probs != 0 {
		t.Fatalf("taskRunBudget=0 opened %d problems (err=%v), want 0", probs, err)
	}
}

func TestTaskRunBudgetExcludesHostFaultAndRejectedNativeLaunch(t *testing.T) {
	// Part A: host-fault attempt copy is excluded before subsequent runs are admitted.
	f := newHostFaultFixture(t, "host-a", "host-b")
	// Set taskRunBudget = 2 on fleetReviewProject (revision 1 from newHostFaultFixture).
	var updated projectWriteResult
	f.e.opInto(t, "project_update", doc{
		"projectId":    fleetReviewProject,
		"baseRevision": 1,
		"requestId":    "hostfault-set-budget",
		"content": doc{
			"settings": doc{
				"id":            fleetReviewProject,
				"name":          "Fleet",
				"roles":         doc{"worker": "coding-worker"},
				"contextFiles":  []string{"rules.md"},
				"subscriptions": []string{"codex-host-a", "codex-host-b"},
				"taskRunBudget": 2,
			},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented host fault fixture."}},
		},
	}, f.e.ownerHeaders(), &updated)

	var hfTask struct {
		ID string `json:"id"`
	}
	f.e.opInto(t, "task_create", doc{
		"requestId":              "hf-budget-task",
		"projectId":              fleetReviewProject,
		"title":                  "Host fault budget task",
		"expectedOutcome":        "Host fault copy does not consume budget.",
		"completionRequirements": doc{"visualImpact": "nonvisual"},
	}, f.e.ownerHeaders(), &hfTask)
	var hfSess contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{
		"projectId": fleetReviewProject,
		"taskId":    hfTask.ID,
		"requestId": "hf-run-1",
		"profileId": "codex-researcher",
		"text":      "First run.",
	}, f.e.ownerHeaders(), &hfSess)
	hfRun1, _ := jsonText(hfSess.ExecutionId)
	f.dispatch()
	firstHost := f.hostOf(hfRun1)
	f.mustReceipt(firstHost, hfRun1, "failed", "preparation failed: git fetch failed")
	if got := f.attempts(hfRun1); got != 1 {
		t.Fatalf("host fault attempt copies = %d, want 1", got)
	}
	// Mark hfRun1 succeeded so we can admit run 2.
	lifecycleSQL(t, f.e, `UPDATE execution SET state='succeeded' WHERE id=$1`, hfRun1)
	// Even with 1 host-fault copy + 1 live run (2 rows total), only 1 counts, so run 2 is admitted.
	code, body := f.e.callJSON(t, "POST", "/api/ops/message_send", doc{
		"sessionId": hfSess.SessionId,
		"requestId": "hf-run-2",
		"text":      "Second run after host fault.",
	}, f.e.ownerHeaders())
	if code != http.StatusOK {
		t.Fatalf("second run after host fault failed: %d %+v", code, body)
	}

	// Part B: rejected native launch at budget is excluded BEFORE its replacement is admitted.
	e := openTestCoordinator(t, false)
	const pid = "native-budget-proj"
	const host = "codex-budget-host"
	hostToken := e.registerHost(t, host)
	headers := map[string]string{"Authorization": "Bearer " + hostToken}
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{
		"requestId": "native-budget-proj",
		"id":        pid,
		"content": doc{
			"settings": doc{
				"id":            pid,
				"name":          "Native Budget",
				"contextFiles":  []string{"rules.md"},
				"roles":         doc{"worker": "coding-worker"},
				"taskRunBudget": 2,
			},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented."}},
		},
	}, e.ownerHeaders(), &proj)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by)
		VALUES ('native-budget-task',$1,'Native resume budget','Replacement admitted at budget','in_progress',$2)`,
		pid, testOwnerEmail)
	const taskID = "native-budget-task"
	const sid = "native-budget-session"
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		s := agentSession{
			ID:              sid,
			CreatedAt:       nowMs(),
			ProjectID:       pid,
			TaskID:          taskID,
			HostID:          host,
			DirectedBy:      testOwnerEmail,
			AgentConfig:     jsonBytes(doc{"id": "coding-worker", "harness": "codex"}),
			NativeSessionID: "rejected-thread",
			NativeSessions: map[string]agentNative{
				"codex": {NativeSessionID: "rejected-thread"},
			},
		}
		return sessionPut(q, &s)
	}); err != nil {
		t.Fatalf("create native budget session: %v", err)
	}
	// Run 1 (succeeded).
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,host_id,harness,directed_by,data)
		VALUES ('nb-run-1','agent_run','succeeded','confirmed',$1,$2,$3,$4,'codex',$5,$6)`,
		pid, taskID, sid, host, testOwnerEmail, jsonBytes(doc{"id": "nb-run-1", "sessionId": sid, "projectId": pid, "taskId": taskID}))
	lifecycleSQL(t, e, `INSERT INTO message(id,session_id,execution_id,text,payload)
		VALUES ('nb-msg-1',$1,'nb-run-1','Prior turn.','{}')`, sid)

	// Run 2 (reaches budget = 2) starts with native resume "rejected-thread".
	var initial dispatchStartCommand
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, func(q *Request) error {
		s, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		run, err := agentEnqueue(q, &s, "Second turn.", "nb-run-2", nil, nil, host, nil)
		if err != nil {
			return err
		}
		d, err := executionGetAs[dispatchExecution](q, run.ID)
		if err != nil {
			return err
		}
		initial, err = e.app.startCommand(q, &d, host, nil)
		return err
	}); err != nil {
		t.Fatalf("admit run 2: %v", err)
	}
	replayLaunchReceipt(t, e, headers, host, initial.ID, initial.ExecutionID, contract.ReceiptStatusStarted, "")
	rejected := contract.HostEvents{HostId: host, ExecutionId: initial.ExecutionID, Events: []contract.HostEvent{{
		Id: initial.ID + "-1", Seq: 1, Type: "protocol.failed", Timestamp: nowMs(),
		Data: json.RawMessage(`{"type":"protocol.failed","error":"native resume failed before the turn started","reason":"thread/resume rejected by Codex (RPC -32603)","resumeRejected":true,"detail":"rollout store busy"}`),
	}}}
	if code, body := e.callJSON(t, "POST", "/api/hosts/events", rejected, headers); code != http.StatusOK {
		t.Fatalf("protocol.failed event: %d %v", code, body)
	}
	closeEv := contract.HostEvent{
		Id: initial.ID + "-2", Seq: 2, Type: "process.closed", Timestamp: nowMs(),
		Data: json.RawMessage(`{"exitCode":0,"stdoutClosed":false,"turnCompleted":false,"cleanupUnknown":false,"observedOwnedProcessesRemaining":false}`),
	}
	rcpt := contract.Receipt{
		HostId: host, CommandId: initial.ID, ExecutionId: initial.ExecutionID,
		Status: contract.ReceiptStatusFailed, Error: ptr("native resume failed before the turn started"),
		Artifacts: []string{}, ProcessClosed: &closeEv,
	}
	if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", rcpt, headers); code != http.StatusOK {
		t.Fatalf("failed receipt: %d %v", code, body)
	}

	// Verify rejected launch was replaced (replacement admitted despite budget == 2).
	var replacementID string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT coalesce(data->>'resumeReplacedBy','') FROM execution WHERE id=$1`, initial.ExecutionID).Scan(&replacementID); err != nil {
		t.Fatalf("query resumeReplacedBy: %v", err)
	}
	if replacementID == "" {
		t.Fatal("expected rejected native launch to be replaced at budget, but resumeReplacedBy is empty")
	}
	// Still only 1 open budget Problem, and Run 3 is refused.
	var openProblems int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&openProblems); err != nil || openProblems != 1 {
		t.Fatalf("open budget problems = %d (err=%v), want 1", openProblems, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, replacementID)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + sid}, func(q *Request) error {
		s, err := sessionLocked(q, sid)
		if err != nil {
			return err
		}
		_, err = agentEnqueue(q, &s, "Run 3 should fail.", "nb-run-3", nil, nil, host, nil)
		return err
	}); err == nil || !strings.Contains(err.Error(), "run budget reached (2 runs)") {
		t.Fatalf("run 3 after replacement = %v, want run budget reached (2 runs)", err)
	}
}

func TestTaskRunBudgetConcurrentAdmissionLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-race-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{
		"requestId": "budget-race-create",
		"id":        pid,
		"content": doc{
			"settings": doc{
				"id":            pid,
				"name":          "Budget Race",
				"contextFiles":  []string{"rules.md"},
				"roles":         doc{"worker": "coding-worker"},
				"taskRunBudget": 2,
			},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented."}},
		},
	}, e.ownerHeaders(), &proj)

	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{
		"requestId":       "budget-race-task",
		"projectId":       pid,
		"title":           "Concurrent budget task",
		"expectedOutcome": "Task row lock prevents admitting past budget.",
	}, e.ownerHeaders(), &created)
	taskID := created.ID

	// Create two independent sessions on the same task; admit run 1 on session A.
	var sessA, sessB contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": pid,
		"taskId":    taskID,
		"requestId": "race-sess-a",
		"profileId": "coding-worker",
		"text":      "Run 1 on A",
	}, e.ownerHeaders(), &sessA)
	exec1, _ := jsonText(sessA.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, exec1)

	e.opInto(t, "session_start", doc{
		"projectId": pid,
		"taskId":    taskID,
		"requestId": "race-sess-b",
		"profileId": "coding-worker",
	}, e.ownerHeaders(), &sessB)

	// Race two concurrent writes (holding disjoint session locks) for the 2nd and final budget slot.
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i, sid := range []string{sessA.SessionId, sessB.SessionId} {
		go func(idx int, sessionID string) {
			defer wg.Done()
			<-start
			errs[idx] = e.app.store.Write(e.ctx, nil, []string{"session:" + sessionID}, func(q *Request) error {
				s, err := sessionLocked(q, sessionID)
				if err != nil {
					return err
				}
				_, err = agentEnqueue(q, &s, "Racing turn", "race-turn-"+itoa(idx), nil, nil, "", nil)
				return err
			})
		}(i, sid)
	}
	close(start)
	wg.Wait()

	var okCount, refusedCount int
	for _, err := range errs {
		if err == nil {
			okCount++
		} else if strings.Contains(err.Error(), "run budget reached (2 runs)") {
			refusedCount++
		} else {
			t.Fatalf("unexpected error from racing admission: %v", err)
		}
	}
	if okCount != 1 || refusedCount != 1 {
		t.Fatalf("concurrent admissions: ok=%d refused=%d (errs=%v), want 1 ok and 1 refused", okCount, refusedCount, errs)
	}

	var totalRuns, openProblems int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM execution WHERE task_id=$1 AND kind='agent_run' AND tombstoned_at IS NULL`,
		taskID).Scan(&totalRuns); err != nil || totalRuns != 2 {
		t.Fatalf("totalRuns=%d err=%v, want 2", totalRuns, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
		taskRunBudgetCause(taskID)).Scan(&openProblems); err != nil || openProblems != 1 {
		t.Fatalf("openProblems=%d err=%v, want 1", openProblems, err)
	}
}

func TestTaskRunBudgetExcludesRejectedNativeLaunchModes(t *testing.T) {
	cases := []struct {
		name               string
		receiptBeforeEvent bool
		pauseDuringReject  bool
		detachedReviewer   bool
		bindingMismatch    bool
	}{
		{name: "late_event_after_receipt", receiptBeforeEvent: true},
		{name: "deferred_replacement_paused", pauseDuringReject: true},
		{name: "detached_reviewer_rejected", detachedReviewer: true},
		{name: "binding_mismatch_preparation", bindingMismatch: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			const pid = "native-mode-proj"
			const host = "codex-mode-host"
			hostToken := e.registerHost(t, host)
			headers := map[string]string{"Authorization": "Bearer " + hostToken}
			var proj projectWriteResult
			e.opInto(t, "project_create", doc{
				"requestId": "native-mode-proj-" + tc.name,
				"id":        pid,
				"content": doc{
					"settings": doc{
						"id":            pid,
						"name":          "Native Mode Budget",
						"contextFiles":  []string{"rules.md"},
						"roles":         doc{"worker": "coding-worker", "reviewer": "claude-reviewer"},
						"taskRunBudget": 2,
					},
					"contextFiles": []doc{{"path": "rules.md", "text": "Invented."}},
				},
			}, e.ownerHeaders(), &proj)

			taskID := "task-" + tc.name
			writerSID := "writer-" + tc.name
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by)
				VALUES ($1,$2,'Rejected launch mode','Excluded from budget','in_progress',$3)`,
				taskID, pid, testOwnerEmail)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				s := agentSession{
					ID:              writerSID,
					CreatedAt:       nowMs(),
					ProjectID:       pid,
					TaskID:          taskID,
					HostID:          host,
					DirectedBy:      testOwnerEmail,
					AgentConfig:     jsonBytes(doc{"id": "coding-worker", "harness": "codex"}),
					NativeSessionID: "rejected-thread",
					NativeSessions:  map[string]agentNative{"codex": {NativeSessionID: "rejected-thread"}},
				}
				return sessionPut(q, &s)
			}); err != nil {
				t.Fatalf("create writer session: %v", err)
			}
			// Run 1 (succeeded).
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,host_id,harness,directed_by,data)
				VALUES ('mode-run-1','agent_run','succeeded','confirmed',$1,$2,$3,$4,'codex',$5,$6)`,
				pid, taskID, writerSID, host, testOwnerEmail,
				jsonBytes(doc{"id": "mode-run-1", "sessionId": writerSID, "projectId": pid, "taskId": taskID}))
			lifecycleSQL(t, e, `INSERT INTO message(id,session_id,execution_id,text,payload)
				VALUES ('mode-msg-1',$1,'mode-run-1','Prior turn.','{}')`, writerSID)

			targetSID := writerSID
			if tc.detachedReviewer {
				targetSID = "reviewer-" + tc.name
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					rs := agentSession{
						ID:              targetSID,
						CreatedAt:       nowMs(),
						ProjectID:       pid,
						ReviewTaskID:    taskID,
						Access:          "read",
						Branch:          ptr(false),
						Role:            "reviewer",
						HostID:          host,
						DirectedBy:      testOwnerEmail,
						AgentConfig:     jsonBytes(doc{"id": "claude-reviewer", "harness": "codex"}),
						NativeSessionID: "rejected-thread",
						NativeSessions:  map[string]agentNative{"codex": {NativeSessionID: "rejected-thread"}},
					}
					return sessionPut(q, &rs)
				}); err != nil {
					t.Fatalf("create reviewer session: %v", err)
				}
			}

			// Admit Run 2 (reaches budget = 2).
			var cmd dispatchStartCommand
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + targetSID}, func(q *Request) error {
				s, err := sessionByID(q, targetSID)
				if err != nil {
					return err
				}
				run, err := agentEnqueue(q, &s, "Second turn.", "mode-run-2", nil, nil, host, nil)
				if err != nil {
					return err
				}
				d, err := executionGetAs[dispatchExecution](q, run.ID)
				if err != nil {
					return err
				}
				cmd, err = e.app.startCommand(q, &d, host, nil)
				return err
			}); err != nil {
				t.Fatalf("admit run 2: %v", err)
			}
			replayLaunchReceipt(t, e, headers, host, cmd.ID, cmd.ExecutionID, contract.ReceiptStatusStarted, "")

			if tc.pauseDuringReject {
				lifecycleSQL(t, e, `UPDATE task SET state='paused' WHERE id=$1`, taskID)
			}

			var ev contract.HostEvent
			if tc.bindingMismatch {
				ev = contract.HostEvent{
					Id: cmd.ID + "-1", Seq: 1, Type: "preparation.failed", Timestamp: nowMs(),
					Data: json.RawMessage(`{"type":"preparation.failed","reason":"native account/session binding mismatch"}`),
				}
			} else {
				ev = contract.HostEvent{
					Id: cmd.ID + "-1", Seq: 1, Type: "protocol.failed", Timestamp: nowMs(),
					Data: json.RawMessage(`{"type":"protocol.failed","error":"native resume failed before the turn started","reason":"thread/resume rejected by Codex (RPC -32603)","resumeRejected":true,"detail":"rollout store busy"}`),
				}
			}
			closeEv := contract.HostEvent{
				Id: cmd.ID + "-2", Seq: 2, Type: "process.closed", Timestamp: nowMs(),
				Data: json.RawMessage(`{"exitCode":0,"stdoutClosed":false,"turnCompleted":false,"cleanupUnknown":false,"observedOwnedProcessesRemaining":false}`),
			}
			rcpt := contract.Receipt{
				HostId: host, CommandId: cmd.ID, ExecutionId: cmd.ExecutionID,
				Status: contract.ReceiptStatusFailed, Error: ptr("native resume failed before the turn started"),
				Artifacts: []string{}, ProcessClosed: &closeEv,
			}

			sendEvent := func() {
				if code, body := e.callJSON(t, "POST", "/api/hosts/events", contract.HostEvents{
					HostId: host, ExecutionId: cmd.ExecutionID, Events: []contract.HostEvent{ev},
				}, headers); code != http.StatusOK {
					t.Fatalf("rejection event: %d %v", code, body)
				}
			}
			sendReceipt := func() {
				if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", rcpt, headers); code != http.StatusOK {
					t.Fatalf("failed receipt: %d %v", code, body)
				}
			}

			if tc.receiptBeforeEvent {
				sendReceipt()
				sendEvent()
			} else {
				sendEvent()
				sendReceipt()
			}

			if tc.pauseDuringReject {
				lifecycleSQL(t, e, `UPDATE task SET state='in_progress' WHERE id=$1`, taskID)
			}

			// Because run 2 was a rejected native launch, it is excluded from the budget so a fresh turn is admitted.
			var freshID string
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + targetSID}, func(q *Request) error {
				s, err := sessionLocked(q, targetSID)
				if err != nil {
					return err
				}
				run, err := agentEnqueue(q, &s, "Fresh replacement turn.", "mode-run-fresh", nil, nil, host, nil)
				if err != nil {
					return err
				}
				freshID = run.ID
				return nil
			}); err != nil {
				t.Fatalf("fresh turn after rejected native launch failed: %v", err)
			}
			if freshID == "" {
				t.Fatal("expected fresh execution id")
			}

			// Now count is 2 (run 1 + fresh turn); a 3rd run must be refused.
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, freshID)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + targetSID}, func(q *Request) error {
				s, err := sessionLocked(q, targetSID)
				if err != nil {
					return err
				}
				_, err = agentEnqueue(q, &s, "Over budget turn.", "mode-run-over", nil, nil, host, nil)
				return err
			}); err == nil || !strings.Contains(err.Error(), "run budget reached (2 runs)") {
				t.Fatalf("over-budget turn = %v, want run budget reached (2 runs)", err)
			}
		})
	}
}

// A recorded single-run decision admits exactly one matching run past the budget without touching the budget.
func TestTaskRunBudgetSingleRunApproval(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "single-run-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", json.RawMessage(`{
		"requestId":"single-run-proj-create","id":"single-run-proj",
		"content":{"settings":{"id":"single-run-proj","name":"Single Run","contextFiles":["rules.md"],
			"roles":{"worker":"coding-worker","reviewer":"pm","pm":"pm"},"taskRunBudget":2},
			"contextFiles":[{"path":"rules.md","text":"Invented fixture."}]}}`), e.ownerHeaders(), &proj)
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{"requestId": "single-run-task", "projectId": pid, "title": "Single run",
		"expectedOutcome": "Verify single-run approvals."}, e.ownerHeaders(), &created)
	taskID := created.ID
	var ws contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": pid, "taskId": taskID, "requestId": "single-run-w1",
		"profileId": "coding-worker", "text": "First."}, e.ownerHeaders(), &ws)
	first, _ := jsonText(ws.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, first)
	send := func(id string) (int, map[string]any) {
		return e.callJSON(t, "POST", "/api/ops/message_send", doc{"sessionId": ws.SessionId, "requestId": id, "text": "turn"}, e.ownerHeaders())
	}
	if code, body := send("single-run-w2"); code >= 400 {
		t.Fatalf("second run = %d %+v", code, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1`, taskID)
	count := func() int64 {
		var n int64
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE (task_id=$1 OR review_task_id=$1)
			AND kind='agent_run' AND tombstoned_at IS NULL
			AND NOT (data ? 'hostFaultOf') AND NOT (data ? 'resumeReplacedBy') AND NOT (data ? 'nativeLaunchRejected')`, taskID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	auditCount := func(field string) (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field=$2`,
			"task:"+taskID, field).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 2 || auditCount("run-budget") != 1 {
		t.Fatalf("setup: runs=%d budget audits=%d, want 2 and 1", count(), auditCount("run-budget"))
	}
	const (
		oldHead = "f86909b126f17856f3a4e18df123734c44c05a9c"
		head    = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
		laHead  = "12678ef649712d97c8328a1ab2c6d1945f1a1788"
	)
	askAs := func(id, answer, addressed, answeredBy, text string) {
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, answer, answered_by, answered_at, data)
			VALUES ($1,'operator_decision','answered',$2,$3,$4,$5,$6::jsonb,$7,$8,now(),'{"escalation":"authority"}')`,
			id, text, pid, taskID, addressed, `["Allow one writer turn","Allow one exact-head review","Keep the task paused"]`, answer, answeredBy)
		if answeredBy == testOwnerEmail && !strings.HasPrefix(id, "sr-unmarked") { // the owner answered personally
			lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
				VALUES ($1, now(), $2, $3, $4, $5::jsonb, $6)`, "owner-answer-"+id, answeredBy, "question:"+id,
				singleRunOwnerAnswerField, jsonBytes(doc{"answer": answer, "taskId": taskID}), pid)
		}
	}
	ask := func(id, answer, addressed, text string) {
		askAs(id, answer, addressed, testOwnerEmail, text)
	}
	// Declined, mismatched role, wrong addressee, and non-full-access answerer admit nothing.
	ask("sr-paused", "Keep the task paused", testOwnerEmail, "MR is draft at 71bf09e8.")
	ask("sr-review-for-writer", singleRunReviewAnswer, testOwnerEmail, "Review decision without a named head.")
	ask("sr-stranger", singleRunWriterAnswer, "someone@example.test", "MR is draft.")
	askAs("sr-nonowner-answerer", singleRunWriterAnswer, testOwnerEmail, "viewer@example.test", "Allow one writer turn.")
	// The owner's email as answerer without the owner's own answer record (an agent or outside agent answering for
	// the owner) admits nothing.
	ask("sr-unmarked", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn.")
	if code, body := send("single-run-w3"); code != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached (2 runs)") {
		t.Fatalf("declined, mismatched or misaddressed decisions admitted work: %d %+v", code, body)
	}
	if count() != 2 || auditCount(singleRunAuditField) != 0 {
		t.Fatalf("refusals changed state: runs=%d consumed=%d", count(), auditCount(singleRunAuditField))
	}

	// Failed placement (rolled-back tx) keeps the approval unconsumed.
	ask("sr-writer", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn to apply findings.")
	failed := errors.New("placement failed")
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + ws.SessionId}, func(q *Request) error {
		s, err := sessionLocked(q, ws.SessionId)
		if err != nil {
			return err
		}
		if _, err := agentEnqueue(q, &s, "Rework.", "single-run-fail", nil, nil, "", nil); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) || count() != 2 || auditCount(singleRunAuditField) != 0 {
		t.Fatalf("failed placement: err=%v runs=%d consumed=%d, want rollback", err, count(), auditCount(singleRunAuditField))
	}

	// The admission spends the decision. Nothing after the commit makes it unspent again: a rejected native launch,
	// a terminal placement failure or a restart (resumeReplacedBy) of the admitted run never lets the
	// same answer admit a second run (grants do not chain).
	if code, body := send("single-run-w3"); code >= 400 {
		t.Fatalf("approved writer turn = %d %+v", code, body)
	} else {
		lifecycleSQL(t, e, `UPDATE execution SET state='failed', data = data || '{"nativeLaunchRejected":true}'::jsonb WHERE id=$1`,
			astr(body["executionId"]))
	}
	if auditCount(singleRunAuditField) != 1 {
		t.Fatalf("admission did not spend the decision: consumed=%d", auditCount(singleRunAuditField))
	}
	if code, body := send("single-run-w3-rej"); code != http.StatusConflict || count() != 2 {
		t.Fatalf("rejected native launch refreshed the spent decision: %d %+v runs=%d", code, body, count())
	}
	ask("sr-writer-disp", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn.")
	if code, body := send("single-run-w3-dispfail"); code >= 400 {
		t.Fatalf("approved writer turn before dispatch failure = %d %+v", code, body)
	} else if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
		return failDispatchExecution(q, astr(body["executionId"]), "command insert invariant failed")
	}); err != nil {
		t.Fatalf("failDispatchExecution: %v", err)
	}
	if code, _ := send("single-run-w3-after-dispfail"); code != http.StatusConflict {
		t.Fatalf("terminal placement failure refreshed the spent decision: %d", code)
	}
	ask("sr-writer-restart", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn.")
	if code, body := send("single-run-w3-restart"); code >= 400 {
		t.Fatalf("approved writer turn before restart = %d %+v", code, body)
	} else {
		lifecycleSQL(t, e, `UPDATE execution SET state='failed', host_id='host-1',
			data = data || '{"resumeReplacedBy":"invented-replacement"}'::jsonb WHERE id=$1`, astr(body["executionId"]))
	}
	if code, _ := send("single-run-w4"); code != http.StatusConflict {
		t.Fatalf("restart refreshed the spent decision: %d", code)
	}
	if auditCount(singleRunAuditField) != 3 || auditCount("run-budget-applied") != 0 || auditCount("run-budget") != 1 {
		t.Fatalf("after approvals: consumed=%d applied=%d reached=%d", auditCount(singleRunAuditField),
			auditCount("run-budget-applied"), auditCount("run-budget"))
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
		taskRunBudgetCause(taskID)).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("budget problems=%d err=%v, want the one raised at the budget", problems, err)
	}
	// The reconciler takes runs admitted by single-run decisions as recorded: no new reached audit.
	if err := auditTaskRunBudgets(e.ctx, e.app); err != nil {
		t.Fatalf("auditTaskRunBudgets: %v", err)
	}
	if auditCount("run-budget") != 1 || auditCount("run-budget-cleared") != 0 {
		t.Fatalf("reconciler after single runs: reached=%d cleared=%d, want 1 and 0 (runs=%d)",
			auditCount("run-budget"), auditCount("run-budget-cleared"), count())
	}
	base := count()

	// Every review-role predicate path must be classified as review and never consume a writer approval.
	ask("sr-writer-2", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn.")
	reviewRoleCases := []struct {
		name string
		s    agentSession
	}{
		{"role-reviewer", agentSession{ID: "sr-role-rev", ProjectID: pid, TaskID: taskID, Access: "read", Branch: ptr(false), Role: "reviewer", DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "coding-worker", "harness": "codex"})}},
		{"review-task", agentSession{ID: "sr-role-task", ProjectID: pid, ReviewTaskID: taskID, Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "coding-worker", "harness": "codex"})}},
		{"review-head", agentSession{ID: "sr-role-head", ProjectID: pid, TaskID: taskID, ReviewHead: head, Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "coding-worker", "harness": "codex"})}},
		{"review-choice", agentSession{ID: "sr-role-choice", ProjectID: pid, TaskID: taskID, ReviewChoice: "claude", Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "coding-worker", "harness": "codex"})}},
		{"std-reviewer-profile", agentSession{ID: "sr-role-stdprof", ProjectID: pid, TaskID: taskID, Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"})}},
		{"mapped-reviewer-profile", agentSession{ID: "sr-role-mapprof", ProjectID: pid, TaskID: taskID, Access: "read", Branch: ptr(false), DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "pm", "harness": "claude"})}},
	}
	for _, tc := range reviewRoleCases {
		tc.s.CreatedAt = nowMs()
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s := tc.s
			if err := sessionPut(q, &s); err != nil {
				return err
			}
			_, err := agentEnqueue(q, &s, "Review.", tc.s.ID+"-req", nil, nil, "", nil)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "run budget reached") {
			t.Fatalf("review-role path %s consumed writer approval: err=%v", tc.name, err)
		}
	}

	reviewer := func(id, reviewHead string) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			rs := agentSession{ID: id, CreatedAt: nowMs(), ProjectID: pid, ReviewTaskID: taskID, ReviewHead: reviewHead, Access: "read",
				Branch: ptr(false), Role: "reviewer", DirectedBy: testOwnerEmail,
				AgentConfig: jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"})}
			if err := sessionPut(q, &rs); err != nil {
				return err
			}
			_, err := agentEnqueue(q, &rs, "Review.", id+"-req", nil, nil, "", nil)
			return err
		})
	}

	// Without a linked open PR, a review approval naming the head still admits nothing.
	ask("sr-cbz482", singleRunReviewAnswer, testOwnerEmail,
		"MR !216 is draft at 71bf09e8. The superseded draft was at 6b1a93c2 and is excluded. The build counter is at 20261215.")
	if err := reviewer("sr-rev-nolink", head); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("review without linked PR = %v, want refusal", err)
	}

	// Link PR #216 published at oldHead, then observed via status at head (as on T-CBZ-166 MR !216).
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-aud-1', now() - interval '2 minutes', 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": "fleet/" + ws.SessionId, "baseBranch": "main", "headSha": oldHead, "state": "OPEN",
			"outcome": "completed", "sourceExecutionId": first}), pid)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-aud-2', now() - interval '1 minute', 'system', 'publishing:gradus/cyprusbz-next', 'status', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": "fleet/" + ws.SessionId, "baseBranch": "main", "headSha": head, "state": "OPEN",
			"outcome": "completed"}), pid)

	// Superseded, build-number, old, and unrelated heads must all be refused.
	for _, tc := range []struct{ id, sha string }{
		{"sr-rev-old", oldHead},
		{"sr-rev-superseded", "6b1a93c2" + strings.Repeat("0", 32)},
		{"sr-rev-buildnum", "20261215" + strings.Repeat("0", 32)},
		{"sr-rev-other", strings.Repeat("f", 40)},
	} {
		if err := reviewer(tc.id, tc.sha); err == nil || !strings.Contains(err.Error(), "run budget reached") {
			t.Fatalf("review %s (%s) = %v, want refusal", tc.id, tc.sha, err)
		}
	}
	// Current linked PR head named in the decision text is admitted exactly once; replay is refused.
	if err := reviewer("sr-rev-ok", head); err != nil {
		t.Fatalf("review of the approved linked PR head: %v", err)
	}
	if err := reviewer("sr-rev-replay", head); err == nil || count() != base+1 {
		t.Fatalf("review replay = %v runs=%d, want refusal and %d", err, count(), base+1)
	}

	// Excluded-only text never matches the current linked PR head or the excluded head.
	ask("sr-excluded-only", singleRunReviewAnswer, testOwnerEmail, "The superseded draft was at 99aa88bb. That head is excluded.")
	if err := reviewer("sr-rev-excluded-cur", head); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("excluded-only text admitted current head: %v", err)
	}
	if err := reviewer("sr-rev-excluded-sha", "99aa88bb"+strings.Repeat("0", 32)); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("excluded-only text admitted excluded head: %v", err)
	}

	// Q-LA-7 style phrasing ("published draft PR #8 at 12678ef") admits when PR #8 is the current open linked PR.
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-aud-3', now(), 'system', 'publishing:taskqorg/la', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "github", "host": "github.com", "repo": "taskqorg/la", "number": 8,
			"branch": "fleet/" + ws.SessionId, "baseBranch": "main", "headSha": laHead, "state": "OPEN",
			"outcome": "completed", "sourceExecutionId": first}), pid)
	ask("sr-qla7", singleRunReviewAnswer, testOwnerEmail,
		"T-LA-2 resumed your approved narrowing and published draft PR #8 at 12678ef. Recommend authorizing one exact-head review.")
	if err := reviewer("sr-rev-qla7", laHead); err != nil {
		t.Fatalf("Q-LA-7 style review approval failed: %v", err)
	}
	if count() != base+2 {
		t.Fatalf("runs after Q-LA-7 admission = %d, want %d", count(), base+2)
	}

	// A closed linked PR cannot be admitted even with a fresh approval naming its head.
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-aud-4', now() + interval '1 second', 'system', 'publishing:taskqorg/la', 'status', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "github", "host": "github.com", "repo": "taskqorg/la", "number": 8,
			"branch": "fleet/" + ws.SessionId, "baseBranch": "main", "headSha": laHead, "state": "CLOSED",
			"outcome": "completed"}), pid)
	ask("sr-closed-pr", singleRunReviewAnswer, testOwnerEmail, "PR #8 at 12678ef.")
	if err := reviewer("sr-rev-closed", laHead); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("closed PR admitted review: %v", err)
	}

	// Pending session transition into a standard or mapped reviewer profile must not consume a writer approval.
	for _, tc := range []struct {
		name    string
		profile string
	}{
		{"transition-to-std-reviewer", "claude-reviewer"},
		{"transition-to-mapped-reviewer", "pm"},
	} {
		sid := "sr-" + tc.name
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			ts := agentSession{
				ID: sid, CreatedAt: nowMs(), ProjectID: pid, TaskID: taskID, Access: "read", Branch: ptr(false),
				DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "coding-worker", "harness": "codex"}),
				PendingTransition: &agentTransitionArgs{SessionID: sid, ProfileID: tc.profile},
			}
			if err := sessionPut(q, &ts); err != nil {
				return err
			}
			_, err := agentEnqueue(q, &ts, "Turn after transition.", sid+"-req", nil, nil, "", nil)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "run budget reached") {
			t.Fatalf("%s consumed writer approval: err=%v", tc.name, err)
		}
	}
}

// Requirement: owner decision 2026-12-15 — the run budget is a hard stop for every automated actor; one run past it
// is admitted only for a single-run card the Fleet owner answered personally, and one answer admits one run.
// Risk: site-agents, a coordinator or bot session acting for the owner, an outside agent on the owner's hub
// connection gets runs past the budget, or one answer admits more than one.
func TestTaskRunBudgetSingleRunOwnerOwnAnswerOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "single-run-owner"
	var proj projectWriteResult
	e.opInto(t, "project_create", json.RawMessage(`{
		"requestId":"single-run-owner-create","id":"single-run-owner",
		"content":{"settings":{"id":"single-run-owner","name":"Single Run Owner","contextFiles":["rules.md"],
			"roles":{"worker":"coding-worker","pm":"pm"},"taskRunBudget":1},
			"contextFiles":[{"path":"rules.md","text":"Invented fixture."}]}}`), e.ownerHeaders(), &proj)
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{"requestId": "single-run-owner-task", "projectId": pid, "title": "Owner only",
		"expectedOutcome": "Verify owner-only single-run approvals."}, e.ownerHeaders(), &created)
	taskID := created.ID
	var ws contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": pid, "taskId": taskID, "requestId": "single-run-owner-w1",
		"profileId": "coding-worker", "text": "First."}, e.ownerHeaders(), &ws)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1`, taskID)
	enqueue := func(id string) error {
		return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + ws.SessionId}, func(q *Request) error {
			s, err := sessionLocked(q, ws.SessionId)
			if err != nil {
				return err
			}
			_, err = agentEnqueue(q, &s, "Turn.", id, nil, nil, "", nil)
			return err
		})
	}
	refused := func(what, id string) {
		t.Helper()
		if err := enqueue(id); err == nil || !strings.Contains(err.Error(), "run budget reached") {
			t.Fatalf("%s admitted a run past the budget: %v", what, err)
		}
	}
	card := func(id string) {
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, data)
			VALUES ($1,'operator_decision','open','Allow one writer turn to apply findings?',$2,$3,$4,$5::jsonb,'{"escalation":"authority"}')`,
			id, pid, taskID, testOwnerEmail, `["Allow one writer turn","Keep the task paused"]`)
	}
	marked := func(id string) (n int) {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field=$2`,
			"question:"+id, singleRunOwnerAnswerField).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refused("the plain budget", "owner-w2")

	// site-agents (the operator approver) answers the card: no run.
	card("so-site")
	e.opInto(t, "questions_answer", doc{"questionId": "so-site", "answer": singleRunWriterAnswer}, siteAgentsTestHeaders(t, e), &doc{})
	if marked("so-site") != 0 {
		t.Fatal("site-agents answer recorded as the owner's own answer")
	}
	refused("a site-agents answer", "owner-w-site")

	// A coordinator or bot execution acting for the owner, and an outside agent on the owner's hub connection,
	// answer with the owner's identity: no run.
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	for _, tc := range []struct {
		id  string
		set func(q *Request)
	}{
		{"so-agent", func(q *Request) { q.agent = "execution:invented-coordinator-run" }},
		{"so-hub", func(q *Request) { q.hubFleet, q.hubProject = &hubFleetCall{}, pid }},
	} {
		card(tc.id)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			q.person = owner
			tc.set(q)
			row, err := q.db().TaskQuestionForAnswer(q.ctx(), tc.id)
			if err != nil {
				return err
			}
			_, err = recordQuestionAnswer(q, row, singleRunWriterAnswer, actor(q, "operator"))
			return err
		}); err != nil {
			t.Fatalf("%s answer: %v", tc.id, err)
		}
		if marked(tc.id) != 0 {
			t.Fatalf("%s recorded as the owner's own answer", tc.id)
		}
		refused(tc.id, "owner-w-"+tc.id)
	}

	// The owner answers personally: exactly one run, then the answer is spent.
	card("so-owner")
	e.opInto(t, "questions_answer", doc{"questionId": "so-owner", "answer": singleRunWriterAnswer}, e.ownerHeaders(), &doc{})
	if marked("so-owner") != 1 {
		t.Fatal("the owner's own answer was not recorded")
	}
	if err := enqueue("owner-w-owner"); err != nil {
		t.Fatalf("the owner's own answer admitted nothing: %v", err)
	}
	refused("a second run on one owner answer", "owner-w-owner-2")
}

func TestSingleRunTextNamesHead(t *testing.T) {
	const (
		cbzHead   = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
		laHead    = "12678ef649712d97c8328a1ab2c6d1945f1a1788"
		digitHead = "20261215a1b2c3d4e5f60718293a4b5c6d7e8f90"
		allDigits = "2026121500000000000000000000000000000000"
	)
	cases := []struct {
		name string
		text string
		head string
		want bool
	}{
		{"cbz482-draft", "MR !216 is draft at 71bf09e8. The superseded draft was at 6b1a93c2 and is excluded. Build counter 20261215.", cbzHead, true},
		{"qla7-draft", "T-LA-2 resumed your approved narrowing and published draft PR #8 at 12678ef.", laHead, true},
		{"build-counter-prefix-of-head", "Build counter 20261215.", digitHead, false},
		{"full-40-all-digits", "Review exact head 2026121500000000000000000000000000000000.", allDigits, true},
		{"superseded-clause-names-current-head", "The superseded draft was at 71bf09e8.", cbzHead, false},
		{"excluded-clause-names-current-head", "71bf09e8 is excluded from review.", cbzHead, false},
		{"short-6-char-prefix", "Draft at 71bf09.", cbzHead, false},
		{"divergent-longer-hex", "Draft at 71bf09e8deadbeef.", cbzHead, false},
		{"embedded-alphanumeric", "Token foo71bf09e8bar.", cbzHead, false},
	}
	for _, tc := range cases {
		if got := singleRunTextNamesHead(tc.text, tc.head); got != tc.want {
			t.Errorf("%s: singleRunTextNamesHead(%q, %q) = %v, want %v", tc.name, tc.text, tc.head, got, tc.want)
		}
	}
}

func budgetReviewFixture(t *testing.T, director string) (*testCoordEnv, string, string, string, map[string]string) {
	t.Helper()
	return budgetReviewFixtureWithLimit(t, director, 1)
}

func budgetReviewFixtureWithLimit(t *testing.T, director string, budget int) (*testCoordEnv, string, string, string, map[string]string) {
	t.Helper()
	e := openTestCoordinator(t, false)
	const (
		host = "sr-start-host"
		pid  = fleetReviewProject
	)
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "sr-start-proj-create", "id": pid, "content": doc{
		"settings": doc{
			"id":            pid,
			"name":          "Fleet",
			"contextFiles":  []string{"rules.md"},
			"execution":     doc{"forge": true, "profiles": []string{"coding-worker"}},
			"roles":         doc{"worker": "coding-worker", "reviewer": codexReviewProfile, "pm": "pm"},
			"environments":  []doc{{"hostId": host, "checkoutPath": "/tmp/invented"}},
			"repos":         []doc{{"id": "main", "forge": "gitlab", "remote": "https://gitlab.ufobe.com/gradus/cyprusbz-next.git", "defaultBranch": "main"}},
			"taskRunBudget": budget,
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented fixture."}},
	}}, e.ownerHeaders(), &proj)
	directHeaders := e.ownerHeaders()
	if director != testOwnerEmail {
		e.opInto(t, "people_set", doc{"people": []doc{
			{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
			{"email": director, "name": "Writer", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": pid}}},
		}}, e.ownerHeaders(), &contract.PeopleSetReply{})
		directHeaders["X-Fleet-Person"] = director
	}
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
		Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('sr-start-account','sr-start-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{{"hostId": host, "binding": "sr-start-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
		"take":     doc{"projects": []string{pid}},
	}))
	reading := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded','sr-start-account',$2,'{}')`, reading, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES ($1,$2,false,'limit_reading',1,now(),$3)`,
		newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{"requestId": "sr-start-task", "projectId": pid, "title": "Status observed review",
		"expectedOutcome":        "Verify session_start on status-observed head.",
		"completionRequirements": doc{"visualImpact": "nonvisual"}}, directHeaders, &created)
	taskID := created.ID
	var ws contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": pid, "taskId": taskID, "requestId": "sr-start-w1",
		"profileId": "coding-worker", "text": "Write."}, directHeaders, &ws)
	writerExec, _ := jsonText(ws.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='running' WHERE id=$1`, writerExec)
	return e, taskID, writerExec, ws.SessionId, hostHeaders
}

// Ordinary session_start still requires publish_draft for an owner-approved exact-head review.
func TestTaskRunBudgetSingleRunSessionStartKeepsPublishRule(t *testing.T) {
	e, taskID, writerExec, writerSession, _ := budgetReviewFixture(t, testOwnerEmail)
	const (
		pid     = fleetReviewProject
		oldHead = "f86909b126f17856f3a4e18df123734c44c05a9c"
		newHead = "71bf09e8b05617070bae44d7b65214e171814150"
	)
	branch := "fleet/" + writerSession

	// Older publish_draft at oldHead, then newer status observation at newHead.
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-ss-1', now() - interval '2 minutes', 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": branch, "baseBranch": "main", "headSha": oldHead, "state": "OPEN",
			"outcome": "completed", "sourceExecutionId": writerExec}), pid)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-ss-2', now() - interval '1 minute', 'system', 'publishing:gradus/cyprusbz-next', 'status', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": branch, "baseBranch": "main", "headSha": newHead, "state": "OPEN",
			"outcome": "completed"}), pid)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, answer, answered_by, answered_at, data)
		VALUES ('sr-ss-q1','operator_decision','answered',$1,$2,$3,$4,$5::jsonb,$6,$7,now(),'{"escalation":"authority"}')`,
		"MR !216 is draft at 71bf09e8 with all CI jobs passed.", pid, taskID, testOwnerEmail,
		`["Allow one exact-head review","Keep the task paused"]`, singleRunReviewAnswer, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-ss-owner', now(), $1, 'question:sr-ss-q1', $2, $3::jsonb, $4)`, testOwnerEmail, singleRunOwnerAnswerField,
		jsonBytes(doc{"answer": singleRunReviewAnswer, "taskId": taskID}), pid)

	startReview := func(reqID, reqBranch, reqHead string) (int, map[string]any) {
		return e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": pid, "requestId": reqID, "role": "reviewer", "access": "read", "branch": false,
			"reviewBranch": reqBranch, "reviewHeadSha": reqHead,
			"callerSessionId": writerSession, "callerExecutionId": writerExec, "text": "Review exact head.",
		}, e.ownerHeaders())
	}
	// Wrong branch still hits 403; unobserved head still hits 409.
	if code, _ := startReview("sr-ss-badbranch", "fleet/other", newHead); code != http.StatusForbidden {
		t.Fatalf("wrong branch = %d, want 403", code)
	}
	if code, body := startReview("sr-ss-unobserved", branch, strings.Repeat("a", 40)); code != http.StatusConflict || !strings.Contains(astr(body["message"]), "was not pushed") {
		t.Fatalf("unobserved head = %d %+v, want 409 was not pushed", code, body)
	}
	// The approval never loosens the publish_draft rule: a head only observed via status is refused until it is pushed.
	if code, body := startReview("sr-ss-status-only", branch, newHead); code != http.StatusConflict || !strings.Contains(astr(body["message"]), "was not pushed") {
		t.Fatalf("status-observed head = %d %+v, want 409 was not pushed", code, body)
	}
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, at, actor, target, field, value, project_id)
		VALUES ('sr-ss-3', now(), 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $1::jsonb, $2)`,
		jsonBytes(doc{"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 216,
			"branch": branch, "baseBranch": "main", "headSha": newHead, "state": "OPEN",
			"outcome": "completed", "sourceExecutionId": writerExec}), pid)
	// The pushed current open head succeeds through ordinary session_start once; after it finishes, a second start is refused at budget.
	code, body := startReview("sr-ss-ok", branch, newHead)
	if code >= 400 {
		t.Fatalf("session_start on the pushed head = %d %+v", code, body)
	}
	revExec := astr(body["executionId"])
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, revExec)
	if code, body := startReview("sr-ss-replay", branch, newHead); code != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached") {
		t.Fatalf("session_start replay = %d %+v, want 409 run budget reached", code, body)
	}
}

// A run cancelled because review is not converging and a run that failed in host preparation before the agent
// started do not count toward the run budget; a run that finished despite the not-converging stop, and a run
// cancelled for another reason, still count (docs/contracts/task-lifecycle.md#run-budget).
func TestTaskRunBudgetSkipsNotConvergingCancelsAndPreparationFailures(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-skip-proj"
	var proj projectWriteResult
	e.opInto(t, "project_create", json.RawMessage(`{
		"requestId":"budget-skip-proj-create",
		"id":"budget-skip-proj",
		"content":{
			"settings":{
				"id":"budget-skip-proj",
				"name":"Budget Skip Project",
				"contextFiles":["rules.md"],
				"roles":{"worker":"coding-worker","reviewer":"claude-reviewer","pm":"pm"},
				"taskRunBudget":4
			},
			"contextFiles":[{"path":"rules.md","text":"Invented budget fixture."}]
		}
	}`), e.ownerHeaders(), &proj)
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{
		"requestId":       "budget-skip-task",
		"projectId":       pid,
		"title":           "Budget skip task",
		"expectedOutcome": "Uncounted cancels and preparation failures.",
	}, e.ownerHeaders(), &created)
	taskID := created.ID

	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,started_at,problem,data) VALUES
		('skip-not-converging','agent_run','cancelled',$1,$2,now(),NULL,'{"automaticStop":"review-not-converging"}'),
		('skip-not-converging-2','agent_run','cancelled',$1,$2,now(),NULL,'{"automaticStop":"review-not-converging"}'),
		('skip-prep-git','agent_run','failed',$1,$2,NULL,'preparation failed: git fetch failed for origin/main','{}'),
		('skip-prep-auth','agent_run','failed',$1,$2,NULL,'preparation failed: forge-actor-auth-unready','{}'),
		('count-finished-not-converging','agent_run','succeeded',$1,$2,now(),NULL,'{"automaticStop":"review-not-converging"}'),
		('count-deadline-cancel','agent_run','cancelled',$1,$2,now(),NULL,'{"automaticStop":"deadline"}'),
		('count-failed-unstarted-no-problem','agent_run','failed',$1,$2,NULL,NULL,'{}')`, pid, taskID)

	var count int64
	var kinds []db.TaskAgentRunKindsRow
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		var err error
		if count, err = taskRunBudgetCount(q, taskID, false); err != nil {
			return err
		}
		kinds, err = q.db().TaskAgentRunKinds(q.ctx(), taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var kindRuns int64
	for _, k := range kinds {
		kindRuns += k.Runs
	}
	if count != 3 || kindRuns != 3 {
		t.Fatalf("counted runs = %d, by kind %d; want 3 (not-converging cancels and preparation failures skipped)", count, kindRuns)
	}

	// 3 < 4: one more writer run is admitted; the next one reaches the budget and is refused.
	var s contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": pid, "taskId": taskID, "requestId": "budget-skip-writer-1",
		"profileId": "coding-worker", "text": "Writer turn under the budget.",
	}, e.ownerHeaders(), &s)
	run, _ := jsonText(s.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, run)
	code, body := e.callJSON(t, "POST", "/api/ops/message_send", doc{
		"sessionId": s.SessionId, "requestId": "budget-skip-writer-2", "text": "Writer turn at the budget.",
	}, e.ownerHeaders())
	if code != 409 || !strings.Contains(string(jsonBytes(body)), "run budget reached (4 runs)") {
		t.Fatalf("run at the budget = %d %s, want 409 run budget reached (4 runs)", code, body)
	}
}

// Exercise the authenticated writer start, persisted writer queue, task wake and normal review admission.
func TestTaskRunBudgetExactHeadAnswerDelivery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		blocker string
	}{
		{name: "persisted reply behind superseded wake"},
		{name: "no authenticated request", blocker: "no authenticated managed review request"},
		{name: "wrong live head", blocker: "does not match the current open published head"},
		{name: "superseded requester", blocker: "newer execution superseded"},
		{name: "removed requester", blocker: "requester is stale or unavailable"},
		{name: "held then released"},
		{name: "answer without owner proof", blocker: "no unused personal owner approval"},
		{name: "review convergence refuses", blocker: reviewConvergenceRefusalMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			director := testOwnerEmail
			if tc.name == "persisted reply behind superseded wake" {
				director = "review-requester@trial.test"
			}
			e, taskID, writer, session, headers := budgetReviewFixture(t, director)
			const (
				pid      = fleetReviewProject
				head     = "cbedc54daec411b8bc77321c06fbe295693b1984"
				host     = "sr-start-host"
				question = "invented-review-answer"
			)
			branch, command := "fleet/"+session, newID()
			publisher := writer
			if tc.name == "removed requester" {
				publisher = newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, project_id, task_id, session_id, problem, data)
					VALUES ($1,'agent_run','failed',$2,$3,$4,'preparation failed: invented',$5)`, publisher, pid, taskID, session, jsonBytes(doc{}))
			}
			publish := func(sha string) {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id, actor, target, field, value, project_id)
					VALUES($1, 'system', 'publishing:gradus/cyprusbz-next', 'publish_draft', $2, $3)`, newID(), jsonBytes(doc{
					"provider": "gitlab", "host": "gitlab.ufobe.com", "repo": "gradus/cyprusbz-next", "number": 417,
					"branch": branch, "baseBranch": "main", "headSha": sha, "state": "OPEN",
					"outcome": "completed", "sourceExecutionId": publisher,
				}), pid)
			}
			publish(head)
			// Exercise the legacy personal approval route after all progress turns were spent.
			for i := 0; i < 4; i++ {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,value,project_id) VALUES ($1,'system',$2,'run-budget-progress',$3::jsonb,$4)`, newID(), "task:"+taskID, jsonBytes(doc{"count": 1, "kind": "review", "head": fmt.Sprintf("%040x", i)}), pid)
			}
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, writer, host)
			lifecycleSQL(t, e, `INSERT INTO command(id, execution_id, host_id, project_id, kind, status, payload, handed_out)
				VALUES ($1,$2,$3,$4,'start','started','{}',true)`, command, writer, host, pid)
			startReview := func() (int, doc) {
				return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
					HostId: host, CommandId: command, ExecutionId: &writer, AgentToolKey: ptr("invented-review-tool-key"),
					Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
						"name": "session_start", "arguments": doc{"role": "reviewer", "requestId": "retained-review",
							"reviewHeadSha": head, "reviewBranch": branch, "text": "Review the invented published change."},
					}}),
				}, headers)
			}
			if tc.name != "no authenticated request" {
				status, body := startReview()
				if status != 409 || !strings.Contains(string(jsonBytes(body)), "run budget reached (1 runs)") {
					t.Fatalf("real review admission at budget = %d %v", status, body)
				}
			}
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, writer)
			if tc.name == "wrong live head" {
				publish(strings.Repeat("b", 40))
			}
			if tc.name == "superseded requester" {
				// A later preparation that never started makes the caller stale without using another budget slot.
				lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, project_id, task_id, session_id, data)
					VALUES ($1,'agent_run','failed',$2,$3,$4,'{}')`, newID(), pid, taskID, session)
			}
			if tc.name == "removed requester" {
				lifecycleSQL(t, e, `DELETE FROM execution WHERE id=$1`, writer)
			}

			lifecycleSQL(t, e, `INSERT INTO question(id, kind, text, project_id, task_id, addressed_to, options, data)
				VALUES ($1,'operator_decision',$2,$3,$4,$5,$6,'{"escalation":"authority"}')`,
				question, "Approve exactly "+head+".", pid, taskID, testOwnerEmail,
				jsonBytes([]string{singleRunReviewAnswer, "Keep paused"}))
			e.opInto(t, "question_answer", doc{"questionId": question, "answer": singleRunReviewAnswer}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
			if tc.name == "answer without owner proof" {
				lifecycleSQL(t, e, `DELETE FROM audit_log WHERE target='question:'||$1 AND field='run-budget-owner-answer'`, question)
			}
			if tc.name == "review convergence refuses" {
				lifecycleSQL(t, e, `INSERT INTO question(id, kind, text, project_id, task_id, data)
					VALUES ($1,'operator_decision','Invented convergence question',$2,$3,'{"reviewConvergence":{}}')`, newID(), pid, taskID)
				lifecycleSQL(t, e, `UPDATE task SET wait_reason='question' WHERE id=$1`, taskID)
			}
			replyID := "reply:" + question
			lifecycleSQL(t, e, `UPDATE task_wake SET disposition='ordinary message recorded' WHERE id=$1`, replyID)
			lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, project_id, task_id, request_id, text, source, sent_by, state, created_at, payload)
				VALUES ($1,$3,$4,$5,'wake:invented-superseded','Earlier superseded review wake','wake','Fleet','queued',now()-interval '1 minute',$7),
				($2,$3,$4,$5,$6,'Owner answered','wake','Fleet','queued',now(),$7)`,
				newID(), newID(), session, pid, taskID, replyID, jsonBytes(doc{"error": "run budget reached (1 runs)"}))

			step := func() error {
				return e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					wake, err := q.db().TaskWakeGet(q.ctx(), replyID)
					if err != nil {
						return err
					}
					if wake.Disposition != nil {
						return nil
					}
					// The test advances its work-kit clock to the wake's due time.
					now := time.Now()
					if now.Before(wake.NextAttemptAt) {
						now = wake.NextAttemptAt
					}
					return applyTaskWake(q, now, &kitClaim{Key: wake.ID, Guard: []any{wake.Revision}})
				})
			}
			var disposition string
			read := func(query string, into *string, args ...any) {
				t.Helper()
				if err := e.ownerStore.pool.QueryRow(e.ctx, query, args...).Scan(into); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "held then released" {
				lifecycleSQL(t, e, `UPDATE task SET state='paused', pause_reason='held', held_by=$2 WHERE id=$1`, taskID, testOwnerEmail)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				if err := step(); err != nil {
					t.Fatal(err)
				}
				read(`SELECT coalesce(wait_reason,'') FROM task_wake WHERE id=$1`, &disposition, replyID)
				if disposition != "exact-head review waiting for task release" {
					t.Fatalf("held reply wait = %q", disposition)
				}
				lifecycleSQL(t, e, `UPDATE task SET state='in_progress', pause_reason=NULL, held_by=NULL WHERE id=$1`, taskID)
			}
			for attempt := range 2 {
				if attempt == 1 && tc.blocker == "" {
					// Exercise admission readback even if a recovery pass loses the wake disposition.
					lifecycleSQL(t, e, `UPDATE task_wake SET disposition=NULL WHERE id=$1`, replyID)
				}
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			read(`SELECT coalesce(disposition,'') FROM task_wake WHERE id=$1`, &disposition, replyID)
			want := "exact-head review admitted"
			wantCount := "1"
			if tc.blocker != "" {
				want = "exact-head review blocked"
				wantCount = "0"
			}
			if disposition != want {
				t.Fatalf("reply disposition = %q, want %q", disposition, want)
			}
			var counts, states string
			read(`SELECT (SELECT count(*) FROM execution WHERE review_task_id=$1)::text || '/' ||
				(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='run-budget-single-run')::text`, &counts, taskID)
			if counts != wantCount+"/"+wantCount {
				t.Fatalf("reviews/charges = %s, want %s/%s", counts, wantCount, wantCount)
			}
			read(`SELECT string_agg(state::text, ',' ORDER BY request_id)
				FROM queued_message WHERE session_id=$1 AND request_id IN ($2,'wake:invented-superseded')`, &states, session, replyID)
			if states != "cancelled,queued" {
				t.Fatalf("queued reply and earlier wake = %s", states)
			}
			if tc.blocker != "" {
				var reason string
				read(`SELECT coalesce(string_agg(text, ' / '),'') FROM problem WHERE cause=$1`, &reason,
					taskRecoveryCause(taskID, "exact-head-review"))
				if !strings.Contains(reason, tc.blocker) {
					t.Fatalf("recovery blocker = %q, want %q", reason, tc.blocker)
				}
				return
			}
			var attribution string
			read(`SELECT s.created_by_execution_id || '/' || (s.payload->>'reviewHead') || '/' || s.directed_by
				FROM session s JOIN execution e ON e.session_id=s.id WHERE e.review_task_id=$1`, &attribution, taskID)
			if attribution != writer+"/"+head+"/"+director {
				t.Fatalf("review attribution = %q", attribution)
			}
			var actor string
			read(`SELECT actor FROM audit_log WHERE target='task:'||$1 AND field='run-budget-single-run'`, &actor, taskID)
			if actor != "fleet" {
				t.Fatalf("approval delivery actor = %q, want Fleet", actor)
			}
			status, body := startReview()
			content := anys(mapOf(body["result"])["content"])
			var replay contract.SessionStartReply
			if status != 200 || len(content) != 1 ||
				json.Unmarshal([]byte(astr(mapOf(content[0])["text"])), &replay) != nil || !isTrue(replay.Existing) {
				t.Fatalf("original writer's tool retry did not resolve to the admitted reviewer: %d %v", status, body)
			}
		})
	}
}
