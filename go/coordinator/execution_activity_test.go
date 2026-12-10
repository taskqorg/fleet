package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: execution_status reports harness-agnostic run activity from event rows and host_observation,
// replaying the eca68325 mid-run event shape (182 evaluate, 54 navigate, 40 artifact_save).
// Risk: coordinators mistake an active tool-calling run for '0 tool calls' or 'stalled'.
func TestExecutionStatusActivityReplayECA68325(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-20 * time.Minute)
	lastToolAt := now.Add(-15 * time.Second)
	noiseAt := now.Add(-2 * time.Second)

	const (
		host = "windows"
		sess = "eca68325-sess"
		exec = "eca68325-replay"
	)
	e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
		VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'codex', $4, $5, '{}')`,
		exec, sess, host, started, now)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload)
		VALUES ($1, $2, jsonb_build_object('activeExecutions', jsonb_build_array($3::text)))
		ON CONFLICT (id) DO UPDATE SET last_seen_at = excluded.last_seen_at, payload = excluded.payload`,
		host, now, exec)

	// Replay eca68325 tool events: 166 completed + 16 failed evaluate (182), 54 navigate, 40 artifact_save.
	seq := 1
	insertTool := func(name, state string, count int, base time.Time) {
		for i := range count {
			at := base.Add(time.Duration(i) * time.Millisecond)
			payload := fmt.Sprintf(`{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":%q,"state":%q}]},"item":{"type":"mcpToolCall"}}}`, name, state)
			lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
				VALUES ($1, $2, $3, 'specq', false, 'item.completed', $4, $5, $5, $6::jsonb)`,
				fmt.Sprintf("%s-ev-%d", exec, seq), exec, sess, seq, at, payload)
			seq++
		}
	}
	insertTool("evaluate", "completed", 166, started.Add(time.Minute))
	insertTool("evaluate", "failed", 16, started.Add(5*time.Minute))
	insertTool("navigate", "completed", 54, started.Add(10*time.Minute))
	insertTool("artifact_save", "completed", 40, lastToolAt.Add(-39*time.Millisecond))

	// Excluded noise events AFTER lastToolAt must not move lastAgentActivityAt or lastAction.
	for _, noise := range []struct {
		typ     string
		payload string
	}{
		{"protocol.write", `{"data":{"fleetNormalized":{}}}`},
		{"limit_reading", `{"data":{"fleetNormalized":{}}}`},
		{"steer.result", `{"data":{"fleetNormalized":{}}}`},
		{"resource.observation", `{"data":{"fleetNormalized":{}}}`},
		{"worktree.observation", `{"data":{"dirty":true}}`},
	} {
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES ($1, $2, $3, 'specq', false, $4, $5, $6, $6, $7::jsonb)`,
			fmt.Sprintf("%s-ev-%d", exec, seq), exec, sess, noise.typ, seq, noiseAt, noise.payload)
		seq++
	}

	var reply contract.ExecutionStatusReply
	e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)

	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	rawStr := string(raw)
	for _, forbidden := range []string{"0 tool calls", "toolCalls", "stalled", "wait_or_steer"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("execution_status reply must not contain %q; got %s", forbidden, rawStr)
		}
	}

	if reply.Next != "execution_status" {
		t.Fatalf("next = %q, want execution_status", reply.Next)
	}
	if reply.RecheckAfter == nil {
		t.Fatal("expected absolute recheckAfter for running execution")
	}
	if _, err := time.Parse(time.RFC3339, *reply.RecheckAfter); err != nil {
		t.Fatalf("recheckAfter %q is not RFC 3339: %v", *reply.RecheckAfter, err)
	}
	if reply.StalledProblem != nil {
		t.Fatalf("stalledProblem = %+v, want nil", reply.StalledProblem)
	}
	if reply.Activity == nil {
		t.Fatal("expected activity object")
	}
	act := reply.Activity

	// lastAgentActivityAt matches lastToolAt (not noiseAt).
	if act.LastAgentActivityAt.Missing != nil || deref(act.LastAgentActivityAt.Source) != "event rows" {
		t.Fatalf("lastAgentActivityAt = %+v", act.LastAgentActivityAt)
	}
	var gotActivityTS string
	if err := json.Unmarshal(act.LastAgentActivityAt.Value, &gotActivityTS); err != nil {
		t.Fatal(err)
	}
	if gotActivityTS != lastToolAt.Format(time.RFC3339) {
		t.Fatalf("lastAgentActivityAt.value = %q, want %q (noise events must be excluded)", gotActivityTS, lastToolAt.Format(time.RFC3339))
	}

	// lastDeltaAt is missing with a reason on codex.
	if act.LastDeltaAt.Missing == nil || *act.LastDeltaAt.Missing == "" {
		t.Fatalf("codex lastDeltaAt should report missing with reason, got %+v", act.LastDeltaAt)
	}

	// quietMs is wrapped in {value, at, source} and reflects ~15s since lastToolAt (not ~2s since noiseAt).
	if act.QuietMs.Missing != nil || deref(act.QuietMs.Source) != "event rows" {
		t.Fatalf("quietMs = %+v", act.QuietMs)
	}
	var quietMs int64
	if err := json.Unmarshal(act.QuietMs.Value, &quietMs); err != nil {
		t.Fatal(err)
	}
	if quietMs < 10_000 {
		t.Fatalf("quietMs = %d, want >= 10000 (computed from agent activity, not excluded noise)", quietMs)
	}

	// lastAction is tool artifact_save.
	if act.LastAction.Missing != nil {
		t.Fatalf("lastAction missing: %+v", act.LastAction)
	}
	var lastAction contract.ExecutionActivityAction
	if err := json.Unmarshal(act.LastAction.Value, &lastAction); err != nil {
		t.Fatal(err)
	}
	if lastAction.Type != "tool" || lastAction.Name != "artifact_save" {
		t.Fatalf("lastAction = %+v, want {tool artifact_save}", lastAction)
	}

	// toolsCompletedThisRun has 182 evaluate, 54 navigate, 40 artifact_save and source "event rows".
	if act.ToolsCompletedThisRun.Missing != nil || deref(act.ToolsCompletedThisRun.Source) != "event rows" {
		t.Fatalf("toolsCompletedThisRun = %+v", act.ToolsCompletedThisRun)
	}
	var tools contract.ExecutionActivityTools
	if err := json.Unmarshal(act.ToolsCompletedThisRun.Value, &tools); err != nil {
		t.Fatal(err)
	}
	if tools.Total != 276 || tools.ByName["evaluate"] != 182 || tools.ByName["navigate"] != 54 || tools.ByName["artifact_save"] != 40 {
		t.Fatalf("toolsCompletedThisRun = %+v, want total=276 evaluate=182 navigate=54 artifact_save=40", tools)
	}

	// processAlive is true from host_observation.
	if act.ProcessAlive.Missing != nil || deref(act.ProcessAlive.Source) != "host_observation" {
		t.Fatalf("processAlive = %+v", act.ProcessAlive)
	}
	var alive bool
	if err := json.Unmarshal(act.ProcessAlive.Value, &alive); err != nil || !alive {
		t.Fatalf("processAlive.value = %s (%v), want true", string(act.ProcessAlive.Value), err)
	}

	// coverage matches codex static table entry.
	var cov contract.ExecutionActivityCoverage
	if err := json.Unmarshal(act.Coverage.Value, &cov); err != nil {
		t.Fatal(err)
	}
	if cov.Harness != "codex" || cov.InFlightActions || cov.ModelStream || cov.Summary != "completed items only" {
		t.Fatalf("coverage = %+v", cov)
	}
}

// Requirement: quiet runs with an open inactivity/stuck Problem cite it; ACP thought deltas populate lastDeltaAt;
// missing host observations or unknown harnesses report {missing: reason}, never a bare 0.
func TestExecutionStatusActivityQuietProblemAndHarnesses(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-90 * time.Minute)
	const host = "pds18-native"
	e.registerHost(t, host)

	t.Run("quiet run with open inactivity problem cites it", func(t *testing.T) {
		const sess, exec = "quiet-sess", "quiet-exec"
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'claude', $4, $5, '{}')`,
			exec, sess, host, old, now)
		lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload)
			VALUES ($1, $2, jsonb_build_object('activeExecutions', jsonb_build_array($3::text)))
			ON CONFLICT (id) DO UPDATE SET last_seen_at = excluded.last_seen_at, payload = excluded.payload`,
			host, now, exec)
		lifecycleSQL(t, e, `INSERT INTO problem(id, cause, source, rule, project_id, text, data, state, phase, note, work, opened_at, seen_at, phase_at)
			VALUES ('prob-quiet-1', $1, 'agent-liveness', 'native_inactivity', 'specq', 'Agent run quiet-exec had no native event for 1h0m0s.', '{}', 'open', 'new', '', '', $2, $2, $2)`,
			"problem:agent-inactivity:"+exec, now)

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)

		if reply.Next != "problem_get" {
			t.Fatalf("next = %q, want problem_get", reply.Next)
		}
		if reply.RecheckAfter == nil {
			t.Fatal("expected recheckAfter on running execution with problem")
		}
		if reply.StalledProblem == nil || reply.StalledProblem.Id != "prob-quiet-1" || reply.StalledProblem.Cause != "problem:agent-inactivity:"+exec {
			t.Fatalf("stalledProblem = %+v, want prob-quiet-1", reply.StalledProblem)
		}
		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		if act.LastAgentActivityAt.Missing == nil || act.QuietMs.Missing == nil || act.LastAction.Missing == nil {
			t.Fatalf("expected missing signals for run with no activity events: %+v", act)
		}
		if act.LastDeltaAt.Missing == nil || !strings.Contains(*act.LastDeltaAt.Missing, "model stream") {
			t.Fatalf("claude lastDeltaAt = %+v, want missing reason about model stream", act.LastDeltaAt)
		}
		var cov contract.ExecutionActivityCoverage
		if err := json.Unmarshal(act.Coverage.Value, &cov); err != nil {
			t.Fatal(err)
		}
		if cov.Harness != "claude" || !cov.InFlightActions || cov.ModelStream {
			t.Fatalf("claude coverage = %+v", cov)
		}
	})

	t.Run("ACP thought delta updates lastDeltaAt and lastAgentActivityAt", func(t *testing.T) {
		const sess, exec = "acp-sess", "acp-exec"
		deltaAt := now.Add(-5 * time.Second)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES ('acp-delta-1', $1, $2, 'specq', true, 'acp.update', 1, $3, $3,
				'{"data":{"fleetNormalized":{"deltaOf":"reasoning:1","blocks":[{"kind":"reasoning","markdown":"checking"}]},"update":{"sessionUpdate":"agent_thought_chunk"}}}'::jsonb)`,
			exec, sess, deltaAt)

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)

		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		var gotDelta, gotActivity string
		if err := json.Unmarshal(act.LastDeltaAt.Value, &gotDelta); err != nil || gotDelta != deltaAt.Format(time.RFC3339) {
			t.Fatalf("lastDeltaAt = %+v (%v), want %s", act.LastDeltaAt, err, deltaAt.Format(time.RFC3339))
		}
		if err := json.Unmarshal(act.LastAgentActivityAt.Value, &gotActivity); err != nil || gotActivity != deltaAt.Format(time.RFC3339) {
			t.Fatalf("lastAgentActivityAt = %+v (%v), want %s", act.LastAgentActivityAt, err, deltaAt.Format(time.RFC3339))
		}
		var action contract.ExecutionActivityAction
		if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "acp.update" || action.Name != "agent_thought_chunk" {
			t.Fatalf("lastAction = %+v (%v)", act.LastAction, err)
		}
		var cov contract.ExecutionActivityCoverage
		if err := json.Unmarshal(act.Coverage.Value, &cov); err != nil || !cov.InFlightActions || !cov.ModelStream {
			t.Fatalf("antigravity coverage = %+v (%v)", cov, err)
		}
	})

	t.Run("missing host observation and unknown harness report missing with reason", func(t *testing.T) {
		const sess, exec = "miss-sess", "miss-exec"
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', 'unobserved-host', 'future-harness', $3, '{}')`,
			exec, sess, now.Add(-time.Minute))

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)

		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		if act.ProcessAlive.Missing == nil || *act.ProcessAlive.Missing == "" {
			t.Fatalf("processAlive = %+v, want missing with reason", act.ProcessAlive)
		}
		if act.Coverage.Missing == nil || !strings.Contains(*act.Coverage.Missing, "future-harness") {
			t.Fatalf("coverage = %+v, want missing with unknown harness reason", act.Coverage)
		}
	})

	t.Run("restricted caller does not see hidden stall problem", func(t *testing.T) {
		const sess, exec = "rls-sess", "rls-exec"
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'codex', $4, $5, '{}')`,
			exec, sess, host, old, now)
		// Problem has NULL project_id (system-scoped), so a specq-only caller cannot read it via problem_get.
		lifecycleSQL(t, e, `INSERT INTO problem(id, cause, source, rule, project_id, text, data, state, phase, note, work, opened_at, seen_at, phase_at)
			VALUES ('prob-rls-hidden', $1, 'agent-liveness', 'native_inactivity', NULL, 'Hidden system-scoped problem', '{}', 'open', 'new', '', '', $2, $2, $2)`,
			"problem:agent-inactivity:"+exec, now)
		lifecycleSQL(t, e, `INSERT INTO person_grant(email, object_kind, object_id) VALUES ('member@trial.test', 'project', 'specq') ON CONFLICT DO NOTHING`)
		e.app.refreshPeople(e.ctx)
		restricted := e.ownerHeaders()
		restricted["X-Fleet-Person"] = "member@trial.test"

		var limitedReply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, restricted, &limitedReply)
		if limitedReply.StalledProblem != nil {
			t.Fatalf("restricted caller saw hidden stall problem: %+v", limitedReply.StalledProblem)
		}
		if limitedReply.Next != "execution_status" {
			t.Fatalf("restricted caller next = %q, want execution_status", limitedReply.Next)
		}

		var ownerReply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &ownerReply)
		if ownerReply.StalledProblem == nil || ownerReply.StalledProblem.Id != "prob-rls-hidden" {
			t.Fatalf("owner stalledProblem = %+v, want prob-rls-hidden", ownerReply.StalledProblem)
		}
		if ownerReply.Next != "problem_get" {
			t.Fatalf("owner next = %q, want problem_get", ownerReply.Next)
		}
	})

	t.Run("lastDeltaAt survives ACP stream compaction and status-only tool_call_update resolves tool name", func(t *testing.T) {
		const sess, exec = "acp-compact-sess", "acp-compact-exec"
		deltaAt := now.Add(-12 * time.Second)
		closeAt := now.Add(-6 * time.Second)
		updateAt := now.Add(-3 * time.Second)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES ('acp-c-delta-1', $1, $2, 'specq', true, 'acp.update', 1, $3, $3,
				'{"data":{"fleetNormalized":{"deltaOf":"reasoning:1","blocks":[{"kind":"reasoning","markdown":"thinking"}]},"update":{"sessionUpdate":"agent_thought_chunk"}}}'::jsonb),
				('acp-c-close-2', $1, $2, 'specq', false, 'acp.update', 2, $4, $4,
				'{"data":{"fleetNormalized":{"closes":["reasoning:1"],"blocks":[{"kind":"reasoning","markdown":"thinking"}]},"update":{"sessionUpdate":"tool_call","toolCallId":"tc-1","title":"read_file"}}}'::jsonb),
				('acp-c-upd-3', $1, $2, 'specq', false, 'acp.update', 3, $5, $5,
				'{"data":{"fleetNormalized":{"blocks":[]},"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"in_progress"}}}'::jsonb)`,
			exec, sess, deltaAt, closeAt, updateAt)
		if err := e.app.store.Write(e.ctx, nil, []string{"execution:" + exec}, func(q *Request) error {
			return cleanupClosedDeltas(q, exec)
		}); err != nil {
			t.Fatal(err)
		}

		var remainingDeltas int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM event WHERE execution_id = $1 AND delta`, exec).Scan(&remainingDeltas); err != nil || remainingDeltas != 0 {
			t.Fatalf("expected closed deltas deleted from event, got %d (%v)", remainingDeltas, err)
		}

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		var gotDelta string
		if err := json.Unmarshal(act.LastDeltaAt.Value, &gotDelta); err != nil || gotDelta != deltaAt.Format(time.RFC3339) {
			t.Fatalf("lastDeltaAt after compaction = %+v (%v), want %s", act.LastDeltaAt, err, deltaAt.Format(time.RFC3339))
		}
		var action contract.ExecutionActivityAction
		if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "tool" || action.Name != "read_file" {
			t.Fatalf("in-flight ACP status-only update lastAction = %+v (%v), want {tool read_file}", act.LastAction, err)
		}
	})

	t.Run("compacted delta closed by excluded protocol.write keeps activity, lastAction and stall clocks fresh", func(t *testing.T) {
		const sess, exec = "acp-excl-sess", "acp-excl-exec"
		// Put host event.at (65m old) and coordinator updated_at (5m ago) on opposite sides of the 1h/30m cutoffs.
		deltaHostAt := now.Add(-65 * time.Minute)
		deltaUpdatedAt := now.Add(-5 * time.Minute)
		closeAt := now.Add(-4 * time.Minute)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, old, now)
		lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload)
			VALUES ($1, $2, jsonb_build_object('activeExecutions', jsonb_build_array($3::text)))
			ON CONFLICT (id) DO UPDATE SET last_seen_at = excluded.last_seen_at, payload = excluded.payload`,
			host, now, exec)
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES ('acp-ex-delta-1', $1, $2, 'specq', true, 'acp.update', 1, $3, $4,
				'{"data":{"fleetNormalized":{"deltaOf":"reasoning:1","blocks":[{"kind":"reasoning","markdown":"thinking"}]},"update":{"sessionUpdate":"agent_thought_chunk"}}}'::jsonb),
				('acp-ex-close-2', $1, $2, 'specq', false, 'protocol.write', 2, $5, $5,
				'{"data":{"fleetNormalized":{"closes":["reasoning:1"]}}}'::jsonb)`,
			exec, sess, deltaHostAt, deltaUpdatedAt, closeAt)

		assertConsistent := func(stage string) {
			t.Helper()
			var reply contract.ExecutionStatusReply
			e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
			act := reply.Activity
			if act == nil {
				t.Fatalf("%s: expected activity", stage)
			}
			var gotDelta, gotActivity string
			if err := json.Unmarshal(act.LastDeltaAt.Value, &gotDelta); err != nil || gotDelta != deltaHostAt.Format(time.RFC3339) {
				t.Fatalf("%s: lastDeltaAt = %+v (%v), want %s", stage, act.LastDeltaAt, err, deltaHostAt.Format(time.RFC3339))
			}
			if err := json.Unmarshal(act.LastAgentActivityAt.Value, &gotActivity); err != nil || gotActivity != deltaHostAt.Format(time.RFC3339) {
				t.Fatalf("%s: lastAgentActivityAt = %+v (%v), want %s", stage, act.LastAgentActivityAt, err, deltaHostAt.Format(time.RFC3339))
			}
			if act.QuietMs.Missing != nil {
				t.Fatalf("%s: quietMs missing: %+v", stage, act.QuietMs)
			}
			var action contract.ExecutionActivityAction
			if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "acp.update" || action.Name != "agent_thought_chunk" {
				t.Fatalf("%s: lastAction = %+v (%v), want {acp.update agent_thought_chunk}", stage, act.LastAction, err)
			}

			cutoff := now.Add(-time.Hour)
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				silent, err := q.db().SilentNativeTurns(q.ctx(), db.SilentNativeTurnsParams{Cutoff: tsOf(&cutoff), ID: ptr(exec)})
				if err != nil {
					return err
				}
				if len(silent) != 0 {
					t.Fatalf("%s: SilentNativeTurns flagged run despite recent updated_at: %+v", stage, silent)
				}
				stuck, err := q.db().RulesStuckExecutions(q.ctx(), (30 * time.Minute).Seconds())
				if err != nil {
					return err
				}
				for _, s := range stuck {
					if s.ID == exec && s.Idle >= (30*time.Minute).Seconds() {
						t.Fatalf("%s: RulesStuckExecutions flagged run despite recent updated_at: idle=%v", stage, s.Idle)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}

		assertConsistent("before compaction")
		if err := e.app.store.Write(e.ctx, nil, []string{"execution:" + exec}, func(q *Request) error {
			return cleanupClosedDeltas(q, exec)
		}); err != nil {
			t.Fatal(err)
		}
		assertConsistent("after compaction")
	})

	t.Run("step_update text delta and same-millisecond tool-then-delta keep lastAction across compaction", func(t *testing.T) {
		const sess, exec = "acp-step-sess", "acp-step-exec"
		sameAt := now.Add(-10 * time.Second)
		closeAt := now.Add(-5 * time.Second)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		// Event 1: tool event at sameAt. Event 2: step_update.text_delta (type "unknown", no sessionUpdate, normalized text block) at the exact same millisecond.
		// Event 3: excluded protocol.write closing the text stream.
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES
			('step-tool-1', $1, $2, 'specq', false, 'acp.update', 1, $3, $3,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"Read","state":"completed"}]},"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed"}}}'::jsonb),
			('step-delta-2', $1, $2, 'specq', true, 'unknown', 2, $3, $3,
				'{"data":{"fleetNormalized":{"deltaOf":"text:1","blocks":[{"kind":"text","markdown":"done"}]},"stepUpdate":{"textDelta":"done"}}}'::jsonb),
			('step-close-3', $1, $2, 'specq', false, 'protocol.write', 3, $4, $4,
				'{"data":{"fleetNormalized":{"closes":["text:1"]}}}'::jsonb)`,
			exec, sess, sameAt, closeAt)

		assertStep := func(stage string) {
			t.Helper()
			var reply contract.ExecutionStatusReply
			e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
			act := reply.Activity
			if act == nil {
				t.Fatalf("%s: expected activity", stage)
			}
			var action contract.ExecutionActivityAction
			if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "unknown" || action.Name != "text" {
				t.Fatalf("%s: lastAction = %+v (%v), want {unknown text}", stage, act.LastAction, err)
			}
		}

		assertStep("before compaction")
		if err := e.app.store.Write(e.ctx, nil, []string{"execution:" + exec}, func(q *Request) error {
			return cleanupClosedDeltas(q, exec)
		}); err != nil {
			t.Fatal(err)
		}
		assertStep("after compaction")
	})

	t.Run("out-of-order insertion, backward clock across deltas, and unconfirmed running recheckAfter", func(t *testing.T) {
		const sess, exec = "acp-ooo-sess", "acp-ooo-exec"
		tLater := now.Add(-8 * time.Second)
		tEarlier := now.Add(-15 * time.Second)
		closeAt := now.Add(-4 * time.Second)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'unconfirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		// Insert event_seq=3 (delta, backward clock tEarlier) BEFORE event_seq=2 (delta, tLater) BEFORE event_seq=1 (tool, tLater).
		// Highest event_seq is 3 (agent_thought_chunk), while max timestamp across deltas is tLater (from event_seq=2).
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES
			('ooo-delta-3', $1, $2, 'specq', true, 'acp.update', 3, $3, $3,
				'{"data":{"fleetNormalized":{"deltaOf":"reasoning:1","blocks":[{"kind":"reasoning","markdown":"second"}]},"update":{"sessionUpdate":"agent_thought_chunk"}}}'::jsonb),
			('ooo-delta-2', $1, $2, 'specq', true, 'acp.update', 2, $4, $4,
				'{"data":{"fleetNormalized":{"deltaOf":"reasoning:1","blocks":[{"kind":"reasoning","markdown":"first"}]},"update":{"sessionUpdate":"agent_thought_chunk"}}}'::jsonb),
			('ooo-tool-1', $1, $2, 'specq', false, 'acp.update', 1, $4, $4,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"Read","state":"completed"}]},"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-1","status":"completed"}}}'::jsonb),
			('ooo-close-4', $1, $2, 'specq', false, 'protocol.write', 4, $5, $5,
				'{"data":{"fleetNormalized":{"closes":["reasoning:1"]}}}'::jsonb)`,
			exec, sess, tEarlier, tLater, closeAt)

		assertOOO := func(stage string) {
			t.Helper()
			var reply contract.ExecutionStatusReply
			e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
			if reply.Next != "session_fork" {
				t.Fatalf("%s: unconfirmed next = %q, want session_fork", stage, reply.Next)
			}
			if reply.RecheckAfter == nil {
				t.Fatalf("%s: expected recheckAfter on running unconfirmed execution", stage)
			}
			act := reply.Activity
			if act == nil {
				t.Fatalf("%s: expected activity", stage)
			}
			var gotDelta, gotActivity string
			if err := json.Unmarshal(act.LastDeltaAt.Value, &gotDelta); err != nil || gotDelta != tLater.Format(time.RFC3339) {
				t.Fatalf("%s: lastDeltaAt = %+v (%v), want max delta timestamp %s", stage, act.LastDeltaAt, err, tLater.Format(time.RFC3339))
			}
			if err := json.Unmarshal(act.LastAgentActivityAt.Value, &gotActivity); err != nil || gotActivity != tLater.Format(time.RFC3339) {
				t.Fatalf("%s: lastAgentActivityAt = %+v (%v), want %s", stage, act.LastAgentActivityAt, err, tLater.Format(time.RFC3339))
			}
			var action contract.ExecutionActivityAction
			if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "acp.update" || action.Name != "agent_thought_chunk" {
				t.Fatalf("%s: lastAction = %+v (%v), want {acp.update agent_thought_chunk}", stage, act.LastAction, err)
			}
		}

		assertOOO("before compaction")
		if err := e.app.store.Write(e.ctx, nil, []string{"execution:" + exec}, func(q *Request) error {
			return cleanupClosedDeltas(q, exec)
		}); err != nil {
			t.Fatal(err)
		}
		assertOOO("after compaction")
	})

	t.Run("out-of-order ACP status-only tool_call_update before tool_call resolves highest-sequence tool name", func(t *testing.T) {
		const sess, exec = "acp-ooo-tool-sess", "acp-ooo-tool-exec"
		t1 := now.Add(-10 * time.Second)
		t2 := now.Add(-7 * time.Second)
		t3 := now.Add(-5 * time.Second)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'antigravity', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		// Insert terminal tool_call_update (event_seq=3) carrying an executor-shaped block with the original name first,
		// name correction (event_seq=2) second, and original named tool_call (event_seq=1) last;
		// both lastAction and toolsCompletedThisRun must use the highest-sequence corrected name (seq=2).
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES
			('ooo-upd-3', $1, $2, 'specq', false, 'acp.update', 3, $5, $5,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"write_file","state":"completed"}]},"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-ooo","status":"completed"}}}'::jsonb),
			('ooo-upd-2', $1, $2, 'specq', false, 'acp.update', 2, $4, $4,
				'{"data":{"fleetNormalized":{"blocks":[]},"update":{"sessionUpdate":"tool_call_update","toolCallId":"tc-ooo","title":"write_file_corrected","status":"in_progress"}}}'::jsonb),
			('ooo-call-1', $1, $2, 'specq', false, 'acp.update', 1, $3, $3,
				'{"data":{"fleetNormalized":{"blocks":[]},"update":{"sessionUpdate":"tool_call","toolCallId":"tc-ooo","title":"write_file"}}}'::jsonb)`,
			exec, sess, t1, t2, t3)

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		var action contract.ExecutionActivityAction
		if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "tool" || action.Name != "write_file_corrected" {
			t.Fatalf("out-of-order ACP lastAction = %+v (%v), want {tool write_file_corrected}", act.LastAction, err)
		}
		var tools contract.ExecutionActivityTools
		if err := json.Unmarshal(act.ToolsCompletedThisRun.Value, &tools); err != nil {
			t.Fatal(err)
		}
		if tools.Total != 1 || tools.ByName["write_file_corrected"] != 1 || tools.ByName["write_file"] != 0 {
			t.Fatalf("out-of-order ACP toolsCompletedThisRun = %+v, want write_file_corrected=1", tools)
		}
	})

	t.Run("in-flight Claude tool_use and diagnostic block exclusion", func(t *testing.T) {
		const sess, exec = "claude-inflight-sess", "claude-inflight-exec"
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ($1, 'specq')`, sess)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, session_id, project_id, host_id, harness, started_at, last_seen_at, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', $2, 'specq', $3, 'claude', $4, $5, '{}')`,
			exec, sess, host, now.Add(-time.Minute), now)
		// Real completed tool, synthetic diagnostic failed tool blocks, then in-flight Claude tool_use.
		lifecycleSQL(t, e, `INSERT INTO event(id, execution_id, session_id, project_id, delta, type, event_seq, at, updated_at, payload)
			VALUES
			('cl-ev-1', $1, $2, 'specq', false, 'user', 1, $3, $3,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"Read","state":"completed"}]}}}'::jsonb),
			('cl-ev-2', $1, $2, 'specq', false, 'unparsed', 2, $4, $4,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"unparsed","state":"failed"}]}}}'::jsonb),
			('cl-ev-3', $1, $2, 'specq', false, 'turn.failed', 3, $5, $5,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"turn.failed","state":"failed"}]}}}'::jsonb),
			('cl-ev-4', $1, $2, 'specq', false, 'result', 4, $6, $6,
				'{"data":{"fleetNormalized":{"blocks":[{"kind":"tool","name":"result","state":"failed"}]}}}'::jsonb),
			('cl-ev-5', $1, $2, 'specq', false, 'assistant', 5, $7, $7,
				'{"data":{"fleetNormalized":{"blocks":[]},"message":{"content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"ls"}}]}}}'::jsonb)`,
			exec, sess, now.Add(-30*time.Second), now.Add(-25*time.Second), now.Add(-20*time.Second), now.Add(-15*time.Second), now.Add(-5*time.Second))

		var reply contract.ExecutionStatusReply
		e.opInto(t, "execution_status", doc{"executionId": exec}, e.ownerHeaders(), &reply)
		act := reply.Activity
		if act == nil {
			t.Fatal("expected activity")
		}
		var tools contract.ExecutionActivityTools
		if err := json.Unmarshal(act.ToolsCompletedThisRun.Value, &tools); err != nil {
			t.Fatal(err)
		}
		if tools.Total != 1 || tools.ByName["Read"] != 1 {
			t.Fatalf("toolsCompletedThisRun = %+v, want only real tool Read=1 (diagnostic blocks excluded)", tools)
		}
		var action contract.ExecutionActivityAction
		if err := json.Unmarshal(act.LastAction.Value, &action); err != nil || action.Type != "tool" || action.Name != "Bash" {
			t.Fatalf("in-flight Claude lastAction = %+v (%v), want {tool Bash}", act.LastAction, err)
		}
	})
}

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
