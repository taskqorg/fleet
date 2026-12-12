package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const reviewResultQueue = "review-result"
const requestReviewAgain = "request_review_again"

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

func reviewResultStep(q *Request, _ time.Time, claim *kitClaim) error {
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
			head, verdict, summary := reviewVerdictDetail(final)
			if head == "" && verdict != reviewPass {
				head = s.ReviewHead
			}
			if err := q.db().ReviewResultSetVerdict(q.ctx(), db.ReviewResultSetVerdictParams{
				ExecutionID: e.ID, ReviewHead: head, Verdict: verdict, VerdictSummary: summary,
			}); err != nil {
				return err
			}
			id := work.ArtifactID
			if id == nil {
				// Reserve the identity before the store call. A restarted worker sees the same ID.
				id, err = q.db().ReviewResultReserveArtifact(q.ctx(), db.ReviewResultReserveArtifactParams{ExecutionID: e.ID, ArtifactID: ptr(newID())})
				if err != nil {
					return err
				}
			}
			a := q.app
			claim.Call = func(ctx context.Context) any {
				_, _, err := saveTaskObjectWith(ctx, a, review.ProjectID, task, scope, e.ID, "review-reply.md",
					[]byte(final), "text/markdown; charset=utf-8", deref(id), writeReviewObject)
				if err != nil {
					return err
				}
				return true
			}
			return nil
		}
		// A reserved ID can exist while the store is unavailable. Only pass through a stored ID.
		id, err := q.db().StoredReviewReport(q.ctx(), db.StoredReviewReportParams{ExecutionID: &e.ID, ProjectID: strPtr(s.ProjectID)})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			work.ArtifactID = nil
		case err != nil:
			return err
		default:
			work.ArtifactID = &id
			if err := q.db().ReviewResultSetArtifact(q.ctx(), db.ReviewResultSetArtifactParams{ExecutionID: e.ID, ArtifactID: &id}); err != nil {
				return err
			}
		}
	}
	missingReason := firstString(confirmedReviewStopReason(&e), "the review ended without a final reply")
	return deliverReviewResult(q, &s, &e, work.Status, work.ArtifactID, missingReason)
}

func confirmedReviewStopReason(e *agentExecution) string {
	if e.State == "cancelled" && e.Observation == "confirmed" && isTrue(e.StopRequested) && e.StopDetail == stoppedBeforeDispatch {
		return "the review was " + e.StopDetail
	}
	return ""
}

func deliverReviewResult(q *Request, s *agentSession, e *agentExecution, status string, artifactID *string, missingReason string) error {
	requester, err := sessionMaybe(q, s.CreatedBySessionID)
	if err != nil {
		return err
	}
	if requester != nil && requester.ArchivedAt == nil && requester.DirectorAccessRevokedAt == nil {
		result := " Fleet has no final review reply to store."
		key := ""
		if artifactID != nil {
			result = fmt.Sprintf(" Review result stored as %s. Read it with artifact_get.", *artifactID)
			var err error
			key, err = reviewResultWakeKey(q, s, e, *artifactID, result)
			if err != nil {
				return err
			}
		}
		if err := wakeRequesterWithKey(q, s, e, status, result, key); err != nil {
			return err
		}
		var err error
		if artifactID == nil {
			err = reviewResultProblems(q, e, s, true, missingReason)
		} else {
			err = problemsClose(q, []string{reviewResultCause(e.ID), reviewRequesterCause(e.ID)})
		}
		if err != nil {
			return err
		}
	} else if artifactID == nil {
		p, err := q.db().ProblemOpenGet(q.ctx(), reviewResultCause(e.ID))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !pendingReviewProblem(p) {
			if err := raiseMissingReviewReport(q, s, e, "", missingReason); err != nil {
				return err
			}
		}
	}
	if artifactID != nil {
		if err := refreshReviewConvergenceReportLinks(q, s, e, *artifactID); err != nil {
			return err
		}
	}
	return q.db().ReviewResultDelivered(q.ctx(), e.ID)
}

// An earlier notice may have reported the missing reply. A later repair must
// not replay that request identity with different content.
func reviewResultWakeKey(q *Request, s *agentSession, e *agentExecution, id, result string) (string, error) {
	key, _ := requesterWake(e)
	sent, err := messagesBySession(q, s.CreatedBySessionID, &key)
	if err != nil {
		return "", err
	}
	queued, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &s.CreatedBySessionID, RequestID: &key})
	if err != nil {
		return "", err
	}
	if (len(sent) > 0 && !strings.Contains(sent[0].Text, result)) ||
		(len(queued) > 0 && !strings.Contains(queued[0].Text, result)) {
		return "review-recovered:" + id, nil
	}
	return "", nil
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

func reconcilePendingReviewReport(q *Request, candidate db.PendingReviewReportsRow) error {
	locks, err := hostReceiptEntityLocks(q, candidate.ExecutionID)
	if err != nil {
		return err
	}
	if err := kitLock(q, locks...); err != nil {
		return err
	}
	ctx, d := q.ctx(), q.db()
	row, err := d.ArtReviewReportLock(ctx, candidate.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := d.PendingReviewReports(ctx, &row.ID)
	if err != nil || len(current) == 0 || current[0].LeaseProtected {
		return err
	}
	copies, err := d.ArtCopiesInProgress(ctx, row.ID)
	if err != nil {
		return err
	}
	for _, copy := range copies {
		state, err := d.ArtCopyStateForUpdate(ctx, db.ArtCopyStateForUpdateParams{ArtifactID: row.ID, StoreID: copy.StoreID})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != "pending" && state != "copying") {
			continue
		}
		if err != nil {
			return err
		}
		store, err := storeGet(withTx(q), q.app, copy.StoreID)
		if err != nil {
			return err
		}
		active, err := d.ArtVerifyQueued(ctx, db.ArtVerifyQueuedParams{HostID: &store.HostID, StoreID: copy.StoreID, ArtifactID: row.ID})
		if err != nil || active {
			return err
		}
	}
	return repairReviewReport(q, row, candidate.ExecutionID)
}

func repairReviewReport(q *Request, row db.Artifact, executionID string) error {
	ctx, d := q.ctx(), q.db()
	e, err := getExecution(q, executionID)
	if err != nil {
		return err
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	work, err := d.ReviewResultGet(ctx, e.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	status := firstString(work.Status, map[string]string{"succeeded": "completed", "failed": "failed", "cancelled": "stopped"}[e.State])
	final, err := d.ReviewFinalReply(ctx, db.ReviewFinalReplyParams{ExecutionID: &e.ID, Completed: status == "completed"})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	data := []byte(final)
	originalStored := int64(len(data)) == row.Size && final != "" && sha256hex(data) == row.ContentHash
	if originalStored {
		if err := restoreReviewReport(q, row, data); err != nil {
			return err
		}
	} else {
		originalStored, err = recoverReviewUpload(q, row)
		if err != nil {
			return err
		}
	}
	id := row.ID
	if !originalStored {
		why := "The retained final reply differs from the reserved report"
		if final == "" {
			why = "The review ended without retained bytes for this report"
		}
		if err := d.ArtFailUnstored(ctx, db.ArtFailUnstoredParams{ID: row.ID, Why: &why}); err != nil {
			return err
		}
		copies, err := d.ArtCopiesInProgress(ctx, row.ID)
		if err != nil {
			return err
		}
		for _, copy := range copies {
			// Keep the staged bytes. This reservation can no longer be used
			// as the review result, even when they turn up later.
			if err := artifactCopyTransition(ctx, d, row.ID, copy.StoreID, artifactCopyEvent{
				To: "failed", Why: &why, RetryWindowMs: retryWindowMS,
			}); err != nil {
				return err
			}
		}
		if work.ArtifactStored {
			return nil
		}
		if final == "" {
			id, err = d.StoredReviewReport(ctx, db.StoredReviewReportParams{ExecutionID: &e.ID, ProjectID: row.ProjectID})
			if errors.Is(err, pgx.ErrNoRows) {
				return missingPendingReviewReport(q, &s, &e, row.ID, status)
			}
			if err != nil {
				return err
			}
		}
	}

	if work.ArtifactStored {
		return nil
	}
	if !originalStored && final != "" {
		task, err := reviewResultTask(q, &s, deref(row.ProjectID), row.TaskID)
		if err != nil {
			return err
		}
		reserved := deref(work.ArtifactID)
		if reserved != "" && reserved != row.ID {
			if _, err := d.ArtByID(ctx, reserved); err == nil {
				reserved = ""
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if reserved == row.ID || reserved == "" {
			reserved = newID()
		}
		id, _, err = saveTaskObjectWith(withTx(q), q.app, row.ProjectID, task, row.Scope, e.ID, "review-reply.md",
			data, "text/markdown; charset=utf-8", reserved, writeReviewObject)
		if err != nil {
			return err
		}
	}
	if err := queueReviewResult(q, e.ID, status); err != nil {
		return err
	}
	if err := d.ReviewResultSetArtifact(ctx, db.ReviewResultSetArtifactParams{ExecutionID: e.ID, ArtifactID: &id}); err != nil {
		return err
	}
	if final != "" {
		head, verdict, summary := reviewVerdictDetail(final)
		if head == "" && verdict != reviewPass {
			head = s.ReviewHead
		}
		if err := d.ReviewResultSetVerdict(ctx, db.ReviewResultSetVerdictParams{
			ExecutionID: e.ID, ReviewHead: head, Verdict: verdict, VerdictSummary: summary,
		}); err != nil {
			return err
		}
	}
	if work.DeliveredAt != nil {
		if _, err := d.ReviewResultReopen(ctx, db.ReviewResultReopenParams{ExecutionID: e.ID, Status: status}); err != nil {
			return err
		}
		if err := kitSchedule(q, reviewResultQueue, e.ID, time.Now()); err != nil {
			return err
		}
		return kitNotify(q, reviewResultQueue)
	}
	return nil
}

// An ended reviewer can still have left a complete upload. Verify its bytes
// before falling back to the transcript, and leave staging intact.
func recoverReviewUpload(q *Request, row db.Artifact) (bool, error) {
	ctx, a, d := withTx(q), q.app, q.db()
	states, err := d.ArtCopyStates(ctx, row.ID)
	if err != nil {
		return false, err
	}
	x := artifactOf(row)
	for _, state := range states {
		if state.State == "verified" {
			return true, d.ArtStoredNow(ctx, row.ID)
		}
		if state.State != "pending" && state.State != "copying" {
			continue
		}
		s, err := storeGet(ctx, a, state.StoreID)
		if err != nil {
			return false, err
		}
		c, err := copyOf(ctx, a, row.ID, state.StoreID)
		if err != nil || c == nil {
			return false, err
		}
		final := keyOf(&x)
		for _, key := range []string{final, deref(c.StagingKey)} {
			if key == "" {
				continue
			}
			matches, err := reviewObjectMatches(ctx, s, key, &x)
			if err != nil {
				return false, err
			}
			if !matches {
				continue
			}
			if key != final {
				t, err := tunnel(s)
				if err != nil {
					return false, err
				}
				if err := promote(ctx, a, t, s, key, final, x.Size); err != nil {
					return false, err
				}
				matches, err := reviewObjectMatches(ctx, s, final, &x)
				if err != nil {
					return false, err
				}
				if !matches {
					continue
				}
			}
			return settleReservation(ctx, a, &x, s, c)
		}
	}
	return false, nil
}

func reviewObjectMatches(ctx context.Context, store *StoreRow, key string, artifact *Artifact) (bool, error) {
	body, err := openArtifactBody(ctx, store, key, artifact.Size, nil, coordinatorLoopback(store))
	if s3Status(err, 404) || errors.Is(err, errArtifactReadSize) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return matchingReviewDigest(body, artifact.ContentHash)
}

func matchingReviewDigest(body io.ReadCloser, digest string) (bool, error) {
	actual, err := readReviewDigest(body)
	return err == nil && actual == digest, err
}

func readReviewDigest(body io.ReadCloser) (string, error) {
	defer body.Close()
	hash := sha256.New()
	_, err := io.Copy(hash, body)
	return hex.EncodeToString(hash.Sum(nil)), err
}

// Keep an independently verified copy of the misplaced bytes before repairing
// the content key. The caller holds that key's object lock.
func repairCorruptReviewObject(ctx context.Context, a *App, store *StoreRow, artifact *Artifact, data []byte) error {
	key := keyOf(artifact)
	size, err := objectSizeProbe(ctx, a, store, key)
	if err != nil {
		return err
	}
	if size < 0 {
		return fail(409, "The review object disappeared before repair")
	}
	body, err := openArtifactBody(ctx, store, key, size, nil, coordinatorLoopback(store))
	if err != nil {
		return err
	}
	digest, err := readReviewDigest(body)
	if err != nil {
		return err
	}
	misplaced := *artifact
	misplaced.Size, misplaced.ContentHash = size, digest
	backup := newStagingKey(artifact, store.ID)
	client, err := tunnel(store)
	if err != nil {
		return err
	}
	if err := promote(ctx, a, client, store, key, backup, size); err != nil {
		return err
	}
	match, err := reviewObjectMatches(ctx, store, backup, &misplaced)
	if err != nil {
		return err
	}
	if !match {
		return fail(409, "Could not preserve the misplaced review bytes")
	}
	return client.Put(store.Bucket, key, data, artifact.MediaType)
}

func writeReviewObject(ctx context.Context, a *App, projectID *string, scope string, data []byte, media string) (*StoreRow, string, error) {
	target, err := selectStore(ctx, a, artifactLocations(a, projectID), "")
	if err != nil {
		return nil, "", err
	}
	if target == nil {
		return nil, "", failCode(409, "No reachable store in the project locations", "no_store")
	}
	artifact := Artifact{ID: newID(), ProjectID: projectID, Scope: scope, Size: int64(len(data)), ContentHash: sha256hex(data), MediaType: media}
	key := keyOf(&artifact)
	tx, ok := ctx.Value(txKey{}).(pgx.Tx)
	if !ok {
		return nil, "", errors.New("review object write requires a transaction")
	}
	if err := objectLock(ctx, tx, target.ID, key); err != nil {
		return nil, "", err
	}
	size, err := objectSizeProbe(ctx, a, target, key)
	if err != nil {
		return nil, "", err
	}
	if size < 0 {
		client, err := tunnel(target)
		if err != nil {
			return nil, "", err
		}
		if err := client.Put(target.Bucket, key, data, media); err != nil {
			return nil, "", err
		}
	} else {
		matches, err := reviewObjectMatches(ctx, target, key, &artifact)
		if err != nil {
			return nil, "", err
		}
		if matches {
			return target, artifact.ContentHash, nil
		}
		if err := repairCorruptReviewObject(ctx, a, target, &artifact, data); err != nil {
			return nil, "", err
		}
	}
	matches, err := reviewObjectMatches(ctx, target, key, &artifact)
	if err != nil {
		return nil, "", err
	}
	if !matches {
		return nil, "", fail(409, "Recovered review object does not match its reserved digest")
	}
	storeObjectObserved(ctx, a, target)
	return target, artifact.ContentHash, nil
}

func restoreReviewReport(q *Request, row db.Artifact, data []byte) error {
	ctx, d := q.ctx(), q.db()
	target, _, err := writeReviewObject(withTx(q), q.app, row.ProjectID, row.Scope, data, row.MediaType)
	if err != nil {
		return err
	}
	state, err := d.ArtCopyStateForUpdate(ctx, db.ArtCopyStateForUpdateParams{ArtifactID: row.ID, StoreID: target.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := artifactCopyInsertVerified(ctx, d, row.ID, target.ID, row.ProjectID); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if state == "failed" || state == "deleted" {
			if err := artifactCopyStart(ctx, d, db.DispCopyStartParams{ArtifactID: row.ID, StoreID: target.ID, ProjectID: row.ProjectID}); err != nil {
				return err
			}
		}
		if err := artifactCopyTransition(ctx, d, row.ID, target.ID, artifactCopyEvent{To: "verified"}); err != nil {
			return err
		}
	}
	return d.ArtStoredNow(ctx, row.ID)
}

func missingPendingReviewReport(q *Request, s *agentSession, e *agentExecution, artifact, status string) error {
	if err := queueReviewResult(q, e.ID, status); err != nil {
		return err
	}
	if err := problemClose(q, reviewRequesterCause(e.ID)); err != nil {
		return err
	}
	reason := firstString(confirmedReviewStopReason(e), "the review ended without a final reply")
	return raiseMissingReviewReport(q, s, e, artifact, reason)
}

func raiseMissingReviewReport(q *Request, s *agentSession, e *agentExecution, artifact, reason string) error {
	task, err := reviewResultTask(q, s, s.ProjectID, strPtr(e.TaskID))
	if err != nil {
		return err
	}
	return problemRaise(q, reviewResultQueue, Problem{Cause: reviewResultCause(e.ID), ProjectID: s.ProjectID, RefreshText: true,
		Text: "Detached Review has no stored result because " + reason + ".",
		Data: map[string]string{
			"executionId": e.ID, "sessionId": s.ID, "taskId": deref(task), "artifactId": artifact,
			"requesterSessionId": s.CreatedBySessionID, "requesterExecutionId": s.CreatedByExecutionID,
		},
	})
}

func pendingReviewProblem(p db.Problem) bool {
	data, _ := openObject(p.Data)
	return p.Source == reviewResultQueue && strings.HasPrefix(p.Cause, "review-result-missing:") &&
		rawText(data["artifactId"]) != ""
}

func reviewRequestEligibility(q *Request, p db.Problem) (*contract.ProblemRecoveryEligibility, error) {
	_, err := reviewRequesterForRetry(q, p)
	action := contract.ProblemRecoveryAction{Action: requestReviewAgain, Status: "eligible"}
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code < 500 {
		action.Status, action.Reason = "blocked", &refusal.Msg
	} else if err != nil {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: []contract.ProblemRecoveryAction{action}}, nil
}

func reviewRequesterForRetry(q *Request, p db.Problem) (agentSession, error) {
	var none agentSession
	if !pendingReviewProblem(p) || p.State != "open" {
		return none, fail(409, "The missing review report Problem is no longer open")
	}
	bot, _ := problemCaller(q)
	if assignedRecoveryBot(q, p, bot) {
		if err := checkRecoveryDuty(q, p, bot); err != nil {
			return none, err
		}
	} else if bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		return none, fail(403, "Only assigned duty or a project operator can request this review again")
	}
	data, _ := openObject(p.Data)
	review, err := sessionMaybe(q, rawText(data["sessionId"]))
	if err != nil {
		return none, err
	}
	if review == nil || review.ProjectID != deref(p.ProjectID) || !detachedReview(review) {
		return none, fail(409, "The original review has no current requester")
	}
	requester, err := sessionMaybe(q, review.CreatedBySessionID)
	if err != nil {
		return none, err
	}
	if requester == nil || requester.ProjectID != review.ProjectID || requester.ArchivedAt != nil ||
		requester.PendingTransition != nil ||
		requester.DirectorAccessRevokedAt != nil || !mayAccessProjectID(q.peopleSnapshot().person(requester.DirectedBy), requester.ProjectID) {
		return none, fail(409, "The original requester cannot continue in this project")
	}
	if err := checkNewTurnAccess(q, *requester); err != nil {
		return none, err
	}
	if terminal, err := boardSessionParentTerminal(q, requester.ID); err != nil {
		return none, err
	} else if terminal {
		return none, fail(409, "The requester's board work has ended")
	}
	row, err := q.db().ArtByID(q.ctx(), rawText(data["artifactId"]))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.State != "failed") {
		return none, fail(409, "The original reservation no longer needs a retry")
	}
	if err != nil {
		return none, err
	}
	work, err := q.db().ReviewResultGet(q.ctx(), deref(row.ExecutionID))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if work.ArtifactStored || (work.ExecutionID != "" && work.DeliveredAt == nil) {
		return none, fail(409, "A review result is available or its delivery is in progress")
	}
	if _, err := q.db().StoredReviewReport(q.ctx(), db.StoredReviewReportParams{ExecutionID: row.ExecutionID, ProjectID: row.ProjectID}); err == nil {
		return none, fail(409, "A review result is already stored")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if taskID := firstString(requester.DeliveryID, requester.TaskID, rawText(data["taskId"])); taskID != "" {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return none, err
		}
		switch task.State {
		case db.TaskStatePaused, db.TaskStateCompleted, db.TaskStateFailed, db.TaskStateCancelled:
			return none, fail(409, "The requesting task cannot continue")
		}
		dependency, err := q.db().TaskHasOpenDependency(q.ctx(), task.ID)
		if err != nil {
			return none, err
		}
		decision, err := q.db().TaskHasOpenBlockingQuestion(q.ctx(), &task.ID)
		if err != nil {
			return none, err
		}
		if task.HeldBy != nil || dependency || decision {
			return none, fail(409, "The requesting task has a Hold, dependency or open decision")
		}
	}
	return *requester, nil
}

func requestReviewAgainOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	if !pendingReviewProblem(p) {
		return out, fail(409, "This Problem has no review request to retry")
	}
	data, _ := openObject(p.Data)
	locks, err := hostReceiptEntityLocks(q, rawText(data["executionId"]))
	if err != nil {
		return out, err
	}
	if err := kitLock(q, locks...); err != nil {
		return out, err
	}
	if task := rawText(data["taskId"]); task != "" {
		if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
			return out, err
		}
	}
	p, err = problemFindLocked(q, p.ID)
	if err != nil {
		return out, err
	}
	requester, err := reviewRequesterForRetry(q, p)
	if err != nil {
		return out, err
	}
	sent, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &requester.ID, RequestId: ptr("review-retry:" + p.ID),
		Text: ptr("Fleet: " + problemCode(p.Seq) + " could not recover the report. Check current delivery and request review again through ordinary review admission if this review is still needed.")}, "wake")
	if err != nil {
		return out, err
	}
	if sent.execution != nil {
		out.ExecutionId = &sent.execution.ID
	}
	if err := audit(q, "problem:"+p.ID, "recovery", nil, requestReviewAgain, auditExtra{ProjectID: p.ProjectID, Reason: reason}); err != nil {
		return out, err
	}
	if err := problemClose(q, p.Cause); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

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
	if missing {
		p, err := q.db().ProblemOpenGet(q.ctx(), reviewResultCause(e.ID))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if pendingReviewProblem(p) {
			return nil
		}
	}
	task, err := reviewResultTask(q, s, s.ProjectID, strPtr(e.TaskID))
	if err != nil {
		return err
	}
	data := map[string]string{
		"executionId": e.ID, "sessionId": s.ID, "taskId": deref(task),
		"requesterSessionId": s.CreatedBySessionID, "requesterExecutionId": s.CreatedByExecutionID,
	}
	if missing {
		if err := problemRaise(q, reviewResultQueue, Problem{Cause: reviewResultCause(e.ID), ProjectID: s.ProjectID, RefreshText: true,
			Text: "Detached Review has no stored result because " + reason + ".", Data: data}); err != nil {
			return err
		}
	}
	return problemRaise(q, reviewResultQueue, Problem{Cause: reviewRequesterCause(e.ID), ProjectID: s.ProjectID, RefreshText: true,
		Text: "Requester did not receive the detached Review result because " + reason + ".", Data: data})
}
