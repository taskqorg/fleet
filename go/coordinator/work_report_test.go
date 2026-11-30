package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: analytics_work_report (docs/designs/fleet-analytics.md#agent-work-report) counts agent runs only, prices
// them from execution_spend with the basis, compares with the window before, and names the waste: failed launches by
// normalized problem (never-started runs too), small bot runs, context weight, several sessions on one task, question
// churn, stuck runs and queue wait. Risk: gateway calls counted as runs, an unpriced run read as zero cost, or a
// launch failure that never started missing from the report an agent reads first.
func TestAnalyticsWorkReport(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	now := time.Now().UTC()
	exec(`INSERT INTO task (id,project_id,title,state,expected_outcome,completion_requirements,result_destination) VALUES ('wr-t','fleet','Report','in_progress','x','[]','')`)
	for _, s := range []string{"wr-s1", "wr-s2", "wr-rev1", "wr-rev2"} {
		exec(`INSERT INTO session (id,project_id,task_id,title) VALUES ($1,'fleet','wr-t',$1)`, s)
	}
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ('hal0', 'fleet', $1, 1)`, testOwnerEmail)
	exec(`INSERT INTO session (id,project_id,title,bot_id) VALUES ('wr-bot','fleet','HAL0','hal0')`)
	// run: an agent run with its totals and, with usd >= 0, its priced cost (a subscription list-price equivalent).
	run := func(id, session, profile, bot, state, problem string, ago time.Duration, out, cacheRead, turns int64, usd float64) {
		t.Helper()
		at := now.Add(-ago)
		exec(`INSERT INTO execution (id, kind, state, project_id, session_id, profile_id, bot_id, model, host_id, problem, started_at, ended_at, data, observation, config_ref)
		 VALUES ($1, 'agent_run', $2::execution_state, 'fleet', $3, $4, nullif($5, ''), 'gpt-6', 'mac', nullif($6, ''), $7, $7, '{}', 'confirmed', '{}')`,
			id, state, session, profile, bot, problem, at)
		exec(`INSERT INTO execution_totals (execution_id, project_id, tokens_input, tokens_output, tokens_cache_read, wall_ms, turn_count)
		 VALUES ($1, 'fleet', 1000, $2, $3, 3600000, $4)
		 ON CONFLICT (execution_id) DO UPDATE SET tokens_input = 1000, tokens_output = $2, tokens_cache_read = $3, wall_ms = 3600000, turn_count = $4`, id, out, cacheRead, turns)
		if usd >= 0 {
			exec(`INSERT INTO execution_spend (execution_id, project_id, started_at, kind, state, purpose, cost_currency, cost_basis, cost_value)
			 VALUES ($1, 'fleet', $2, 'agent_run', $3::execution_state, 'task', 'USD', 'subscription', $4)
			 ON CONFLICT (execution_id) DO UPDATE SET cost_currency = 'USD', cost_basis = 'subscription', cost_value = $4, stale = false, payload = NULL, cost_unpriced = 0`,
				id, at, state, usd)
		} else {
			exec(`DELETE FROM execution_spend WHERE execution_id = $1`, id)
		}
	}
	run("wr-a", "wr-s1", "coding-worker", "", "succeeded", "", time.Hour, 5000, 100_000, 10, 10)
	run("wr-b", "wr-s2", "coding-worker", "", "succeeded", "", 2*time.Hour, 5000, 5_000_000, 5, 20) // 1M cache read per turn
	run("wr-c", "wr-rev1", "claude-reviewer", "", "succeeded", "", 3*time.Hour, 5000, 0, 1, 1)
	run("wr-d", "wr-rev2", "claude-reviewer", "", "succeeded", "", 3*time.Hour, 5000, 0, 1, 2)
	run("wr-e", "wr-bot", "pm", "hal0", "succeeded", "", 4*time.Hour, 50, 0, 1, 0.5) // a poll
	run("wr-f", "wr-bot", "pm", "hal0", "failed", "harness protocol failed: thread/resume rejected (RPC -32600)", 5*time.Hour, 0, 0, 0, -1)
	run("wr-p", "wr-s1", "coding-worker", "", "succeeded", "", 30*time.Hour, 5000, 0, 1, 4) // the window before
	// Two launches that never started, a gateway call that is not a run, and a run preparing for three hours.
	for i := range 2 {
		exec(`INSERT INTO execution (id, kind, state, project_id, profile_id, problem, ended_at, data, observation, config_ref)
		 VALUES ($1, 'agent_run', 'failed', 'fleet', 'pm', $2, $3, '{}', 'confirmed', '{}')`, fmt.Sprintf("wr-n%d", i),
			fmt.Sprintf("preparation failed: harness did not start: fork/exec /opt/fleet-agent/releases/h%d/bin: no such file", i), now.Add(-time.Hour))
	}
	exec(`INSERT INTO execution (id, kind, state, project_id, started_at, ended_at, data, observation, config_ref)
	 VALUES ('wr-call', 'tool_run', 'succeeded', 'fleet', $1, $1, '{}', 'confirmed', '{}')`, now.Add(-time.Hour))
	exec(`INSERT INTO execution (id, kind, state, project_id, profile_id, host_id, data, observation, config_ref)
	 VALUES ('wr-stuck', 'agent_run', 'preparing', 'fleet', 'pm', 'mac', $1, 'confirmed', '{}')`, fmt.Sprintf(`{"createdAt":%d}`, now.Add(-3*time.Hour).UnixMilli()))
	// A message that waited 60 seconds for its run, and operator questions: one withdrawn, one still open for five hours.
	exec(`INSERT INTO queued_message (id, session_id, request_id, text, state, execution_id, source, created_at, payload)
	 VALUES ('wr-m', 'wr-s1', 'wr-m', 'go', 'started', 'wr-a', 'wake', $1, '{}')`, now.Add(-time.Hour-time.Minute))
	exec(`INSERT INTO question (id, kind, project_id, text, asked_at, state) VALUES ('wr-q1', 'operator_decision', 'fleet', 'a?', $1, 'withdrawn')`, now.Add(-2*time.Hour))
	exec(`INSERT INTO question (id, kind, project_id, text, asked_at) VALUES ('wr-q2', 'operator_decision', 'fleet', 'b?', $1)`, now.Add(-5*time.Hour))

	// One pull request of the delivery history merged in the window, ten minutes from opening to merge.
	exec(`INSERT INTO delivery_pr (id, number, payload, project_id, merged_at) VALUES ('delivery-pr:7', 7, $1, 'fleet', ($1::jsonb->>'merged')::timestamptz)`, jsonBytes(contract.DeliveryPr{Number: 7,
		Merged: now.Add(-time.Hour).Format(time.RFC3339), Durations: map[string]int64{"lead": 600_000}, Installed: map[string]string{}, QueueRuns: 2, QueueRemovals: 1, Flakes: 1}))

	exec(`INSERT INTO delivery_pr (id, number, payload, project_id, merged_at) VALUES ('delivery-pr:6', 6, $1, 'fleet', ($1::jsonb->>'merged')::timestamptz)`, jsonBytes(contract.DeliveryPr{Number: 6,
		Merged: now.Add(-30 * time.Hour).Format(time.RFC3339), Durations: map[string]int64{"lead": 900_000}, Installed: map[string]string{}}))
	exec(`INSERT INTO delivery_history_state (id, project_id, refreshed_at) VALUES ('delivery-history', 'fleet', $1) ON CONFLICT DO NOTHING`, now.Format(time.RFC3339))
	// A price change marked one run's cost row stale; a measured child agent ran beside the runs.
	run("wr-st", "wr-s2", "coding-worker", "", "succeeded", "", 2*time.Hour, 5000, 0, 1, 9)
	exec(`UPDATE execution_spend SET stale = true WHERE execution_id = 'wr-st'`)
	run("wr-child", "wr-s1", "coding-worker", "", "succeeded", "", time.Hour, 100, 0, 1, 7)
	exec(`UPDATE execution SET kind = 'child_agent' WHERE id = 'wr-child'`)
	exec(`INSERT INTO execution_spend (execution_id, project_id, started_at, kind, state, purpose, cost_currency, cost_basis, cost_value)
	 VALUES ('wr-child', 'fleet', $1, 'child_agent', 'succeeded', 'task', 'USD', 'subscription', 7)
	 ON CONFLICT (execution_id) DO UPDATE SET kind = 'child_agent', cost_currency = 'USD', cost_basis = 'subscription', cost_value = 7, stale = false, payload = NULL, cost_unpriced = 0`, now.Add(-time.Hour))

	var out contract.AnalyticsWorkReportReply
	e.opInto(t, "analytics_work_report", map[string]any{}, e.ownerHeaders(), &out)

	tt := out.Totals
	if tt.Runs != 7 || tt.NotStarted != 2 || tt.Sessions != 5 || tt.Failed != 3 || tt.FailedShare != 0.333 || tt.TokensOutput != 25050 || tt.WallHours != 7 {
		t.Fatalf("totals %+v", tt)
	}
	if tt.Cost.Usd != 33.5 || tt.Cost.Basis != "subscription" || tt.Cost.Unpriced != 1 {
		t.Fatalf("cost %+v: the run without a spend row is unpriced, not zero", tt.Cost)
	}
	if out.Previous.Runs != 1 || out.Previous.Cost.Usd != 4 || out.Hours != 24 || *out.Thresholds.RepeatedFailures != 5 {
		t.Fatalf("previous %+v thresholds %+v", out.Previous, out.Thresholds)
	}
	state := func(key string) contract.WorkReportGroup {
		i := slices.IndexFunc(out.Unit.ByTaskState, func(g contract.WorkReportGroup) bool { return g.Key == key })
		if i < 0 {
			t.Fatalf("no task state %s in %+v", key, out.Unit.ByTaskState)
		}
		return out.Unit.ByTaskState[i]
	}
	if g := state("in_progress"); g.Runs != 5 || g.Cost.Usd != 33 {
		t.Fatalf("in progress %+v", g)
	}
	if g := state("bot_session"); g.Runs != 2 || g.Failed != 1 || g.Cost.Usd != 0.5 {
		t.Fatalf("bot session %+v", g)
	}
	if len(out.ByProfile) != 3 || out.ByProfile[0].Key != "coding-worker" || len(out.ByBot) != 1 || out.ByBot[0].Key != "hal0" || out.ByModel[0].Key != "gpt-6" {
		t.Fatalf("breakdowns %+v %+v %+v", out.ByProfile, out.ByBot, out.ByModel)
	}
	if s := out.TopSessions[0]; s.SessionId != "wr-s2" || s.Cost.Usd != 20 || s.Turns != 6 || s.TaskState != "in_progress" || s.Profile != "coding-worker" {
		t.Fatalf("top session %+v", s)
	}

	w := out.Waste
	if len(w.FailedLaunches) != 2 || w.FailedLaunches[0].Count != 2 || w.FailedLaunches[0].Started != 0 ||
		w.FailedLaunches[0].Problem != "preparation failed: harness did not start: fork/exec # no such file" ||
		w.FailedLaunches[1].Problem != "harness protocol failed: thread/resume rejected (RPC -#)" || w.FailedLaunches[1].Started != 1 || w.FailedLaunches[0].Repeated {
		t.Fatalf("failed launches %+v", w.FailedLaunches)
	}
	if w.SmallRuns.Count != 1 || *w.SmallRuns.Of != 2 || w.SmallRuns.Cost.Usd != 0.5 {
		t.Fatalf("small runs %+v", w.SmallRuns)
	}
	if w.ContextWeight.Count != 1 || w.ContextWeight.Top[0].ExecutionId != "wr-b" || w.ContextWeight.Top[0].CacheReadPerTurn != 1_000_000 || w.ContextWeight.Cost.Usd != 20 {
		t.Fatalf("context weight %+v", w.ContextWeight)
	}
	if d := w.DuplicateWork; d.Tasks != 1 || d.Sessions != 4 || d.Cost.Usd != 33 || d.ReviewTasks != 1 || d.ReviewSessions != 2 || d.ReviewCost.Usd != 3 || d.Top[0].TaskId != "wr-t" {
		t.Fatalf("duplicate work %+v", d)
	}
	if q := w.QuestionChurn; q.Asked != 2 || q.Withdrawn != 1 || q.OpenNow != 1 || q.OldestOpenHours == nil || *q.OldestOpenHours != 5 {
		t.Fatalf("question churn %+v", q)
	}
	if w.Stuck.Count != 1 || w.Stuck.Runs[0].ExecutionId != "wr-stuck" || w.Stuck.Runs[0].Hours != 3 {
		t.Fatalf("stuck %+v", w.Stuck)
	}
	if len(w.QueueWait) != 1 || w.QueueWait[0].Source != "wake" || w.QueueWait[0].Started != 1 || *w.QueueWait[0].P50Ms != 60_000 {
		t.Fatalf("queue wait %+v", w.QueueWait)
	}
	if d := out.Delivery; d == nil || d.MergedPrs != 1 || d.Flakes != 1 || d.QueueRemovals != 1 || len(d.Stats) != 3 || d.Stats[2].Key != "lead" || d.Stats[2].P95Ms != 600_000 {
		t.Fatalf("delivery %+v", out.Delivery)
	}
	if u := out.Unit; u.MergedPrs != 1 || u.PreviousMergedPrs != 1 || len(u.PrCost) != 1 || u.PrCost[0].ProjectId != "fleet" || u.PrCost[0].MergedPrs != 1 ||
		u.PrCost[0].CostPerMergedPr == nil || *u.PrCost[0].CostPerMergedPr != 33.5 || u.CostPerCompletedTask != nil {
		t.Fatalf("unit %+v", u)
	}
	// The stale cost row is apart from unpriced runs, with its tokens; the child agent is named in notes, not counted.
	if r := out.Repricing; r.Runs != 1 || r.TokensOutput != 5000 || tt.Cost.Repricing != 1 {
		t.Fatalf("repricing %+v cost %+v", r, tt.Cost)
	}
	if !slices.ContainsFunc(out.Notes, func(n string) bool { return strings.Contains(n, "left out: 1 in the window, 7.00 USD") }) {
		t.Fatalf("notes %q", out.Notes)
	}

	// The merged-pull-request read can use delivery_pr_merged under row-level security: its cost follows the window.
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	var plan string
	if _, err := tx.Exec(e.ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(e.ctx, `EXPLAIN (FORMAT JSON) SELECT project_id, payload FROM delivery_pr WHERE merged_at >= $1 AND merged_at < $2`,
		now.Add(-48*time.Hour), now).Scan(&plan); err != nil || !strings.Contains(plan, "delivery_pr_merged") {
		t.Fatalf("plan %s %v", plan, err)
	}

	// Thresholds are parameters: a lower one flags the repeated launch failure, a higher one drops the heavy run.
	var tuned contract.AnalyticsWorkReportReply
	e.opInto(t, "analytics_work_report", map[string]any{"thresholds": map[string]any{"repeatedFailures": 1, "cacheReadPerTurn": 2_000_000}}, e.ownerHeaders(), &tuned)
	if !tuned.Waste.FailedLaunches[0].Repeated || tuned.Waste.ContextWeight.Count != 0 {
		t.Fatalf("tuned %+v %+v", tuned.Waste.FailedLaunches, tuned.Waste.ContextWeight)
	}
}
