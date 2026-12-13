package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

func terminalTaskClosureReason(state db.TaskState) string {
	return "Task reached a terminal state: " + string(state)
}

// The caller owns the task row. Question and recovery admission take the
// same lock and check the current task state before creating a record.
func closeTerminalTaskRecords(q *Request, taskID string, state db.TaskState) error {
	reason := terminalTaskClosureReason(state)
	problems, err := q.db().TerminalTaskRecoveryProblemIDs(q.ctx(), taskID)
	if err != nil {
		return err
	}
	questions, err := q.db().TaskTerminalQuestions(q.ctx(), db.TaskTerminalQuestionsParams{
		TaskID: taskID, ProblemIds: problems, Failed: state == db.TaskStateFailed,
	})
	if err != nil {
		return err
	}
	for _, question := range questions {
		if err := withdrawLifecycleDecision(q, question.ID, question.ProjectID, reason); err != nil {
			return err
		}
	}
	return problemsCloseIDsWithNote(q, problems, "cleared", reason)
}

func auditTerminalTaskRecords(ctx context.Context, a *App) error {
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		tasks, err := q.db().TerminalTaskCleanupPage(q.ctx(), taskWakeCohort)
		if err != nil {
			return err
		}
		held, err := q.db().ClosedProblemHeldTasks(q.ctx(), db.ClosedProblemHeldTasksParams{BatchSize: taskWakeCohort})
		if err != nil {
			return err
		}
		if len(tasks)+len(held) == 0 {
			recorded, err := q.db().TerminalTaskBacklogRecorded(q.ctx())
			if err != nil || recorded {
				return err
			}
		}
		before, err := q.db().TerminalTaskBacklogCounts(q.ctx())
		if err != nil {
			return err
		}
		for _, task := range tasks {
			state, err := q.db().TaskRecoveryTaskLock(q.ctx(), task.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if !openTask[state] {
				if err := closeTerminalTaskRecords(q, task.ID, db.TaskState(state)); err != nil {
					return err
				}
			}
		}
		for _, task := range held {
			if err := cancelObsoleteProblemHold(q, task.ID); err != nil {
				return err
			}
		}
		after, err := q.db().TerminalTaskBacklogCounts(q.ctx())
		if err != nil {
			return err
		}
		return audit(q, "system:task-lifecycle", "terminal_task_backlog", before, after, auditExtra{})
	})
}

func cancelObsoleteProblemHold(q *Request, id string) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	rows, err := q.db().ClosedProblemHeldTasks(q.ctx(), db.ClosedProblemHeldTasksParams{TaskID: &id, BatchSize: 1})
	if err != nil || len(rows) == 0 {
		return err
	}
	if err := cancelTask(q, id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	reason := "Fleet hold cleared after " + problemCode(rows[0].ProblemSeq) + " closed"
	return audit(q, "task:"+id, "state", "paused", "cancelled", auditExtra{ProjectID: t.ProjectID, Reason: reason})
}
