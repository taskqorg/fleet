// A task that reaches completed or cancelled closes the questions, approval cards and task-recovery Problems linked to
// it directly (docs/contracts/task-lifecycle.md, Terminal task links). One rule serves both the state-change
// transaction and the one-time backlog pass.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// terminalLinksBacklogTask is the task whose audit trail records the backlog pass (T-FLT-992).
const terminalLinksBacklogTask = "T-FLT-992"

// closeTerminalTaskLinks withdraws the open questions and approvals with question.task_id = t.ID and closes the open
// task-recovery Problems with data.taskId = t.ID, each with a reason naming the task and its terminal state. Ownership
// is the direct link only. A question the existing lifecycle rules also match keeps their specific reason after the
// task context. It runs in the caller's transaction, so a failure rolls the state change back with it.
func closeTerminalTaskLinks(q *Request, t db.Task, state string) error {
	name := firstString(deref(t.Code), t.ID)
	why := fmt.Sprintf("Task %s %s", name, state)
	specific := map[string]string{}
	stale, err := q.db().StaleLifecycleDecisions(q.ctx(), db.StaleLifecycleDecisionsParams{TaskID: &t.ID})
	if err != nil {
		return err
	}
	for _, row := range stale {
		if row.Reason != "" && row.Reason != "Task reached a terminal state: "+state {
			specific[row.ID] = row.Reason
		}
	}
	ids, err := q.db().TaskDirectOpenQuestions(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		reason := why
		if s := specific[id]; s != "" {
			reason += ": " + s
		} else if state == "completed" {
			card, err := q.db().TaskQuestion(q.ctx(), id)
			if err != nil {
				return err
			}
			keep, err := keepCompletedFplanRound(q, card, t)
			if err != nil {
				return err
			}
			if keep {
				continue
			}
		}
		if err := withdrawLifecycleDecision(q, id, t.ProjectID, reason); err != nil {
			return err
		}
	}
	problems, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	pids := make([]string, 0, len(problems))
	for _, p := range problems {
		pids = append(pids, p.ID)
	}
	return problemsCloseIDsWithNote(q, pids, "cleared", why)
}

// terminalLinkCounts is what the backlog pass records before and after.
type terminalLinkCounts struct {
	Questions        int64 `json:"questions"`
	Approvals        int64 `json:"approvals"`
	RecoveryProblems int64 `json:"taskRecoveryProblems"`
	OpenProblems     int64 `json:"openProblems"`
}

func readTerminalLinkCounts(ctx context.Context, a *App) (terminalLinkCounts, error) {
	var c terminalLinkCounts
	err := a.store.Read(ctx, nil, func(q *Request) error {
		r, err := q.db().TerminalTaskLinkCounts(q.ctx())
		c = terminalLinkCounts{r.Questions, r.Approvals, r.RecoveryProblems, r.OpenProblems}
		return err
	})
	return c, err
}

// terminalTaskLinksBacklog applies closeTerminalTaskLinks to every task already completed or cancelled and records
// the counts before and after on recordCode's task, once. A failed read or a failed task group fails the pass for a
// retry; a retry starts again from the current open set, so no stale page is replayed, and a later task is still
// processed after a failed one. Counts that could not be read are never recorded as zero.
func terminalTaskLinksBacklog(ctx context.Context, a *App, recordCode string) error {
	var recordID, projectID string
	var before []byte
	var done bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		id, err := q.db().TaskIDByCode(q.ctx(), recordCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // no task to record on (a store without it): nothing to run
		}
		if err != nil {
			return err
		}
		recordID = id
		t, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		projectID = deref(t.ProjectID)
		rec, err := q.db().TerminalTaskLinkBacklogRecord(q.ctx(), id)
		before, done = rec.Before, rec.Done
		return err
	}); err != nil {
		return err
	}
	if recordID == "" || done {
		return nil
	}
	extra := auditExtra{ProjectID: optStr(projectID)}
	if string(before) == "" || string(before) == "null" {
		c, err := readTerminalLinkCounts(ctx, a)
		if err != nil {
			return err
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			extra.Reason = "Backlog pass started"
			return audit(q, "task:"+recordID, "terminal_links_backlog_before", nil, c, extra)
		}); err != nil {
			return err
		}
		before, _ = json.Marshal(c)
	}
	var failures []error
	var after int64
	for ctx.Err() == nil {
		var page []db.TerminalTaskLinkTasksRow
		if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
			page, err = q.db().TerminalTaskLinkTasks(q.ctx(), db.TerminalTaskLinkTasksParams{AfterSeq: after, Lim: 100})
			return err
		}); err != nil {
			return errors.Join(append(failures, err)...)
		}
		for _, row := range page {
			after = row.Seq
			if err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				if err := q.db().TaskLifecycleLock(q.ctx(), row.ID); err != nil {
					return err
				}
				t, err := taskLoad(q, row.ID)
				if err != nil {
					return err
				}
				if s := string(t.State); s == "completed" || s == "cancelled" {
					return closeTerminalTaskLinks(q, t, s)
				}
				return nil
			}); err != nil {
				log.Printf("terminal task links: task %s: %v", row.ID, err)
				failures = append(failures, fmt.Errorf("task %s: %w", row.ID, err))
			}
		}
		if len(page) < 100 {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	c, err := readTerminalLinkCounts(ctx, a)
	if err != nil {
		return err
	}
	var prev terminalLinkCounts
	if err := json.Unmarshal(before, &prev); err != nil {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		extra.Reason = fmt.Sprintf("Terminal task links closed. Questions %d to %d, approvals %d to %d, task-recovery Problems %d to %d, open Problems %d to %d",
			prev.Questions, c.Questions, prev.Approvals, c.Approvals, prev.RecoveryProblems, c.RecoveryProblems, prev.OpenProblems, c.OpenProblems)
		return audit(q, "task:"+recordID, "terminal_links_backlog", prev, c, extra)
	})
}
