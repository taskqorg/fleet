// Queue advance: a queued task that nothing has started gets a worker session (fleet.md "the queue advances
// automatically"; docs/designs/fleet-pm-agent.md §4a).
package main

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// noWorkerRole: the wait reason of a queued task whose project maps no profile to the worker role.
const noWorkerRole = "no worker role"
const noDesignerRole = "no designer role"

// workerStartRefused: the wait reason of a queued task whose worker session_start was refused (the log has why); the
// next explicit dispatch pass tries again.
const workerStartRefused = "worker start refused"

// taskAutoStart advances eligible tasks under the director's identity. Each
// start has a durable request ID and a refusal leaves the other tasks eligible.
func taskAutoStart(q *Request) error {
	rows, err := q.db().DispStartableTasks(q.ctx(), db.DispStartableTasksParams{DesignerProfile: designProfileID})
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, t := range rows {
		if err := exec(q, "SAVEPOINT task_autostart"); err != nil {
			return err
		}
		if err := autoStartTask(q, t); err != nil {
			if e := exec(q, "ROLLBACK TO SAVEPOINT task_autostart"); e != nil {
				return e
			}
			if t.WaitReason != workerStartRefused {
				log.Printf("task autostart %s: %v", firstString(t.Code, t.ID), err)
			}
			if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID, WaitReason: ptr(workerStartRefused)}); err != nil {
				return err
			}
			continue
		}
		if err := exec(q, "RELEASE SAVEPOINT task_autostart"); err != nil {
			return err
		}
	}
	return nil
}

func profileForRole(settings rawObject, role string) bool {
	return settings != nil && presetSettingsOf(settings).Roles[role] != ""
}

func autoStartTask(q *Request, t db.DispStartableTasksRow) error {
	// message_send can admit a first turn in an existing session without GLOBAL. Recheck under the
	// task row lock that fences new task-bound turns.
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	startable, err := q.db().DispStartableTasks(q.ctx(), db.DispStartableTasksParams{DesignerProfile: designProfileID, TaskID: &t.ID})
	if err != nil || len(startable) == 0 {
		return err
	}
	t = startable[0]
	role, key := "worker", "autostart:"+t.ID
	if t.FullDesign {
		var err error
		role, key, err = designAutoStart(q, t.ID)
		if err != nil || role == "" {
			return err
		}
	} else if t.DesignReductionID != "" {
		if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
			return err
		}
		if pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID); err != nil || pending {
			return err
		}
		if prior, err := q.db().TaskPriorDesignWriterSessions(q.ctx(), &t.ID); err != nil || len(prior) > 0 {
			return err
		}
		// Keep retries idempotent without replaying a worker retired before this reclassification.
		key = "autostart:reclassified:" + t.DesignReductionID
	}
	if !profileForRole(projectSettingsOf(q, t.ProjectID), role) {
		reason := noWorkerRole
		if role == "designer" {
			reason = noDesignerRole
		}
		return q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID, WaitReason: &reason})
	}
	director, err := resolvePersonLive(q, firstString(t.DirectedBy, ownerEmailOf(q.app)))
	if err != nil {
		return err
	}
	if !mayWriteProject(director) || !mayAccessProjectID(director, t.ProjectID) {
		const permissionWait = "permission"
		if t.WaitReason == permissionWait {
			return nil
		}
		return q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID, WaitReason: ptr(permissionWait)})
	}
	text := autoStartText(t)
	if role == "designer" {
		text += "\n\nPrepare a private design proposal for the owner's selection and post its draft pictures as a decision card (question_ask with choice.unsealedArtifacts). Follow the project rules."
	} else if t.FullDesign {
		text += "\n\nImplement the owner's current design selection using the retained inputs supplied with this turn."
	} else {
		text += "\n\nFleet started this session because the task was queued and nothing had started it. Do the task under the project rules."
	}
	r := contract.SessionStartRequest{ProjectId: &t.ProjectID, TaskId: &t.ID, Role: &role, RequestId: &key, Text: &text}
	person, body := q.person, q.body
	q.person, q.body = director, jsonBytes(r)
	defer func() { q.person, q.body = person, body }()
	out, err := sessionStart(q, &r)
	if err != nil {
		return err
	}
	if out.NextAction != nil {
		return fail(409, *out.NextAction)
	}
	if t.WaitReason != "" {
		return q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID})
	}
	return nil
}

func designAutoStart(q *Request, id string) (string, string, error) {
	t, err := taskLoad(q, id)
	if err != nil {
		return "", "", err
	}
	if reason, err := waitReason(q, id); err != nil || reason != "" {
		return "", "", err
	}
	choice, err := designSelection(q, t)
	if err != nil {
		return "", "", err
	}
	blocked, err := q.db().DispDesignPreviewBlocked(q.ctx(), &id)
	if err != nil || blocked {
		return "", "", err
	}
	if hasDesignSelection(choice) {
		writer, err := designWriter(choice)
		if err != nil || writer != "" {
			return "", "", err
		}
		pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
		if err != nil || pending {
			return "", "", err
		}
		return "worker", "autostart:implement:" + choice.ID, nil
	}
	card, err := q.db().DispLatestDesignCard(q.ctx(), &id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	var withdrawalID string
	var withdrawnAt pgtype.Timestamptz
	if card.State == db.QuestionStateWithdrawn {
		withdrawalID = card.ID
		withdrawnAt = pgtype.Timestamptz{Time: card.UpdatedAt, Valid: true}
	}
	reserved, err := q.db().DispDesignPreviewReserved(q.ctx(), db.DispDesignPreviewReservedParams{
		TaskID: &id, DesignerProfile: designProfileID, WithdrawnAt: withdrawnAt,
	})
	if err != nil || reserved {
		return "", "", err
	}
	return "designer", "autostart:design:" + id + ":" + withdrawalID, nil
}

// autoStartText gives the agent the task as written.
func autoStartText(t db.DispStartableTasksRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s: %s\n", firstString(t.Code, t.ID), t.Title)
	if s := strings.TrimSpace(t.ExpectedOutcome); s != "" {
		fmt.Fprintf(&b, "\nExpected outcome:\n%s\n", s)
	}
	return b.String()
}
