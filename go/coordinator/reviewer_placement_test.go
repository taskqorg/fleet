package main

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: Auto picks an eligible provider before launch. Pins, concurrent retries and an existing choice
// keep their scope. Risks: a second session, an unchecked switch after quota reset, or a write-capable review.
func TestFleetReviewPlacement(t *testing.T) {
	e := openTestCoordinator(t, false)
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "review-project", "id": fleetReviewProject, "content": doc{
		"settings":     doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"reviewer": claudeReviewProfile}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, e.ownerHeaders(), &project)
	var presets contract.SessionPresetsReply
	e.opInto(t, "session_presets", doc{"projectId": fleetReviewProject}, e.ownerHeaders(), &presets)
	var reviewPreset contract.SessionPreset
	for _, p := range presets.Presets {
		if p.Id == "review" {
			reviewPreset = p
			break
		}
	}
	if !isTrue(reviewPreset.ReviewerPicker) || deref(reviewPreset.ProfileId) != claudeReviewProfile {
		t.Fatalf("Fleet Review must keep profile metadata for clients that use a fixed profile: %+v", reviewPreset)
	}

	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack", Intake: "all",
			Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{fleetReviewProject}}})
	}); err != nil {
		t.Fatal(err)
	}

	for _, host := range []string{"claude-host", "codex-host"} {
		secret := e.registerHost(t, host)
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1)},
		}, map[string]string{"Authorization": "Bearer " + secret})
		if code != 200 {
			t.Fatalf("host observation: %d %v", code, body)
		}
	}
	for harness, model := range map[string]string{"claude": "sonnet", "codex": "gpt-6.2-sol"} {
		binding := doc{"hostId": harness + "-host", "binding": harness + "-login", "readiness": "ready", "models": []string{model}}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		 VALUES ($1,$1,$2,$3,'all',$4)`, harness+"-account", harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	quota := func(harness string, pct int, reset time.Duration) {
		t.Helper()
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		 VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, id, harness+"-account", harness+"-host")
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
		 VALUES ($1,$2,false,'limit_reading',1,now(),
		 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
		 'period','weekly','pct',$3::int,'resetsAt',$4::bigint)))))`, newID(), id, pct, nowMs()+reset.Milliseconds())
	}
	start := func(id, choice, host string) string {
		t.Helper()
		body := doc{"projectId": fleetReviewProject, "preset": "review", "requestId": id, "text": "Review the invented candidate " + id}
		if choice != "" {
			body["reviewer"] = choice
		}
		if host != "" {
			body["hostId"] = host
		}
		var reply contract.SessionStartReply
		e.opInto(t, "session_start", body, e.ownerHeaders(), &reply)
		return reply.SessionId
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	assert := func(session, wantHost, wantProfile, wantWait string) {
		t.Helper()
		var host, profile, wait string
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(host_id),''),coalesce(max(profile_id),''),
		 coalesce(max(data->>'waitDetail'),''),count(*) FROM execution WHERE session_id=$1`, session).Scan(&host, &profile, &wait, &count); err != nil {
			t.Fatal(err)
		}
		if host != wantHost || profile != wantProfile || count != 1 || !strings.Contains(wait, wantWait) {
			t.Fatalf("placement = host %q, profile %q, wait %q, runs %d; want %q / %q / %q / 1", host, profile, wait, count, wantHost, wantProfile, wantWait)
		}
		if wantHost == "" {
			return
		}
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT payload->'payload' FROM command WHERE session_id=$1 AND kind='start'`, session).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p contract.StartPayload
		if err := json.Unmarshal(raw, &p); err != nil || !isTrue(p.ReadOnly) || p.Branch == nil || *p.Branch || p.NativeSessionId != nil {
			t.Fatalf("first reviewer start was not detached/read-only and fresh: %v", err)
		}
	}

	quota("claude", 100, time.Hour)
	quota("codex", 9, time.Hour)
	var auto [2]string
	var group sync.WaitGroup
	for i := range auto {
		group.Go(func() { auto[i] = start("auto-replay", "", "") })
	}
	group.Wait()
	if auto[0] != auto[1] || auto[0] == "" {
		t.Fatalf("concurrent start returned different sessions: %v", auto)
	}
	pin := start("explicit-claude", "claude", "")
	for _, session := range []string{auto[0], pin} {
		if code, body := e.callJSON(t, "POST", "/api/ops/session_fork", doc{
			"sessionId": session, "requestId": "pending-fork", "text": "Fork this review",
		}, e.ownerHeaders()); code != 409 {
			t.Fatalf("pending review fork was accepted: %d %v", code, body)
		}
	}
	dispatch()
	assert(auto[0], "codex-host", codexReviewProfile, "")
	assert(pin, "", claudeReviewProfile, "Waiting for Claude Sonnet. Weekly quota reached (100%). Next reset")

	quota("claude", 12, time.Hour)
	quota("codex", 100, time.Hour)
	reverse := start("reverse", "auto", "")
	hostPin := start("host-pin", "auto", "codex-host")
	explicitCodex := start("explicit-codex", "codex", "")
	dispatch()
	assert(auto[0], "codex-host", codexReviewProfile, "")
	assert(reverse, "claude-host", claudeReviewProfile, "")
	assert(pin, "claude-host", claudeReviewProfile, "")
	assert(hostPin, "", "", "quota reached")
	assert(explicitCodex, "", codexReviewProfile, "Waiting for Codex GPT-6.2 Sol. Weekly quota reached")

	quota("codex", 100, -time.Second)
	dispatch()
	assert(hostPin, "", "", "Quota availability unknown")
	assert(explicitCodex, "", codexReviewProfile, "Quota availability unknown")
	quota("codex", 1, time.Hour)
	dispatch()
	assert(hostPin, "codex-host", codexReviewProfile, "")
	assert(explicitCodex, "codex-host", codexReviewProfile, "")

	incompatible := start("incompatible-host", "claude", "codex-host")
	dispatch()
	dispatch()
	assert(incompatible, "", claudeReviewProfile, "Waiting for Claude Sonnet")

	subject := doc{"projectId": fleetReviewProject, "role": "reviewer", "subject": "pr:fixture#1", "access": "read", "requestId": "subject-legacy", "profileId": claudeReviewProfile}
	var subjectReview contract.SessionStartReply
	e.opInto(t, "session_start", subject, e.ownerHeaders(), &subjectReview)
	delete(subject, "profileId")
	subject["requestId"], subject["reviewer"] = "subject-duplicate", "claude"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", subject, e.ownerHeaders()); code != 409 {
		t.Fatalf("the explicit reviewer opened a duplicate subject: %d %v", code, body)
	}
	subject["requestId"], subject["reviewer"], subject["subject"] = "subject-auto", "auto", "pr:fixture#2"
	e.opInto(t, "session_start", subject, e.ownerHeaders(), &subjectReview)
	delete(subject, "reviewer")
	subject["requestId"], subject["profileId"] = "subject-auto-duplicate", codexReviewProfile
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", subject, e.ownerHeaders()); code != 409 {
		t.Fatalf("the direct profile ignored a pending Auto review: %d %v", code, body)
	}
	var concurrentBodies [2]int
	for i, text := range []string{"Review the invented candidate auto-replay", "Review a different exact head"} {
		body := doc{"projectId": fleetReviewProject, "preset": "review", "requestId": "auto-replay", "text": text}
		concurrentBodies[i], _ = e.callJSON(t, "POST", "/api/ops/session_start", body, e.ownerHeaders())
	}
	if concurrentBodies != [2]int{200, 409} {
		t.Fatalf("review replay identities: %v", concurrentBodies)
	}

	q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
	var pipelineSession string
	if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
		run, err := startRun(q, pipelineStartOptions{File: "coding-task-reviewed.json", ProjectID: new(fleetReviewProject)})
		if err != nil {
			return err
		}
		const reviewIndex = 1
		if err := run.selectStep(q, reviewIndex); err != nil {
			return err
		}
		run.Steps[reviewIndex].ExecutionID, err = startAgentStep(q, run, run.def(reviewIndex), run.row(reviewIndex), "Review the staged synthetic candidate", nil)
		if err != nil {
			return err
		}
		id := run.Steps[reviewIndex].ExecutionID
		run.entry(reviewIndex).Dispatch.NativeExecutionId = &id
		execution, err := executionGetAs[dispatchExecution](q, id)
		if err != nil {
			return err
		}
		pipelineSession = execution.SessionID
		if execution.Dispatch.Reviewer != reviewAuto {
			t.Fatal("pipeline did not enqueue an unbound reviewer")
		}
		return run.put(q)
	}); err != nil {
		t.Fatal(err)
	}
	quota("claude", 100, time.Hour)
	dispatch()
	assert(pipelineSession, "codex-host", codexReviewProfile, "")

	var delegated delegationRec
	if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
		profile, err := readTrustedProfile(q, "claude-worker")
		if err != nil {
			return err
		}
		session := agentSession{ID: newID(), ProjectID: fleetReviewProject, DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(profile), Account: "claude-account"}
		if err := sessionPut(q, &session); err != nil {
			return err
		}
		parent := delegationExecution{ID: newID(), SessionID: session.ID, AgentConfig: session.AgentConfig, State: "running"}
		if err := executionPut(q, &parent); err != nil {
			return err
		}
		command := agentCommand{ExecutionID: parent.ID, Kind: "start", Status: "started"}
		request := &contract.ChildRequest{ProfileId: codexReviewProfile, RequestId: "fixture-review", Input: "Review the synthetic candidate"}
		if _, err := e.app.delegationChild(q, request, command); err == nil {
			t.Fatal("cross-provider delegation accepted an incompatible inherited account")
		}
		session.Account = ""
		if err := sessionPut(q, &session); err != nil {
			return err
		}
		request.ProfileId = "review-auto"
		reply, err := e.app.delegationChild(q, request, command)
		if err != nil {
			return err
		}
		delegated = reply.(delegationRec)
		replay, err := e.app.delegationChild(q, request, command)
		if err != nil {
			return err
		}
		if replay.(delegationRec).ChildExecutionID != delegated.ChildExecutionID {
			t.Fatal("delegated review retry created another child")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dispatch()
	assert(delegated.ChildSessionID, "", "", "")
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, delegated.ParentExecutionID)
	dispatch()
	assert(delegated.ChildSessionID, "codex-host", codexReviewProfile, "")
	quota("claude", 7, time.Hour)

	for _, host := range []string{"claude-host", "codex-host"} {
		var updated contract.HostsUpdateReply
		e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	}
	busy := start("no-free-slot", "auto", "")
	dispatch()
	assert(busy, "", "", "Waiting for a reviewer. Eligible hosts are busy.")

	legacy := doc{"projectId": "hello-world", "preset": "review", "requestId": "legacy", "text": "Review the invented legacy candidate"}
	var reply contract.SessionStartReply
	e.opInto(t, "session_start", legacy, e.ownerHeaders(), &reply)
	if got, _ := jsonText(reply.ProfileId); got != claudeReviewProfile {
		t.Fatalf("legacy Review resolved to %q", got)
	}
	legacy["reviewer"], legacy["requestId"] = "auto", "no-cross-project"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", legacy, e.ownerHeaders()); code != 400 {
		t.Fatalf("other project accepted Fleet Review: %d %v", code, body)
	}
}

// Status-only provider events and expired windows must not be confused with a current numeric observation.
func TestReviewQuotaSignals(t *testing.T) {
	const now = 3_600_000
	future, past := float64(now+int(time.Hour.Milliseconds())), float64(now-1000)
	fresh := Reading{Period: "weekly", At: now - 20, ResetsAt: &future, State: "known", Status: ptr("allowed")}
	ignored := Reading{Period: "weekly-fable", Pct: ptr(100.0), At: now - 10, ResetsAt: &future, State: "known"}
	stale := Reading{Period: "unknown", At: now - 12_000_000, State: "unknown"}
	expired := Reading{Period: "weekly", At: now - 2000, ResetsAt: &past, State: "unknown", Pct: ptr(100.0)}
	for _, tc := range []struct {
		name      string
		reading   []Reading
		threshold *float64
		wait      bool
	}{
		{"status is current at the provider threshold", []Reading{fresh, ignored, stale}, nil, false},
		{"status cannot prove a lower numeric threshold", []Reading{fresh}, ptr(90.0), true},
		{"elapsed reset alone is not evidence", []Reading{expired}, nil, true},
		{"a current observation after reset restores eligibility", []Reading{expired, fresh}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, probe := reviewQuota(tc.threshold, tc.reading, now, time.Minute, "sonnet")
			if (reason != "") != tc.wait || probe.IsZero() == tc.wait {
				t.Fatalf("wait %q, probe %v, want wait %v", reason, probe, tc.wait)
			}
		})
	}
}
