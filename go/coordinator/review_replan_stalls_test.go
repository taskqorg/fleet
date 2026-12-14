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
// The refusal is a settled disposition with a note, not a wake error; once the
// budget allows it, the next wake starts the writer and finishes the replan.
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
	step := func(t *testing.T) (string, reviewReplan, db.Problem) {
		t.Helper()
		var (
			wait string
			r    reviewReplan
			p    db.Problem
		)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			if wait, _, err = reviewReplanStep(q, task, now); err != nil {
				return err
			}
			p, r, err = reviewReplanLoad(q, taskID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return wait, r, p
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Invented fresh start", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: &now}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	wait, r, p := step(t)
	if wait != reviewReplanFreshRefused || r.Finished || r.Change.RestartSessionID != "" || p.State != "open" {
		t.Fatalf("refused fresh start must leave the replan open: %q %+v", wait, r.Change)
	}
	if note := p.Note; !strings.Contains(note, "run budget reached (15 runs)") || !strings.Contains(note, "refusal 409") {
		t.Fatalf("the note must name the refusal: %q", note)
	}
	var sessions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE task_id=$1`, taskID).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("the refused start leaked a session: %d %v", sessions, err)
	}

	// Room under the budget again (here: the invented runs are removed); the next wake retries.
	lifecycleSQL(t, e, `DELETE FROM execution WHERE id LIKE 'budget-run-%' AND task_id=$1`, taskID)
	wait, r, p = step(t)
	if wait != "review replan PR retired" || !r.Finished || r.Change.RestartSessionID == "" || r.Change.RestartSessionID == sid || p.ClosedAt == nil {
		t.Fatalf("the retry did not start the fresh writer: %q %+v", wait, r.Change)
	}
}

func TestReplanPreForgeCloseRefusalShape(t *testing.T) {
	for reason, want := range map[string]string{
		`409 {"statusCode":409,"error":"Conflict","message":"Publisher command is inactive"}` + "\n": "Publisher command is inactive (refusal 409)",
		`409 {"statusCode":409,"error":"Conflict","message":"Pull request head moved"}`:              "",
		`403 {"statusCode":403,"error":"Forbidden","message":"Publisher command is inactive"}`:       "",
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
// on its next wake without a database edit.
func TestReviewReplanRetriesPreForgeCloseRefusal(t *testing.T) {
	const stored = `409 {"statusCode":409,"error":"Conflict","message":"Publisher command is inactive"}` + "\n"
	for _, legacy := range []bool{false, true} {
		name := "receipt"
		if legacy {
			name = "stored terminal row"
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
				const refusal = "Publisher command is inactive (refusal 409)"
				if got.ClosePending || got.CloseError != "" || got.CloseAdmissionError != refusal || got.CloseAdmissionAttempts != 1 ||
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
		})
	}
}
