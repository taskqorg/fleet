package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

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
	return fmt.Sprintf("run budget reached (%d runs)", count)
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
	settings := projectSettingsOf(q, projectID)
	if settings == nil {
		return defaultTaskRunBudget
	}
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

// taskRunBudgetProposal: the ready next step. Kind "replan" carries narrowing task text no longer than the
// current text; kind "question" carries one owner question.
type taskRunBudgetProposal struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// taskRunBudgetContinue: an owner answer starting with this word grants a fresh budget.
const taskRunBudgetContinue = "continue"

const taskRunBudgetReplanLead = "Finish only the unmet acceptance of the original task from the retained work. No new scope. Original: "

// taskRunBudgetProposalFor builds the proposal for a task stopped at count runs. A replan text is offered
// only when it is strictly shorter than the task text; a task text too short to narrow gets one owner question.
func taskRunBudgetProposalFor(t db.Task, count, budget int64) *taskRunBudgetProposal {
	text := deref(t.ExpectedOutcome)
	if room := utf8.RuneCountInString(text) - utf8.RuneCountInString(taskRunBudgetReplanLead) - 1; room >= 40 {
		// Keep both ends of the brief so a closing acceptance item survives the cut.
		runes := []rune(text)
		head := room / 2
		return &taskRunBudgetProposal{Kind: "replan", Text: taskRunBudgetReplanLead + string(runes[:head]) + " … " + string(runes[len(runes)-(room-head-2):])}
	}
	return &taskRunBudgetProposal{Kind: "question", Text: fmt.Sprintf(
		"%s stopped at %d runs (budget %d) and its text is too short to narrow. Continue with a fresh budget, or stop? 1. Continue: plus: finishes the task; minus: more spend. 2. Stop: plus: no more spend; minus: task stays unfinished. Recommended: stop unless the last run was close to done.",
		taskReference(t.ID, t.Code), count, budget)}
}

// taskRunBudgetEffectiveCount: runs counted since the last applied budget outcome.
func taskRunBudgetEffectiveCount(q *Request, taskID string) (int64, error) {
	base, err := q.db().TaskRunBudgetBaseline(q.ctx(), taskID)
	if err != nil {
		return 0, err
	}
	return q.db().TaskAgentRunCount(q.ctx(), db.TaskAgentRunCountParams{TaskID: taskID, Exclude: base})
}

// applyTaskRunBudgetOutcome applies the outcome of an open budget Problem: the PM narrowed the task or the
// owner answered its question. It records the current run count as the new baseline so the same count does
// not refuse the task again, and closes the Problem.
func applyTaskRunBudgetOutcome(q *Request, t db.Task, outcome string) error {
	if _, err := q.db().ProblemOpenGet(q.ctx(), taskRunBudgetCause(t.ID)); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	ids, err := q.db().TaskAgentRunIDs(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	if ids == nil {
		ids = []string{} // an empty baseline is a JSON array, never null
	}
	if err := audit(q, "task:"+t.ID, "run-budget-applied", nil, struct {
		Count        int      `json:"count"`
		Outcome      string   `json:"outcome"`
		ExecutionIDs []string `json:"executionIds"`
	}{len(ids), outcome, ids}, auditExtra{ProjectID: t.ProjectID, Reason: "run budget outcome applied: " + outcome}); err != nil {
		return err
	}
	return problemClose(q, taskRunBudgetCause(t.ID))
}

// applyTaskRunBudgetAnswer applies the outcome when the answered question is the one the open budget
// Problem links.
func applyTaskRunBudgetAnswer(q *Request, row db.Question, answer string) error {
	if row.TaskID == nil {
		return nil
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRunBudgetCause(*row.TaskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if p.QuestionID == nil || *p.QuestionID != row.ID {
		return nil
	}
	t, err := q.db().TaskGet(q.ctx(), *row.TaskID)
	if err != nil {
		return err
	}
	if q.person == nil || !q.person.Owner {
		return nil // only the Fleet owner grants a fresh budget
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(answer)), taskRunBudgetContinue) {
		return nil // Stop (or any other answer) keeps the budget refusal in force.
	}
	return applyTaskRunBudgetOutcome(q, t, "owner-answer")
}

// applyTaskRunBudgetNarrowing applies the outcome when a task edit leaves the task text no longer than it was.
func applyTaskRunBudgetNarrowing(q *Request, t db.Task, newText *string) error {
	if newText == nil || *newText == deref(t.ExpectedOutcome) ||
		utf8.RuneCountInString(*newText) > utf8.RuneCountInString(deref(t.ExpectedOutcome)) {
		return nil
	}
	return applyTaskRunBudgetOutcome(q, t, "narrowed")
}

// taskRunBudgetCheck enforces the per-task agent_run budget under the task row lock before a new
// task-bound agent_run is admitted. Bot turns and pipeline steps are outside this slice.
func taskRunBudgetCheck(q *Request, s *agentSession, taskID string) (*taskRunBudgetPending, error) {
	if s.BotID != "" || s.PipelineRunID != "" {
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
	budget := projectTaskRunBudget(q, firstString(deref(t.ProjectID), s.ProjectID))
	if budget <= 0 {
		return nil, nil
	}
	count, err := taskRunBudgetEffectiveCount(q, t.ID)
	if err != nil {
		return nil, err
	}
	if count >= budget {
		approval, err := findSingleRunApproval(q, s, t)
		if err != nil {
			return nil, err
		}
		if approval == nil {
			return nil, fail(409, taskRunBudgetMessage(count))
		}
		return &taskRunBudgetPending{task: t, count: count, budget: budget, approval: approval}, nil
	}
	return &taskRunBudgetPending{task: t, count: count, budget: budget}, nil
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
// it is spent by the admission that uses it. The budget baseline is untouched; the admitted run is counted.
func findSingleRunApproval(q *Request, s *agentSession, t db.Task) (*singleRunApproval, error) {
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
	rows, err := q.db().TaskSingleRunApprovals(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	owner := ownerEmail(q)
	for _, row := range rows {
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

// recordTaskRunBudgetReached records the task audit entry and opens one Problem when the newly
// admitted run brings the task's agent_run count to its budget.
func recordTaskRunBudgetReached(q *Request, pending *taskRunBudgetPending, executionID string) error {
	if pending == nil {
		return nil
	}
	if a := pending.approval; a != nil {
		// Consume the decision in the admission's transaction: a refused or failed admission rolls it back and
		// leaves it unconsumed, a replayed admission finds it consumed. The Problem stays as raised.
		a.ExecutionID, a.Count, a.Budget = executionID, pending.count+1, pending.budget
		return audit(q, "task:"+pending.task.ID, singleRunAuditField, nil, a, auditExtra{ProjectID: pending.task.ProjectID,
			Reason: "single-run decision " + a.QuestionCode + " admitted one run past the budget (" + a.Answer + ")"})
	}
	newCount := pending.count + 1
	if newCount < pending.budget {
		return nil
	}
	t := pending.task
	msg := taskRunBudgetMessage(newCount)
	if err := audit(q, "task:"+t.ID, "run-budget", nil, taskRunBudgetAudit{
		ExecutionID: executionID,
		Count:       newCount,
		Budget:      pending.budget,
	}, auditExtra{ProjectID: t.ProjectID, Reason: msg}); err != nil {
		return err
	}
	base, err := q.db().TaskRunBudgetBaseline(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	kinds, err := q.db().TaskAgentRunKinds(q.ctx(), db.TaskAgentRunKindsParams{TaskID: t.ID, Exclude: base})
	if err != nil {
		return err
	}
	data := taskRunBudgetProblemData{
		TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: executionID, Count: newCount, Budget: pending.budget,
		Proposal: taskRunBudgetProposalFor(t, newCount, pending.budget),
	}
	for _, k := range kinds {
		data.Kinds = append(data.Kinds, taskRunBudgetKind{Kind: k.Kind, Runs: k.Runs, Currency: k.Currency, Spend: pricedSpend(k), Unpriced: k.Unpriced})
	}
	_, err = problemRaiseID(q, taskRunBudgetSource, Problem{
		Cause:       taskRunBudgetCause(t.ID),
		ProjectID:   deref(t.ProjectID),
		Text:        fmt.Sprintf("%s · %s (budget %d).", taskReference(t.ID, t.Code), msg, pending.budget),
		RefreshText: true,
		Data:        data,
	})
	return err
}

// pricedSpend: the priced spend of a group, absent (unknown) when the group has no priced run.
func pricedSpend(k db.TaskAgentRunKindsRow) *float64 {
	if k.Currency == "" {
		return nil
	}
	return &k.Spend
}
