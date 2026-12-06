package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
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
			"subscriptions": []string{"codex-pds18-native", "codex-windows", "codex-owner-mac"}},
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
	clock := kitOf(e.app)
	systemNow := clock.now
	t.Cleanup(func() { clock.now = systemNow })
	now := systemNow().Truncate(time.Millisecond)
	clock.now = func() time.Time { return now }
	held := send(codingSession, "held-at-home")
	dispatch()
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1 AND host_id IS NULL`, held).Scan(&detail); err != nil ||
		!strings.Contains(detail, "concurrency limit") {
		t.Fatalf("continuation did not wait for its full home: %q, %v", detail, err)
	}
	var waiting contract.ExecutionStatusReply
	e.opInto(t, "execution_status", doc{"executionId": held}, h, &waiting)
	if deref(waiting.Reason) != detail {
		t.Fatalf("execution status reason=%q, want %q", deref(waiting.Reason), detail)
	}
	// A sustained B12 wait surfaces one dispatch Problem while the original turn still holds its home.
	stallCount := func(wantOpen, wantTotal, wantStarts int) {
		t.Helper()
		var open, total, starts int
		var action string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE state='open'), count(*), coalesce(max(text), ''),
		 (SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start')
		 FROM problem WHERE cause='execution:' || $1 || ':home-capacity'`, held).Scan(&open, &total, &action, &starts)
		if err != nil || open != wantOpen || total != wantTotal || starts != wantStarts {
			t.Errorf("capacity wait: open Problems=%d total=%d starts=%d, want %d/%d/%d (%v)", open, total, starts, wantOpen, wantTotal, wantStarts, err)
		}
		if wantOpen != 0 && !(strings.Contains(action, hosts[0]+" is at concurrency limit") && strings.Contains(action, "free capacity")) {
			t.Errorf("capacity Problem lacks host, reason or recovery action: %q", action)
		}
	}
	stallCount(0, 0, 0)
	now = now.Add(2*time.Hour - time.Millisecond)
	dispatch()
	stallCount(0, 0, 0)
	now = now.Add(time.Millisecond)
	dispatch()
	dispatch()
	stallCount(1, 1, 0)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, pinned)
	dispatch()
	dispatch()
	stallCount(0, 1, 1)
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
