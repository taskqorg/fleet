package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	defaultTaskRunBudget = 15
	maxTaskRunBudget     = int64(1<<53 - 1) // exact IEEE-754 / JSON safe integer bound preserved by openObject
	taskRunBudgetSource  = "task-run-budget"
)

func taskRunBudgetCause(taskID string) string {
	return "task-run-budget:" + taskID
}

func taskRunBudgetMessage(count int64) string {
	return fmt.Sprintf("%s (%d runs)", taskRunBudgetReached, count)
}

const taskRunBudgetReached = "run budget reached"

// taskRunBudgetRefusal: err is the admission refusal of a task at its run budget (a 409 from taskRunBudgetCheck).
func taskRunBudgetRefusal(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code == 409 && strings.HasPrefix(he.Msg, taskRunBudgetReached)
}

// parseTaskRunBudget parses taskRunBudget as a non-negative whole number in any valid JSON number form
// (including 2.0, 2e0, 1.5e1). 0 disables the budget.
func parseTaskRunBudget(raw json.RawMessage) (int64, bool) {
	if jsType(raw) != "number" {
		return 0, false
	}
	s := strings.TrimSpace(string(raw))
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() {
		return 0, false
	}
	n := r.Num()
	if n.Sign() < 0 || !n.IsInt64() {
		return 0, false
	}
	v := n.Int64()
	if v > maxTaskRunBudget {
		return 0, false
	}
	return v, true
}

func projectTaskRunBudget(q *Request, projectID string) int64 {
	if projectID == "" {
		return defaultTaskRunBudget
	}
	return taskRunBudgetFromSettings(projectSettingsOf(q, projectID))
}

func taskRunBudgetFromSettings(settings rawObject) int64 {
	raw, ok := settings["taskRunBudget"]
	if !ok {
		return defaultTaskRunBudget
	}
	v, valid := parseTaskRunBudget(raw)
	if !valid {
		return defaultTaskRunBudget
	}
	return v
}

type taskRunBudgetPending struct {
	task     db.Task
	count    int64
	budget   int64
	approval *singleRunApproval // set when a recorded single-run decision admits this run at the budget
	progress *taskProgressAdmission
}

type taskRunBudgetAudit struct {
	ExecutionID string `json:"executionId"`
	Count       int64  `json:"count"`
	Budget      int64  `json:"budget"`
}

type taskRunBudgetProblemData struct {
	TaskID      string                 `json:"taskId"`
	TaskCode    string                 `json:"taskCode,omitempty"`
	ExecutionID string                 `json:"executionId"`
	Count       int64                  `json:"count"`
	Budget      int64                  `json:"budget"`
	Kinds       []taskRunBudgetKind    `json:"kinds,omitempty"`
	Proposal    *taskRunBudgetProposal `json:"proposal,omitempty"`
}

// taskRunBudgetKind: runs of one kind with the priced spend observed in one currency. Runs without a
// priced spend row are counted as unpriced, never as zero spend.
type taskRunBudgetKind struct {
	Kind     string   `json:"kind"`
	Runs     int64    `json:"runs"`
	Currency string   `json:"currency,omitempty"`
	Spend    *float64 `json:"spend,omitempty"`
	Unpriced int64    `json:"unpriced"`
}

// taskRunBudgetProposal describes remaining choices when no progress admission is available.
type taskRunBudgetProposal struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// taskRunBudgetProposalFor builds the owner question for a task stopped at count runs.
func taskRunBudgetProposalFor(t db.Task, count, budget int64) *taskRunBudgetProposal {
	return &taskRunBudgetProposal{Kind: "question", Text: fmt.Sprintf(
		"%s stopped at %d runs (budget %d, a hard stop without qualifying delivery progress: narrowing, Continue, a replan or restart_replan add no runs). 1. Finish outside Fleet: plus: the work is finished from the retained branch; minus: manual work. 2. Allow one writer turn (your own answer only): plus: one more Fleet run; minus: more spend, one run only. 3. Cancel: plus: no more spend; minus: the task stays unfinished. Recommended: finish outside Fleet.",
		taskReference(t.ID, t.Code), count, budget)}
}

// taskRunBudgetCount: every counted agent_run of the task over its lifetime. Nothing resets the count, except that a
// released slot (a run cancelled as superseded before any handout, TaskAgentRunCount) is not counted. An automatic
// admission (withReleased) still counts it, so cancelled automatic turns never take a returned slot from the
// ordinary writer reply. The command history of an execution can have no project: read unscoped.
func taskRunBudgetCount(q *Request, taskID string, withReleased bool) (int64, error) {
	name := "task.budget.count-live"
	if withReleased {
		name = "task.budget.count-automatic"
	}
	span := startCIAdmissionSpan(q.ctx(), name)
	count, err := unscoped(q, func() (int64, error) {
		return q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: taskID, WithReleased: withReleased})
	})
	span.End(nil) // timing only: no error data in the span
	return count, err
}

// automaticTurn: the turn is generated by Fleet (a wake, recovery, delivery verification or other automation), not an
// owner or writer message and not the reply to an owner decision. Read from provenance, never from the request id:
// callers choose ids of their own and queued wakes fold into `fold:<id>`.
func automaticTurn(prov *agentProvenance) bool {
	return prov != nil && !prov.Reply && (prov.AutomationSource != "" || prov.SentBy == "Fleet")
}

// taskRunBudgetCheck enforces the per-task agent_run budget under the task row lock before a new
// task-bound agent_run is admitted. Bot turns are outside it; a pipeline agent step is gated through
// the task of its pipeline run.
func taskRunBudgetCheck(q *Request, s *agentSession, taskID string, automatic bool) (*taskRunBudgetPending, error) {
	if s.BotID != "" {
		return nil, nil
	}
	if taskID == "" {
		taskID = s.ReviewTaskID
	}
	if taskID == "" && s.ReviewHead != "" && s.ProjectID != "" {
		if id, writer, _ := resolveSessionStartReviewTask(q, "", "", s.ProjectID, s.CreatedByExecutionID, s.CreatedBySessionID); writer != "" {
			taskID = id
		}
	}
	if taskID == "" && s.PipelineRunID != "" {
		id, err := q.db().PipelineRunTaskID(q.ctx(), s.PipelineRunID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		taskID = deref(id)
	}
	if taskID == "" {
		return nil, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return nil, err
	}
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return taskRunBudgetAdmission(q, s, t, automatic)
}

// taskRunBudgetAdmission is the read-only admission rule: the run is admitted under the budget, admitted at it by a
// recorded single-run approval, or refused 409. The apply path (taskRunBudgetCheck, under the task row lock) and
// the recovery eligibility preview share it.
func taskRunBudgetAdmission(q *Request, s *agentSession, t db.Task, automatic bool) (*taskRunBudgetPending, error) {
	budget := projectTaskRunBudget(q, firstString(deref(t.ProjectID), s.ProjectID))
	if budget <= 0 {
		if q.budgetReview != nil {
			return nil, fail(409, "The run budget no longer needs this review approval")
		}
		return nil, nil
	}
	count, err := taskRunBudgetCount(q, t.ID, false) // the live count: the stop's records never read the automatic one
	if err != nil {
		return nil, err
	}
	gate := count
	if automatic {
		if gate, err = taskRunBudgetCount(q, t.ID, true); err != nil {
			return nil, err
		}
	}
	if q.budgetReview != nil {
		if err := checkBudgetReviewAdmission(q, s, t); err != nil {
			return nil, err
		}
		if count < budget {
			return nil, fail(409, "The run budget no longer needs this review approval")
		}
	}
	if gate >= budget {
		if count < budget { // a released slot is held for the ordinary reply: no automatic turn takes it, approval or not
			return nil, fail(409, taskRunBudgetMessage(gate))
		}
		var approval *singleRunApproval
		var err error
		if q.budgetReview == nil || q.budgetReview.Progress == nil {
			approval, err = findSingleRunApproval(q, s, t, automatic)
		}
		if err != nil {
			return nil, err
		}
		if approval == nil {
			if q.budgetReview != nil && q.budgetReview.Progress == nil {
				return nil, fail(409, taskRunBudgetMessage(gate))
			}
			progress, err := taskProgressReviewAdmission(q, s, t)
			if err != nil {
				var pending *progressObservationPending
				if errors.As(err, &pending) {
					return nil, fmt.Errorf("%w: %w", fail(409, taskRunBudgetMessage(gate)), err)
				}
				return nil, err
			}
			if progress == nil {
				return nil, fail(409, taskRunBudgetMessage(gate))
			}
			return &taskRunBudgetPending{task: t, count: count, budget: budget, progress: progress}, nil
		}
		return &taskRunBudgetPending{task: t, count: count, budget: budget, approval: approval}, nil
	}
	return &taskRunBudgetPending{task: t, count: count, budget: budget}, nil
}

// taskProgressAdmission records one use of an independently observable delivery milestone.
// The task lifecycle row lock serializes admission and the audit is committed with the run.
type taskProgressAdmission struct {
	Kind        string `json:"kind"`
	Head        string `json:"head"`
	Evidence    string `json:"evidence,omitempty"`
	ExecutionID string `json:"executionId,omitempty"`
	Count       int64  `json:"count"`
	Budget      int64  `json:"budget"`
	binding     progressObservationPending
}

func (p *taskProgressAdmission) matchesReview(binding progressObservationPending) bool {
	return p != nil && p.Kind == "review" && p.binding == binding
}

// taskProgressInput preserves the original message and names the milestone that admitted this turn.
func taskProgressInput(input string, progress *taskProgressAdmission) string {
	if progress == nil {
		return input
	}
	action := ""
	switch progress.Kind {
	case "writer-request-review":
		action = "The current published or authorized head needs an independent review. Reconcile publication and request review of this head using the normal tools and permissions."
	case "writer":
		action = "A stored passing independent review is available for this head. Read the review and continue the normal delivery of this head."
	case "review":
		action = "Review this exact head independently using the normal review and publishing rules."
	default:
		return input
	}
	return input + "\n\n[Fleet delivery progress] Head " + progress.Head + ". " + action
}

// progressFreshOpenDelivery only inspects an already completed delivery read; it
// never performs provider I/O while admission holds GLOBAL. Unknown is refused.
func progressFreshOpenDelivery(project string, pr db.TaskLatestPublishedPRRow, now time.Time) bool {
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	match := false
	for _, repo := range deliveryLast.repos {
		if repo == nil || repo.problem != "" || !slices.Contains(repo.projects, project) {
			continue
		}
		start := repo.ci.OpenListStartedAt
		if start.IsZero() || now.Before(start) || now.Sub(start) > reviewLiveMaxAge {
			continue
		}
		for _, it := range repo.items {
			if !strings.EqualFold(deref(it.Provider), pr.Provider) ||
				!strings.EqualFold(deref(it.Host), pr.Host) || !strings.EqualFold(it.Repo, pr.Repo) || it.Number != pr.Number {
				continue
			}
			if deref(it.Branch) != pr.Branch || !strings.EqualFold(deref(it.HeadSha), pr.HeadSha) || !openRecoveryDeliveryStage(it.Stage) {
				return false
			}
			match = true
		}
	}
	return match
}

func taskProgressReviewAdmission(q *Request, s *agentSession, t db.Task) (*taskProgressAdmission, error) {
	// Bound the automatic extension so a stream of changing heads cannot run indefinitely.
	const maxProgressTurns = 4
	if t.State == db.TaskStatePaused || t.HeldBy != nil {
		return nil, nil // a pause or Hold keeps its authority
	}
	if t.TombstonedAt != nil || t.State == db.TaskStateCompleted || t.State == db.TaskStateCancelled || t.State == db.TaskStateFailed {
		return nil, nil // only an open task continues
	}
	used, err := q.db().TaskAutomaticProgressSpends(q.ctx(), t.ID)
	if err != nil || used >= maxProgressTurns {
		return nil, err
	}
	project := firstString(deref(t.ProjectID), s.ProjectID)
	pr, open, err := liveReviewConvergencePR(q, t.ID, project)
	if err != nil || !open {
		return nil, err
	}
	head := strings.ToLower(pr.HeadSha)
	// Observed status can include an external push. Only a head backed by the retained
	// managed publish receipt is evidence of this writer's progress.
	receipt, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	if receipt.SourceExecutionID != pr.SourceExecutionID {
		return nil, nil
	}
	publishedBy, err := q.db().ExecutionByID(q.ctx(), pr.SourceExecutionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	author := deref(publishedBy.SessionID)
	if author == "" || deref(publishedBy.TaskID) != t.ID {
		return nil, nil
	}
	missingReceipt := !strings.EqualFold(receipt.HeadSha, head)
	if missingReceipt {
		authorized, authErr := q.db().TaskProgressAuthorizedHead(q.ctx(), db.TaskProgressAuthorizedHeadParams{TaskID: t.ID, WriterSessionID: author, Branch: pr.Branch, HeadSha: head, Number: strconv.FormatInt(pr.Number, 10), Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo})
		if authErr != nil || !authorized {
			return nil, authErr
		}
	}
	if !contract.ValidPublishingSHA(head) {
		return nil, nil
	}
	declined, err := q.db().TaskProgressOwnerDeclined(q.ctx(), db.TaskProgressOwnerDeclinedParams{TaskID: t.ID, HeadSha: head, Number: strconv.FormatInt(pr.Number, 10), Repo: pr.Repo, Branch: pr.Branch, Provider: pr.Provider, Host: pr.Host})
	if err != nil || declined {
		return nil, err
	}
	// The existing publishing fence: a session superseded by a fresh writer is not the current author.
	superseded, err := q.db().SessionPublishingSuperseded(q.ctx(), db.SessionPublishingSupersededParams{TaskID: t.ID, ProjectID: project, SessionID: author})
	if err != nil || superseded {
		return nil, err
	}
	kind, evidence := "review", ""
	if isSingleRunReviewSession(q, s, project) {
		if missingReceipt || deref(publishedBy.ProjectID) != project {
			return nil, nil
		}
		if !strings.EqualFold(s.ReviewHead, head) || s.CreatedBySessionID != author {
			return nil, nil
		}
		n, lookupErr := q.db().TaskProgressExistingReview(q.ctx(), db.TaskProgressExistingReviewParams{ProjectID: project, TaskID: t.ID, Head: head})
		if lookupErr != nil || n != 0 {
			return nil, lookupErr
		}
		evidence = "published-head:" + head + " reviewer-checkout:" + strings.ToLower(s.ReviewHead)
	} else {
		if s.ID != author || s.PipelineRunID != "" {
			return nil, nil
		}
		passes, err := q.db().TaskProgressReviewResult(q.ctx(), db.TaskProgressReviewResultParams{
			TaskID: t.ID, ProjectID: project, WriterSessionID: s.ID, Head: head,
		})
		if err != nil {
			return nil, err
		}
		if len(passes) == 0 {
			kind = "writer-request-review"
			n, lookupErr := q.db().TaskProgressExistingReview(q.ctx(), db.TaskProgressExistingReviewParams{
				ProjectID: project, TaskID: t.ID, Head: head,
			})
			if lookupErr != nil || n != 0 {
				return nil, lookupErr
			}
			evidence = "published-head:" + head
			if missingReceipt {
				evidence = "authorized-head:" + head
			}
		} else {
			kind = "writer"
			// Any stored Pass that meets the ordinary independent-review eligibility admits the continuation; the query
			// binds each reviewer's checkout to the head.
			for _, id := range passes {
				if reviewConvergencePassEligible(q, pr, id, head) {
					evidence = "review-execution:" + id + " head:" + head + " reviewer-checkout:" + head
					break
				}
			}
			if evidence == "" {
				return nil, nil
			}
		}
		if missingReceipt && kind != "writer-request-review" {
			return nil, nil
		}
	}
	n, err := q.db().TaskAutomaticProgressSpent(q.ctx(), db.TaskAutomaticProgressSpentParams{TaskID: t.ID, Kind: kind, Head: head})
	if err != nil || n != 0 {
		return nil, err
	}
	binding := progressBindingFor(t.ID, project, author, pr)
	if q.budgetReview != nil && q.budgetReview.Progress != nil && binding != *q.budgetReview.Progress {
		return nil, fail(409, "The retained review request no longer matches the published change")
	}
	if !progressFreshOpenDelivery(project, pr, time.Now()) {
		if kind == "review" {
			return nil, &binding
		}
		return nil, nil
	}
	return &taskProgressAdmission{Kind: kind, Head: head, Evidence: evidence, binding: binding}, nil
}

const (
	singleRunWriterAnswer = "Allow one writer turn"
	singleRunReviewAnswer = "Allow one exact-head review"
	singleRunAuditField   = "run-budget-single-run"
)

type singleRunApproval struct {
	QuestionID   string `json:"questionId"`
	QuestionCode string `json:"questionCode,omitempty"`
	Answer       string `json:"answer"`
	SessionID    string `json:"sessionId"`
	Head         string `json:"head,omitempty"`
	ExecutionID  string `json:"executionId,omitempty"`
	Count        int64  `json:"count"`
	Budget       int64  `json:"budget"`
}

var (
	singleRunHexToken       = regexp.MustCompile(`(?i)\b([0-9a-f]{7,40})\b`)
	singleRunExcludedClause = regexp.MustCompile(`(?i)\b(?:superseded|excluded)\b`)
)

// isSingleRunReviewSession is the single predicate classifying a session as a review run for single-run
// approval matching: reviewer role, review task, review head, review choice, or a reviewer profile
// (standard reviewer profile or the project's mapped roles.reviewer profile).
func isSingleRunReviewSession(q *Request, s *agentSession, projectID string) bool {
	if s.Role == "reviewer" || s.ReviewTaskID != "" || s.ReviewHead != "" || s.ReviewChoice != "" {
		return true
	}
	if prof, ok := profileOf(s.AgentConfig); ok && prof.ID != "" {
		if standardReviewChoice(prof.ID) != "" {
			return true
		}
		if projectID != "" && presetSettingsOf(projectSettingsOf(q, projectID)).Roles["reviewer"] == prof.ID {
			return true
		}
	}
	return false
}

// singleRunTextNamesHead reports whether text contains a standalone 7-40 character hex prefix of head
// outside clauses marked superseded or excluded. Short prefixes (< 40 chars) must include at least one
// hex letter (a-f) so pure-decimal build counters or dates never match.
func singleRunTextNamesHead(text, head string) bool {
	head = strings.ToLower(head)
	if !contract.ValidPublishingSHA(head) {
		return false
	}
	clauses := strings.FieldsFunc(text, func(r rune) bool { return r == '.' || r == ';' || r == '\n' })
	for _, clause := range clauses {
		if singleRunExcludedClause.MatchString(clause) {
			continue
		}
		for _, m := range singleRunHexToken.FindAllStringSubmatch(strings.ToLower(clause), -1) {
			tok := m[1]
			if len(tok) < 40 && !strings.ContainsAny(tok, "abcdef") {
				continue
			}
			if strings.HasPrefix(head, tok) {
				return true
			}
		}
	}
	return false
}

// findSingleRunApproval finds the oldest answered, unconsumed authority decision of this task that approves
// exactly this admission: one writer turn for a non-review run, or one review of the task's current open
// linked PR/MR head when the decision text contains a 7-40 character hex prefix of that head as a token.
// The decision must be addressed to the Fleet owner and answered by the owner personally (singleRunOwnerAnswer);
// it is spent by the admission that uses it. The admitted run is counted in the lifetime count.
func findSingleRunApproval(q *Request, s *agentSession, t db.Task, automatic bool) (*singleRunApproval, error) {
	projectID := firstString(deref(t.ProjectID), s.ProjectID)
	review := isSingleRunReviewSession(q, s, projectID)
	want := singleRunWriterAnswer
	head := ""
	if review {
		want = singleRunReviewAnswer
		head = strings.ToLower(s.ReviewHead)
		if !contract.ValidPublishingSHA(head) {
			return nil, nil
		}
		pr, open, err := liveReviewConvergencePR(q, t.ID, projectID)
		if err != nil {
			return nil, err
		}
		if !open || !contract.ValidPublishingSHA(strings.ToLower(pr.HeadSha)) || strings.ToLower(pr.HeadSha) != head {
			return nil, nil
		}
	}
	rows, err := unscoped(q, func() ([]db.Question, error) {
		return q.db().TaskSingleRunApprovals(q.ctx(), db.TaskSingleRunApprovalsParams{TaskID: t.ID, WithReleased: automatic})
	})
	if err != nil {
		return nil, err
	}
	owner := ownerEmail(q)
	for _, row := range rows {
		if q.budgetReview != nil && row.ID != q.budgetReview.QuestionID {
			continue
		}
		if deref(row.Answer) != want || row.AnsweredAt == nil || owner == "" || deref(row.AddressedTo) != owner ||
			deref(row.ProjectID) != deref(t.ProjectID) {
			continue
		}
		if approver := q.peopleSnapshot().person(deref(row.AnsweredBy)); approver == nil || !approver.Owner || approver.machine() ||
			deref(row.AnsweredBy) != owner {
			continue
		}
		var options []string
		_ = json.Unmarshal(row.Options, &options)
		if !slices.Contains(options, want) {
			continue
		}
		if review && !singleRunTextNamesHead(row.Text, head) {
			continue
		}
		return &singleRunApproval{QuestionID: row.ID, QuestionCode: deref(row.Code), Answer: want,
			SessionID: s.ID, Head: head}, nil
	}
	return nil, nil
}

const singleRunOwnerAnswerField = "run-budget-owner-answer"

// singleRunOwnerAnswer reports whether q is the Fleet owner answering personally: a signed-in human owner, not an
// agent execution acting for the owner, an outside agent on the owner's hub connection, a project app, a host, a bot
// or an operator such as site-agents. Only such an answer admits a run past the task run budget.
func singleRunOwnerAnswer(q *Request) bool {
	p := q.person
	if p == nil || !p.Owner || p.machine() || q.agent != "" || q.hubFleet != nil || q.hubProject != "" || q.caller != nil || q.host != nil {
		return false
	}
	entry := q.peopleSnapshot().person(p.Email)
	return entry != nil && entry.Owner && !entry.machine()
}

// recordSingleRunOwnerAnswer marks, with the answer, a single-run decision the owner answered personally. Without
// this entry the decision never admits a run (TaskSingleRunApprovals).
func recordSingleRunOwnerAnswer(q *Request, row db.Question, answer string, project *string) error {
	if row.Kind != db.QuestionKindOperatorDecision || row.TaskID == nil ||
		(answer != singleRunWriterAnswer && answer != singleRunReviewAnswer) || !singleRunOwnerAnswer(q) {
		return nil
	}
	return audit(q, "question:"+row.ID, singleRunOwnerAnswerField, nil, map[string]string{"answer": answer, "taskId": *row.TaskID},
		auditExtra{ProjectID: project, Reason: "the Fleet owner answered personally: one run past the task run budget"})
}

// recordTaskRunBudgetReached reconciles the stop after a run was admitted: the admitted run is the +1.
func recordTaskRunBudgetReached(q *Request, pending *taskRunBudgetPending, executionID string) error {
	if pending == nil {
		return nil
	}
	if p := pending.progress; p != nil {
		p.ExecutionID, p.Count, p.Budget = executionID, pending.count+1, pending.budget
		if err := audit(q, "task:"+pending.task.ID, "run-budget-progress", nil, p,
			auditExtra{ProjectID: pending.task.ProjectID, Reason: "observed delivery progress admitted one run"}); err != nil {
			return err
		}
		// An open stop Problem shows the live count; a closed one stays closed.
		if _, err := q.db().ProblemOpenGet(q.ctx(), taskRunBudgetCause(pending.task.ID)); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		return raiseTaskRunBudgetProblem(q, pending.task, pending.budget, p.Count, executionID, true) // never reopens a concurrently closed Problem
	}
	if a := pending.approval; a != nil {
		// Consume the decision in the admission's transaction: a refused or failed admission rolls it back and
		// leaves it unconsumed, a replayed admission finds it consumed. The Problem stays as raised.
		a.ExecutionID, a.Count, a.Budget = executionID, pending.count+1, pending.budget
		return audit(q, "task:"+pending.task.ID, singleRunAuditField, nil, a, auditExtra{ProjectID: pending.task.ProjectID,
			Reason: "single-run decision " + a.QuestionCode + " admitted one run past the budget (" + a.Answer + ")"})
	}
	return reconcileTaskRunBudget(q, pending.task, pending.budget, pending.count+1, executionID)
}

// reconcileTaskRunBudget writes the stop's records from the live count (state table in the task lifecycle
// contract). At or over the budget, a count above the recorded one is audited once and opens the Problem; the
// recorded count itself changes nothing, so a Problem the owner closed stays closed until the count rises. A
// finished task, a disabled budget or a count under it clears the stop. The caller holds the task lifecycle
// lock. Admission and the reconciler call it; nothing else writes these records.
func reconcileTaskRunBudget(q *Request, t db.Task, budget, count int64, executionID string) error {
	cause := taskRunBudgetCause(t.ID)
	audited, err := q.db().TaskRunBudgetAuditedCount(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	if finished := t.TombstonedAt != nil || t.State == db.TaskStateCompleted || t.State == db.TaskStateCancelled || t.State == db.TaskStateFailed; finished {
		return clearTaskRunBudget(q, t, cause, audited, count, budget, "task finished")
	}
	if budget <= 0 {
		return clearTaskRunBudget(q, t, cause, audited, count, budget, "budget disabled")
	}
	if count < budget {
		// A rejected native launch leaves the count before its replacement is admitted; until a replacement
		// (nativeResumeOf) exists it keeps the stop, so the stop is not closed and reopened around it.
		held, err := unscoped(q, func() (int64, error) {
			return q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: t.ID, WithPendingRejected: true})
		})
		if err != nil {
			return err
		}
		if held >= budget {
			return nil
		}
		return clearTaskRunBudget(q, t, cause, audited, count, budget, "under budget")
	}
	if count <= audited {
		return nil
	}
	msg := taskRunBudgetMessage(count)
	if err := audit(q, "task:"+t.ID, "run-budget", nil, taskRunBudgetAudit{
		ExecutionID: executionID, Count: count, Budget: budget,
	}, auditExtra{ProjectID: t.ProjectID, Reason: msg}); err != nil {
		return err
	}
	return raiseTaskRunBudgetProblem(q, t, budget, count, executionID, false)
}

// raiseTaskRunBudgetProblem writes the stop's Problem with the live count and its evidence.
func raiseTaskRunBudgetProblem(q *Request, t db.Task, budget, count int64, executionID string, keepClosed bool) error {
	cause := taskRunBudgetCause(t.ID)
	msg := taskRunBudgetMessage(count)
	kinds, err := unscoped(q, func() ([]db.TaskAgentRunKindsRow, error) { return q.db().TaskAgentRunKinds(q.ctx(), t.ID) })
	if err != nil {
		return err
	}
	data := taskRunBudgetProblemData{
		TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: executionID, Count: count, Budget: budget,
		Proposal: taskRunBudgetProposalFor(t, count, budget),
	}
	for _, k := range kinds {
		data.Kinds = append(data.Kinds, taskRunBudgetKind{Kind: k.Kind, Runs: k.Runs, Currency: k.Currency, Spend: pricedSpend(k), Unpriced: k.Unpriced})
	}
	_, err = problemRaiseID(q, taskRunBudgetSource, Problem{
		Cause:       cause,
		ProjectID:   deref(t.ProjectID),
		Text:        fmt.Sprintf("%s · %s (budget %d).", taskReference(t.ID, t.Code), msg, budget),
		RefreshText: true,
		KeepClosed:  keepClosed,
		Data:        data,
	})
	return err
}

// clearTaskRunBudget closes the stop: when a Problem is open or a count is recorded, it records
// "run-budget-cleared" (so a later stop audits and opens again) and closes the Problem.
func clearTaskRunBudget(q *Request, t db.Task, cause string, audited, count, budget int64, reason string) error {
	_, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) && audited < 0 {
		return nil
	}
	if err := audit(q, "task:"+t.ID, "run-budget-cleared", nil, struct {
		Count  int64  `json:"count"`
		Budget int64  `json:"budget"`
		Reason string `json:"reason"`
	}{count, budget, reason}, auditExtra{ProjectID: t.ProjectID, Reason: "run budget stop cleared: " + reason}); err != nil {
		return err
	}
	return problemClose(q, cause)
}

// taskRunBudgetAuditNoop recognizes only cases that cannot change the stop in this
// read-only snapshot. A possible mutation must run the full reconciler with fresh
// reads under GLOBAL and the task lock.
func taskRunBudgetAuditNoop(q *Request, id string) (bool, error) {
	t, err := q.db().TaskGet(q.ctx(), id)
	if err != nil || t.TombstonedAt != nil || !openTask[string(t.State)] {
		return false, err
	}
	budget := int64(defaultTaskRunBudget)
	if projectID := deref(t.ProjectID); projectID != "" {
		settings, err := projectSettingsByID(q, projectID)
		if err != nil || settings == nil {
			return false, err
		}
		budget = taskRunBudgetFromSettings(settings)
	}
	if budget <= 0 {
		return false, nil
	}
	audited, err := q.db().TaskRunBudgetAuditedCount(q.ctx(), id)
	if err != nil {
		return false, err
	}
	if audited >= budget {
		span := startCIAdmissionSpan(q.ctx(), "task.budget.count-live")
		result, err := unscoped(q, func() (db.TaskRunBudgetAuditedLiveNoopRow, error) {
			return q.db().TaskRunBudgetAuditedLiveNoop(q.ctx(), db.TaskRunBudgetAuditedLiveNoopParams{
				TaskID: id, Budget: budget, Audited: audited,
			})
		})
		if err == nil {
			span.Set("fleet.task.budget.interval_noop", strconv.FormatBool(result.IntervalNoop))
			threshold := "ineligible"
			switch {
			case result.ReleaseThresholdEligible && result.Noop:
				threshold = "proved"
			case result.ReleaseThresholdEligible:
				threshold = "insufficient"
			}
			span.Set("fleet.task.budget.release_threshold", threshold)
		}
		span.End(nil)
		return result.Noop, err
	}
	var stopOpen bool
	if audited == -1 {
		below, err := unscoped(q, func() (bool, error) {
			return q.db().TaskRunBudgetUpperBoundBelowLimit(q.ctx(), db.TaskRunBudgetUpperBoundBelowLimitParams{
				TaskID: id, Budget: budget,
			})
		})
		if err != nil {
			return false, err
		}
		if below {
			stopOpen, err = q.db().ProblemIsOpen(q.ctx(), taskRunBudgetCause(id))
			if err != nil || !stopOpen {
				return err == nil, err
			}
		} else if q.person == nil {
			// The background audit reads the live count and stop Problem with the same visibility.
			return taskRunBudgetUnauditedLiveNoop(q, id, budget)
		}
	}
	count, err := taskRunBudgetCount(q, id, false)
	if err != nil {
		return false, err
	}
	if count >= budget {
		return count <= audited, nil
	}
	if audited >= 0 || stopOpen {
		return false, nil
	}
	// Pending rejected launches could preserve a stop, but cannot create one.
	open, err := q.db().ProblemIsOpen(q.ctx(), taskRunBudgetCause(id))
	return err == nil && !open, err
}

func taskRunBudgetUnauditedLiveNoop(q *Request, id string, budget int64) (bool, error) {
	span := startCIAdmissionSpan(q.ctx(), "task.budget.count-live")
	outcome, err := q.db().TaskRunBudgetUnauditedLiveNoop(q.ctx(), db.TaskRunBudgetUnauditedLiveNoopParams{
		TaskID: id, Budget: budget,
	})
	if err != nil {
		span.Set("fleet.task.budget.unaudited", "error")
		span.End(nil)
		return false, err
	}
	span.Set("fleet.task.budget.unaudited", outcome)
	span.End(nil)
	return outcome == "below_clear", nil
}

// auditTaskRunBudgets is the reconciler pass: it reconciles each candidate task's stop with its live count.
func auditTaskRunBudgets(ctx context.Context, a *App) error {
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		ids, err = q.db().TaskRunBudgetCandidates(q.ctx())
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		var noop bool
		if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
			noop, err = taskRunBudgetAuditNoop(q, id)
			return err
		}); err == nil && noop {
			continue
		}
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			t, err := q.db().TaskGet(q.ctx(), id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			count, err := taskRunBudgetCount(q, id, false)
			if err != nil {
				return err
			}
			return reconcileTaskRunBudget(q, t, projectTaskRunBudget(q, deref(t.ProjectID)), count, "")
		}))
	}
	return failed
}

// pricedSpend: the priced spend of a group, absent (unknown) when the group has no priced run.
func pricedSpend(k db.TaskAgentRunKindsRow) *float64 {
	if k.Currency == "" {
		return nil
	}
	return &k.Spend
}
