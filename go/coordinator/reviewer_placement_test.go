package main

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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
		version := "1.2.3"
		platform := contract.PlatformLinux
		if host == "claude-host" {
			platform = contract.PlatformWin32
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: platform, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			HarnessVersions: []contract.HarnessVersion{{Harness: strings.TrimSuffix(host, "-host"), Expected: version, Observed: &version}},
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

	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": fleetReviewProject, "preset": "review", "reviewer": "claude",
		"hostId": "codex-host", "requestId": "incompatible-host", "text": "Review the invented candidate",
	}, e.ownerHeaders()); code != 409 || !strings.Contains(string(jsonBytes(body)), codexReviewProfile) {
		t.Fatalf("incompatible Claude pin should offer Codex immediately: %d %v", code, body)
	}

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
		session.HostID = "codex-host"
		if err := sessionPut(q, &session); err != nil {
			return err
		}
		request.ProfileId = claudeReviewProfile
		if _, err := e.app.delegationChild(q, request, command); err == nil || !strings.Contains(err.Error(), codexReviewProfile) {
			t.Fatalf("unplaceable Claude delegation should fail immediately and offer Codex: %v", err)
		}
		session.HostID = ""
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
	const refusal = "No compatible online host and subscription for Codex. Use another eligible host."
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', data=data || jsonb_build_object('stopDetail',$2::text) WHERE id=$1`, delegated.ChildExecutionID, refusal)
	if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
		parent, err := sessionByID(q, delegated.ParentSessionID)
		if err != nil {
			return err
		}
		parent.NativeSessionID = "fixture-parent-native"
		if err := sessionPut(q, &parent); err != nil {
			return err
		}
		for range 2 {
			if err := e.app.delegationReconcile(q); err != nil {
				return err
			}
		}
		result, err := delegationGet(q, delegated.ID)
		if err != nil {
			return err
		}
		if result.State != "delivered" || !strings.Contains(string(result.Result), refusal) {
			t.Fatalf("delegation lost its refusal: %s %s", result.State, result.Result)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var continuations int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM message WHERE session_id=$1 AND request_id=$2 AND text LIKE $3`,
		delegated.ParentSessionID, "child-result:"+delegated.ID, "%"+refusal+"%").Scan(&continuations); err != nil || continuations != 1 {
		t.Fatalf("delegation refusal continuations = %d (%v), want one", continuations, err)
	}
	quota("claude", 7, time.Hour)

	for _, host := range []string{"claude-host", "codex-host"} {
		var updated contract.HostsUpdateReply
		e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	}
	busy := start("no-free-slot", "auto", "")
	dispatch()
	assert(busy, "", "", "Waiting for a reviewer. Eligible hosts are busy.")

	var paused contract.HostsUpdateReply
	e.opInto(t, "hosts_update", doc{"id": "claude-host", "intake": "paused"}, e.ownerHeaders(), &paused)
	lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload,'{bindings,0,models}','["opus"]'), intake='paused'
		WHERE id='claude-account'`)
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": fleetReviewProject, "role": "reviewer", "reviewer": "claude", "hostId": "claude-host",
		"requestId": "paused-incompatible", "text": "Review the invented candidate",
	}, e.ownerHeaders()); code != 409 || !strings.Contains(string(jsonBytes(body)), codexReviewProfile) {
		t.Fatalf("paused incompatible Claude route should be refused: %d %v", code, body)
	}
	lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload,'{bindings,0,models}','["sonnet"]') WHERE id='claude-account'`)
	compatiblePaused := start("paused-compatible", "claude", "claude-host")
	dispatch()
	assert(compatiblePaused, "", claudeReviewProfile, "Paused")
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='all' WHERE id='claude-account'`)
	e.opInto(t, "hosts_update", doc{"id": "claude-host", "intake": "all"}, e.ownerHeaders(), &paused)

	legacy := doc{"projectId": "hello-world", "preset": "review", "requestId": "legacy", "text": "Review the invented legacy candidate"}
	var reply contract.SessionStartReply
	e.opInto(t, "session_start", legacy, e.ownerHeaders(), &reply)
	// hello-world maps no reviewer role: the system default reviewer role plays it, so the reviewer is chosen at dispatch
	// like any project's mapped reviewer (T-FLT-1125), instead of the preset's fixed Claude fallback.
	if got, _ := jsonText(reply.Role); got != "reviewer" {
		t.Fatalf("legacy Review resolved to role %q: %+v", got, reply)
	}
	// A project that blocks the reviewer role (roles.reviewer is none) maps no reviewer: an explicit choice is refused.
	if code, body := e.callJSON(t, "POST", "/api/ops/project_create", doc{"requestId": "blocked-review", "id": "blocked-review", "content": doc{
		"settings":     doc{"id": "blocked-review", "name": "blocked-review", "roles": doc{"reviewer": "none"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented blocked reviewer."}},
	}}, e.ownerHeaders()); code != 200 {
		t.Fatalf("blocked reviewer project: %d %v", code, body)
	}
	legacy["projectId"], legacy["reviewer"], legacy["requestId"] = "blocked-review", "auto", "no-cross-project"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", legacy, e.ownerHeaders()); code != 400 {
		t.Fatalf("project without a reviewer role accepted an explicit choice: %d %v", code, body)
	}

	const canary = "review-canary"
	create := func(project, profile string) (int, doc) {
		t.Helper()
		return e.callJSON(t, "POST", "/api/ops/project_create", doc{"requestId": project, "id": project, "content": doc{
			"settings":     doc{"id": project, "name": project, "roles": doc{"reviewer": profile}, "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented review canary."}},
		}}, e.ownerHeaders())
	}
	if code, body := create("invalid-review", "coding-worker"); code != 400 {
		t.Fatalf("publishing worker accepted as reviewer: %d %v", code, body)
	}
	if code, body := create(canary, codexReviewProfile); code != 200 {
		t.Fatalf("mapped Codex reviewer rejected: %d %v", code, body)
	}
	if code, body := create("legacy-review", claudeReviewProfile); code != 200 {
		t.Fatalf("mapped Claude reviewer rejected: %d %v", code, body)
	}
	e.opInto(t, "session_start", doc{"projectId": "legacy-review", "preset": "review", "requestId": "legacy-write", "access": "write"}, e.ownerHeaders(), &reply)
	if string(reply.Access) != `"write"` || string(reply.Branch) != "true" {
		t.Fatalf("the legacy preset's explicit checkout override changed: %+v", reply)
	}
	var saved projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "legacy-saved", "id": "legacy-saved", "content": doc{
		"settings": doc{"id": "legacy-saved", "name": "Invented saved preset", "roles": doc{"reviewer": claudeReviewProfile},
			"contextFiles": []string{"rules.md"}, "presets": []doc{{"id": "review", "name": "Review", "role": "reviewer", "access": "write"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review preset fixture."}},
	}}, e.ownerHeaders(), &saved)
	e.opInto(t, "session_start", doc{"projectId": "legacy-saved", "preset": "review", "requestId": "legacy-saved-checkout"}, e.ownerHeaders(), &reply)
	if string(reply.Access) != `"write"` || string(reply.Branch) != "true" {
		t.Fatalf("the legacy preset's saved checkout defaults changed: %+v", reply)
	}
	var canaryPresets contract.SessionPresetsReply
	e.opInto(t, "session_presets", doc{"projectId": canary}, e.ownerHeaders(), &canaryPresets)
	for _, preset := range canaryPresets.Presets {
		if preset.Id == "review" && (isTrue(preset.ReviewerPicker) || preset.Access != "read" || preset.Branch) {
			t.Fatalf("the mapped preset changed its detached controls: %+v", preset)
		}
	}
	lifecycleSQL(t, e, `DELETE FROM managed_account WHERE id='claude-account'`)
	setReviewGrant := func(granted bool) {
		t.Helper()
		projects := []string{fleetReviewProject}
		if granted {
			projects = append(projects, canary)
		}
		if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack", Intake: "all",
				Tools: toolNames("youtrack"), Access: connAccess{Projects: projects}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	preflight := func(wantState, wantWait string) string {
		t.Helper()
		var id string
		if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
			run, err := startRun(q, pipelineStartOptions{File: "coding-task-reviewed.json", ProjectID: new(canary)})
			if err != nil {
				return err
			}
			id = run.ID
			if _, err := pipelineNext(q, run); err != nil {
				return err
			}
			if run.State != wantState || !strings.Contains(run.ReviewWait, wantWait) || run.entry(0).ExecutionRef != nil {
				t.Fatalf("review preflight = %s, %q, implement ref=%+v; want %s, %q and no implementation", run.State, run.ReviewWait, run.entry(0).ExecutionRef, wantState, wantWait)
			}
			if wantState == "failed" && !strings.Contains(string(run.Result.Error), "connection youtrack") {
				t.Fatalf("review preflight did not report the denied grant: %s", run.Result.Error)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	preflight("failed", "")
	preflight("failed", "")
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE project_id=$1 AND cause=$2`, canary, "reviewer-setup:"+canary).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("want one project Problem for the repeated grant denial; got %d: %v", problems, err)
	}
	setReviewGrant(true)
	waiting := preflight("running", "Eligible hosts are busy")
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE kind='agent_run' AND state IN ('preparing','running')`)
	queueCanaryReview := func(runID string) string {
		t.Helper()
		var session string
		if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
			var run *runRecord
			var err error
			if runID == "" {
				run, err = startRun(q, pipelineStartOptions{
					File: "coding-task-reviewed.json", ProjectID: new(canary),
					Overrides: jsonBytes(pipelineOverrides{Profile: "coding-worker", Account: "claude-account", Reviewer: reviewCodex}),
				})
			} else {
				run, err = getRun(q, runID)
			}
			if err != nil {
				return err
			}
			if i, err := pipelineNext(q, run); err != nil || i != 0 || run.State != "running" {
				t.Fatalf("available Codex slot did not admit implementation: index %d, state %s, %v", i, run.State, err)
			}
			const reviewIndex = 1
			if err := run.selectStep(q, reviewIndex); err != nil {
				return err
			}
			id, err := startAgentStep(q, run, run.def(reviewIndex), run.row(reviewIndex), "Review the staged synthetic candidate", nil)
			if err != nil {
				return err
			}
			run.Steps[reviewIndex].ExecutionID = id
			run.entry(reviewIndex).Dispatch.NativeExecutionId = &id
			execution, err := executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return err
			}
			session = execution.SessionID
			if execution.Dispatch.Reviewer != run.ReviewerChoice || execution.Dispatch.Account != nil {
				t.Fatalf("review selection inherited worker overrides: %+v", execution.Dispatch)
			}
			return run.put(q)
		}); err != nil {
			t.Fatal(err)
		}
		return session
	}
	canaryReview := queueCanaryReview(waiting)
	dispatch()
	assert(canaryReview, "codex-host", codexReviewProfile, "")
	var provenance string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT harness FROM execution WHERE session_id=$1 AND project_id=$2`, canaryReview, canary).Scan(&provenance); err != nil || provenance != "codex" {
		t.Fatalf("cross-project reviewer harness provenance = %q, %v", provenance, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE session_id=$1`, canaryReview)
	revoked := queueCanaryReview("")
	setReviewGrant(false)
	dispatch()
	var revokedState, revokedCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, data#>>'{error,code}' FROM execution WHERE session_id=$1 AND host_id IS NULL`, revoked).Scan(&revokedState, &revokedCode); err != nil || revokedState != "failed" || revokedCode != "reviewer-setup" {
		t.Fatalf("revoked grant dispatch = %q, %q, %v", revokedState, revokedCode, err)
	}
	setReviewGrant(true)
	e.opInto(t, "session_start", doc{
		"projectId": canary, "role": "reviewer", "requestId": "mapped-codex", "text": "Review the invented exact candidate.",
	}, e.ownerHeaders(), &reply)
	dispatch()
	assert(reply.SessionId, "codex-host", codexReviewProfile, "")

	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE session_id=$1`, reply.SessionId)
	lifecycleSQL(t, e, `UPDATE definition SET retired_at=now() WHERE kind='agent' AND id=$1`, claudeReviewProfile)
	missingClaude := start("fallback-missing-claude-profile", "", "")
	dispatch()
	assert(missingClaude, "codex-host", codexReviewProfile, "")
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
			reason, _, probe := reviewQuota(tc.threshold, tc.reading, now, time.Minute, "sonnet")
			if (reason != "") != tc.wait || probe.IsZero() == tc.wait {
				t.Fatalf("wait %q, probe %v, want wait %v", reason, probe, tc.wait)
			}
		})
	}
}

// Requirement: a configured reviewer starts through session_start outside Fleet.
// Risk: admission succeeds but dispatch still refuses the reviewer or grants a writable checkout.
func TestProjectCodexReviewerSessionStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	const projectID = "review-fixture"
	const memberEmail = "member@trial.test"
	var people contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": memberEmail, "name": "Member", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": projectID}}},
	}}, e.ownerHeaders(), &people)
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "review-project", "id": projectID, "content": doc{
		"settings":     doc{"id": projectID, "name": "Review fixture", "roles": doc{"reviewer": codexReviewProfile}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, e.ownerHeaders(), &project)

	const host, alternate = "review-host", "alternate-review-host"
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	alternateHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, alternate)}
	for id, headers := range map[string]map[string]string{
		host: hostHeaders, alternate: alternateHeaders,
	} {
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: id, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
		}, headers)
		if code != 200 {
			t.Fatalf("host observation: %d %v", code, body)
		}
	}
	binding := doc{"hostId": host, "binding": "review-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
	alternateBinding := doc{"hostId": alternate, "binding": "review-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-account','review-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{binding, alternateBinding}, "take": doc{"projects": []string{projectID}},
	}))
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-claude','review-claude','claude',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{
		"hostId": alternate, "binding": "claude-login", "readiness": "ready", "models": []string{"sonnet"},
	}}}))
	for account, id := range map[string]string{"review-account": host, "review-claude": alternate} {
		reading := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
			VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, reading, account, id)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
			VALUES ($1,$2,false,'limit_reading',1,now(),$3)`, newID(), reading,
			jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
	}

	caller, execution, command := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by) VALUES ($1,$2,$3)`, caller, projectID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id,project_id,session_id,directed_by,data)
		VALUES ($1,'agent_run','running',$2,$3,$4,$5,'{}')`, execution, host, projectID, caller, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out)
		VALUES ($1,$2,$3,$4,'start','started','{}',true)`, command, execution, host, projectID)
	startFrom := func(host, execution, command string, headers map[string]string, arguments doc) (int, doc) {
		return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: command, ExecutionId: &execution,
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": "session_start", "arguments": arguments,
			}}),
		}, headers)
	}
	start := func(arguments doc) (int, doc) { return startFrom(host, execution, command, hostHeaders, arguments) }

	var updated contract.HostsUpdateReply
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 2}, e.ownerHeaders(), &updated)
	if code, body := start(doc{"role": "reviewer", "hostId": host, "requestId": "capacity-changed", "text": "Review the invented candidate."}); code != 200 ||
		strings.Contains(string(jsonBytes(body)), `"isError":true`) {
		t.Fatalf("review with an available pinned slot = %d %v", code, body)
	}
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	if code, body := start(doc{"role": "reviewer", "hostId": host, "requestId": "idle-full-caller-host"}); code != 200 {
		t.Fatalf("idle reviewer session should be created without requesting a slot: %d %v", code, body)
	}
	var idleRuns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution e JOIN session s ON s.id=e.session_id
		WHERE s.payload->>'startRequest'=$1`, projectID+":idle-full-caller-host").Scan(&idleRuns); err != nil || idleRuns != 0 {
		t.Fatalf("idle reviewer runs = %d (%v), want none", idleRuns, err)
	}
	for _, tc := range []struct {
		args doc
		want string
	}{
		{doc{"role": "reviewer", "reviewer": "claude", "requestId": "no-claude", "text": "Review the invented candidate."}, codexReviewProfile},
		{doc{"role": "reviewer", "hostId": host, "requestId": "full-caller-host", "text": "Review the invented candidate."}, "Omit hostId"},
	} {
		code, body := start(tc.args)
		if code != 409 || !strings.Contains(string(jsonBytes(body)), tc.want) {
			t.Fatalf("review placement refusal = %d %v, want %q", code, body, tc.want)
		}
	}

	var sessions []string
	for i, route := range []doc{{"role": "reviewer"}, {"profileId": codexReviewProfile}, {"preset": "review"}, {"role": "reviewer", "reviewer": "auto"}} {
		route["requestId"], route["text"] = "review-"+strconv.Itoa(i), "Review the invented candidate."
		code, body := start(route)
		var response struct {
			Result struct {
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(jsonBytes(body), &response); code != 200 || err != nil || len(response.Result.Content) != 1 {
			t.Fatalf("session_start by %v: %d %v", route, code, body)
		}
		var reply contract.SessionStartReply
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &reply); err != nil {
			t.Fatal(err)
		}
		// The role and the standard preset name no provider: Auto binds the profile at placement.
		profile := jsonBytes(codexReviewProfile)
		if route["profileId"] == nil {
			profile = jsonBytes(nil)
		}
		if reply.SessionId == "" || string(reply.ProjectId) != string(jsonBytes(projectID)) ||
			string(reply.ProfileId) != string(profile) || string(reply.Access) != `"read"` || string(reply.Branch) != "false" {
			t.Fatalf("expected a detached read-only Codex review: %s", response.Result.Content[0].Text)
		}
		sessions = append(sessions, reply.SessionId)
	}
	if code, body := start(doc{"projectId": "desiign", "role": "reviewer", "requestId": "foreign-project"}); code != 403 {
		t.Fatalf("cross-project reviewer start: %d %v", code, body)
	}
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var refusedID, failureState, failureDetail string
	var notified, ended bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id, e.state, e.data->>'stopDetail', e.ended_at IS NOT NULL,
		EXISTS(SELECT 1 FROM queued_message WHERE session_id=$2 AND request_id='wake:' || e.id AND text LIKE '%Omit hostId%')
		FROM execution e JOIN session s ON s.id=e.session_id WHERE s.payload->>'startRequest'=$1`,
		projectID+":capacity-changed", caller).Scan(&refusedID, &failureState, &failureDetail, &ended, &notified); err != nil ||
		failureState != "failed" || !strings.Contains(failureDetail, "Omit hostId") || !ended || !notified {
		t.Fatalf("review refused after losing capacity = %s %q (%v), ended=%t, caller notified=%t", failureState, failureDetail, err, ended, notified)
	}
	var status contract.ExecutionStatusReply
	e.opInto(t, "execution_status", doc{"executionId": refusedID}, e.ownerHeaders(), &status)
	if deref(status.Reason) != failureDetail {
		t.Fatalf("review execution status reason = %q, want %q", deref(status.Reason), failureDetail)
	}
	for _, session := range sessions {
		var placedHost, profile string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id,profile_id FROM execution WHERE session_id=$1`, session).Scan(&placedHost, &profile); err != nil || placedHost != alternate || profile != codexReviewProfile {
			t.Fatalf("reviewer placement = %q/%q (%v), want %s/%s", placedHost, profile, err, alternate, codexReviewProfile)
		}
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT payload->'payload' FROM command WHERE session_id=$1 AND kind='start'`, session).Scan(&raw); err != nil {
			t.Fatalf("reviewer start command for %s: %v", session, err)
		}
		var payload contract.StartPayload
		if err := json.Unmarshal(raw, &payload); err != nil || !isTrue(payload.ReadOnly) || payload.Branch == nil || *payload.Branch {
			t.Fatalf("expected read-only detached start command for %s: %v", session, err)
		}
	}
	for _, tc := range []struct {
		body doc
		want int
	}{
		{doc{"projectId": "desiign", "profileId": codexReviewProfile, "requestId": "unmapped"}, 403},
		{doc{"projectId": projectID, "role": "reviewer", "requestId": "write", "access": "write"}, 400},
		{doc{"projectId": projectID, "role": "reviewer", "requestId": "picker", "reviewer": "auto"}, 200},
	} {
		if code, body := e.callJSON(t, "POST", "/api/ops/session_start", tc.body, e.ownerHeaders()); code != tc.want {
			t.Fatalf("session_start %v = %d %v, want %d", tc.body, code, body, tc.want)
		}
	}

	member := e.ownerHeaders()
	member["X-Fleet-Person"] = memberEmail
	var scoped contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"projectId": projectID, "role": "reviewer", "requestId": "scoped-director", "text": "Review the invented candidate.",
	}, member, &scoped)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var runDirector, holder, placedHost string
	var hasTake bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT directed_by,data#>>'{effectiveAccount,holder}',host_id,data ? 'takenFrom'
		FROM execution WHERE session_id=$1`, scoped.SessionId).
		Scan(&runDirector, &holder, &placedHost, &hasTake); err != nil || runDirector != memberEmail ||
		holder != testOwnerEmail || placedHost != alternate || hasTake {
		t.Fatalf("project member placement = director %q, holder %q, host %q, legacy take %t: %v",
			runDirector, holder, placedHost, hasTake, err)
	}

	other, otherCommand, otherSession := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by) VALUES ($1,$2,$3)`, otherSession, projectID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id,project_id,session_id,directed_by,data)
		VALUES ($1,'agent_run','running',$2,$3,$4,$5,'{}')`, other, host, projectID, otherSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out)
		VALUES ($1,$2,$3,$4,'start','started','{}',true)`, otherCommand, other, host, projectID)
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 2}, e.ownerHeaders(), &updated)
	// Leave only the busy host eligible while an unrelated run can still release a slot.
	projectItem := doc{"kind": "project", "id": projectID}
	e.opInto(t, "balance_set", doc{"item": projectItem, "field": "only",
		"value": contract.BalanceOnly{Hosts: []string{host}, Subscriptions: []string{}}}, e.ownerHeaders(), &contract.BalanceSetReply{})
	unpinned := doc{"role": "reviewer", "requestId": "unrelated-can-finish", "text": "Review the invented candidate."}
	if code, body := start(unpinned); code != 200 {
		t.Fatalf("unrelated active run can free a slot: %d %v", code, body)
	}
	pinned := doc{"role": "reviewer", "hostId": host, "requestId": "both-callers", "text": "Review the invented candidate."}
	if code, body := startFrom(host, other, otherCommand, hostHeaders, pinned); code != 409 || !strings.Contains(string(jsonBytes(body)), "Omit hostId") {
		t.Fatalf("callers occupying both slots should be refused: %d %v", code, body)
	}
	e.opInto(t, "balance_set", doc{"item": projectItem, "field": "only",
		"value": contract.BalanceOnly{Hosts: []string{}, Subscriptions: []string{}}}, e.ownerHeaders(), &contract.BalanceSetReply{})

	// Both hosts are saturated. The first reviewer can wait while the alternate caller has no pending review.
	// The second request would close the cycle across both hosts, so refuse it before creating a session.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now()
		WHERE (host_id=$1 AND state='preparing') OR session_id=(SELECT id FROM session WHERE payload->>'startRequest'=$2)`,
		alternate, projectID+":unrelated-can-finish")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, other, alternate)
	lifecycleSQL(t, e, `UPDATE command SET host_id=$2 WHERE id=$1`, otherCommand, alternate)
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	e.opInto(t, "hosts_update", doc{"id": alternate, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	crossHost := doc{"role": "reviewer", "requestId": "cross-host-first", "text": "Review the invented candidate."}
	if code, body := start(crossHost); code != 200 {
		t.Fatalf("a slot can still be freed on the alternate host: %d %v", code, body)
	}
	crossHost["requestId"] = "cross-host-second"
	if code, body := startFrom(alternate, other, otherCommand, alternateHeaders, crossHost); code != 409 ||
		!strings.Contains(string(jsonBytes(body)), "Review callers occupy all slots") {
		t.Fatalf("cross-host review cycle should be refused: %d %v", code, body)
	}
}

// Requirement: an ordinary pipeline reviewer role uses its mapping or the declared fallback.
// Built-in project runs use Auto instead, as covered by TestFleetReviewPlacement.
// Risk: reservation checks one profile while dispatch starts a different one.
func TestPipelineProjectReviewer(t *testing.T) {
	e := openTestCoordinator(t, false)
	q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
	for _, tc := range []struct {
		id      string
		mapped  string
		profile string
	}{
		{id: "mapped-review", mapped: claudeReviewProfile, profile: claudeReviewProfile},
		{id: "codex-review", mapped: codexReviewProfile, profile: codexReviewProfile},
		{id: "fallback-review", profile: codexReviewProfile},
	} {
		t.Run(tc.id, func(t *testing.T) {
			roles := doc{}
			if tc.mapped != "" {
				roles["reviewer"] = tc.mapped
			}
			var project projectWriteResult
			e.opInto(t, "project_create", doc{"requestId": tc.id, "id": tc.id, "content": doc{
				"settings":     doc{"id": tc.id, "name": tc.id, "roles": roles, "contextFiles": []string{"rules.md"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
			}}, e.ownerHeaders(), &project)
			if err := e.app.store.Write(e.ctx, q, []string{GLOBAL}, func(q *Request) error {
				if err := apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack",
					Intake: "all", Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{tc.id}}}); err != nil {
					return err
				}
				definition, err := loadPipelineDef(q, "coding-task-reviewed.json")
				if err != nil {
					return err
				}
				const reviewIndex = 1
				definition.Steps[reviewIndex].Output = nil
				run, err := startRun(q, pipelineStartOptions{File: "coding-task-reviewed.json", ProjectID: &tc.id, draft: definition})
				if err != nil {
					return err
				}
				if err := run.selectStep(q, reviewIndex); err != nil {
					return err
				}
				if !slices.Contains(run.Authority.RequestedCapabilities, contract.PipelineCapabilityRef{
					Kind: contract.PipelineCapabilityKindProfile, Id: tc.profile,
				}) {
					t.Fatalf("run authority does not include the selected profile %s", tc.profile)
				}
				before, _, err := pipelineAuthorityStamp(q, run, reviewIndex, "", "", "")
				if err != nil {
					return err
				}
				id, err := startAgentStep(q, run, run.def(reviewIndex), run.row(reviewIndex), "Review the invented candidate", nil)
				if err != nil {
					return err
				}
				run.Steps[reviewIndex].ExecutionID = id
				after, _, err := pipelineAuthorityStamp(q, run, reviewIndex, "", "", "")
				if err != nil {
					return err
				}
				if before != after {
					t.Fatal("reviewer authority changed between reservation and enqueue")
				}
				execution, err := executionGetAs[dispatchExecution](q, id)
				if err != nil {
					return err
				}
				session, err := sessionByID(q, execution.SessionID)
				if err != nil {
					return err
				}
				profile, _ := session.profile()
				if profile.ID != tc.profile || session.Role != "reviewer" || session.Access != "read" || session.Branch == nil || *session.Branch || session.ReviewPending {
					t.Fatalf("queued reviewer = %s, role = %s, access = %s, branch = %v, auto = %v", profile.ID, session.Role, session.Access, session.Branch, session.ReviewPending)
				}
				n, err := q.db().ReviewResultAdd(q.ctx(), db.ReviewResultAddParams{ExecutionID: id, Status: "completed"})
				if err != nil || n != 1 {
					t.Fatalf("ordinary reviewer terminal result was not admitted: count=%d err=%v", n, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Both the pinned legacy step and the role-based replacement retain Fleet's Auto placement.
func TestFleetReviewPipelineRole(t *testing.T) {
	run := &runRecord{FleetReview: true, ProjectID: new(fleetReviewProject)}
	for _, step := range []pipelineDefStep{
		{ID: "review", Kind: "agent", Profile: claudeReviewProfile, Output: jsonBytes(pipelineReviewReply)},
		{ID: "review", Kind: "agent", Role: "reviewer", Profile: codexReviewProfile, Output: jsonBytes(pipelineReviewReply)},
	} {
		if pipelineReviewerChoice(run, &step) != reviewAuto {
			t.Fatalf("Fleet review step with fallback %s lost Auto placement", step.Profile)
		}
	}
}

func TestReviewStartBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body doc
		want bool
	}{
		{"reviewer auto", doc{"reviewer": "auto"}, true},
		{"reviewer claude", doc{"reviewer": "claude"}, true},
		{"reviewer codex", doc{"reviewer": "codex"}, true},
		{"role reviewer", doc{"role": "reviewer"}, true},
		{"preset review", doc{"preset": "review"}, true},
		{"profileId claude-reviewer", doc{"profileId": claudeReviewProfile}, true},
		{"profileId codex-reviewer", doc{"profileId": codexReviewProfile}, true},
		{"role coder", doc{"role": "coder"}, false},
		{"preset implement", doc{"preset": "implement"}, false},
		{"profileId claude-coder", doc{"profileId": "claude-coder"}, false},
		{"empty", doc{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewStartBody(jsonBytes(tc.body)); got != tc.want {
				t.Fatalf("reviewStartBody(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}

func TestReviewStartQuotaPreReadRechecksUnderLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	const projectID = "review-quota-preread"
	const host = "review-preread-host"

	var people contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
	}}, e.ownerHeaders(), &people)
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "review-preread-project", "id": projectID, "content": doc{
		"settings":     doc{"id": projectID, "name": "Review pre-read fixture", "roles": doc{"reviewer": codexReviewProfile}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review pre-read fixture."}},
	}}, e.ownerHeaders(), &project)

	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
		Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	binding := doc{"hostId": host, "binding": "review-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-account','review-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{binding}, "take": doc{"projects": []string{projectID}},
	}))
	readingExec := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		VALUES ($1,'agent_run','succeeded','review-account',$2,'{}')`, readingExec, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
		VALUES ($1,$2,false,'limit_reading',1,now(),$3)`, newID(), readingExec,
		jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))

	callerSession, callerExec := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by) VALUES ($1,$2,$3)`, callerSession, projectID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id,project_id,session_id,directed_by,data)
		VALUES ($1,'agent_run','running',$2,$3,$4,$5,'{}')`, callerExec, host, projectID, callerSession, testOwnerEmail)

	var updated contract.HostsUpdateReply
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 2}, e.ownerHeaders(), &updated)

	ownerReq := Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true, Roles: []string{"operator", "architect"}}}
	snap := e.app.readReviewQuota(&ownerReq, "session_start")
	if snap == nil || len(snap.readings["review-account"]) == 0 {
		t.Fatalf("readReviewQuota returned %+v, want populated readings for review-account", snap)
	}

	// Verify loadDispatchContextWithQuota reuses the supplied snapshot instead of re-reading quota from DB.
	sentinel := &reviewQuotaSnapshot{
		aliases:       map[string]string{"sentinel-alias": "sentinel-target"},
		members:       map[string]string{"sentinel-member": "sentinel-target"},
		readings:      map[string][]Reading{"sentinel-target": {{Period: "weekly"}}},
		localReadings: map[string][]Reading{},
	}
	if err := e.ownerStore.Read(e.ctx, &ownerReq, func(q *Request) error {
		k, err := loadDispatchContextWithQuota(q, q.ctx(), sentinel)
		if err != nil {
			return err
		}
		if k.quotaAliases["sentinel-alias"] != "sentinel-target" || len(k.readings["sentinel-target"]) != 1 {
			t.Fatalf("loadDispatchContextWithQuota did not reuse supplied quota snapshot: aliases=%v readings=%v", k.quotaAliases, k.readings)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	branch := false
	reviewSession := agentSession{
		ProjectID: projectID, DirectedBy: testOwnerEmail, Role: "reviewer",
		HostID: host, Access: "read", Branch: &branch, ReviewChoice: reviewAuto,
	}

	// Slot-cycle race (F1): pre-read saw 2 slots (1 free), then hosts_update commits maxConcurrent=1 before GLOBAL.
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, e.ownerHeaders(), &updated)
	writeReq := ownerReq
	writeReq.reviewQuota = snap
	err := e.ownerStore.Write(e.ctx, &writeReq, []string{GLOBAL}, func(q *Request) error {
		return preflightReviewSession(q, &reviewSession, nil, callerExec)
	})
	var he *HTTPError
	if !asHTTP(err, &he) || he.Code != 409 || !strings.Contains(he.Msg, "Omit hostId") {
		t.Fatalf("slot-cycle recheck under lock = %v, want 409 with Omit hostId", err)
	}

	// Sibling race: pre-read saw an eligible host, then hosts_update disallows its harness before GLOBAL.
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 2}, e.ownerHeaders(), &updated)
	snap = e.app.readReviewQuota(&ownerReq, "session_start")
	e.opInto(t, "hosts_update", doc{"id": host, "harnesses": doc{"codex": doc{"allowed": false}}}, e.ownerHeaders(), &updated)
	writeReq = ownerReq
	writeReq.reviewQuota = snap
	err = e.ownerStore.Write(e.ctx, &writeReq, []string{GLOBAL}, func(q *Request) error {
		return preflightReviewSession(q, &reviewSession, nil, callerExec)
	})
	if !asHTTP(err, &he) || he.Code != 409 || !strings.Contains(he.Msg, "No compatible online host") {
		t.Fatalf("disallowed-harness recheck under lock = %v, want 409 with No compatible online host", err)
	}
}
