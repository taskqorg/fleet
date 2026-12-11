package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	reviewConvergenceFailLimit      = 3
	reviewConvergenceNarrowScope    = "Narrow scope"
	reviewConvergenceThreeMore      = "3 more rounds"
	reviewConvergenceCancel         = "Cancel"
	reviewConvergencePublishPrefix  = "Publish last passed head"
	reviewConvergenceRefusalMessage = "review not converging"
	reviewConvergenceClosePrefix    = "review-convergence:close:"
)

type reviewConvergenceReportSlot struct {
	ExecutionID string `json:"executionId"`
	ArtifactID  string `json:"artifactId,omitempty"`
}

type reviewConvergenceData struct {
	Replan                  bool                          `json:"replan,omitempty"`
	ReplanText              *string                       `json:"replanText,omitempty"`
	ReplanLiveCheck         *string                       `json:"replanLiveCheck,omitempty"`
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
	CloseError              string                        `json:"closeError,omitempty"`
}

type reviewConvergenceRound struct {
	ExecutionID    string
	ReviewHead     string
	VerdictSummary string
	ArtifactID     string
}

type reviewConvergenceRefusal struct {
	RoundCount           int
	Theme                string
	ReportIDs            []string
	TaskID               string
	ProjectID            string
	Path                 string
	WriterExecutionID    string
	WriterSessionID      string
	RequestedHead        string
	FailCount            int
	FirstReviewedHead    string
	LatestReviewedHead   string
	LastPassedHead       string
	LastPassedArtifactID string
	LastThree            []reviewConvergenceRound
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
	Refusal            *reviewConvergenceRefusal `json:"refusal,omitempty"`
}

func reviewConvergencePublishOption(head string) string {
	head = strings.TrimSpace(head)
	if len(head) > 7 {
		head = head[:7]
	}
	return reviewConvergencePublishPrefix + " " + head
}

func reviewConvergenceOptions(rc reviewConvergenceData) []string {
	opts := []string{reviewConvergenceNarrowScope, reviewConvergenceThreeMore}
	if rc.Replan {
		opts = []string{reviewReplanNarrow}
	}
	if rc.LastPassedHead != "" && rc.LastPassedArtifactID != "" {
		option := reviewConvergencePublishOption(rc.LastPassedHead)
		if rc.Replan {
			option = reviewConvergencePublishPrefix
		}
		opts = append(opts, option)
	}
	opts = append(opts, reviewConvergenceCancel)
	return opts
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

// reviewConvergenceCheck is the shared, read-only reviewer admission gate.
func reviewConvergenceCheck(q *Request, taskID, projectID, writerExecID, writerSessionID, requestedHead, path string) (*reviewConvergenceRefusal, error) {
	if taskID == "" {
		return nil, nil
	}
	rounds, err := q.db().TaskReviewRounds(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	if len(rounds) < 2 {
		return nil, nil
	}
	pr, err := q.db().TaskLatestPublishedPR(q.ctx(), taskID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	passReceipts, err := q.db().TaskLastUsedPassReceipts(q.ctx(), taskID)
	if err != nil {
		return nil, err
	}
	var lastUsedPassAt *time.Time
	for _, receipt := range passReceipts {
		if pr.ReplacementAt.Valid && receipt.PublicationNumber != "" && receipt.PublicationNumber != "0" &&
			receipt.PublicationNumber != fmt.Sprint(pr.Number) {
			continue
		}
		at := receipt.AuditAt
		if receipt.ObservedAt != "" {
			if obs, err := time.Parse(time.RFC3339Nano, receipt.ObservedAt); err == nil && obs.Before(at) {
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
	replanAt, err := q.db().TaskLastAppliedReviewReplan(q.ctx(), taskID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if replanAt.After(since) {
		since = replanAt
	}
	if pr.ReplacementAt.Valid && pr.ReplacementAt.Time.After(since) {
		since = pr.ReplacementAt.Time
	}

	themes := map[string]bool{}
	var repeatingTheme string
	roundCount := 0
	var reportIDs []string

	var fails []reviewConvergenceRound
	var firstHead, latestHead, lastPassedHead, lastPassedArt string
	for _, r := range rounds {
		if r.ArtifactStored && r.ArtifactID != "" {
			reportIDs = append(reportIDs, r.ArtifactID)
		}
		verdict := r.Verdict
		parsedHead := r.ParsedHead
		reviewHead := r.ReviewHead
		verdictSummary := r.VerdictSummary
		var final string
		if verdict == "" || !r.ThemesParsed && r.FinishedAt.After(since) {
			// Fallback for previously delivered or unparsed reviews: parse final reply from events.
			// Missing/lost events leave final empty and never count.
			var err error
			final, err = q.db().ReviewFinalReply(q.ctx(), db.ReviewFinalReplyParams{
				ExecutionID: &r.ExecutionID, Completed: r.Completed,
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		if verdict == "" {
			if strings.TrimSpace(final) == "" {
				continue
			}
			ph, parsedVerdict, parsedSummary := reviewVerdictDetail(final)
			if parsedVerdict == "" {
				continue
			}
			verdict = parsedVerdict
			if parsedHead == "" {
				parsedHead = ph
			}
			if reviewHead == "" {
				reviewHead = ph
			}
			if verdictSummary == "" {
				verdictSummary = parsedSummary
			}
		}
		if !restartAt.IsZero() && !r.FinishedAt.After(restartAt) {
			continue
		}
		if verdict != reviewPass && verdict != reviewFail {
			continue
		}
		if pr.ReplacementAt.Valid && (!r.BeganAt.Valid || !r.BeganAt.Time.After(pr.ReplacementAt.Time) ||
			r.ReviewBranch != "" && pr.Branch != "" && r.ReviewBranch != pr.Branch ||
			slices.Contains(pr.SupersededHeads, reviewHead) || slices.Contains(pr.SupersededHeads, parsedHead)) {
			continue
		}
		if r.FinishedAt.After(since) {
			roundCount++
			clauses := r.BriefDesignThemes
			if !r.ThemesParsed {
				clauses = reviewDesignThemes(final)
			}
			for _, clause := range clauses {
				if themes[clause] && (repeatingTheme == "" || clause < repeatingTheme) {
					repeatingTheme = clause
				}
				themes[clause] = true
			}
		}
		if forgeSHAPattern.MatchString(reviewHead) {
			if firstHead == "" {
				firstHead = reviewHead
			}
			latestHead = reviewHead
		}
		// Only offer Publish last passed head when the stored Markdown report itself parsed head_sha.
		if verdict == reviewPass && forgeSHAPattern.MatchString(parsedHead) && r.ArtifactID != "" && r.ArtifactStored {
			lastPassedHead = parsedHead
			lastPassedArt = r.ArtifactID
		}
		if verdict == reviewFail && (since.IsZero() || r.FinishedAt.After(since)) {
			fails = append(fails, reviewConvergenceRound{
				ExecutionID:    r.ExecutionID,
				ReviewHead:     reviewHead,
				VerdictSummary: verdictSummary,
				ArtifactID:     r.ArtifactID,
			})
		}
	}
	if len(fails) < reviewConvergenceFailLimit && repeatingTheme == "" {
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
		RoundCount:           roundCount,
		Theme:                repeatingTheme,
		ReportIDs:            reportIDs,
		ProjectID:            projectID,
		Path:                 path,
		WriterExecutionID:    writerExecID,
		WriterSessionID:      writerSessionID,
		RequestedHead:        requestedHead,
		FailCount:            len(fails),
		FirstReviewedHead:    firstHead,
		LatestReviewedHead:   latestHead,
		LastPassedHead:       lastPassedHead,
		LastPassedArtifactID: lastPassedArt,
		LastThree:            lastThree,
	}
	ref.PRProvider = pr.Provider
	ref.PRHost = pr.Host
	ref.PRRepo = pr.Repo
	ref.PRNumber = pr.Number
	ref.PRBranch = pr.Branch
	ref.PRBaseBranch = pr.BaseBranch
	ref.PRHead = pr.HeadSha
	ref.PRURL = pr.Url
	return ref, nil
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

// reviewConvergenceChangeGrowth reads line counts against merge-base via GitHub compare_commits
// outside any DB transaction. Information only, never a trigger; returns "unknown" on any gap.
func reviewConvergenceQuestionText(t db.Task, ref *reviewConvergenceRefusal, rc reviewConvergenceData) string {
	var b strings.Builder
	code := firstString(deref(t.Code), t.ID)
	fmt.Fprintf(&b, "Review not converging on %s (%s): %d consecutive Fail review rounds.\n\n",
		code, failureTaskTitle(t.Title), ref.FailCount)
	b.WriteString("What the reviewer keeps rejecting:\n")
	for i, r := range ref.LastThree {
		summary := firstString(strings.TrimSpace(r.VerdictSummary), "Fail (no summary line)")
		head := r.ReviewHead
		if len(head) > 7 {
			head = head[:7]
		}
		if head != "" {
			fmt.Fprintf(&b, "- Round %d (%s): %s\n", i+1, head, summary)
		} else {
			fmt.Fprintf(&b, "- Round %d: %s\n", i+1, summary)
		}
	}
	fmt.Fprintf(&b, "\nChange growth vs merge-base: %s\n", rc.ChangeGrowth)
	if rc.PRURL != "" {
		fmt.Fprintf(&b, "PR: %s\n", rc.PRURL)
	} else if rc.PRRepo != "" && rc.PRNumber > 0 {
		fmt.Fprintf(&b, "PR: %s#%d\n", rc.PRRepo, rc.PRNumber)
	}
	if len(rc.LastReportArtifactIDs) > 0 {
		links := make([]string, 0, len(rc.LastReportArtifactIDs))
		for _, id := range rc.LastReportArtifactIDs {
			if href := telegramFleetLink("/results/", id); href != "" {
				links = append(links, href)
			} else {
				links = append(links, id)
			}
		}
		fmt.Fprintf(&b, "Last reports: %s\n", strings.Join(links, ", "))
	}
	fmt.Fprintf(&b, "\nRecommendation: %s (close the PR and restart from %s with the original task text).",
		reviewConvergenceNarrowScope, firstString(rc.PRBaseBranch, "main"))
	return b.String()
}

// The refused operation rolls back. Keep its stop request and audit in a separate transaction.
func recordReviewConvergenceRefusal(ctx context.Context, a *App, ref *reviewConvergenceRefusal) {
	if a == nil || ref == nil || ref.TaskID == "" {
		return
	}
	err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), ref.TaskID); err != nil {
			return err
		}
		current, err := reviewConvergenceCheck(q, ref.TaskID, ref.ProjectID, ref.WriterExecutionID, ref.WriterSessionID, ref.RequestedHead, ref.Path)
		if err != nil {
			return err
		}
		entry := reviewConvergenceAudit{
			Path: ref.Path, FailCount: ref.FailCount, RequestedHead: ref.RequestedHead,
			WriterExecutionID: ref.WriterExecutionID, WriterSessionID: ref.WriterSessionID,
			FirstReviewedHead: ref.FirstReviewedHead, LatestReviewedHead: ref.LatestReviewedHead,
			LastPassedHead: ref.LastPassedHead, Action: "refused_cleared",
		}
		if current != nil {
			t, err := taskLoad(q, ref.TaskID)
			if err != nil {
				return err
			}
			if openTask[string(t.State)] {
				entry, err = queueReviewReplan(q, t, current, entry)
				if err != nil {
					return err
				}
			}
		}
		return audit(q, "task:"+ref.TaskID, "review-not-converging", nil, entry,
			auditExtra{ProjectID: optStr(ref.ProjectID), Reason: reviewConvergenceRefusalMessage})
	})
	if err != nil {
		slog.Warn("review convergence refusal commit failed", "task", ref.TaskID, "error", err)
	}
}

var reviewDesignFinding = regexp.MustCompile(`^F[1-9][0-9]* \[brief-design\] ([^:]+): .+$`)

// A design citation identifies the theme. Repeated mentions within one report count once.
func reviewDesignThemes(report string) []string {
	themes := map[string]bool{}
	fenced := false
	for line := range strings.Lines(report) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		match := reviewDesignFinding.FindStringSubmatch(strings.TrimSpace(line))
		if len(match) > 0 {
			themes[strings.TrimSpace(match[1])] = true
		}
	}
	clauses := slices.Sorted(maps.Keys(themes))
	if clauses == nil {
		return []string{}
	}
	return clauses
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
	publishOpt := ""
	if rc.LastPassedHead != "" && rc.LastPassedArtifactID != "" {
		publishOpt = reviewConvergencePublishOption(rc.LastPassedHead)
		if rc.Replan {
			publishOpt = reviewConvergencePublishPrefix
		}
	}
	var continueSid string
	if answer == reviewConvergenceThreeMore || (publishOpt != "" && answer == publishOpt) {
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
	if !slices.Contains(allowed, answer) {
		return nil, fail(400, "Choose one of the listed review convergence options")
	}
	t, err := taskLoad(q, tid)
	if err != nil {
		return nil, err
	}
	if !openTask[string(t.State)] {
		return nil, fail(409, "The task is no longer open for this review convergence decision")
	}

	now := time.Now().UTC()
	rc.AuthorizedActorEmail = q.person.Email
	rc.AppliedAction = answer
	rc.AppliedAt = &now

	cancelNow := false
	switch answer {
	case reviewReplanNarrow:
		if rc.ReplanText != nil {
			if err := q.db().TaskUpdateFields(q.ctx(), db.TaskUpdateFieldsParams{ID: t.ID, ExpectedOutcome: rc.ReplanText}); err != nil {
				return nil, err
			}
		}
		if rc.ReplanLiveCheck != nil {
			if err := updateTaskLiveCheck(q, t, *rc.ReplanLiveCheck); err != nil {
				return nil, err
			}
		}
		comment := "Closed after the review replan decision. The branch is retained."
		pending, err := queueReviewConvergencePRClose(q, t, row.ID, rc, true, comment, "")
		if err != nil {
			return nil, err
		}
		if !pending {
			fresh, err := taskLoad(q, t.ID)
			if err != nil {
				return nil, err
			}
			if err := startFreshReviewConvergenceTurn(q, fresh, row.ID, rc); err != nil {
				return nil, err
			}
		}
	case reviewConvergenceNarrowScope:
		if err := applyReviewConvergenceNarrowScope(q, t, row.ID, rc, ""); err != nil {
			return nil, err
		}
	case reviewConvergenceThreeMore:
		rc.ExtraRoundsGranted = true
		if err := continueReviewConvergenceWriter(q, t, row.ID, continueSid,
			"The review convergence decision grants 3 more review rounds for this task. Fix only the named blocking findings within scope; if 3 more rounds fail, Fleet will close the PR and restart from "+firstString(rc.PRBaseBranch, "main")+"."); err != nil {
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
		if rc.Replan && (q.person == nil || !q.person.Owner) {
			return nil, fail(403, "Only the owner can cancel after a replan")
		}
		pending, err := queueReviewConvergencePRClose(q, t, row.ID, rc, true, "Closed after a review convergence decision (task cancelled; branch kept).", "")
		if err != nil {
			return nil, err
		}
		cancelNow = !pending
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
	if cancelNow {
		if err := cancelTask(q, t.ID); err != nil {
			return nil, err
		}
	}
	if err := audit(q, "task:"+t.ID, "review-convergence-decision", nil, rc, auditExtra{
		ProjectID: t.ProjectID, Reason: answer,
	}); err != nil {
		return nil, err
	}
	if rc.Replan {
		if err := problemClose(q, reviewReplanCause(tid)); err != nil {
			return nil, err
		}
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

func liveReviewConvergencePR(q *Request, taskID, projectID string) (db.TaskLatestPublishedPRRow, bool, error) {
	pr, err := q.db().TaskLatestPublishedPR(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	if err != nil {
		return db.TaskLatestPublishedPRRow{}, false, err
	}
	if pr.Number <= 0 {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	// Overlay any newer live observation from pubRecords or deliveryLast so a moved head
	// or already-closed PR is respected before closing.
	pubMu.Lock()
	for _, rec := range pubRecords {
		if rec.ProjectId == projectID && strings.EqualFold(rec.Repo, pr.Repo) && rec.Number == pr.Number {
			if deref(rec.HeadSha) != "" {
				pr.HeadSha = *rec.HeadSha
			}
			if deref(rec.State) != "" {
				pr.State = *rec.State
			}
			break
		}
	}
	pubMu.Unlock()
	deliveryMu.Lock()
	for _, dr := range deliveryLast.repos {
		for _, it := range dr.items {
			if it.ProjectId == projectID && strings.EqualFold(it.Repo, pr.Repo) && it.Number == pr.Number {
				if deref(it.HeadSha) != "" {
					pr.HeadSha = *it.HeadSha
				}
				if it.Stage == "merged" {
					pr.State = "MERGED"
				}
				break
			}
		}
	}
	deliveryMu.Unlock()
	if strings.EqualFold(pr.State, "CLOSED") || strings.EqualFold(pr.State, "MERGED") {
		return pr, false, nil
	}
	return pr, true, nil
}

func queueReviewConvergencePRClose(q *Request, t db.Task, questionID string, rc *reviewConvergenceData, keepBranch bool, comment, authorizedActor string) (bool, error) {
	pid := deref(t.ProjectID)
	pr, open, err := liveReviewConvergencePR(q, t.ID, pid)
	if err != nil || !open {
		return false, err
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
	reqID := reviewConvergenceClosePrefix + questionID
	if keepBranch {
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
	if handled, err := settleReviewReplanClose(q, requestID, ""); handled || err != nil {
		return err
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
	case reviewReplanNarrow, reviewConvergenceNarrowScope:
		if openTask[string(t.State)] && rc.RestartSessionID == "" {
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
	if handled, err := settleReviewReplanClose(q, requestID, reason); handled || err != nil {
		return err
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
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s: %s\n", firstString(deref(t.Code), t.ID), failureTaskTitle(t.Title))
	if s := strings.TrimSpace(deref(t.ExpectedOutcome)); s != "" {
		fmt.Fprintf(&b, "\nExpected outcome:\n%s\n", s)
	}
	if rc.Replan {
		fmt.Fprintf(&b, "\nReview replanning cleared the prior findings. Start from %s in this fresh session and follow the amended task text.", base)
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
	rc.RestartSessionID = out.SessionId
	if rc.Replan {
		if err := q.db().TaskClearReviewReplanWait(q.ctx(), t.ID); err != nil {
			return err
		}
		_, err := settleTask(q, t.ID, "")
		return err
	}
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
	run, err := submitTaskContinuation(q, &s, reqID, input)
	if err != nil {
		return err
	}
	if run == nil {
		// The previous writer turn is still stopping; queue the continuation message
		// durably on the session so it starts as soon as the stopping turn finishes.
		if _, err := agentSubmit(q, &contract.MessageSendRequest{
			SessionId: &s.ID, RequestId: &reqID, Text: &input,
		}, "wake"); err != nil {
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
