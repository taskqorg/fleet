package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	closedChangeReopen = "Reopen the closed change"
	closedChangeCancel = "Cancel the task"

	closedActionStartFresh = "start_fresh"
	closedActionReopen     = "reopen"
	closedActionCancel     = "cancel"

	closedReopenPending     = "pending"
	closedReopenUnconfirmed = "unconfirmed"
	closedReopenReopened    = "reopened"
	closedReopenFailed      = "failed"
)

type closedReopenUnconfirmedErr struct{ err error }

func (e closedReopenUnconfirmedErr) Error() string { return e.err.Error() }
func (e closedReopenUnconfirmedErr) Unwrap() error { return e.err }

// closedReopenPendingErr marks an inconclusive preflight read before any forge write.
type closedReopenPendingErr struct{ err error }

func (e closedReopenPendingErr) Error() string { return e.err.Error() }
func (e closedReopenPendingErr) Unwrap() error { return e.err }

// startFreshCheckoutAt pins a start-fresh worker's repository (failing if the requested repo is no longer configured
// in live project settings or the dispatch snapshot) and worktree base ref to origin/<baseBranch>.
func startFreshCheckoutAt(q *Request, projectID string, p *contract.StartPayload, baseBranch, startRepo string) error {
	if startRepo != "" && q != nil && projectID != "" {
		foundLive := false
		for _, repo := range projectRepoSpecs(q, projectID) {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					foundLive = true
					break
				}
			}
		}
		if !foundLive {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if p.Project == nil {
		if startRepo != "" {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		return nil
	}
	if startRepo != "" {
		var rawRepos []json.RawMessage
		if err := json.Unmarshal(p.Project["repos"], &rawRepos); err != nil || len(rawRepos) == 0 {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		matched := false
		for i, raw := range rawRepos {
			var spec struct {
				Remote string `json:"remote"`
				Forge  string `json:"forge"`
				Host   string `json:"host"`
			}
			if json.Unmarshal(raw, &spec) != nil {
				continue
			}
			if ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					matched = true
					if i > 0 {
						reordered := make([]json.RawMessage, 0, len(rawRepos))
						reordered = append(reordered, rawRepos[i])
						reordered = append(reordered, rawRepos[:i]...)
						reordered = append(reordered, rawRepos[i+1:]...)
						p.Project["repos"] = jsonBytes(reordered)
					}
					break
				}
			}
		}
		if !matched {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if baseBranch != "" {
		var wt contract.ProjectWorktree
		_ = json.Unmarshal(p.Project["worktree"], &wt)
		ref := "origin/" + baseBranch
		wt.BaseRef = &ref
		wt.StartFromOrigin = ptr(true)
		p.Project["worktree"] = jsonBytes(wt)
	}
	return nil
}

// closedChangeProblemQuestionID returns p.QuestionID only when it points to a Fleet-generated
// closed-change card (or legacy optionless closed-change card), never a separate human decision.
func closedChangeProblemQuestionID(q *Request, p db.Problem) (string, error) {
	if p.QuestionID == nil {
		return "", nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var d workStallDecision
	_ = json.Unmarshal(row.Data, &d)
	if d.ClosedChange != nil || isLegacyClosedChangeQuestion(row) {
		return row.ID, nil
	}
	return "", nil
}

func isDefinitiveForge4xx(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code >= 400 && he.Code < 500 &&
		he.Code != http.StatusRequestTimeout && he.Code != http.StatusTooManyRequests
}

func textMentionsChangeKey(text, changeKey string) bool {
	if text == "" || changeKey == "" {
		return false
	}
	for start := 0; start < len(text); {
		i := strings.Index(text[start:], changeKey)
		if i < 0 {
			return false
		}
		end := start + i + len(changeKey)
		if end == len(text) || text[end] < '0' || text[end] > '9' {
			return true
		}
		start = end
	}
	return false
}

func problemMatchesClosedChange(q *Request, open db.Problem, changeKey string) bool {
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["code"] != string(deliveryClosed) {
		return false
	}
	if d["change"] != "" {
		return d["change"] == changeKey
	}
	if open.QuestionID != nil {
		if row, err := q.db().TaskQuestion(q.ctx(), *open.QuestionID); err == nil {
			var qd workStallDecision
			_ = json.Unmarshal(row.Data, &qd)
			if qd.ClosedChange != nil && qd.ClosedChange.Change != "" {
				return qd.ClosedChange.Change == changeKey
			}
			if isLegacyClosedChangeQuestion(row) {
				return textMentionsChangeKey(open.Text, changeKey) || textMentionsChangeKey(row.Text, changeKey)
			}
		}
	}
	return textMentionsChangeKey(open.Text, changeKey)
}

// closeDeliveryProblemForChange closes the task's delivery Problem only when it belongs to changeKey
// (or carries no change key and is not a legacy closed-change Problem for another change), so an
// older in-flight or merged PR cannot clear a newer PR's open decision.
func closeDeliveryProblemForChange(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["code"] == string(deliveryUnread) && open.QuestionID != nil &&
		isForgeAuthorityObservationReason(firstString(d["reason"], open.Text)) {
		if qOpen, qerr := q.db().ProblemQuestionOpen(q.ctx(), *open.QuestionID); qerr != nil {
			return qerr
		} else if qOpen {
			return nil // Preserve an unresolved forge authority Problem so its open Question is not orphaned.
		}
	}
	if d["change"] != "" {
		if d["change"] != changeKey {
			return nil
		}
		return problemClose(q, cause)
	}
	var legacyQuestion bool
	var questionText string
	if open.QuestionID != nil {
		if row, qerr := q.db().TaskQuestion(q.ctx(), *open.QuestionID); qerr == nil {
			var qd workStallDecision
			_ = json.Unmarshal(row.Data, &qd)
			if qd.ClosedChange != nil && qd.ClosedChange.Change != "" {
				if qd.ClosedChange.Change != changeKey {
					return nil
				}
				return problemClose(q, cause)
			}
			legacyQuestion = isLegacyClosedChangeQuestion(row)
			questionText = row.Text
		}
	}
	if d["code"] == string(deliveryClosed) || legacyQuestion {
		if !textMentionsChangeKey(open.Text, changeKey) && !textMentionsChangeKey(questionText, changeKey) {
			return nil
		}
	}
	return problemClose(q, cause)
}

func closeSupersededClosedChangeProblemInTx(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !problemMatchesClosedChange(q, open, changeKey) {
		return nil
	}
	return problemClose(q, cause)
}

func reviewConvergenceOwnsClosedChange(q *Request, taskID, changeKey string) (bool, error) {
	changes, err := reviewConvergenceOwnedChanges(q, taskID)
	return slices.Contains(changes, changeKey), err
}

// reviewConvergenceOwnedChanges: the closed changes a review-convergence
// decision still owns. The ownership lapses once the restarted writer reported
// success with no work left on the task: that writer delivered nothing for the
// closed change, so its recovery returns to the closed-change decision instead
// of waiting forever on the closed change's proof.
func reviewConvergenceOwnedChanges(q *Request, taskID string) ([]string, error) {
	changes, err := q.db().ReviewConvergenceOwnedChanges(q.ctx(), taskID)
	if err != nil || len(changes) == 0 {
		return changes, err
	}
	lapsed, err := replanWriterEndedWithoutDelivery(q, taskID)
	if err != nil || lapsed {
		return nil, err
	}
	return changes, nil
}

func replanWriterEndedWithoutDelivery(q *Request, taskID string) (bool, error) {
	if _, err := q.db().ProblemOpenGet(q.ctx(), reviewReplanCause(taskID)); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if active, err := q.db().TaskReviewReplanActiveWork(q.ctx(), &taskID); err != nil || active {
		return false, err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return latest.Kind == db.ExecutionKindAgentRun && latest.State == db.ExecutionStateSucceeded, nil
}

// replanRetiredDelivery reports whether the task's retained delivery evidence is
// a change closed without merge whose recovery an applied review-convergence
// Narrow scope decision owns. The restarted writer publishes a new change from
// the task branch, so that closure is no delivery to reconcile and does not
// fence the writer's own retry.
func replanRetiredDelivery(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (bool, error) {
	if proof.TaskID == "" || deref(proof.ProjectID) != deref(t.ProjectID) || pr.Delivered || pr.RollbackConfirmed ||
		pr.Stage != "closed" || pr.MergedAt != "" || pr.MergeSHA != "" || pr.Number == 0 || pr.Repo == "" {
		return false, nil
	}
	ref, err := url.Parse(pr.URL)
	if err != nil || ref.Hostname() == "" {
		return false, nil
	}
	provider := string(contract.PublishingProviderGithub)
	if strings.Contains(ref.Path, "/-/merge_requests/") {
		provider = string(contract.PublishingProviderGitlab)
	}
	key := provider + ":" + ref.Hostname() + "/" + pr.Repo + "#" + strconv.FormatInt(pr.Number, 10)
	changes, err := reviewConvergenceOwnedChanges(q, t.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(changes, func(change string) bool { return strings.EqualFold(change, key) }), nil
}

func requireCurrentClosedChangeRecovery(q *Request, taskID string, p db.Problem) error {
	changes, err := reviewConvergenceOwnedChanges(q, taskID)
	if err != nil {
		return err
	}
	for _, change := range changes {
		// Legacy Problems can retain the change key only in the Problem or question text.
		if problemMatchesClosedChange(q, p, change) {
			return fail(409, "The review-convergence decision already owns recovery for this closed change")
		}
	}
	return nil
}

func deferClosedChangeDecisionForReplan(q *Request, t db.Task) error {
	cause := taskRecoveryCause(t.ID, deliveryRecoveryCause)
	p, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := linkedRecoveryQuestion(q, p)
	if err != nil || row.ID == "" {
		return err
	}
	var decision workStallDecision
	if err := lenientDecode(row.Data, &decision); err != nil {
		return err
	}
	if decision.ClosedChange == nil {
		if isClosedChangeProblem(p, deliveryRecoveryCause) && isLegacyClosedChangeQuestion(row) {
			return problemClose(q, cause)
		}
		return nil
	}
	_, _, err = closedChangeReplan(q, t, decision.ClosedChange)
	if errors.Is(err, errTaskWaitingReviewReplan) {
		return problemClose(q, cause)
	}
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code == 409 {
		return nil
	}
	return err
}

// reconcileReviewConvergenceClosedChange runs under the task's lifecycle lock.
func reconcileReviewConvergenceClosedChange(q *Request, target deliveryRecoveryTarget, head string) (bool, error) {
	id, change := deref(target.worker.TaskID), target.key()
	owned, err := reviewConvergenceOwnsClosedChange(q, id, change)
	if err != nil || !owned {
		return owned, err
	}
	if err := closeSupersededClosedChangeProblemInTx(q, id, change); err != nil {
		return true, err
	}
	return true, auditDeliveryRecoverySkip(q, target, head, "review-convergence-restart")
}

func closeSupersededClosedChangeProblem(ctx context.Context, a *App, target deliveryRecoveryTarget) {
	id := deref(target.worker.TaskID)
	if id == "" {
		return
	}
	cause := taskRecoveryCause(id, deliveryRecoveryCause)
	var staleProblem bool
	var staleReopen *closedChangeRecord
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		if open, err := q.db().ProblemOpenGet(q.ctx(), cause); err == nil {
			staleProblem = problemMatchesClosedChange(q, open, target.key())
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if raw, err := q.db().DeliveryClosedDecisionRecord(q.ctx(), db.DeliveryClosedDecisionRecordParams{
			TaskTarget: "task:" + id, Change: target.key(),
		}); err == nil {
			var rec closedChangeRecord
			if json.Unmarshal(raw, &rec) == nil && rec.Action == closedActionReopen &&
				(rec.ReopenState == closedReopenPending || rec.ReopenState == closedReopenUnconfirmed) {
				staleReopen = &rec
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	}); err != nil || (!staleProblem && staleReopen == nil) {
		return
	}
	project := deref(target.worker.ProjectID)
	_ = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		if staleReopen != nil {
			rec := *staleReopen
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = "A newer published change has superseded this closed change"
			if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
				return err
			}
		}
		return closeSupersededClosedChangeProblemInTx(q, id, target.key())
	})
}

func closedChangeStartFreshLabel(baseBranch string) string {
	return "Start fresh from " + firstString(baseBranch, "main")
}

type closedChangeDecision struct {
	Change     string   `json:"change"`
	Provider   string   `json:"provider"`
	Host       string   `json:"host"`
	Repo       string   `json:"repo"`
	Number     string   `json:"number"`
	Branch     string   `json:"branch"`
	BaseBranch string   `json:"baseBranch"`
	Head       string   `json:"head"`
	ClosedAt   string   `json:"closedAt,omitempty"`
	URL        string   `json:"url,omitempty"`
	SessionID  string   `json:"sessionId,omitempty"`
	Actions    []string `json:"actions"`
}

type closedChangeRecord struct {
	Change      string `json:"change"`
	Provider    string `json:"provider,omitempty"`
	Host        string `json:"host,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Number      string `json:"number,omitempty"`
	Action      string `json:"action"`
	Abandoned   bool   `json:"abandoned,omitempty"`
	Reopened    bool   `json:"reopened,omitempty"`
	ReopenState string `json:"reopenState,omitempty"`
	ReopenError string `json:"reopenError,omitempty"`
	QuestionID  string `json:"questionId,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	Branch      string `json:"branch,omitempty"`
	BaseBranch  string `json:"baseBranch,omitempty"`
	Head        string `json:"head,omitempty"`
	URL         string `json:"url,omitempty"`
}

func deliveryCanReopen(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation) bool {
	if !o.branchPresent {
		return false
	}
	// GitHub and GitLab reopen endpoints do not support a conditional head SHA fence
	// (see docs/contracts/project-publishing.md), so Fleet leaves automated forge reopen
	// unavailable until a provider supports conditional head-fenced reopen.
	return q.app != nil && q.app.closedChangeReopen != nil
}

func closedChangeQuestionSpec(open db.Problem, target deliveryRecoveryTarget, o deliveryRecoveryObservation, head string, canReopen bool) ([]string, workStallDecision) {
	w := target.worker
	base := firstString(w.BaseBranch, "main")
	options := []string{closedChangeStartFreshLabel(base)}
	actions := []string{closedActionStartFresh}
	if canReopen {
		options = append(options, closedChangeReopen)
		actions = append(actions, closedActionReopen)
	}
	options = append(options, closedChangeCancel)
	actions = append(actions, closedActionCancel)
	return options, workStallDecision{
		ProblemID:       open.ID,
		Problem:         problemCode(open.Seq),
		Escalation:      "closed-change",
		DeliveryPremise: target.questionPremise(head),
		ClosedChange: &closedChangeDecision{
			Change:     target.key(),
			Provider:   target.ref.Provider,
			Host:       target.ref.Host,
			Repo:       target.ref.Slug,
			Number:     w.Number,
			Branch:     w.Branch,
			BaseBranch: base,
			Head:       head,
			ClosedAt:   rfc3339OrEmpty(o.closedAt),
			URL:        o.url,
			SessionID:  deref(w.SessionID),
			Actions:    actions,
		},
	}
}

func closedChangeAction(row db.Question, cc *closedChangeDecision, answer string) (string, error) {
	i := slices.Index(tgChoices(row.Options), answer)
	if i < 0 || i >= len(cc.Actions) {
		return "", fail(400, "Choose one of the listed closed-change actions")
	}
	return cc.Actions[i], nil
}

func isClosedChangeProblem(p db.Problem, kind string) bool {
	if kind != deliveryRecoveryCause {
		return false
	}
	var evidence struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(p.Data, &evidence) == nil && evidence.Code == string(deliveryClosed)
}

func isLegacyClosedChangeQuestion(row db.Question) bool {
	if row.State != db.QuestionStateOpen || row.Kind != db.QuestionKindOperatorDecision || deref(row.AskedBy) != "fleet" {
		return false
	}
	if len(tgChoices(row.Options)) != 0 {
		return false
	}
	var stall workStallDecision
	return lenientDecode(row.Data, &stall) == nil && stall.ClosedChange == nil
}

func replaceableClosedQuestion(open db.Problem, row db.Question, change string) bool {
	if isClosedChangeProblem(open, deliveryRecoveryCause) && isLegacyClosedChangeQuestion(row) {
		return true
	}
	var decision workStallDecision
	var evidence struct {
		Change string `json:"change"`
	}
	if lenientDecode(row.Data, &decision) != nil || !isDeliveryCancelDecision(row, decision) ||
		decision.ProblemID != open.ID || json.Unmarshal(open.Data, &evidence) != nil {
		return false
	}
	oldRepo, oldNumber, _ := strings.Cut(evidence.Change, "#")
	newRepo, newNumber, _ := strings.Cut(change, "#")
	old := workerNumber(oldNumber)
	return oldRepo == newRepo && old > 0 && old <= workerNumber(newNumber)
}

func replaceableClosedQuestionID(q *Request, taskID, change string) (string, error) {
	open, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(taskID, deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || open.QuestionID == nil {
		return "", err
	}
	existing, err := q.db().TaskQuestion(q.ctx(), *open.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if existing.State == db.QuestionStateOpen && replaceableClosedQuestion(open, existing, change) {
		return existing.ID, nil
	}
	return "", nil
}

func applyClosedChangeAnswer(q *Request, row db.Question, d workStallDecision, answer string) error {
	cc := d.ClosedChange
	action, err := closedChangeAction(row, cc, answer)
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil {
		return err
	}
	if p.State != "open" || deref(p.QuestionID) != row.ID {
		return fail(409, "The closed-change decision is no longer current")
	}
	tid := deref(row.TaskID)
	var reopenSid string
	if action == closedActionReopen {
		reopenSid = cc.SessionID
		if reopenSid == "" {
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &tid})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			reopenSid = deref(latest.SessionID)
		}
		if reopenSid == "" {
			return fail(409, "The closed change has no task session to continue")
		}
		// Match message admission lock order: session lock before task lock.
		if err := kitLock(q, "session:"+reopenSid); err != nil {
			return err
		}
	}
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), tid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		return err
	}
	t, err := checkClosedChangeAction(q, p, tid, cc, action, reopenSid, row.AskedAt)
	if err != nil {
		return err
	}
	if action == closedActionCancel {
		eligible, err := recoveryQuestionActions(q, row, d)
		if err != nil {
			return err
		}
		if !slices.Contains(eligible, action) {
			return fail(409, "This closed change no longer has an eligible recovery route")
		}
	}
	record := closedChangeRecord{
		Change:     cc.Change,
		Provider:   cc.Provider,
		Host:       cc.Host,
		Repo:       cc.Repo,
		Number:     cc.Number,
		Action:     action,
		Abandoned:  action == closedActionStartFresh,
		QuestionID: row.ID,
		SessionID:  firstString(reopenSid, cc.SessionID),
		Branch:     cc.Branch,
		BaseBranch: firstString(cc.BaseBranch, "main"),
		Head:       cc.Head,
		URL:        cc.URL,
	}
	if action == closedActionReopen {
		record.ReopenState = closedReopenPending
		if err := personLetsTaskGo(q, t.ID, t.ProjectID, "answer reopen"); err != nil {
			return err
		}
	}
	if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, record,
		auditExtra{ProjectID: t.ProjectID, Reason: answer}); err != nil {
		return err
	}
	switch action {
	case closedActionStartFresh:
		if err := startFreshClosedChangeTurn(q, t, row.ID, cc); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	case closedActionReopen:
		// Persist the reopen intent and close the Problem now; deliveryCIWorkerPoll
		// executes and verifies the forge reopen outside any DB transaction.
		return problemClose(q, p.Cause)
	case closedActionCancel:
		if err := cancelTask(q, t.ID); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	}
	return fail(409, "The closed-change action is unavailable")
}

func checkClosedChangeAction(q *Request, p db.Problem, tid string, cc *closedChangeDecision, action, reopenSid string, askedAt time.Time) (db.Task, error) {
	t, err := taskLoad(q, tid)
	if err != nil {
		return t, err
	}
	if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return t, fail(409, "The task is no longer open for this closed-change decision")
	}
	if err := requireCurrentClosedChangeRecovery(q, tid, p); err != nil {
		return t, err
	}
	if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
		newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
			Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
			Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
		})
		if err != nil {
			return t, err
		}
		if newer {
			return t, fail(409, supersededClosedQuestion)
		}
	}
	if superseded, err := closedChangeDecisionLinkedReplacement(q, t.ID, deref(t.ProjectID), cc, askedAt); err != nil {
		return t, err
	} else if superseded {
		return t, fail(409, supersededClosedQuestion)
	}
	if _, _, err := closedChangeReplan(q, t, cc); err != nil {
		return t, err
	}
	switch action {
	case closedActionStartFresh:
		_, _, err := closedChangeFreshRequest(q, t, "", cc)
		return t, err
	case closedActionReopen:
		if q.app == nil || q.app.closedChangeReopen == nil {
			return t, fail(409, "Fleet has no eligible provider operation to reopen this change")
		}
		if reopenSid == "" {
			reopenSid = cc.SessionID
		}
		return t, validateClosedChangeReopenSession(q, t, reopenSid)
	case closedActionCancel:
		_, err := taskRecoveryOperator(q, tid)
		return t, err
	}
	return t, fail(409, "The closed-change action is unavailable")
}

func validateClosedChangeReopenSession(q *Request, t db.Task, sid string) error {
	s, err := sessionByID(q, sid)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return fail(409, "The closed change's task session is unavailable")
		}
		return err
	}
	if s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) {
		return fail(409, "The closed change's task session can no longer continue")
	}
	ok, err := taskSessionAuthorized(q, &s)
	if err != nil {
		return err
	}
	if !ok {
		return fail(409, "The closed change's task session can no longer continue")
	}
	if busy, err := taskSessionBusy(q, s.ID); err != nil {
		return err
	} else if busy {
		return fail(409, "The task conversation already owns a turn")
	}
	return nil
}

func checkClosedChangeReopenReady(ctx context.Context, a *App, id string, cc *closedChangeDecision, questionID string, latestChange bool) (superseded, deferred bool, err error) {
	if !latestChange {
		return true, false, nil
	}
	err = a.store.Read(ctx, nil, func(q *Request) error {
		t, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
			return fail(409, "The task is no longer open for reopen")
		}
		if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
			newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
				Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
				Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
			})
			if err != nil {
				return err
			}
			if newer {
				superseded = true
				return nil
			}
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		answer, err := q.db().TaskQuestion(q.ctx(), questionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		defer carriesPerson(q, deref(answer.AnsweredBy))()
		if err := recoveryControlReadyFor(q, t, latest, prCIRecovery, "retry", false, false, ""); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Code == 409 {
				deferred = true
				return nil
			}
			return err
		}
		s, err := sessionMaybe(q, cc.SessionID)
		if err != nil {
			return err
		}
		if s == nil || s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) {
			return fail(409, "The closed change's task session can no longer continue")
		}
		ok, err := taskSessionAuthorized(q, s)
		if err != nil {
			return err
		}
		if !ok {
			return fail(409, "The closed change's task session director lost project access")
		}
		if busy, err := taskSessionBusy(q, s.ID); err != nil {
			return err
		} else if busy {
			return fail(409, "The task conversation already owns a turn")
		}
		return nil
	})
	return superseded, deferred, err
}

// runPendingClosedChangeReopen executes and verifies a pending forge reopen outside any
// database transaction, then commits the outcome and admits the continuation turn.
func runPendingClosedChangeReopen(ctx context.Context, a *App, target deliveryRecoveryTarget, rec closedChangeRecord, o deliveryRecoveryObservation, readErr error) error {
	id := deref(target.worker.TaskID)
	project := deref(target.worker.ProjectID)
	cc := closedChangeDecision{
		Change:     rec.Change,
		Provider:   firstString(rec.Provider, target.ref.Provider),
		Host:       firstString(rec.Host, target.ref.Host),
		Repo:       firstString(rec.Repo, target.ref.Slug),
		Number:     firstString(rec.Number, target.worker.Number),
		Branch:     firstString(rec.Branch, target.worker.Branch),
		BaseBranch: firstString(rec.BaseBranch, target.worker.BaseBranch, "main"),
		Head:       firstString(rec.Head, target.worker.Head),
		URL:        firstString(rec.URL, o.url),
		SessionID:  firstString(rec.SessionID, deref(target.worker.SessionID)),
	}
	superseded, deferred, reopenErr := checkClosedChangeReopenReady(ctx, a, id, &cc, rec.QuestionID, target.latestChange)
	if deferred {
		return nil
	}
	if superseded {
		return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = "A newer published change has superseded this closed change"
			if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
				return err
			}
			return closeSupersededClosedChangeProblemInTx(q, id, target.key())
		})
	}
	keepPending := false
	unconfirmed := false
	if reopenErr == nil {
		switch {
		case readErr != nil:
			reopenErr = readErr
			if isDefinitiveForge4xx(readErr) {
				// Definite 4xx (such as 400/404/422): terminal refusal, not transient.
			} else if rec.ReopenState == closedReopenUnconfirmed {
				unconfirmed = true
			} else {
				keepPending = true
			}
		case o.merged:
			return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				rec.ReopenState = closedReopenReopened
				if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				return closeDeliveryProblemForChange(q, id, target.key())
			})
		case cc.Head != "" && o.head != cc.Head:
			reopenErr = fmt.Errorf("closed change head moved from %s to %s before reopen", cc.Head, o.head)
		case !o.closed:
			// Already open on the approved head (including after an unconfirmed reopen write).
		case rec.ReopenState == closedReopenUnconfirmed:
			// Fresh read confirms the change is still closed; do not replay the mutation blindly.
			reopenErr = errors.New("forge did not reopen the closed change after an unconfirmed write")
		case !o.branchPresent && o.branchErr != nil:
			reopenErr = o.branchErr
			if !isDefinitiveForge4xx(o.branchErr) {
				keepPending = true
			}
		case !o.branchPresent:
			reopenErr = errors.New("source branch is no longer present on the forge")
		default:
			reopenErr = reopenClosedChangeOnForge(ctx, a, project, id, &cc, rec.QuestionID, target.latestChange)
			if errors.Is(reopenErr, errClosedReopenDeferred) {
				return nil
			}
			if errors.Is(reopenErr, errClosedReopenSuperseded) {
				return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
						return err
					}
					rec.ReopenState = closedReopenFailed
					rec.ReopenError = "A newer published change has superseded this closed change"
					if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
						return err
					}
					return closeSupersededClosedChangeProblemInTx(q, id, target.key())
				})
			}
			var unc closedReopenUnconfirmedErr
			var pend closedReopenPendingErr
			if errors.As(reopenErr, &unc) {
				unconfirmed = true
			} else if errors.As(reopenErr, &pend) {
				keepPending = true
			}
		}
	}
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if cc.SessionID != "" && reopenErr == nil {
			if err := kitLock(q, "session:"+cc.SessionID); err != nil {
				return err
			}
		}
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) || err == nil && (t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
			return nil
		}
		if err != nil {
			return err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if reopenErr != nil {
			if keepPending {
				rec.ReopenState = closedReopenPending
				rec.ReopenError = reopenErr.Error()
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()})
			}
			if unconfirmed {
				rec.ReopenState = closedReopenUnconfirmed
				rec.ReopenError = reopenErr.Error()
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()})
			}
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = reopenErr.Error()
			if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()}); err != nil {
				return err
			}
			return deliveryRecoveryProblemWith(q, t, target, latest, o, deliveryClosed, "The forge refused to reopen the closed change: "+reopenErr.Error())
		}
		if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
			newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
				Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
				Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
			})
			if err != nil {
				return err
			}
			if newer {
				rec.ReopenState = closedReopenFailed
				rec.ReopenError = "A newer published change has superseded this closed change"
				if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: rec.ReopenError}); err != nil {
					return err
				}
				return closeSupersededClosedChangeProblemInTx(q, t.ID, target.key())
			}
		}
		answer, err := q.db().TaskQuestion(q.ctx(), rec.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		defer carriesPerson(q, deref(answer.AnsweredBy))()
		if err := recoveryControlReadyFor(q, t, latest, prCIRecovery, "retry", true, false, ""); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Code == 409 {
				// A blocker opened while the reopen was in flight: record unconfirmed so the next poll
				// reconciles the already-open change once the blocker clears without replaying PUT.
				rec.ReopenState = closedReopenUnconfirmed
				rec.ReopenError = he.Msg
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: he.Msg})
			}
			return err
		}
		rec.ReopenState = closedReopenReopened
		rec.Reopened = true
		if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
		}
		if err := reopenClosedChangeTurn(q, t, rec.QuestionID, cc.SessionID, &cc); err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code < 500 {
				return deliveryRecoveryProblemWith(q, t, target, latest, o, deliveryCustody, refusal.Msg)
			}
			return err
		}
		return closeDeliveryProblemForChange(q, t.ID, target.key())
	})
}

var (
	errClosedReopenSuperseded = errors.New("closed change superseded before reopen")
	errClosedReopenDeferred   = errors.New("closed change reopen deferred by task blocker")
)

func reopenClosedChangeOnForge(ctx context.Context, a *App, project, taskID string, cc *closedChangeDecision, questionID string, latestChange bool) error {
	if a != nil && a.closedChangeReopen != nil {
		sup, def, err := checkClosedChangeReopenReady(ctx, a, taskID, cc, questionID, latestChange)
		if def {
			return errClosedReopenDeferred
		}
		if sup {
			return errClosedReopenSuperseded
		}
		if err != nil {
			return err
		}
		return a.closedChangeReopen(ctx, project, *cc)
	}
	return errors.New("this forge does not support conditional head-fenced reopening of a closed change")
}

func closedChangeFreshRequest(q *Request, t db.Task, questionID string, cc *closedChangeDecision) (contract.SessionStartRequest, *Person, error) {
	var empty contract.SessionStartRequest
	pid := deref(t.ProjectID)
	if pid == "" {
		return empty, nil, fail(409, "The task has no project")
	}
	if cc.Repo != "" {
		foundRepo := false
		for _, repo := range projectRepoSpecs(q, pid) {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok &&
				(cc.Provider == "" || ref.Provider == cc.Provider) &&
				(cc.Host == "" || strings.EqualFold(ref.Host, cc.Host)) &&
				strings.EqualFold(ref.Slug, cc.Repo) {
				foundRepo = true
				break
			}
		}
		if !foundRepo {
			return empty, nil, fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	director, err := resolveClosedChangeDirector(q, t, pid)
	if err != nil {
		return empty, nil, err
	}
	base := firstString(cc.BaseBranch, "main")
	changeLabel := firstString(cc.URL, cc.Change)
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s: %s\n", firstString(deref(t.Code), t.ID), t.Title)
	if s := strings.TrimSpace(deref(t.ExpectedOutcome)); s != "" {
		fmt.Fprintf(&b, "\nExpected outcome:\n%s\n", s)
	}
	fmt.Fprintf(&b, "\nThe previous change %s was closed without merge and recorded as abandoned (do not reopen it). Start fresh from %s on a new branch and deliver the current expected outcome under the project rules.",
		changeLabel, base)
	text := b.String()
	reqID := "delivery-closed:start-fresh:" + questionID
	r := contract.SessionStartRequest{
		ProjectId: &pid,
		TaskId:    &t.ID,
		RequestId: &reqID,
		Text:      &text,
	}
	profileID := presetSettingsOf(projectSettingsOf(q, pid)).Roles["worker"]
	if profileID != "" {
		role := "worker"
		r.Role = &role
	} else {
		prevID := cc.SessionID
		if prevID == "" {
			if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID}); err == nil {
				prevID = deref(latest.SessionID)
			}
		}
		if prevID == "" {
			return empty, nil, fail(409, "The project has no configured worker role and no previous session profile")
		}
		prev, err := sessionMaybe(q, prevID)
		if err != nil {
			return empty, nil, err
		}
		if prev == nil {
			return empty, nil, fail(409, "The previous task session is unavailable")
		}
		profile, _ := prev.profile()
		if profile.ID == "" {
			return empty, nil, fail(409, "The previous task session has no worker profile")
		}
		access := contract.SessionAccessWrite
		branch := true
		profileID = profile.ID
		r.ProfileId, r.Access, r.Branch = &profileID, &access, &branch
	}
	if _, err := readTrustedProfile(q, profileID); err != nil {
		return empty, nil, err
	}
	return r, director, nil
}

// Only a decision for the exact confirmed closed change can take over a stopped replan.
func closedChangeReplan(q *Request, t db.Task, cc *closedChangeDecision) (db.Problem, reviewReplan, error) {
	if deref(t.WaitReason) != awaitingReviewReplan {
		return db.Problem{}, reviewReplan{}, nil
	}
	p, replan, err := reviewReplanLoad(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return p, replan, err
	}
	rc := replan.Change
	if rc.AppliedAction == reviewConvergenceCancel {
		return p, replan, fail(409, "The owner chose to cancel this task after review replan")
	}
	if p.State != "open" || replan.AppliedAt == nil || replan.Finished || replan.Escalated || rc.ClosePending || rc.CloseError == "" ||
		rc.PRProvider != cc.Provider || !strings.EqualFold(rc.PRHost, cc.Host) || !strings.EqualFold(rc.PRRepo, cc.Repo) ||
		rc.PRNumber != workerNumber(cc.Number) || rc.PRBranch != cc.Branch || rc.PRHead != cc.Head || !contract.ValidPublishingSHA(cc.Head) {
		return p, replan, errTaskWaitingReviewReplan
	}
	if blocked, err := openDependency(q, t.ID); err != nil {
		return p, replan, err
	} else if blocked {
		return p, replan, fail(409, "The task has an open blocking dependency")
	}
	if active, err := q.db().TaskReviewReplanActiveWork(q.ctx(), &t.ID); err != nil {
		return p, replan, err
	} else if active {
		return p, replan, fail(409, "The task still has active work")
	}
	return p, replan, nil
}

func startFreshClosedChangeTurn(q *Request, t db.Task, questionID string, cc *closedChangeDecision) error {
	r, director, err := closedChangeFreshRequest(q, t, questionID, cc)
	if err != nil {
		return err
	}
	replanProblem, replan, err := closedChangeReplan(q, t, cc)
	if err != nil {
		return err
	}
	if replanProblem.ID != "" {
		sub := *q
		sub.reviewReplanTask = t.ID
		q = &sub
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
		s.StartBaseBranch = firstString(cc.BaseBranch, "main")
		if cc.Provider != "" && cc.Host != "" && cc.Repo != "" {
			s.StartRepo = cc.Provider + ":" + cc.Host + "/" + cc.Repo
		} else {
			s.StartRepo = cc.Repo
		}
		if err := sessionPut(q, &s); err != nil {
			return err
		}
	}
	if err := fenceFreshWriterPublishing(q, deref(t.ProjectID), t.ID); err != nil {
		return err
	}
	if deref(t.WaitReason) != "" {
		if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID}); err != nil {
			return err
		}
	}
	if replanProblem.ID != "" {
		return reviewReplanFinish(q, replanProblem, &replan)
	}
	return nil
}

func resolveClosedChangeDirector(q *Request, t db.Task, pid string) (*Person, error) {
	candidates := []string{deref(t.DirectedBy)}
	if q.person != nil {
		candidates = append(candidates, q.person.Email)
	}
	candidates = append(candidates, ownerEmailOf(q.app))
	for _, email := range candidates {
		if email == "" {
			continue
		}
		p, err := resolvePersonLive(q, email)
		if err != nil {
			continue
		}
		if mayWriteProject(p) && mayAccessProjectID(p, pid) {
			return p, nil
		}
	}
	return nil, fail(403, "No eligible director with project write access can start a fresh worker turn")
}

func reopenClosedChangeTurn(q *Request, t db.Task, questionID, sid string, cc *closedChangeDecision) error {
	s, err := sessionLocked(q, sid)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return fail(409, "The closed change's task session is unavailable")
		}
		return err
	}
	if s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) || s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil {
		return fail(409, "The closed change's task session can no longer continue")
	}
	base := firstString(cc.BaseBranch, "main")
	changeLabel := firstString(cc.URL, cc.Change)
	input := fmt.Sprintf("Operator reopened the closed change %s on branch %s targeting %s. Read current forge status, preserve existing work, and complete review and merge under the project publishing policy.",
		changeLabel, cc.Branch, base)
	defer sendsPersonDecision(q)()
	run, err := submitTaskContinuation(q, &s, "delivery-closed:reopen:"+questionID, input, fleetFor(q, fleetDelivery))
	if err != nil {
		return err
	}
	if run == nil {
		return fail(409, "The task conversation already owns a turn")
	}
	wakeDispatchAfter(q)
	return nil
}

// linkedReplacementOfClosed is the single predicate for linked-task supersession of a closed
// managed change (docs/contracts/task-lifecycle.md#recovery-and-reconciliation).
// Closure = exact request, branch, forge head and forge closure time. Pre-rollout cards that
// did not record closedAt supply askedBefore instead. Absent or unparseable fields prove nothing.
func linkedReplacementOfClosed(q *Request, taskID, project string, ref contract.RepoRef, number int64, branch, head string, closedAt, askedBefore time.Time) (bool, error) {
	if taskID == "" || project == "" || ref.Provider == "" || ref.Host == "" || ref.Slug == "" ||
		number <= 0 || branch == "" || head == "" || (closedAt.IsZero() && askedBefore.IsZero()) {
		return false, nil
	}
	return q.db().DeliveryLinkedReplacement(q.ctx(), db.DeliveryLinkedReplacementParams{
		TaskID: taskID, ProjectID: project, Host: ref.Host, Repo: ref.Slug, Provider: ref.Provider,
		Number: number, SourceRef: branch, HeadSha: head,
		ClosedAt:    pgtype.Timestamptz{Time: closedAt, Valid: !closedAt.IsZero()},
		AskedBefore: pgtype.Timestamptz{Time: askedBefore, Valid: closedAt.IsZero()},
	})
}

func closedChangeDecisionLinkedReplacement(q *Request, taskID, project string, cc *closedChangeDecision, askedAt time.Time) (bool, error) {
	if cc == nil {
		return false, nil
	}
	var closedAt, askedBefore time.Time
	if cc.ClosedAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, cc.ClosedAt)
		if err != nil || parsed.IsZero() {
			return false, nil
		}
		closedAt = parsed
	} else {
		askedBefore = askedAt
	}
	ref := contract.RepoRef{Provider: cc.Provider, Host: cc.Host, Slug: cc.Repo}
	return linkedReplacementOfClosed(q, taskID, project, ref, workerNumber(cc.Number), cc.Branch, cc.Head, closedAt, askedBefore)
}

func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
