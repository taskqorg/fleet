package main

import (
	"reflect"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: the main Spend read skips comparison work, and the independent
// read preserves legacy comparison output for the same scoped window.
func TestSpendConfigurationsSeparateFromSummary(t *testing.T) {
	t.Setenv("FLEET_DB_STATEMENT_TIMEOUT_MS", "5000")
	e := openTestCoordinator(t, false)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	window := map[string]any{"from": at.Add(-time.Hour).UnixMilli(), "to": at.Add(time.Hour).UnixMilli()}
	lifecycleSQL(t, e, `INSERT INTO task
		(id, project_id, title, state, accepted_at, accepted_by)
		VALUES ('spend-task', 'fleet', 'Spend fixture', 'completed', $1, $2)`, at, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution
		(id, kind, state, project_id, task_id, model, harness, started_at, ended_at, config_ref, data)
		VALUES ('spend-agent', 'agent_run', 'succeeded', 'fleet', 'spend-task', 'gemini-fixture', 'antigravity', $1, $1, '{}', '{}'),
		       ('spend-tool', 'tool_run', 'succeeded', 'fleet', 'spend-task', NULL, NULL, $1, $1, '{}', '{}')`, at.Add(-time.Minute))
	lifecycleSQL(t, e, `INSERT INTO execution_totals (execution_id, project_id, tokens_input, tokens_output)
		VALUES ('spend-agent', 'fleet', 12, 34), ('spend-tool', 'fleet', NULL, NULL)
		ON CONFLICT (execution_id) DO UPDATE SET tokens_input=excluded.tokens_input, tokens_output=excluded.tokens_output`)
	lifecycleSQL(t, e, `INSERT INTO execution_spend
		(execution_id, project_id, started_at, kind, state, purpose, model, tokens_input, tokens_output, cost_unpriced)
		VALUES ('spend-agent', 'fleet', $1, 'agent_run', 'succeeded', 'task', 'gemini-fixture', 12, 34, 1),
		       ('spend-tool', 'fleet', $1, 'tool_run', 'succeeded', 'task', NULL, NULL, NULL, 0)
		ON CONFLICT (execution_id) DO UPDATE SET stale=false, cost_unpriced=excluded.cost_unpriced,
		  tokens_input=excluded.tokens_input, tokens_output=excluded.tokens_output`, at.Add(-time.Minute))
	lifecycleSQL(t, e, `UPDATE execution_spend SET cost_currency='USD', cost_basis='measured',
		cost_value=0.02 WHERE execution_id='spend-tool'`)

	request := map[string]any{"window": window, "by": "purpose", "projectId": "fleet", "includeDaily": true}
	headers := e.ownerHeaders()
	var summary contract.SpendSummaryReply
	// The comparison-only query cannot proceed during this lock. The summary must
	// complete before the separately held fixture transaction is rolled back.
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err := tx.Exec(e.ctx, "LOCK TABLE task_delivery_result IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "spend_summary", request, headers, &summary)
	if err := tx.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	if summary.ConfigurationComparison != nil {
		t.Fatal("summary returned an unrequested comparison")
	}
	activity := summary.Activity
	if activity == nil || activity.AgentRuns != 1 || activity.ToolCalls != 1 || activity.UnpricedGeminiRuns != 1 ||
		(activity.UnpricedGeminiTokens == nil || *activity.UnpricedGeminiTokens != 46) || len(activity.Days) != 1 || activity.Days[0].AgentRuns != 1 ||
		activity.Days[0].Usd != 0.02 || activity.Days[0].Key != at.Add(-time.Minute).Format(time.DateOnly) {
		t.Fatalf("unexpected summary activity: %+v", activity)
	}

	var legacy contract.SpendSummaryReply
	delete(request, "includeDaily")
	request["configuration"] = map[string]any{"projectId": "fleet", "split": "both"}
	e.opInto(t, "spend_summary", request, headers, &legacy)
	var separate contract.SpendConfigurationsReply
	e.opInto(t, "spend_configurations", map[string]any{"projectId": "fleet", "split": "both", "window": window}, headers, &separate)
	if len(separate.Rows) != 1 || separate.Rows[0].Tasks != 1 || !reflect.DeepEqual(legacy.ConfigurationComparison, &separate) {
		t.Fatalf("legacy %+v differs from separate reply %+v", legacy.ConfigurationComparison, separate)
	}
	if !reflect.DeepEqual(summary.Totals.Cost, legacy.Totals.Cost) {
		t.Fatalf("comparison changed totals: %v, %v", summary.Totals.Cost, legacy.Totals.Cost)
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/spend_configurations",
		map[string]any{"projectId": "-", "split": "none", "window": window}, headers); status != 400 {
		t.Fatalf("No project = %d %v", status, body)
	}
}
