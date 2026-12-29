package main

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

// A notice is what Fleet itself sends to a conversation: a review verdict, a child's end, a board post. While the task
// waits for an answer or for another task, its writer gets no turn for a notice; the notice stays queued
// (docs/contracts/task-lifecycle.md, "Notices to a waiting task").

const taskWaitsFor = "The task waits for "

// taskWaitError names what the task waits for: the question, who answers and since when, or the required task.
type taskWaitError string

func (e taskWaitError) Error() string { return taskWaitsFor + string(e) }

func fleetNotice(source, requestID string, wake *botWakeProvenance) bool {
	return source == "wake" && wake == nil && !strings.HasPrefix(requestID, "reply:")
}

// heldNotice: m is a notice in a conversation whose notices the task holds back, as one stored reason among rows says.
// Every message that is no notice goes before it.
func (m agentQueued) heldNotice(rows []agentQueued) bool {
	return fleetNotice(m.Source, m.RequestID, m.BotWake) && slices.ContainsFunc(rows, func(x agentQueued) bool {
		return x.SessionID == m.SessionID && x.State == "queued" && strings.HasPrefix(x.Error, taskWaitsFor)
	})
}

// taskKeepsNotice returns a taskWaitError when the conversation is the task's own writer and the task waits.
func taskKeepsNotice(q *Request, s *agentSession, task string) error {
	if task == "" || s.TaskID != task || s.Access != "write" || s.BotID != "" || s.PipelineRunID != "" {
		return nil
	}
	reason, err := waitReason(q, task)
	if err != nil || reason == "" {
		return err
	}
	return unscopedNoVal(q, func() error {
		if reason == "dependency" {
			id, err := q.db().TaskDependencyPending(q.ctx(), task)
			if err != nil {
				return err
			}
			if required, err := taskLoad(q, id); err == nil {
				id = firstString(deref(required.Code), id)
			} else if !errors.Is(err, errNotFound) {
				return err
			}
			return taskWaitError("the required task " + id)
		}
		open, err := q.db().TaskQuestions(q.ctx(), db.TaskQuestionsParams{TaskID: &task, State: ptr("open")})
		if err != nil {
			return err
		}
		for _, row := range open {
			if row.Kind == "acceptance" {
				continue
			}
			if blocks, err := q.db().ProblemQuestionBlocksRecovery(q.ctx(), row.ID); err != nil {
				return err
			} else if blocks {
				who := "a person's"
				switch holder := questionHolder(&row.Class, row.AddressedTo, ownerEmail(q)); {
				case holder == "coordinator":
					who = "the coordinator's"
				case strings.HasPrefix(holder, "bot:"):
					who = "a bot's"
				case holder == ownerEmail(q):
					who = "the owner's"
				}
				return taskWaitError(who + " answer to " + firstString(deref(row.Code), row.ID) + " since " + askedAt(row.AskedAt))
			}
		}
		return taskWaitError("an answer")
	})
}

// noticeStartWaits returns the taskWaitError of a start that a notice made before the task began to wait.
func noticeStartWaits(q *Request, executionID string) (db.BotTurnMessageRow, error) {
	row, err := q.db().BotTurnMessage(q.ctx(), &executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, nil
	}
	if err != nil {
		return row, err
	}
	m, err := messageOf(row.Message)
	if err != nil || !fleetNotice(m.Source, m.RequestID, m.BotWake) {
		return row, err
	}
	s, err := sessionByID(q, m.SessionID)
	if err != nil {
		return row, err
	}
	return row, taskKeepsNotice(q, &s, firstString(s.DeliveryID, s.TaskID))
}

// takeBackNotice returns such a start, before it has a host, to the queue: the conversation is free for the answer.
func takeBackNotice(q *Request, e *dispatchExecution) (bool, error) {
	row, err := noticeStartWaits(q, e.ID)
	if !taskTurnStopped(err) {
		return false, err
	}
	return true, takeBackStart(q, e, row, err.Error())
}

// questionHolder: who answers an open question: its addressee, the coordinator for its own class, else the fallback.
func questionHolder(class, addressedTo *string, fallback string) string {
	c, to := deref(class), deref(addressedTo)
	if c != "owner_action" && c != "owner_decision" && !strings.HasPrefix(to, "bot:") {
		return "coordinator"
	}
	return firstString(to, fallback)
}

func askedAt(t time.Time) string { return t.UTC().Format("15:04 UTC, 2 January") }
