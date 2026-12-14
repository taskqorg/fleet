package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	host := ""
	if r.AvoidHost != nil {
		if host = strings.TrimSpace(*r.AvoidHost); host == "" {
			return none, fail(400, "avoidHost, when given, names a registered host")
		}
	}
	// Lock order: the session lock before the task row, as message admission takes them. The latest run is read
	// unlocked to find its session, then read again under both locks.
	t, err := taskLoad(q, id)
	if err != nil {
		return none, err
	}
	if err := taskRetryAuthority(q, deref(t.ProjectID)); err != nil {
		return none, err
	}
	probe, err := retryLatestRun(q, id)
	if err != nil {
		return none, err
	}
	if probe != nil && probe.SessionID != "" {
		if err := kitLock(q, "session:"+probe.SessionID); err != nil {
			return none, err
		}
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return none, err
	}
	if t, err = taskLoad(q, id); err != nil {
		return none, err
	}
	latest, err := retryLatestRun(q, id)
	if err != nil {
		return none, err
	}
	if rid := deref(r.RequestId); rid != "" {
		if reply, found, err := retryReplay(q, id, rid); err != nil || found {
			return reply, err // a replay returns the first result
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
	if (probe == nil) != (latest == nil) || (latest != nil && probe.SessionID != latest.SessionID) {
		return none, fail(409, "The task's latest run changed while retrying; retry again")
	}
	if open, err := openDependency(q, id); err != nil {
		return none, err
	} else if open {
		return none, fail(409, "The task has an open dependency: retry after it completes")
	}
	if host != "" {
		if ok, err := hostRegisteredFor(q, host, deref(t.ProjectID)); err != nil {
			return none, err
		} else if !ok {
			return none, fail(400, "Host "+host+" is not registered in the project")
		}
	}
	s, err := retrySession(q, t, latest)
	if err != nil {
		return none, err
	}
	// Every check passed: the writes start here and roll back together on any refusal.
	if s.ArchivedAt != nil {
		if _, err := unarchiveSession(q, *s, "task_retry: "+reason); err != nil {
			return none, err
		}
		s.ArchivedAt = nil
	}
	if _, err := taskTransition(q, id, "retry", ""); err != nil {
		return none, err
	}
	q.avoidHost = host
	input := fmt.Sprintf("Fleet retry of failed task %s. Inspect the failed run and its error, resume the existing task and worktree from retained work, and record the result with worker_done.\n\nRetry reason:\n%s",
		firstString(deref(t.Code), t.Title), reason)
	// A fresh message identity: the caller's requestId is replayed through the audit, never the session's message namespace.
	continued, err := submitTaskContinuation(q, s, "task-retry:"+id+":"+newID(), input)
	q.avoidHost = ""
	if err != nil {
		var he *HTTPError
		if asHTTP(err, &he) && he.Code != 409 && he.Code < 500 {
			return none, fail(409, "The latest run's session cannot take the retried run: "+he.Msg)
		}
		return none, err
	}
	if continued == nil {
		return none, fail(409, "The latest run's session cannot start the run now: it is queued behind another turn or a workspace release")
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
		fallback = jsonBytes(retryReceipt{RequestID: rid, Reply: reply})
	}
	return reply, audit(q, "task:"+id, "retry", "failed", "queued", auditExtra{ProjectID: t.ProjectID, Reason: reason, Note: host, Fallback: fallback})
}

// retryReceipt is the first result of a retry, kept in its audit row so a replay with the same requestId returns it.
type retryReceipt struct {
	RequestID string              `json:"requestId"`
	Reply     contract.TaskDetail `json:"reply"`
}

func retryReplay(q *Request, id, requestID string) (contract.TaskDetail, bool, error) {
	var before *int64
	for { // every page, newest first: a receipt stays found however many audit rows follow it
		rows, err := q.db().AuditRecords(q.ctx(), db.AuditRecordsParams{Target: "task:" + id, Before: before, Lim: 500})
		if err != nil {
			return contract.TaskDetail{}, false, err
		}
		for _, row := range rows {
			var rec struct {
				Field    string       `json:"field"`
				Fallback retryReceipt `json:"fallback"`
			}
			if json.Unmarshal(row.Data, &rec) == nil && rec.Field == "retry" && rec.Fallback.RequestID == requestID {
				return rec.Fallback.Reply, true, nil
			}
		}
		if len(rows) < 500 {
			return contract.TaskDetail{}, false, nil
		}
		before = &rows[len(rows)-1].Seq
	}
}

// retryLatestRun: the task's newest run in any of its conversations, whatever its state (a superseded or deadline
// cancel counts), nil when it has none.
func retryLatestRun(q *Request, id string) (*agentExecution, error) {
	sids, err := q.db().TaskSessionIDs(q.ctx(), &id)
	if err != nil {
		return nil, err
	}
	if last, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id}); err == nil {
		if last.SessionID != nil && !slices.Contains(sids, *last.SessionID) {
			sids = append(sids, *last.SessionID)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var latest *agentExecution
	for _, sid := range sids {
		if s, err := sessionMaybe(q, sid); err != nil {
			return nil, err
		} else if s == nil || s.TaskID != id { // a conversation that merely names the task did no work for it
			continue
		}
		runs, err := agentExecutions(q, sid)
		if err != nil {
			return nil, err
		}
		if n := len(runs); n > 0 {
			r := &runs[n-1]
			if latest == nil || r.CreatedAt > latest.CreatedAt || (r.CreatedAt == latest.CreatedAt && r.ID > latest.ID) {
				latest = r
			}
		}
	}
	return latest, nil
}

// taskRetryAuthority: the project's PM bot, the coordinator or a person, each with current write access on the project.
func taskRetryAuthority(q *Request, project string) error {
	denied := fail(403, "Retry needs write access on the task project")
	if q.person == nil || !mayWriteProject(q.person) || !mayAccessProjectID(q.person, project) {
		return denied
	}
	if q.agent == "" {
		if !q.person.Owner {
			return fail(403, "Only the owner or the project's PM bot may retry a task")
		}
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
		return q.db().HostRegisteredForProject(q.ctx(), db.HostRegisteredForProjectParams{HostID: host, ProjectID: project})
	})
}

// retrySession checks the one conversation that takes the retried run: the session of the task's latest run, never
// another. It changes nothing; every refusal is a 409 naming why. Failing the task archived the session; the caller
// clears that mark after all checks passed and the host prepares the worktree again.
func retrySession(q *Request, t db.Task, latest *agentExecution) (*agentSession, error) {
	if latest == nil || latest.SessionID == "" {
		return nil, fail(409, "The task has no earlier run to retry in")
	}
	if !latest.terminal() || latest.unconfirmed() {
		return nil, fail(409, "The latest run's outcome is unconfirmed or not settled: reconcile it before retrying")
	}
	sid := latest.SessionID
	if err := kitLock(q, "session:"+sid); err != nil {
		return nil, err
	}
	s, err := sessionMaybe(q, sid)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fail(409, "The latest run's session no longer exists")
	}
	if !taskContinuationScope(t, latest, s) {
		return nil, fail(409, "The latest run's session does not belong to this task and project")
	}
	open := *s // the archive mark is only the failure teardown
	open.ArchivedAt = nil
	if ok, err := taskSessionAuthorized(q, &open); err != nil {
		return nil, err
	} else if !ok {
		return nil, fail(409, "The latest run's session director has no current access to the project")
	}
	if busy, err := taskSessionBusy(q, sid); err != nil {
		return nil, err
	} else if busy {
		return nil, fail(409, "The latest run's session is busy; retry again when it is idle")
	}
	if pending, err := sessionEarlierReply(q, sid, firstString(s.DeliveryID, s.TaskID), nil, nil); err != nil {
		return nil, err
	} else if pending {
		return nil, fail(409, "The latest run's session has an earlier reply pending")
	}
	// The refusals admission would raise after the writes, raised here before them.
	// Reopening withdraws an archived session's unfetched teardowns, so only a release a host already took blocks.
	if s.ArchivedAt != nil {
		for _, status := range []string{"accepted", "started"} {
			if held, err := commandsList(q, db.CommandsParams{SessionID: &sid, Kind: ptr("teardown"), Status: ptr(status)}); err != nil {
				return nil, err
			} else if len(held) > 0 {
				return nil, fail(409, "The latest run's session is still releasing its host workspace")
			}
		}
	} else if releasing, err := q.db().SessionReleasePending(q.ctx(), &sid); err != nil {
		return nil, err
	} else if releasing {
		return nil, fail(409, "The latest run's session is still releasing its host workspace")
	}
	if budget := projectTaskRunBudget(q, deref(t.ProjectID)); budget > 0 {
		if count, err := q.db().TaskAgentRunCount(q.ctx(), t.ID); err != nil {
			return nil, err
		} else if count >= budget {
			return nil, fail(409, taskRunBudgetMessage(count))
		}
	}
	probe := *s // read-only: the profile the run would start with; a queued transition is applied by admission, not probed here
	if _, err := resolveCurrentProfile(q, &probe); err != nil && s.PendingTransition == nil {
		var he *HTTPError
		if asHTTP(err, &he) && he.Code < 500 {
			return nil, fail(409, "The latest run's session profile cannot be used: "+he.Msg)
		}
		return nil, err
	}
	return s, nil
}
