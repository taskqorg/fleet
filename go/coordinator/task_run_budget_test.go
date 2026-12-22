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

// The retained request is a closed shape: naming the caller's own task changes nothing, anything wider is refused.
func TestBudgetReviewRequestShape(t *testing.T) {
	const execution, task = "invented-writer", "invented-task"
	for _, tc := range []struct {
		name  string
		add   doc
		bound string
		want  bool
	}{
		{"caller binding only", doc{}, task, true},
		{"own task", doc{"taskId": task}, task, true},
		{"another task", doc{"taskId": "other-task"}, task, false},
		{"empty task", doc{"taskId": ""}, task, false},
		{"unproven caller task", doc{"taskId": ""}, "", false},
		{"task of another type", doc{"taskId": []string{task}}, task, false},
		{"subject", doc{"subject": "task:" + task}, task, false},
		{"account", doc{"taskId": task, "account": "invented"}, task, false},
		{"review recovery", doc{"taskId": task, "reviewRecovery": doc{}}, task, false},
	} {
		body := doc{"projectId": "fleet", "callerSessionId": "invented-session", "callerExecutionId": execution,
			"requestId": "r1", "role": "reviewer", "reviewHeadSha": strings.Repeat("a", 40), "reviewBranch": "fleet/invented",
			"access": "read", "branch": false, "text": "Review."}
		for key, value := range tc.add {
			body[key] = value
		}
		q := &Request{host: &authHost{}, person: &Person{}, agent: "execution:" + execution, agentRunProject: "fleet",
			agentRunTask: tc.bound, body: jsonBytes(body)}
		if got := budgetReviewRequestShape(q, execution); got != tc.want {
			t.Errorf("%s: retained=%v, want %v", tc.name, got, tc.want)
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
