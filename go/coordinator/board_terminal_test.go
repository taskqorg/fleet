package main

import (
	"fmt"
	"testing"

	"fleet/coordinator/db"
)

// A wake can reach the same execution by two paths. Deduplicating those paths
// must preserve the walk limit, the final parent lookup, and row visibility.
func TestBoardWakeTerminalConvergentParents(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, kind, terminalProject, scope string
		depth                              int
		deleted, terminal                  bool
	}{
		{"pipeline run at depth six", "pipeline_run", "fleet", "*", 6, false, true},
		{"pipeline run beyond depth six", "pipeline_run", "fleet", "*", 7, false, false},
		{"final parent pipeline step", "pipeline_step", "fleet", "*", 7, false, true},
		{"hidden final parent", "pipeline_step", "specq", "fleet", 7, false, false},
		{"tombstoned final parent", "pipeline_step", "fleet", "*", 7, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := newID()
			lifecycleSQL(t, e, `INSERT INTO session (id, project_id) VALUES ($1, 'fleet')`, sessionID)
			lifecycleSQL(t, e, `
				INSERT INTO execution (id, kind, state, project_id, parent_execution_id, session_id, data, tombstoned_at)
				SELECT $1 || '-e' || n,
				       CASE WHEN n=$3::integer THEN $2::execution_kind ELSE 'agent_run'::execution_kind END,
				       CASE WHEN n IN ($3::integer,6) THEN 'succeeded'::execution_state ELSE 'waiting'::execution_state END,
				       CASE WHEN n=$3::integer THEN $4::text ELSE 'fleet' END,
				       CASE WHEN n<7 THEN $1 || '-e' || (n+1) END,
				       CASE WHEN n=0 THEN $1 END,
				       CASE WHEN n=0 THEN jsonb_build_object('pipelineStepId',$1 || '-branch','pipelineRunId',$1 || '-e0') ELSE '{}'::jsonb END,
				       CASE WHEN n=$3::integer AND $5::boolean THEN now() END
				FROM generate_series(0,7) n
			`, sessionID, tc.kind, tc.depth, tc.terminalProject, tc.deleted)
			lifecycleSQL(t, e, `
				INSERT INTO execution (id, kind, state, project_id, parent_execution_id)
				VALUES ($1 || '-branch', 'agent_run', 'waiting', 'fleet', $1 || '-e2')
			`, sessionID)
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				if err := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: tc.scope}); err != nil {
					return err
				}
				var rls bool
				if err := q.tx.QueryRow(q.ctx(), "SELECT row_security_active('execution')").Scan(&rls); err != nil {
					return err
				}
				if !rls {
					return fmt.Errorf("execution row security is not active")
				}
				terminal, err := boardWakeTerminal(q, agentQueued{SessionID: sessionID, RequestID: "wake:fixture"})
				if err != nil {
					return err
				}
				if terminal != tc.terminal {
					return fmt.Errorf("terminal=%t, want %t", terminal, tc.terminal)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
