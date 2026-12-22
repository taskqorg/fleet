// The execution state machine (docs/designs/fleet-standard.md S5, DESIGN_RULES.md): executionTransitions is its table,
// executionInsert its one insert and executionTransition the only writer of execution.state, running a move's effects
// (the totals and the ended event of an end) in the caller's transaction.
package main

import (
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

// executionTransitions: the states (schema.sql, execution_state) an execution may move each state to. The open states
// move among each other (a host's receipt may re-accept a running execution). A terminal receipt
// can correct a provisional abandonment through the guarded RestoreReceipt move.
var executionTransitions = map[string][]string{
	"preparing": {"preparing", "waiting", "running", "succeeded", "failed", "cancelled"},
	"waiting":   {"waiting", "preparing", "running", "succeeded", "failed", "cancelled"},
	"running":   {"running", "preparing", "waiting", "succeeded", "failed", "cancelled"},
	"succeeded": nil,
	"failed":    nil,
	"cancelled": nil,
}

// pipelineStepTransitions: a pipeline step row is the logical step of its run, not one attempt: its native executions
// are their own rows. It moves as an execution, and an ended step reopens when its run takes it up again (the observed
// end is cleared, go/coordinator/README.md).
var pipelineStepTransitions = map[string][]string{
	"preparing": executionTransitions["preparing"],
	"waiting":   executionTransitions["waiting"],
	"running":   executionTransitions["running"],
	"succeeded": {"preparing", "waiting", "running"},
	"failed":    {"preparing", "waiting", "running"},
	"cancelled": {"preparing", "waiting", "running"},
}

func executionEnds(state string) bool {
	_, ok := executionTransitions[state]
	return ok && executionTransitions[state] == nil
}

// executionInsert: the one insert of an execution row, in any state; false when its id or request_id exists. An agent run
// whose conversation already has an open one is refused (index execution_one_open_run).
func executionInsert(q *Request, row db.ExecutionInsertParams) (bool, error) {
	if row.State == "" {
		row.State = db.ExecutionStatePreparing
	}
	if _, ok := executionTransitions[string(row.State)]; !ok {
		return false, fmt.Errorf("execution %s: unknown state %q", row.ID, row.State)
	}
	_, err := q.db().ExecutionInsert(q.ctx(), row)
	if errors.Is(err, pgx.ErrNoRows) {
		if row.Kind == db.ExecutionKindAgentRun {
			if have, err := q.db().ExecutionStateOf(q.ctx(), row.ID); err != nil {
				return false, err
			} else if have.State == "" {
				return false, fail(409, "This conversation already has an open run")
			}
		}
		return false, nil
	}
	return err == nil, err
}

// executionHostFaultAttempt: the failed start of a run that a host fault sent back to the queue, as a failed execution of
// its own (hostfault.go). It is born failed and never moves.
func executionHostFaultAttempt(q *Request, row db.ExecutionHostFaultAttemptParams) error {
	return q.db().ExecutionHostFaultAttempt(q.ctx(), row)
}

// executionEvent: one move of an execution. From, when set, names the states the move applies to; from any other
// state the execution stays as it is. Problem, when set, is recorded with the move (a success clears it). An end keeps
// a known ended_at, else now; KeepEnd leaves ended_at as its writer set it. Correct lets a tool run's recorder replace
// the provisional end of a transfer's started line (failed, unfinished) with the end its completed line reports.
type executionEvent struct {
	To             string
	From           []string
	Observation    string
	Problem        *string
	KeepEnd        bool
	Correct        bool
	RestoreReceipt bool // the owning start command confirmed a provisionally abandoned agent run
}

// executionTransition moves execution id to ev.To; true when the state changed. A move the table refuses fails (409);
// one to the current state changes nothing. An end writes the execution's totals (a tool run's come from its
// connection accounting) and its ended event.
func executionTransition(q *Request, id string, ev executionEvent) (bool, error) {
	if _, ok := executionTransitions[ev.To]; !ok {
		return false, fail(400, "Unknown execution state "+ev.To)
	}
	cur, err := q.db().ExecutionLockState(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errNotFound
	}
	if err != nil {
		return false, err
	}
	from := string(cur.State)
	if ev.From != nil && !slices.Contains(ev.From, from) || from == ev.To && !ev.RestoreReceipt {
		return false, nil
	}
	correction := ev.Correct && cur.Kind == db.ExecutionKindToolRun && executionEnds(from) && executionEnds(ev.To)
	if ev.RestoreReceipt {
		if !abandonedAgentRun(cur.Kind, cur.State, cur.Observation, cur.Problem) ||
			!executionEnds(ev.To) && ev.To != "waiting" {
			return false, fail(409, "Receipt cannot restore this execution")
		}
		correction = true
	}
	table := executionTransitions
	if cur.Kind == db.ExecutionKindPipelineStep {
		table = pipelineStepTransitions
	}
	if !slices.Contains(table[from], ev.To) && !correction {
		return false, fail(409, fmt.Sprintf("Execution %s cannot become %s", from, ev.To))
	}
	var obs *db.Observation
	if ev.Observation != "" {
		o := db.Observation(ev.Observation)
		obs = &o
	}
	ends := executionEnds(ev.To)
	if err := q.db().ExecutionMove(q.ctx(), db.ExecutionMoveParams{ID: id, State: db.ExecutionState(ev.To), Observation: obs,
		SetProblem: ev.Problem != nil, Problem: ev.Problem, Ends: ends && !ev.KeepEnd, Reopens: executionEnds(from) && !ends && !ev.RestoreReceipt}); err != nil {
		return false, err
	}
	if ends {
		if cur.Kind == db.ExecutionKindAgentRun {
			status := map[string]string{"succeeded": "completed", "failed": "failed", "cancelled": "stopped"}[ev.To]
			if err := queueReviewResult(q, id, status); err != nil {
				return false, err
			}
		}
		if cur.Kind == db.ExecutionKindAgentRun && ev.To == "failed" {
			if err := confirmedBotLaunchFailure(q, id); err != nil {
				return false, err
			}
		}
		if cur.Kind != db.ExecutionKindToolRun {
			if err := writeTotals(q, id); err != nil {
				return false, err
			}
		}
		if err := writeEnded(q, id); err != nil {
			return false, err
		}
		if !ev.RestoreReceipt && cur.Kind != db.ExecutionKindToolRun && cur.Kind != db.ExecutionKindPipelineStep && cur.Kind != db.ExecutionKindPipelineRun {
			if err := pipelineOnEnded(q, id); err != nil { // an agent or script step's run moves on
				return false, err
			}
		}
	}
	if err := settleBotRun(q, id); err != nil {
		return false, err
	}
	return true, nil
}

func abandonedAgentRun(kind db.ExecutionKind, state db.ExecutionState, observation db.Observation, problem *string) bool {
	return kind == db.ExecutionKindAgentRun && state == db.ExecutionStateFailed &&
		observation == db.ObservationUnconfirmed && deref(problem) == "unknown:abandoned"
}

// executionSiteCallMerge: the hub's record of a site_call joins the row the gateway's spool line wrote first; a known
// outcome sets the row's state (agent_hub_mcp.go, docs/designs/fleet-project-access.md#outside-agent-site-operations).
func executionSiteCallMerge(q *Request, p db.HubSiteCallMergeParams) (int64, error) {
	return q.db().HubSiteCallMerge(q.ctx(), p)
}

// executionSiteCallGatewayLine: the gateway's spool line joins the site_call row the hub wrote first; a known outcome
// sets the row's state (connection_ingest.go).
func executionSiteCallGatewayLine(q *Request, p db.HubSiteCallGatewayLineParams) (int64, error) {
	return q.db().HubSiteCallGatewayLine(q.ctx(), p)
}
