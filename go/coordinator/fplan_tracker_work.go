package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const fplanTrackerQueue = "fplan-tracker"

func init() {
	kitRegister(&kitQueue{
		Name: fplanTrackerQueue, Period: time.Second, Workers: 4, Limit: 16,
		Due: fplanTrackerDue, Step: fplanTrackerStep,
		Retry: kitRetry{Table: "fplan_tracker", Key: "task_id", Guard: "fplan_tracker.attempts=$5::int",
			Class: fplanTrackerError, OnFail: fplanTrackerFailed},
	})
}

type fplanSyncError string

func (e fplanSyncError) Error() string { return string(e) }

type fplanTrackerRefusal struct {
	reason string
	sentAt *time.Time
}

func (e *fplanTrackerRefusal) Error() string { return e.reason }

func fplanTrackerError(err error) string {
	var public fplanSyncError
	var refusal *fplanTrackerRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal.Error()
	case errors.As(err, &public):
		return public.Error()
	default:
		return "summary-sync-unavailable"
	}
}

func fplanTrackerFailed(q *Request, c *kitClaim, err error) error {
	var refusal *fplanTrackerRefusal
	if !errors.As(err, &refusal) || refusal.sentAt == nil {
		return nil
	}
	return q.db().FplanTrackerClearIntent(q.ctx(), db.FplanTrackerClearIntentParams{TaskID: c.Key, SentAt: refusal.sentAt})
}

func queueFplanTracker(q *Request, task db.Task, plan fplanSnapshot) error {
	project := deref(task.ProjectID)
	if !fplanSummaryNeeded(fplanSummaryMode(q, project), plan) {
		return nil
	}
	wait := fplanSummaryQuiet
	if plan.Confirmed {
		wait = 0 // the last summary: the issue may be closed next, and a closed issue takes none
	}
	return scheduleFplanTracker(q, task.ID, project, wait)
}

// fplanSummaryQuiet: YouTrack gives this connection no comment edit, so changes in quick succession share one new summary,
// sent this long after the last of them.
const fplanSummaryQuiet = 2 * time.Minute

func scheduleFplanTracker(q *Request, taskID, projectID string, wait time.Duration) error {
	if err := q.db().FplanTrackerQueue(q.ctx(), db.FplanTrackerQueueParams{TaskID: taskID, ProjectID: projectID}); err != nil {
		return err
	}
	return kitSchedule(q, fplanTrackerQueue, taskID, time.Now().Add(wait))
}

func scheduleProjectFplanTrackers(q *Request, projectID string) error {
	ids, err := q.db().FplanAnchorsForProject(q.ctx(), projectID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := scheduleFplanTracker(q, id, projectID, fplanSummaryQuiet); err != nil {
			return err
		}
	}
	return nil
}

var fplanIdleUntil = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

func fplanTrackerDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rows, err := q.db().FplanTrackerDue(q.ctx(), db.FplanTrackerDueParams{
		Now: pgtype.Timestamptz{Time: now, Valid: true}, MaxRows: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	claims := make([]*kitClaim, 0, len(rows))
	for _, row := range rows {
		claims = append(claims, &kitClaim{Key: row.TaskID, Attempts: int(row.Attempts), DueAt: row.NextAttemptAt, Guard: []any{row.Attempts}})
	}
	return claims, nil
}

type fplanTrackerResult struct {
	Issue   youtrackIssue
	Created bool
	Ready   bool
	Sent    bool
	NotSent bool
	Blocked bool
	Err     error
}

func fplanTrackerStep(q *Request, now time.Time, c *kitClaim) error {
	if err := kitLock(q, "task:"+c.Key); err != nil {
		return err
	}
	row, err := q.db().FplanTrackerGet(q.ctx(), c.Key)
	if err != nil {
		return err
	}
	result, hasResult := c.Result.(fplanTrackerResult)
	if hasResult {
		switch {
		case result.Issue.ID != "":
			return q.db().FplanTrackerTarget(q.ctx(), db.FplanTrackerTargetParams{
				TaskID: row.TaskID, BindingID: row.BindingID, IssueID: &result.Issue.ID, IssueKey: &result.Issue.Key, CreatedIssue: result.Created,
			})
		case result.Sent:
			return q.db().FplanTrackerConfirmed(q.ctx(), row.TaskID)
		case result.Blocked:
			if result.NotSent && row.SentAt != nil {
				if err := q.db().FplanTrackerClearIntent(q.ctx(), db.FplanTrackerClearIntentParams{TaskID: row.TaskID, SentAt: row.SentAt}); err != nil {
					return err
				}
			}
			// A producer may have queued a new plan while the provider call ran.
			if row.NextAttemptAt.After(now) {
				return nil
			}
			return fplanTrackerPark(q, row.TaskID, result.Err.Error())
		case result.NotSent:
			return &fplanTrackerRefusal{reason: result.Err.Error(), sentAt: row.SentAt}
		case !result.Ready:
			return result.Err
		}
	}
	task, err := fplanTask(q, row.TaskID)
	if errors.Is(err, errNotFound) {
		return kitSchedule(q, fplanTrackerQueue, row.TaskID, fplanIdleUntil)
	}
	if err != nil {
		return err
	}
	latest, err := q.db().FplanLatest(q.ctx(), task.ID)
	if err != nil {
		return err
	}
	var plan fplanSnapshot
	if err := json.Unmarshal(latest.Snapshot, &plan); err != nil {
		return err
	}
	if !fplanSummaryNeeded(fplanSummaryMode(q, row.ProjectID), plan) {
		return kitSchedule(q, fplanTrackerQueue, row.TaskID, fplanIdleUntil)
	}
	if err := fplanProjectStatus(q, &plan); err != nil {
		return err
	}
	binding, err := fplanTrackerBinding(q, row, plan.SummaryIssue)
	if err != nil {
		var unavailable fplanSyncError
		if errors.As(err, &unavailable) {
			return fplanTrackerPark(q, row.TaskID, unavailable.Error())
		}
		return err
	}
	if row.IssueID != nil && plan.SummaryIssue != "" && !strings.EqualFold(plan.SummaryIssue, deref(row.IssueKey)) {
		return fplanTrackerPark(q, row.TaskID, "summary-target-changed")
	}
	marker := fplanTrackerMarker(task.ID)
	text := fplanSummaryText(task, plan)
	hash := sha256hex([]byte(text))
	if row.SentAt == nil && row.IssueID != nil && deref(row.SyncedHash) == hash {
		return kitSchedule(q, fplanTrackerQueue, row.TaskID, fplanIdleUntil)
	}
	selected := plan.SummaryIssue
	intent := hash
	if row.IssueID == nil {
		intent = "create"
	}
	send := row.SentAt == nil && (row.IssueID != nil || selected == "")
	if send && row.IssueID != nil && !result.Ready {
		// Provisioning cannot post a summary. Finish it before recording a comment send intent.
		c.Call = func(ctx context.Context) any {
			return fplanTrackerPrepare(ctx, q.app, binding, *row.IssueID)
		}
		return nil
	}
	if row.SentAt == nil {
		// While resolving an existing issue, persist the binding but no mutation intent.
		var sentAt *time.Time
		var sendHash *string
		if send {
			at := now.Truncate(time.Microsecond)
			sentAt, sendHash = &at, &intent
		}
		if err := q.db().FplanTrackerIntent(q.ctx(), db.FplanTrackerIntentParams{
			TaskID: task.ID, BindingID: &binding.ID, SentAt: sentAt, SendHash: sendHash,
		}); err != nil {
			return err
		}
		row.SentAt, row.SendHash = sentAt, sendHash
	}
	c.Call = func(ctx context.Context) any {
		return fplanTrackerCall(ctx, q.app, binding, row, selected, marker, text, send)
	}
	return nil
}

func fplanTrackerPark(q *Request, id, reason string) error {
	return kitScheduleWithStatus(q, fplanTrackerQueue, id, fplanIdleUntil, &reason)
}

func fplanTrackerBinding(q *Request, row db.FplanTracker, issue string) (db.YoutrackBinding, error) {
	bindings, err := q.db().YoutrackBindingsActive(q.ctx(), &row.ProjectID)
	if err != nil {
		return db.YoutrackBinding{}, err
	}
	var found []db.YoutrackBinding
	for _, entry := range bindings {
		b := entry.YoutrackBinding
		if row.BindingID != nil && *row.BindingID != b.ID ||
			issue != "" && !strings.HasPrefix(strings.ToUpper(issue), strings.ToUpper(b.RemoteProjectKey)+"-") ||
			issue == "" && row.BindingID == nil && len(b.IssueIds) != 0 {
			continue
		}
		found = append(found, b)
	}
	if len(found) != 1 {
		return db.YoutrackBinding{}, fplanSyncError("summary-needs-one-active-youtrack-binding")
	}
	return found[0], nil
}

func fplanTrackerPrepare(ctx context.Context, app *App, b db.YoutrackBinding, id string) fplanTrackerResult {
	if err := youtrackLiveCommentGrant(ctx, app, b); err != nil {
		return fplanTrackerGrantFailure(err, false)
	}
	call, release, err := youtrackBoundOpen(ctx, app, b)
	if err != nil {
		return fplanTrackerIdentityFailure(err, false)
	}
	defer release()
	if issue, err := youtrackReadIssue(ctx, call, b, id); err != nil || issue.Resolved != nil {
		return fplanTrackerIssueFailure(err, false)
	}
	if err := prepareYoutrackCommentEndpoint(ctx, app, call, b.ProjectID, b.RemoteProjectID, false); err != nil {
		var probeFailure *youtrackCommentProbeError
		return fplanTrackerResult{Blocked: !errors.As(err, &probeFailure), Err: fplanSyncError(err.Error())}
	}
	return fplanTrackerResult{Ready: true}
}

func fplanTrackerGrantFailure(err error, send bool) fplanTrackerResult {
	var httpErr *HTTPError
	blocked := errors.Is(err, errNotFound) || errors.Is(err, pgx.ErrNoRows) ||
		errors.As(err, &httpErr) && httpErr.Code == 403
	return fplanTrackerResult{NotSent: send, Blocked: blocked, Err: fplanSyncError("summary-connection-or-grant-unavailable")}
}

func fplanTrackerIssueFailure(err error, send bool) fplanTrackerResult {
	if errors.Is(err, errYoutrackReadDenied) {
		return fplanTrackerResult{NotSent: send, Blocked: true, Err: fplanSyncError("summary-issue-read-access-denied")}
	}
	return fplanTrackerResult{NotSent: send, Blocked: err == nil || errors.Is(err, errNotFound),
		Err: fplanSyncError("summary-issue-not-open-in-binding")}
}

func fplanTrackerIdentityFailure(err error, send bool) fplanTrackerResult {
	blocked := errors.Is(err, errYoutrackIdentityMismatch) || errors.Is(err, errYoutrackReadDenied)
	return fplanTrackerResult{NotSent: send, Blocked: blocked, Err: fplanSyncError("summary-connection-identity-unverified")}
}

func fplanTrackerWriteFailure(line contract.CallLine, operation string) fplanTrackerResult {
	notSent := youtrackDefiniteRefusal(line)
	if notSent {
		code := deref(line.ErrorCode)
		switch code {
		case "unreachable", "intake-paused", "budget-reached", "http-429":
			return fplanTrackerResult{NotSent: true, Err: fplanSyncError("summary-" + operation + "-" + code)}
		default:
			return fplanTrackerResult{NotSent: true, Blocked: true, Err: fplanSyncError("summary-" + operation + "-" + code)}
		}
	}
	return fplanTrackerResult{Err: fplanSyncError("summary-" + operation + "-outcome-unconfirmed")}
}

func fplanTrackerCall(ctx context.Context, app *App, b db.YoutrackBinding, row db.FplanTracker, selected, marker, text string, send bool) fplanTrackerResult {
	if err := youtrackLiveCommentGrant(ctx, app, b); err != nil {
		return fplanTrackerGrantFailure(err, send)
	}
	call, closeCall, err := youtrackBoundOpen(ctx, app, b)
	if err != nil {
		return fplanTrackerIdentityFailure(err, send)
	}
	defer closeCall()
	if row.IssueID == nil {
		return fplanTrackerIssue(ctx, call, b, selected, marker, row.SentAt != nil, send)
	}
	issue, err := youtrackReadIssue(ctx, call, b, *row.IssueID)
	if err != nil || issue.Resolved != nil {
		return fplanTrackerIssueFailure(err, send)
	}
	work := db.YoutrackCommentWork{ID: youtrackCommentID(b, issue.ID, row.TaskID+":"+deref(row.SendHash)),
		IssueID: issue.ID, SentAt: row.SentAt, Kind: "fplan"}
	if !send {
		receipt := youtrackCommentReceipt(ctx, call, b, work)
		return fplanTrackerResult{Sent: receipt.Err == nil && receipt.Post.valid(), Err: receipt.Err}
	}
	return fplanTrackerPost(ctx, call, b, issue, text+"\n\n"+youtrackCommentMarker(work))
}

func fplanTrackerPost(ctx context.Context, call youtrackCall, b db.YoutrackBinding, issue youtrackIssue, text string) fplanTrackerResult {
	// This project endpoint checks membership and visibility in the same transaction as the comment.
	line := call(ctx, "outside_comment_add", map[string]string{
		"boundProject": b.RemoteProjectID, "issue": issue.Key, "text": text,
	})
	if post, ok := jsonAs[youtrackPosted](line.Output); line.Outcome == contract.CallOutcomeOk && ok && post.valid() {
		return fplanTrackerResult{Sent: true}
	}
	return fplanTrackerWriteFailure(line, "comment")
}

func fplanTrackerIssue(ctx context.Context, call youtrackCall, b db.YoutrackBinding, selected, marker string, pending, send bool) fplanTrackerResult {
	if !pending && selected != "" {
		issue, err := youtrackResolveIssue(ctx, call, b, selected)
		if err != nil || issue.Resolved != nil || !youtrackScopeContains(b, issue.ID) {
			return fplanTrackerIssueFailure(err, false)
		}
		return fplanTrackerResult{Issue: issue}
	}
	unknown := fplanTrackerResult{Err: fplanSyncError("summary-create-outcome-unconfirmed")}
	found, err := youtrackRead[[]struct {
		youtrackIssue
		Summary string `json:"summary"`
	}](ctx, call, "outside_issues_search", map[string]string{"query": "project: " + b.RemoteProjectKey + " " + marker, "skip": "0"})
	if err != nil || len(b.IssueIds) != 0 {
		return fplanTrackerResult{NotSent: send, Err: fplanSyncError("summary-create-search-or-grant-unavailable")}
	}
	var match youtrackIssue
	for _, candidate := range found {
		if candidate.Summary != marker || candidate.Project.ID != b.RemoteProjectID {
			continue
		}
		if match.ID != "" {
			return fplanTrackerResult{NotSent: send, Err: fplanSyncError("summary-marker-is-ambiguous")}
		}
		match = candidate.youtrackIssue
	}
	if match.ID != "" {
		verified, err := youtrackReadIssue(ctx, call, b, match.ID)
		if err != nil || verified.Reporter.ID != b.BotUserID {
			return fplanTrackerResult{NotSent: send, Err: fplanSyncError("summary-marker-owner-unconfirmed")}
		}
		return fplanTrackerResult{Issue: verified, Created: true}
	}
	if !send {
		return unknown
	}
	line := call(ctx, "outside_issue_create", map[string]string{
		"boundProject": b.RemoteProjectID, "summary": marker, "description": "Managed Fleet agreement summary. Current outcomes are posted in the comments.",
	})
	if issue, ok := jsonAs[youtrackIssue](line.Output); line.Outcome == contract.CallOutcomeOk && ok &&
		youtrackEntityID.MatchString(issue.ID) && youtrackIssueKey.MatchString(issue.Key) && issue.Project.ID == b.RemoteProjectID {
		return fplanTrackerResult{Issue: issue, Created: true}
	}
	return fplanTrackerWriteFailure(line, "create")
}

func fplanTrackerMarker(taskID string) string {
	return "Fleet fplan " + sha256hex([]byte(taskID))
}
