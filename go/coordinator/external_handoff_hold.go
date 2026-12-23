package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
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
// task_external_handoff_end, with the task, and with the merge or closing of the pull request (endObservedTakeover).
// An old observation, a new head or another run does not give the task back, so none of them is read here. Dispatch
// asks this for each held start and message on every pass: only reads by primary key belong here.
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

// personRequests: a person makes this request, not an agent run, a machine on a person's behalf, or Fleet in a
// person's name.
func personRequests(q *Request) bool {
	return q.person != nil && q.agent == "" && q.host == nil && q.caller == nil && !q.borrowedPerson &&
		!q.person.machine() && !isManagedMachinePrincipal(q.person)
}

// borrowsPerson: call it before q.person is replaced by the director a start runs for. A start that Fleet or an agent
// makes stays automatic whatever name it carries. The result restores q.
func borrowsPerson(q *Request) func() {
	before, asker := q.borrowedPerson, q.asker
	q.borrowedPerson = before || q.person == nil || q.agent != ""
	q.asker = firstString(asker, actor(q, "fleet"))
	return func() { q.borrowedPerson, q.asker = before, asker }
}

// sendsPersonDecision: the messages sent until the result is called carry the decision of the person who makes this
// request, although Fleet writes them. Without a person nothing changes. Who starts the run is a wider question than the
// takeover: a machine login and an outside agent decide too (decided).
func sendsPersonDecision(q *Request) func() {
	before, decided := q.personDecision, q.decided
	q.personDecision = before || personRequests(q)
	q.decided = decided || !fleetStart(asks(q, fleetWake))
	return func() { q.personDecision, q.decided = before, decided }
}

// carriesPerson is sendsPersonDecision for what Fleet does later, in its own request, with what by has decided or sent:
// a recorded answer, the actor of a run. A name that Fleet can also carry in its own act needs more proof (carriesAsker).
func carriesPerson(q *Request, by string) func() {
	before, decided, asker := q.personDecision, q.decided, q.asker
	q.asker, q.decided = firstString(by, asker), decided || !fleetActor(by)
	p := q.peopleSnapshot().person(by)
	q.personDecision = before || personEmail.MatchString(by) && (p == nil || !p.machine() && !isManagedMachinePrincipal(p))
	return func() { q.personDecision, q.decided, q.asker = before, decided, asker }
}

// passesTakeover: a person decides here about a task that is taken over. What only waits for the end of the takeover (held
// messages, held starts, the task wake) is then no pending work.
func passesTakeover(q *Request, t db.Task) (bool, error) {
	if !q.personDecision {
		return false, nil
	}
	hold, err := taskTakeoverHold(q, t)
	return hold != nil, err
}

// workBesideTakeover: the task has queued or running work, or an answer on its way, that no takeover holds.
func workBesideTakeover(q *Request, taskID string) (bool, error) {
	pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &taskID, IncludeReplies: true, HeldPrefix: takeoverHoldPrefix})
	if err != nil || pending {
		return pending, err
	}
	active, err := q.db().TaskActiveLinkedExecutionCount(q.ctx(), &taskID)
	if err != nil || active == 0 {
		return false, err
	}
	held, err := q.db().TaskHeldStartCount(q.ctx(), &taskID)
	return active > held, err
}

// startYieldsToPerson: a takeover holds this start, and a person decides now. submitTaskContinuation takes it back.
func startYieldsToPerson(q *Request, id string) (bool, error) {
	if !q.personDecision {
		return false, nil
	}
	return startHeldByTakeover(q, id)
}

// takeBackHeldStart makes room in the conversation for the run of a person's decision.
func takeBackHeldStart(q *Request, sid string) error {
	active, err := agentActive(q, sid)
	if err != nil || active == nil {
		return err
	}
	if yields, err := startYieldsToPerson(q, active.ID); err != nil || !yields {
		return err
	}
	e, err := executionGetAs[dispatchExecution](q, active.ID)
	if err != nil {
		return err
	}
	hold, err := executionTakeoverHold(q, e.ID)
	if err != nil || hold == nil {
		return err
	}
	row, err := q.db().BotTurnMessage(q.ctx(), &e.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return takeBackStart(q, &e, row, hold.Reason)
}

// automaticMessage: nobody asked for the run that this message starts. It is decided once, when the message is sent, and
// kept with it: the request that later promotes the queue can be anybody's.
func automaticMessage(q *Request, taskID, source string) bool {
	switch {
	case q.personDecision:
		return false
	case q.borrowedPerson || source == "wake" || source == "trigger":
		return true
	case source == "transition":
		return !personRequests(q)
	}
	return q.agent != "" && q.agentRunTask != taskID
}

// automatic: automaticMessage of a queued message. One queued before Fleet recorded it is judged by its sender.
func (m *agentQueued) automatic() bool {
	return sentAutomatically(m.Automatic, m.SentBy, m.TraceActor)
}

func sentAutomatically(mark *bool, sentBy, traceActor string) bool {
	if mark != nil {
		return *mark
	}
	return sentBy == "Fleet" || strings.HasPrefix(traceActor, "execution:")
}

// carriesAsker is carriesPerson for the result of a run: who asked for it. The name alone proves nothing, because a timed
// trigger is sent in the name of the person who saved it: a run that started automatically is no person's act. Fleet
// never acts in the name of an outside agent, so that name does prove whose act it is. For a result that goes to a bot, a
// run that another bot run started was asked for by whoever asked for that run, back to the first one.
func carriesAsker(q *Request, executionID string, toBot bool) (func(), error) {
	none := func() {}
	for {
		asked, err := q.db().BotTurnMessage(q.ctx(), &executionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return none, nil
		}
		if err != nil {
			return none, err
		}
		if by, ok := strings.CutPrefix(asked.TraceActor, "execution:"); ok && toBot && by != executionID {
			if bot, err := q.db().ExecutionBotID(q.ctx(), by); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return none, err
			} else if bot != "" {
				executionID = by
				continue
			}
		}
		m, err := messageOf(asked.Message)
		if err != nil || sentAutomatically(m.Automatic, m.SentBy, asked.TraceActor) && !strings.HasPrefix(asked.TraceActor, "agent-connection:") {
			return none, err
		}
		if m.Source == "wake" { // a result that already answered a person's request (automaticMessage)
			before := q.personDecision
			q.personDecision = true
			return func() { q.personDecision = before }, nil
		}
		return carriesPerson(q, asked.TraceActor), nil
	}
}

// automaticTaskStart: nobody asked for this start of the task's own conversation. Not automatic: a person's message or
// decision; a start by a run of the same task; a replaced start and the steps of a pipeline that already go on.
// Independent reviews and a bot's own conversation are no run of the taken-over work.
func automaticTaskStart(s *agentSession, taskID string, prov *agentProvenance) bool {
	if taskID == "" || s.BotID != "" || s.ReviewTaskID != "" || s.Role == "reviewer" {
		return false
	}
	if prov == nil {
		return true
	}
	if prov.AutomationSource != "" {
		return prov.AutomationSource == "child-result"
	}
	return prov.Automatic == nil || *prov.Automatic
}

// checkTakeoverStart refuses an automatic start of a task that is taken over. taskTurnStopped keeps its message queued.
func checkTakeoverStart(q *Request, taskID string) error {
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
	return fail(409, hold.Reason)
}

// executionTakeoverHold: the takeover that holds this automatic start.
func executionTakeoverHold(q *Request, id string) (*takeoverHold, error) {
	taskID, err := q.db().ExecutionTaskOf(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && taskID == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := taskLoad(q, *taskID)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return taskTakeoverHold(q, t)
}

// startHeldByTakeover: a takeover keeps this automatic start from its host.
func startHeldByTakeover(q *Request, id string) (bool, error) {
	e, err := executionMaybe(q, id)
	if err != nil || e == nil || !e.AutomaticStart || e.State != "preparing" || e.HostID != nil {
		return false, err
	}
	hold, err := executionTakeoverHold(q, id)
	return hold != nil, err
}

// dispatchTakenOver keeps an automatic start that no host has yet, and records why it waits. When a person's message
// waits behind it in the conversation, the start goes back to where it came from, so the person's run is first.
func dispatchTakenOver(q *Request, e *dispatchExecution) (bool, error) {
	if !e.AutomaticStart {
		return false, nil
	}
	hold, err := executionTakeoverHold(q, e.ID)
	if err != nil || hold == nil {
		return false, err
	}
	waiting, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &e.SessionID, State: ptr("queued")})
	if err != nil {
		return true, err
	}
	if slices.ContainsFunc(waiting, func(m agentQueued) bool { return !m.automatic() }) {
		row, err := q.db().BotTurnMessage(q.ctx(), &e.ID)
		if err == nil {
			return true, takeBackStart(q, e, row, hold.Reason)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return true, err
		}
	}
	if deref(e.WaitDetail) == hold.Reason {
		return true, nil
	}
	return true, q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{
		ID: e.ID, WaitReason: ptr(takeoverHoldWaitReason), WaitDetail: &hold.Reason,
	})
}

// takenBackTurn: what a turn had beyond its message, kept with the message that starts it again.
type takenBackTurn struct {
	Host         string `json:"host,omitempty"` // the turn was bound to this host
	FreshContext bool   `json:"freshReviewContext,omitempty"`
	Reply        bool   `json:"reply,omitempty"` // admitted as the reply to a decision
}

func (b *takenBackTurn) fields() any {
	return struct {
		FreshContext bool `json:"freshReviewContext,omitempty"`
	}{b.FreshContext}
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

// endObservedTakeover ends the takeover of a pull request that Fleet has seen merged or closed since it was taken over.
// Its read has no index, so the task wake and the audit call it, never dispatch.
func endObservedTakeover(q *Request, t db.Task) error {
	if t.ProjectID == nil {
		return nil
	}
	h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: *t.ProjectID, TaskID: t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !h.Active {
		return nil
	}
	if err != nil {
		return err
	}
	known, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
		ProjectID: h.ProjectID, Repo: h.Repository, Provider: h.Provider, ForgeHost: h.Host, Branch: h.Branch, Number: h.PullNumber,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	settled := err == nil && known.ObservedAt.Valid && known.ObservedAt.Time.After(h.ObservedAt) &&
		!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened")
	if !settled {
		proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			// An unreadable record proves no merge.
			pr, err := scopedRetainedDelivery(q, proof)
			settled = err == nil && pr.Number == h.PullNumber && strings.EqualFold(pr.Repo, h.Repository) &&
				deliveryLanded(contract.DeliveryStage(pr.Stage))
		}
	}
	if !settled {
		return nil
	}
	return endSettledTakeover(q, t, h.Repository, fmt.Sprint(h.PullNumber), "Fleet has seen the pull request merged or closed")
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
			// A settled takeover leaves the list here, so it never keeps a forgotten one out of it.
			if err := endObservedTakeover(q, t); err != nil {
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
