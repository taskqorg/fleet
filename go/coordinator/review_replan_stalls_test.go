package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// T-CBZ-165/166/169: the stopped writer ran on Antigravity and the replan's model
// class offers no Antigravity model. A replan only reads its parent as evidence,
// so it places on any harness of its class; a delegated child keeps the pin.
func TestReviewReplanPlacesOffTheParentHarness(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "replan-harness", "id": "replan-harness", "content": doc{
		"settings": doc{"id": "replan-harness", "name": "Replan harness fixture",
			"roles": doc{"worker": "coding-worker"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented replan placement fixture."}},
	}}, h, &project)
	// Only Codex serves the class here; the parent ran on Antigravity.
	host := "codex-test-host"
	secret := e.registerHost(t, host)
	request := contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
		Capabilities: []string{string(contract.CapabilityStartAccessV1)}}
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, request, map[string]string{"Authorization": "Bearer " + secret}); code != 200 {
		t.Fatalf("poll: %d %v", code, body)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ($1,$1,'codex',$2,'all',$3)`,
		"codex-test-account", testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "codex-test-login",
			"readiness": "ready", "models": []string{"gpt-6.2-sol"}}}}))
	parent := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, directed_by, data)
		VALUES ($1, 'agent_run', 'cancelled', 'confirmed', 'replan-harness', $1, $2, '{"agentConfig":{"harness":"antigravity"}}'::jsonb)`,
		parent, testOwnerEmail)

	route := func(t *testing.T, requestID string, replan bool) (candidate, []candidate) {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "replan-harness", "profileId": "coding-worker",
			"requestId": requestID, "text": "Run the invented replan placement fixture."}, h, &session)
		id, _ := jsonText(session.ExecutionId)
		lifecycleSQL(t, e, `UPDATE execution SET parent_execution_id=$2,
			data=data || jsonb_build_object('parentExecutionId', $2::text, 'reviewReplan', $3::boolean) WHERE id=$1`, id, parent, replan)
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var decision contract.RouteDecisionsReply
		e.opInto(t, "route_decisions", doc{"executionId": id}, h, &decision)
		if len(decision.Decisions) == 0 {
			t.Fatal("route decision missing")
		}
		last := decision.Decisions[len(decision.Decisions)-1]
		var winner candidate
		var candidates []candidate
		_ = json.Unmarshal(last.Winner, &winner)
		if err := json.Unmarshal(last.Candidates, &candidates); err != nil {
			t.Fatal(err)
		}
		return winner, candidates
	}
	pinned := func(cs []candidate) bool {
		for _, c := range cs {
			if strings.Contains(c.Skipped, "Child profile requires the parent harness antigravity") {
				return true
			}
		}
		return false
	}

	winner, candidates := route(t, "replan-off-parent", true)
	if winner.Harness != "codex" || winner.Host != host || pinned(candidates) {
		t.Fatalf("replan must place on the class's harness, got %+v; candidates %+v", winner, candidates)
	}
	winner, candidates = route(t, "delegated-child", false)
	if winner.Harness == "codex" || !pinned(candidates) {
		t.Fatalf("a delegated child keeps its parent's harness, got %+v; candidates %+v", winner, candidates)
	}
}

// T-LA-2: after an owner Narrow the fresh writer start hit the task's run budget.
// The refusal settles the wake with a note and a due time, not a wake error;
// after the owner raises the budget, that wake starts the writer by itself.
func TestReviewReplanFreshStartRefusalIsRetryable(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, eid := seedWriterTask(t, e, "Fresh start after Narrow", "Narrowed scope.")
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', ended_at=now() WHERE id=$1`, eid)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	// The writer plus these runs reach the default budget of 15.
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by)
		SELECT 'budget-run-'||n, 'agent_run', 'succeeded', 'confirmed', 'fleet', $1, $2, $3 FROM generate_series(1,14) n`,
		taskID, sid, testOwnerEmail)
	now := time.Now().UTC()
	rc := reviewConvergenceData{WriterSessionID: sid, PRBranch: "fleet/" + sid, PRBaseBranch: "main",
		PRProvider: "github", PRHost: "github.com", PRRepo: "taskqorg/fleet", PRHead: strings.Repeat("a", 40),
		PRNumber: 1930, CloseRequestID: reviewReplanClosePrefix + "invented-fresh", ClosedAt: now.Format(time.RFC3339)}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if _, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Invented fresh start", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: &now}}); err != nil {
			return err
		}
		return wakeTask(q, taskID)
	}); err != nil {
		t.Fatal(err)
	}
	load := func() (reviewReplan, db.Problem) {
		t.Helper()
		var (
			r reviewReplan
			p db.Problem
		)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
			p, r, err = reviewReplanLoad(q, taskID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return r, p
	}
	wake := func() (disposition *string, due time.Time) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition, next_attempt_at FROM task_wake WHERE id=$1`,
			"task:"+taskID).Scan(&disposition, &due); err != nil {
			t.Fatal(err)
		}
		return disposition, due
	}

	runLifecycleWake(t, e, "task:"+taskID, now.Add(time.Second))
	r, p := load()
	if r.Finished || r.Change.RestartSessionID != "" || p.State != "open" || r.FreshStartRefusals != 1 {
		t.Fatalf("refused fresh start must leave the replan open: %+v", r)
	}
	if !strings.Contains(p.Note, "run budget reached (15 runs)") || !strings.Contains(p.Note, "refusal 409") || !strings.Contains(p.Note, "15m0s") {
		t.Fatalf("the note must name the refusal and the retry: %q", p.Note)
	}
	disposition, due := wake()
	if disposition != nil || due.Before(now.Add(reviewReplanBudgetRetry-time.Minute)) || due.After(time.Now().Add(reviewReplanBudgetRetry+time.Minute)) {
		t.Fatalf("the parked replan must retry by itself in %s: %v %v", reviewReplanBudgetRetry, deref(disposition), due)
	}
	var sessions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE task_id=$1`, taskID).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("the refused start leaked a session: %d %v", sessions, err)
	}

	// Room under the budget again (here: the invented runs are removed); the due wake starts the writer.
	lifecycleSQL(t, e, `DELETE FROM execution WHERE id LIKE 'budget-run-%' AND task_id=$1`, taskID)
	runLifecycleWake(t, e, "task:"+taskID, due.Add(time.Second))
	r, p = load()
	if !r.Finished || r.Change.RestartSessionID == "" || r.Change.RestartSessionID == sid || p.ClosedAt == nil {
		t.Fatalf("the retry did not start the fresh writer: %+v", r.Change)
	}
}

func TestReplanFreshRetryClassifiesRefusals(t *testing.T) {
	for _, tc := range []struct {
		code  int
		msg   string
		wait  time.Duration
		retry bool
	}{
		{409, "run budget reached (15 runs)", reviewReplanBudgetRetry, true},
		{409, "Conversation c1 is open about T-1: message it, or archive it first", 60 * time.Second, true},
		{409, "The task has no project", 0, false},
		{409, "The project has no configured worker role and no previous session profile", 0, false},
		{409, "The previous task session is unavailable", 0, false},
		{403, "No eligible director with project write access can start a fresh worker turn", 0, false},
		{404, "Not found", 0, false},
		{500, "internal", 0, false},
	} {
		wait, retry := replanFreshRetry(&HTTPError{Code: tc.code, Msg: tc.msg}, 2)
		if wait != tc.wait || retry != tc.retry {
			t.Errorf("%d %q: got %s %v, want %s %v", tc.code, tc.msg, wait, retry, tc.wait, tc.retry)
		}
	}
}

func TestReplanHostTransportCloseFailureShape(t *testing.T) {
	const app = "no HTTP response from the coordinator's /api/hosts/publishing/app (host transport failure)"
	for reason, want := range map[string]string{
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`: app,
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": dial tcp 127.0.0.1:9470: connect: connection refused` + "\n":                app,
		`Post "https://fleet.example/base/api/hosts/publishing/app": read tcp 10.0.0.2:5555->10.0.0.1:443: read: connection reset by peer`:  app,
		`Post "https://fleet.example/api/hosts/publishing/retirement": EOF`:                                                                 "no HTTP response from the coordinator's /api/hosts/publishing/retirement (host transport failure)",
		// An HTTP answer, a forge call, another route, or a joined error is not this class.
		`504 {"statusCode":504,"message":"Gateway Timeout"}`:                                                  "",
		`Post "https://api.github.com/repos/taskqorg/fleet/pulls/2221": context deadline exceeded`:            "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/record": context deadline exceeded`:                 "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app?x=1": context deadline exceeded`:                "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": `:                                             "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": timeout` + "\nGitHub closed the pull request": "",
		`gh: Post "http://127.0.0.1:9470/api/hosts/publishing/app": context deadline exceeded`:                "",
	} {
		got, ok := replanHostTransportCloseFailure(reason)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", reason, got, ok, want)
		}
		if got, ok := replanRetryableCloseFailure(reason); got != want || ok != (want != "") {
			t.Errorf("retryable %q: got %q %v, want %q", reason, got, ok, want)
		}
	}
}

func TestReplanPreForgeCloseRefusalShape(t *testing.T) {
	for reason, want := range map[string]string{
		`409 {"statusCode":409,"error":"Conflict","message":"Publisher command is inactive"}` + "\n":                  "Publisher command is inactive (refusal 409)",
		`409 {"statusCode":409,"error":"Conflict","message":"Publishing retirement command is inactive"}` + "\n":      "Publishing retirement command is inactive (refusal 409)",
		`403 {"statusCode":403,"error":"Forbidden","message":"Publishing retirement operator or host grant expired"}`: "",
		`409 {"statusCode":409,"error":"Conflict","message":"Pull request head moved"}`:                               "",
		`403 {"statusCode":403,"error":"Forbidden","message":"Publisher command is inactive"}`:                        "",
		"Publisher command is inactive": "",
		"publisher-provider-http-409":   "",
	} {
		got, ok := replanPreForgeCloseRefusal(reason)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", reason, got, ok, want)
		}
	}
}

// T-FLT-1039: the reconciler abandoned the close_pr host job and the coordinator
// refused the host's call before any forge request. That refusal is retried with
// the same request after a backoff; a stored terminal row of that shape recovers
// on its next wake without a database edit. A host publisher gets the same
// refusal from its retirement checkpoint (T-CBZ-169: MR !217 on owner-mac).
func TestReviewReplanRetriesPreForgeCloseRefusal(t *testing.T) {
	type failure struct{ name, stored, refusal string }
	var failures []failure
	for _, message := range []string{"Publisher command is inactive", "Publishing retirement command is inactive"} {
		failures = append(failures, failure{message,
			`409 {"statusCode":409,"error":"Conflict","message":"` + message + `"}` + "\n", message + " (refusal 409)"})
	}
	// T-FLT-1062: the App adapter's close_pr call to the coordinator got no HTTP
	// response while the publishing route was saturated (PR #2221 stayed open).
	failures = append(failures,
		failure{"app route timeout",
			`Post "http://127.0.0.1:9470/api/hosts/publishing/app": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
			"no HTTP response from the coordinator's /api/hosts/publishing/app (host transport failure)"},
		failure{"retirement route refused",
			`Post "https://fleet.example/api/hosts/publishing/retirement": dial tcp 10.0.0.1:443: connect: connection refused`,
			"no HTTP response from the coordinator's /api/hosts/publishing/retirement (host transport failure)"})
	type retryCase struct {
		failure
		legacy bool
	}
	var cases []retryCase
	for _, f := range failures {
		cases = append(cases, retryCase{f, false}, retryCase{f, true})
	}
	for _, tc := range cases {
		legacy := tc.legacy
		stored, refusal := tc.stored, tc.refusal
		name := tc.name + "/receipt"
		if legacy {
			name = tc.name + "/stored terminal row"
		}
		t.Run(name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			taskID, sid, writer := seedWriterTask(t, e, "Narrow and retire", "Narrowed scope.")
			const host = projectpublisher.Executor
			hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
			lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, writer, host)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
			head := strings.Repeat("a", 40)
			rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
				PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + sid, PRHead: head, PRNumber: 2163, PRBaseBranch: "main",
				AuthorizedActorEmail: testOwnerEmail}
			var requestID string
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
					Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber,
					Branch: rc.PRBranch, HeadSha: head, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
				}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
					return err
				}
				id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
					Text: "Review replan", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: ptr(time.Now())}})
				if err != nil {
					return err
				}
				p, r, err := reviewReplanLoad(q, taskID)
				if err != nil {
					return err
				}
				requestID = replanCloseRequestID(id, r.Change)
				r.Change.CloseRequestID = requestID
				if legacy {
					// The stored state of P-3060: the refusal kept as a terminal close error.
					r.Change.CloseError = stored
					if err := reviewReplanSave(q, p, r); err != nil {
						return err
					}
					return wakeTask(q, taskID)
				}
				r.Change.ClosePending = true
				if err := reviewReplanSave(q, p, r); err != nil {
					return err
				}
				return failReviewConvergencePRCloseByRequest(q, requestID, stored)
			}); err != nil {
				t.Fatal(err)
			}
			change := func() reviewConvergenceData {
				t.Helper()
				var r reviewReplan
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
					_, r, err = reviewReplanLoad(q, taskID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return r.Change
			}
			now := time.Now().Add(time.Second)
			if legacy {
				// The earlier release settled the wake; the lifecycle audit wakes it again.
				lifecycleSQL(t, e, `UPDATE task_wake SET disposition='review replan PR retirement blocked' WHERE id=$1`, "task:"+taskID)
				if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
			} else {
				got := change()
				if got.ClosePending || got.CloseError != "" || got.CloseAdmissionError != refusal || got.CloseAdmissionAttempts != 1 || got.CloseRefusals != 1 ||
					got.CloseRetryAt <= time.Now().UnixMilli() {
					t.Fatalf("a pre-forge refusal must stay retryable after a backoff: %+v", got)
				}
				var wait string
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					task, err := taskLoad(q, taskID)
					if err != nil {
						return err
					}
					wait, _, err = reviewReplanStep(q, task, now)
					return err
				}); err != nil || wait != "review replan PR retirement awaits admission" {
					t.Fatalf("the retry must wait for its backoff: %q %v", wait, err)
				}
				now = time.UnixMilli(got.CloseRetryAt).Add(time.Second)
			}
			if code, reply := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{
				"hostId": host, "platform": "linux",
				"capabilities": []string{projectpublisher.Capability, string(contract.CapabilityPublishingClosePrV2),
					string(contract.CapabilityPublishingClosePrKeepBranchV1)},
			}, hostHeaders); code != 200 {
				t.Fatalf("publisher poll returned %d: %v", code, reply)
			}
			runLifecycleWake(t, e, "task:"+taskID, now)
			got := change()
			if !got.ClosePending || got.CloseError != "" || got.CloseAdmissionError != "" || got.CloseRequestID != requestID {
				t.Fatalf("retirement was not admitted again with the same request: %+v", got)
			}
			var commands int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command
				WHERE kind='publishing' AND payload->'payload'->>'requestId'=$1`, requestID).Scan(&commands); err != nil || commands != 1 {
				t.Fatalf("expected one retirement command for %s, got %d %v", requestID, commands, err)
			}
			if legacy && strings.HasPrefix(stored, "Post ") {
				// The retried request finds the PR already closed (the first call went
				// through after all, or someone closed it): it is recorded as closed.
				const closedAt = "2026-12-15T05:10:00Z"
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					return completeReviewConvergenceAfterPRCloseByRequest(q, requestID, closedAt)
				}); err != nil {
					t.Fatal(err)
				}
				if got := change(); got.ClosePending || got.CloseError != "" || got.ClosedAt != closedAt {
					t.Fatalf("an already closed PR must be recorded as closed: %+v", got)
				}
				return
			}
			// The admitted command is refused again before the forge: the delay grows, it does not restart at 30 s.
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				return failReviewConvergencePRCloseByRequest(q, requestID, stored)
			}); err != nil {
				t.Fatal(err)
			}
			got = change()
			const want = 2 // the receipt, or the converted stored row, was the first refusal
			if got.CloseRefusals != want || got.CloseAdmissionAttempts != want || got.CloseError != "" ||
				got.CloseRetryAt < time.Now().Add(replanAdmissionBackoff(want)-5*time.Second).UnixMilli() {
				t.Fatalf("the retry delay must grow with each pre-forge refusal: %+v", got)
			}
			if replanAdmissionBackoff(want) <= replanAdmissionBackoff(1) {
				t.Fatal("backoff fixture does not grow")
			}
		})
	}
}
