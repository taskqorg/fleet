package main

import (
	"errors"
	"fmt"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// taskRetry reopens a failed task in place and admits one new run through the normal queue
// (docs/contracts/task-lifecycle.md, Task retry). avoidHost rides on that run's start request only.
func taskRetry(q *Request, r *contract.TaskRetryRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	id := r.TaskId
	if !idOK(id) {
		return none, fail(400, "Expected taskId")
	}
	reason := strings.TrimSpace(r.Reason)
	if reason == "" {
		return none, fail(400, "Expected reason")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return none, err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return none, err
	}
	if q.person == nil || !mayWriteProject(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return none, fail(403, "Retry needs write access on the task project")
	}
	last, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	requestID := ""
	if rid := deref(r.RequestId); rid != "" {
		requestID = "task-retry:" + id + ":" + rid
		if deref(last.SessionID) != "" {
			sent, err := messagesBySession(q, deref(last.SessionID), &requestID)
			if err != nil {
				return none, err
			}
			if len(sent) > 0 {
				return taskDetail(q, id) // a replay returns the first result
			}
		}
	}
	if t.State != db.TaskStateFailed {
		return none, fail(409, fmt.Sprintf("Task is %s: only a failed task can be retried", t.State))
	}
	if _, _, installed, err := retainedTaskInstallation(q, t, nil); err != nil {
		return none, err
	} else if installed {
		return none, fail(409, "The task has a retained installation: use the installed-delivery recovery control")
	}
	host := strings.TrimSpace(deref(r.AvoidHost))
	if host != "" {
		if ok, err := knownHost(q, host); err != nil {
			return none, err
		} else if !ok {
			return none, fail(400, "Unknown host "+host)
		}
	}
	e, err := executionMaybe(q, last.ID)
	if err != nil {
		return none, err
	}
	// Failing the task released its sessions; the retry reopens the one that ran it, and the host prepares the worktree again.
	if e != nil && e.SessionID != "" {
		if prior, err := sessionMaybe(q, e.SessionID); err != nil {
			return none, err
		} else if prior != nil && prior.ArchivedAt != nil && taskContinuationScope(t, e, prior) {
			if _, err := unarchiveSession(q, *prior, "task_retry: "+reason); err != nil {
				return none, err
			}
		}
	}
	s, err := checkTaskContinuationSession(q, t, e, true, false)
	if err != nil {
		return none, err
	}
	if requestID == "" {
		requestID = "task-retry:" + id + ":" + newID()
	}
	if _, err := taskTransition(q, id, "retry", ""); err != nil {
		return none, err
	}
	q.avoidHost = host
	input := fmt.Sprintf("Fleet retry of failed task %s. Inspect the failed run and its error, resume the existing task and worktree from retained work, and record the result with worker_done.\n\nRetry reason:\n%s",
		firstString(deref(t.Code), t.Title), reason)
	continued, err := submitTaskContinuation(q, s, requestID, input)
	q.avoidHost = ""
	if err != nil {
		return none, err
	}
	if continued == nil {
		return none, fail(409, "The task's conversation is busy; retry again when it is idle")
	}
	if err := audit(q, "task:"+id, "retry", "failed", "queued", auditExtra{ProjectID: t.ProjectID, Reason: reason, Note: host}); err != nil {
		return none, err
	}
	if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{TaskID: &id}); err != nil {
		return none, err
	}
	return taskDetail(q, id)
}
