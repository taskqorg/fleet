package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: access_status shows each connection's latest call and latest success (AccessLastCalls), chosen in
// execution_spend by connection so an index serves it under row level security. Risk: the walk returns an older call,
// another connection's call, a run that is not a tool call, or no success when an older one exists; or an open Access
// screen never learns of new calls (a gateway pass publishes one change per connection it saw a call of).
func TestAccessLastCalls(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	call := func(id, kind, state, conn, code string, ago time.Duration, stamp *int64) {
		at := now.Add(-ago)
		exec(`INSERT INTO execution (id, kind, state, project_id, started_at, data, observation, config_ref)
		 VALUES ($1, $2::execution_kind, $3::execution_state, 'fleet', $4, jsonb_build_object('connection', $5::text, 'tool', 'search', 'startedAt', $6::bigint, 'errorCode', $7::text, 'callFailureClasses', $8::bigint), 'confirmed', '{}')`,
			id, kind, state, at, conn, at.UnixMilli(), code, stamp)
	}
	call("lc-a1", "tool_run", "succeeded", "tavily", "", 3*time.Minute, nil)
	call("lc-a2", "tool_run", "failed", "tavily", "bad-query", 2*time.Minute, nil)
	call("lc-a3", "agent_run", "succeeded", "tavily", "", time.Minute, nil)
	call("lc-b1", "tool_run", "failed", "meshy", "provider-503", 3*time.Minute, nil)
	call("lc-b2", "tool_run", "failed", "meshy", "budget-reached", 2*time.Minute, nil)
	call("lc-b3", "tool_run", "failed", "meshy", "bad-query", time.Minute, nil)
	call("lc-c1", "tool_run", "failed", "caller-only", "provider-422", time.Minute, nil)
	call("lc-legacy-ok", "tool_run", "succeeded", "legacy", "", 3*time.Minute, nil)
	call("lc-legacy-refusal", "tool_run", "failed", "legacy", "query-refused", 2*time.Minute, nil)
	call("lc-split-ok", "tool_run", "succeeded", "split", "", 3*time.Minute, nil)
	call("lc-split-legacy", "tool_run", "failed", "split", "query-refused", 2*time.Minute, nil)
	call("lc-split-refusal", "tool_run", "failed", "split", "query-refused", time.Minute, ptr(contract.CallFailureClassesVersion))
	err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().AccessLastCalls(q.ctx(), db.AccessLastCallsParams{Names: []string{"tavily", "meshy", "none", "caller-only", "legacy", "split"}, Split: true, FailureClasses: contract.CallFailureClassesVersion, CallerCodes: accessCallerCodes, NonHealthCodes: accessNonHealthCodes})
		if err != nil {
			return err
		}
		got := map[string][6]any{}
		for _, r := range rows {
			got[r.Connection] = [6]any{r.LastID, r.LastCode, r.HealthState, r.HealthCode, r.OkStartedAt, r.RejectedToday}
		}
		want := map[string][6]any{
			"tavily":      {"lc-a2", "bad-query", "succeeded", "", now.Add(-3 * time.Minute).UnixMilli(), int64(1)},
			"meshy":       {"lc-b3", "bad-query", "failed", "provider-503", int64(0), int64(1)},
			"none":        {"", "", "", "", int64(0), int64(0)},
			"caller-only": {"lc-c1", "provider-422", "", "", int64(0), int64(1)},
			"legacy":      {"lc-legacy-refusal", "legacy-query-refused", "failed", "legacy-query-refused", now.Add(-3 * time.Minute).UnixMilli(), int64(0)},
			"split":       {"lc-split-refusal", "query-refused", "failed", "legacy-query-refused", now.Add(-3 * time.Minute).UnixMilli(), int64(1)},
		}
		for k, w := range want {
			if got[k] != w {
				t.Errorf("%s: got %v, want %v", k, got[k], w)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO api_connection (id, name, provider, holder) VALUES ('connection:tavily', 'tavily', 'tavily', $1)`, testOwnerEmail)
	count := func() (n int) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM change WHERE kind = 'api-connection' AND id = 'connection:tavily' AND holder = $1`, testOwnerEmail).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return q.db().ListSpendWakeGateway(q.ctx(), []string{"lc-a1", "lc-a2", "lc-b1"})
	}); err != nil {
		t.Fatal(err)
	}
	if n := count() - before; n != 1 {
		t.Fatalf("api-connection changes for tavily from a gateway pass: %d, want 1", n)
	}
}
