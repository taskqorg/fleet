package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

const (
	youtrackOverlap = 2 * time.Minute
	// A workflow rule reads neither the activity's ID nor its timestamp: a hint without eventRef carries the time the
	// rule ran, which matches an activity of its kind this close to it.
	youtrackHintSkew = 10 * time.Second
	// The edge guard replaces Authorization with its own credential, so a sender behind it names the bearer here.
	youtrackHookToken = "X-Fleet-Webhook-Token"
)

var youtrackActivityID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,200}$`)

type youtrackSignal struct {
	IssueID  string `json:"issueId"` // immutable ID; the webhook also takes the readable key and resolves it
	Signal   string `json:"signal"`
	Revision int64  `json:"revision"`
	EventRef string `json:"eventRef,omitempty"` // activity ID, or the immutable comment ID for a comment
}

func (s youtrackSignal) valid() bool {
	return (youtrackEntityID.MatchString(s.IssueID) || youtrackIssueKey.MatchString(s.IssueID)) && s.Revision > 0 &&
		(s.Signal == "assignment" || s.Signal == "comment") &&
		(s.EventRef == "" || youtrackActivityID.MatchString(s.EventRef))
}

func (s youtrackSignal) key() string {
	return "hook:" + sha256hex(jsonBytes(s))
}

func (a *App) youtrackWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bearer, ok := r.Header.Get(youtrackHookToken), true
	if bearer == "" {
		bearer, ok = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	id := r.PathValue("binding")
	if !ok || len(bearer) < 32 || !botIDPattern.MatchString(id) {
		writeError(w, &HTTPError{Code: 401, Msg: "Unauthorized", Refused: true})
		return
	}
	b, err := a.youtrackBinding(ctx, id)
	if err != nil && !errors.Is(err, errNotFound) {
		writeError(w, err)
		return
	}
	if b.Disconnected || subtle.ConstantTimeCompare([]byte(sha256hex([]byte(bearer))), []byte(b.TokenSha256)) != 1 {
		writeError(w, &HTTPError{Code: 401, Msg: "Unauthorized", Refused: true})
		return
	}
	var s youtrackSignal
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	d.DisallowUnknownFields()
	if d.Decode(&s) != nil || d.Decode(new(json.RawMessage)) != io.EOF || !s.valid() {
		writeError(w, fail(400, "Invalid YouTrack signal"))
		return
	}
	if youtrackIssueKey.MatchString(s.IssueID) {
		if s.IssueID, err = a.youtrackIssueID(ctx, b, s.IssueID); err != nil {
			writeError(w, err)
			return
		}
	}
	if !youtrackScopeContains(b, s.IssueID) {
		writeError(w, errNotFound)
		return
	}
	if err := a.youtrackReceive(ctx, b, s); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// youtrackIssueID resolves the readable key a workflow rule sends to the immutable issue ID, inside the bound project.
func (a *App) youtrackIssueID(ctx context.Context, b db.YoutrackBinding, key string) (string, error) {
	if prefix, _, _ := strings.Cut(key, "-"); !strings.EqualFold(prefix, b.RemoteProjectKey) {
		return "", errNotFound
	}
	call, release, err := youtrackOpen(ctx, a, b.ProjectID)
	if err != nil {
		return "", err
	}
	defer release()
	issue, err := youtrackResolveIssue(ctx, call, b, key)
	return issue.ID, err
}

func (a *App) youtrackBinding(ctx context.Context, id string) (db.YoutrackBinding, error) {
	var b db.YoutrackBinding
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		b, err = q.db().YoutrackBindingGet(q.ctx(), id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	return b, err
}

func youtrackScopeContains(b db.YoutrackBinding, id string) bool {
	return youtrackEntityID.MatchString(id) && (len(b.IssueIds) == 0 || slices.Contains(b.IssueIds, id))
}

func youtrackEnabled(q *Request, b db.YoutrackBinding) (db.Trigger, botFull, error) {
	t, err := q.db().TriggerGet(q.ctx(), b.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!youtrackTriggerFor(t, b) || !t.Enabled) {
		return t, botFull{}, fail(409, "YouTrack trigger is paused or unavailable")
	}
	if err != nil {
		return t, botFull{}, err
	}
	bot, err := readBotFull(q, b.BotID)
	if err != nil {
		return t, bot, err
	}
	if bot.ProjectId != b.ProjectID {
		return t, bot, fail(409, "YouTrack bot is unavailable")
	}
	if err := youtrackGrant(q, b.ProjectID, len(b.IssueIds) == 0); err != nil {
		return t, bot, err
	}
	return t, bot, nil
}

type youtrackRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type youtrackVisibility struct {
	Type string `json:"$type"`
}

func (v *youtrackVisibility) restricted() bool {
	return v != nil && v.Type != "UnlimitedVisibility"
}

const youtrackEarlySource = "youtrack-closed-early"

type youtrackIssue struct {
	ID         string              `json:"id"`
	Key        string              `json:"idReadable"`
	Summary    string              `json:"summary"`
	Reporter   youtrackRef         `json:"reporter"`
	Project    youtrackRef         `json:"project"`
	Updated    int64               `json:"updated"`
	Resolved   *int64              `json:"resolved"`
	Visibility *youtrackVisibility `json:"visibility"`
	Fields     []struct {
		Name  string      `json:"name"`
		Value youtrackRef `json:"value"`
	} `json:"customFields"`
}

func (i youtrackIssue) assignee() string {
	for _, f := range i.Fields {
		if f.Name == "Assignee" {
			return f.Value.ID
		}
	}
	return ""
}

func youtrackReadIssue(ctx context.Context, call youtrackCall, b db.YoutrackBinding, id string) (youtrackIssue, error) {
	var empty youtrackIssue
	if !youtrackScopeContains(b, id) {
		return empty, errNotFound
	}
	return youtrackResolveIssue(ctx, call, b, id)
}

func youtrackResolveIssue(ctx context.Context, call youtrackCall, b db.YoutrackBinding, ref string) (youtrackIssue, error) {
	var empty youtrackIssue
	snapshot, err := youtrackRead[struct {
		youtrackIssue
		Resolved json.RawMessage `json:"resolved"`
	}](ctx, call, "handoff_issue", map[string]string{"issue": ref})
	if err != nil {
		return empty, err
	}
	issue := snapshot.youtrackIssue
	if issue.ID != ref && !strings.EqualFold(issue.Key, ref) || issue.Project.ID != b.RemoteProjectID || issue.Visibility.restricted() {
		return empty, errNotFound
	}
	if issue.Updated <= 0 || !youtrackIssueKey.MatchString(issue.Key) || !youtrackEntityID.MatchString(issue.ID) ||
		json.Unmarshal(snapshot.Resolved, &issue.Resolved) != nil {
		return empty, fail(503, "YouTrack issue metadata is incomplete")
	}
	return issue, nil
}

type youtrackActivity struct {
	ID     string      `json:"id"`
	Type   string      `json:"$type"`
	At     int64       `json:"timestamp"`
	Author youtrackRef `json:"author"`
	Field  struct {
		Name string `json:"name"`
	} `json:"field"`
	Added  json.RawMessage `json:"added"`
	Target struct {
		ID         string              `json:"id"`
		Issue      youtrackRef         `json:"issue"`
		Deleted    bool                `json:"deleted"`
		Visibility *youtrackVisibility `json:"visibility"`
	} `json:"target"`
}

func (e youtrackActivity) kind() string {
	switch {
	case e.Type == "CustomFieldActivityItem" && e.Field.Name == "Assignee":
		return "assignment"
	case e.Type == "CommentActivityItem" && youtrackEntityID.MatchString(e.Target.ID) &&
		!e.Target.Deleted && !e.Target.Visibility.restricted():
		// CommentsCategory includes removed comments. Only a creation has an added value.
		if added, _ := jsonAs[[]json.RawMessage](e.Added); len(added) > 0 {
			return "comment"
		}
	}
	return ""
}

func (e youtrackActivity) issueID() string {
	if e.Type == "CommentActivityItem" {
		return e.Target.Issue.ID
	}
	return e.Target.ID
}

func (e youtrackActivity) assignedTo(id string) bool {
	if added, ok := jsonAs[[]youtrackRef](e.Added); ok {
		return len(added) == 1 && added[0].ID == id
	}
	ref, _ := jsonAs[youtrackRef](e.Added)
	return ref.ID == id
}

func (s youtrackSignal) matches(e youtrackActivity) bool {
	if s.Signal != e.kind() {
		return false
	}
	if s.EventRef != "" {
		return s.EventRef == e.ID || s.Signal == "comment" && s.EventRef == e.Target.ID
	}
	return max(s.Revision-e.At, e.At-s.Revision) <= youtrackHintSkew.Milliseconds()
}

type youtrackPage[T any] struct {
	Activities  []T    `json:"activities"`
	HasAfter    *bool  `json:"hasAfter"`
	AfterCursor string `json:"afterCursor"`
}

func youtrackActivities[T any](ctx context.Context, call youtrackCall, tool string, args map[string]string, visit func(T)) error {
	seen := map[string]bool{}
	for {
		page, err := youtrackRead[youtrackPage[T]](ctx, call, tool, args)
		if err != nil {
			return err
		}
		if page.HasAfter == nil || page.Activities == nil {
			return fail(503, "YouTrack activity page is incomplete")
		}
		for _, event := range page.Activities {
			visit(event)
		}
		if !*page.HasAfter {
			return nil
		}
		if page.AfterCursor == "" || seen[page.AfterCursor] {
			return fail(503, "YouTrack activity cursor did not advance")
		}
		seen[page.AfterCursor] = true
		args["cursor"] = page.AfterCursor
		tool = strings.TrimSuffix(tool, "_next") + "_next"
	}
}

func youtrackEvents(ctx context.Context, call youtrackCall, b db.YoutrackBinding, issueID string, from, through int64) (map[string][]youtrackActivity, error) {
	tool := "handoff_project_events"
	args := map[string]string{"start": fmt.Sprint(from), "end": fmt.Sprint(through)}
	if issueID == "" {
		args["query"] = "project: " + b.RemoteProjectKey
	} else {
		tool, args["issue"] = "handoff_issue_events", issueID
	}
	out := map[string][]youtrackActivity{}
	complete := true
	err := youtrackActivities(ctx, call, tool, args, func(e youtrackActivity) {
		if e.At < from || e.At > through || !youtrackActivityID.MatchString(e.ID) || e.kind() == "" {
			return
		}
		id := e.issueID()
		if id == "" && issueID != "" {
			id = issueID // an issue's own activity endpoint already scopes its rows
		}
		if !youtrackEntityID.MatchString(id) {
			complete = false
			return
		}
		if (issueID == "" || id == issueID) && youtrackScopeContains(b, id) {
			out[id] = append(out[id], e)
		}
	})
	if err == nil && !complete {
		err = fail(503, "YouTrack activity returned no immutable issue ID")
	}
	return out, err
}

func (a *App) youtrackHandleSignal(ctx context.Context, b db.YoutrackBinding, s youtrackSignal) error {
	now := nowMs()
	if s.Revision < b.StartedMs {
		return nil // this binding has no authority over pre-enrollment events
	}
	if s.Revision > now {
		return fail(409, "YouTrack event revision is ahead of Fleet")
	}
	var received bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		_, err := q.db().YoutrackReceiptGet(q.ctx(), db.YoutrackReceiptGetParams{BindingID: b.ID, IssueID: s.IssueID, RemoteEvent: s.key()})
		received = err == nil
		if received {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		_, _, err = youtrackEnabled(q, b)
		return err
	}); err != nil || received {
		return err
	}
	call, release, err := youtrackBoundOpen(ctx, a, b)
	if err != nil {
		return err
	}
	defer release()
	if _, err := youtrackReadIssue(ctx, call, b, s.IssueID); err != nil {
		return err
	}
	from := max(b.StartedMs, min(b.CursorMs, s.Revision)-youtrackOverlap.Milliseconds())
	events, err := youtrackEvents(ctx, call, b, s.IssueID, from, now)
	if err != nil {
		return err
	}
	list := events[s.IssueID]
	if !slices.ContainsFunc(list, s.matches) {
		if b.CursorMs > s.Revision+youtrackOverlap.Milliseconds() {
			return nil // the overlap pass has already handled any real activity at this revision
		}
		return fail(409, "YouTrack activity is not yet confirmed")
	}
	return a.youtrackProcessIssue(ctx, call, b, s.IssueID, list, from, now, &s)
}

func youtrackReconcile(ctx context.Context, a *App, at time.Time) error {
	var bindings []db.YoutrackBindingsActiveRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		bindings, err = q.db().YoutrackBindingsActive(q.ctx(), nil)
		return err
	}); err != nil {
		return err
	}
	var result error
	for _, row := range bindings {
		b := row.YoutrackBinding
		err := a.youtrackReconcileBinding(ctx, b, at.UnixMilli())
		// The identity read fails once now and then; the next pass is its repeat, and the trigger keeps the error until then.
		if err != nil && (row.FailedBefore || !errors.Is(err, errYoutrackIdentity)) {
			result = errors.Join(result, fmt.Errorf("YouTrack binding %s: %w", b.ID, err))
		}
		if recordErr := a.store.Write(ctx, nil, []string{"bot:" + b.BotID}, func(q *Request) error {
			if err != nil {
				return q.db().TriggerSetError(q.ctx(), db.TriggerSetErrorParams{ID: b.ID, Error: "YouTrack reconciliation incomplete"})
			}
			return q.db().YoutrackClearTriggerError(q.ctx(), b.ID)
		}); recordErr != nil {
			result = errors.Join(result, recordErr)
		}
	}
	return result
}

func (a *App) youtrackReconcileBinding(ctx context.Context, b db.YoutrackBinding, through int64) error {
	if through <= b.CursorMs {
		return nil
	}
	wholeProject := len(b.IssueIds) == 0
	var linked, agreements []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		if err := youtrackGrant(q, b.ProjectID, wholeProject); err != nil {
			return err
		}
		var err error
		if agreements, err = q.db().YoutrackAgreementIssueIDs(q.ctx(), &b.ID); err != nil {
			return err
		}
		if wholeProject {
			linked, err = q.db().YoutrackLinkedIssueIDs(q.ctx(), b.ID)
		}
		return err
	}); err != nil {
		return err
	}
	call, release, err := youtrackBoundOpen(ctx, a, b)
	if err != nil {
		return err
	}
	defer release()
	ids := b.IssueIds
	if wholeProject {
		ids = []string{""}
	}
	from := max(b.StartedMs, b.CursorMs-youtrackOverlap.Milliseconds())
	var failed error
	var observed []youtrackIssue
	checked := make(map[string]bool)
	for _, id := range ids {
		if id != "" {
			issue, err := youtrackReadIssue(ctx, call, b, id)
			if err != nil {
				if !errors.Is(err, errNotFound) {
					failed = errors.Join(failed, err)
				}
				continue
			}
			if issue.Updated <= through {
				observed = append(observed, issue)
			}
		}
		events, err := youtrackEvents(ctx, call, b, id, from, through)
		if errors.Is(err, errNotFound) && id != "" {
			continue // an allowlisted issue was removed or is no longer visible
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		for issueID, list := range events {
			if !slices.ContainsFunc(list, func(e youtrackActivity) bool { return e.kind() == "assignment" || e.Author.ID == b.ReviewerUserID }) {
				continue
			}
			err := a.youtrackProcessIssue(ctx, call, b, issueID, list, from, through, nil)
			checked[issueID] = err == nil
			var deferred *youtrackDeferred
			if errors.As(err, &deferred) {
				err = a.youtrackReceive(ctx, b, youtrackSignal{IssueID: issueID, Signal: deferred.event.kind(),
					EventRef: deferred.event.ID, Revision: deferred.event.At})
			}
			failed = errors.Join(failed, err)
		}
	}
	if failed != nil && !wholeProject {
		return failed
	}
	// Linked issues can change outside the activity stream or before its saved cursor.
	var resolutionErr error
	seen := make(map[string]bool)
	for _, issue := range observed {
		seen[issue.ID] = true
	}
	for _, id := range append(agreements, linked...) {
		if seen[id] || !youtrackScopeContains(b, id) {
			continue
		}
		seen[id] = true
		if checked[id] {
			continue
		}
		issue, err := youtrackReadIssue(ctx, call, b, id)
		if errors.Is(err, errNotFound) {
			if slices.Contains(agreements, id) {
				resolutionErr = errors.Join(resolutionErr, fmt.Errorf("YouTrack agreement issue %s is unavailable", id))
			}
			continue
		}
		if err != nil {
			resolutionErr = errors.Join(resolutionErr, err)
			continue
		}
		if issue.Updated <= through {
			observed = append(observed, issue)
		}
	}
	// Read before the write, which holds GLOBAL for a whole project. A change in between is seen by the next pass.
	var early youtrackEarly
	var missing []string // completed without a notice: by a direct database change or while the binding was disconnected
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if early, err = youtrackClosedEarly(q, b, observed...); err != nil {
			return err
		}
		missing, err = q.db().YoutrackTasksWithoutNotice(q.ctx(), b.ID)
		return err
	}); err != nil {
		return err
	}
	locks := []string{"bot:" + b.BotID}
	if wholeProject {
		locks = append(locks, GLOBAL)
	}
	cursor := through
	if failed != nil {
		cursor = b.CursorMs // Commit verified metadata without consuming failed activity.
	}
	var reviews []youtrackReviewWork
	err = a.store.Write(ctx, nil, locks, func(q *Request) error {
		reviews = reviews[:0]
		if err := youtrackGrant(q, b.ProjectID, wholeProject); err != nil {
			return err
		}
		if wholeProject {
			if _, _, err := youtrackEnabled(q, b); err != nil {
				return err
			}
		}
		n, err := q.db().YoutrackBindingAdvance(q.ctx(), db.YoutrackBindingAdvanceParams{ID: b.ID, PreviousMs: b.CursorMs, CursorMs: cursor, Revision: b.Revision})
		if err != nil || n == 0 {
			return err
		}
		for _, issue := range observed {
			if err := q.db().YoutrackIssueObserveResolution(q.ctx(), db.YoutrackIssueObserveResolutionParams{
				BindingID: b.ID, IssueID: issue.ID, IssueUpdatedMs: issue.Updated, IssueResolved: issue.Resolved != nil,
			}); err != nil {
				return err
			}
		}
		if err := early.write(q); err != nil {
			return err
		}
		for _, issue := range observed {
			observations, err := youtrackReconcileAgreement(q, b, issue)
			if err != nil {
				return err
			}
			reviews = append(reviews, youtrackReviewWork{issue, observations})
		}
		for _, id := range missing {
			if err := queueYoutrackOutcome(q, id, ""); err != nil {
				return err
			}
		}
		return nil
	})
	var reviewErr error
	if err == nil {
		for _, review := range reviews {
			reviewErr = errors.Join(reviewErr, review.apply(ctx, a, call, b))
		}
	}
	return errors.Join(err, failed, resolutionErr, reviewErr)
}

// youtrackEarly: the Problems of issues closed before their tasks ended, as one read found them.
type youtrackEarly struct {
	raise []Problem
	gone  []string
}

// youtrackClosedEarly: one Problem for each open task whose issue was closed after the task was linked. The duty bot checks
// whether the result is delivered; Fleet neither completes nor cancels the task by itself. The Problem closes when the task
// ends or the issue is open again. Only the issues observed now change anything.
func youtrackClosedEarly(q *Request, b db.YoutrackBinding, issues ...youtrackIssue) (out youtrackEarly, err error) {
	if len(issues) == 0 {
		return out, nil
	}
	var only *string
	if len(issues) == 1 {
		only = &issues[0].ID
	}
	tasks, err := q.db().YoutrackUnfinishedTasks(q.ctx(), db.YoutrackUnfinishedTasksParams{BindingID: b.ID, IssueID: only})
	if err != nil {
		return out, err
	}
	prefix := youtrackEarlySource + ":" + b.ID + ":"
	held, err := q.db().YoutrackEarlyProblems(q.ctx(), db.YoutrackEarlyProblemsParams{Source: youtrackEarlySource, Prefix: prefix})
	if err != nil {
		return out, err
	}
	observed, now, have := map[string]youtrackIssue{}, map[string]bool{}, map[string]bool{}
	for _, issue := range issues {
		observed[issue.ID] = issue
	}
	for _, h := range held {
		have[h.Cause] = true
	}
	for _, t := range tasks {
		issue := observed[t.IssueID]
		if issue.Resolved == nil || !openTask[string(t.State)] || *issue.Resolved <= t.LinkedAt.Time.UnixMilli() {
			continue
		}
		cause := prefix + issue.ID + ":" + t.ID
		now[cause] = true
		if have[cause] {
			continue
		}
		out.raise = append(out.raise, Problem{Cause: cause, Rule: youtrackEarlySource, ProjectID: b.ProjectID,
			Severity: contract.ProblemSeverityInfo, KeepClosed: true,
			Text: fmt.Sprintf("YouTrack issue %s was closed while Fleet task %s is open. Check whether the task's result is delivered. Then complete or cancel the task.",
				issue.Key, firstString(deref(t.Code), t.ID)),
			Data: struct {
				TaskID string `json:"taskId"`
			}{t.ID}})
	}
	for _, h := range held {
		issueID, _, _ := strings.Cut(strings.TrimPrefix(h.Cause, prefix), ":")
		if _, seen := observed[issueID]; seen && !now[h.Cause] {
			out.gone = append(out.gone, h.ID)
		}
	}
	return out, nil
}

func (e youtrackEarly) write(q *Request) error {
	if err := problemsClear(q, e.gone, "The task ended or the YouTrack issue is open again."); err != nil {
		return err
	}
	for _, p := range e.raise {
		if err := problemRaise(q, youtrackEarlySource, p); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) youtrackProcessIssue(ctx context.Context, call youtrackCall, b db.YoutrackBinding, id string, events []youtrackActivity, from, through int64, hint *youtrackSignal) error {
	var err error
	events, err = a.youtrackReplyHistory(ctx, call, b, id, events, from)
	if err != nil {
		return err
	}
	issue, err := youtrackReadIssue(ctx, call, b, id)
	if errors.Is(err, errNotFound) && hint == nil {
		return nil
	}
	if err != nil {
		return err
	}
	if issue.Updated > through {
		return fail(409, "YouTrack issue changed during verification")
	}
	var observations []youtrackAgreementObservationV1
	err = a.store.Write(ctx, nil, []string{GLOBAL, "bot:" + b.BotID}, func(q *Request) error {
		saved, err := q.db().YoutrackBindingGet(q.ctx(), b.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (saved.Disconnected || saved.Revision != b.Revision) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		if err := youtrackApply(q, b, issue, events, hint); err != nil {
			return err
		}
		early, err := youtrackClosedEarly(q, b, issue)
		if err != nil {
			return err
		}
		if err := early.write(q); err != nil {
			return err
		}
		observations, err = youtrackReconcileAgreement(q, b, issue)
		return err
	})
	if err != nil {
		return err
	}
	return (youtrackReviewWork{issue, observations}).apply(ctx, a, call, b)
}

func youtrackApply(q *Request, b db.YoutrackBinding, issue youtrackIssue, events []youtrackActivity, hint *youtrackSignal) error {
	t, bot, err := youtrackEnabled(q, b)
	if err != nil {
		return err
	}
	link, err := q.db().YoutrackTaskGet(q.ctx(), db.YoutrackTaskGetParams{Instance: b.Instance, IssueID: issue.ID})
	hasLink := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !hasLink && issue.Reporter.ID == b.BotUserID {
		known, err := q.db().FplanSummaryIssueKnown(q.ctx(), db.FplanSummaryIssueKnownParams{BindingID: &b.ID, IssueID: &issue.ID})
		if err != nil {
			return err
		}
		if !known && strings.HasPrefix(issue.Summary, "Fleet fplan ") {
			known, err = q.db().FplanSummaryIssueCreating(q.ctx(), db.FplanSummaryIssueCreatingParams{BindingID: &b.ID, TaskID: issue.Summary})
			if err != nil {
				return err
			}
		}
		if known {
			if hint != nil {
				return youtrackReceipt(q, b, issue.ID, hint.key(), hint.Revision, false)
			}
			return nil
		}
	}
	assignment, ambiguous := youtrackLatestAssignment(b, events)
	active := issue.Resolved == nil && issue.assignee() == b.BotUserID
	var wokeEvent string
	if !hasLink || link.BindingID == b.ID && link.TaskID != nil {
		if issue.Updated < link.IssueUpdatedMs {
			return fail(409, "YouTrack returned an older issue observation")
		}
		if active && !ambiguous {
			action := youtrackChoose(b, link, assignment, events, hint)
			if action != nil {
				wokeEvent, err = youtrackAdmit(q, b, &bot, t, issue, link, *action, events)
				if err != nil {
					return err
				}
			}
		}
		if hasLink {
			if err := youtrackObserve(q, b, link, issue, assignment, active, ambiguous); err != nil {
				return err
			}
		}
	}
	for _, e := range events {
		if hint != nil && !hint.matches(e) || hint == nil && e.Author.ID != b.ReviewerUserID && e.ID != wokeEvent {
			continue
		}
		if err := youtrackReceipt(q, b, issue.ID, "event:"+e.ID, e.At, e.ID == wokeEvent); err != nil {
			return err
		}
	}
	if hint != nil {
		return youtrackReceipt(q, b, issue.ID, hint.key(), hint.Revision, wokeEvent != "")
	}
	return nil
}

func youtrackReceipt(q *Request, b db.YoutrackBinding, issue, event string, at int64, woke bool) error {
	return q.db().YoutrackReceiptInsert(q.ctx(), db.YoutrackReceiptInsertParams{BindingID: b.ID, ProjectID: b.ProjectID,
		IssueID: issue, RemoteEvent: event, ObservedMs: at, Woke: woke})
}

// A provider time tie with contradictory assignee facts must never authorize a wake.
func youtrackLatestAssignment(b db.YoutrackBinding, events []youtrackActivity) (*youtrackActivity, bool) {
	var last *youtrackActivity
	var ambiguous bool
	for i := range events {
		e := &events[i]
		if e.kind() != "assignment" {
			continue
		}
		if last == nil || e.At > last.At {
			last, ambiguous = e, false
		} else if e.At == last.At && (e.Author != last.Author || e.assignedTo(b.BotUserID) != last.assignedTo(b.BotUserID)) {
			ambiguous = true
		}
	}
	return last, ambiguous
}

func youtrackHandoffByReviewer(b db.YoutrackBinding, assignment *youtrackActivity) bool {
	return assignment != nil && assignment.Author.ID == b.ReviewerUserID && assignment.assignedTo(b.BotUserID)
}

// With agent handoff on, the connection identity's own assignment to itself is a handoff too: the owner's agents
// act in YouTrack as that identity.
func youtrackHandoff(b db.YoutrackBinding, assignment *youtrackActivity) bool {
	return youtrackHandoffByReviewer(b, assignment) || b.AgentHandoff && assignment != nil &&
		assignment.Author.ID == b.BotUserID && assignment.assignedTo(b.BotUserID)
}

func youtrackChoose(b db.YoutrackBinding, link db.YoutrackTask, assignment *youtrackActivity, events []youtrackActivity, hint *youtrackSignal) *youtrackActivity {
	if assignment != nil && !youtrackHandoff(b, assignment) {
		return nil
	}
	// The bound bot writes as the connection identity, so that identity's assignment starts an issue's task once
	// and never wakes an existing one. Otherwise a bot that assigns the issue to itself would wake itself.
	wakes := assignment != nil && (link.TaskID == nil || youtrackHandoffByReviewer(b, assignment))
	if wakes && assignment.At >= link.AssignmentMs && assignment.At > link.DecisionMs &&
		(hint == nil || hint.matches(*assignment)) {
		return assignment
	}
	// The identity's re-assignment of an existing task authorizes the reviewer's later comments in this same pass:
	// youtrackObserve records it only afterwards, and a comment passed over here keeps its receipt.
	authorized := link.AssignmentAuthorized || assignment != nil && !wakes && assignment.At >= link.AssignmentMs
	if link.TaskID == nil || !authorized || wakes && assignment.At > link.DecisionMs {
		return nil
	}
	since := max(link.DecisionMs, link.AssignmentMs)
	if assignment != nil {
		since = max(since, assignment.At) // a reviewer comment counts only after the connection identity's re-assignment
	}
	var last *youtrackActivity
	for i := range events {
		e := &events[i]
		if e.kind() == "comment" && e.Author.ID == b.ReviewerUserID && e.At > since &&
			(hint == nil || hint.matches(*e)) && (last == nil || e.At > last.At || e.At == last.At && e.ID > last.ID) {
			last = e
		}
	}
	return last
}

func youtrackObserve(q *Request, b db.YoutrackBinding, link db.YoutrackTask, issue youtrackIssue, assignment *youtrackActivity, active, ambiguous bool) error {
	observedMs, authorized := link.AssignmentMs, active && link.AssignmentAuthorized
	if assignment != nil && assignment.At >= observedMs {
		observedMs, authorized = assignment.At, active && !ambiguous && youtrackHandoff(b, assignment)
	}
	resolved := issue.Resolved != nil
	if observedMs == link.AssignmentMs && authorized == link.AssignmentAuthorized && issue.Updated == link.IssueUpdatedMs && link.IssueResolved != nil && *link.IssueResolved == resolved {
		return nil
	}
	return q.db().YoutrackTaskObserve(q.ctx(), db.YoutrackTaskObserveParams{Instance: b.Instance, IssueID: issue.ID,
		AssignmentMs: observedMs, AssignmentAuthorized: authorized, IssueUpdatedMs: issue.Updated, IssueResolved: resolved})
}

// A reviewer may leave a reply long before assigning the issue back. Read from the open milestone's notice
// when it predates this scan's overlapping cursor. Only comment metadata is needed to match the handoff.
func (a *App) youtrackReplyHistory(ctx context.Context, call youtrackCall, b db.YoutrackBinding, id string, events []youtrackActivity, from int64) ([]youtrackActivity, error) {
	assignment, ambiguous := youtrackLatestAssignment(b, events)
	if ambiguous || !youtrackHandoffByReviewer(b, assignment) {
		return events, nil
	}
	var postedAt *int64
	err := a.store.Read(ctx, nil, func(q *Request) error {
		link, err := q.db().YoutrackTaskGet(q.ctx(), db.YoutrackTaskGetParams{Instance: b.Instance, IssueID: id})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (link.BindingID != b.ID || link.TaskID == nil || assignment.At <= link.DecisionMs) {
			return nil
		}
		if err != nil {
			return err
		}
		wait, err := q.db().YoutrackTaskWait(q.ctx(), link.TaskID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		postedAt = wait.ProviderCreatedMs
		return err
	})
	if err != nil || postedAt == nil || *postedAt >= from {
		return events, err
	}
	if _, err := youtrackReadIssue(ctx, call, b, id); err != nil {
		return nil, err
	}
	older, err := youtrackEvents(ctx, call, b, id, *postedAt, from-1)
	if err != nil {
		return nil, err
	}
	for _, e := range older[id] {
		if e.kind() == "comment" && e.Author.ID == b.ReviewerUserID {
			events = append(events, e)
		}
	}
	return events, nil
}

var errYoutrackWait = errors.New("YouTrack action awaits Fleet task readiness")

type youtrackDeferred struct{ event youtrackActivity }

func (*youtrackDeferred) Error() string { return errYoutrackWait.Error() }

// A paused bot keeps the verified action as an addressed request in its task conversation (admitBotWake): the action is
// consumed once here and starts its one turn after resume (T-FLT-771).
func youtrackAdmit(q *Request, b db.YoutrackBinding, bot *botFull, trigger db.Trigger, issue youtrackIssue, link db.YoutrackTask, action youtrackActivity, events []youtrackActivity) (string, error) {
	_, err := q.db().YoutrackReceiptGet(q.ctx(), db.YoutrackReceiptGetParams{BindingID: b.ID, IssueID: issue.ID, RemoteEvent: "event:" + action.ID})
	if err == nil {
		return "", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err := youtrackReviewerAccess(q, b); err != nil {
		return "", err
	}
	if err := botAuthorityCheck(q, bot); err != nil {
		return "", err
	}
	taskID := deref(link.TaskID)
	if taskID == "" {
		// Reserve the immutable issue first. A hidden correlation still occupies its global key.
		created, err := q.db().YoutrackTaskReserve(q.ctx(), db.YoutrackTaskReserveParams{Instance: b.Instance, IssueID: issue.ID,
			BindingID: b.ID, ProjectID: b.ProjectID, DecisionMs: action.At, AssignmentMs: action.At, IssueUpdatedMs: issue.Updated})
		if err != nil || created == 0 {
			return "", err
		}
		outcome := "Coordinate the verified YouTrack handoff for " + issue.Key + ". Keep issue content and attachments under project data policy. Fleet closes the linked issue after result acceptance."
		var requirements json.RawMessage
		if !deliveryPolicyForProject(q, b.ProjectID).autoAccept {
			requirements = json.RawMessage(`{"acceptance":"human"}`)
		}
		taskID, err = createTask(q, newTask{ProjectID: &b.ProjectID, BotID: &b.BotID, Held: true,
			Title: "YouTrack " + issue.Key, ExpectedOutcome: &outcome, CreatedBy: "youtrack", DirectedBy: b.ReviewerPerson,
			CompletionRequirements: requirements})
		if err != nil {
			return "", err
		}
		if err := q.db().YoutrackTaskAttach(q.ctx(), db.YoutrackTaskAttachParams{Instance: b.Instance, IssueID: issue.ID, TaskID: &taskID}); err != nil {
			return "", err
		}
		link := db.YoutrackTask{IssueID: issue.ID, TaskID: &taskID}
		if err := youtrackQueueComment(q, b, link, taskID, "link", "link", ""); err != nil {
			return "", err
		}
	} else {
		if err := acquireTxLock(q, "task:"+taskID); err != nil {
			return "", err
		}
		ok, err := youtrackTaskActionable(q, link, action, events, b)
		if errors.Is(err, errYoutrackWait) {
			return "", &youtrackDeferred{event: action}
		}
		if err != nil || !ok {
			return "", err
		}
		if err := q.db().YoutrackTaskAdvance(q.ctx(), db.YoutrackTaskAdvanceParams{Instance: b.Instance, IssueID: issue.ID,
			DecisionMs: action.At}); err != nil {
			return "", err
		}
	}
	msg := fmt.Sprintf("Fleet verified a YouTrack %s for %s (https://%s/issue/%s), correlated with Fleet task %s. Check current assignment and project policy before acting. Reuse the linked Fleet task and use youtrack_comment_sync for question and result notices. Fleet posts the link notice and closes the issue after result acceptance.", action.kind(), issue.Key, b.Instance, issue.Key, taskID)
	_, _, sent, err := admitBotWake(q, bot, botWakeReq{Cause: "needs_you", DedupKey: "youtrack:" + b.ID + ":" + sha256hex([]byte(issue.ID+" "+action.ID)),
		Text: msg, SentBy: "Fleet", Source: "trigger", Trigger: &trigger, Addressed: true, Thread: "task:" + taskID})
	if err != nil {
		return "", err
	}
	if sent {
		return action.ID, q.db().YoutrackCountWake(q.ctx(), trigger.ID)
	}
	return "", nil
}

func youtrackTaskActionable(q *Request, link db.YoutrackTask, action youtrackActivity, events []youtrackActivity, b db.YoutrackBinding) (bool, error) {
	taskID := *link.TaskID
	task, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || deref(task.ProjectID) != b.ProjectID {
		return false, err
	}
	switch task.State {
	case db.TaskStateCancelled, db.TaskStateCompleted, db.TaskStateFailed:
		return false, nil
	case db.TaskStatePaused:
		if deref(task.PauseReason) != "held" {
			return false, errYoutrackWait
		}
	}
	wait, err := q.db().YoutrackTaskWait(q.ctx(), &taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil || action.kind() != "assignment" || wait.Kind == db.QuestionKindSecret ||
		wait.AddressedTo != nil &&
			*wait.AddressedTo != b.ReviewerPerson && *wait.AddressedTo != "bot:"+b.BotID {
		return false, err
	}
	if wait.ProviderCreatedMs == nil {
		return false, errYoutrackWait
	}
	// An open Fleet milestone requires a reviewer reply after its notice and a verified return assignment.
	return slices.ContainsFunc(events, func(e youtrackActivity) bool {
		return e.kind() == "comment" && e.Author.ID == b.ReviewerUserID && e.At > *wait.ProviderCreatedMs && e.At > link.DecisionMs && e.At <= action.At
	}), nil
}
