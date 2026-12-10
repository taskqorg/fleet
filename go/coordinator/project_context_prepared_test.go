package main

import (
	"fmt"
	"testing"

	"fleet/contract"
)

func TestProjectContextUsesPreparedResources(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	project := "prepared-ctx"
	var created doc
	e.opInto(t, "project_create", doc{
		"id":        project,
		"requestId": "create-prepared-ctx",
		"content":   doc{"settings": doc{"id": project, "name": "Prepared Context", "contextFiles": []string{}}, "contextFiles": []doc{}},
	}, owner, &created)

	header := contract.PreparedHeaderV1{
		Executions:      99,
		Tokens:          contract.TokenBreakdown{Basis: contract.ResourceBasisMeasured, Input: ptr(int64(100)), Output: ptr(int64(50)), Total: ptr(int64(150))},
		Durations:       contract.DurationBreakdown{Basis: contract.ResourceBasisMeasured, TotalRuns: 10, MeasuredCpuRuns: 8, ExecutionWallMs: ptr(int64(5000))},
		PeakMemoryBytes: contract.MeasuredInt{Basis: contract.ResourceBasisMeasured, Value: ptr(int64(4096))},
		Tools:           contract.PreparedToolsV1{Basis: contract.ResourceBasisMeasured, Turns: 12, TotalCalls: 500, FailedCalls: 5, Other: ptr(int64(3))},
		ItemCounts:      contract.PreparedItemCountsV1{Tools: 22, Costs: 2, Prices: 1},
	}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO resource_build(project_id, scan_done, phase) VALUES($1, true, 'ready')`, []any{project}},
		{`INSERT INTO resource_project_summary(project_id, build_generation, ready, header, executions, tool_count, cost_count, price_count) SELECT project_id, generation, true, $2, 99, 22, 2, 1 FROM resource_build WHERE project_id = $1`, []any{project, jsonBytes(header)}},
		{`INSERT INTO resource_cost(project_id, currency, basis, value, usages, references_count) VALUES($1, 'USD', 'subscription', 12.5, 0, 10), ($1, '', 'unavailable', NULL, 7, 7)`, []any{project}},
		{`INSERT INTO resource_price_ref(project_id, currency, basis, price_id, observed_at, references_count) VALUES($1, 'USD', 'subscription', 'price-1', 1700000000000, 10)`, []any{project}},
	} {
		if _, err := e.ownerStore.pool.Exec(e.ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 22; i++ {
		conn := ""
		if i == 1 {
			conn = "fleet-postgres"
		}
		if _, err := e.ownerStore.pool.Exec(e.ctx, `
			INSERT INTO resource_tool(project_id, connection, name, calls, errors, references_count)
			VALUES($1, $2, $3, $4, $5, 1)
		`, project, conn, fmt.Sprintf("tool-%02d", i), int64(100-i), int64(25-i)); err != nil {
			t.Fatal(err)
		}
	}

	prev := resourceReadsEnabled
	t.Cleanup(func() { resourceReadsEnabled = prev })

	// Rollback: FLEET_RESOURCE_READS=off keeps the legacy history path.
	resourceReadsEnabled = false
	var legacy contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &legacy)
	if legacy.Resources == nil || legacy.Resources.Executions != 0 {
		t.Fatalf("expected legacy fallback with FLEET_RESOURCE_READS=off, got %+v", legacy.Resources)
	}

	// Enabled: reads ready prepared summary, top-20 tools + overflow into Other, and costs + price refs.
	resourceReadsEnabled = true
	var prepared contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &prepared)
	if prepared.Resources == nil || prepared.Resources.Executions != 99 {
		t.Fatalf("expected prepared resources executions=99, got %+v", prepared.Resources)
	}
	if len(prepared.Resources.Tools.ByTool) != 20 {
		t.Fatalf("expected 20 top tools, got %d", len(prepared.Resources.Tools.ByTool))
	}
	if prepared.Resources.Tools.ByTool[0].Name != "tool-01" || deref(prepared.Resources.Tools.ByTool[0].Connection) != "fleet-postgres" {
		t.Fatalf("unexpected top tool: %+v", prepared.Resources.Tools.ByTool[0])
	}
	// Overflow tools 21 (79 calls) + 22 (78 calls) + header other (3) = 160.
	if prepared.Resources.Tools.Other == nil || *prepared.Resources.Tools.Other != 160 {
		t.Fatalf("expected tools.other=160, got %v", prepared.Resources.Tools.Other)
	}
	if len(prepared.Resources.Cost) != 2 {
		t.Fatalf("expected 2 cost figures, got %+v", prepared.Resources.Cost)
	}
	var sawSub, sawUnavail bool
	for _, cf := range prepared.Resources.Cost {
		switch cf.Basis {
		case contract.ResourceBasisSubscription:
			sawSub = deref(cf.Currency) == "USD" && cf.Value != nil && *cf.Value == 12.5 && deref(cf.Note) == subscriptionCostNote && len(cf.Prices) == 1 && cf.Prices[0].Id == "price-1"
		case contract.ResourceBasisUnavailable:
			sawUnavail = cf.Value == nil && cf.Usages != nil && *cf.Usages == 7 && deref(cf.Reason) == unavailableCostReason
		}
	}
	if !sawSub || !sawUnavail {
		t.Fatalf("unexpected cost figures: %+v", prepared.Resources.Cost)
	}

	// Soft-deleting a completed execution via tombstoned_at must enqueue resource_work via resource_capture_execution.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO execution(id, kind, state, project_id) VALUES('tombstone-trigger-exec', 'agent_run', 'succeeded', $1)
	`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `DELETE FROM resource_work WHERE execution_id = 'tombstone-trigger-exec'`); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET tombstoned_at = now() WHERE id = 'tombstone-trigger-exec'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var tombstoneWork int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
		SELECT count(*) FROM resource_work_scope ws JOIN resource_work w USING(work_id)
		WHERE ws.project_id = $1 AND w.execution_id = 'tombstone-trigger-exec'
	`, project).Scan(&tombstoneWork); err != nil {
		t.Fatal(err)
	}
	if tombstoneWork == 0 {
		t.Fatal("expected tombstoned_at update to enqueue resource_work_scope for removal")
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `DELETE FROM resource_work WHERE execution_id = 'tombstone-trigger-exec'`); err != nil {
		t.Fatal(err)
	}

	// Soft-deleted (tombstoned) execution still represented in resource_contribution with zero resource_work rows
	// (simulating a soft delete under the prior functions.sql definition): falls back to legacy, then re-upgrade via
	// applySchemaFiles(functions.sql) queues removal, resourceProcessorPass removes the contribution, and
	// project_context resumes prepared reads with the corrected execution total (100 -> 99).
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO execution(id, kind, state, project_id) VALUES('tombstoned-exec', 'agent_run', 'succeeded', $1)
	`, project); err != nil {
		t.Fatal(err)
	}
	if err := resourceProcessorPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var withLiveExec contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &withLiveExec)
	if withLiveExec.Resources == nil || withLiveExec.Resources.Executions != 100 {
		t.Fatalf("expected prepared executions=100 after adding live execution, got %+v", withLiveExec.Resources)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET tombstoned_at = now() WHERE id = 'tombstoned-exec'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `DELETE FROM resource_work WHERE execution_id = 'tombstoned-exec'`); err != nil {
		t.Fatal(err)
	}
	var pendingScopes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM resource_work_scope WHERE project_id = $1`, project).Scan(&pendingScopes); err != nil {
		t.Fatal(err)
	}
	if pendingScopes != 0 {
		t.Fatalf("expected 0 pending resource_work_scope rows before tombstone check, got %d", pendingScopes)
	}
	var tombstoned contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &tombstoned)
	if tombstoned.Resources == nil || tombstoned.Resources.Executions != 0 {
		t.Fatalf("expected legacy fallback when a tombstoned execution still has a contribution with no pending work, got %+v", tombstoned.Resources)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE schema_file SET sha256 = 'prior-functions-hash' WHERE name = 'functions.sql'`); err != nil {
		t.Fatal(err)
	}
	files, err := schemaFiles()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := e.ownerStore.pool.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = applySchemaFiles(e.ctx, conn.Conn(), files)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
		SELECT count(*) FROM resource_work_scope ws JOIN resource_work w USING(work_id)
		WHERE ws.project_id = $1 AND w.execution_id = 'tombstoned-exec'
	`, project).Scan(&pendingScopes); err != nil {
		t.Fatal(err)
	}
	if pendingScopes == 0 {
		t.Fatal("expected applySchemaFiles(functions.sql) to enqueue removal work for retained tombstoned contribution")
	}
	if err := resourceProcessorPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var remainingContrib int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM resource_contribution WHERE execution_id = 'tombstoned-exec'`).Scan(&remainingContrib); err != nil {
		t.Fatal(err)
	}
	if remainingContrib != 0 {
		t.Fatalf("expected resource processor to remove tombstoned contribution, found %d", remainingContrib)
	}
	var resumed contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &resumed)
	if resumed.Resources == nil || resumed.Resources.Executions != 99 {
		t.Fatalf("expected project_context to resume prepared reads with corrected executions=99, got %+v", resumed.Resources)
	}

	// Pending execution departure: falls back to legacy source-ownership query.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		WITH w AS (
			INSERT INTO resource_work(execution_id, origin) VALUES('departed-exec', 'source') RETURNING work_id
		)
		INSERT INTO resource_work_scope(work_id, project_id) SELECT work_id, $1 FROM w;
	`, project); err != nil {
		t.Fatal(err)
	}
	var departed contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &departed)
	if departed.Resources == nil || departed.Resources.Executions != 0 {
		t.Fatalf("expected legacy fallback when execution departure is pending, got %+v", departed.Resources)
	}
}
