package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: fleet-people-access.md §6, a subscription at 100 % with no switchPct is skipped: it cannot run anyway.
// Risk: dispatch picks a full subscription and the run fails on the host
// (below 100 % with no switchPct it stays a candidate).
func TestFullSubscriptionWithoutSwitchPointIsSkipped(t *testing.T) {
	at := float64(nowMs() + 3600_000)
	reading := func(pct float64) []Reading {
		return []Reading{{Period: "5h", Pct: &pct, ResetsAt: &at, At: nowMs(), State: "known"}}
	}
	if got, _, _ := placementLimit(nil, reading(100), nowMs(), time.Minute); !strings.HasPrefix(got, "subscription full") {
		t.Fatalf("100 %% without switchPct: %q", got)
	}
	if got, _, _ := placementLimit(nil, reading(99), nowMs(), time.Minute); got != "" {
		t.Fatalf("99 %% without switchPct: %q", got)
	}
	if got, _, _ := placementLimit(ptr(80.0), reading(85), nowMs(), time.Minute); !strings.HasPrefix(got, "switch point 80") {
		t.Fatalf("switchPct 80: %q", got)
	}
	windows := append(reading(85), Reading{Period: "weekly", Pct: ptr(82.0), ResetsAt: ptr(at + 3600_000), At: nowMs() - 1000, State: "known"})
	if _, _, _, reset := placementLimitWithReset(ptr(80.0), windows, nowMs(), time.Minute); reset != int64(at+3600_000) {
		t.Errorf("a route blocked by two windows waits for the later reset: got %d, want %.0f", reset, at+3600_000)
	}
	blocked := []*candidate{
		{Harness: "codex", Host: "quota-host", Subscription: &candidateSubscription{ID: "limited"}, Skipped: "At switch point",
			Cause: "subscription:limited:limit", quotaResetAt: int64(at)},
		{Harness: "codex", Host: "standard-host", Skipped: "At concurrency limit", Cause: "host:standard-host:concurrency", quotaPassed: true},
	}
	if wait := observedDispatchQuotaWait(blocked[:1], blocked[0].Skipped, nowMs()); wait == nil {
		t.Error("a sole quota-blocked route should report the reset")
	}
	if wait := observedDispatchQuotaWait(blocked, blocked[0].Skipped, nowMs()); wait != nil {
		t.Errorf("an unmanaged route at capacity is a competing placement wait: %+v", wait)
	}
	blocked[1] = &candidate{Harness: "codex", Host: "offline-review-host", Reviewer: "codex",
		Skipped: "Offline before account admission", Cause: "host:offline-review-host:offline"}
	if wait := observedDispatchQuotaWait(blocked, blocked[0].Skipped, nowMs()); wait == nil {
		t.Error("a host refused before account admission cannot hide a known quota reset")
	}
}

// Requirement: a stale full reading triggers a native probe and the following dispatch pass can place the same run.
// T-FLT-683: several queued runs share one critical Problem at full quota and at the switch point.
// Risk: the queue is silent or noisy while blocked, or appears blocked after placement resumes.
func TestDispatchRefreshesFullSubscription(t *testing.T) {
	t.Setenv("FLEET_LIMIT_REFRESH_INTERVAL_MS", "60000")
	e := openTestCoordinator(t, false)
	const host, accountID, accountName, projectID = "windows", "quota-account", "Quota fixture account", "hello-world"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	e.registerHost(t, "offline")
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
	 VALUES ('windows',now(),$1) ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`,
		jsonBytes(doc{"load": hostLoadFromContract(testPlacementLoad(), nowMs())}))
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ($1,$2,'codex',$3,'all','{"switchPct":95,"bindings":[{"hostId":"offline","binding":"old-login","readiness":"ready"},
	 {"hostId":"windows","binding":"test-login","readiness":"ready"}]}')`, accountID, accountName, testOwnerEmail)
	// Preserve a quota-only route so the test exercises probes and stall reporting.
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "project", "id": projectID}, "field": "only",
		"value": contract.BalanceOnly{Hosts: []string{}, Subscriptions: []string{accountID}}}, e.ownerHeaders(), &contract.BalanceSetReply{})
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
	 VALUES ('full-run','agent_run','succeeded',$1,'windows','{}')`, accountID)
	blockedReset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
	 VALUES ('full-reading','full-run',false,'limit_reading',1,now()-interval '2 minutes',
	 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
	 'period','weekly','pct',100,'resetsAt',$1::bigint)))))`, blockedReset.UnixMilli())
	var runIDs []string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		offline, mode := "offline", "limits"
		// A manual probe was stranded before the first placement pass.
		if _, err := accountInspectionJob(q, offline, contract.AccountInspectPayload{AccountId: accountID, Harness: "codex",
			Binding: ptr("old-login"), NativeHostId: &offline, Mode: &mode}, ""); err != nil {
			return err
		}
		for i := range 5 {
			s := agentSession{ID: fmt.Sprintf("quota-session-%d", i), DirectedBy: testOwnerEmail, ProjectID: projectID, Account: accountID}
			if err := sessionPut(q, &s); err != nil {
				return err
			}
			run, err := agentEnqueue(q, &s, "quota replay", newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			runIDs = append(runIDs, run.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const quotaWaitMark = "fleet.dispatch.quota_wait_unchanged"
	dispatch := func(wantMarked []string) {
		t.Helper()
		ctx, root := obs.Start(e.ctx, "quota-test", obs.KindInternal)
		seen := make(map[string]bool)
		obs.SetSink(func(span *obs.Span) {
			if span.TraceID == root.TraceID && span.Name == "dispatch.execution" {
				id := span.Attrs["fleet.execution.id"]
				if span.Outcome != obs.OK || span.Attrs[quotaWaitMark] != "" && span.Attrs[quotaWaitMark] != "true" {
					t.Errorf("unexpected execution span: %s %s", span.Outcome, span.Attrs[quotaWaitMark])
				}
				seen[id] = span.Attrs[quotaWaitMark] == "true"
			}
		})
		defer obs.SetSink(nil)
		err := e.app.dispatchRun(ctx, "")
		root.End(err)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range runIDs {
			if marked, ok := seen[id]; !ok || marked != slices.Contains(wantMarked, id) {
				t.Errorf("execution span %s: present=%t quota wait marker=%t", id, ok, marked)
			}
		}
	}
	runHost := func(runID string) *string {
		t.Helper()
		var placed *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT host_id FROM execution WHERE id=$1`, runID).Scan(&placed); err != nil {
			t.Fatal(err)
		}
		return placed
	}
	dispatch(nil)
	dispatch(runIDs)
	// The paused execution is queued and traced like its siblings but exits before candidate selection.
	const pausedTask = "quota-trace-paused-task"
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,state,title) VALUES ($1,$2,'paused','Quota test pause')`, pausedTask, projectID)
	lifecycleSQL(t, e, `UPDATE execution SET task_id=$2 WHERE id=$1`, runIDs[0], pausedTask)
	dispatch(runIDs[1:])
	lifecycleSQL(t, e, `UPDATE execution SET task_id=NULL WHERE id=$1`, runIDs[0])
	dispatch(runIDs)

	rollback := errors.New("roll back quota test placement")
	ctx, span := obs.Start(e.ctx, "dispatch.execution", obs.KindInternal)
	err := e.app.store.writeOnce(ctx, nil, []string{DISPATCH}, func(q *Request) error {
		placement, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return err
		}
		if err := e.app.dispatchOne(q, runIDs[0], placement, "", &dispatchStalls{}); err != nil {
			return err
		}
		if span.Attrs[quotaWaitMark] != "" {
			t.Error("quota wait was marked before commit")
		}
		return rollback
	})
	span.End(err)
	if !errors.Is(err, rollback) || span.Attrs[quotaWaitMark] != "" {
		t.Fatalf("rolled back placement reported quota evidence: err=%v mark=%q", err, span.Attrs[quotaWaitMark])
	}
	for _, id := range runIDs {
		if runHost(id) != nil {
			t.Fatal("the subscription took work before a fresh reading")
		}
	}
	balance := func() string {
		t.Helper()
		var out contract.BalanceSummaryReply
		e.opInto(t, "balance_summary", doc{}, e.ownerHeaders(), &out)
		return out.Line.Now
	}
	if got, want := balance(), "Waiting for Codex quota, resets "+blockedReset.Format("Jan 2, 15:04 UTC"); got != want {
		t.Errorf("balance line while quota blocks placement = %q, want %q", got, want)
	}

	// During rollout an incomplete dispatch can leave the legacy row open.
	legacy := "subscription:" + accountID + ":limit"
	if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
		return problemRaise(q, "", Problem{Cause: legacy, Text: "Legacy dispatch stall"})
	}); err != nil {
		t.Fatal(err)
	}
	partial := *e.app.subscriptionStalls.Load()
	partial.skipped = true
	e.app.subscriptionStalls.Store(&partial)
	var subscriptionFinding *contract.Finding
	readProblems := func() []contract.ProblemRow {
		t.Helper()
		findings, err := digestStateRules(e.ctx, e.app, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		subscriptionFinding = nil
		for i := range findings {
			if findings[i].Cause == "problem:"+legacy {
				subscriptionFinding = &findings[i]
			}
		}
		var listed contract.ProblemsListReply
		e.opInto(t, "problems_list", doc{"state": "open"}, e.ownerHeaders(), &listed)
		var stalls []contract.ProblemRow
		for _, p := range listed.Problems {
			if strings.Contains(p.Cause, "subscription:"+accountID+":") {
				stalls = append(stalls, p)
			}
		}
		return stalls
	}
	stalls := readProblems()
	if len(stalls) != 1 || stalls[0].Cause != "problem:subscription:"+accountID+":limit" ||
		stalls[0].Severity != contract.ProblemSeverityCritical || !strings.Contains(stalls[0].Text, accountName) ||
		!strings.Contains(stalls[0].Text, "at least 5 runs") || !strings.Contains(stalls[0].Text, "since") ||
		!strings.Contains(stalls[0].Text, blockedReset.Format("2006-01-02 15:04:05 MST")) {
		t.Fatalf("want one critical subscription Problem with count, queue time and reset, got %+v", stalls)
	}
	var evidence subscriptionStallEvidence
	if err := json.Unmarshal(stalls[0].Data, &evidence); err != nil {
		t.Fatal(err)
	}
	if subscriptionFinding == nil || subscriptionFinding.Value != 5 || !isTrue(subscriptionFinding.ValueIsLowerBound) ||
		evidence.Value == nil || *evidence.Value != 5 || !isTrue(evidence.ValueIsLowerBound) {
		t.Fatalf("partial count should be marked as a lower bound in the finding and Problem data: %+v, %s", subscriptionFinding, stalls[0].Data)
	}
	problemID := stalls[0].Id
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(e.ctx)
	cancel()
	if err := e.app.dispatchPass(cancelled, true); err == nil {
		t.Fatal("cancelled dispatch should fail before placement")
	}
	stalls = readProblems()
	if len(stalls) != 1 || stalls[0].Id != problemID || stalls[0].QuestionId != nil ||
		!strings.Contains(stalls[0].Text, "Wait count and queue time unknown") ||
		!strings.Contains(stalls[0].Text, "Next reset unknown") {
		t.Fatalf("incomplete dispatch should preserve the Problem and mark stale evidence unknown: %+v", stalls)
	}
	switchReset := blockedReset.Add(time.Hour)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
	 VALUES ('switch-reading','full-run',false,'limit_reading',2,now(),
	 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
	 'period','weekly','pct',96,'resetsAt',$1::bigint)))))`, switchReset.UnixMilli())
	dispatch(nil)
	if got, want := balance(), "Waiting for Codex quota, resets "+switchReset.Format("Jan 2, 15:04 UTC"); got != want {
		t.Errorf("balance line after a new quota reading = %q, want %q", got, want)
	}

	stalls = readProblems()
	if len(stalls) != 1 || stalls[0].Id != problemID || stalls[0].QuestionId != nil ||
		!strings.Contains(stalls[0].Text, "5 runs") || strings.Contains(stalls[0].Text, "at least") ||
		!strings.Contains(stalls[0].Text, switchReset.Format("2006-01-02 15:04:05 MST")) {
		t.Fatalf("switch point should refresh the same Problem without a question: %+v", stalls)
	}
	var probeID string
	var probes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(min(id),''),count(*) FROM execution
	 WHERE account_id=$1 AND kind='host_job' AND data->>'trigger'='placement'`, accountID).Scan(&probeID, &probes); err != nil || probes != 1 {
		t.Fatalf("automatic probes = %d, want one: %v", probes, err)
	}
	reset := nowMs() + int64((7 * 24 * time.Hour).Milliseconds())
	reading := contract.LimitReading{Harness: "codex", Source: ptr(contract.LimitSourceProbe),
		SubscriptionId: ptr(accountID), HostId: ptr(host), Readings: []contract.LimitWindow{{Period: "weekly", Pct: ptr(3.0), ResetsAt: &reset}}}
	events := contract.HostEvents{HostId: host, ExecutionId: probeID, Events: []contract.HostEvent{{
		Id: probeID + "-1", Seq: 1, Type: string(contract.FleetEventTypeLimitReading), Timestamp: nowMs(), Data: json.RawMessage(jsonBytes(reading)),
	}}}
	if code, body := e.callJSON(t, "POST", "/api/hosts/events", events, headers); code != 200 {
		t.Fatalf("probe result HTTP %d: %v", code, body)
	}
	dispatch(nil)
	for _, id := range runIDs {
		if got := deref(runHost(id)); got != host {
			t.Fatalf("placement after the probe = %q, want %q", got, host)
		}
	}
	if got := balance(); strings.Contains(got, "quota") {
		t.Errorf("balance line after placement still reports a quota wait: %q", got)
	}

	if stalls := readProblems(); len(stalls) != 0 {
		t.Fatalf("subscription Problem stayed open after placement: %+v", stalls)
	}
}

// T-FLT-594: ordinary placement must distinguish a full model window from a full subscription.
func TestDispatchClaudeModelQuota(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, account = "claude-host", "claude-account"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
	 VALUES ($1,now(),jsonb_set('{"harnessVersions":[{"harness":"claude","expected":"2.1.321","observed":"2.1.321"}]}', '{load}', $2))
	 ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host,
		jsonBytes(hostLoadFromContract(testPlacementLoad(), nowMs())))
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ($1,$1,'claude',$2,'all',$3)`, account, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{
		"hostId": host, "binding": "test-login", "readiness": "ready",
	}}}))

	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return err
		}
		if !k.hosts[host].ClaudeBestUsesOpus {
			t.Fatal("the confirmed Claude Code version should map best to Opus")
		}
		now := nowMs()
		// An unchanged long poll keeps the host online without another database write.
		k.persistedSeen[host] = float64(now - 2*onlineMs)
		e.app.enterHostPoll(host)
		defer e.app.exitHostPoll(host)
		window := func(period string, pct float64) Reading {
			return Reading{Period: period, Pct: &pct, At: now, ResetsAt: ptr(float64(now + hourMs)), State: "known"}
		}
		refusal := window("weekly", 98)
		refusal.Status = ptr("rejected")
		expiredFable := window("weekly-fable", 100)
		expiredFable.ResetsAt, expiredFable.State = ptr(float64(now-1)), "unknown"
		for _, scenario := range []struct {
			name       string
			readings   []Reading
			models     []string
			wantSkip   string
			fableOnly  bool
			wantProbe  bool
			bestIsOpus bool
		}{
			{name: "Fable full", readings: []Reading{window("weekly-fable", 100), window("weekly", 98)}, wantSkip: "(weekly-fable)", fableOnly: true},
			{name: "shared weekly full", readings: []Reading{window("weekly", 100)}, wantSkip: "(weekly)"},
			{name: "shared five-hour full", readings: []Reading{window("5h", 100)}, wantSkip: "(5h)"},
			{name: "shared refusal", readings: []Reading{refusal}, wantSkip: "provider limit reached (weekly)"},
			{name: "Fable reset", readings: []Reading{expiredFable}, fableOnly: true, wantProbe: true},
			{name: "Opus full with provider-selected model", readings: []Reading{window("weekly-opus", 100)}, models: []string{"default"}, wantSkip: "(weekly-opus)"},
			{name: "Opus full with best alias", readings: []Reading{window("weekly-opus", 100)}, models: []string{"best"}, wantSkip: "(weekly-opus)"},
			{name: "Fable full with unknown best alias", readings: []Reading{window("weekly-fable", 100)}, models: []string{"best"}, wantSkip: "(weekly-fable)"},
			{name: "Fable full with best confirmed as Opus", readings: []Reading{window("weekly-fable", 100)}, models: []string{"best"}, bestIsOpus: true},
			{name: "Sonnet full with hybrid model", readings: []Reading{window("weekly-sonnet", 100)}, models: []string{"opusplan[1m]"}, wantSkip: "(weekly-sonnet)"},
			{name: "Fable full with hybrid model", readings: []Reading{window("weekly-fable", 100)}, models: []string{"opusplan"}},
		} {
			k.readings[account] = scenario.readings
			observed := k.hosts[host]
			observed.ClaudeBestUsesOpus = scenario.bestIsOpus
			k.hosts[host] = observed
			models := scenario.models
			if models == nil {
				models = []string{"fable", "claude-opus-5-2", "sonnet[1m]"}
			}
			for _, model := range models {
				t.Run(scenario.name+"/"+model, func(t *testing.T) {
					run := dispatchExecution{Model: model, DirectedBy: ptr(testOwnerEmail),
						Dispatch: &dispatchSpec{Harness: "claude", Host: ptr(host), Account: ptr(account)}}
					routes, err := e.app.executionCandidates(q, &run, k)
					if err != nil || len(routes) == 0 {
						t.Fatalf("expected a route for the preferred subscription, got %v: %v", routes, err)
					}
					route := routes[0]
					if route.Host != host || route.Model != model || route.Subscription == nil || route.Subscription.ID != account {
						t.Fatalf("placement changed the requested route: %+v", route)
					}
					wantSkip, wantProbe := scenario.wantSkip, scenario.wantProbe
					if scenario.fableOnly && model != "fable" {
						wantSkip, wantProbe = "", false
					}
					if wantSkip == "" && route.Skipped != "" || !strings.Contains(route.Skipped, wantSkip) {
						t.Fatalf("skip = %q, want %q", route.Skipped, wantSkip)
					}
					if got := !route.probeSince.IsZero(); got != wantProbe {
						t.Fatalf("probe due = %v, want %v", got, wantProbe)
					}
				})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPlacementLimitRefreshAtReset(t *testing.T) {
	const now = 600_000
	reading := Reading{Period: "weekly", Pct: ptr(100.0), At: now - 1000, State: "known", ResetsAt: ptr(float64(now + 500))}
	if reason, _, due := placementLimit(nil, []Reading{reading}, now, time.Minute); reason == "" || !due.IsZero() {
		t.Fatalf("fresh full reading: skip %q, due %v", reason, due)
	}
	reading.State = "unknown"
	if reason, _, due := placementLimit(nil, []Reading{reading}, now+500, time.Minute); reason != "" || due.UnixMilli() != now+500 {
		t.Fatalf("expired full reading: skip %q, due %v", reason, due)
	}
}

func TestPlacementLimitReasonUsesTheBlockingObservation(t *testing.T) {
	readAt := time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)
	resetAt := readAt.Add(30 * time.Minute).UnixMilli()
	blocking := Reading{Period: "5h", Pct: ptr(100.0), At: readAt.UnixMilli(), State: "known", ResetsAt: ptr(float64(resetAt))}
	later := Reading{Period: "weekly", Pct: ptr(95.0), At: readAt.Add(time.Second).UnixMilli(), State: "known", ResetsAt: ptr(float64(resetAt))}
	wantReason := "switch point 90 %; reading 100 % (5h), read 2026-01-02 03:04:05.678 UTC"
	check := func(now time.Time, want string, wantReset int64) {
		t.Helper()
		reason, _, _, reset := placementLimitWithReset(ptr(90.0), []Reading{blocking, later}, now.UnixMilli(), 5*time.Minute)
		if reason != want || reset != wantReset {
			t.Fatalf("got reason %q, reset %d; want %q, %d", reason, reset, want, wantReset)
		}
	}
	check(readAt.Add(2*time.Second), wantReason, resetAt)
	check(readAt.Add(5*time.Minute), wantReason, resetAt)
	check(readAt.Add(6*time.Minute+time.Millisecond),
		"switch point 90 %; reading 100 % (5h), stale 5h quota reading, read 2026-01-02 03:04:05.678 UTC", resetAt)

	blocking.At++
	blocking.ResetsAt = ptr(float64(resetAt + 1000))
	check(readAt.Add(5*time.Minute),
		"switch point 90 %; reading 100 % (5h), read 2026-01-02 03:04:05.679 UTC", resetAt+1000)
	check(time.UnixMilli(resetAt+1000), "", 0)

	blocking.At = 0
	check(readAt.Add(5*time.Minute), "switch point 90 %; reading 100 % (5h), reading time unknown", resetAt+1000)
}

// An unverified full reading can request a probe for the reporting account.
// A later verified reading supersedes it; expired evidence
// cannot remove an independent, current shared block.
func TestPlacementReadingsRetainLocalBlockingSignal(t *testing.T) {
	now := time.Now().UnixMilli()
	reset := float64(now + hourMs)
	expired := float64(now - 1)
	host := "windows"
	shared := Reading{Period: "weekly", Pct: ptr(20.0), At: now - hourMs, ResetsAt: &reset, State: "known", eventSeq: 10}
	local := Reading{Period: "weekly", Pct: ptr(100.0), At: now - hourMs, HostID: &host, ResetsAt: &reset, State: "known", eventSeq: 11}
	read := func(s, l Reading) (string, time.Time) {
		reason, _, due := placementLimit(nil, placementReadings([]Reading{s}, []Reading{l}, nil), now, 5*time.Minute)
		return reason, due
	}
	if blocked, due := read(shared, local); blocked == "" || due.IsZero() {
		t.Fatalf("local full reading should block and request a native probe: %q, %v", blocked, due)
	}
	shared.eventSeq = 12
	if blocked, due := read(shared, local); blocked != "" || due.IsZero() {
		t.Fatalf("the newer verified reading should allow placement and request refresh: %q, %v", blocked, due)
	}
	shared.Pct = ptr(100.0)
	local.eventSeq, local.ResetsAt, local.State = 13, &expired, "unknown"
	if blocked, _ := read(shared, local); blocked == "" {
		t.Fatal("an expired local signal removed a current verified block")
	}
}

// Requirement: stale nonblocking readings refresh, while a rejected group is blocked until reset.
func TestAntigravityPlacementQuota(t *testing.T) {
	now := int64(1_000_000)
	reading := currentLimitReading(json.RawMessage(`{"period":"5h-gemini-models","pct":9}`), nil,
		time.UnixMilli(now-6*60_000-1), 1, now)
	if periodMs(reading.Period) != 5*hourMs {
		t.Fatalf("stale five-hour reading: %+v", reading)
	}
	p := balancePeriod(reading, nil, limitOptions{now: now})
	if p.Reading.State != "stale" || deref(p.UnknownReason) != "read 6 min ago" || p.ExpectedUnused != nil {
		t.Fatalf("stale balancing period: %+v", p)
	}
	if reason, _, due := placementLimit(nil, []Reading{reading}, now, 5*time.Minute); reason != "" || due.IsZero() {
		t.Fatalf("stale 9%% reading: reason=%q due=%v", reason, due)
	}
	rejected := reading
	rejected.Pct, rejected.Status, rejected.ResetsAt = nil, ptr("rejected"), ptr(float64(now+1))
	if !rejected.appliesToModel("gemini-example") || rejected.appliesToModel("gpt-example") || !rejected.appliesToModel("") {
		t.Fatal("five-hour rejection routed to the wrong models")
	}
	const wantReason = "provider quota reached (5h-gemini-models), stale 5h-gemini-models quota reading, read 1970-01-01 00:10:39.999 UTC"
	if reason, block, _ := placementLimit(nil, []Reading{rejected}, now, 5*time.Minute); block == nil || block.State != "stale" || reason != wantReason {
		t.Fatalf("quota refusal: %q", reason)
	}
	if reason, _, _ := placementLimit(nil, []Reading{rejected}, now+1, 5*time.Minute); reason != "" {
		t.Fatalf("quota refusal continued after reset: %q", reason)
	}
}
