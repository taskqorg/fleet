package main

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

// A stopped task is paused, held or finishing outside Fleet. Fleet starts no run for it and neither requests nor keeps
// a merge of its changes. Observing the changes and recording their merge continue
// (docs/contracts/task-lifecycle.md, "Stopped tasks").

const (
	// mergeStopRequested (on the task) asks Fleet to switch off the merges it may have in flight.
	mergeStopRequested = "merge_stop_requested"
	// mergeStopped (on the repository's publishing record) names the command that switches one off. The task's state is
	// the gate, so this is no merge veto: the task resumes without a merge_resume.
	mergeStopped = "merge_stopped"

	mergeStopPoll       = time.Minute
	mergeStopFastTries  = 5
	mergeStopSlowRepeat = 30 * time.Minute
)

var (
	errOutsideTaskTurn = fail(409, "The task is finishing outside Fleet. Use task_release to give it back to Fleet")
	errPausedTaskMerge = fail(409, "The task is paused or held: Fleet neither marks its change ready nor merges it. Resume or release the task first")
	errOutsideMerge    = fail(409, "The task is finishing outside Fleet: Fleet does not merge its change. Use task_release to give the task back to Fleet")
	errEndedTaskMerge  = fail(409, "The task has ended (cancelled or failed): Fleet does not merge its change for a run. A failed task comes back with task_retry. A cancelled task does not come back: create a new task if the change is still wanted")
)

func taskStopped(t db.Task) bool {
	return t.State == db.TaskStatePaused || t.HeldBy != nil || openTask[string(t.State)] && finishingOutside(t)
}

// taskEnded: cancelled or failed. Nobody wants its change any more, so Fleet switches its merge off like a stopped task's.
func taskEnded(t db.Task) bool {
	return t.State == db.TaskStateCancelled || t.State == db.TaskStateFailed
}

// taskTurnStopped: the turn waits for the task to return to Fleet's hands, or a notice for the task's own wait to end;
// its message stays queued.
func taskTurnStopped(err error) bool {
	var wait taskWaitError
	return errors.Is(err, errPausedTaskTurn) || errors.Is(err, errOutsideTaskTurn) || errors.As(err, &wait)
}

// checkTaskMerge refuses request_merge of a stopped task's change, and mark_ready while the task is paused or held.
// sourceTask is the task of the calling execution; the
// change's own receipts name its task when the caller has none or another one. Last, it refuses the request_merge of a
// run whose own task has ended; a request that names no run stays that person's decision. The task lock serializes the merge
// with a pause, a hold or an answer that stops the task.
func checkTaskMerge(q *Request, action, project, repo string, number int64, branch, sourceTask string) error {
	tasks := []string{sourceTask}
	if number > 0 || branch != "" {
		var n string
		if number > 0 {
			n = strconv.FormatInt(number, 10)
		}
		owner, err := q.db().PublishedChangeTask(q.ctx(), db.PublishedChangeTaskParams{
			ProjectID: project, Target: "publishing:" + repo, Number: n, Branch: branch})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if owner != sourceTask {
			tasks = append(tasks, owner)
		}
	}
	ended := false
	for _, id := range tasks {
		if id == "" {
			continue
		}
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if taskStopped(t) {
			if finishingOutside(t) {
				if action == "mark_ready" {
					continue
				}
				return errOutsideMerge
			}
			return errPausedTaskMerge
		}
		ended = ended || id == sourceTask && action == "request_merge" && taskEnded(t)
	}
	if ended {
		return errEndedTaskMerge
	}
	return nil
}

// wakeStoppedTaskMerge: a merge request that reached the forge while its task was being stopped or ended is switched off
// by the task's next wake.
func wakeStoppedTaskMerge(q *Request, project, repo string, number int64) error {
	id, err := q.db().PublishedChangeTask(q.ctx(), db.PublishedChangeTaskParams{
		ProjectID: project, Target: "publishing:" + repo, Number: strconv.FormatInt(number, 10)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) || err == nil && !taskStopped(t) && !taskEnded(t) {
		return nil
	}
	if err != nil {
		return err
	}
	return wakeTask(q, id)
}

// mergeStopStep decides the next step for one open change. requested is the audit position of the newest stop or merge
// request; attempts counts the commands queued since then and status is the newest one's. Every later wake repeats a
// failed command, slowly after the first tries, because an active merge would go against the stop.
func mergeStopStep(requested, attempts int64, status string) (queue bool, next time.Duration) {
	switch {
	case requested == 0:
		return false, 0
	case attempts == 0:
		return true, mergeStopPoll
	case status == string(db.CommandStatusCompleted):
		return false, 0
	case status == string(db.CommandStatusPending), status == string(db.CommandStatusAccepted), status == string(db.CommandStatusStarted):
		return false, mergeStopPoll
	case attempts < mergeStopFastTries:
		return true, mergeStopPoll
	}
	return true, mergeStopSlowRepeat
}

// visitPendingTaskMergeStops visits the open changes whose merge still needs to be switched off, newest publication first.
func visitPendingTaskMergeStops(q *Request, t db.Task, visit func(db.TaskReviewPublishedChangesRow, db.ChangeMergeStopRow, bool, time.Duration) (bool, error)) error {
	project := deref(t.ProjectID)
	if project == "" || !taskStopped(t) && !taskEnded(t) {
		return nil
	}
	rows, err := q.db().TaskReviewPublishedChanges(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := len(rows) - 1; i >= 0; i-- { // newest first
		r := rows[i]
		key := strings.ToLower(r.Provider+"\x00"+r.Host+"\x00"+r.Repo) + "\x00" + strconv.FormatInt(r.Number, 10)
		if seen[key] {
			continue
		}
		seen[key] = true
		if owner, err := q.db().PublishedChangeTask(q.ctx(), db.PublishedChangeTaskParams{
			ProjectID: project, Target: "publishing:" + r.Repo, Number: strconv.FormatInt(r.Number, 10)}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		} else if owner != "" && owner != t.ID {
			continue // another task delivers this change now
		}
		stop, err := q.db().ChangeMergeStop(q.ctx(), db.ChangeMergeStopParams{
			TaskTarget: "task:" + t.ID, ProjectID: project, Target: "publishing:" + r.Repo, Number: strconv.FormatInt(r.Number, 10), ByRuns: taskEnded(t)})
		if err != nil {
			return err
		}
		status := ""
		if stop.CommandID != "" {
			if status, err = commandStatus(q, stop.CommandID); err != nil {
				return err
			}
		}
		queue, next := mergeStopStep(stop.Requested, stop.Attempts, status)
		if next == 0 {
			continue
		}
		if _, closed, err := observedReviewConvergencePR(q, project, db.TaskLatestPublishedPRRow(r)); err != nil {
			return err
		} else if closed {
			continue
		}
		if more, err := visit(r, stop, queue, next); err != nil || !more {
			return err
		}
	}
	return nil
}

// stopTaskMerges switches off auto-merge and leaves the merge queue for a stopped task's open changes, once per stop and
// once per merge request Fleet makes after it, and for an ended task's, once per merge request of a run. A merge a person
// starts on the forge after the stop stays theirs; so does one a person requests through Fleet for an ended task (for a
// stopped task that request is refused).
func stopTaskMerges(q *Request, t db.Task, now time.Time) (time.Time, error) {
	var due time.Time
	err := visitPendingTaskMergeStops(q, t, func(r db.TaskReviewPublishedChangesRow, stop db.ChangeMergeStopRow, queue bool, next time.Duration) (bool, error) {
		if queue {
			if err := withSavepoint(q, func(sub *Request) error { return queueMergeStop(sub, t, r, stop) }); err != nil {
				var refusal *HTTPError
				if !errors.As(err, &refusal) || refusal.Code >= 500 {
					return false, err
				}
				log.Printf("task %s: merge of %s#%d not switched off yet: %s", t.ID, r.Repo, r.Number, refusal.Msg)
			}
		}
		if at := now.Add(next); due.IsZero() || at.Before(due) {
			due = at
		}
		return true, nil
	})
	return due, err
}

func queueMergeStop(q *Request, t db.Task, r db.TaskReviewPublishedChangesRow, stop db.ChangeMergeStopRow) error {
	project := deref(t.ProjectID)
	req := *q
	req.person = nil
	for _, email := range []string{deref(t.DirectedBy), ownerEmail(q)} {
		p, err := resolvePersonLive(q, email)
		if err != nil {
			return err
		}
		if mayWriteIn(p, project) {
			req.person = p
			break
		}
	}
	if req.person == nil {
		return fail(409, "No person with project access can direct the merge stop")
	}
	_, host, command, err := resolvePublishingTarget(&req, publishingMutationParams{
		action:    "cancel_merge_request",
		requestID: fmt.Sprintf("task-stop:%s:%d:%d:%d", t.ID, r.Number, stop.Requested, stop.Attempts),
		projectID: &project,
		repo:      ptr(r.Host + "/" + r.Repo),
		branch:    optStr(r.Branch),
		number:    &r.Number,
		taskStop:  true,
	})
	if err != nil {
		return err
	}
	afterCommit(q, func() { q.app.wakeHost(host) })
	return audit(q, "publishing:"+r.Repo, mergeStopped, nil, struct {
		Branch    string `json:"branch,omitempty"`
		Number    int64  `json:"number"`
		CommandID string `json:"commandId"`
		TaskID    string `json:"taskId"`
	}{r.Branch, r.Number, command, t.ID}, auditExtra{ProjectID: &project})
}

// giveTaskBack ends "finishing outside Fleet" on a waiting task: Fleet decides its next action again. A person or an agent
// can do it; the task's own run cannot take the task for itself.
func giveTaskBack(q *Request, id string) (bool, error) {
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return false, err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return false, err
	}
	if t.State != db.TaskStateWaiting || !finishingOutside(t) {
		return false, nil
	}
	if !mayDecideTask(q, id) {
		return false, fail(403, "The task's own run cannot give a task that is finishing outside Fleet back to Fleet")
	}
	if _, err := taskTransition(q, id, "given_back", ""); err != nil {
		return false, err
	}
	if err := audit(q, "task:"+id, "given-back-to-fleet", deref(t.WaitReason), q.person.Email, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return false, err
	}
	if _, err := settleTask(q, id, ""); err != nil {
		return false, err
	}
	_, err = settleIdleTask(q, id)
	return true, err
}

const finishingOutsideFleet = "finishing outside Fleet"

func finishingOutside(t db.Task) bool {
	return strings.HasPrefix(deref(t.WaitReason), finishingOutsideFleet)
}
