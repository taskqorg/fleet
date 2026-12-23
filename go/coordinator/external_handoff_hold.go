package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// While a task is taken over outside Fleet, Fleet starts no agent for it by itself until it is given back
// (docs/contracts/task-lifecycle.md, "Taken over outside Fleet"). Unlike a stopped task, a merge stays possible and a
// person can still start a run.

const (
	takeoverHoldPrefix     = "Taken over outside Fleet"
	takeoverHoldWaitReason = "taken over outside Fleet"
	// takeoverForgotten: the recovery Problem of a takeover that nobody recorded or refreshed for problemStuckLimit.
	takeoverForgotten = "takeover_forgotten"
)

type takeoverHold struct{ Ref, Reason string }

func takeoverHeld(message string) bool { return strings.HasPrefix(message, takeoverHoldPrefix) }

// taskTakeoverHold: the takeover that holds automatic starts of this task, nil without one. It ends with
// task_external_handoff_end, with the task, and with the merge or closing of the pull request. An old observation, a
// new head or another run does not give the task back, so none of them is read here.
func taskTakeoverHold(q *Request, t db.Task) (*takeoverHold, error) {
	if t.ProjectID == nil || !openTask[string(t.State)] {
		return nil, nil
	}
	h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: *t.ProjectID, TaskID: t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !h.Active {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	known, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
		ProjectID: h.ProjectID, Repo: h.Repository, Provider: h.Provider, ForgeHost: h.Host, Branch: h.Branch, Number: h.PullNumber,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil && known.ObservedAt.Valid && known.ObservedAt.Time.After(h.ObservedAt) &&
		!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened") {
		return nil, nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		// An unreadable record proves no merge.
		if pr, err := scopedRetainedDelivery(q, proof); err == nil && pr.Number == h.PullNumber &&
			strings.EqualFold(pr.Repo, h.Repository) && deliveryLanded(contract.DeliveryStage(pr.Stage)) {
			return nil, nil
		}
	}
	by := "an operator"
	receipt, err := q.db().ExternalHandoffGenerationReceipt(q.ctx(), db.ExternalHandoffGenerationReceiptParams{
		ProjectID: h.ProjectID, TaskID: h.TaskID, Generation: h.Generation,
	})
	if err == nil {
		by = firstString(deref(receipt.Principal), receipt.Actor)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	url := fmt.Sprintf("https://%s/%s/pull/%d", h.Host, h.Repository, h.PullNumber)
	return &takeoverHold{url, fmt.Sprintf("%s by %s. Fleet starts no agent for this task by itself until the takeover is ended (task_external_handoff_end) or %s is merged or closed.",
		takeoverHoldPrefix, by, url)}, nil
}

// personRequests: a person makes this request, not an agent run or a machine on a person's behalf.
func personRequests(q *Request) bool {
	return q.person != nil && q.agent == "" && q.host == nil && q.caller == nil && !q.person.machine() && !isManagedMachinePrincipal(q.person)
}

// automaticTaskStart: nobody asked for this start of the task's own conversation. Not automatic: a person's request or
// message; a start by a run of the same task; a replaced start and the steps of a pipeline that already go on.
// Independent reviews and a bot's own conversation are no run of the taken-over work.
func automaticTaskStart(q *Request, s *agentSession, taskID string, prov *agentProvenance) bool {
	if taskID == "" || s.BotID != "" || s.ReviewTaskID != "" || s.Role == "reviewer" {
		return false
	}
	if prov == nil {
		prov = &agentProvenance{SentBy: "Fleet"}
	}
	if prov.AutomationSource != "" {
		return prov.AutomationSource == "child-result"
	}
	if prov.Source == "trigger" {
		return true
	}
	if personRequests(q) || q.agentRunTask == taskID {
		return false
	}
	return prov.SentBy == "Fleet" || q.agent != "" || strings.HasPrefix(prov.TraceActor, "execution:")
}

// checkTakeoverStart refuses an automatic start of a task that is taken over. taskTurnStopped keeps its message queued.
// An answer goes first when a person's message waits behind it in the conversation: that person starts the run.
func checkTakeoverStart(q *Request, s *agentSession, taskID string, prov *agentProvenance) error {
	t, err := taskLoad(q, taskID)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	hold, err := taskTakeoverHold(q, t)
	if err != nil || hold == nil {
		return err
	}
	if prov != nil && prov.Reply {
		waiting, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &s.ID, State: ptr("queued")})
		if err != nil {
			return err
		}
		for _, m := range waiting {
			if m.SentBy != "Fleet" && !strings.HasPrefix(m.TraceActor, "execution:") {
				return nil
			}
		}
	}
	return fail(409, hold.Reason)
}

// dispatchTakenOver keeps an automatic start that no host has yet, and records why it waits.
func dispatchTakenOver(q *Request, e *dispatchExecution) (bool, error) {
	if !e.AutomaticStart {
		return false, nil
	}
	id, err := q.db().ExecutionTaskOf(q.ctx(), e.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && id == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t, err := taskLoad(q, *id)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	hold, err := taskTakeoverHold(q, t)
	if err != nil || hold == nil {
		return false, err
	}
	if deref(e.WaitDetail) == hold.Reason {
		return true, nil
	}
	return true, q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{
		ID: e.ID, WaitReason: ptr(takeoverHoldWaitReason), WaitDetail: &hold.Reason,
	})
}

// resumeAfterTakeover lets the automatic work go on. The time of the takeover does not count against the recovery
// window; the spent recovery turns and the run budget stay as they are. The task wake and the queue decide the next run.
func resumeAfterTakeover(q *Request, t db.Task) error {
	if err := problemClose(q, taskRecoveryCause(t.ID, takeoverForgotten)); err != nil {
		return err
	}
	if !openTask[string(t.State)] {
		return nil
	}
	if err := q.db().TaskRecoveryExtend(q.ctx(), db.TaskRecoveryExtendParams{TaskID: t.ID, Deadline: tstz(time.Now().Add(recoveryWindow))}); err != nil {
		return err
	}
	wakeDispatchAfter(q)
	return wakeTask(q, t.ID)
}

// endSettledTakeover ends the takeover of a pull request that the forge shows merged or closed.
func endSettledTakeover(q *Request, t db.Task, repo, number, reason string) error {
	if t.ProjectID == nil {
		return nil
	}
	h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: *t.ProjectID, TaskID: t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!h.Active || !strings.EqualFold(h.Repository, repo) || fmt.Sprint(h.PullNumber) != number) {
		return nil
	}
	if err != nil {
		return err
	}
	ended, err := q.db().ExternalHandoffUpdate(q.ctx(), db.ExternalHandoffUpdateParams{
		ProjectID: h.ProjectID, TaskID: h.TaskID, ExecutionID: h.ExecutionID, ExpectedGeneration: h.Generation,
		HeadSha: h.HeadSha, ObservedAt: tsOf(&h.ObservedAt), Active: false,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := audit(q, "task:"+t.ID, "external-handoff", h, ended, auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
		return err
	}
	return resumeAfterTakeover(q, t)
}

// auditForgottenTakeovers raises a Problem for a takeover that nobody recorded or refreshed for problemStuckLimit, and
// again after another limit when it was closed. The 30-minute rule brings it to the duty bot or the owner.
func auditForgottenTakeovers(ctx context.Context, a *App, now time.Time) error {
	before := tstz(now.Add(-problemStuckLimit))
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().ExternalHandoffsForgotten(q.ctx(), db.ExternalHandoffsForgottenParams{Before: before})
		return err
	}); err != nil {
		return err
	}
	for _, id := range ids {
		if err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			if due, err := q.db().ExternalHandoffsForgotten(q.ctx(), db.ExternalHandoffsForgottenParams{Before: before, TaskID: &id}); err != nil || len(due) == 0 {
				return err
			}
			t, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			hold, err := taskTakeoverHold(q, t)
			if err != nil || hold == nil {
				return err
			}
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID),
				fmt.Sprintf("Nobody has confirmed the takeover for %d hours. %s", int(problemStuckLimit.Hours()), hold.Reason), takeoverForgotten)
		}); err != nil {
			log.Printf("forgotten takeover of task %s: %v", id, err)
		}
	}
	return nil
}
