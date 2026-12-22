package main

import (
	"encoding/json"
	"testing"

	"fleet/coordinator/db"
)

// Requirement: docs/contracts/persistent-bots.md#persistent-bots, docs/designs/fleet-conversations.md: the next turn's routing (last host and
// account, a stale native session) and a handoff's turn list read the same facts as each run's whole record.
// Risk: the narrow read (ExecutionTurnsOfSession) used under DISPATCH disagrees with the record: a run that never
// started or a host command counts as the last host, a turn is listed under the wrong project or harness, and a run
// resumes a native session on a host that does not hold it.
func checkExecutionTurnsMatchWholeRecords(t *testing.T, e *testCoordEnv) {
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO session (id) VALUES ('turns'), ('other')`)
	kinds := map[string]string{}
	run := func(id, kind, session string, project, host *string, data string) {
		t.Helper()
		kinds[id] = kind
		exec(`INSERT INTO execution (id,kind,state,session_id,project_id,host_id,config_ref,data) VALUES ($1,$2::execution_kind,'succeeded',$3,$4,$5,'{}',$6::jsonb)`,
			id, kind, session, project, host, data)
	}
	run("t1", "agent_run", "turns", ptr("fleet"), ptr("pds"), `{"startedAt":1,"effectiveAccount":{"accountId":"acc-1","binding":"b1"},"agentConfig":{"id":"p","harness":"claude"}}`)
	run("t2", "agent_run", "turns", nil, ptr("mac"), `{"startedAt":2,"dispatch":{"projectId":"dam","harness":"antigravity"},"agentConfig":{"id":"p"}}`)
	run("t3", "agent_run", "turns", ptr("fleet"), ptr("mac"), `{"startedAt":null,"effectiveAccount":{"accountId":"acc-2"}}`) // placed, never started
	run("t4", "host_job", "turns", ptr("fleet"), ptr("windows"), `{"startedAt":4,"actor":"program-worker"}`)
	run("t7", "agent_run", "turns", ptr("fleet"), ptr("pds"), `{"startedAt":5,"agentConfig":{"harness":5},"effectiveAccount":{"accountId":7,"binding":4},"dispatch":{"projectId":null,"harness":true}}`) // wrong-typed fields read as absent
	run("t5", "agent_run", "turns", ptr("fleet"), nil, `{}`)                                                                                                                                             // queued
	run("t6", "tool_run", "turns", ptr("fleet"), ptr("pds"), `{"startedAt":6}`)                                                                                                                          // not a turn
	run("o1", "agent_run", "other", ptr("fleet"), ptr("pds"), `{"startedAt":7}`)                                                                                                                         // another conversation

	var rows []db.ExecutionTurnsOfSessionRow
	var whole []agentExecution
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		if rows, err = q.db().ExecutionTurnsOfSession(q.ctx(), "turns"); err != nil {
			return err
		}
		whole, err = agentExecutions(q, "turns")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 || len(whole) != len(rows) {
		t.Fatalf("turns: narrow %d, whole %d, want 6", len(rows), len(whole))
	}
	turnHarness := func(raw json.RawMessage) string { // harnessOfProfile without its default
		p, _ := profileOf(raw)
		return p.Harness
	}
	for i, w := range whole {
		r := rows[i]
		var harness string
		if w.Dispatch != nil {
			harness = w.Dispatch.Harness
		}
		account := agentView[struct{ Binding string }](w.EffectiveAccount)
		want := db.ExecutionTurnsOfSessionRow{ID: w.ID, Kind: kinds[w.ID], State: w.State, Observation: db.Observation(w.Observation),
			ProjectID: w.ProjectID, HostID: deref(w.HostID), DispatchProjectID: w.dispatchProject(), Harness: turnHarness(w.AgentConfig),
			DispatchHarness: harness, Started: jsonGiven(w.StartedAt), Actor: w.Actor,
			EffectiveAccountID: effectiveAccountID(w.EffectiveAccount), EffectiveBinding: account.Binding}
		if r != want {
			t.Fatalf("turn %d: narrow %+v, whole record %+v", i, r, want)
		}
		if got, want := firstString(r.Harness, "codex"), harnessOfProfile(w.AgentConfig); got != want {
			t.Fatalf("turn %s: harness %q, whole record %q", r.ID, got, want)
		}
	}
	if rows[4].Harness != "" || rows[4].EffectiveAccountID != "" || rows[4].ID != "t7" {
		t.Fatalf("wrong-typed fields: %+v", rows[4])
	}
	if rows[0].Harness != "claude" || rows[0].EffectiveAccountID != "acc-1" || rows[1].DispatchProjectID != "dam" || rows[2].Started || rows[3].Actor != "program-worker" {
		t.Fatalf("narrow rows: %+v", rows)
	}
}

// The narrow reads, SQL functions, plans and the one migration of the execution and host family share one database:
// each check seeds rows of its own ids and reads only those.
func TestExecutionAndHostReadQueries(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, c := range []struct {
		name  string
		check func(*testing.T, *testCoordEnv)
	}{
		{"activity read uses the event_execution index", checkExecutionActivityQueryUsesEventExecutionIndex},
		{"stall rules share fleet_run_activity", checkFleetRunActivitySharedStallRules},
		{"narrow turns match whole records", checkExecutionTurnsMatchWholeRecords},
		{"inventory last runs", checkInventoryLastRuns},
		{"execution_offline_reclaimable", checkOfflineReclaimableRunStates},
		{"host job slots", checkHostJobSlotsCountOnceRunning},
		{"host_read db-activity", checkHostReadDBActivity},
		{"design verifier state migration", checkDesignVerifierStateMigration},
	} {
		t.Run(c.name, func(t *testing.T) { c.check(t, e) })
	}
}
