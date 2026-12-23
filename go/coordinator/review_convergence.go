package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const (
	// Owner decision 2026-12-15: two Fail rounds stop the review series (was three).
	reviewConvergenceFailLimit   = 2
	reviewConvergenceNarrowScope = "Narrow scope"
	reviewConvergenceMoreRounds  = "2 more rounds"
	// The option label of questions asked before the 2026-12-15 limit change; answering it grants the same rounds.
	reviewConvergenceLegacyMoreRounds = "3 more rounds"
	reviewConvergenceCancel           = "Cancel"
	// The owner keeps the whole expected outcome and finishes the work outside Fleet; Fleet names that owner.
	reviewReplanFinishOutside       = "Keep the full outcome; finish outside Fleet"
	reviewConvergencePublishPrefix  = "Publish last passed head "
	reviewConvergenceRefusalMessage = "review not converging"
	reviewConvergenceClosePrefix    = "review-convergence:close:"
)

type reviewConvergenceReportSlot struct {
	ExecutionID string `json:"executionId"`
	ArtifactID  string `json:"artifactId,omitempty"`
}

type reviewConvergenceData struct {
	TaskCode                string                        `json:"taskCode,omitempty"`
	Title                   string                        `json:"title,omitempty"`
	FailCount               int                           `json:"failCount"`
	FirstReviewedHead       string                        `json:"firstReviewedHead,omitempty"`
	LatestReviewedHead      string                        `json:"latestReviewedHead,omitempty"`
	ChangeGrowth            string                        `json:"changeGrowth"`
	PRProvider              string                        `json:"prProvider,omitempty"`
	PRHost                  string                        `json:"prHost,omitempty"`
	PRRepo                  string                        `json:"prRepo,omitempty"`
	PRNumber                int64                         `json:"prNumber,omitempty"`
	PRBranch                string                        `json:"prBranch,omitempty"`
	PRBaseBranch            string                        `json:"prBaseBranch,omitempty"`
	PRHead                  string                        `json:"prHead,omitempty"`
	PRURL                   string                        `json:"prUrl,omitempty"`
	LastFailRounds          []reviewConvergenceReportSlot `json:"lastFailRounds,omitempty"`
	LastReportArtifactIDs   []string                      `json:"lastReportArtifactIds,omitempty"`
	LastPassedHead          string                        `json:"lastPassedHead,omitempty"`
	LastPassedArtifactID    string                        `json:"lastPassedArtifactId,omitempty"`
	WriterSessionID         string                        `json:"writerSessionId,omitempty"`
	AuthorizedActorEmail    string                        `json:"authorizedOwnerEmail,omitempty"`
	Recommendation          string                        `json:"recommendation"`
	AppliedAction           string                        `json:"appliedAction,omitempty"`
	AppliedAt               *time.Time                    `json:"appliedAt,omitempty"`
	ExtraRoundsGranted      bool                          `json:"extraRoundsGranted,omitempty"`
	RecommendationApplied   bool                          `json:"recommendationApplied,omitempty"`
	RecommendationAppliedAt *time.Time                    `json:"recommendationAppliedAt,omitempty"`
	RestartSessionID        string                        `json:"restartSessionId,omitempty"`
	ClosePending            bool                          `json:"closePending,omitempty"`
	CloseRequestID          string                        `json:"closeRequestId,omitempty"`
	ClosedAt                string                        `json:"closedAt,omitempty"`
	ReplanProblemID         string                        `json:"replanProblemId,omitempty"`
	CloseError              string                        `json:"closeError,omitempty"`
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

type reviewConvergenceRound struct {
	ExecutionID    string
	ReviewHead     string
	VerdictSummary string
	ArtifactID     string
}

type reviewConvergenceRefusal struct {
	TaskID               string
	ProjectID            string
	Path                 string
	WriterExecutionID    string
	WriterSessionID      string
	RequestedHead        string
	RoundCount           int
	FailCount            int
	FirstReviewedHead    string
	LatestReviewedHead   string
	LastPassedHead       string
	LastPassedArtifactID string
	LastThree            []reviewConvergenceRound
	Reports              []reviewConvergenceRound
	Theme                string
	PRProvider           string
	PRHost               string
	PRRepo               string
	PRNumber             int64
	PRBranch             string
	PRBaseBranch         string
	PRHead               string
	PRURL                string
}

type reviewConvergenceAudit struct {
	Path               string                    `json:"path"`
	FailCount          int                       `json:"failCount"`
	RequestedHead      string                    `json:"requestedHead,omitempty"`
	WriterExecutionID  string                    `json:"writerExecutionId,omitempty"`
	WriterSessionID    string                    `json:"writerSessionId,omitempty"`
	FirstReviewedHead  string                    `json:"firstReviewedHead,omitempty"`
	LatestReviewedHead string                    `json:"latestReviewedHead,omitempty"`
	LastPassedHead     string                    `json:"lastPassedHead,omitempty"`
	QuestionID         string                    `json:"questionId,omitempty"`
	Action             string                    `json:"action,omitempty"`
	Replan             *reviewConvergenceRefusal `json:"replan,omitempty"`
}

func reviewConvergencePublishOption(head string) string {
	head = strings.TrimSpace(head)
	if len(head) > 7 {
		head = head[:7]
	}
	return reviewConvergencePublishPrefix + head
}

func reviewConvergenceOptions(rc reviewConvergenceData) []string {
	opts := []string{reviewConvergenceNarrowScope, reviewConvergenceMoreRounds}
	if rc.ReplanProblemID != "" {
		opts = []string{reviewReplanNarrow, reviewReplanFinishOutside}
	}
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
	if rc.ReplanProblemID != "" {
		return strings.TrimSpace(reviewConvergencePublishPrefix)
	}
	return reviewConvergencePublishOption(rc.LastPassedHead)
}

func reviewConvergenceWatermark(lastUsedPassAt *time.Time, existing *db.Question) (since, restartAt time.Time) {
	if lastUsedPassAt != nil {
		since = *lastUsedPassAt
	}
	if existing == nil || existing.State != db.QuestionStateAnswered {
		return since, restartAt
	}
	if existing.AnsweredAt != nil && existing.AnsweredAt.After(since) {
		since = *existing.AnsweredAt
	}
	var data questionData
	if len(existing.Data) > 0 && json.Unmarshal(existing.Data, &data) == nil && data.ReviewConvergence != nil {
		rc := data.ReviewConvergence
		if rc.RecommendationAppliedAt != nil {
			if rc.RecommendationAppliedAt.After(since) {
				since = *rc.RecommendationAppliedAt
			}
			restartAt = *rc.RecommendationAppliedAt
		} else if rc.AppliedAction == reviewConvergenceNarrowScope && existing.AnsweredAt != nil {
			restartAt = *existing.AnsweredAt
		}
	}
	return since, restartAt
}

// Check the task's current review series and any convergence wait before
// admitting a reviewer. All retained evidence reads are scoped to this task.
func reviewConvergenceCheck(q *Request, taskID, projectID, writerExecID, writerSessionID, requestedHead, path string) (*reviewConvergenceRefusal, error) {
	if taskID == "" {
		return nil, nil
	}
	task, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch deref(task.WaitReason) {
	case awaitingReviewReplan:
		raw, err := q.db().TaskReviewLatestRefusal(q.ctx(), taskID)
		if err != nil {
			return nil, err
		}
		var audit reviewConvergenceAudit
		if err := json.Unmarshal(raw, &audit); err != nil {
			return nil, err
		}
		if audit.Replan != nil {
			ref := *audit.Replan
			ref.Path, ref.RequestedHead = path, requestedHead
			return &ref, nil
		}
	case "question":
		row, err := q.db().TaskReviewConvergenceQuestion(q.ctx(), taskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && row.State == db.QuestionStateOpen {
			return &reviewConvergenceRefusal{
				TaskID: taskID, ProjectID: projectID, Path: path, RequestedHead: requestedHead,
				WriterExecutionID: writerExecID, WriterSessionID: writerSessionID,
			}, nil
		}
	}
	rounds, err := q.db().TaskReviewRounds(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	if len(rounds) < 2 {
		return nil, nil
	}
	passReceipts, err := q.db().TaskLastUsedPassReceipts(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	var lastUsedPassAt *time.Time
	for _, pr := range passReceipts {
		at := pr.AuditAt
		if pr.ObservedAt != "" {
			if obs, err := time.Parse(time.RFC3339Nano, pr.ObservedAt); err == nil && obs.Before(at) {
				at = obs
			}
		}
		if lastUsedPassAt == nil || at.After(*lastUsedPassAt) {
			t := at
			lastUsedPassAt = &t
		}
	}
	var existing *db.Question
	if row, err := q.db().TaskReviewConvergenceQuestion(q.ctx(), taskID); err == nil {
		existing = &row
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	since, restartAt := reviewConvergenceWatermark(lastUsedPassAt, existing)
	legacyExtra := false
	if existing != nil && existing.State == db.QuestionStateAnswered {
		var data questionData
		_ = json.Unmarshal(existing.Data, &data)
		legacyExtra = data.ReviewConvergence != nil && data.ReviewConvergence.ExtraRoundsGranted && !data.ReviewConvergence.RecommendationApplied
	}

	published, err := q.db().TaskReviewPublishedChanges(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	pr, open, err := liveReviewConvergencePR(q, taskID, projectID)
	if err != nil {
		return nil, err
	}
	if pr.Number != 0 && !open {
		return nil, nil
	}
	passPR := pr
	passPR.SourceExecutionID = firstString(passPR.SourceExecutionID, writerExecID)
	replacementAt, previousHeads, err := reviewChangeWatermark(q, projectID, published, pr.HeadSha)
	if err != nil {
		return nil, err
	}
	// The Fail count belongs to the task: a replacement PR does not reset it.
	problem, err := q.db().TaskReviewReplanProblem(q.ctx(), taskID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var replanning reviewReplan
	_ = json.Unmarshal(problem.Data, &replanning)
	if replanning.AppliedAt != nil && replanning.AppliedAt.After(since) {
		since = *replanning.AppliedAt
	}
	var fails, reports []reviewConvergenceRound
	var firstHead, latestHead, lastPassedHead, lastPassedArt, theme string
	themes := make(map[string]bool)
	roundCount := 0
	for _, r := range rounds {
		verdict := r.Verdict
		parsedHead := r.ParsedHead
		reviewHead := r.ReviewHead
		verdictSummary := r.VerdictSummary
		var final string
		if verdict == "" || r.FinishedAt.After(since) {
			final, err = reviewRoundText(q, r, verdict != "")
			if err != nil {
				return nil, err
			}
		}
		if verdict == "" {
			ph, parsedVerdict, parsedSummary := reviewVerdictDetail(final)
			if parsedVerdict == "" {
				continue
			}
			verdict = parsedVerdict
			parsedHead = firstString(parsedHead, ph)
			reviewHead = firstString(reviewHead, ph)
			verdictSummary = firstString(verdictSummary, parsedSummary)
		}
		round := reviewConvergenceRound{ExecutionID: r.ExecutionID, ReviewHead: reviewHead,
			VerdictSummary: verdictSummary, ArtifactID: r.ArtifactID}
		if r.ArtifactStored {
			reports = append(reports, round)
		}
		if !r.FinishedAt.After(restartAt) {
			continue
		}
		retiredRound := r.RequestedAt.Before(replacementAt) || previousHeads[reviewHead]
		if verdict == reviewPass && !retiredRound && forgeSHAPattern.MatchString(parsedHead) && r.ArtifactID != "" && r.ArtifactStored {
			eligible := reviewConvergencePassEligible(q, passPR, r.ExecutionID, parsedHead)
			// A recovery Pass can move the PR only under the lease it reviewed.
			if eligible && parsedHead != pr.HeadSha {
				var binding *reviewRecoveryBinding
				eligible = json.Unmarshal([]byte(r.ReviewRecovery), &binding) == nil &&
					(binding == nil || binding.Lease == pr.HeadSha && binding.Branch == pr.Branch && binding.Number == pr.Number)
			}
			if eligible {
				lastPassedHead, lastPassedArt = parsedHead, r.ArtifactID
			} else if lastPassedArt == "" {
				lastPassedHead = parsedHead
			}
		}
		if !r.FinishedAt.After(since) || replanning.AppliedAt != nil && r.RequestedAt.Before(*replanning.AppliedAt) {
			continue
		}
		roundCount++
		if forgeSHAPattern.MatchString(reviewHead) {
			firstHead = firstString(firstHead, reviewHead)
			latestHead = reviewHead
		}
		if verdict == reviewFail {
			fails = append(fails, round)
		}
		if legacyExtra {
			continue
		}
		for _, clause := range designThemeClauses(final) {
			if themes[clause] && theme == "" {
				theme = clause
			}
			themes[clause] = true
		}
	}
	if len(fails) < reviewConvergenceFailLimit && theme == "" {
		return nil, nil
	}

	if latestHead == "" && forgeSHAPattern.MatchString(requestedHead) {
		latestHead = requestedHead
	}
	lastThree := fails
	if len(lastThree) > 3 {
		lastThree = lastThree[len(lastThree)-3:]
	}
	ref := &reviewConvergenceRefusal{
		TaskID:               taskID,
		ProjectID:            projectID,
		Path:                 path,
		WriterExecutionID:    writerExecID,
		WriterSessionID:      writerSessionID,
		RequestedHead:        requestedHead,
		FailCount:            len(fails),
		RoundCount:           roundCount,
		FirstReviewedHead:    firstHead,
		LatestReviewedHead:   latestHead,
		LastPassedHead:       lastPassedHead,
		LastPassedArtifactID: lastPassedArt,
		LastThree:            lastThree,
		Reports:              reports,
		Theme:                theme,
	}
	ref.PRProvider, ref.PRHost, ref.PRRepo = pr.Provider, pr.Host, pr.Repo
	ref.PRNumber, ref.PRBranch, ref.PRBaseBranch = pr.Number, pr.Branch, pr.BaseBranch
	ref.PRHead, ref.PRURL = pr.HeadSha, pr.Url
	return ref, nil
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

var reviewDesignFinding = regexp.MustCompile(`^F[1-9][0-9]* \[brief-design\] (task text L[1-9][0-9]*|[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*#[A-Za-z0-9_.-]+): `)

func designThemeClauses(report string) []string {
	var clauses []string
	var fence string
	for line := range strings.SplitSeq(report, "\n") {
		left := strings.TrimLeft(line, " ")
		fenceIndent := len(line)-len(left) <= 3
		trimmed := strings.TrimRight(left, " \t\r")
		if fence != "" {
			if fenceIndent && strings.HasPrefix(trimmed, fence) && strings.TrimRight(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if fenceIndent && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			fence = trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
			continue
		}
		m := reviewDesignFinding.FindStringSubmatch(strings.TrimRight(line, " \t\r"))
		if len(m) != 2 {
			continue
		}
		clause := m[1]
		if file, _, ok := strings.Cut(clause, "#"); ok && (path.Clean(file) != file || file == "." || file == ".." || strings.HasPrefix(file, "../")) {
			continue
		}
		if !slices.Contains(clauses, clause) {
			clauses = append(clauses, clause)
		}
	}
	return clauses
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
// It only retains callerExecID/callerSessionID as the writer when the caller actually belongs
// to that target task as a non-reviewer session, so a PM or cross-task caller is never stopped.
func resolveSessionStartReviewTask(q *Request, explicitTaskID, subject, pid, callerExecID, callerSessionID string) (taskID, writerExecID, writerSessionID string) {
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
	if taskID != "" && callerTaskID == taskID && callerIsWriter {
		writerExecID, writerSessionID = callerExecID, callerSessionID
	}
	return taskID, writerExecID, writerSessionID
}

// Record the refusal and request writer stop outside the denied start transaction.
// Existing legacy cards retain their approved answer and continuation behavior.
func recordReviewConvergenceRefusal(ctx context.Context, a *App, ref *reviewConvergenceRefusal) {
	if a == nil || ref == nil || ref.TaskID == "" {
		return
	}
	err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(wq *Request) error {
		if err := wq.db().TaskLifecycleLock(wq.ctx(), ref.TaskID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		t, err := taskLoad(wq, ref.TaskID)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}
		// Re-check convergence under TaskLifecycleLock so a delayed refusal cannot
		// consume a concurrent "2 more rounds" answer or a newly committed used Pass.
		// Always audit the 409 refusal that already occurred.
		currentRef, err := reviewConvergenceCheck(wq, ref.TaskID, deref(t.ProjectID), ref.WriterExecutionID, ref.WriterSessionID, ref.RequestedHead, ref.Path)
		if err != nil {
			return err
		}
		if currentRef == nil || !openTask[string(t.State)] || taskStopped(t) {
			return audit(wq, "task:"+ref.TaskID, "review-not-converging", nil, reviewConvergenceAudit{
				Path:               ref.Path,
				FailCount:          ref.FailCount,
				RequestedHead:      ref.RequestedHead,
				WriterExecutionID:  ref.WriterExecutionID,
				WriterSessionID:    ref.WriterSessionID,
				FirstReviewedHead:  ref.FirstReviewedHead,
				LatestReviewedHead: ref.LatestReviewedHead,
				LastPassedHead:     ref.LastPassedHead,
				Action:             "refused_cleared",
			}, auditExtra{ProjectID: t.ProjectID, Reason: reviewConvergenceRefusalMessage})
		}
		ref = currentRef

		writerExecID, writerSessionID := ref.WriterExecutionID, ref.WriterSessionID
		if writerExecID == "" {
			if active, err := wq.db().TaskActiveWriterExecution(wq.ctx(), ref.TaskID); err == nil {
				writerExecID = active.ID
				if writerSessionID == "" {
					writerSessionID = deref(active.SessionID)
				}
			}
		}
		if writerExecID != "" {
			if err := stopReviewConvergenceWriter(wq, writerExecID); err != nil {
				return err
			}
		}

		existing, err := wq.db().TaskReviewConvergenceQuestion(wq.ctx(), ref.TaskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		hasExisting := err == nil
		questionID := ""
		action := ""

		var saved questionData
		if hasExisting {
			_ = json.Unmarshal(existing.Data, &saved)
		}
		switch {
		case !hasExisting || existing.State != db.QuestionStateOpen &&
			(saved.ReviewConvergence == nil || !saved.ReviewConvergence.ExtraRoundsGranted || saved.ReviewConvergence.RecommendationApplied):
			ref.WriterExecutionID, ref.WriterSessionID = writerExecID, writerSessionID
			if deref(t.WaitReason) != awaitingReviewReplan {
				if _, err := taskTransition(wq, t.ID, "blocked", awaitingReviewReplan); err != nil {
					return err
				}
			}
			if err := wakeTask(wq, t.ID); err != nil {
				return err
			}
			action = "replan_pending"

		case existing.State == db.QuestionStateOpen:
			questionID = existing.ID
			action = "question_reused"
			if _, err := settleTask(wq, t.ID, ""); err != nil {
				return err
			}

		case existing.State == db.QuestionStateWithdrawn:
			questionID = existing.ID
			action = "refused_after_withdrawal"

		case existing.State == db.QuestionStateAnswered:
			questionID = existing.ID
			var data questionData
			if len(existing.Data) > 0 {
				_ = json.Unmarshal(existing.Data, &data)
			}
			if data.ReviewConvergence != nil && data.ReviewConvergence.ExtraRoundsGranted && !data.ReviewConvergence.RecommendationApplied {
				rc := data.ReviewConvergence
				now := time.Now().UTC()
				if err := applyReviewConvergenceNarrowScope(wq, t, existing.ID, rc, firstString(rc.AuthorizedActorEmail, deref(existing.AnsweredBy))); err != nil {
					return err
				}
				rc.RecommendationApplied = true
				rc.RecommendationAppliedAt = &now
				rc.AppliedAction = reviewConvergenceNarrowScope
				rc.AppliedAt = &now
				if err := wq.db().QuestionRestPut(wq.ctx(), db.QuestionRestPutParams{ID: existing.ID, Data: jsonBytes(data)}); err != nil {
					return err
				}
				action = "recommendation_applied"
			} else {
				action = "refused_after_escalation"
			}
		}

		return audit(wq, "task:"+ref.TaskID, "review-not-converging", nil, reviewConvergenceAudit{
			Path:               ref.Path,
			FailCount:          ref.FailCount,
			RequestedHead:      ref.RequestedHead,
			WriterExecutionID:  writerExecID,
			WriterSessionID:    writerSessionID,
			FirstReviewedHead:  ref.FirstReviewedHead,
			LatestReviewedHead: ref.LatestReviewedHead,
			LastPassedHead:     ref.LastPassedHead,
			QuestionID:         questionID,
			Action:             action,
			Replan:             ref,
		}, auditExtra{ProjectID: t.ProjectID, Reason: reviewConvergenceRefusalMessage})
	})
	if err != nil {
		slog.Warn("review convergence refusal commit failed", "task", ref.TaskID, "error", err)
	}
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
	if answer == reviewConvergenceLegacyMoreRounds {
		answer = reviewConvergenceMoreRounds
	}
	tid := deref(row.TaskID)
	publishOpt := reviewConvergencePublishChoice(*rc)
	var continueSid string
	if answer == reviewConvergenceMoreRounds || (publishOpt != "" && answer == publishOpt) {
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
	if rc.ReplanProblemID != "" && answer == strings.TrimSpace(reviewConvergencePublishPrefix) &&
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

	if rc.ReplanProblemID != "" {
		return answerReviewReplan(q, t, row, data, answer, by, continueSid)
	}
	now := time.Now().UTC()
	rc.AuthorizedActorEmail = q.person.Email
	rc.AppliedAction = answer
	rc.AppliedAt = &now

	cancelImmediately := false
	switch answer {
	case reviewConvergenceNarrowScope:
		if err := applyReviewConvergenceNarrowScope(q, t, row.ID, rc, ""); err != nil {
			return nil, err
		}
	case reviewConvergenceMoreRounds:
		rc.ExtraRoundsGranted = true
		if err := continueReviewConvergenceWriter(q, t, row.ID, continueSid,
			"The review convergence decision grants 2 more review rounds for this task. Fix only the named blocking findings within scope; if 2 more rounds fail, Fleet will close the PR and restart from "+firstString(rc.PRBaseBranch, "main")+"."); err != nil {
			return nil, err
		}
	case publishOpt:
		if publishOpt == "" {
			return nil, fail(400, "No passed head is available to publish")
		}
		if err := continueReviewConvergenceWriter(q, t, row.ID, continueSid,
			fmt.Sprintf("The review convergence decision is to publish the last passed head %s (verified review artifact %s). Check out or publish that exact head, call record_code_review with artifact %s, mark_ready, and request_merge. The code-review Pass gate remains required.",
				rc.LastPassedHead, rc.LastPassedArtifactID, rc.LastPassedArtifactID)); err != nil {
			return nil, err
		}
	case reviewConvergenceCancel:
		pending, err := queueReviewConvergencePRClose(q, t, row.ID, rc, true, "Closed after a review convergence decision (task cancelled; branch kept).", "")
		if err != nil {
			return nil, err
		}
		cancelImmediately = !pending
	default:
		return nil, fail(400, "Choose one of the listed review convergence options")
	}

	if err := q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: row.ID, Data: jsonBytes(data)}); err != nil {
		return nil, err
	}
	moved, err := recordQuestionAnswer(q, row, answer, by)
	if err != nil {
		return nil, err
	}
	if !moved {
		return nil, fail(409, "This review convergence decision has already been answered")
	}
	if cancelImmediately {
		if err := cancelTask(q, t.ID); err != nil {
			return nil, err
		}
	}
	if err := audit(q, "task:"+t.ID, "review-convergence-decision", nil, rc, auditExtra{
		ProjectID: t.ProjectID, Reason: answer,
	}); err != nil {
		return nil, err
	}
	return questionRecord(q, row.ID)
}

func applyReviewConvergenceNarrowScope(q *Request, t db.Task, questionID string, rc *reviewConvergenceData, authorizedActor string) error {
	comment := fmt.Sprintf("Closed after review non-convergence; restarting from %s using the original task text.", firstString(rc.PRBaseBranch, "main"))
	pending, err := queueReviewConvergencePRClose(q, t, questionID, rc, false, comment, authorizedActor)
	if err != nil {
		return err
	}
	if pending {
		return nil
	}
	return startFreshReviewConvergenceTurn(q, t, questionID, rc)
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

func queueReviewConvergencePRClose(q *Request, t db.Task, questionID string, rc *reviewConvergenceData, keepBranch bool, comment, authorizedActor string) (bool, error) {
	pid := deref(t.ProjectID)
	pr, open, err := liveReviewConvergencePR(q, t.ID, pid)
	if err != nil || !open {
		return false, err
	}
	if rc.ReplanProblemID != "" && !reviewReplanSamePR(pr, *rc) {
		return false, fail(409, "The replan no longer matches the open PR")
	}
	if pr.Repo == "" || pr.Branch == "" || !contract.ValidPublishingSHA(pr.HeadSha) {
		return false, fail(409, "Open PR metadata is incomplete; cannot close PR safely")
	}
	rc.PRProvider = pr.Provider
	rc.PRHost = pr.Host
	rc.PRRepo = pr.Repo
	rc.PRNumber = pr.Number
	rc.PRBranch = pr.Branch
	rc.PRBaseBranch = firstString(pr.BaseBranch, "main")
	rc.PRHead = pr.HeadSha
	rc.PRURL = pr.Url
	if pid == "" {
		return false, fail(409, "The task has no project")
	}
	operator := q.person
	if operator == nil && authorizedActor != "" {
		actorKey := authorizedActor
		if execID, ok := strings.CutPrefix(actorKey, "execution:"); ok && execID != "" {
			if ex, err := q.db().ExecutionByID(q.ctx(), execID); err == nil && deref(ex.DirectedBy) != "" {
				actorKey = *ex.DirectedBy
			}
		}
		if p, err := resolvePersonLive(q, actorKey); err == nil {
			operator = p
		}
	}
	if isViewer(operator) || !mayAccessProjectID(operator, pid) {
		return false, fail(403, "Closing the PR for this decision requires project access with write permission")
	}
	req := *q
	req.person = operator
	reqID := firstString(rc.CloseRequestID, reviewConvergenceClosePrefix+questionID)
	if keepBranch && rc.CloseRequestID == "" {
		reqID += ":keep-branch"
	}
	_, host, _, err := resolvePublishingTarget(&req, publishingMutationParams{
		action:          projectpublisher.ClosePR,
		requestID:       reqID,
		projectID:       &pid,
		repo:            &pr.Repo,
		branch:          &pr.Branch,
		number:          &pr.Number,
		expectedHeadSha: &pr.HeadSha,
		body:            &comment,
		keepBranch:      keepBranch,
	})
	if err != nil {
		rc.CloseError = err.Error()
		return false, err
	}
	rc.ClosePending = true
	rc.CloseRequestID = reqID
	rc.CloseError = ""
	afterCommit(q, func() { q.app.wakeHost(host) })
	return true, nil
}

// completeReviewConvergenceAfterPRClose finishes a deferred Cancel or Narrow scope
// action only after forge_retirement or the close_pr host receipt confirms PR closure.
func completeReviewConvergenceAfterPRClose(q *Request, row db.ForgeRetirement) error {
	return completeReviewConvergenceAfterPRCloseByRequest(q, row.RequestID, deref(row.ClosedAt))
}

func completeReviewConvergenceAfterPRCloseByRequest(q *Request, requestID, closedAt string) error {
	if strings.HasPrefix(requestID, reviewReplanClosePrefix) {
		return reviewReplanRetirementResult(q, requestID, closedAt, "")
	}
	qRow, err := q.db().ReviewConvergenceQuestionByCloseRequest(q.ctx(), requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var data questionData
	if len(qRow.Data) > 0 {
		_ = json.Unmarshal(qRow.Data, &data)
	}
	rc := data.ReviewConvergence
	if rc == nil || !rc.ClosePending {
		return nil
	}
	tid := deref(qRow.TaskID)
	if err := kitLock(q, DISPATCH); err != nil {
		return err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), tid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	t, err := taskLoad(q, tid)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil
		}
		return err
	}
	rc.ClosePending = false
	rc.ClosedAt = closedAt
	rc.CloseError = ""
	switch rc.AppliedAction {
	case reviewConvergenceCancel:
		if openTask[string(t.State)] {
			if err := cancelTask(q, t.ID); err != nil {
				return err
			}
		}
	case reviewConvergenceNarrowScope:
		if openTask[string(t.State)] && rc.RestartSessionID == "" {
			if !rc.RecommendationApplied { // else Fleet narrowed by itself after the rounds that the person granted
				defer carriesPerson(q, deref(qRow.AnsweredBy))()
			}
			if err := withSavepoint(q, func(sub *Request) error {
				return startFreshReviewConvergenceTurn(sub, t, qRow.ID, rc)
			}); err != nil {
				var refusal *HTTPError
				if !errors.As(err, &refusal) || refusal.Code >= 500 {
					return err
				}
				// Keep the confirmed closure and release it to ordinary recovery if admission was refused.
				rc.CloseError = refusal.Msg
			}
		}
	}
	return q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: qRow.ID, Data: jsonBytes(data)})
}

func failReviewConvergencePRClose(q *Request, row db.ForgeRetirement, reason string) error {
	return failReviewConvergencePRCloseByRequest(q, row.RequestID, reason)
}

func failReviewConvergencePRCloseByRequest(q *Request, requestID, reason string) error {
	if strings.HasPrefix(requestID, reviewReplanClosePrefix) {
		return reviewReplanRetirementResult(q, requestID, "", reason)
	}
	qRow, err := q.db().ReviewConvergenceQuestionByCloseRequest(q.ctx(), requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var data questionData
	if len(qRow.Data) > 0 {
		_ = json.Unmarshal(qRow.Data, &data)
	}
	rc := data.ReviewConvergence
	if rc == nil || !rc.ClosePending {
		return nil
	}
	rc.ClosePending = false
	rc.CloseError = reason
	return q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: qRow.ID, Data: jsonBytes(data)})
}

// refreshReviewConvergenceReportLinks adds a newly stored review report artifact link
// to an open review-convergence escalation question when its execution is one of the
// three summarized failed rounds.
func refreshReviewConvergenceReportLinks(q *Request, s *agentSession, e *agentExecution, artifactID string) error {
	if artifactID == "" {
		return nil
	}
	taskID := firstString(e.TaskID, s.TaskID)
	if taskID == "" {
		if row, err := q.db().SessionByID(q.ctx(), s.ID); err == nil {
			if tid, ok := strings.CutPrefix(deref(row.Subject), "task:"); ok {
				taskID = tid
			}
		}
	}
	if taskID == "" {
		if resolved, err := reviewResultTask(q, s, s.ProjectID, strPtr(e.TaskID)); err == nil {
			taskID = deref(resolved)
		}
	}
	if taskID == "" {
		return nil
	}
	qRow, err := q.db().TaskReviewConvergenceQuestionLocked(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) || err != nil || qRow.State != db.QuestionStateOpen {
		return nil
	}
	var data questionData
	if len(qRow.Data) > 0 {
		_ = json.Unmarshal(qRow.Data, &data)
	}
	rc := data.ReviewConvergence
	if rc == nil {
		return nil
	}
	slotIdx := -1
	for i, slot := range rc.LastFailRounds {
		if slot.ExecutionID == e.ID {
			slotIdx = i
			break
		}
	}
	if slotIdx < 0 || rc.LastFailRounds[slotIdx].ArtifactID == artifactID {
		return nil
	}
	rc.LastFailRounds[slotIdx].ArtifactID = artifactID
	rebuilt := make([]string, 0, len(rc.LastFailRounds))
	for _, slot := range rc.LastFailRounds {
		if slot.ArtifactID != "" {
			rebuilt = append(rebuilt, slot.ArtifactID)
		}
	}
	rc.LastReportArtifactIDs = rebuilt
	links := make([]string, 0, len(rc.LastReportArtifactIDs))
	for _, id := range rc.LastReportArtifactIDs {
		if href := telegramFleetLink("/results/", id); href != "" {
			links = append(links, href)
		} else {
			links = append(links, id)
		}
	}
	reportLine := "Last reports: " + strings.Join(links, ", ")
	text := qRow.Text
	if idx := strings.Index(text, "Last reports: "); idx >= 0 {
		end := strings.IndexByte(text[idx:], '\n')
		if end >= 0 {
			text = text[:idx] + reportLine + text[idx+end:]
		} else {
			text = text[:idx] + reportLine
		}
	} else if idx := strings.Index(text, "\nRecommendation:"); idx >= 0 {
		text = text[:idx] + "\n" + reportLine + text[idx:]
	} else {
		text += "\n" + reportLine
	}
	return q.db().ReviewConvergenceQuestionRefresh(q.ctx(), db.ReviewConvergenceQuestionRefreshParams{
		ID: qRow.ID, Text: text, Data: jsonBytes(data),
	})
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
	if rc.ReplanProblemID != "" && rc.PRRetained {
		old := firstString(rc.PRURL, fmt.Sprintf("%s#%d", rc.PRRepo, rc.PRNumber))
		fmt.Fprintf(&b, "\nReplan applied. The open pull request %s stays open; Fleet does not close it. "+
			"Your worktree starts from its branch origin/%s. Keep only the work within the revised task text and publish it; "+
			"commits that were never pushed to that branch are not in it. "+
			"State in the new pull request body that it supersedes %s, and once it exists comment the new pull request's URL on %s if the forge lets you comment. "+
			"Review starts at round 1 using the revised task text.",
			old, base, old, old)
	} else if rc.ReplanProblemID != "" {
		fmt.Fprintf(&b, "\nReplan applied. Start fresh from %s on a new branch. Review starts at round 1 using the revised task text.", base)
	} else {
		fmt.Fprintf(&b, "\nThe previous attempt did not converge in review. Start fresh from %s on a new branch with the original task text and keep scope tight.", base)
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
