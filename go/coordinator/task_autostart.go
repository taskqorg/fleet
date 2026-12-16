// Queue advance: a queued task that nothing has started gets a worker session (fleet.md "the queue advances
// automatically"; docs/designs/fleet-pm-agent.md §4a).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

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
func (a *App) taskAutoStart(ctx context.Context) error {
	var rows []db.DispStartableTasksRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		_, span := obs.Start(q.ctx(), "dispatch.startup.startable-tasks", obs.KindCheck)
		var err error
		rows, err = q.db().DispStartableTasks(q.ctx(), db.DispStartableTasksParams{DesignerProfile: designProfileID})
		span.End(err)
		return err
	}); err != nil {
		return err
	}
	for _, t := range rows {
		if err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return autoStartTask(q, t.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

func profileForRole(settings rawObject, role string) bool {
	return settings != nil && presetSettingsOf(settings).Roles[role] != ""
}

func autoStartTask(q *Request, id string) error {
	// message_send can admit a first turn in an existing session without GLOBAL. Recheck under the
	// task row lock that fences new task-bound turns.
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	startable, err := q.db().DispStartableTasks(q.ctx(), db.DispStartableTasksParams{DesignerProfile: designProfileID, TaskID: &id})
	if err != nil || len(startable) == 0 {
		return err
	}
	t := startable[0]
	if err := withSavepoint(q, func(q *Request) error {
		return admitAutostartTask(q, t)
	}); err != nil {
		if t.WaitReason != workerStartRefused {
			log.Printf("task autostart %s: %v", firstString(t.Code, t.ID), err)
		}
		return q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID, WaitReason: ptr(workerStartRefused)})
	}
	return nil
}

func admitAutostartTask(q *Request, t db.DispStartableTasksRow) error {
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
		text += designBrief
	} else if t.FullDesign {
		text += implementationBrief
	} else {
		text += queuedBrief
	}
	r := contract.SessionStartRequest{ProjectId: &t.ProjectID, TaskId: &t.ID, Role: &role, RequestId: &key, Text: &text}
	person, body, auto := q.person, q.body, q.coordinatorAutostart
	q.person, q.body, q.coordinatorAutostart = director, jsonBytes(r), true
	defer func() { q.person, q.body, q.coordinatorAutostart = person, body, auto }()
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

const (
	designBrief         = "\n\nPrepare a private design proposal for the owner's selection and post its draft pictures as a decision card (question_ask with choice.unsealedArtifacts). Follow the project rules."
	implementationBrief = "\n\nImplement the owner's current design selection using the retained inputs supplied with this turn."
	queuedBrief         = "\n\nFleet started this session because the task was queued and nothing had started it. Do the task under the project rules."
)

// Refresh only coordinator-generated task starts. A later explicit message
// on the same session must not be rewritten when the task changes.
func refreshQueuedBrief(q *Request, e *dispatchExecution) error {
	if e.Dispatch == nil || string(e.rest["coordinatorAutostart"]) != "true" {
		return nil
	}
	input := deref(e.Dispatch.Input)
	if !strings.HasPrefix(input, "Task ") {
		return nil
	}
	for _, tail := range []string{designBrief, implementationBrief, queuedBrief} {
		if !strings.HasSuffix(input, tail) {
			continue
		}
		s, err := dispatchSessionByID(q, e.SessionID)
		if err != nil {
			return err
		}
		if s.TaskID != deref(e.TaskID) || !strings.HasPrefix(deref(s.row.StartRequest), deref(e.projectID())+":autostart:") {
			return nil
		}
		// Provenance: the generated text is the session's first run only. A later turn, even one that quotes the
		// generated brief, is an explicit message and is never rewritten (T-FLT-1142).
		turns, err := q.db().ExecutionTurnsOfSession(q.ctx(), s.ID)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(turns, func(r db.ExecutionTurnsOfSessionRow) bool { return r.Kind == "agent_run" }); i < 0 || turns[i].ID != e.ID {
			return nil
		}
		t, err := q.db().TaskGet(q.ctx(), s.TaskID)
		if err != nil {
			return err
		}
		if strings.HasPrefix(input, "Task "+firstString(deref(t.Code), t.ID)+": ") {
			e.Dispatch.Input = ptr(autoStartText(db.DispStartableTasksRow{ID: t.ID, Code: deref(t.Code), Title: t.Title, ExpectedOutcome: deref(t.ExpectedOutcome)}) + tail)
		}
		break
	}
	return nil
}
