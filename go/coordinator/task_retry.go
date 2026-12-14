package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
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
	if err := taskRetryAuthority(q, deref(t.ProjectID)); err != nil {
		return none, err
	}
	last, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	requestID := ""
	if rid := deref(r.RequestId); rid != "" {
		requestID = "task-retry:" + id + ":" + rid
		var first []byte
		err := q.tx.QueryRow(q.ctx(), `SELECT payload->'fallback'->'reply' FROM audit_log
			WHERE target=$1 AND field='retry' AND payload->'fallback'->>'requestId'=$2`, "task:"+id, rid).Scan(&first)
		if err == nil && len(first) > 0 {
			var reply contract.TaskDetail
			return reply, json.Unmarshal(first, &reply) // a replay returns the first result
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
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
		if ok, err := hostRegisteredFor(q, host, deref(t.ProjectID)); err != nil {
			return none, err
		} else if !ok {
			return none, fail(400, "Host "+host+" is not registered in the project")
		}
	}
	e, err := executionMaybe(q, last.ID)
	if err != nil {
		return none, err
	}
	s, err := retrySession(q, t, e, reason)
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
	if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{TaskID: &id}); err != nil {
		return none, err
	}
	reply, err := taskDetail(q, id)
	if err != nil {
		return none, err
	}
	var fallback json.RawMessage
	if rid := deref(r.RequestId); rid != "" {
		fallback = jsonBytes(map[string]any{"requestId": rid, "reply": reply})
	}
	return reply, audit(q, "task:"+id, "retry", "failed", "queued", auditExtra{ProjectID: t.ProjectID, Reason: reason, Note: host, Fallback: fallback})
}

// taskRetryAuthority: the project's PM bot, the coordinator or a person, each with current write access on the project.
func taskRetryAuthority(q *Request, project string) error {
	denied := fail(403, "Retry needs write access on the task project")
	if q.person == nil || !mayWriteProject(q.person) || !mayAccessProjectID(q.person, project) {
		return denied
	}
	if q.agent == "" {
		return nil
	}
	e, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:"))
	if err != nil {
		return err
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if s.BotID == "" {
		return fail(403, "Only the project's PM bot may retry a task as an agent")
	}
	bot, err := readBotFull(q, s.BotID)
	if err != nil {
		return err
	}
	if checkTechnicalBlockerBot(q, &bot, project) != nil {
		return fail(403, "Only the project's PM bot may retry a task as an agent")
	}
	return nil
}

// hostRegisteredFor: a host record that is not removed and belongs to no other project.
func hostRegisteredFor(q *Request, host, project string) (bool, error) {
	return unscoped(q, func() (bool, error) {
		if removed, err := q.db().HostRemovedByHostID(q.ctx(), host); err != nil || removed {
			return false, err
		}
		var scope *string
		err := q.tx.QueryRow(q.ctx(), `SELECT project_id FROM host WHERE host_id=$1`, host).Scan(&scope)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil && (scope == nil || *scope == "" || *scope == project), err
	})
}

// retrySession picks the conversation that takes the retried run: the first idle, authorized session of the task,
// in ascending id order (the lock order). Failing the task released its sessions; only the chosen one is reopened
// and the host prepares its worktree again. An unconfirmed latest run is refused until reconciled.
func retrySession(q *Request, t db.Task, latest *agentExecution, reason string) (*agentSession, error) {
	if latest != nil && latest.unconfirmed() {
		return nil, fail(409, "The latest run's outcome is unconfirmed: reconcile it before retrying")
	}
	sids, err := q.db().TaskSessionIDs(q.ctx(), &t.ID)
	if err != nil {
		return nil, err
	}
	if latest != nil && latest.SessionID != "" && !slices.Contains(sids, latest.SessionID) {
		sids = append(sids, latest.SessionID)
	}
	sort.Strings(sids)
	var firstErr error
	for _, sid := range sids {
		s, err := retryCandidate(q, t, sid)
		if err == nil && s != nil {
			if s.ArchivedAt != nil {
				if _, err := unarchiveSession(q, *s, "task_retry: "+reason); err != nil {
					return nil, err
				}
				s.ArchivedAt = nil
			}
			return s, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = fail(409, "The task has no idle, authorized conversation to take the retry")
	}
	return nil, firstErr
}

// retryCandidate: the session when it can take the retried turn now, else nil and the reason. It changes nothing.
func retryCandidate(q *Request, t db.Task, sid string) (*agentSession, error) {
	if err := kitLock(q, "session:"+sid); err != nil {
		return nil, err
	}
	runs, err := agentExecutions(q, sid)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	e := &runs[len(runs)-1]
	if !e.terminal() || e.unconfirmed() {
		return nil, fail(409, "The session's last run is not settled")
	}
	s, err := sessionMaybe(q, sid)
	if err != nil || s == nil || !taskContinuationScope(t, e, s) {
		return nil, err
	}
	open := *s // the archive mark is only the failure teardown; the retry clears it on the chosen session
	open.ArchivedAt = nil
	if ok, err := taskSessionAuthorized(q, &open); err != nil || !ok {
		return nil, err
	}
	if busy, err := taskSessionBusy(q, sid); err != nil || busy {
		return nil, err
	}
	if pending, err := sessionEarlierReply(q, sid, firstString(s.DeliveryID, s.TaskID), nil, nil); err != nil || pending {
		return nil, err
	}
	return s, nil
}
