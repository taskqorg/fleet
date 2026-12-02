package main

import "testing"

// Requirement: docs/contracts/persistent-bots.md#persistent-bots: a bot conversation whose account changes resumes that account's own native
// thread with the turns since its last run; an account without a thread of the conversation, or whose latest run
// did not succeed on one, gets the whole transcript.
// Risk: two accounts taking turns on one bot conversation re-send its whole transcript on every change, the request
// now starting is handed over as an earlier turn, or an account keeps resuming a thread the harness refuses (a run
// whose resume was refused still records that thread: C-FLT-941, 34 refused resumes in a row).
func TestBotAccountChangeResumesAccountThread(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO session (id) VALUES ('s-bot')`)
	runAs := func(id, binding, native, state string) {
		exec(`INSERT INTO execution (id, kind, state, session_id, host_id, harness, project_id, data, observation, config_ref)
			VALUES ($1, 'agent_run', $4::execution_state, 's-bot', 'pds', 'codex', 'fleet', jsonb_build_object('effectiveAccount', jsonb_build_object('binding', $2::text), 'nativeSessionId', $3::text), 'confirmed', '{}')`,
			id, binding, native, state)
	}
	run := func(id, binding, native string) { runAs(id, binding, native, "succeeded") }
	run("a1", "a", "thread-a")
	run("a2", "a", "thread-a")
	run("b3", "b", "thread-b")
	run("b4", "b", "thread-b")
	turns := []agentTurn{{executionID: "a1"}, {executionID: "a2"}, {executionID: "b3"}, {executionID: "b4"}, {executionID: "a5"}}
	d := dispatchSpec{ProjectID: ptr("fleet"), Harness: "codex"}
	thread := func(binding, host string) (native string, since []agentTurn) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) (err error) {
			native, since, err = botAccountThread(q, &dispatchExecution{ID: "a5"}, &dispatchSession{ID: "s-bot"}, binding, host, "", d, turns)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return native, since
	}

	native, since := thread("a", "pds")
	if native != "thread-a" || len(since) != 2 || since[0].executionID != "b3" || since[1].executionID != "b4" {
		t.Fatalf("account a: thread %q, turns since %v", native, since)
	}
	if native, _ := thread("c", "pds"); native != "" {
		t.Fatalf("an account new to the conversation resumes %q", native)
	}
	if native, _ := thread("a", "mac"); native != "" {
		t.Fatalf("another host resumes %q", native)
	}
	runAs("a6", "a", "thread-a", "failed") // a refused resume: the run still records the thread it was asked to resume
	if native, _ := thread("a", "pds"); native != "" {
		t.Fatalf("after a refused resume the account resumes %q", native)
	}
	run("a7", "a", "thread-a2") // the account's next run succeeded on a fresh thread
	turns = append(turns, agentTurn{executionID: "a7"})
	if native, _ := thread("a", "pds"); native != "thread-a2" {
		t.Fatalf("after a fresh thread the account resumes %q", native)
	}
}
