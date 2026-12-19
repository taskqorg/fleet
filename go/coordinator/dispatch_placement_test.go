package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

// FLT-80: a dispatch pass spreads coding and review starts over equally preferred routes.
// It then holds a busy native home, treats a first harness switch as fresh, and returns to the prior harness's home.
func TestDispatchBalancesCodingAndReviewWithHarnessHomes(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	e.app.hostID = "pds18-native"
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "placement-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet",
			"roles": doc{"worker": "coding-worker", "reviewer": claudeReviewProfile}, "contextFiles": []string{"rules.md"},
			"subscriptions": []string{"codex-pds18-native", "codex-windows", "codex-owner-mac",
				"claude-pds18-native", "claude-windows", "claude-owner-mac"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented placement fixture."}},
	}}, h, &project)

	hosts := []string{"pds18-native", "windows", "owner-mac"}
	headers := map[string]map[string]string{}
	poll := func(host string, load float64) {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "claude"},
			Load: &contract.HostLoad{Cpus: ptr(int64(2)), Load1: &load},
		}, headers[host])
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
	}
	for _, host := range hosts {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		poll(host, 0)
		for _, item := range []struct{ harness, model string }{{"codex", "gpt-6.2-sol"}, {"claude", "sonnet"}} {
			name := item.harness + "-" + host
			binding := doc{"hostId": host, "binding": name + "-login", "readiness": "ready", "models": []string{item.model}}
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
			 VALUES ($1,$1,$2,$3,'all',$4)`, name, item.harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
			if item.harness == "claude" {
				id := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
				 VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, id, name, host)
				lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
				 VALUES ($1,$2,false,'limit_reading',1,now(),
				 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
				 'period','weekly','pct',10,'resetsAt',$3::bigint)))))`, newID(), id, nowMs()+time.Hour.Milliseconds())
			}
		}
	}
	start := func(request string, extra doc) (string, string) {
		t.Helper()
		body := doc{"projectId": fleetReviewProject, "requestId": request, "text": "Run the invented placement fixture."}
		for key, value := range extra {
			body[key] = value
		}
		var session contract.SessionStartReply
		e.opInto(t, "session_start", body, h, &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return session.SessionId, id
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	assertRoute := func(id, host, harness, native, cause string) (string, contract.StartPayload) {
		t.Helper()
		var winner, candidates json.RawMessage
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(winner,'null'), candidates FROM route_decision
		 WHERE execution_id=$1 ORDER BY at DESC, id DESC LIMIT 1`, id).Scan(&winner, &candidates); err != nil {
			t.Fatal(err)
		}
		got := agentView[struct {
			Host, Harness string
			Move          *placementMove
		}](winner)
		if got.Host != host || got.Harness != harness ||
			(cause == "" && got.Move != nil || cause != "" && (got.Move == nil || got.Move.Cause != cause)) {
			t.Fatalf("route %s = %s, want %s/%s with move cause %q; candidates %s", id, winner, host, harness, cause, candidates)
		}
		var commandID string
		var payload json.RawMessage
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,payload->'payload' FROM command
		 WHERE execution_id=$1 AND kind='start'`, id).Scan(&commandID, &payload); err != nil {
			t.Fatal(err)
		}
		command := agentView[contract.StartPayload](payload)
		if deref(command.NativeSessionId) != native || deref(command.Account) != harness+"-"+host+"-login" {
			t.Fatalf("command used native %q / binding %q, want %q / %s-%s-login", deref(command.NativeSessionId), deref(command.Account), native, harness, host)
		}
		return commandID, command
	}
	settle := func(host, run, command, native string) {
		t.Helper()
		for _, status := range []contract.ReceiptStatus{contract.ReceiptStatusStarted, contract.ReceiptStatusCompleted} {
			body := contract.Receipt{HostId: host, CommandId: command, ExecutionId: run, Status: status, NativeSessionId: &native}
			if code, reply := e.callJSON(t, "POST", "/api/hosts/receipts", body, headers[host]); code != 200 {
				t.Fatalf("receipt %s: %d %v", status, code, reply)
			}
		}
	}
	send := func(session, request string) string {
		t.Helper()
		var reply struct{ ExecutionID string }
		e.opInto(t, "message_send", doc{"sessionId": session, "requestId": request, "text": "Continue the invented fixture."}, h, &reply)
		return reply.ExecutionID
	}
	switchTo := func(session, profile string) {
		t.Helper()
		var reply contract.SessionTransitionReply
		e.opInto(t, "session_transition", doc{"sessionId": session, "profileId": profile}, h, &reply)
	}

	codingSession, coding := start("coding", doc{"profileId": "coding-worker"})
	_, second := start("second-coding", doc{"profileId": "coding-worker"})
	_, third := start("third-coding", doc{"profileId": "coding-worker"})
	dispatch()
	codingCommand, _ := assertRoute(coding, hosts[0], "codex", "", "")
	assertRoute(second, hosts[1], "codex", "", "")
	assertRoute(third, hosts[2], "codex", "", "")

	for _, host := range hosts {
		_, review := start("review-"+host, doc{"preset": "review"})
		dispatch()
		_, command := assertRoute(review, host, "claude", "", "")
		if !isTrue(command.ReadOnly) || command.Branch == nil || *command.Branch {
			t.Fatal("review must use a read-only, detached checkout")
		}
	}
	settle(hosts[0], coding, codingCommand, "codex-thread")

	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE state='preparing' AND host_id=$1`, hosts[1])
	_, pinned := start("host-pin", doc{"profileId": "coding-worker", "hostId": hosts[0]})
	dispatch()
	assertRoute(pinned, hosts[0], "codex", "", "")
	held := send(codingSession, "held-at-home")
	dispatch()
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1 AND host_id IS NULL`, held).Scan(&detail); err != nil ||
		!strings.Contains(detail, "concurrency limit") {
		t.Fatalf("continuation did not wait for its full home: %q, %v", detail, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, pinned)
	dispatch()
	id, _ := assertRoute(held, hosts[0], "codex", "codex-thread", "")
	settle(hosts[0], held, id, "codex-thread")

	// Only Windows is idle. The new Claude harness must ignore the Codex home even though both could run it.
	switchTo(codingSession, claudeReviewProfile)
	claude := send(codingSession, "new-harness")
	// A turn queued before the upgrade used the latest host regardless of harness.
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{dispatch}',
	 ((data->'dispatch')-'homes') || '{"last":"pds18-native","lastAccount":"codex-pds18-native"}'::jsonb)
	 WHERE id=$1`, claude)
	dispatch()
	id, _ = assertRoute(claude, hosts[1], "claude", "", "")
	settle(hosts[1], claude, id, "claude-thread")

	switchTo(codingSession, "codex-researcher")
	back := send(codingSession, "return-to-codex")
	dispatch()
	id, _ = assertRoute(back, hosts[0], "codex", "codex-thread", "")
	settle(hosts[0], back, id, "codex-thread")

	// With the old login refused, use a different host and start a fresh native thread with a recorded reason.
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='paused' WHERE id='codex-pds18-native'`)
	forced := send(codingSession, "forced-off-home")
	dispatch()
	assertRoute(forced, hosts[1], "codex", "", "subscription:codex-pds18-native:paused")
}

// FLT-80: the measured ratio only breaks an eligibility and preference tie.
// Skipped, spare, preferred and unknown-capacity routes cannot exchange positions across groups.
func TestDispatchLoadRespectsPlacementOrder(t *testing.T) {
	route := func(host string, running, slots int64, rank subscriptionRank) *candidate {
		return &candidate{Host: host, RunningAgents: &running, EffectiveSlots: &slots, subscriptionRank: rank}
	}
	preferred := route("preferred", 7, 8, subscriptionRank{tier: 0})
	loaded := route("loaded", 1, 2, subscriptionRank{tier: 1})
	unknown := &candidate{Host: "unknown", subscriptionRank: loaded.subscriptionRank}
	spare := route("spare", 0, 8, subscriptionRank{tier: 1, spare: true})
	larger := route("larger", 2, 8, loaded.subscriptionRank)
	tied := route("tied", 1, 4, loaded.subscriptionRank)
	overloaded := route("overloaded", 0, 8, loaded.subscriptionRank)
	overloaded.Skipped = "overloaded"
	laterReset := route("later-reset", 0, 8, subscriptionRank{tier: 1, resetAt: 100})
	routes := []*candidate{preferred, loaded, unknown, larger, tied, overloaded, laterReset, spare}
	rankHostLoad(routes)
	want := []*candidate{preferred, larger, unknown, tied, loaded, overloaded, laterReset, spare}
	for i := range want {
		if routes[i] != want[i] {
			t.Fatalf("route %d = %s, want %s", i, routes[i].Host, want[i].Host)
		}
	}
}

// T-FLT-419: a later managed subscription can put a fresh turn on the idle host.
func TestDispatchLoadPrefersIdleHostAcrossSubscriptions(t *testing.T) {
	rank := subscriptionRank{tier: 1}
	windows := &candidate{Host: "windows", Subscription: &candidateSubscription{ID: "fleet-codex-windows"},
		RunningAgents: ptr(int64(3)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	mac := &candidate{Host: "owner-mac", Subscription: &candidateSubscription{ID: "fleet-secondary"},
		RunningAgents: ptr(int64(0)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	overloaded := &candidate{Host: "pds18-native", Skipped: "overloaded",
		RunningAgents: ptr(int64(8)), EffectiveSlots: ptr(int64(8)), subscriptionRank: rank}
	limited := &candidate{Host: "owner-mac", Subscription: &candidateSubscription{ID: "fleet-primary"},
		Skipped: "rate limited", subscriptionRank: rank}
	routes := []*candidate{overloaded, windows, limited, mac}
	rankHostLoad(routes)
	if routes[0] != overloaded || routes[1] != mac || routes[2] != limited || routes[3] != windows {
		t.Fatal("the first eligible route should be the idle Mac on its available subscription")
	}
}

// FLT-80: a home survives transient pressure. An expired offline or update hold
// releases it with a forcing reason, and hard eligibility still applies to the alternate.
func TestDispatchContinuationHolds(t *testing.T) {
	const host = "owner-mac"
	const now = int64(10_000_000)
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}},
		persistedSeen: map[string]float64{host: float64(now - onlineMs - continuationHostWait)}}
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account")}
	for _, tc := range []struct {
		name, reason string
		waitSince    *int64
		seen         float64
		held         bool
	}{
		{name: "capacity", reason: "concurrency", held: true},
		{name: "overloaded", reason: "overloaded", held: true},
		{name: "recent outage", reason: "offline", seen: float64(now - onlineMs), held: true},
		{name: "expired outage", reason: "offline", seen: k.persistedSeen[host]},
		{name: "new update", reason: "updating", held: true},
		{name: "expired update", reason: "updating", waitSince: ptr(now - continuationHostWait)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k.persistedSeen[host] = tc.seen
			cause := "host:" + host + ":" + tc.reason
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: cause, Skipped: tc.reason}
			denied := &candidate{Host: "denied", Skipped: "missing grant"}
			alternate := &candidate{Host: "windows"}
			run := &dispatchExecution{CreatedAt: now, HomeUpdateWaitSince: tc.waitSince}
			got := (&App{}).placeContinuation([]*candidate{denied, alternate, home}, k, d, nil, run, now, false)
			if got[0] != home || got[0].HoldsHome != tc.held || denied.move != nil {
				t.Fatalf("unexpected home or denied route: %+v / %+v", got[0], denied)
			}
			if tc.held && alternate.move != nil || !tc.held && (alternate.move == nil || alternate.move.Cause != cause) {
				t.Fatalf("alternate move = %+v, want held=%v or cause=%s", alternate.move, tc.held, cause)
			}
		})
	}
}

// Production 2026-12-09: a home whose Antigravity sandbox write probe failed held its continuations with an
// eligible route on another host. A failed probe moves at once. Absence without a failed probe (restart,
// version change, invalidated proof) holds the home for continuationHostWait. A version gap still holds.
func TestDispatchContinuationSandboxWriteHome(t *testing.T) {
	const host = "windows"
	const now = int64(10_000_000)
	absent := antigravitySandboxWriteCause(host)
	const reason = host + " antigravity sandbox lacks write access to worktree and git directory"
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account"), Harness: "antigravity"}
	for _, tc := range []struct {
		name, cause, reason string
		refused, alone      bool
		waitSince           *int64
		held                bool
	}{
		{name: "failed probe", cause: absent, reason: reason, refused: true},
		{name: "failed probe without alternate", cause: absent, reason: reason, refused: true, alone: true},
		{name: "probe pending", cause: absent, reason: reason, held: true},
		{name: "probe pending within the hold", cause: absent, reason: reason, waitSince: ptr(now - continuationHostWait + 1), held: true},
		{name: "probe never completed", cause: absent, reason: reason, waitSince: ptr(now - continuationHostWait)},
		{name: "executor version gap", cause: "host:" + host + ":workspace-version",
			reason: host + " executor lacks workspace-key-v1; update required", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}, sandboxRefused: map[string]bool{host: tc.refused}}
			home := &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: tc.cause, Skipped: tc.reason}
			denied := &candidate{Host: "denied", Skipped: "missing grant"}
			alternate := &candidate{Host: "pds18-native", Subscription: &candidateSubscription{ID: "fleet-antigravity-pds"}}
			if tc.alone {
				alternate.Skipped = "concurrency"
			}
			run := &dispatchExecution{CreatedAt: now, HomeProbeWaitSince: tc.waitSince}
			routes := (&App{}).placeContinuation([]*candidate{denied, home, alternate}, k, d, nil, run, now, false)
			best, wait, held := dispatchChoice(routes)
			switch move := alternate.move; {
			case tc.held:
				if best != nil || wait != home || held != home || !home.HoldsHome || move != nil {
					t.Fatalf("dispatch didn't hold the home: best=%+v wait=%+v held=%+v move=%+v", best, wait, held, move)
				}
			case tc.alone:
				// Nothing can take the run: it waits with the home's refusal as its reason, and no route is marked moved.
				if best != nil || wait != home || wait.Cause != absent || wait.Skipped != reason || held != nil || move != nil || denied.move != nil {
					t.Fatalf("dispatch didn't wait on the refused home: best=%+v wait=%+v held=%+v move=%+v", best, wait, held, move)
				}
			default:
				if best != alternate || held != nil || home.HoldsHome || denied.move != nil || move == nil ||
					move.Host != host || deref(move.Account) != "home-account" || move.Cause != tc.cause || move.Reason != tc.reason ||
					!strings.Contains(move.Note, "unpushed work may remain on "+host+" in the session worktree") {
					t.Fatalf("alternate didn't take the run with the capability move: best=%+v held=%+v move=%+v", best, held, move)
				}
			}
		})
	}
}

// The hold of a home with no completed probe is timed per execution: later passes keep its start, a failed probe
// ends the hold, a new hold starts a new time, and the start clears it. A failed probe then moves the continuation
// and the route decision says what stays on the home.
func TestDispatchSandboxWriteHomeHoldBookkeeping(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const home, other, project = "sandbox-home", "sandbox-other", "sandbox-hold"
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings":     doc{"id": project, "name": "Sandbox hold fixture", "roles": doc{"worker": "coding-worker"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented placement fixture."}},
	}}, h, &created)
	write := string(contract.CapabilityAntigravitySandboxWriteV1)
	headers := map[string]map[string]string{}
	checked := int64(0)
	poll := func(host string, probe *contract.AntigravitySandboxProbe, caps ...string) {
		t.Helper()
		if probe != nil {
			checked++
			ts := checked
			probe.CheckedAt = &ts
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
			Capabilities: append([]string{string(contract.CapabilityStartAccessV1)}, caps...), AntigravitySandboxProbe: probe,
		}, headers[host])
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
	}
	bindings := []doc{}
	for _, host := range []string{home, other} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		bindings = append(bindings, doc{"hostId": host, "binding": host + "-login", "readiness": "ready", "models": []string{"gemini-4-hydrogen-low"}})
	}
	poll(home, &contract.AntigravitySandboxProbe{Ok: ptr(true)}, write)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('sandbox-account','sandbox-account','antigravity',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": bindings}))
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id string) (host string, since int64) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce((data->>'homeProbeWaitSince')::bigint,0)
		 FROM execution WHERE id=$1`, id).Scan(&host, &since); err != nil {
			t.Fatal(err)
		}
		return host, since
	}
	var preference contract.BalanceSetReply
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "harness", "id": "antigravity"}, "field": "preference",
		"value": "prefer", "until": nowMs() + time.Hour.Milliseconds(), "reason": "Invented routing fixture"}, h, &preference)
	var task contract.TaskCreateReply
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Docs only: Update fixture", "held": false}, h, &task)
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"taskId": task.Id, "projectId": project, "profileId": "coding-worker",
		"requestId": "sandbox-first", "text": "Run the invented routine fixture."}, h, &session)
	first, _ := jsonText(session.ExecutionId)
	dispatch()
	if host, _ := state(first); host != home {
		t.Fatalf("first run placed on %q, want %s", host, home)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', started_at=now(), ended_at=now() WHERE id=$1`, first)
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || '{"nativeSessionId":"invented-native"}'::jsonb WHERE id=$1`, session.SessionId)
	send := func(request string) string {
		t.Helper()
		var next struct {
			ExecutionID string `json:"executionId"`
		}
		e.opInto(t, "message_send", doc{"sessionId": session.SessionId, "requestId": request, "text": "Continue the invented fixture."}, h, &next)
		return next.ExecutionID
	}

	// A restarted home has no proof yet. The other host is ready, and the continuation still waits for its home.
	poll(home, nil)
	poll(other, &contract.AntigravitySandboxProbe{Ok: ptr(true)}, write)
	held := send("sandbox-held")
	dispatch()
	host, since := state(held)
	if host != "" || since == 0 {
		t.Fatalf("pending probe: host %q, hold start %d; want a held home with a start", host, since)
	}
	dispatch()
	if host, second := state(held); host != "" || second != since {
		t.Fatalf("second pass: host %q, hold start %d; want the first start %d kept", host, second, since)
	}
	// A failed probe is a refusal, not a timed wait: the wait text is the same and the hold start goes.
	poll(other, nil)
	poll(home, &contract.AntigravitySandboxProbe{Ok: ptr(false), Detail: ptr("Read-only file system")})
	dispatch()
	if host, since = state(held); host != "" || since != 0 {
		t.Fatalf("failed probe without alternate: host %q, hold start %d; want a wait with no hold start", host, since)
	}
	// The proof is dropped again (new CLI version): a new hold with a new start, which the start then clears.
	poll(home, nil)
	dispatch()
	if host, since = state(held); host != "" || since == 0 {
		t.Fatalf("new hold: host %q, hold start %d; want a new start", host, since)
	}
	poll(home, &contract.AntigravitySandboxProbe{Ok: ptr(true)}, write)
	dispatch()
	if host, since = state(held); host != home || since != 0 {
		t.Fatalf("passed probe: host %q, hold start %d; want a start on %s with the hold cleared", host, since, home)
	}

	// A failed probe with a ready route elsewhere moves the next turn and records what stays on the home.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', started_at=now(), ended_at=now() WHERE id=$1`, held)
	poll(home, &contract.AntigravitySandboxProbe{Ok: ptr(false), Detail: ptr("Read-only file system")})
	poll(other, &contract.AntigravitySandboxProbe{Ok: ptr(true)}, write)
	moved := send("sandbox-moved")
	dispatch()
	var winner json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(winner,'null') FROM route_decision
	 WHERE execution_id=$1 ORDER BY at DESC, id DESC LIMIT 1`, moved).Scan(&winner); err != nil {
		t.Fatal(err)
	}
	got := agentView[struct {
		Host string
		Move *placementMove
	}](winner)
	if got.Host != other || got.Move == nil || got.Move.Host != home || got.Move.Cause != antigravitySandboxWriteCause(home) ||
		!strings.Contains(got.Move.Note, "may remain on "+home+" in the session worktree") {
		t.Fatalf("moved route = %s", winner)
	}
	var handoff string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT payload->>'text' FROM handoff WHERE session_id=$1 AND payload->>'strategy'='host_move'
	 ORDER BY seq DESC LIMIT 1`, session.SessionId).Scan(&handoff); err != nil || !strings.Contains(handoff, "Uncommitted or unpushed work") {
		t.Fatalf("host_move handoff = %q, %v", handoff, err)
	}
}

// A budget stop is reported as the wait reason ahead of the held home. The timed wait must still be seen, or its
// start is cleared on every pass and the hold never ends.
func TestDispatchSandboxWriteHomeHoldBesideBudgetStop(t *testing.T) {
	const host = "windows"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
	d := dispatchSpec{Last: ptr(host), LastAccount: ptr("home-account"), Harness: "antigravity"}
	routes := func() (home, stopped *candidate, cs []*candidate) {
		home = &candidate{Host: host, Subscription: &candidateSubscription{ID: "home-account"}, Cause: antigravitySandboxWriteCause(host), Skipped: "no proof"}
		stopped = &candidate{Host: "pds18-native", Skipped: "budget reached", Cause: "budget:b1:reached", Stop: true}
		return home, stopped, []*candidate{stopped, home}
	}
	home, stopped, cs := routes()
	cs = (&App{}).placeContinuation(cs, k, d, nil, &dispatchExecution{}, 0, false)
	if best, wait, held := dispatchChoice(cs); best != nil || wait != stopped || held != home || !probeWaits(cs) {
		t.Fatalf("budget stop beside a pending probe: best=%+v wait=%+v held=%+v timed=%v", best, wait, held, probeWaits(cs))
	}
	// A failed probe is not a timed wait.
	k.sandboxRefused = map[string]bool{host: true}
	_, _, cs = routes()
	if cs = (&App{}).placeContinuation(cs, k, d, nil, &dispatchExecution{}, 0, false); probeWaits(cs) {
		t.Fatal("a failed probe must not keep the hold start")
	}
}

func TestDispatchPausedHomeRoute(t *testing.T) {
	const host = "owner-mac"
	const cause = "host:" + host + ":paused"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host, Intake: ptr("paused")}}}
	d := dispatchSpec{Last: ptr(host)}
	for _, tc := range []struct {
		name string
		move bool
	}{
		{name: "safe alternate", move: true},
		{name: "protected home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := &candidate{Host: host, Cause: cause, Skipped: host + " is Paused"}
			alternate := &candidate{Host: "windows"}
			routes := (&App{}).placeContinuation([]*candidate{alternate, home}, k, d, nil, &dispatchExecution{}, 0, tc.move)
			best, wait, held := dispatchChoice(routes)
			if tc.move {
				if best != alternate || alternate.move == nil || alternate.move.Cause != cause {
					t.Fatalf("alternate didn't receive the paused-home move: %+v", alternate.move)
				}
			} else if best != nil || wait != home || held != home {
				t.Fatalf("dispatch didn't wait for the paused home: best=%+v wait=%+v held=%+v", best, wait, held)
			}
			if route := string(jsonBytes(home)); strings.Contains(route, "\"holdsHome\"") || !strings.Contains(route, home.Skipped) {
				t.Fatalf("unexpected paused home route: %s", route)
			}
		})
	}
}

func TestAntigravitySandboxWriteCapabilityCheck(t *testing.T) {
	if !antigravityNeedsSandboxWrite(json.RawMessage(`{"settings":{"mode":"accept-edits","sandbox":true}}`)) {
		t.Fatal("expected accept-edits + sandbox=true to require AntigravitySandboxWrite")
	}
	if antigravityNeedsSandboxWrite(json.RawMessage(`{"settings":{"mode":"plan","sandbox":true}}`)) {
		t.Fatal("plan mode must not require AntigravitySandboxWrite")
	}
	if !contract.HasCapability([]string{string(contract.CapabilityAntigravitySandboxWriteV1)}, string(contract.CapabilityAntigravitySandboxWriteV1)) {
		t.Fatal("expected CapabilityAntigravitySandboxWriteV1 to match")
	}
	mc, missing := contract.MissingCapability([]string{string(contract.CapabilityStartAccessV1)}, contract.StartNeeds{AntigravitySandboxWrite: true})
	if !missing || mc != contract.CapabilityAntigravitySandboxWriteV1 {
		t.Fatalf("MissingCapability = (%q, %v), want (%q, true)", mc, missing, contract.CapabilityAntigravitySandboxWriteV1)
	}
	_, missing = contract.MissingCapability([]string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityAntigravitySandboxWriteV1)}, contract.StartNeeds{AntigravitySandboxWrite: true})
	if missing {
		t.Fatal("host with CapabilityAntigravitySandboxWriteV1 should not be missing capability")
	}
}

// T-FLT-1115: a hard refusal at the native home must not mask an eligible alternate.
func TestDispatchHardHomeRefusal(t *testing.T) {
	const homeID = "owner-mac"
	k := &dispatchContext{hosts: map[string]dispatchHost{homeID: {ID: homeID}}}
	for _, tc := range []struct {
		code  RefusalCode
		cause string
	}{
		{RefusalHostPathMissing, "path-missing"},
		{RefusalHostTool, "tool:example"},
		{RefusalHostCapabilityVersion, "attachments-version"},
		{RefusalHostStartAccess, "start-access"},
		{RefusalHostWorktreeReadOnly, "worktree-readonly"},
	} {
		t.Run(string(tc.code), func(t *testing.T) {
			home := &candidate{Host: homeID}
			skipCandidate(home, tc.code, "host:"+homeID+":"+tc.cause, "home cannot run this work")
			alternate := &candidate{Host: "linux-worker"}
			d := dispatchSpec{Last: ptr(homeID), Branch: ptr(true)}
			routes := (&App{}).placeContinuation([]*candidate{alternate, home}, k, d, nil, &dispatchExecution{TaskID: ptr("fixture-task")}, 0, false)
			best, wait, held := dispatchChoice(routes)
			if best != alternate || wait != nil || held != nil || best.move == nil || best.move.Cause != home.Cause || best.move.Note == "" {
				t.Fatalf("hard refusal did not move the continuation: best=%+v wait=%+v held=%+v", best, wait, held)
			}
		})
	}
}

// T-FLT-1115: the persisted wait and start command must reflect the fallback,
// even for an older queued resume with its native home stored as the dispatch host.
func TestDispatchHardHomeWaitAndHandoff(t *testing.T) {
	e := retryFixture(t)
	const session, run = "resume-fixture", "resume-run"
	lifecycleSQL(t, e, `
	 INSERT INTO task(id,project_id,title,state,directed_by)
	 VALUES ('resume-task','desiign','Continue the invented fixture','in_progress',$1);
	 INSERT INTO session(id,project_id,task_id,directed_by,payload)
	 VALUES ('resume-fixture','desiign','resume-task',$1,
	  '{"role":"investigator","branch":true,"agentConfig":{"harness":"claude"},"nativeSessionId":"old-thread"}');
	 INSERT INTO execution(id,kind,state,project_id,task_id,session_id,directed_by,host_id,account_id,harness,started_at,data)
	 VALUES ('prior-turn','agent_run','succeeded','desiign','resume-task','resume-fixture',$1,'retry-a','acct-retry-a','claude',now(),
	  '{"effectiveAccount":{"accountId":"acct-retry-a","binding":"test-login"}}');
	 INSERT INTO message(id,session_id,execution_id,text)
	 VALUES ('prior-request','resume-fixture','prior-turn','Retained request from the first host');
	 INSERT INTO execution(id,kind,state,project_id,task_id,session_id,directed_by,model,data)
	 VALUES ('resume-run','agent_run','preparing','desiign','resume-task','resume-fixture',$1,'sonnet[1m]',
	  '{"dispatch":{"harness":"claude","host":"retry-a","projectId":"desiign","branch":true,"last":"retry-a","lastAccount":"acct-retry-a","lastBinding":"test-login","input":"Continue at /home/fixture/repo"}}');
	 UPDATE host_observation SET payload=payload || '{"platform":"darwin","hostPaths":[]}' WHERE id='retry-a';
	 UPDATE host_observation SET payload=payload || '{"platform":"linux","hostPaths":["/home/fixture/repo"]}' WHERE id='retry-b';
	 UPDATE session SET host_id='retry-a' WHERE id='resume-fixture';`, pgx.QueryExecModeSimpleProtocol, testOwnerEmail)
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	dispatch()
	var assigned *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id FROM execution WHERE id=$1`, run).Scan(&assigned); err != nil || assigned != nil {
		t.Fatalf("explicitly pinned session moved: host=%v err=%v", assigned, err)
	}
	lifecycleSQL(t, e, `UPDATE session SET host_id=NULL WHERE id='resume-fixture';
	 UPDATE host SET intake='paused' WHERE host_id='retry-b';`)
	dispatch()
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'waitDetail' FROM execution WHERE id=$1 AND host_id IS NULL`, run).Scan(&detail); err != nil ||
		!strings.Contains(detail, "retry-a: The task names /home/fixture/repo") || !strings.Contains(detail, "retry-b:") {
		t.Fatalf("wait detail = %q, %v; expected path refusal and paused alternate", detail, err)
	}
	lifecycleSQL(t, e, `UPDATE host SET intake='all' WHERE host_id='retry-b'`)
	dispatch()
	var cmdHost, cmdSession string
	var raw json.RawMessage
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id,session_id,payload->'payload' FROM command WHERE execution_id=$1 AND kind='start'`, run).
		Scan(&cmdHost, &cmdSession, &raw)
	if err != nil {
		t.Fatal(err)
	}
	payload := agentView[contract.StartPayload](raw)
	if cmdHost != "retry-b" || cmdSession != session || payload.NativeSessionId != nil ||
		!strings.Contains(deref(payload.Text), "Retained request from the first host") || !strings.Contains(deref(payload.Text), "Continue at /home/fixture/repo") ||
		contract.SessionBranch(contract.ProjectContext{}, cmdSession) != "fleet/"+session || (payload.Branch != nil && !*payload.Branch) {
		t.Fatalf("alternate lost the managed branch or handoff: host=%s session=%s native=%v text=%q", cmdHost, cmdSession, payload.NativeSessionId, deref(payload.Text))
	}
}

// T-FLT-1124: a session that names a site target is placed only on a host that has the browser and a profile the
// project grants it. With no such placement the run does not start and its wait names the missing capability.
func TestDispatchSiteTargetSessionNeedsBrowserHostAndProfile(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	e.app.hostID = "pds18-native"
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "browser-placement-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet",
			"roles":           doc{"worker": "coding-worker", "reviewer": claudeReviewProfile},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{func() doc { d := siteTestTarget(); d["id"] = "dev-next"; return d }()}},
			"execution":       doc{"tools": []string{"node", "browser"}, "profiles": []string{claudeReviewProfile}, "forge": false},
			"contextFiles":    []string{"rules.md"}, "subscriptions": []string{"codex-pds18-native", "codex-windows", "claude-pds18-native", "claude-windows"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented placement fixture."}},
	}}, h, &project)
	headers := map[string]map[string]string{}
	for host, browser := range map[string]bool{"pds18-native": false, "windows": true} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		caps := []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "claude"}
		if browser {
			caps = append(caps, contract.ToolCapability("node"), contract.ToolCapability("browser"), string(contract.CapabilityAgentSiteAccessV1))
		}
		if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
			Capabilities: caps, Load: &contract.HostLoad{Cpus: ptr(int64(2)), Load1: ptr(0.0)}}, headers[host]); code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
		for _, harness := range []string{"codex", "claude"} {
			name := harness + "-" + host
			model := map[string]string{"codex": "gpt-6.2-sol", "claude": "sonnet"}[harness]
			binding := doc{"hostId": host, "binding": name + "-login", "readiness": "ready", "models": []string{model}}
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ($1,$1,$2,$3,'all',$4)`,
				name, harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
			if harness == "claude" {
				id := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, id, name, host)
				lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
				 VALUES ($1,$2,false,'limit_reading',1,now(),
				 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
				 'period','weekly','pct',10,'resetsAt',$3::bigint)))))`, newID(), id, nowMs()+time.Hour.Milliseconds())
			}
		}
	}
	start := func(request, profile string) string {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "requestId": request, "profileId": profile,
			"text": "Run the invented browser fixture."}, h, &session)
		lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"siteTargetId":"dev-admin"}' WHERE id=$1`, session.SessionId)
		id, _ := jsonText(session.ExecutionId)
		return id
	}
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	denied := start("browser-codex", "coding-worker")
	granted := start("browser-claude", claudeReviewProfile)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'`, denied).Scan(&commands); err != nil || commands != 0 {
		t.Fatalf("codex run was started although the profile has no browser: %d (%v)", commands, err)
	}
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, denied).Scan(&detail); err != nil ||
		!strings.Contains(detail, "browser") {
		t.Fatalf("wait does not name the missing browser: %q (%v)", detail, err)
	}
	// T-FLT-1130: a task run needs the browser when its live check names a declared site target or it declares the
	// capability, though its session names no siteTargetId. A task with neither places on any host.
	for _, tc := range []struct {
		name         string
		requirements doc
		needsBrowser bool
	}{
		{"liveCheck-derived", doc{"liveCheck": "Verify the result on dev-next with project-browser."}, true},
		{"explicit-only", doc{"requiredCapabilities": []string{"browser"}}, true},
		{"neither", doc{"liveCheck": "Verify the result in the release notes."}, false},
	} {
		requirements := doc{"visualImpact": "nonvisual"}
		for k, v := range tc.requirements {
			requirements[k] = v
		}
		var task contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"requestId": "browser-task-" + tc.name, "projectId": fleetReviewProject, "title": "Verify " + tc.name,
			"expectedOutcome": "Verify it.", "completionRequirements": requirements}, h, &task)
		startTask := func(request, profile string) string {
			t.Helper()
			var session contract.SessionStartReply
			e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "requestId": request + tc.name, "profileId": profile,
				"taskId": task.Id, "text": "Run the invented browser task."}, h, &session)
			id, _ := jsonText(session.ExecutionId)
			return id
		}
		// Earlier cases' runs no longer hold their host, and their Problems are closed.
		lifecycleSQL(t, e, `DELETE FROM problem`)
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE kind='agent_run' AND state IN ('preparing','running')`)
		taskCodex := startTask("task-codex-", "coding-worker")
		taskClaude := startTask("task-claude-", claudeReviewProfile)
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		started := func(run string) (host string) {
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id FROM command WHERE execution_id=$1 AND kind='start'`, run).Scan(&host)
			return host
		}
		if !tc.needsBrowser {
			if started(taskCodex) == "" {
				t.Errorf("%s: a task without a browser need was held back", tc.name)
			}
			continue
		}
		if got := started(taskCodex); got != "" {
			t.Errorf("%s: task run started on %q although its profile has no browser", tc.name, got)
		}
		if got := started(taskClaude); got != "windows" {
			var why string
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, taskClaude).Scan(&why)
			t.Errorf("%s: task run on %q, want the granted host windows (wait %q)", tc.name, got, why)
		}
		var wait string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, taskCodex).Scan(&wait); err != nil ||
			!strings.Contains(wait, "browser") {
			t.Errorf("%s: wait does not name the missing browser: %q (%v)", tc.name, wait, err)
		}
		// pds18-native lacks node as well as the browser: the granted profile's refusal there names the browser.
		var candidates string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT candidates::text FROM route_decision WHERE execution_id=$1 ORDER BY at DESC LIMIT 1),'')`, taskClaude).Scan(&candidates); err != nil ||
			!strings.Contains(candidates, "browser on pds18-native") || strings.Contains(candidates, "node on pds18-native") {
			t.Errorf("%s: pds18-native refusal for the granted profile does not name the browser first: %s (%v)", tc.name, candidates, err)
		}
		// The wait raises a Problem scoped to this task (it may close again once the granted run is placed).
		var problems int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND data->>'taskId'=$2 AND data->>'missingCapability'='browser'`,
			taskBrowserWaitCause(task.Id), task.Id).Scan(&problems); err != nil || problems == 0 {
			t.Errorf("%s: no Problem names the missing browser for task %s: %d (%v)", tc.name, task.Id, problems, err)
		}
	}
	var host string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id FROM command WHERE execution_id=$1 AND kind='start'`, granted).Scan(&host); err != nil || host != "windows" {
		var why, cands string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail',''), coalesce((SELECT candidates::text FROM route_decision WHERE execution_id=$1 ORDER BY at DESC LIMIT 1),'') FROM execution WHERE id=$1`, granted).Scan(&why, &cands)
		t.Fatalf("granted profile ran on %q, want the host with the browser (%v) wait=%q candidates=%s", host, err, why, cands)
	}
}

// T-FLT-1130: synthetic legacy briefs that ask for checks on a declared target
// need the browser even without a liveCheck, Landing line, requiredCapabilities,
// or session siteTargetId. A brief naming only ordinary words can still run on
// the native host. The waiting runs place when a compatible browser host appears.
func TestDispatchTaskBrowserNeedFromLegacyBrief(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	e.app.hostID = "pds18-native"
	const cs = contract.CyprusBrowserProject
	var revision int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT head FROM definition WHERE kind='project' AND id=$1`, cs).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	target := func(id, origin, scope, auth string) doc {
		d := doc{"id": id, "origin": origin, "roles": []string{"worker", "reviewer"}, "scope": scope, "authKind": auth,
			"probe": doc{"path": "/api/health", "method": "GET", "expectedStatus": 200}}
		if auth != "none" {
			d["expectedIdentity"], d["probe"].(doc)["identityField"] = "ok", "status"
		}
		return d
	}
	var project projectWriteResult
	e.opInto(t, "project_update", doc{"requestId": "legacy-browser-brief-project", "projectId": cs, "baseRevision": revision, "content": doc{
		"settings": doc{"id": cs, "name": "Browser test fixture",
			"roles": doc{"worker": "coding-worker", "reviewer": "codex-reviewer"},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{
				target("dev-next", "https://preview.browser-fixture.test", "operator", "cloudflare_access"),
				target("next", "https://browser-fixture.test", "verify_read_only", "none"),
				target("production", "https://browser-fixture.test", "verify_read_only", "none")}},
			"execution":    doc{"tools": []string{"node", "browser"}, "profiles": []string{"coding-worker", claudeReviewProfile}, "forge": false},
			"contextFiles": []string{"rules.md"}, "subscriptions": []string{"codex-pds18-native", "claude-pds18-native", "claude-owner-mac"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented replay fixture."}},
	}}, h, &project)
	headers := map[string]map[string]string{}
	pollSite := func(host string, browser, siteAccess bool, harnesses ...string) []contract.Command {
		t.Helper()
		caps := []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, contract.ToolCapability("node")}
		caps = append(caps, harnesses...)
		if browser {
			caps = append(caps, contract.ToolCapability("browser"))
		}
		if siteAccess {
			caps = append(caps, string(contract.CapabilityAgentSiteAccessV1))
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
			Capabilities: caps, Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)}}, headers[host])
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); code != 200 || err != nil {
			t.Fatalf("poll %s: HTTP %d, decode=%v", host, code, err)
		}
		return reply.Commands
	}
	online := func(host string, browser bool, harnesses ...string) {
		t.Helper()
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		pollSite(host, browser, browser, harnesses...)
		for _, harness := range harnesses {
			name := harness + "-" + host
			model := map[string]string{"codex": "gpt-6.2-sol", "claude": "sonnet"}[harness]
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ($1,$1,$2,$3,'all',$4)`,
				name, harness, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": name + "-login", "readiness": "ready", "models": []string{model}}}}))
		}
	}
	online("pds18-native", false, "codex", "claude")
	rows := []struct {
		code, expectedOutcome string
		requirements          json.RawMessage
	}{
		{"verify-brief", "Verify the sample import on dev-next before release.", json.RawMessage(`{"visualImpact":"nonvisual"}`)},
		{"browser-brief", "On https://preview.browser-fixture.test, sign in and inspect the sample panel.", json.RawMessage(`{}`)},
	}
	type replay struct{ code, task, session, run string }
	start := func(code, outcome string, requirements json.RawMessage, profile string) replay {
		t.Helper()
		var task contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"requestId": "replay-" + code, "projectId": cs, "title": code + " replay", "expectedOutcome": "Replay."}, h, &task)
		// Seed the legacy shape without an explicit browser field.
		lifecycleSQL(t, e, `UPDATE task SET expected_outcome=$2, completion_requirements=$3::jsonb WHERE id=$1`, task.Id, outcome, string(requirements))
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": cs, "requestId": "replay-run-" + code + profile, "profileId": profile, "taskId": task.Id,
			"text": "Run the task."}, h, &session)
		run, _ := jsonText(session.ExecutionId)
		var siteTarget string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(payload->>'siteTargetId','') FROM session WHERE id=$1`, session.SessionId).Scan(&siteTarget); err != nil || siteTarget != "" {
			t.Fatalf("%s: replay session names a site target %q (%v)", code, siteTarget, err)
		}
		return replay{code, task.Id, session.SessionId, run}
	}
	var browserTasks []replay
	for _, r := range rows {
		browserTasks = append(browserTasks, start(r.code, r.expectedOutcome, r.requirements, "coding-worker"))
	}
	// A cs task whose brief names no declared target (no dev-next, no browser-fixture.test host) needs no browser; it also uses
	// the words next and production, which are target ids but ordinary words.
	plain := start("plain", "Refactor the venue importer and add unit tests. The next step is production readiness of the parser.",
		json.RawMessage(`{"visualImpact":"nonvisual"}`), "coding-worker")
	started := func(run string) (host, harness string) {
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.host_id, coalesce(x.harness,'') FROM command c JOIN execution x ON x.id=c.execution_id
			WHERE c.execution_id=$1 AND c.kind='start'`, run).Scan(&host, &harness)
		return host, harness
	}
	taskProblems := func(task string) (open int) {
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1 AND data->>'taskId'=$2
			AND data->>'missingCapability'='browser' AND text LIKE '%browser%'`, taskBrowserWaitCause(task), task).Scan(&open)
		return open
	}
	for range 2 {
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	if host, _ := started(plain.run); host != "pds18-native" {
		var wait string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, plain.run).Scan(&wait)
		t.Fatalf("a cs task naming no target was not placed on pds18-native: %q (wait %q)", host, wait)
	}
	if got := taskProblems(plain.task); got != 0 {
		t.Fatalf("a cs task naming no target has a browser Problem: %d", got)
	}
	// No granted placement: the run never starts, its wait and the task's wait name the browser, and a Problem scoped
	// to this task is open.
	for _, r := range browserTasks {
		if host, harness := started(r.run); host != "" {
			t.Fatalf("%s: browser-needing task run started on %s/%s with no browser", r.code, host, harness)
		}
		var wait string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, r.run).Scan(&wait); err != nil ||
			!strings.HasPrefix(wait, "coding tool unavailable: browser on pds18-native") {
			t.Fatalf("%s: run wait does not name the missing browser first: %q (%v)", r.code, wait, err)
		}
		lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('createdAt',$2::bigint) WHERE id=$1`, r.run, nowMs()-time.Hour.Milliseconds())
		if got := taskProblems(r.task); got != 1 {
			t.Fatalf("%s: task-scoped browser Problems = %d, want 1", r.code, got)
		}
	}
	// The task's wait, as Work lists it once the dispatch wait has passed, names the browser.
	var stalls contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{cs}}, h, &stalls)
	for _, r := range browserTasks {
		taskWait := ""
		for _, s := range stalls.Stalls {
			if s.TaskId == r.task {
				taskWait = s.Reason
			}
		}
		if !strings.Contains(taskWait, "coding tool unavailable: browser") {
			t.Fatalf("%s: task wait does not name the browser: %q (%+v)", r.code, taskWait, stalls.Stalls)
		}
	}
	t.Run("corrected brief closes only its own Problem", func(t *testing.T) {
		r := start("corrected", "Verify the sample import on dev-next.", json.RawMessage(`{"visualImpact":"nonvisual"}`), "coding-worker")
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := taskProblems(r.task); got != 1 {
			t.Fatalf("legacy requirement did not open its Problem: %d", got)
		}
		e.opInto(t, "task_update", doc{"taskId": r.task, "expectedOutcome": "Update the documentation."}, h, new(contract.TaskDetail))
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		if host, _ := started(r.run); host != "pds18-native" || taskProblems(r.task) != 0 {
			t.Errorf("ordinary placement after correction: host=%q open Problems=%d", host, taskProblems(r.task))
		}
		for _, stillBlocked := range browserTasks {
			if taskProblems(stillBlocked.task) != 1 {
				t.Errorf("correction closed another task's genuine browser wait")
			}
		}
	})
	t.Run("optional browser is stripped for older clients", func(t *testing.T) {
		lifecycleSQL(t, e, `UPDATE execution SET data=data-'browserRequired' WHERE id=$1`, plain.run)
		for _, c := range pollSite("pds18-native", false, false, "codex", "claude") {
			if c.Start == nil || c.Start.ExecutionId != plain.run {
				continue
			}
			if c.Start.Payload == nil || slices.Contains(jsonStrings(recOf(c.Start.Payload.Project["execution"])["tools"]), "browser") {
				t.Fatal("legacy optional browser was not stripped")
			}
			return
		}
		t.Fatal("ordinary start did not pass the legacy browser fence")
	})
	// owner-mac with claude and the browser comes online; the runs go only there.
	online("owner-mac", true, "claude")
	for range 2 {
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range browserTasks {
		if host, harness := started(r.run); host != "owner-mac" || harness != "claude" {
			var cands string
			_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT candidates::text FROM route_decision WHERE execution_id=$1 ORDER BY at DESC LIMIT 1),'')`, r.run).Scan(&cands)
			t.Fatalf("%s: run placed on %q/%q, want owner-mac/claude; candidates %s", r.code, host, harness, cands)
		}
		if got := taskProblems(r.task); got != 0 {
			t.Fatalf("%s: task-scoped browser Problem still open after placement: %d", r.code, got)
		}
	}
	t.Run("first delivery still requires both browser capabilities", func(t *testing.T) {
		pending := make(map[string]string)
		for _, r := range browserTasks {
			var id string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='start'
				AND status='pending' AND handed_out IS FALSE`, r.run).Scan(&id)
			if err != nil {
				t.Fatal(err)
			}
			pending[r.run] = id
		}
		// The pending start may predate the coordinator-only placement flag.
		lifecycleSQL(t, e, `UPDATE execution SET data=data-'browserRequired' WHERE id=$1`, browserTasks[0].run)
		for _, caps := range [][2]bool{{true, false}, {false, true}} {
			for _, c := range pollSite("owner-mac", caps[0], caps[1], "claude") {
				if c.Start != nil && pending[c.Start.ExecutionId] != "" {
					t.Errorf("required browser start handed out with browser=%t, site-access=%t", caps[0], caps[1])
				}
			}
		}
		for run, id := range pending {
			var given bool
			var status string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT handed_out,status::text FROM command WHERE id=$1 AND execution_id=$2`, id, run).
				Scan(&given, &status); err != nil || given || status != "pending" {
				t.Errorf("blocked start changed durable state: handed=%t status=%q error=%v", given, status, err)
			}
		}
		var handed int
		for _, c := range pollSite("owner-mac", true, true, "claude") {
			if c.Start != nil && pending[c.Start.ExecutionId] == c.Start.Id {
				handed++
			}
		}
		if handed != len(pending) {
			t.Errorf("recovered host returned %d original commands, want %d", handed, len(pending))
		}
		for _, c := range pollSite("owner-mac", true, false, "claude") {
			if c.Start != nil && pending[c.Start.ExecutionId] != "" {
				t.Errorf("committed command replay stripped a now-required tool")
			}
		}
		pollSite("owner-mac", true, true, "claude")
	})
	// A profile outside execution.profiles gets no browser from the project, so even owner-mac refuses it.
	first := browserTasks[0]
	var other contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": cs, "requestId": "legacy-browser-brief-ungranted", "profileId": "claude-worker", "taskId": first.task,
		"text": "Run the verification again."}, h, &other)
	otherRun, _ := jsonText(other.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, first.run)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'`, otherRun).Scan(&commands); err != nil || commands != 0 {
		t.Fatalf("ungranted profile started: %d (%v)", commands, err)
	}
	var wait string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, otherRun).Scan(&wait); err != nil ||
		!strings.Contains(wait, "browser") || !strings.Contains(wait, "not granted the browser") {
		t.Fatalf("ungranted profile wait does not name the browser grant: %q (%v)", wait, err)
	}
}
