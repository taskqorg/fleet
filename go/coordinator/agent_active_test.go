package main

import (
	"fmt"
	"strings"
	"testing"
)

// Risk: the question "has this session a run that has not ended" read every run of the session with its whole record,
// under DISPATCH and the session's lock (2026-11-30: 45 MB and 2.8 s per call on a bot session of 391 runs, four calls
// per promotion; terminal receipts and agent tools queued behind it past the executor's 35 s deadline).
func TestAgentActiveReadsOneOpenRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		s := agentSession{ID: "active-session"}
		if err := sessionPut(q, &s); err != nil {
			return err
		}
		put := func(id, state string) {
			t.Helper()
			x := agentExecution{ID: id, ExecutionID: id, SessionID: s.ID, State: state, CreatedAt: nowMs()}
			if err := executionPut(q, &x); err != nil {
				t.Fatal(err)
			}
		}
		active := func() string {
			t.Helper()
			a, err := agentActive(q, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if a == nil {
				return ""
			}
			if a.SessionID != s.ID {
				t.Fatalf("the active run is the session's own, got session %q", a.SessionID)
			}
			return a.ID
		}
		// Every state of the state machine, each in a session of its own (an end is final): the query's open states
		// are exactly the ones that are not an end.
		for state := range executionTransitions {
			one := agentSession{ID: "active-" + state}
			if err := sessionPut(q, &one); err != nil {
				return err
			}
			x := agentExecution{ID: "run-" + state, ExecutionID: "run-" + state, SessionID: one.ID, State: state, CreatedAt: nowMs()}
			if err := executionPut(q, &x); err != nil {
				return err
			}
			a, err := agentActive(q, one.ID)
			if err != nil {
				return err
			}
			if got, want := a != nil, !executionEnds(state); got != want {
				t.Fatalf("a run in state %s is active: got %v, want %v", state, got, want)
			}
		}
		// A long history of ended runs with large records, then two open runs: the oldest open one answers.
		large := strings.Repeat("x", 4096)
		for i := range 40 {
			id := fmt.Sprintf("ended-%d", i)
			x := agentExecution{ID: id, ExecutionID: id, SessionID: s.ID, State: "failed", CreatedAt: nowMs(), Error: large}
			if err := executionPut(q, &x); err != nil {
				return err
			}
		}
		if got := active(); got != "" {
			t.Fatalf("a session of ended runs has no active run, got %s", got)
		}
		put("open-1", "waiting")
		put("open-2", "preparing")
		if got := active(); got != "open-1" {
			t.Fatalf("the oldest open run is the active one, got %q", got)
		}
		// The plan reads the session's runs through an index and returns at most one row: no ended run's record
		// leaves the database.
		rows, err := q.tx.Query(q.ctx(), `EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF)
			SELECT * FROM execution WHERE kind IN ('agent_run','host_job') AND session_id=$1
			AND state IN ('preparing','running','waiting') ORDER BY seq LIMIT 1`, s.ID)
		if err != nil {
			return err
		}
		plan := ""
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan += line + "\n"
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !strings.Contains(plan, "Limit (actual rows=1") {
			t.Fatalf("the active run is one row:\n%s", plan)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
