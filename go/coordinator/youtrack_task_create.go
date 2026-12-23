package main

import (
	"errors"
	"fmt"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

type taskYoutrackLink struct {
	binding  db.YoutrackBinding
	issue    youtrackIssue
	followUp bool // the issue may already have a task
}

func prepareTaskYoutrackOp(q *Request, rc *toolReceipt, op string) error {
	var ref string
	var bindings []db.YoutrackBindingsActiveRow
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		if err := authorizeOp(q, op); err != nil {
			return err
		}
		// The write dispatcher verifies and returns a prior receipt even during a YouTrack outage.
		if rc != nil && deref(rc.key) != "" {
			if _, err := q.db().ReceiptOf(q.ctx(), *rc.key); !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if op == "task_update" {
			_, err := typedOp(func(q *Request, r *contract.TaskUpdateRequest) (struct{}, error) {
				t, err := taskLoad(q, r.TaskId)
				if err != nil {
					return struct{}{}, err
				}
				ref = deref(r.YoutrackIssue)
				bindings, err = taskYoutrackBindings(q, deref(t.ProjectID), ref)
				return struct{}{}, err
			})(q)
			return err
		}
		_, err := typedOp(func(q *Request, r *contract.TaskCreateRequest) (struct{}, error) {
			if r.RequestId != nil {
				if id, err := lookupTaskCreate(q, r.RequestId); err != nil || id != "" {
					return struct{}{}, err
				}
			}
			ref = deref(r.YoutrackIssue)
			if r.RepositoryId != nil {
				// Before the binding and issue lookups, so an unknown id always answers with the valid ones.
				if project, err := taskYoutrackProject(q, r); err == nil && project != "" {
					if _, err := validTaskRepository(q, &project, *r.RepositoryId); err != nil {
						return struct{}{}, err
					}
				}
			}
			project, err := taskYoutrackProject(q, r)
			if err != nil {
				return struct{}{}, err
			}
			bindings, err = taskYoutrackBindings(q, project, ref)
			return struct{}{}, err
		})(q)
		return err
	})
	if err != nil || ref == "" {
		return err
	}
	for _, row := range bindings {
		b := row.YoutrackBinding
		if youtrackEntityID.MatchString(ref) && !youtrackScopeContains(b, ref) {
			continue
		}
		call, release, err := youtrackBoundOpen(q.ctx(), q.app, b)
		if err != nil {
			return err
		}
		issue, err := youtrackResolveIssue(q.ctx(), call, b, ref)
		release()
		if errors.Is(err, errNotFound) || err == nil && !youtrackScopeContains(b, issue.ID) {
			continue
		}
		if err != nil {
			return err
		}
		q.taskYoutrack = &taskYoutrackLink{binding: b, issue: issue}
		return nil
	}
	return errNotFound
}

func taskYoutrackBindings(q *Request, project, ref string) ([]db.YoutrackBindingsActiveRow, error) {
	if !youtrackEntityID.MatchString(ref) && !youtrackIssueKey.MatchString(ref) {
		return nil, fail(400, "Expected youtrackIssue as a readable key or immutable ID")
	}
	if project == "" {
		return nil, fail(400, "youtrackIssue requires a Fleet project")
	}
	if !mayAccessProjectID(q.person, project) {
		return nil, errNotFound
	}
	bindings, err := q.db().YoutrackBindingsActive(q.ctx(), &project)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return nil, fail(409, "The Fleet project has no active YouTrack binding")
	}
	return bindings, youtrackGrant(q, project, false)
}

func taskYoutrackProject(q *Request, r *contract.TaskCreateRequest) (string, error) {
	if deref(r.BotId) != "" {
		bot, err := readBotFull(q, *r.BotId)
		if err != nil {
			return "", err
		}
		if deref(r.ProjectId) != "" && *r.ProjectId != bot.ProjectId {
			return "", fail(400, "Task project does not match bot project")
		}
		if q.agent != "" {
			if err := botAuthorityCheck(q, &bot); err != nil {
				return "", err
			}
		}
		return bot.ProjectId, nil
	}
	if deref(r.ProjectId) != "" || q.agent == "" {
		return deref(r.ProjectId), nil
	}
	e, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:"))
	if err != nil {
		return "", err
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil || s == nil || s.BotID == "" {
		return "", err
	}
	return s.ProjectID, nil
}

// existing serializes manual create with verified inbound YouTrack intake.
func (l taskYoutrackLink) existing(q *Request) (string, error) {
	if err := acquireTxLock(q, "bot:"+l.binding.BotID); err != nil {
		return "", err
	}
	b, err := q.db().YoutrackBindingGet(q.ctx(), l.binding.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (b.Disconnected || b.Revision != l.binding.Revision) {
		return "", fail(409, "YouTrack binding changed. Retry task creation with the same requestId")
	}
	if err != nil {
		return "", err
	}
	if _, _, err := youtrackEnabled(q, b); err != nil {
		return "", err
	}
	link, err := taskCreateIncludingDeleted(q, func() (db.YoutrackTask, error) {
		return q.db().YoutrackTaskGet(q.ctx(), db.YoutrackTaskGetParams{Instance: b.Instance, IssueID: l.issue.ID})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if l.followUp && link.BindingID == b.ID {
		return "", nil
	}
	if link.TaskID == nil {
		return "", fail(409, "YouTrack issue is already correlated")
	}
	t, err := taskLoad(q, *link.TaskID)
	if err == nil && openTask[string(t.State)] {
		return t.ID, nil
	}
	if err != nil && !errors.Is(err, errNotFound) {
		return "", err
	}
	code, err := taskCreateConflictCode(q, *link.TaskID)
	if err != nil {
		return "", err
	}
	return "", fail(409, fmt.Sprintf("YouTrack issue is already correlated with task %s", code))
}

func (l taskYoutrackLink) adopt(q *Request, project, taskID string) error {
	if project != l.binding.ProjectID {
		return fail(409, "Task project changed during YouTrack verification")
	}
	b := l.binding
	n, err := q.db().YoutrackTaskAdopt(q.ctx(), db.YoutrackTaskAdoptParams{Instance: b.Instance, IssueID: l.issue.ID,
		BindingID: b.ID, ProjectID: b.ProjectID, TaskID: &taskID, IssueUpdatedMs: l.issue.Updated, IssueResolved: ptr(l.issue.Resolved != nil)})
	if err != nil {
		return err
	}
	if n == 0 && !l.followUp {
		return fail(409, "YouTrack issue is already correlated")
	}
	if n == 0 {
		if err := q.db().YoutrackFollowUpInsert(q.ctx(), db.YoutrackFollowUpInsertParams{TaskID: taskID, BindingID: b.ID,
			IssueID: l.issue.ID, ProjectID: b.ProjectID}); err != nil {
			return err
		}
	}
	link, err := q.db().YoutrackTaskByID(q.ctx(), taskID)
	if err != nil {
		return err
	}
	return youtrackQueueComment(q, b, link, taskID, "link", "link", "")
}

// attach links an open task that already exists. The issue may have other tasks.
func (l taskYoutrackLink) attach(q *Request, t db.Task) error {
	if !openTask[string(t.State)] {
		return fail(409, "Task is closed")
	}
	l.followUp = true
	if _, err := l.existing(q); err != nil {
		return err
	}
	link, err := q.db().YoutrackTaskByID(q.ctx(), t.ID)
	if err == nil && link.BindingID == l.binding.ID && link.IssueID == l.issue.ID {
		return nil
	}
	if err == nil {
		return fail(409, "The task is already linked to another YouTrack issue")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return l.adopt(q, deref(t.ProjectID), t.ID)
}
