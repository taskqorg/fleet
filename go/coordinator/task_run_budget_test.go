package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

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

	// The PM narrows the task text: the outcome is applied, the Problem closes and the same count no longer refuses.
	e.opInto(t, "task_update", doc{"taskId": taskID, "expectedOutcome": "Verify budget."}, e.ownerHeaders(), &contract.TaskDetail{})
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&problemCount); err != nil || problemCount != 0 {
		t.Fatalf("after narrowing: open problems=%d err=%v, want 0", problemCount, err)
	}
	code, body = e.callJSON(t, "POST", "/api/ops/message_send", doc{
		"sessionId": writerSession.SessionId,
		"requestId": "budget-writer-after-narrow",
		"text":      "Admitted after narrowing.",
	}, e.ownerHeaders())
	if code >= 400 {
		t.Fatalf("message_send after narrowing = %d %+v, want admitted", code, body)
	}
}

func TestTaskRunBudgetProposal(t *testing.T) {
	long := strings.Repeat("Deliver the whole feature end to end. ", 10)
	code := "T-X-1"
	tk := db.Task{ID: "t1", Code: &code, ExpectedOutcome: &long}
	p := taskRunBudgetProposalFor(tk, 15, 15)
	if p.Kind != "replan" || len([]rune(p.Text)) > len([]rune(long)) {
		t.Fatalf("long text: kind=%s len=%d (task text %d), want replan not longer", p.Kind, len([]rune(p.Text)), len([]rune(long)))
	}
	tail := "verify the migration rollback"
	longTail := long + tail
	tk.ExpectedOutcome = &longTail
	if p := taskRunBudgetProposalFor(tk, 15, 15); !strings.HasSuffix(p.Text, tail) {
		t.Fatalf("replan dropped the closing acceptance item: %q", p.Text)
	}
	short := "Short."
	tk.ExpectedOutcome = &short
	if p := taskRunBudgetProposalFor(tk, 15, 15); p.Kind != "question" || !strings.Contains(p.Text, "T-X-1") {
		t.Fatalf("short text: %+v, want owner question naming the task", p)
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
			"roles":{"worker":"coding-worker","reviewer":"claude-reviewer","pm":"pm"},"taskRunBudget":2},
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
			AND kind='agent_run' AND tombstoned_at IS NULL`, taskID).Scan(&n); err != nil {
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
	const head = "71bf09e8a1b2c3d4e5f60718293a4b5c6d7e8f90"
	ask := func(id, answer, addressed, text string) {
		lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, task_id, addressed_to, options, answer, answered_by, answered_at, data)
			VALUES ($1,'operator_decision','answered',$2,$3,$4,$5,$6::jsonb,$7,$8,now(),'{"escalation":"authority"}')`,
			id, text, pid, taskID, addressed, `["Allow one writer turn","Allow one exact-head review","Keep the task paused"]`, answer, testOwnerEmail)
	}
	ask("sr-paused", "Keep the task paused", testOwnerEmail, "MR is draft at 71bf09e8.")
	ask("sr-review-for-writer", singleRunReviewAnswer, testOwnerEmail, "Review decision without a named head.")
	ask("sr-stranger", singleRunWriterAnswer, "someone@example.test", "MR is draft.")
	if code, body := send("single-run-w3"); code != http.StatusConflict || !strings.Contains(astr(body["message"]), "run budget reached (2 runs)") {
		t.Fatalf("declined, mismatched or misaddressed decisions admitted work: %d %+v", code, body)
	}
	if count() != 2 || auditCount(singleRunAuditField) != 0 {
		t.Fatalf("refusals changed state: runs=%d consumed=%d", count(), auditCount(singleRunAuditField))
	}

	// A writer approval whose admission fails later keeps the approval unconsumed.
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
	if code, body := send("single-run-w3"); code >= 400 {
		t.Fatalf("approved writer turn = %d %+v", code, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE task_id=$1`, taskID)
	if count() != 3 || auditCount(singleRunAuditField) != 1 || auditCount("run-budget-applied") != 0 || auditCount("run-budget") != 1 {
		t.Fatalf("after approval: runs=%d consumed=%d applied=%d reached=%d", count(), auditCount(singleRunAuditField),
			auditCount("run-budget-applied"), auditCount("run-budget"))
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
		taskRunBudgetCause(taskID)).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("budget problems=%d err=%v, want the one raised at the budget", problems, err)
	}
	// Replay: the decision cannot be consumed twice.
	if code, _ := send("single-run-w4"); code != http.StatusConflict || count() != 3 {
		t.Fatalf("replayed approval admitted work: code=%d runs=%d", code, count())
	}

	// Exact-head review: another head or a writer run does not use the review decision; the named head does once.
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
	ask("sr-ambiguous", singleRunReviewAnswer, testOwnerEmail, "MR is draft at 71bf09e8. The superseded draft was at 6b1a93c2 and is excluded. The build counter is at 20261215.")
	if err := reviewer("sr-rev-superseded", "6b1a93c2"+strings.Repeat("0", 32)); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("review of a superseded head = %v, want refusal", err)
	}
	// A reviewer session without a pinned head or review task never spends the writer decision.
	ask("sr-writer-2", singleRunWriterAnswer, testOwnerEmail, "Allow one writer turn.")
	err = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		rs := agentSession{ID: "sr-rev-nohead", CreatedAt: nowMs(), ProjectID: pid, TaskID: taskID, Access: "read", Branch: ptr(false),
			ReviewChoice: "claude", DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(doc{"id": "claude-reviewer", "harness": "claude"})}
		if err := sessionPut(q, &rs); err != nil {
			return err
		}
		_, err := agentEnqueue(q, &rs, "Review.", "sr-rev-nohead-req", nil, nil, "", nil)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "run budget reached") || auditCount(singleRunAuditField) != 1 {
		t.Fatalf("headless reviewer = %v consumed=%d, want refusal and 1", err, auditCount(singleRunAuditField))
	}
	ask("sr-excluded-only", singleRunReviewAnswer, testOwnerEmail, "The superseded draft was at 99aa88bb. That head is excluded.")
	if err := reviewer("sr-rev-excluded", "99aa88bb"+strings.Repeat("0", 32)); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("review of an excluded head = %v, want refusal", err)
	}
	if err := reviewer("sr-rev-other", "ffffffffffffffffffffffffffffffffffffffff"); err == nil || !strings.Contains(err.Error(), "run budget reached") {
		t.Fatalf("review of another head = %v, want refusal", err)
	}
	if err := reviewer("sr-rev-ok", head); err != nil {
		t.Fatalf("review of the approved head: %v", err)
	}
	if err := reviewer("sr-rev-replay", head); err == nil || count() != 4 || auditCount(singleRunAuditField) != 2 {
		t.Fatalf("review replay = %v runs=%d consumed=%d, want refusal, 4 and 2", err, count(), auditCount(singleRunAuditField))
	}
}
