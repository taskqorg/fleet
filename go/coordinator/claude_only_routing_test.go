package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement (work-allocation.md, Owner-set shares; fleet-conversations.md, Fleet Review placement): a zero share
// takes its agent kind out of every new conversation. Reviews, the PM profile and pipeline steps move to a permitted
// kind; a profile fixed to the excluded kind waits with the reason. With shares unset a review prefers another kind
// than its writer's. Risk: a review that waits for or runs on an excluded kind, or a failed run instead of a wait.
func TestZeroShareRoutesNewWorkToPermittedKind(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "claude-only", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet", "contextFiles": []string{"rules.md"},
			"roles": doc{"reviewer": codexReviewProfile, "worker": "coding-worker", "pm": "pm"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented routing fixture."}},
	}}, h, &project)
	q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
	if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack", Intake: "all",
			Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{fleetReviewProject}}})
	}); err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{}
	models := map[string][]string{"claude": {"sonnet", "opus"}, "codex": {"gpt-6.2-sol"}}
	for harness, list := range models {
		host := harness + "-host"
		secrets[host] = e.registerHost(t, host)
		version, platform := "1.2.3", contract.PlatformLinux
		if harness == "claude" {
			platform = contract.PlatformWin32
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: platform, Load: testPlacementLoad(),
			Capabilities:    []string{string(contract.CapabilityStartAccessV1), "codex"},
			HarnessVersions: []contract.HarnessVersion{{Harness: harness, Expected: version, Observed: &version}},
		}, map[string]string{"Authorization": "Bearer " + secrets[host]})
		if code != 200 {
			t.Fatalf("host observation: %d %v", code, body)
		}
		binding := doc{"hostId": host, "binding": harness + "-login", "readiness": "ready", "models": list}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,$2,$3,'all',$4)`, harness+"-account", harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
		reading := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		 VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, reading, harness+"-account", host)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
		 VALUES ($1,$2,false,'limit_reading',1,now(),$3)`, newID(), reading,
			jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + time.Hour.Milliseconds()}}}}))
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	type placed struct {
		ID, Host, Profile, Harness, State, Wait string
		Review                                  *reviewIndependence
	}
	placement := func(session string) placed {
		t.Helper()
		var p placed
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,coalesce(host_id,''),coalesce(profile_id,''),coalesce(harness,''),
		 state::text,coalesce(data->>'waitDetail','') FROM execution WHERE session_id=$1`, session).Scan(
			&p.ID, &p.Host, &p.Profile, &p.Harness, &p.State, &p.Wait); err != nil {
			t.Fatal(err)
		}
		var winner []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT winner FROM route_decision
		 WHERE execution_id=$1 AND winner IS NOT NULL ORDER BY id DESC LIMIT 1),'{}')`, p.ID).Scan(&winner); err != nil {
			t.Fatal(err)
		}
		var w struct {
			Review *reviewIndependence `json:"review"`
		}
		if err := json.Unmarshal(winner, &w); err != nil {
			t.Fatal(err)
		}
		p.Review = w.Review
		return p
	}
	finish := func() {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE kind='agent_run' AND state IN ('preparing','running') AND data->>'fixtureWriter' IS NULL`)
	}
	// A running writer of one agent kind asks for the independent review by role, as a Fleet worker does.
	review := func(writerHarness, request string) (string, string) {
		t.Helper()
		host := writerHarness + "-host"
		caller, execution, command := newID(), newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by) VALUES ($1,$2,$3)`, caller, fleetReviewProject, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id,project_id,session_id,directed_by,data)
		 VALUES ($1,'agent_run','running',$2,$3,$4,$5,$6)`, execution, host, fleetReviewProject, caller, testOwnerEmail,
			jsonBytes(doc{"fixtureWriter": true, "agentConfig": doc{"id": "coding-worker", "harness": writerHarness, "model": models[writerHarness][0]}}))
		lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out)
		 VALUES ($1,$2,$3,$4,'start','started','{}',true)`, command, execution, host, fleetReviewProject)
		code, body := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: command, ExecutionId: &execution,
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": "session_start", "arguments": doc{"role": "reviewer", "requestId": request, "text": "Review the invented candidate " + request},
			}}),
		}, map[string]string{"Authorization": "Bearer " + secrets[host]})
		var response struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(jsonBytes(body), &response); code != 200 || err != nil || response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatalf("review start by a %s writer: %d %v", writerHarness, code, body)
		}
		var reply contract.SessionStartReply
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &reply); err != nil || reply.SessionId == "" || reply.SessionId == caller {
			t.Fatalf("review needs its own conversation: %s (%v)", response.Result.Content[0].Text, err)
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, execution)
		return reply.SessionId, caller
	}

	t.Run("shares unset: the review prefers another kind than the writer", func(t *testing.T) {
		for writer, want := range map[string]string{"claude": "codex", "codex": "claude"} {
			session, _ := review(writer, "normal-"+writer)
			dispatch()
			p := placement(session)
			if p.Host != want+"-host" || p.Profile != reviewProfileID(want) || p.Review == nil || p.Review.SameHarness || p.Review.WriterHarness != writer {
				t.Fatalf("review of a %s writer = %+v (review %+v), want %s", writer, p, p.Review, want)
			}
			finish()
		}
	})

	var weights contract.BalanceSetReply
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "installation", "id": "balancing"}, "field": "weights", "value": []int{0, 0, 10}, "until": time.Now().Add(time.Hour).UnixMilli()}, h, &weights)

	t.Run("zero share: the review runs on the writer's kind with the reviewer profile", func(t *testing.T) {
		session, writer := review("claude", "claude-only")
		dispatch()
		p := placement(session)
		if session == writer || p.Host != "claude-host" || p.Profile != claudeReviewProfile || p.Harness != "claude" {
			t.Fatalf("same-kind review = %+v", p)
		}
		if p.Review == nil || !p.Review.SameHarness || p.Review.WriterHarness != "claude" || p.Review.Reason != "Codex GPT-6.2 Sol: "+balanceSharesReason {
			t.Fatalf("route decision does not record the same-kind review and why: %+v", p.Review)
		}
		finish()
	})

	t.Run("zero share: pm goes to the permitted kind", func(t *testing.T) {
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "profileId": "pm", "requestId": "pm-claude", "text": "Plan the invented work."}, h, &session)
		dispatch()
		if p := placement(session.SessionId); p.Host != "claude-host" || p.Harness != "claude" || p.Profile != "pm" {
			t.Fatalf("pm placement = %+v", p)
		}
		finish()
	})

	t.Run("zero share: a profile fixed to the excluded kind waits", func(t *testing.T) {
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "profileId": "codex-researcher", "requestId": "fixed-codex", "text": "Research the invented question."}, h, &session)
		dispatch()
		dispatch()
		if p := placement(session.SessionId); p.Host != "" || p.State != "preparing" || p.Wait != balanceSharesReason {
			t.Fatalf("excluded fixed profile = %+v, want an unplaced wait with the share reason", p)
		}
		var explicit contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "role": "reviewer", "reviewer": "codex", "requestId": "explicit-codex", "text": "Review the invented candidate."}, h, &explicit)
		dispatch()
		dispatch()
		if p := placement(explicit.SessionId); p.Host != "" || p.State != "preparing" || !strings.Contains(p.Wait, balanceSharesReason) {
			t.Fatalf("explicit review on the excluded kind = %+v, want an unplaced wait with the share reason", p)
		}
	})

	t.Run("zero share: a session-marked fork or handoff on the excluded kind still starts", func(t *testing.T) {
		for _, mark := range []string{"fork", "handoff"} {
			var session contract.SessionStartReply
			e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "profileId": "codex-researcher", "requestId": "marked-" + mark, "text": "Continue the invented work."}, h, &session)
			if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
				s, err := dispatchSessionByID(q, session.SessionId)
				if err != nil {
					return err
				}
				if mark == "fork" {
					s.ForkNativeSessionID = "native-parent"
				} else {
					s.PendingHandoffID = "handoff-1"
				}
				return dispatchSessionPut(q, &s)
			}); err != nil {
				t.Fatal(err)
			}
			dispatch()
			if p := placement(session.SessionId); p.Wait == balanceSharesReason || p.Host == "" && p.State == "preparing" {
				t.Fatalf("%s marked on the session = %+v, want a start on its own kind", mark, p)
			}
			finish()
		}
	})

	t.Run("zero share: the reviewed coding pipeline writes and reviews on the permitted kind", func(t *testing.T) {
		var sessions [2]string
		step := func(runID string, index int) string {
			t.Helper()
			if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
				var run *runRecord
				var err error
				if runID == "" {
					if run, err = startRun(q, pipelineStartOptions{File: "coding-task-reviewed.json", ProjectID: new(fleetReviewProject)}); err != nil {
						return err
					}
					if _, err := pipelineNext(q, run); err != nil {
						return err
					}
				} else if run, err = getRun(q, runID); err != nil {
					return err
				}
				runID = run.ID
				if err := run.selectStep(q, index); err != nil {
					return err
				}
				id, err := startAgentStep(q, run, run.def(index), run.row(index), "Work on the invented candidate", nil)
				if err != nil {
					return err
				}
				run.Steps[index].ExecutionID = id
				run.entry(index).Dispatch.NativeExecutionId = &id
				execution, err := executionGetAs[dispatchExecution](q, id)
				if err != nil {
					return err
				}
				sessions[index] = execution.SessionID
				return run.put(q)
			}); err != nil {
				t.Fatal(err)
			}
			return runID
		}
		run := step("", 0)
		dispatch()
		writer := placement(sessions[0])
		if writer.Host != "claude-host" || writer.Harness != "claude" || writer.Profile != "coding-worker" {
			t.Fatalf("pipeline writer = %+v", writer)
		}
		finish()
		step(run, 1)
		dispatch()
		reviewer := placement(sessions[1])
		if sessions[0] == sessions[1] || reviewer.Host != "claude-host" || reviewer.Profile != claudeReviewProfile ||
			reviewer.Review == nil || !reviewer.Review.SameHarness {
			t.Fatalf("pipeline reviewer = %+v (review %+v), writer session %s, reviewer session %s", reviewer, reviewer.Review, sessions[0], sessions[1])
		}
	})
}
