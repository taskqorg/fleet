package main

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement (monthly Runners spend): skipping the receipt duration read leaves every figure RunnerSpend carries
// (runs, tokens, cost, UTC boundaries, restricted visibility, compact receipts without detail) as the full summary
// returns it, and the statement never touches tool_call_telemetry under a custom or a generic plan.
func TestSpendSummarySkipReceiptDurations(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	// Today's partition is the one the retained detail lives in; the month start is its UTC boundary.
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	end := day.Add(24 * time.Hour)
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT set_config('fleet.project_ids','*',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT fleet_tool_call_day($1::timestamptz)`, day); err != nil {
		t.Fatal(err)
	}
	// Receipts: retained detail (fleet, hello-world), compact (no detail), before the month (excluded), at the month
	// start when it is today (included) and the first instant of the next day (excluded).
	for _, r := range []struct {
		id, project string
		at          time.Time
		detail      bool
	}{
		{"dur-a", "fleet", day.Add(time.Minute), true},
		{"dur-b", "hello-world", day.Add(2 * time.Minute), true},
		{"dur-c", "fleet", day.Add(3 * time.Minute), false},
		{"dur-d", "hello-world", day.Add(4 * time.Minute), false},
		{"dur-edge-in", "fleet", day, true},
		{"dur-edge-out", "fleet", end, false},
		{"dur-before", "fleet", month.Add(-time.Nanosecond), false},
	} {
		if _, err := tx.Exec(e.ctx, `INSERT INTO tool_call_receipt(id,project_id,connection,tool,started_at) VALUES ($1,$2,'invented-conn','invented-tool',$3)`, r.id, r.project, r.at); err != nil {
			t.Fatal(err)
		}
		if r.detail && r.at.Before(end) && !r.at.Before(day) {
			if _, err := tx.Exec(e.ctx, `INSERT INTO tool_call_telemetry(id,started_at,project_id,system_actor,seq,ended_at,wall_ms,payload) VALUES ($1,$2,$3,'invented',1,$2,250,'{}')`, r.id, r.at, r.project); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, project_id, host_id, started_at, ended_at, config_ref, data)
		VALUES ('dur-run', 'agent_run', 'succeeded', 'fleet', 'h1', $1, $1, '{}', '{}'),
		       ('dur-hid', 'agent_run', 'succeeded', 'hello-world', 'h1', $1, $1, '{}', '{}')`, day.Add(time.Hour))
	lifecycleSQL(t, e, `INSERT INTO execution_spend (execution_id, project_id, started_at, kind, state, purpose, tokens_input, tokens_output, cost_currency, cost_basis, cost_value, cost_unpriced, host_id)
		VALUES ('dur-run', 'fleet', $1, 'agent_run', 'succeeded', 'task', 5, 6, 'USD', 'estimated', 2, 0, 'h1'),
		       ('dur-hid', 'hello-world', $1, 'agent_run', 'succeeded', 'task', 7, 8, NULL, NULL, NULL, 1, 'h1')
		ON CONFLICT (execution_id) DO UPDATE SET stale=false`, day.Add(time.Hour))

	include := contract.SystemActivityInclude
	req := &contract.SpendSummaryRequest{By: contract.SpendGroupByHost, System: &include, Window: contract.AnalyticsWindow{
		From: jsonBytes(month.Format(time.RFC3339)), To: jsonBytes(end.Format(time.RFC3339))}}
	// Same figures as RunnerSpend: key, runs, tokens, cost. ActiveMs is the only thing the skip may change.
	runnerFigures := func(r contract.SpendSummaryReply) (out [][]any) {
		for _, row := range r.Rows {
			out = append(out, []any{row.Key, row.Runs, row.Tokens, row.Cost})
		}
		return out
	}
	for name, person := range map[string]*Person{
		"owner":      {Email: testOwnerEmail, Owner: true},
		"restricted": {Email: "scoped@trial.test", Grants: []personGrant{{Kind: "project", ID: "hello-world"}}},
	} {
		var full, lean contract.SpendSummaryReply
		if err := e.appStore.Read(e.ctx, scopedRequest(e.ctx, e.app, person), func(q *Request) (err error) {
			if full, err = spendSummaryRead(q, req, false, false); err != nil {
				return err
			}
			lean, err = spendSummaryRead(q, req, false, true)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(full.Rows) == 0 || !reflect.DeepEqual(runnerFigures(full), runnerFigures(lean)) {
			t.Fatalf("%s: full %v differs from lean %v", name, runnerFigures(full), runnerFigures(lean))
		}
		var coordinator *contract.SpendRow
		for i := range lean.Rows {
			if lean.Rows[i].Key == "@coordinator" {
				coordinator = &lean.Rows[i]
			}
		}
		want := int64(5) // dur-a, dur-b, dur-c, dur-d, dur-edge-in
		if name == "restricted" {
			want = 2 // dur-b, dur-d
		}
		if coordinator == nil || coordinator.Runs != want {
			t.Fatalf("%s: coordinator row %+v, want %d receipts", name, coordinator, want)
		}
		fm, lm := full.Totals.Measures, lean.Totals.Measures
		if !reflect.DeepEqual(full.Totals.Cost, lean.Totals.Cost) || len(fm) != len(lm) {
			t.Fatalf("%s: totals differ: full %+v lean %+v", name, full.Totals, lean.Totals)
		}
		for k, v := range fm {
			if k != "active_ms" && !reflect.DeepEqual(v, lm[k]) {
				t.Fatalf("%s: measure %s full %+v lean %+v", name, k, v, lm[k])
			}
		}
		if name == "owner" && reflect.DeepEqual(fm["active_ms"], lm["active_ms"]) {
			t.Fatalf("owner: the skip kept the receipt durations: %+v", lm["active_ms"])
		}
	}

	// The statement itself: under a custom and a generic plan the skipped statement executes no scan of the
	// telemetry partitions, the full one does.
	generated, err := os.ReadFile("db/analytics.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	_, tail, ok := strings.Cut(string(generated), "const analyticsSpendSummary = `")
	if !ok {
		t.Fatal("missing generated analyticsSpendSummary")
	}
	statement, _, _ := strings.Cut(tail, "`")
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		for _, skip := range []bool{true, false} {
			var plan string
			if err := e.appStore.Write(e.ctx, scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true}), []string{GLOBAL}, func(q *Request) error {
				if _, err := q.tx.Exec(q.ctx(), "SET LOCAL plan_cache_mode="+mode); err != nil {
					return err
				}
				if _, err := q.tx.Exec(q.ctx(), "PREPARE spend_dur AS "+statement); err != nil {
					return err
				}
				defer func() { _, _ = q.tx.Exec(q.ctx(), "DEALLOCATE spend_dur") }()
				rows, err := q.tx.Query(q.ctx(), fmt.Sprintf("EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) EXECUTE spend_dur(false,false,NULL,'%s','host','%s',NULL,NULL,false,NULL,false,'include',false,false,%v)",
					month.Format(time.RFC3339), end.Format(time.RFC3339), skip))
				if err != nil {
					return err
				}
				defer rows.Close()
				var b strings.Builder
				for rows.Next() {
					var line string
					if err := rows.Scan(&line); err != nil {
						return err
					}
					b.WriteString(line + "\n")
				}
				plan = b.String()
				return rows.Err()
			}); err != nil {
				t.Fatalf("%s skip=%v: %v", mode, skip, err)
			}
			read := false
			for _, line := range strings.Split(plan, "\n") {
				if strings.Contains(line, "on tool_call_telemetry") && !strings.Contains(line, "never executed") {
					read = true
				}
			}
			if read == skip {
				t.Fatalf("%s skip=%v: telemetry read=%v\n%s", mode, skip, read, plan)
			}
		}
	}
}
