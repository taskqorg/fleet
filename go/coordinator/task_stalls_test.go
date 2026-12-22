package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Requirement: Live can read stalls with production-sized execution history.
// Risk: finding the latest attempt for each open task scans unrelated agent runs.
func TestWorkStallsViewProductionHistory(t *testing.T) {
	e := openTestCoordinator(t, false)
	// PDS18 had about 134,000 executions, including 19,000 agent runs, at the incident. A tenth of those executions (tasks
	// and sessions as at the incident) gives the same plan shape (lookups by task and by session) in a fifth of the time.
	lifecycleSQL(t, e, `
		SET CONSTRAINTS ALL IMMEDIATE;
		ALTER TABLE task DISABLE TRIGGER USER;
		ALTER TABLE session DISABLE TRIGGER USER;
		ALTER TABLE execution DISABLE TRIGGER USER;
		INSERT INTO task(id, title, state)
		SELECT 'scale-task-' || n, 'Scale', CASE WHEN n <= 8 THEN 'in_progress' ELSE 'completed' END::task_state
		FROM generate_series(1, 1210) n;
		INSERT INTO session(id, task_id)
		SELECT 'scale-session-' || n, 'scale-task-' || (1 + (n - 1) % 1210)
		FROM generate_series(1, 5163) n;
		INSERT INTO execution(id, kind, state, task_id, session_id, updated_at)
		SELECT 'scale-open-' || n, 'agent_run', 'preparing',
		       CASE WHEN n % 2 = 0 THEN 'scale-task-' || n END,
		       'scale-session-' || n, now() - interval '1 hour'
		FROM generate_series(1, 8) n;
		INSERT INTO execution(id, kind, state, task_id, session_id)
		SELECT 'scale-history-' || n, CASE WHEN n <= 1923 THEN 'agent_run' ELSE 'tool_run' END::execution_kind,
		       'succeeded', CASE WHEN n BETWEEN 1424 AND 1923 OR n > 9560
		                         THEN 'scale-task-' || (9 + n % 1202) END,
		       'scale-session-' || (9 + n % 1202)
		FROM generate_series(1, 13383) n;
		ALTER TABLE execution ENABLE TRIGGER USER;
		ALTER TABLE session ENABLE TRIGGER USER;
		ALTER TABLE task ENABLE TRIGGER USER;
		ANALYZE execution;
		ANALYZE session;
		ANALYZE task;
	`)
	err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		probe := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		rows, err := db.New(probe).WorkStallsView(q.ctx(), db.WorkStallsViewParams{
			Include: []string{}, Exclude: []string{},
			DispatchWaitSecs: executionDispatchWaitLimit.Seconds(), WaitingSecs: executionSilentLimit.Seconds(),
		})
		if err != nil {
			return err
		}
		if len(rows) != 8 {
			t.Fatalf("want stalls for all eight directly or indirectly linked attempts, got %d", len(rows))
		}
		stmt := probe.by[probe.order[0]]
		plan, err := explainOne(q, stmt.sql, stmt.args)
		if err != nil {
			return err
		}
		if line := strings.LastIndex(plan, "Execution Time:"); line >= 0 {
			t.Log(plan[line:])
		}
		if !strings.Contains(plan, "Index Cond: (task_id = ") ||
			!strings.Contains(plan, "Index Cond: (session_id = ") {
			t.Errorf("stall view must look up attempts by task or session:\n%s", plan)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Reads and the answer guard share one premise check, so a card whose Problem
// lost its stall (or whose system episode moved on) advertises no action.
func TestStallPremiseCurrent(t *testing.T) {
	since := time.Now()
	key := &workStallKey{Kind: "system", SystemIncident: "p1", SystemEpisode: 2}
	cases := []struct {
		name string
		p    db.Problem
		d    workStallDecision
		want bool
	}{
		{"current", db.Problem{ID: "p1", Reopened: 2, StallSince: &since}, workStallDecision{Key: key}, true},
		{"cleared stall", db.Problem{ID: "p1", Reopened: 2}, workStallDecision{Key: key}, false},
		{"new episode", db.Problem{ID: "p1", Reopened: 3, StallSince: &since}, workStallDecision{Key: key}, false},
		{"other incident", db.Problem{ID: "p2", Reopened: 2, StallSince: &since}, workStallDecision{Key: key}, false},
		{"task stall", db.Problem{ID: "p3", StallSince: &since}, workStallDecision{Key: &workStallKey{Kind: "idle"}}, true},
		{"no key", db.Problem{ID: "p3", StallSince: &since}, workStallDecision{}, false},
	}
	for _, c := range cases {
		if got := stallPremiseCurrent(c.p, c.d); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
