package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const budgetReviewRequestField = "run-budget-review-request"

// The sentences that end the 409 of a retained review request.
const (
	budgetReviewKeptProgress = ". Your review request is kept and will start by itself once Fleet sees a fresh forge observation; do not send it again."
	budgetReviewKeptApproval = ". Your review request is kept and will start by itself once the owner approves the exact-head review; do not send it again."
)

// keptReviewRefusal is the 409 of a review request Fleet retained. The executor passes requestKept on to the agent's
// tool result, where config/agent-gaps.json skips it; the sentence is for the agent only.
func keptReviewRefusal(msg, notice string) *HTTPError {
	return &HTTPError{Code: 409, Msg: msg + notice, Extra: struct {
		RequestKept bool `json:"requestKept"`
	}{true}}
}

type budgetReviewRequest struct {
	Body     json.RawMessage `json:"body"`
	Director string          `json:"director"`
	Grants   string          `json:"grants"`
}

type budgetReviewContinuation struct {
	budgetReviewRequest
	QuestionID string
	Progress   *progressObservationPending
	TaskID     string
}

func budgetReviewRequestShape(q *Request, executionID string) bool {
	if q.host == nil || q.person == nil || q.agentRunProject == "" ||
		q.agent != "execution:"+executionID || jsonPathString(q.body, "role") != "reviewer" {
		return false
	}
	if !contract.ValidPublishingSHA(jsonPathString(q.body, "reviewHeadSha")) ||
		!validForgeBranch(jsonPathString(q.body, "reviewBranch")) {
		return false
	}
	// This wake only continues the managed branch review. Other starts keep their existing admission paths.
	for key := range bodyKeys(q) {
		switch key {
		case "projectId", "callerSessionId", "callerExecutionId", "requestId", "role", "reviewer",
			"reviewHeadSha", "reviewBranch", "access", "branch", "text", "attachments":
		case "taskId":
			// Naming the caller's own task repeats what the caller binding already resolves.
			if q.agentRunTask == "" || jsonPathString(q.body, "taskId") != q.agentRunTask {
				return false
			}
		default:
			return false
		}
	}
	return jsonPathString(q.body, "callerExecutionId") == executionID &&
		jsonPathString(q.body, "projectId") == q.agentRunProject
}

// Called only when normal session_start refused at its budget, after rolling back the attempted start.
func retainBudgetReviewRequest(q *Request) (bool, error) {
	var r contract.SessionStartRequest
	if err := json.Unmarshal(q.body, &r); err != nil {
		return false, err
	}
	writer, err := executionMaybe(q, deref(r.CallerExecutionId))
	if err != nil || writer == nil || writer.TaskID == "" || writer.SessionID != deref(r.CallerSessionId) {
		return false, err
	}
	pid := deref(r.ProjectId)
	task, writerID, _ := resolveSessionStartReviewTask(q, "", "", pid, writer.ID, writer.SessionID)
	if writerID != writer.ID || task != writer.TaskID {
		return false, nil
	}
	request := budgetReviewRequest{Body: q.body, Director: q.person.Email, Grants: budgetReviewGrantVersion(q.person)}
	err = audit(q, "task:"+task, budgetReviewRequestField, nil, request,
		auditExtra{ProjectID: &pid, Reason: "Authenticated managed review request reached the task run budget"})
	return err == nil, err
}

// Include the credential binding and project restrictions of the original authenticated request.
func budgetReviewGrantVersion(person *Person) string {
	return frameHash([]any{grantsVersion(person), person.AccessCommonName, person.MachineProjects})
}

func budgetReviewAnswer(question db.Question) bool {
	return question.Kind == db.QuestionKindOperatorDecision && question.State == db.QuestionStateAnswered &&
		question.TombstonedAt == nil && question.TaskID != nil && deref(question.Answer) == singleRunReviewAnswer &&
		jsonPathString(question.Data, "escalation") == "authority"
}

func deliverBudgetReviewReply(q *Request, now time.Time, w db.TaskWake, question db.Question) (string, time.Time, error) {
	if err := q.db().TaskLifecycleLock(q.ctx(), *question.TaskID); err != nil {
		return "", time.Time{}, err
	}
	task, err := taskLoad(q, *question.TaskID)
	if errors.Is(err, errNotFound) {
		return "exact-head review task unavailable", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if task.HeldBy != nil || deref(task.PauseReason) == "held" || task.State == db.TaskStatePaused || scheduledAhead(task, now) {
		return "exact-head review waiting for task release", now.Add(time.Minute), nil
	}
	if blocked, err := openDependency(q, task.ID); err != nil || blocked {
		return "exact-head review waiting for task dependency", now.Add(time.Minute), err
	}
	disposition := "exact-head review task closed"
	if openTask[string(task.State)] {
		disposition = "exact-head review admitted"
		err = withSavepoint(q, func(sub *Request) error {
			sub.deferConvergenceRecord = func(record func()) { afterCommit(q, record) }
			return startBudgetReviewReply(sub, task, question)
		})
	}
	if err != nil {
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code >= 500 {
			return "", time.Time{}, err
		}
		disposition = "exact-head review blocked"
		reason := fmt.Sprintf("Exact-head review answer %s is retained. %s", firstString(deref(question.Code), "for this task"), refusal.Msg)
		if err := taskRecoveryProblem(q, task, "", "", reason, "exact-head-review"); err != nil {
			return "", time.Time{}, err
		}
	}
	if err := q.db().TaskWakeCancelBudgetReviewReply(q.ctx(), db.TaskWakeCancelBudgetReviewReplyParams{
		RequestID: &w.ID, TaskID: &task.ID,
	}); err != nil {
		return "", time.Time{}, err
	}
	wakeDispatchAfter(q)
	return disposition, time.Time{}, nil
}

func startBudgetReviewReply(q *Request, task db.Task, question db.Question) error {
	pid := deref(task.ProjectID)
	pr, open, err := liveReviewConvergencePR(q, task.ID, pid)
	if err != nil {
		return err
	}
	if !open || !contract.ValidPublishingSHA(pr.HeadSha) || !singleRunTextNamesHead(question.Text, pr.HeadSha) {
		return fail(409, "The approval does not match the current open published head")
	}
	spend := db.TaskBudgetReviewSpendParams{TaskID: task.ID, QuestionID: question.ID, Head: pr.HeadSha}
	if used, err := q.db().TaskBudgetReviewSpend(q.ctx(), spend); err == nil && used != "" {
		return nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	q.budgetReview = &budgetReviewContinuation{QuestionID: question.ID, TaskID: task.ID}
	approval, err := findSingleRunApproval(q, &agentSession{ReviewHead: pr.HeadSha}, task, true)
	if err != nil {
		return err
	}
	if approval == nil {
		return fail(403, "The exact-head answer has no unused personal owner approval")
	}
	rows, err := q.db().TaskBudgetReviewRequests(q.ctx(), db.TaskBudgetReviewRequestsParams{
		TaskID: task.ID, ProjectID: pid, Head: pr.HeadSha, Branch: pr.Branch, AnsweredAt: tsOf(question.AnsweredAt),
	})
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		if len(rows) == 0 {
			return fail(409, "Fleet has no authenticated managed review request for this published head")
		}
		return fail(409, "Fleet found conflicting managed review requests for this published head")
	}
	var request budgetReviewRequest
	if err := json.Unmarshal(rows[0], &request); err != nil {
		return err
	}
	var r contract.SessionStartRequest
	if err := json.Unmarshal(request.Body, &r); err != nil {
		return err
	}
	if err := checkBudgetReviewRequester(q, task, request, &r); err != nil {
		return err
	}

	// This is an internal continuation with Fleet as actor. The caller fields identify the proven original
	// requester for normal session_start branch, convergence, attribution and attachment checks.
	q.budgetReview.budgetReviewRequest = request
	q.body = request.Body
	reply, err := sessionStart(q, &r)
	if err != nil {
		return err
	}
	executionID, _ := jsonText(reply.ExecutionId)
	if executionID == "" {
		return fail(409, "The retained review request did not admit a new execution")
	}
	used, err := q.db().TaskBudgetReviewSpend(q.ctx(), spend)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && used != executionID {
		return fail(409, "The retained review request did not spend this approval")
	}
	return err
}

// Validate the recovery binding under the same task lock that selects and spends the approval.
func checkBudgetReviewAdmission(q *Request, reviewer *agentSession, task db.Task) error {
	recovery := q.budgetReview
	if recovery.TaskID != task.ID || reviewer.ReviewTaskID != task.ID || reviewer.ProjectID != deref(task.ProjectID) ||
		reviewer.Access != "read" || isTrue(reviewer.Branch) || reviewer.Role != "reviewer" || reviewer.ReviewHead == "" {
		return fail(409, "The retained request no longer resolves to this task's detached reviewer")
	}
	pr, open, err := liveReviewConvergencePR(q, task.ID, reviewer.ProjectID)
	if err != nil {
		return err
	}
	if !open || pr.HeadSha != reviewer.ReviewHead || pr.Branch != jsonPathString(recovery.Body, "reviewBranch") {
		return fail(409, "The published branch or head changed before review admission")
	}
	return nil
}

func checkBudgetReviewRequester(q *Request, task db.Task, request budgetReviewRequest, r *contract.SessionStartRequest) error {
	pid := deref(task.ProjectID)
	writer, err := executionMaybe(q, deref(r.CallerExecutionId))
	if err != nil {
		return err
	}
	session, err := sessionMaybe(q, deref(r.CallerSessionId))
	if err != nil {
		return err
	}
	if writer == nil || session == nil || writer.SessionID != session.ID || writer.TaskID != task.ID || session.TaskID != task.ID ||
		writer.ProjectID != pid || session.ProjectID != pid || deref(r.ProjectId) != pid ||
		session.ArchivedAt != nil || session.DirectorAccessRevokedAt != nil || session.PendingTransition != nil ||
		session.BotID != "" || session.Access != "write" || writer.unconfirmed() ||
		firstString(writer.TakenFrom, writer.DirectedBy, session.DirectedBy) != request.Director {
		return fail(409, "The original managed review requester is stale or unavailable")
	}
	latest, err := q.db().BudgetReviewLatestRequester(q.ctx(), &session.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if latest != writer.ID {
		return fail(409, "A newer execution superseded the managed review requester")
	}
	if err := checkCurrentPublishingSession(q, pid, task.ID, session.ID); err != nil {
		return err
	}
	person, err := resolvePersonLive(q, request.Director)
	if err != nil {
		return err
	}
	if !mayWriteProject(person) || isViewer(person) || !mayAccessProjectID(person, pid) ||
		budgetReviewGrantVersion(person) != request.Grants {
		return fail(403, "The original review requester's authority changed")
	}
	return nil
}
