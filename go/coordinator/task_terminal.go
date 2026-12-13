package main

import (
	"context"
	"errors"
	"fmt"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func terminalTaskState(state db.TaskState) bool {
	return state == db.TaskStateCompleted || state == db.TaskStateCancelled || state == db.TaskStateFailed
}

func checkQuestionAdmission(q *Request, a questionAsk) error {
	state, err := unscoped(q, func() (db.TaskState, error) {
		return q.db().QuestionOwnerForAdmission(q.ctx(), db.QuestionOwnerForAdmissionParams{
			ID: a.ID, TaskID: optStr(a.TaskID), ProjectID: optStr(a.ProjectID),
			ExecutionID: a.ExecutionID, SessionID: a.SessionID, Data: a.Data,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && terminalTaskState(state) {
		return fail(409, "The question's task is "+string(state))
	}
	return err
}

func recoveryProblemAdmission(q *Request, p Problem, source string, data []byte) (db.TaskState, error) {
	if source != "task-recovery" && source != "review-convergence" && source != "work-stall" {
		return "", nil
	}
	state, err := unscoped(q, func() (db.TaskState, error) {
		return q.db().RecoveryProblemOwnerForAdmission(q.ctx(), db.RecoveryProblemOwnerForAdmissionParams{
			Source: source, Cause: p.Cause, ProjectID: optStr(p.ProjectID), Data: data,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return state, err
}

func closeTaskDependents(q *Request, taskID string, state db.TaskState, operatorReason string) error {
	return unscopedNoVal(q, func() error {
		questions, err := q.db().TerminalTaskQuestions(q.ctx(), taskID)
		if err != nil {
			return err
		}
		suffix := ""
		if operatorReason != "" {
			suffix = " · " + operatorReason
		}
		for _, card := range questions {
			if err := withdrawLifecycleDecision(q, card.ID, card.ProjectID, card.Reason+suffix); err != nil {
				return err
			}
		}
		ids, err := q.db().TerminalTaskRecoveryProblems(q.ctx(), taskID)
		if err != nil {
			return err
		}
		return problemsCloseIDsWithNote(q, ids, "cleared", "Task reached a terminal state: "+string(state)+suffix)
	})
}

const terminalTaskBacklogTarget = "system:terminal-task-backlog"
const terminalTaskBacklogField = "terminal-task-backlog"

func reconcileTerminalTaskBacklog(ctx context.Context, a *App) error {
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		target := terminalTaskBacklogTarget
		if found, err := resolveCodes(q, []string{"T-FLT-977"}); err != nil {
			return err
		} else if id := found["T-FLT-977"].Id; id != "" {
			target = "task:" + id
		}
		applied, err := q.db().TerminalTaskBacklogReceipt(q.ctx(), []string{terminalTaskBacklogTarget, target})
		if err != nil {
			return err
		}
		var before db.TerminalTaskBacklogCountsRow
		if !applied {
			before, err = q.db().TerminalTaskBacklogCounts(q.ctx())
			if err != nil {
				return err
			}
		}
		ids, err := q.db().TerminalTaskBacklog(q.ctx())
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			if terminalTaskState(task.State) {
				if err := closeTaskDependents(q, id, task.State, ""); err != nil {
					return err
				}
			}
		}
		if err := releaseSettledProblemHolds(q, nil); err != nil || applied {
			return err
		}
		after, err := q.db().TerminalTaskBacklogCounts(q.ctx())
		if err != nil {
			return err
		}
		format := func(count db.TerminalTaskBacklogCountsRow) string {
			return fmt.Sprintf("%d open Problems, %d task-recovery Problems, %d questions including %d approvals on closed tasks. Failed-task exceptions left open: %d triage, %d nominated authority.",
				count.OpenProblems, count.RecoveryProblems, count.Questions, count.Approvals, count.FailedTriage, count.FailedAuthority)
		}
		var project *string
		if target != terminalTaskBacklogTarget {
			project = ptr(ciProject)
		}
		return audit(q, target, terminalTaskBacklogField,
			format(before), format(after),
			auditExtra{ProjectID: project})
	})
}

func releaseSettledProblemHolds(q *Request, problemIDs []string) error {
	return unscopedNoVal(q, func() error {
		ids, err := q.db().SettledProblemHeldTasks(q.ctx(), db.SettledProblemHeldTasksParams{ProblemIds: problemIDs})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			current, err := q.db().SettledProblemHeldTasks(q.ctx(), db.SettledProblemHeldTasksParams{ProblemIds: problemIDs, TaskID: &id})
			if err != nil {
				return err
			}
			if len(current) == 0 {
				continue
			}
			if err := releaseSettledProblemHold(q, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func releaseSettledProblemHold(q *Request, id string) error {
	if reason, err := waitReason(q, id); err != nil || reason != "" {
		return err
	}
	if pending, err := q.db().TaskHasPendingWork(q.ctx(), &id); err != nil || pending {
		return err
	}
	if active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &id); err != nil || active {
		return err
	}
	state, err := taskTransition(q, id, "release", "")
	if err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	return audit(q, "task:"+id, "state", "paused", state, auditExtra{ProjectID: t.ProjectID, Reason: "Fleet's sole blocking Problem closed"})
}

const historicalDeliveryRecoveryText = "Fleet recorded a failure despite a retained installation. Review the remaining evidence and complete with a gap."

func retainHistoricalDeliveryRecovery(q *Request, t db.Task) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	current, err := taskLoad(q, t.ID)
	if err != nil || current.State != db.TaskStateFailed {
		return err
	}
	if _, _, installed, err := retainedTaskInstallation(q, current, nil); err != nil || !installed {
		return err
	}
	cause := taskRecoveryCause(t.ID, "delivery")
	if _, err := q.db().ClosedHistoricalRecoveryProblem(q.ctx(), cause); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := q.db().RetainClosedHistoricalRecoveryProblem(q.ctx(), cause); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	owner, err := newProblemOwner(q, deref(t.ProjectID))
	if err != nil {
		return err
	}
	return q.db().InsertHistoricalRecoveryProblem(q.ctx(), db.InsertHistoricalRecoveryProblemParams{
		ID: newID(), Cause: cause, ProjectID: t.ProjectID, OwnerBotID: owner,
		Text: historicalDeliveryRecoveryText,
		Data: jsonBytes(map[string]any{"taskId": t.ID, "historicalInstalledDelivery": true}),
	})
}
