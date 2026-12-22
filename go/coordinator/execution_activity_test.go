package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Requirement: SilentNativeTurns (1h stop) and RulesStuckExecutions (30m stuck rule) share fleet_run_activity,
// keep identical clocks for old cases, count ACP thought deltas, exclude protocol.write/limit_reading/steer.result/resource.observation,
// and an open action does not delay the 1-hour stop.
func TestFleetRunActivitySharedStallRules(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	old := now.Add(-2 * time.Hour)
	recent := now.Add(-5 * time.Minute)
	const host = "windows"
	e.registerHost(t, host)

	cases := []struct {
		id         string
		kind       string
		delta      bool
		eventType  string
		eventAt    time.Time
		payload    string
		wantSilent bool
		wantStuck  bool
	}{
		{
			id: "recent-item", kind: "agent_run", delta: false, eventType: "item.completed", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"evaluate","state":"completed"}]}}}`,
			wantSilent: false, wantStuck: false,
		},
		{
			id: "old-item", kind: "agent_run", delta: false, eventType: "item.completed", eventAt: old,
			payload:    `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"evaluate","state":"completed"}]}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-limit-reading", kind: "agent_run", delta: false, eventType: "limit_reading", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-steer-result", kind: "agent_run", delta: false, eventType: "steer.result", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-protocol-write", kind: "agent_run", delta: false, eventType: "protocol.write", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-resource-obs", kind: "agent_run", delta: false, eventType: "resource.observation", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-worktree-obs", kind: "agent_run", delta: false, eventType: "worktree.observation", eventAt: recent,
			payload:    `{"data":{"dirty":true}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "recent-acp-thought-delta", kind: "agent_run", delta: true, eventType: "acp.update", eventAt: recent,
			payload:    `{"data":{"fleetNormalized":{"deltaOf":"reasoning:1"},"update":{"sessionUpdate":"agent_thought_chunk"}}}`,
			wantSilent: false, wantStuck: false,
		},
		{
			id: "old-open-action-no-delay", kind: "agent_run", delta: false, eventType: "acp.update", eventAt: old,
			payload:    `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"Bash","state":"running"}]},"update":{"sessionUpdate":"tool_call"}}}`,
			wantSilent: true, wantStuck: true,
		},
		{
			id: "host-job-recent-readiness", kind: "host_job", delta: false, eventType: "readiness", eventAt: recent,
			payload:    `{"data":{"checks":[]}}`,
			wantSilent: false, wantStuck: false,
		},
		{
			id: "host-job-only-resource-obs", kind: "host_job", delta: false, eventType: "resource.observation", eventAt: recent,
			payload:    `{"data":{}}`,
			wantSilent: false, wantStuck: true,
		},
	}

	activeIDs := make([]string, 0, len(cases))
	for _, tc := range cases {
		activeIDs = append(activeIDs, tc.id)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, $2::execution_kind, 'running', 'confirmed', 'specq', $3, 'codex', $4, $5, '{}')`,
			tc.id, tc.kind, host, old, now)
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES ($1, $2, 'specq', $3, $4, 1, $5, $5, $6::jsonb)`,
			"ev-"+tc.id, tc.id, tc.delta, tc.eventType, tc.eventAt, tc.payload)
	}
	lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload)
		VALUES ($1, $2, jsonb_build_object('activeExecutions', $3::jsonb))
		ON CONFLICT (id) DO UPDATE SET last_seen_at = excluded.last_seen_at, payload = excluded.payload`,
		host, now, string(jsonBytes(activeIDs)))

	cutoff := now.Add(-time.Hour)
	silentSet := map[string]bool{}
	stuckSet := map[string]bool{}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		silent, err := q.db().SilentNativeTurns(q.ctx(), db.SilentNativeTurnsParams{Cutoff: tsOf(&cutoff)})
		if err != nil {
			return err
		}
		for _, r := range silent {
			silentSet[r.ID] = true
		}
		stuck, err := q.db().RulesStuckExecutions(q.ctx(), (30 * time.Minute).Seconds())
		if err != nil {
			return err
		}
		for _, r := range stuck {
			if r.Idle >= (30 * time.Minute).Seconds() {
				stuckSet[r.ID] = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		if silentSet[tc.id] != tc.wantSilent {
			t.Errorf("%s: SilentNativeTurns = %v, want %v", tc.id, silentSet[tc.id], tc.wantSilent)
		}
		if stuckSet[tc.id] != tc.wantStuck {
			t.Errorf("%s: RulesStuckExecutions = %v, want %v", tc.id, stuckSet[tc.id], tc.wantStuck)
		}
	}
}

// Requirement: the activity read query uses the event_execution index.
func TestExecutionActivityQueryUsesEventExecutionIndex(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, started_at, data)
		VALUES ('target-exec', 'agent_run', 'running', 'confirmed', 'specq', $1, '{}')`, now)
	// Populate enough events across other executions so the planner chooses the event_execution index over a seq scan.
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, started_at, data)
		SELECT 'other-exec-' || g, 'agent_run', 'succeeded', 'confirmed', 'specq', $1, '{}'
		FROM generate_series(0, 49) g`, now)
	lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, project_id, delta, type, event_seq, at, updated_at, payload)
		SELECT 'filler-' || g, 'other-exec-' || (g % 50), 'specq', false, 'item.completed', g, $1, $1,
			'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"read","state":"completed"}]}}}'::jsonb
		FROM generate_series(1, 500) g`, now)
	lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, project_id, delta, type, event_seq, at, updated_at, payload)
		VALUES ('target-ev-1', 'target-exec', 'specq', false, 'item.completed', 1, $1, $1,
			'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"evaluate","state":"completed"}]}}}'::jsonb)`, now)
	lifecycleSQL(t, e, `ANALYZE event`)

	rows, err := e.ownerStore.pool.Query(e.ctx, `EXPLAIN (FORMAT TEXT)
		SELECT
			ev.seq,
			coalesce(ev.event_seq, 0)::bigint AS event_seq,
			ev.delta,
			coalesce(ev.type, '')::text AS type,
			coalesce(ev.at, ev.updated_at)::timestamptz AS at,
			coalesce(ev.payload->'data'->'update'->>'sessionUpdate', '')::text AS acp_update,
			coalesce(ev.payload->'data'->'update'->>'toolCallId', '')::text AS acp_tool_call_id,
			coalesce(ev.payload->'data'->'item'->>'type', '')::text AS item_type,
			coalesce(
				nullif(ev.payload->'data'->'update'->>'title', ''),
				nullif(ev.payload->'data'->'update'->>'name', ''),
				(
					SELECT c->>'name'
					FROM jsonb_array_elements(
						CASE
							WHEN jsonb_typeof(ev.payload->'data'->'message'->'content') = 'array' THEN ev.payload->'data'->'message'->'content'
							WHEN jsonb_typeof(ev.payload->'data'->'content') = 'array' THEN ev.payload->'data'->'content'
							ELSE '[]'::jsonb
						END
					) WITH ORDINALITY AS t(c, ord)
					WHERE c->>'type' = 'tool_use' AND coalesce(c->>'name', '') <> ''
					ORDER BY ord DESC
					LIMIT 1
				),
				''
			)::text AS in_flight_tool,
			coalesce((
				SELECT jsonb_agg(jsonb_build_object(
					'kind', coalesce(b->>'kind', ''),
					'name', coalesce(b->>'name', ''),
					'state', coalesce(b->>'state', '')
				))
				FROM jsonb_array_elements(
					CASE WHEN jsonb_typeof(ev.payload->'data'->'fleetNormalized'->'blocks') = 'array'
						THEN ev.payload->'data'->'fleetNormalized'->'blocks'
						ELSE '[]'::jsonb END
				) AS b
			), '[]'::jsonb)::jsonb AS blocks
		FROM event ev
		WHERE ev.execution_id = $1 AND fleet_run_activity(ev.type, ev.delta, ev.payload)
		ORDER BY ev.seq ASC`, "target-exec")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "event_execution") {
		t.Fatalf("expected query plan to use event_execution index, got:\n%s", plan.String())
	}
}
