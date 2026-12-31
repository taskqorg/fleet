// The question state machine (docs/designs/fleet-standard.md S5, DESIGN_RULES.md): questionTransitions is its table and
// questionTransition the only writer of question.state. A question is asked open (askQuestion) and ends once, answered
// or withdrawn. Its cause belongs to problems.go.
package main

import (
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

var questionTransitions = map[string][]string{
	"open":      {"open", "answered", "withdrawn"},
	"answered":  nil,
	"withdrawn": nil,
}

// questionEvent: an answer (To answered: Answer, AnsweredBy, at AnsweredAt or, with AnsweredNow, now) or a withdrawal
// (To withdrawn, with its Withdrawal record when given).
type questionEvent struct {
	To          string
	Answer      *string
	AnsweredBy  *string
	AnsweredAt  *time.Time
	AnsweredNow bool
	AnswerData  []byte
	Withdrawal  []byte
}

// questionTransition moves question id; true when it moved. Only an open question moves: an ended or missing one is
// left as it is (false), so a late answer or a repeated withdrawal changes nothing. A withdrawn question lets go of its
// cause (problems.go).
func questionTransition(q *Request, id string, ev questionEvent) (bool, error) {
	cur, err := q.db().QuestionLockState(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(cur) == ev.To || !slices.Contains(questionTransitions[string(cur)], ev.To) {
		return false, nil
	}
	switch ev.To {
	case "answered":
		err = q.db().QuestionAnswer(q.ctx(), db.QuestionAnswerParams{ID: id, Answer: ev.Answer, AnsweredBy: ev.AnsweredBy, AnsweredAt: ev.AnsweredAt, AnsweredNow: ev.AnsweredNow, AnswerData: ev.AnswerData})
	case "withdrawn":
		err = signedMove(q, func() error {
			return q.db().QuestionWithdraw(q.ctx(), db.QuestionWithdrawParams{ID: id, Withdrawal: ev.Withdrawal})
		})
	}
	if err == nil { // an access card's answer moves its grant (access_grants.go)
		err = accessQuestionEnded(q, id, ev)
	}
	if err == nil { // an app or edge card's answer (apps.go)
		err = appQuestionEnded(q, id, ev)
	}
	if err == nil {
		err = serviceGrantQuestionEnded(q, id, ev)
	}
	if err == nil && ev.To == "withdrawn" {
		err = wakeAfterQuestionWithdrawal(q, id)
	}
	if err == nil {
		err = releaseBotSubjects(q, "question", []string{id})
	}
	return err == nil, err
}

// committedRefusal is returned only after what the refusal records (a withdrawal and its audit, a hold) has been
// written. The store commits it before returning the conflict.
type committedRefusal struct{ reason string }

func (e *committedRefusal) Error() string { return e.reason }

const completedQuestionReason = "Task reached a terminal state: completed"

func staleQuestionAnswerReason(q *Request, row db.Question) (string, error) {
	if reason, err := staleAgentPreferenceApproval(q, row); reason != "" || err != nil {
		return reason, err
	}
	if problemDecisionOf(row) != nil {
		return staleScopedProblemDecision(q, row)
	}
	if row.TaskID == nil {
		return "", nil
	}
	task, err := q.db().TaskGet(q.ctx(), *row.TaskID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var decision workStallDecision
	_ = lenientDecode(row.Data, &decision)
	closedChange := decision.ClosedChange != nil
	if task.State == db.TaskStateCompleted && !closedChange {
		keep, err := keepCompletedFplanRound(q, row, task)
		if err != nil {
			return "", err
		}
		if keep {
			return "", nil
		}
	}
	if task.State == db.TaskStateCompleted || task.State == db.TaskStateCancelled ||
		(task.State == db.TaskStateFailed && closedChange) {
		if closedChange {
			return "The task is no longer open for this closed-change decision", nil
		}
		return "Task reached a terminal state: " + string(task.State), nil
	}
	return staleDeliveryQuestionReason(q, row)
}

// recordQuestionAnswer records the winning answer and the authenticated actor in the same transaction.
func recordQuestionAnswer(q *Request, row db.Question, answer, by string) (bool, error) {
	return recordQuestionAnswerWithData(q, row, answer, by, nil)
}

func recordQuestionAnswerWithData(q *Request, row db.Question, answer, by string, data []byte) (bool, error) {
	project := row.ProjectID
	if project == nil && (row.TaskID != nil || row.SessionID != nil) {
		inherited, err := q.db().TaskQuestionProject(q.ctx(), row.ID)
		if err != nil {
			return false, err
		}
		project = optStr(inherited)
	}
	moved, err := questionTransition(q, row.ID, questionEvent{To: "answered", Answer: &answer, AnsweredBy: &by, AnsweredNow: true, AnswerData: data})
	if err != nil || !moved {
		return moved, err
	}
	if err := audit(q, "question:"+row.ID, "state", "open", "answered",
		auditExtra{ProjectID: project, AskedBy: row.AskedBy, AnsweredBy: &by}); err != nil {
		return true, err
	}
	return true, nil
}

func wakeAfterQuestionWithdrawal(q *Request, id string) error {
	taskID, err := q.db().TaskWakeQuestionTask(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || taskID == nil {
		return err
	}
	return wakeTask(q, *taskID)
}

// questionsWithdraw withdraws the open questions of ids in one statement.
func questionsWithdraw(q *Request, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var withdrawn []string
	err := signedMove(q, func() (err error) { withdrawn, err = q.db().QuestionsWithdrawOpen(q.ctx(), ids); return })
	if err != nil || len(withdrawn) == 0 {
		return err
	}
	for _, id := range withdrawn {
		if err := accessQuestionEnded(q, id, questionEvent{To: "withdrawn"}); err != nil {
			return err
		}
		if err := appQuestionEnded(q, id, questionEvent{To: "withdrawn"}); err != nil {
			return err
		}
		if err := serviceGrantQuestionEnded(q, id, questionEvent{To: "withdrawn"}); err != nil {
			return err
		}
		if err := wakeAfterQuestionWithdrawal(q, id); err != nil {
			return err
		}
	}
	return releaseBotSubjects(q, "question", withdrawn)
}

// questionsWithdrawReason withdraws each open question in ids with a recorded reason.
func questionsWithdrawReason(q *Request, ids []string, reason string) error {
	if len(ids) == 0 {
		return nil
	}
	withdrawal := jsonBytes(struct {
		Reason string `json:"reason"`
	}{Reason: reason})
	for _, id := range ids {
		if _, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: withdrawal}); err != nil {
			return err
		}
	}
	return nil
}
