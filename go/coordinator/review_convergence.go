package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	reviewConvergenceCancel = "Cancel"
	// The owner keeps the whole expected outcome and finishes the work outside Fleet; Fleet names that owner.
	reviewReplanFinishOutside      = "Keep the full outcome; finish outside Fleet"
	reviewConvergencePublishPrefix = "Publish last passed head "
	reviewConvergenceClosePrefix   = "review-convergence:close:"
)

type reviewConvergenceData struct {
	TaskCode             string     `json:"taskCode,omitempty"`
	Title                string     `json:"title,omitempty"`
	FailCount            int        `json:"failCount"`
	FirstReviewedHead    string     `json:"firstReviewedHead,omitempty"`
	LatestReviewedHead   string     `json:"latestReviewedHead,omitempty"`
	ChangeGrowth         string     `json:"changeGrowth"`
	PRProvider           string     `json:"prProvider,omitempty"`
	PRHost               string     `json:"prHost,omitempty"`
	PRRepo               string     `json:"prRepo,omitempty"`
	PRNumber             int64      `json:"prNumber,omitempty"`
	PRBranch             string     `json:"prBranch,omitempty"`
	PRBaseBranch         string     `json:"prBaseBranch,omitempty"`
	PRHead               string     `json:"prHead,omitempty"`
	PRURL                string     `json:"prUrl,omitempty"`
	LastPassedHead       string     `json:"lastPassedHead,omitempty"`
	LastPassedArtifactID string     `json:"lastPassedArtifactId,omitempty"`
	WriterSessionID      string     `json:"writerSessionId,omitempty"`
	AuthorizedActorEmail string     `json:"authorizedOwnerEmail,omitempty"`
	Recommendation       string     `json:"recommendation"`
	AppliedAction        string     `json:"appliedAction,omitempty"`
	AppliedAt            *time.Time `json:"appliedAt,omitempty"`
	RestartSessionID     string     `json:"restartSessionId,omitempty"`
	ClosePending         bool       `json:"closePending,omitempty"`
	CloseRequestID       string     `json:"closeRequestId,omitempty"`
	ClosedAt             string     `json:"closedAt,omitempty"`
	ReplanProblemID      string     `json:"replanProblemId,omitempty"`
	CloseError           string     `json:"closeError,omitempty"`
	// A retirement that was never admitted: no command exists and the task wake retries it.
	CloseAdmissionError    string `json:"closeAdmissionError,omitempty"`
	CloseAdmissionAttempts int    `json:"closeAdmissionAttempts,omitempty"`
	// Unix ms before which a review replan does not admit the retirement again.
	CloseRetryAt int64 `json:"closeRetryAt,omitempty"`
	// Pre-forge refusals of this replan's retirement; the retry delay grows with them.
	CloseRefusals int `json:"closeRefusals,omitempty"`
	// PRRetained: a Narrow replan left this open pull request open (it never
	// closes an unmerged change); the branch's writer conversation continues it.
	PRRetained bool `json:"prRetained,omitempty"`
}

type reviewConvergenceRefusal struct {
	TaskID               string
	ProjectID            string
	WriterExecutionID    string
	WriterSessionID      string
	RequestedHead        string
	RoundCount           int
	FailCount            int
	FirstReviewedHead    string
	LatestReviewedHead   string
	LastPassedHead       string
	LastPassedArtifactID string
	PRProvider           string
	PRHost               string
	PRRepo               string
	PRNumber             int64
	PRBranch             string
	PRBaseBranch         string
	PRHead               string
	PRURL                string
	PersonDecision       bool // a person asked for the replan: a takeover outside Fleet does not hold it
	DecidedBy            string
}

type reviewConvergenceAudit struct {
	FailCount          int                       `json:"failCount"`
	RequestedHead      string                    `json:"requestedHead,omitempty"`
	WriterExecutionID  string                    `json:"writerExecutionId,omitempty"`
	WriterSessionID    string                    `json:"writerSessionId,omitempty"`
	FirstReviewedHead  string                    `json:"firstReviewedHead,omitempty"`
	LatestReviewedHead string                    `json:"latestReviewedHead,omitempty"`
	LastPassedHead     string                    `json:"lastPassedHead,omitempty"`
	Action             string                    `json:"action,omitempty"`
	Replan             *reviewConvergenceRefusal `json:"replan,omitempty"`
}

func reviewConvergenceOptions(rc reviewConvergenceData) []string {
	opts := []string{reviewReplanNarrow, reviewReplanFinishOutside}
	if publish := reviewConvergencePublishChoice(rc); publish != "" {
		opts = append(opts, publish)
	}
	opts = append(opts, reviewConvergenceCancel)
	return opts
}

func reviewConvergencePublishChoice(rc reviewConvergenceData) string {
	if rc.LastPassedHead == "" || rc.LastPassedArtifactID == "" {
		return ""
	}
	return strings.TrimSpace(reviewConvergencePublishPrefix)
}

// reviewReplanEvidence: the review series since the last used Pass or applied replan and the change it is about, for a
// replan that somebody asks for. All retained evidence reads are scoped to this task.
func reviewReplanEvidence(q *Request, taskID, projectID string) (*reviewConvergenceRefusal, error) {
	rounds, err := q.db().TaskReviewRounds(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	passReceipts, err := q.db().TaskLastUsedPassReceipts(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	var since time.Time
	for _, pr := range passReceipts {
		at := pr.AuditAt
		if obs, err := time.Parse(time.RFC3339Nano, pr.ObservedAt); err == nil && obs.Before(at) {
			at = obs
		}
		if at.After(since) {
			since = at
		}
	}
	published, err := q.db().TaskReviewPublishedChanges(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	pr, _, err := liveReviewConvergencePR(q, taskID, projectID)
	if err != nil {
		return nil, err
	}
	replacementAt, previousHeads, err := reviewChangeWatermark(q, projectID, published, pr.HeadSha)
	if err != nil {
		return nil, err
	}
	problem, err := q.db().TaskReviewReplanProblem(q.ctx(), taskID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var replanning reviewReplan
	_ = json.Unmarshal(problem.Data, &replanning)
	if replanning.AppliedAt != nil && replanning.AppliedAt.After(since) {
		since = *replanning.AppliedAt
	}
	ref := &reviewConvergenceRefusal{TaskID: taskID, ProjectID: projectID, RequestedHead: pr.HeadSha,
		PRProvider: pr.Provider, PRHost: pr.Host, PRRepo: pr.Repo, PRNumber: pr.Number, PRBranch: pr.Branch,
		PRBaseBranch: pr.BaseBranch, PRHead: pr.HeadSha, PRURL: pr.Url}
	for _, r := range rounds {
		verdict, parsedHead, reviewHead := r.Verdict, r.ParsedHead, r.ReviewHead
		if verdict == "" {
			final, err := reviewRoundText(q, r, false)
			if err != nil {
				return nil, err
			}
			var head string
			if head, verdict, _ = reviewVerdictDetail(final); verdict == "" {
				continue
			}
			parsedHead, reviewHead = firstString(parsedHead, head), firstString(reviewHead, head)
		}
		retiredRound := r.RequestedAt.Before(replacementAt) || previousHeads[reviewHead]
		if verdict == reviewPass && !retiredRound && forgeSHAPattern.MatchString(parsedHead) && r.ArtifactID != "" && r.ArtifactStored {
			eligible := reviewConvergencePassEligible(q, pr, r.ExecutionID, parsedHead)
			// A recovery Pass can move the PR only under the lease it reviewed.
			if eligible && parsedHead != pr.HeadSha {
				var binding *reviewRecoveryBinding
				eligible = json.Unmarshal([]byte(r.ReviewRecovery), &binding) == nil &&
					(binding == nil || binding.Lease == pr.HeadSha && binding.Branch == pr.Branch && binding.Number == pr.Number)
			}
			if eligible {
				ref.LastPassedHead, ref.LastPassedArtifactID = parsedHead, r.ArtifactID
			} else if ref.LastPassedArtifactID == "" {
				ref.LastPassedHead = parsedHead
			}
		}
		if !r.FinishedAt.After(since) || replanning.AppliedAt != nil && r.RequestedAt.Before(*replanning.AppliedAt) {
			continue
		}
		ref.RoundCount++
		if forgeSHAPattern.MatchString(reviewHead) {
			ref.FirstReviewedHead, ref.LatestReviewedHead = firstString(ref.FirstReviewedHead, reviewHead), reviewHead
		}
		if verdict == reviewFail {
			ref.FailCount++
		}
	}
	return ref, nil
}

// reviewAllowed: a failed review never stops the next one. Only a task that waits for its replan, or for
// the decision a replan asked for, has no writer whose head a review could help.
func reviewAllowed(q *Request, taskID string) error {
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) || taskID == "" {
		return nil
	}
	if err != nil || deref(t.WaitReason) == awaitingReviewReplan {
		if err == nil {
			err = errTaskWaitingReviewReplan
		}
		return err
	}
	question, err := q.db().TaskReviewConvergenceQuestion(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && question.State != db.QuestionStateOpen {
		return nil
	}
	if err == nil {
		err = errTaskWaitingReviewReplan
	}
	return err
}

// requestReviewReplan stops the writer and gives the task to the replan reducer (review_replan.go).
func requestReviewReplan(q *Request, t db.Task, reason string) error {
	ref, err := reviewReplanEvidence(q, t.ID, deref(t.ProjectID))
	if err != nil {
		return err
	}
	active, err := q.db().TaskActiveWriterExecution(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	ref.WriterExecutionID, ref.WriterSessionID = active.ID, deref(active.SessionID)
	ref.PersonDecision, ref.DecidedBy = decidesReplan(q)
	if err := stopReviewConvergenceWriter(q, active.ID); err != nil {
		return err
	}
	if _, err := taskTransition(q, t.ID, "blocked", awaitingReviewReplan); err != nil {
		return err
	}
	if err := audit(q, "task:"+t.ID, "review-not-converging", nil, reviewConvergenceAudit{
		FailCount: ref.FailCount, RequestedHead: ref.RequestedHead, WriterExecutionID: ref.WriterExecutionID, WriterSessionID: ref.WriterSessionID,
		FirstReviewedHead: ref.FirstReviewedHead, LatestReviewedHead: ref.LatestReviewedHead, LastPassedHead: ref.LastPassedHead,
		Action: "replan_pending", Replan: ref}, auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
		return err
	}
	return wakeTask(q, t.ID)
}

// Check the same checkout and independence proof the ordinary Pass gate uses.
func reviewConvergencePassEligible(q *Request, pr db.TaskLatestPublishedPRRow, reviewID, head string) bool {
	writer, err := executionMaybe(q, pr.SourceExecutionID)
	if err != nil || writer == nil {
		return false
	}
	review, err := executionMaybe(q, reviewID)
	if err != nil || review == nil {
		return false
	}
	passed, err := reviewedIndependently(q, agentSession{ID: writer.SessionID}, *review, head, pr.Branch)
	return passed && err == nil
}

type reviewChangeKey struct {
	Provider, Host, Repo string
	Number               int64
}

func reviewChangeKeyOf(c db.TaskReviewPublishedChangesRow) reviewChangeKey {
	return reviewChangeKey{c.Provider, strings.ToLower(c.Host), strings.ToLower(c.Repo), c.Number}
}

// A different PR only resets the series when all its predecessors have
// confirmed retirement. Keep round accounting across still-open requests.
func reviewChangeWatermark(q *Request, project string, changes []db.TaskReviewPublishedChangesRow, currentHead string) (time.Time, map[string]bool, error) {
	if len(changes) < 2 {
		return time.Time{}, nil, nil
	}
	current := reviewChangeKeyOf(changes[len(changes)-1])
	previous := make(map[string]bool)
	active := map[string]bool{currentHead: true}
	retired := make(map[reviewChangeKey]bool)
	var currentSince time.Time
	allRetired := true
	for i := len(changes) - 1; i >= 0; i-- {
		change := changes[i]
		key := reviewChangeKeyOf(change)
		if key == current {
			active[change.HeadSha] = true
			currentSince = change.PublishedAt
			continue
		}
		closed, checked := retired[key]
		if !checked {
			pr := db.TaskLatestPublishedPRRow{
				Provider: change.Provider, Host: change.Host, Repo: change.Repo,
				Number: change.Number, Branch: change.Branch, HeadSha: change.HeadSha, State: change.State, PublishedAt: change.PublishedAt,
			}
			var err error
			observed, isClosed, err := observedReviewConvergencePR(q, project, pr)
			if err != nil {
				return time.Time{}, nil, err
			}
			closed = isClosed
			if observed.HeadSha != "" {
				if closed {
					previous[observed.HeadSha] = true
				} else {
					active[observed.HeadSha] = true
				}
			}
			retired[key] = closed
		}
		allRetired = allRetired && closed
		if change.HeadSha != "" {
			if closed {
				previous[change.HeadSha] = true
			} else {
				active[change.HeadSha] = true
			}
		}
	}
	for head := range active {
		delete(previous, head)
	}
	if !allRetired || len(retired) == 0 {
		currentSince = time.Time{}
	}
	return currentSince, previous, nil
}

func reviewRoundText(q *Request, row db.TaskReviewRoundsRow, useArtifact bool) (string, error) {
	final, err := q.db().ReviewFinalReply(q.ctx(), db.ReviewFinalReplyParams{
		ExecutionID: &row.ExecutionID, Completed: row.Completed,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var structured struct{ Report string }
	if strings.HasPrefix(strings.TrimSpace(final), "{") && json.Unmarshal([]byte(final), &structured) == nil && structured.Report != "" {
		return structured.Report, nil
	}
	if final == "" && useArtifact && row.ArtifactStored {
		if raw, err := artifactBytes(withTx(q), q.app, row.ArtifactID, 1<<20); err == nil {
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

func stopReviewConvergenceWriter(q *Request, execID string) error {
	if execID == "" {
		return nil
	}
	if err := q.db().DispExecLock(q.ctx(), execID); err != nil {
		return err
	}
	e, err := executionMaybe(q, execID)
	if err != nil || e == nil || e.terminal() || isTrue(e.StopRequested) {
		return err
	}
	_, err = requestExecutionStopWithPolicy(q, execID, false, "review-not-converging")
	return err
}

// answerReviewConvergence applies a decision after answerQuestion checks the actor’s authority.
func answerReviewConvergence(q *Request, row db.Question, data questionData, answer, by string) (json.RawMessage, error) {
	rc := data.ReviewConvergence
	if err := kitLock(q, DISPATCH); err != nil {
		return nil, err
	}
	tid := deref(row.TaskID)
	publishOpt := reviewConvergencePublishChoice(*rc)
	var continueSid string
	if publishOpt != "" && answer == publishOpt {
		continueSid = rc.WriterSessionID
		if continueSid == "" {
			if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &tid}); err == nil {
				continueSid = deref(latest.SessionID)
			}
		}
		if continueSid != "" {
			// Match message admission lock order: session lock before task lock.
			if err := kitLock(q, "session:"+continueSid); err != nil {
				return nil, err
			}
		}
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), tid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound
		}
		return nil, err
	}
	if row.State == db.QuestionStateAnswered && deref(row.Answer) == answer {
		return questionRecord(q, row.ID)
	}
	if row.State != db.QuestionStateOpen {
		return nil, fail(409, "This review convergence decision has already been answered or is no longer available")
	}
	allowed := reviewConvergenceOptions(*rc)
	if answer == strings.TrimSpace(reviewConvergencePublishPrefix) &&
		rc.LastPassedHead != "" && rc.LastPassedArtifactID == "" {
		return nil, fail(409, "The retained Pass has no verified publishing lease. Choose Narrow or Cancel.")
	}
	if !slices.Contains(allowed, answer) {
		return nil, fail(400, "Choose one of the listed review convergence options")
	}
	// A card opened before finish-outside existed keeps the choices it recorded.
	if answer == reviewReplanFinishOutside && !slices.Contains(tgChoices(row.Options), answer) {
		return nil, fail(400, "Choose one of the listed review convergence options")
	}
	t, err := taskLoad(q, tid)
	if err != nil {
		return nil, err
	}
	if !openTask[string(t.State)] {
		return nil, fail(409, "The task is no longer open for this review convergence decision")
	}

	return answerReviewReplan(q, t, row, data, answer, by, continueSid)
}

// questionPublicationRead holds only the stored publication. Provider observations
// and every eligibility check run again at their original call sites.
type questionPublicationRead struct {
	tx         pgx.Tx
	person     *Person
	agent      string
	caller     *appCaller
	hubFleet   *hubFleetCall
	taskID     string
	visibility db.TxVisibilityRow
	row        db.TaskLatestPublishedPRRow
	err        error
	loaded     bool
	stallProbe *stallPublicationProbe
}

func withQuestionPublicationRead(q *Request) *Request {
	if _, ok := txLockStates.Load(q.tx); !ok || txWrites(q.tx) {
		return q
	}
	sub := *q
	sub.questionPublication = &questionPublicationRead{tx: q.tx, person: q.person, agent: q.agent, caller: q.caller, hubFleet: q.hubFleet}
	return &sub
}

func (read *questionPublicationRead) matches(q *Request) bool {
	return read != nil && read.tx == q.tx && !txWrites(q.tx) &&
		read.person == q.person && read.agent == q.agent && read.caller == q.caller && read.hubFleet == q.hubFleet
}

func taskLatestPublishedPRForEligibility(q *Request, taskID string) (db.TaskLatestPublishedPRRow, error) {
	defer q.questionListTiming.start(questionListPublicationObservation)()
	queries, ctx := q.db(), q.ctx()
	read := q.questionPublication
	if !read.matches(q) {
		return queries.TaskLatestPublishedPR(ctx, taskID)
	}
	// An eligibility check can temporarily change the transaction's view.
	visibility, scopeErr := queries.TxVisibility(ctx)
	if scopeErr == nil && read.loaded && read.taskID == taskID && read.visibility == visibility {
		return read.row, read.err
	}
	row, err := queries.TaskLatestPublishedPR(ctx, taskID)
	if scopeErr == nil && (err == nil || errors.Is(err, pgx.ErrNoRows)) {
		read.taskID, read.visibility, read.row, read.err, read.loaded = taskID, visibility, row, err, true
	}
	return row, err
}

func liveReviewConvergencePR(q *Request, taskID, projectID string) (db.TaskLatestPublishedPRRow, bool, error) {
	pr, err := taskLatestPublishedPRForEligibility(q, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	if err != nil {
		return db.TaskLatestPublishedPRRow{}, false, err
	}
	if pr.Number <= 0 {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	pr, closed, err := observedReviewConvergencePR(q, projectID, pr)
	return pr, !closed, err
}

func observedReviewConvergencePR(q *Request, projectID string, pr db.TaskLatestPublishedPRRow) (db.TaskLatestPublishedPRRow, bool, error) {
	defer q.questionListTiming.start(questionListPublicationObservation)()
	observed, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
		ProjectID: projectID, Provider: pr.Provider, ForgeHost: pr.Host, Repo: pr.Repo, Number: pr.Number, Branch: pr.Branch,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pr, false, err
	}
	pr.State = firstString(observed.State, pr.State)
	pr.HeadSha = firstString(observed.Head, pr.HeadSha)
	observedAt := observed.ObservedAt.Time
	if observedAt.IsZero() {
		observedAt = pr.PublishedAt
	}
	// Retained publishing and retirement receipts share an observation clock with live reads.
	pubMu.Lock()
	rec := pubRecords[publishingRecordKey(projectID, contract.PublishingRecord{
		Provider: contract.PublishingProvider(pr.Provider), Host: pr.Host, Repo: pr.Repo, Number: pr.Number,
	})]
	pubMu.Unlock()
	if deref(rec.Branch) == pr.Branch && rec.observedAt.After(observedAt) {
		pr.HeadSha = firstString(deref(rec.HeadSha), pr.HeadSha)
		pr.State = firstString(deref(rec.State), pr.State)
		observedAt = rec.observedAt
	}
	deliveryMu.Lock()
	for _, dr := range deliveryLast.repos {
		for _, it := range dr.items {
			if it.ProjectId != projectID || !strings.EqualFold(it.Repo, pr.Repo) || it.Number != pr.Number ||
				deref(it.Provider) != pr.Provider || !strings.EqualFold(deref(it.Host), pr.Host) || deref(it.Branch) != pr.Branch {
				continue
			}
			at := dr.ci.ReadAt
			if it.Stage != contract.DeliveryStageMerged {
				at = dr.ci.OpenListStartedAt
			}
			if at.After(observedAt) && deref(it.HeadSha) != "" {
				switch {
				case it.Stage == contract.DeliveryStageMerged:
					pr.HeadSha, pr.State, observedAt = *it.HeadSha, "MERGED", at
				case openRecoveryDeliveryStage(it.Stage):
					pr.HeadSha, pr.State, observedAt = *it.HeadSha, "OPEN", at
				}
			}
			break
		}
	}
	deliveryMu.Unlock()
	closed := strings.EqualFold(pr.State, "CLOSED") || strings.EqualFold(pr.State, "MERGED")
	return pr, closed, nil
}

func startFreshReviewConvergenceTurn(q *Request, t db.Task, questionID string, rc *reviewConvergenceData) error {
	pid := deref(t.ProjectID)
	if pid == "" {
		return fail(409, "The task has no project")
	}
	director, err := resolveClosedChangeDirector(q, t, pid)
	if err != nil {
		return err
	}
	base := firstString(rc.PRBaseBranch, "main")
	// The placement path supplies the current task brief once for this turn.
	var b strings.Builder
	if rc.PRRetained {
		old := firstString(rc.PRURL, fmt.Sprintf("%s#%d", rc.PRRepo, rc.PRNumber))
		fmt.Fprintf(&b, "\nReplan applied. The open pull request %s stays open; Fleet does not close it. "+
			"Your worktree starts from its branch origin/%s. Keep only the work within the revised task text and publish it; "+
			"commits that were never pushed to that branch are not in it. "+
			"State in the new pull request body that it supersedes %s, and once it exists comment the new pull request's URL on %s if the forge lets you comment. "+
			"The next review is a full search against the revised task text.",
			old, base, old, old)
	} else {
		fmt.Fprintf(&b, "\nReplan applied. Start fresh from %s on a new branch. The next review is a full search against the revised task text.", base)
	}
	text := b.String()
	reqID := "review-convergence:narrow-scope:" + questionID
	r := contract.SessionStartRequest{
		ProjectId: &pid,
		TaskId:    &t.ID,
		RequestId: &reqID,
		Text:      &text,
	}
	if profileForRole(projectSettingsOf(q, pid), "worker") {
		role := "worker"
		r.Role = &role
	} else {
		prevID := rc.WriterSessionID
		if prevID == "" {
			if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID}); err == nil {
				prevID = deref(latest.SessionID)
			}
		}
		if prevID == "" {
			return fail(409, "The project has no configured worker role and no previous session profile")
		}
		prev, err := sessionMaybe(q, prevID)
		if err != nil {
			return err
		}
		if prev == nil {
			return fail(409, "The previous task session is unavailable")
		}
		profile, _ := prev.profile()
		if profile.ID == "" {
			return fail(409, "The previous task session has no worker profile")
		}
		access := contract.SessionAccessWrite
		branch := true
		r.ProfileId, r.Access, r.Branch = &profile.ID, &access, &branch
	}
	person, body, agent := q.person, q.body, q.agent
	defer borrowsPerson(q)()
	q.person, q.body, q.agent = director, jsonBytes(r), ""
	defer func() { q.person, q.body, q.agent = person, body, agent }()
	out, err := sessionStart(q, &r)
	if err != nil {
		return err
	}
	if out.NextAction != nil {
		return fail(409, *out.NextAction)
	}
	if s, err := sessionLocked(q, out.SessionId); err != nil {
		return err
	} else {
		s.StartBaseBranch = base
		if rc.PRProvider != "" && rc.PRHost != "" && rc.PRRepo != "" {
			s.StartRepo = rc.PRProvider + ":" + rc.PRHost + "/" + rc.PRRepo
		} else if rc.PRRepo != "" {
			s.StartRepo = rc.PRRepo
		}
		if err := sessionPut(q, &s); err != nil {
			return err
		}
	}
	if err := fenceFreshWriterPublishing(q, pid, t.ID); err != nil {
		return err
	}
	rc.RestartSessionID = out.SessionId
	if deref(t.WaitReason) != "" {
		if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID}); err != nil {
			return err
		}
	}
	return nil
}

func continueReviewConvergenceWriter(q *Request, t db.Task, questionID, sid, input string) error {
	if sid == "" {
		if deref(t.WaitReason) != "" {
			if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID}); err != nil {
				return err
			}
		}
		wakeDispatchAfter(q)
		return nil
	}
	s, err := sessionLocked(q, sid)
	if err != nil {
		return err
	}
	if s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) || s.ArchivedAt != nil {
		return fail(409, "The task conversation can no longer continue")
	}
	reqID := "review-convergence:continue:" + questionID
	defer sendsPersonDecision(q)()
	run, err := submitTaskContinuation(q, &s, reqID, input, fleetFor(q, fleetReview))
	if err != nil {
		return err
	}
	if run == nil {
		// The previous writer turn is still stopping; queue the continuation message
		// durably on the session so it starts as soon as the stopping turn finishes.
		if _, err := agentSubmit(q, &contract.MessageSendRequest{
			SessionId: &s.ID, RequestId: &reqID, Text: &input,
		}, "wake", fleetFor(q, fleetReview)); err != nil {
			return err
		}
	}
	if deref(t.WaitReason) != "" {
		if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID}); err != nil {
			return err
		}
	}
	wakeDispatchAfter(q)
	return nil
}
