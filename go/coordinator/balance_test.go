package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// T-FLT-979: visible task work can run on a host hidden from the project.
// A pinned trial retains its pause and route evidence alongside quota waits.
func TestProjectBalanceSummarySeparatesQualificationWaits(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, host, account = "hello-world", "foreign-host", "qualification-login"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE host SET project_id='desiign' WHERE host_id=$1`, host)
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title) VALUES ('balance-task',$1,'Balance fixture')`, project)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, project_id, task_id, host_id, data) VALUES
		('balance-running','agent_run','running',$1,'balance-task',$2,'{}'),
		('balance-queued','agent_run','preparing',$1,'balance-task',NULL,
		 '{"dispatch":{},"waitReason":"placement","waitDetail":"private connection","dispatchPlacementWait":{"code":"host_connection","detail":"private connection"}}'),
		('balance-pipeline','pipeline_run','running',$1,'balance-task',NULL,'{}'),
		('balance-pipeline-running','agent_run','running',$1,NULL,$2,'{"pipelineRunId":"balance-pipeline"}'),
		('balance-pipeline-script','host_job','preparing',$1,NULL,$2,'{"pipelineRunId":"balance-pipeline"}'),
		('balance-pipeline-queued','agent_run','preparing',$1,NULL,NULL,
		 '{"pipelineRunId":"balance-pipeline","dispatch":{},"waitReason":"placement","waitDetail":"private root","dispatchPlacementWait":{"code":"host_roots","detail":"private root"}}')`, project, host)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ($1,$1,'codex',$2,'all','{}')`, account, testOwnerEmail)
	resume := time.Now().UTC().Add(24 * time.Hour)
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "subscription", "id": account}, "field": "intake",
		"value": "out", "until": resume.UnixMilli()}, e.ownerHeaders(), &contract.BalanceSetReply{})
	lifecycleSQL(t, e, `INSERT INTO experiment(id, project_id, kind, pipeline_id)
		VALUES ('balance-experiment',$1,'single','pins-qualify')`, project)
	var pausedRunIDs []string
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		profile, err := readTrustedProfile(q, "pins-qualify-codex")
		if err != nil {
			return err
		}
		for _, modelClass := range []string{"", "coding"} {
			if modelClass != "" {
				delete(profile, "harness")
				delete(profile, "model")
				profile["modelClass"] = jsonBytes(modelClass)
			}
			s := agentSession{ID: "balance-qualification-" + modelClass, ProjectID: project, DirectedBy: testOwnerEmail,
				AgentConfig: jsonBytes(profile), Account: account}
			if err := sessionPut(q, &s); err != nil {
				return err
			}
			run, err := agentEnqueue(q, &s, "Qualification fixture", newID(), nil, pipelineAgentExtra{ExperimentID: "balance-experiment"}, host, nil)
			if err != nil {
				return err
			}
			pausedRunIDs = append(pausedRunIDs, run.ID)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var state string
	for _, pausedRunID := range pausedRunIDs {
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1 AND host_id IS NULL", pausedRunID).Scan(&state); err != nil || state != "waiting" {
			t.Fatalf("qualification state at admission = %q (%v), want unassigned waiting", state, err)
		}
		for range 2 {
			stalls := &dispatchStalls{subscriptions: map[string]subscriptionStall{}}
			err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				k, err := loadDispatchContext(q, q.ctx())
				if err != nil {
					return err
				}
				return e.app.dispatchOne(q, pausedRunID, k, "", stalls)
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(stalls.subscriptions) != 0 || len(stalls.causes) != 0 {
				t.Fatalf("deferred trial contributed a placement stall: %+v", stalls)
			}
		}
		var routes contract.RouteDecisionsReply
		e.opInto(t, "route_decisions", doc{"executionId": pausedRunID}, e.ownerHeaders(), &routes)
		if len(routes.Decisions) != 1 || string(routes.Decisions[0].Winner) != "null" ||
			!strings.Contains(string(routes.Decisions[0].Candidates), resume.Format("Jan 2, 15:04 UTC")) ||
			!strings.Contains(string(routes.Decisions[0].Candidates), "only when the placement wait changes") {
			t.Fatalf("expected one blocked decision with resume time and cadence, got %+v", routes.Decisions)
		}
	}
	reset := time.Now().UTC().Add(time.Hour)
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('dispatchQuotaWait',
		jsonb_build_object('harness','codex','resetAt',$1::bigint,'detail',data->>'waitDetail'))
		WHERE id=$2`, reset.UnixMilli(), pausedRunIDs[0])
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, project_id, config_ref, data) VALUES
		('balance-quota','agent_run','preparing',$1,'{"profileId":"pins-qualify-antigravity"}',jsonb_build_object(
		 'dispatch','{}'::jsonb,'waitDetail','quota limit','dispatchQuotaWait',
		 jsonb_build_object('harness','antigravity','resetAt',$2::bigint,'detail','quota limit')))`, project, reset.UnixMilli())
	q := scopedRequest(e.ctx, e.app, scopedPerson(&Person{Email: testOwnerEmail, Owner: true}, project))
	q.hubProject = project
	raw, err := e.app.runOp(q, "balance_summary", json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var summary contract.BalanceSummaryReply
	if err := json.Unmarshal(jsonBytes(raw), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Running != 2 || summary.Queued != 3 || summary.Qualification.Running != 0 ||
		summary.Qualification.Queued != 1 || summary.Qualification.Deferred != 2 || summary.Qualification.Label != "Model qualification" ||
		len(summary.Qualification.Waits) != 2 {
		t.Fatalf("unexpected balance summary: %+v", summary)
	}
	if len(summary.Waits) != 3 || summary.Waits[0] != (contract.BalanceWaitGroup{Count: 1, Reason: "A required host connection is unavailable"}) ||
		summary.Waits[1] != (contract.BalanceWaitGroup{Count: 1, Reason: "Checkout is outside the host's configured roots"}) ||
		summary.Waits[2] != (contract.BalanceWaitGroup{Count: 1, Reason: "Waiting for the host to start the job"}) {
		t.Fatalf("expected separate scoped placement reasons, got %+v", summary.Waits)
	}
	for i, want := range []string{"Subscription is paused, scheduled to resume " + resume.Format("Jan 2, 15:04 UTC"),
		"Waiting for Antigravity quota, resets " + reset.Format("Jan 2, 15:04 UTC")} {
		if got := summary.Qualification.Waits[i]; got.Count != int64(2-i) || got.Reason != want {
			t.Errorf("qualification wait = %+v, want %d runs with reason %q", got, 2-i, want)
		}
	}
	if err := expireBalanceSettings(e.ctx, e.app, resume.UnixMilli()+1); err != nil {
		t.Fatal(err)
	}
	// The same row returns to placement after expiry and reaches the real
	// configuration refusal in this fixture, which has no host binding.
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, pausedRunID := range pausedRunIDs {
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", pausedRunID).Scan(&state); err != nil || state != "failed" {
			t.Fatalf("qualification after expiry = %q (%v), want binding refusal from placement", state, err)
		}
	}
}

// FLT-56 / B4: each quota window uses the subscription_limits burn rate through its own reset.
// An unavailable reading, reset or burn measurement must never look like measured zero.
func TestBalanceExpectedUnused(t *testing.T) {
	const now = 10 * hourMs
	o := limitsDefaults(now)
	history := []limitObs{
		{at: now - 4*hourMs, pct: ptr(90.0)}, // Outside the burn window.
		{at: now - 2*hourMs, pct: ptr(90.0)},
		{at: now - hourMs, pct: ptr(10.0)}, // The reset itself consumes no quota.
		{at: now, pct: ptr(40.0)},          // 30 points in the 3h window = 10 per hour.
	}
	for _, tc := range []struct {
		name       string
		pct, reset *float64
		history    []limitObs
		want       *float64
	}{
		{"short period", ptr(40.0), ptr(float64(now + 2*hourMs)), history, ptr(40.0)},
		{"long period", ptr(40.0), ptr(float64(now + 8*hourMs)), history, ptr(-20.0)},
		{"exactly spent", ptr(40.0), ptr(float64(now + 6*hourMs)), history, ptr(0.0)},
		{"observed zero burn", ptr(10.0), ptr(float64(now + 2*hourMs)), history[1:3], ptr(90.0)},
		{"missing reading", nil, nil, nil, nil},
		{"missing reset", ptr(40.0), nil, history, nil},
		{"missing burn", ptr(40.0), ptr(float64(now + hourMs)), history[3:], nil},
		{"expired", ptr(40.0), ptr(float64(now)), history, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := balancePeriod(Reading{Period: "5h", Pct: tc.pct, ResetsAt: tc.reset, At: now, State: "known"}, tc.history, o)
			if (got.ExpectedUnused == nil) != (tc.want == nil) ||
				(tc.want != nil && *got.ExpectedUnused != *tc.want) {
				t.Fatalf("expectedUnused = %v, want %v", got.ExpectedUnused, tc.want)
			}
			if (got.UnknownReason != nil) != (tc.want == nil) {
				t.Errorf("unknownReason = %v with expectedUnused = %v", got.UnknownReason, got.ExpectedUnused)
			}
		})
	}
}

func TestBalanceHostLoad(t *testing.T) {
	const now int64 = 2 * hostLoadStaleMs
	sample := &hostLoadObservation{
		UpdatedAt: now, Cpus: ptr(int64(8)), Load1: ptr(0.0), MemTotal: ptr(32.0),
		DiskFree: ptr(15.0), DiskTotal: ptr(40.0), DiskSampleAt: now - hostLoadStaleMs,
	}
	got := balanceHostLoad(sample, now)
	if got.Cpus == nil || *got.Cpus != 8 || got.Load1 == nil || *got.Load1 != 0 || got.MemTotal == nil ||
		got.MemFree != nil || got.DiskFree != nil || got.DiskTotal != nil {
		t.Fatalf("load lost observed zero or used stale disk data: %+v", got)
	}
	sample.DiskSampleAt++
	if got := balanceHostLoad(sample, now); got.DiskFree == nil || *got.DiskFree != 15 || got.DiskSampleAt == nil {
		t.Fatalf("fresh disk sample unavailable: %+v", got)
	}
	if got := balanceHostLoad(sample, now+hostLoadStaleMs); got.At != nil || got.Cpus != nil || got.DiskFree != nil {
		t.Fatalf("stale host observation reported as current: %+v", got)
	}
}

func TestBalancePreviewScopesWaitDetails(t *testing.T) {
	k := &dispatchContext{hosts: map[string]dispatchHost{"visible": {ID: "visible"}}}
	before := []*candidate{{Host: "visible", Harness: "claude"}}
	after := []*candidate{{Host: "visible", Harness: "claude", Skipped: "Subscription is bound elsewhere on hidden-host",
		Cause: "host:visible:subscription:claude"}}
	scoped, changed := balancePlacementPreview("queued", before, after, k, true)
	if !changed || scoped.After != nil || deref(scoped.Reason) != "No eligible route" {
		t.Fatalf("scoped wait exposed routing details: %+v", scoped)
	}
	full, _ := balancePlacementPreview("queued", before, after, k, false)
	if deref(full.Reason) != after[0].Skipped {
		t.Fatalf("full access lost the wait reason: %+v", full)
	}
}

// B5: a director's temporary narrowing can expire between ranking and journal cleanup.
func TestInstallationBalancePrecedence(t *testing.T) {
	now := int64(100)
	for _, tc := range []struct {
		name              string
		install, personal contract.BalancePreferenceSetting
		want              contract.BalancePreference
		source            string
	}{
		{"inherit", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{}, "prefer", "inherited"},
		{"narrow", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "avoid"}, "avoid", "own"},
		{"promote allowed", contract.BalancePreferenceSetting{}, contract.BalancePreferenceSetting{Value: "prefer"}, "prefer", "own"},
		{"respect avoid", contract.BalancePreferenceSetting{Value: "avoid"}, contract.BalancePreferenceSetting{Value: "prefer"}, "avoid", "inherited"},
		{"expiry inherits", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "avoid", Until: &now}, "prefer", "inherited"},
		{"expiry restores personal", contract.BalancePreferenceSetting{Value: "prefer"}, contract.BalancePreferenceSetting{Value: "default", Until: &now, Fallback: ptr(contract.BalancePreferenceAvoid)}, "avoid", "own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := scopedBalancePreferenceView(tc.install, tc.personal, now)
			if p.Value != tc.want || deref(p.Source) != tc.source {
				t.Fatalf("effective preference %s (%s), want %s (%s)", p.Value, deref(p.Source), tc.want, tc.source)
			}
		})
	}
}

// Project-scoped directors can read their configured model preferences without
// model class access. Installation changes must refresh the same scoped view.
func TestScopedBalanceModelPreferencesAndChanges(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner, member := e.ownerHeaders(), e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	var start contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, member, &start)
	set := func(model, value string, headers map[string]string, scope string, until *int64) string {
		t.Helper()
		request := doc{"item": doc{"kind": "model", "id": model}, "field": "preference", "value": value}
		if scope != "" {
			request["preferenceScope"] = scope
		}
		if until != nil {
			request["until"] = *until
		}
		var result contract.BalanceSetReply
		e.opInto(t, "balance_set", request, headers, &result)
		if result.ChangeId == nil {
			t.Fatal("preference change was not journaled")
		}
		return *result.ChangeId
	}
	inherited := set("invented-inherited", "prefer", owner, "", nil)
	set("invented-own", "prefer", owner, "", nil)
	set("invented-own", "avoid", member, "director", nil)
	private := set("invented-private", "avoid", owner, "director", nil)
	var view contract.BalanceViewReply
	e.opInto(t, "balance_view", doc{}, member, &view)
	for model, want := range map[string]struct {
		value  contract.BalancePreference
		source string
	}{
		"invented-inherited": {"prefer", "inherited"},
		"invented-own":       {"avoid", "own"},
	} {
		got := view.ModelPreferences[model]
		if got.Value != want.value || deref(got.Source) != want.source {
			t.Fatalf("model %s has preference %s (%s), want %s (%s)", model, got.Value, deref(got.Source), want.value, want.source)
		}
	}
	if len(view.ModelClasses) != 0 || len(view.ModelPreferences) != 2 {
		t.Fatalf("scoped view exposed unrelated settings or definitions: %+v / %+v", view.ModelPreferences, view.ModelClasses)
	}

	var undo contract.BalanceUndoReply
	e.opInto(t, "balance_undo", doc{"change": inherited}, owner, &undo)
	until := nowMs() + hourMs
	temporary := set("invented-temporary", "prefer", owner, "", &until)
	if err := expireBalanceSettings(e.ctx, e.app, until); err != nil {
		t.Fatal(err)
	}
	var expiry string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM audit_log
	 WHERE target=$1 AND field='modelPreferences.invented-temporary' AND value IS NULL`, installationBalanceTarget).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	var feed contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{"cursor": start.Cursor}, member, &feed)
	visible := make(map[string]string)
	for _, change := range feed.Changes {
		visible[change.Id] = deref(change.SettingTarget)
	}
	for _, id := range []string{inherited, undo.ChangeId, temporary, expiry} {
		if visible[id] != installationBalanceTarget {
			t.Fatalf("scoped change feed missed installation preference update %s", id)
		}
	}
	if _, ok := visible[private]; ok {
		t.Fatal("scoped change feed exposed the owner's personal change")
	}
}

// T-FLT-928: preview and placement must draw the same distribution, and
// unavailable kinds hand off their drawn share to the next eligible weight.
func TestBalanceWeightedStarts(t *testing.T) {
	weights := []int64{4, 4, 2}
	counts := map[string]int{}
	for i := range 1000 {
		id := fmt.Sprintf("conversation-%d", i)
		routes := func(blocked bool) []*candidate {
			claude := &candidate{Harness: "claude"}
			if blocked {
				claude.Skipped = "Mac is out"
			}
			return []*candidate{{Harness: "codex"}, {Harness: "antigravity"}, claude}
		}
		all := orderBalanceDraw(id, weights, routes(false))
		winner, _, _ := dispatchChoice(all)
		counts[winner.Harness]++

		limited := orderBalanceDraw(id, weights, routes(true))
		next, _, _ := dispatchChoice(limited)
		draw := describeBalanceDraw(limited, next)
		if draw.Kind != winner.Harness {
			t.Fatalf("draw changed with availability for %s: %+v, previous %s", id, draw, winner.Harness)
		}
		if winner.Harness == "claude" {
			if next.Harness != "codex" || draw.Reason != "Mac is out" {
				t.Fatalf("blocked Claude did not go to the next weight: winner %s, draw %+v", next.Harness, draw)
			}
		} else if next.Harness != winner.Harness {
			t.Fatalf("available draw was displaced for %s: %+v", id, draw)
		}
	}
	for i, kind := range balanceWeightKinds {
		want := int(weights[i] * 100)
		// 45 is about three standard deviations for a 40% share of 1,000 draws.
		if got := counts[kind]; got < want-45 || got > want+45 {
			t.Errorf("%s: got %d starts, want %d within sampling error", kind, got, want)
		}
	}
	t.Logf("1,000 starts: Codex %d, Antigravity %d, Claude %d", counts["codex"], counts["antigravity"], counts["claude"])
}
