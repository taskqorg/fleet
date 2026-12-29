package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const reviewResultQueue = "review-result"
const reviewReportWait = 30 * time.Minute

// reviewClosingRule goes with every message that tells an author about a failed review, so every author gets it, whatever the profile.
const reviewClosingRule = " Repair only the blocking findings, and make the change simpler: before you add a mechanism, remove something, narrow the task without dropping what the owner asked for, or leave that case as it was. " +
	"The next review is a closing check of the repair, not a new search. In its request, state for each blocking finding what you changed and the result on the new head. " +
	"Request it when every blocking finding is closed, or give the reason why you dispute one or cannot fix it."

func init() {
	kitRegister(&kitQueue{
		Name: reviewResultQueue, Period: time.Second, Limit: 4, Workers: 4,
		Due: reviewResultDue, Step: reviewResultStep,
		Retry: kitRetry{Table: "review_result_work", Key: "execution_id",
			Guard: "review_result_work.delivered_at IS NULL AND review_result_work.attempts=$5::int",
			Class: func(error) string { return "review_result_delivery_failed" }, OnFail: reviewResultFailed},
	})
}

func detachedReview(s *agentSession) bool {
	return s.CreatedBySessionID != "" && s.Branch != nil && !*s.Branch &&
		(s.Preset == "review" || s.Role == "reviewer" || s.ReviewChoice != "")
}

func queueReviewResult(q *Request, execution, status string) error {
	added, err := q.db().ReviewResultAdd(q.ctx(), db.ReviewResultAddParams{ExecutionID: execution, Status: status})
	if err != nil || added == 0 {
		return err
	}
	return kitNotify(q, reviewResultQueue)
}

func reviewResultDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rows, err := q.db().ReviewResultsDue(q.ctx(), db.ReviewResultsDueParams{DueAt: now, BatchSize: int32(limit)})
	out := make([]*kitClaim, 0, len(rows))
	for _, row := range rows {
		out = append(out, &kitClaim{Key: row.ExecutionID, Attempts: int(row.Attempts), Guard: []any{row.Attempts}})
	}
	return out, err
}

func reviewResultStep(q *Request, now time.Time, claim *kitClaim) error {
	// The receipt and artifact settlement use the same execution fence.
	// Select and deliver the status in one transaction under that fence.
	locks, err := hostReceiptEntityLocks(q, claim.Key)
	if err != nil {
		return err
	}
	if err := kitLock(q, locks...); err != nil {
		return err
	}
	work, err := q.db().ReviewResultGet(q.ctx(), claim.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || work.DeliveredAt != nil {
		return err
	}
	if err, ok := claim.Result.(error); ok {
		return err
	}
	e, err := getExecution(q, claim.Key)
	if err != nil {
		return err
	}
	if e.State == "waiting" && e.rest["receiptRestoredAt"] != nil {
		return errKitSkip
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if !work.ArtifactStored {
		var expiredReport string
		if detachedReview(&s) {
			// The tracked report can be tombstoned while this work waits.
			if err := showDeleted(q); err != nil {
				return err
			}
			report, err := q.db().ReviewUnstoredReport(q.ctx(), e.ID)
			resetErr := hideDeleted(q)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if resetErr != nil {
				return resetErr
			}
			if report.EndedAt != nil {
				deadline := report.EndedAt.Add(reviewReportWait)
				if now.Before(deadline) {
					// Keep watching this report if the reviewer finishes uploading it before the deadline.
					if work.ArtifactID == nil {
						if _, err := q.db().ReviewResultReserveArtifact(q.ctx(), db.ReviewResultReserveArtifactParams{
							ExecutionID: e.ID, ArtifactID: &report.ID,
						}); err != nil {
							return err
						}
					}
					return kitSchedule(q, reviewResultQueue, e.ID, deadline)
				}
				expiredReport = report.ID
			}
		}
		final, err := q.db().ReviewFinalReply(q.ctx(), db.ReviewFinalReplyParams{ExecutionID: &e.ID, Completed: work.Status == "completed"})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if strings.TrimSpace(final) != "" {
			review, err := execGet(q.ctx(), q.app, e.ID)
			if err != nil {
				return err
			}
			task, err := reviewResultTask(q, &s, deref(review.ProjectID), review.TaskID)
			if err != nil {
				return err
			}
			scope := "prod"
			if review.Experiment != nil {
				scope = "lab"
			}
			if _, err := recordReviewVerdict(q, &s, &e, reviewReportText(final)); err != nil {
				return err
			}
			id := work.ArtifactID
			if expiredReport != "" && deref(id) == expiredReport {
				if err := q.db().ReviewResultReleaseReport(q.ctx(), db.ReviewResultReleaseReportParams{ExecutionID: e.ID, ArtifactID: id}); err != nil {
					return err
				}
				id = nil
			}
			if id == nil {
				// Reserve the identity before the store call. A restarted worker sees the same ID.
				id, err = q.db().ReviewResultReserveArtifact(q.ctx(), db.ReviewResultReserveArtifactParams{ExecutionID: e.ID, ArtifactID: ptr(newID())})
				if err != nil {
					return err
				}
			}
			a := q.app
			claim.Call = func(ctx context.Context) any {
				_, _, err := saveTaskObjectAs(ctx, a, review.ProjectID, task, scope, e.ID, "review-reply.md",
					[]byte(final), "text/markdown; charset=utf-8", deref(id))
				if err != nil {
					return err
				}
				return true
			}
			return nil
		}
		if expiredReport != "" {
			return finishMissingReviewReport(q, &e, &s, expiredReport, work.Status)
		}
		// A reserved ID can exist while the store is unavailable. Only pass through a stored ID.
		work.ArtifactID = nil
	}
	missingReason := firstString(confirmedReviewStopReason(&e), "the review ended without a final reply")
	verdict := deref(work.Verdict)
	if verdict == "" && work.ArtifactStored {
		// A report the reviewer stored itself has no recorded verdict; its final reply can still state one.
		final, err := reviewRoundText(q, work, false)
		if err != nil {
			return err
		}
		if verdict, err = recordReviewVerdict(q, &s, &e, final); err != nil {
			return err
		}
	}
	return deliverReviewResult(q, &s, &e, work.Status, work.ArtifactID, verdict, missingReason)
}

func recordReviewVerdict(q *Request, s *agentSession, e *agentExecution, report string) (string, error) {
	head, verdict, summary := reviewVerdictDetail(report)
	if head == "" && verdict != reviewPass {
		head = s.ReviewHead
	}
	task, err := reviewResultTask(q, s, e.ProjectID, optStr(firstString(e.TaskID, s.ReviewTaskID)))
	if err == nil {
		err = reviewVerdictHistory(q, e.ID, optStr(e.ProjectID), deref(task), verdict, summary)
	}
	if err != nil {
		return "", err
	}
	return verdict, q.db().ReviewResultSetVerdict(q.ctx(), db.ReviewResultSetVerdictParams{
		ExecutionID: e.ID, ReviewHead: head, Verdict: verdict, VerdictSummary: summary, EarlierFindings: reviewEarlierFindings(report),
	})
}

// reviewVerdictHistory: the entry of a review's verdict in History, written before the verdict itself in the same
// transaction. A retry that reads the same verdict again, or a review without a readable one, adds nothing.
func reviewVerdictHistory(q *Request, execution string, project *string, task, verdict, summary string) error {
	stored, err := q.db().ReviewResultGet(q.ctx(), execution)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if verdict == "" || verdict == deref(stored.Verdict) {
		return nil
	}
	return audit(q, "review-verdict:"+execution, "verdict", stored.Verdict, verdict, auditExtra{ProjectID: project, TaskID: task, Reason: summary})
}

func confirmedReviewStopReason(e *agentExecution) string {
	if e.State == "cancelled" && e.Observation == "confirmed" && isTrue(e.StopRequested) && e.StopDetail == stoppedBeforeDispatch {
		return "the review was " + e.StopDetail
	}
	return ""
}

func deliverReviewResult(q *Request, s *agentSession, e *agentExecution, status string, artifactID *string, verdict, missingReason string) error {
	if s.CreatedBySessionID != "" {
		if artifactID == nil {
			if settled, err := settleAcceptedReviewResult(q, s, e); err != nil || settled {
				return err
			}
		}
		frozen, err := reviewResultSuperseded(q, s, e)
		if err != nil {
			return err
		}
		if !frozen {
			var fails []db.TaskReviewFailsRow
			if verdict == reviewFail {
				task, err := reviewResultTask(q, s, e.ProjectID, optStr(firstString(e.TaskID, s.ReviewTaskID)))
				if err != nil {
					return err
				}
				if fails, err = q.db().TaskReviewFails(q.ctx(), deref(task)); err != nil {
					return err
				}
			}
			if err := wakeRequester(q, s, e, status, reviewResultText(artifactID, verdict, fails), artifactID != nil); err != nil {
				return err
			}
		}
		if artifactID == nil && !frozen {
			// The wake above told the requester the outcome, so only the result itself is missing.
			var data map[string]string
			if data, err = reviewProblemData(q, e, s); err == nil {
				err = raiseMissingReviewResult(q, e, s, missingReason, data)
			}
			if err == nil {
				err = problemClose(q, reviewRequesterCause(e.ID))
			}
		} else {
			err = problemsClose(q, []string{reviewResultCause(e.ID), reviewRequesterCause(e.ID)})
		}
		if err != nil {
			return err
		}
	}
	return q.db().ReviewResultDelivered(q.ctx(), e.ID)
}

// reviewSeriesText: from the second failed review in a row the author gets every report of the series and answers one question first.
func reviewSeriesText(fails []db.TaskReviewFailsRow) string {
	if len(fails) < reviewSeriesLook {
		return ""
	}
	var reports []string
	for _, f := range fails {
		if f.ArtifactID != "" {
			reports = append(reports, f.ArtifactID)
		}
	}
	return fmt.Sprintf(" This is failed review %d in a row. Read every report of the series: %s. Before you change code, decide whether the findings, "+
		"earlier and new, are places of one mistake. If they are, name the broken rule and fix it where the rule is decided, not at each place. "+
		"Say in the next review request which of the two it is and why. If the task text itself has to change, say so in your final reply: "+
		"the coordinator or HAL0 can amend the task with task_update.", len(fails), strings.Join(reports, ", "))
}

// reviewResultText: the result part of the requester's wake. Only a readable Fail adds the closing rule.
func reviewResultText(artifactID *string, verdict string, fails []db.TaskReviewFailsRow) string {
	if artifactID == nil {
		return " Fleet has no final review reply to store."
	}
	text := fmt.Sprintf(" Review result stored as %s. Read it with artifact_get.", *artifactID)
	if verdict == reviewFail {
		text += " The verdict is Fail." + reviewClosingRule + reviewSeriesText(fails)
	}
	return text
}

// earlierReviews: what a reviewer of head gets about the other reviews of the task. Fleet states facts only; whether one
// of them searched this change, and so whether this is a closing check, is the reviewer's reading. A head is of the same
// change only when publish receipts put it in the same pull request.
func earlierReviews(q *Request, reviewer, task, head string) ([]contract.EarlierReview, error) {
	reports, err := q.db().ReviewEarlierReports(q.ctx(), db.ReviewEarlierReportsParams{SessionID: reviewer, TaskID: task})
	if err != nil || len(reports) == 0 {
		return nil, err
	}
	published, err := q.db().TaskReviewPublishedChanges(q.ctx(), task)
	if err != nil {
		return nil, err
	}
	changes := map[string]reviewChangeKey{}
	for _, p := range published {
		changes[p.HeadSha] = reviewChangeKeyOf(p)
	}
	current, known := changes[head]
	out := make([]contract.EarlierReview, 0, len(reports))
	for _, r := range reports {
		change, ok := changes[r.Head]
		out = append(out, contract.EarlierReview{ArtifactId: r.ArtifactID, Head: r.Head, SameChange: known && ok && change == current})
	}
	return out, nil
}

// A late result remains stored evidence, but it cannot wake the writer
// with findings from before the applied replan.
func reviewResultSuperseded(q *Request, s *agentSession, e *agentExecution) (bool, error) {
	task, err := reviewResultTask(q, s, e.ProjectID, optStr(e.TaskID))
	if err != nil || task == nil {
		return false, err
	}
	appliedAt, err := q.db().TaskLastAppliedReplan(q.ctx(), *task)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	requested := e.CreatedAt
	if requested == 0 {
		requested = s.CreatedAt
	}
	return appliedAt.Valid && requested < appliedAt.Time.UnixMilli(), err
}

func reviewResultTask(q *Request, s *agentSession, project string, reviewTask *string) (*string, error) {
	if project == "" {
		return reviewTask, nil
	}
	if s.CreatedByExecutionID != "" {
		caller, err := q.db().ArtExecution(q.ctx(), s.CreatedByExecutionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if deref(caller.ProjectID) == project && caller.TaskID != nil {
			return caller.TaskID, nil
		}
	}
	caller, err := sessionMaybe(q, s.CreatedBySessionID)
	if err != nil {
		return nil, err
	}
	if caller != nil && caller.ProjectID == project && caller.TaskID != "" {
		return &caller.TaskID, nil
	}
	return reviewTask, nil
}

func reviewResultCause(execution string) string { return "review-result-missing:" + execution }

func reviewRequesterCause(execution string) string { return "review-result-undelivered:" + execution }

func reviewResultFailed(q *Request, claim *kitClaim, _ error) error {
	work, err := q.db().ReviewResultGet(q.ctx(), claim.Key)
	if err != nil || work.DeliveredAt != nil {
		return err
	}
	e, err := getExecution(q, claim.Key)
	if err != nil {
		return err
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	reason := "the requester wake failed and Fleet will retry"
	if !work.ArtifactStored {
		if settled, err := settleAcceptedReviewResult(q, &s, &e); err != nil || settled {
			return err
		}
		reason = "artifact storage failed and Fleet will retry"
		if stopped := confirmedReviewStopReason(&e); stopped != "" {
			reason = stopped + ". Fleet will retry reporting the outcome"
		}
	} else if err := problemClose(q, reviewResultCause(e.ID)); err != nil {
		return err
	}
	return reviewResultProblems(q, &e, &s, !work.ArtifactStored, reason)
}

func reviewResultProblems(q *Request, e *agentExecution, s *agentSession, missing bool, reason string) error {
	data, err := reviewProblemData(q, e, s)
	if err != nil {
		return err
	}
	if missing {
		if err := raiseMissingReviewResult(q, e, s, reason, data); err != nil {
			return err
		}
	}
	return problemRaise(q, reviewResultQueue, Problem{Cause: reviewRequesterCause(e.ID), ProjectID: s.ProjectID, RefreshText: true,
		Text: "Requester did not receive the detached Review result because " + reason + ".", Data: data})
}

func reviewProblemData(q *Request, e *agentExecution, s *agentSession) (map[string]string, error) {
	task, err := reviewResultTask(q, s, s.ProjectID, strPtr(e.TaskID))
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"executionId": e.ID, "sessionId": s.ID, "taskId": deref(task),
		"requesterSessionId": s.CreatedBySessionID, "requesterExecutionId": s.CreatedByExecutionID,
	}, nil
}

func raiseMissingReviewResult(q *Request, e *agentExecution, s *agentSession, reason string, data map[string]string) error {
	return problemRaise(q, reviewResultQueue, Problem{Cause: reviewResultCause(e.ID), ProjectID: s.ProjectID, RefreshText: true,
		Text: "Detached Review has no stored result because " + reason + ".", Data: data})
}

const missingReviewReport = " The review report was never stored, so this review has no verdict. Request the review again if it is still needed."

func finishMissingReviewReport(q *Request, e *agentExecution, s *agentSession, reportID, status string) error {
	data, err := reviewProblemData(q, e, s)
	if err != nil {
		return err
	}
	if task := data["taskId"]; task != "" {
		if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
			return err
		}
	}
	superseded, err := reviewResultSuperseded(q, s, e)
	if err != nil {
		return err
	}
	causes := []string{reviewRequesterCause(e.ID)}
	if superseded {
		causes = append(causes, reviewResultCause(e.ID))
	} else {
		data["unstoredReportId"] = reportID
		if err := raiseMissingReviewResult(q, e, s, "the report was not stored within 30 minutes and no final reply was retained", data); err != nil {
			return err
		}
		if err := wakeRequester(q, s, e, status, missingReviewReport, false); err != nil {
			return err
		}
	}
	if err := problemsClose(q, causes); err != nil {
		return err
	}
	return q.db().ReviewResultDelivered(q.ctx(), e.ID)
}

// reviewReportText: the Markdown report of a final reply. A structured reply {"report": "..."} carries it in the
// report field; any other reply is the report itself.
func reviewReportText(final string) string {
	var structured struct {
		Report string `json:"report"`
	}
	if trimmed := strings.TrimSpace(final); strings.HasPrefix(trimmed, "{") &&
		json.Unmarshal([]byte(trimmed), &structured) == nil && strings.TrimSpace(structured.Report) != "" {
		return structured.Report
	}
	return final
}

type reviewChangeKey struct {
	Provider, Host, Repo string
	Number               int64
}

func reviewChangeKeyOf(c db.TaskReviewPublishedChangesRow) reviewChangeKey {
	return reviewChangeKey{c.Provider, strings.ToLower(c.Host), strings.ToLower(c.Repo), c.Number}
}

func reviewRoundText(q *Request, row db.ReviewResultGetRow, useArtifact bool) (string, error) {
	final, err := q.db().ReviewFinalReply(q.ctx(), db.ReviewFinalReplyParams{
		ExecutionID: &row.ExecutionID, Completed: row.Status == "completed",
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var structured struct{ Report string }
	if strings.HasPrefix(strings.TrimSpace(final), "{") && json.Unmarshal([]byte(final), &structured) == nil && structured.Report != "" {
		return structured.Report, nil
	}
	if final == "" && useArtifact && row.ArtifactStored {
		if raw, err := artifactBytes(withTx(q), q.app, deref(row.ArtifactID), 1<<20); err == nil {
			return string(raw), nil
		}
	}
	return final, nil
}

// resolveSessionStartReviewTask resolves the task ID for a reviewer started via session_start.
// fromWriter: the caller belongs to that target task as a non-reviewer session.
func resolveSessionStartReviewTask(q *Request, explicitTaskID, subject, pid, callerExecID, callerSessionID string) (taskID string, fromWriter bool) {
	taskID = explicitTaskID
	if taskID == "" && subject != "" {
		if tid, ok := strings.CutPrefix(subject, "task:"); ok && tid != "" {
			if resolved, err := taskFor(q, tid, pid, false); err == nil && resolved != "" {
				taskID = resolved
			}
		}
	}
	var callerTaskID string
	var callerIsWriter bool
	if callerSessionID != "" {
		if caller, err := sessionMaybe(q, callerSessionID); err == nil && caller != nil {
			if pid == "" || caller.ProjectID == pid {
				callerTaskID = caller.TaskID
				callerIsWriter = caller.Role != "reviewer" && caller.Preset != "review" && (caller.Branch == nil || *caller.Branch)
			}
		}
	}
	if callerTaskID == "" && callerExecID != "" {
		if caller, err := q.db().ArtExecution(q.ctx(), callerExecID); err == nil && caller.TaskID != nil && *caller.TaskID != "" {
			if pid == "" || deref(caller.ProjectID) == pid {
				callerTaskID = *caller.TaskID
			}
		}
	}
	if taskID == "" {
		taskID = callerTaskID
	}
	return taskID, taskID != "" && callerTaskID == taskID && callerIsWriter && callerExecID != ""
}

// independentReviewIdentity is shared with the publication review gate. A new
// execution on a forbidden conversation is not independent work.
func independentReviewIdentity(candidate agentExecution, executionID, sessionID string) bool {
	return candidate.SessionID != "" && (executionID == "" || candidate.ID != executionID) && candidate.SessionID != sessionID
}
