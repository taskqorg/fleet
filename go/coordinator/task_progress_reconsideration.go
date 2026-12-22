package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

// progressObservationPending is only returned after every other progress gate
// has passed. It cannot be used as an owner approval or a run admission.
type progressObservationPending struct {
	TaskID, Project, Provider, Host, Repo, Branch, Head, Writer string
	Number                                                      int64
}

func (*progressObservationPending) Error() string {
	return "progress review requires a fresh forge observation"
}

type progressReconsideration struct {
	WakeID  string                     `json:"wakeId"`
	Request budgetReviewRequest        `json:"request"`
	Binding progressObservationPending `json:"binding"`
}

// progressObservationWait: the disposition of a parked progress review wake; queries/task_lifecycle.sql arms it by this text.
const progressObservationWait = "progress observation pending"

// progressReviewWakeOpen: the retained request can still start by itself, parked for a fresh observation or armed.
// A wake settled with any other disposition never runs again.
func progressReviewWakeOpen(w db.TaskWake) bool {
	return w.Disposition == nil || *w.Disposition == progressObservationWait
}

func progressReviewWakeID(project, caller, requestID string) string {
	return "progress-review:" + frameHash([]any{project, caller, requestID})
}

func progressBindingFor(taskID, project, writer string, pr db.TaskLatestPublishedPRRow) progressObservationPending {
	return progressObservationPending{TaskID: taskID, Project: project, Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo, Number: pr.Number, Branch: pr.Branch, Head: strings.ToLower(pr.HeadSha), Writer: writer}
}

// A managed retry after a budget refusal has no committed tool receipt. It must
// keep the identity of the retained request even though it starts in the API.
func bindProgressReviewRetry(q *Request, r *contract.SessionStartRequest) error {
	caller := deref(r.CallerExecutionId)
	if q.host == nil || q.person == nil || q.agentRunProject == "" || caller == "" || q.agent != "execution:"+caller {
		return nil
	}
	w, err := q.db().TaskWakeGet(q.ctx(), progressReviewWakeID(q.agentRunProject, caller, deref(r.RequestId)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p, _, err := progressReconsiderationRecord(q, w)
	if err != nil {
		return err
	}
	if string(jsonNorm(p.Request.Body)) != string(jsonNorm(q.body)) || p.Request.Director != q.person.Email {
		return fail(409, "Review request identity changed")
	}
	status, err := checkRetainedProgressReview(q, p, r)
	if err != nil {
		return err
	}
	if status == progressObservationWait && progressReviewWakeOpen(w) {
		return keptReviewRefusal(status, budgetReviewKeptProgress)
	}
	if status != "" {
		return fail(409, status)
	}
	bindRetainedProgressReview(q, p)
	return nil
}

// retainProgressReconsideration is called after an authenticated managed
// session_start failed only because the eligible exact review lacked a fresh
// observation. Its parked task wake cannot run until a later poll arms it.
// It reports whether the wake can still start the request, which is when the 409 may promise that.
func retainProgressReconsideration(q *Request, p progressObservationPending) (bool, error) {
	var request contract.SessionStartRequest
	if q.person == nil || json.Unmarshal(q.body, &request) != nil || !budgetReviewRequestShape(q, deref(request.CallerExecutionId)) ||
		deref(request.ProjectId) != p.Project || deref(request.CallerSessionId) != p.Writer ||
		deref(request.ReviewBranch) != p.Branch || !strings.EqualFold(deref(request.ReviewHeadSha), p.Head) ||
		deref(request.RequestId) == "" || p.Number <= 0 {
		return false, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), p.TaskID); err != nil {
		return false, err
	}
	task, err := taskLoad(q, p.TaskID)
	if err != nil {
		return false, err
	}
	saved := budgetReviewRequest{Body: append(json.RawMessage(nil), q.body...), Director: q.person.Email, Grants: budgetReviewGrantVersion(q.person)}
	if err := checkBudgetReviewRequester(q, task, saved, &request); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return false, nil
		}
		return false, err
	}
	reviewer := agentSession{ProjectID: p.Project, ReviewTaskID: p.TaskID, ReviewHead: p.Head, Role: "reviewer", CreatedBySessionID: p.Writer}
	progress, err := taskProgressReviewAdmission(q, &reviewer, task)
	var still *progressObservationPending
	freshNow := err == nil && progress.matchesReview(p)
	if !freshNow && !errors.As(err, &still) {
		if err != nil {
			return false, err
		}
		return false, nil
	}
	if !freshNow && *still != p {
		return false, nil
	}
	key := progressReviewWakeID(p.Project, deref(request.CallerExecutionId), deref(request.RequestId))
	existing, err := q.db().TaskWakeGet(q.ctx(), key)
	if err == nil {
		old, err := q.db().TaskProgressReconsiderationAudit(q.ctx(), deref(existing.CursorID))
		if err != nil {
			return false, err
		}
		var prior progressReconsideration
		if json.Unmarshal(old.Value, &prior) != nil || string(jsonNorm(prior.Request.Body)) != string(jsonNorm(saved.Body)) || prior.WakeID != key || prior.Request.Director != saved.Director || prior.Request.Grants != saved.Grants || prior.Binding != p {
			return false, fail(409, "Review request identity changed")
		}
		return progressReviewWakeOpen(existing), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	id, err := auditChange(q, "task:"+p.TaskID, "run-budget-progress-pending", nil, progressReconsideration{WakeID: key, Request: saved, Binding: p}, auditExtra{ProjectID: &p.Project, Reason: "Authenticated exact-head review awaits fresh source observation"})
	if err != nil {
		return false, err
	}
	if err := kitParkProgressReconsideration(q, key, p.TaskID, p.Project, id); err != nil {
		return false, err
	}
	// The parked request also has one durable bounded timeout. It never admits work.
	if err := kitScheduleProgressTimeout(q, key, p.Project, time.Now().Add(deliveryProofStallLimit)); err != nil {
		return false, err
	}
	// A fresh poll may have completed between the refused savepoint and this
	// retention. Do not lose that edge while holding the admission lock.
	if freshNow {
		n, err := kitArmProgressReconsideration(q, key)
		if err != nil {
			return false, err
		}
		if n > 0 {
			return true, kitNotify(q, taskWakeQueue)
		}
	}
	return true, nil
}

func progressReconsiderationRecord(q *Request, w db.TaskWake) (progressReconsideration, db.AuditLog, error) {
	var record progressReconsideration
	row, err := q.db().TaskProgressReconsiderationAudit(q.ctx(), deref(w.CursorID))
	if err != nil {
		return record, row, err
	}
	if json.Unmarshal(row.Value, &record) != nil || w.TaskID == nil || w.ProjectID == nil || row.Target != "task:"+*w.TaskID || deref(row.ProjectID) != *w.ProjectID || record.WakeID != w.ID || record.Binding.TaskID != *w.TaskID || record.Binding.Project != *w.ProjectID || row.Actor != "execution:"+jsonPathString(record.Request.Body, "callerExecutionId") || deref(row.OnBehalfOf) != record.Request.Director {
		return record, row, fail(409, "Retained progress request is not bound to its original requester")
	}
	return record, row, nil
}

// A fresh source read arms one existing request-bound wake; it never starts an
// execution. Retained proof coalescing must not suppress this separate signal.
func armProgressReconsiderations(q *Request, t db.Task, pr deliveryMergedPR, at time.Time) error {
	if at.IsZero() || time.Now().Before(at) || time.Since(at) > reviewLiveMaxAge {
		return nil
	}
	ref, err := url.Parse(pr.URL)
	if err != nil || ref.Hostname() == "" {
		return nil
	}
	provider := "github"
	if strings.Contains(ref.Path, "/-/merge_requests/") {
		provider = "gitlab"
	}
	rows, err := q.db().TaskProgressReconsiderationPending(q.ctx(), db.TaskProgressReconsiderationPendingParams{TaskID: t.ID, ProjectID: deref(t.ProjectID), Provider: provider, Host: ref.Hostname(), Repo: pr.Repo, Number: strconv.FormatInt(pr.Number, 10)})
	if err != nil {
		return err
	}
	for _, w := range rows {
		p, a, err := progressReconsiderationRecord(q, w)
		if err != nil {
			var refusal *HTTPError
			if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &refusal) && refusal.Code < 500 {
				continue
			}
			return err
		}
		b := p.Binding
		if !at.After(a.At) || b.Provider != provider || !strings.EqualFold(b.Host, ref.Hostname()) || !strings.EqualFold(b.Repo, pr.Repo) || b.Number != pr.Number {
			continue
		}
		n, err := kitArmProgressReconsideration(q, w.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			if err := kitNotify(q, taskWakeQueue); err != nil {
				return err
			}
		}
	}
	return nil
}

// A complete open-list read can also establish that the requested PR vanished.
// It only arms retained requests; admission remains a separate operation.
func armProgressReconsiderationsFromCompleteLists(q *Request, repos map[string]*deliveryRepo) error {
	now := time.Now()
	for key, repo := range repos {
		if repo == nil || repo.problem != "" || !repo.ci.OpenListComplete || repo.ci.OpenListStartedAt.IsZero() || now.Before(repo.ci.OpenListStartedAt) || now.Sub(repo.ci.OpenListStartedAt) > reviewLiveMaxAge {
			continue
		}
		provider, host, slug := "github", "github.com", key
		if rest, ok := strings.CutPrefix(key, "gitlab:"); ok {
			provider = "gitlab"
			var found bool
			host, slug, found = strings.Cut(rest, "/")
			if !found {
				continue
			}
		}
		for _, project := range repo.projects {
			rows, err := q.db().TaskProgressReconsiderationRepoPending(q.ctx(), db.TaskProgressReconsiderationRepoPendingParams{ProjectID: project, Provider: provider, Host: host, Repo: slug})
			if err != nil {
				return err
			}
			for _, w := range rows {
				p, a, err := progressReconsiderationRecord(q, w)
				if err != nil {
					var refusal *HTTPError
					if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &refusal) && refusal.Code < 500 {
						continue
					}
					return err
				}
				if !repo.ci.OpenListStartedAt.After(a.At) || p.Binding.Provider != provider || !strings.EqualFold(p.Binding.Host, host) || !strings.EqualFold(p.Binding.Repo, slug) {
					continue
				}
				n, err := kitArmProgressReconsideration(q, w.ID)
				if err != nil {
					return err
				}
				if n > 0 {
					if err := kitNotify(q, taskWakeQueue); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// Re-evaluation repeats the ordinary admission and authority checks before
// resuming the retained request in the same transaction.
func evaluateProgressReconsideration(q *Request, w db.TaskWake) (string, error) {
	p, _, err := progressReconsiderationRecord(q, w)
	if err != nil {
		var refusal *HTTPError
		if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &refusal) && refusal.Code < 500 {
			return "progress reconsideration blocked: request unavailable", nil
		}
		return "", err
	}
	var req contract.SessionStartRequest
	if json.Unmarshal(p.Request.Body, &req) != nil {
		return "progress reconsideration blocked: invalid request", nil
	}
	if status, err := checkRetainedProgressReview(q, p, &req); status != "" {
		return status, nil
	} else if err != nil {
		return "", err
	}
	bindRetainedProgressReview(q, p)
	q.body = p.Request.Body
	reply, err := sessionStart(q, &req)
	if err != nil {
		return "", err
	}
	executionID, _ := jsonText(reply.ExecutionId)
	if executionID == "" {
		return "", fail(409, "The retained progress request did not admit a reviewer")
	}
	if err := audit(q, "task:"+p.Binding.TaskID, "run-budget-progress-reconsidered", nil, struct{ Wake, Head, Execution string }{w.ID, p.Binding.Head, executionID}, auditExtra{ProjectID: &p.Binding.Project, Reason: "Original authenticated review request resumed after fresh observation"}); err != nil {
		return "", err
	}
	if err := problemClose(q, progressObservationCause(p.Binding.TaskID, w.ID)); err != nil {
		return "", err
	}
	return "progress review admitted", nil
}

// A retained review must qualify for progress before either entry point can start it.
// A personal approval still follows its own reply wake.
func checkRetainedProgressReview(q *Request, p progressReconsideration, req *contract.SessionStartRequest) (string, error) {
	if err := q.db().TaskLifecycleLock(q.ctx(), p.Binding.TaskID); err != nil {
		return "", err
	}
	task, err := taskLoad(q, p.Binding.TaskID)
	if err != nil {
		return "", err
	}
	if task.HeldBy != nil || task.State == db.TaskStatePaused || !openTask[string(task.State)] || scheduledAhead(task, time.Now()) {
		return "progress reconsideration blocked: task unavailable", nil
	}
	if blocked, err := openDependency(q, task.ID); err != nil {
		return "", err
	} else if blocked {
		return "progress reconsideration blocked: dependency", nil
	}
	if err := checkBudgetReviewRequester(q, task, p.Request, req); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return "progress reconsideration blocked: requester authority changed", err
		}
		return "", err
	}
	s := agentSession{ProjectID: p.Binding.Project, ReviewTaskID: task.ID, ReviewHead: p.Binding.Head, Role: "reviewer", CreatedBySessionID: p.Binding.Writer}
	budget, err := taskRunBudgetAdmission(q, &s, task, false)
	var pending *progressObservationPending
	if errors.As(err, &pending) {
		if *pending != p.Binding {
			return "progress reconsideration blocked: eligibility changed", nil
		}
		return progressObservationWait, nil
	}
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return "progress reconsideration blocked: eligibility changed", nil
		}
		return "", err
	}
	if budget == nil || !budget.progress.matchesReview(p.Binding) {
		return "progress reconsideration blocked: eligibility changed", nil
	}
	return "", nil
}

func bindRetainedProgressReview(q *Request, p progressReconsideration) {
	q.budgetReview = &budgetReviewContinuation{budgetReviewRequest: p.Request, TaskID: p.Binding.TaskID, Progress: &p.Binding}
}

// A timeout escalates an unverified source to operations and leaves the
// original parked request available to a later fresh observation.
func progressObservationTimeout(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	original, err := q.db().TaskWakeGet(q.ctx(), w.SourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "progress request unavailable", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	p, record, err := progressReconsiderationRecord(q, original)
	if err != nil {
		var refusal *HTTPError
		if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &refusal) && refusal.Code < 500 {
			return "progress request unavailable", time.Time{}, nil
		}
		return "", time.Time{}, err
	}
	due := record.At.Add(deliveryProofStallLimit)
	if now.Before(due) {
		return "waiting for source observation", due, nil
	}
	if original.Disposition == nil {
		return "reconsideration in progress", now.Add(time.Minute), nil
	}
	if *original.Disposition != progressObservationWait {
		return "progress observation settled", time.Time{}, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), p.Binding.TaskID); err != nil {
		return "", time.Time{}, err
	}
	task, err := taskLoad(q, p.Binding.TaskID)
	if err != nil {
		return "", time.Time{}, err
	}
	if !openTask[string(task.State)] || task.State == db.TaskStatePaused || task.HeldBy != nil {
		return "progress task unavailable", time.Time{}, nil
	}
	if err := taskRecoveryProblem(q, task, "", p.Binding.Writer, "Fresh source observation for the retained review request is unavailable after the delivery proof window", progressObservationKind(original.ID)); err != nil {
		return "", time.Time{}, err
	}
	return "progress observation escalated", time.Time{}, nil
}

// Each retained request owns its own timeout Problem.
func progressObservationKind(wakeID string) string {
	return "progress_observation:" + strings.TrimPrefix(wakeID, "progress-review:")
}
func progressObservationCause(taskID, wakeID string) string {
	return taskRecoveryCause(taskID, progressObservationKind(wakeID))
}
