package main

import (
	"encoding/json"
	"errors"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	retryFailedTask     = "Retry"
	ackFailedTask       = "Acknowledge"
	noTaskFailureReason = "Failure reason unavailable."
	openTaskFailureSQL  = `triage.task_id=t.id AND triage.state='open'
		AND triage.tombstoned_at IS NULL AND triage.data ? 'taskFailureTriage'`
)

type taskFailureTriage struct {
	Title        string `json:"title"`
	FollowUpCode string `json:"followUpCode,omitempty"`
}

func recordTaskFailure(q *Request, t db.Task) error {
	last, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	reason := noTaskFailureReason
	if last.Observation == db.ObservationConfirmed {
		if failure := contract.PlainCause(deref(last.Problem), ""); last.State == db.ExecutionStateFailed && failure != nil {
			reason = failure.Text
		} else if last.Outcome == "failed" {
			reason = "The worker reported a failure."
		}
	}
	roomSession, err := q.db().TaskFailureRoomSession(q.ctx(), db.TaskFailureRoomSessionParams{
		TaskID: t.ID, RunSession: last.SessionID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// The guarded terminal transition and this insert commit together. The
	// question ID is also the durable identity of its PilotQ card.
	return q.db().TaskQuestionInsert(q.ctx(), db.TaskQuestionInsertParams{
		ID: newID(), Kind: db.QuestionKindOperatorDecision, ProjectID: t.ProjectID, TaskID: &t.ID,
		SessionID: strPtr(roomSession), Text: reason, Options: jsonBytes([]string{retryFailedTask, ackFailedTask}),
		Data: jsonBytes(questionData{HumanOnly: true, TaskFailureTriage: &taskFailureTriage{Title: t.Title}}),
	})
}

// answerTaskFailure runs with the decision row locked. The follow-up and answer
// have one transaction, so a rejected or interrupted creation cannot hide the failure.
func answerTaskFailure(q *Request, row db.Question, data questionData, answer, by string) (json.RawMessage, error) {
	task, err := taskLoad(q, deref(row.TaskID))
	if err != nil {
		return nil, err
	}
	person := q.peopleSnapshot().person(by)
	if q.agent != "" || q.caller != nil || q.person == nil || person == nil || person.machine() || q.person.machine() || q.person.Email != by ||
		!mayAccessProjectID(q.person, deref(task.ProjectID)) || (!fullAccess(q.person) && by != deref(task.DirectedBy)) {
		return nil, fail(403, "Only the task director or Fleet owner can triage this failure")
	}
	if row.State == db.QuestionStateAnswered && deref(row.Answer) == answer {
		return questionRecord(q, row.ID)
	}
	if task.State != db.TaskStateFailed || row.State != db.QuestionStateOpen {
		return nil, fail(409, "This failure has already been triaged or is no longer available")
	}
	switch answer {
	case retryFailedTask:
		id, err := createTask(q, newTask{ProjectID: task.ProjectID, Title: task.Title, ExpectedOutcome: task.ExpectedOutcome,
			Priority: &task.Priority, CompletionRequirements: task.CompletionRequirements, ResultDestination: task.ResultDestination,
			CreatedBy: by, DirectedBy: firstString(deref(task.DirectedBy), by)})
		if err != nil {
			return nil, err
		}
		followUp, err := taskLoad(q, id)
		if err != nil {
			return nil, err
		}
		data.TaskFailureTriage.FollowUpCode = deref(followUp.Code)
		if err := q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: row.ID, Data: jsonBytes(data)}); err != nil {
			return nil, err
		}
		if err := audit(q, "task:"+id, "retry_of", nil, task.ID, auditExtra{ProjectID: task.ProjectID, Reason: deref(task.Code)}); err != nil {
			return nil, err
		}
	case ackFailedTask:
	default:
		return nil, fail(400, "Choose Retry or Acknowledge")
	}
	moved, err := questionTransition(q, row.ID, questionEvent{To: "answered", Answer: &answer, AnsweredBy: &by, AnsweredNow: true})
	if err != nil {
		return nil, err
	}
	if !moved {
		return nil, fail(409, "This failure has already been triaged")
	}
	return questionRecord(q, row.ID)
}

func homeFailedTasks(q *Request, scope rowFilter) (*contract.HomeFailedTasks, error) {
	out := &contract.HomeFailedTasks{Rows: []contract.HomeFailedTask{}}
	args := []any{}
	conditions := scope.projectConds(&args, "t.project_id", "", []string{"t.state='failed'", openTaskFailureSQL})
	type failureRow struct {
		Code     string
		Title    string
		Reason   string
		FailedAt time.Time `db:"failed_at"`
		Total    int64
	}
	rows, err := typedRows[failureRow](q, `SELECT t.code,t.title,triage.text AS reason,triage.asked_at AS failed_at,
		count(*) OVER () AS total FROM task t JOIN question triage ON triage.task_id=t.id`+where(conditions)+
		" ORDER BY triage.asked_at DESC,triage.seq DESC LIMIT 3", args)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out.Total = row.Total
		out.Rows = append(out.Rows, contract.HomeFailedTask{Code: row.Code, Title: row.Title, Reason: row.Reason, FailedAt: row.FailedAt.UnixMilli()})
	}
	return out, nil
}

func telegramTaskFailureCard(row db.TelegramPrivateDecisionsRow, triage *taskFailureTriage, lang, route string, open bool) telegramCardSpec {
	code := deref(row.TaskCode)
	details := row.Text
	if triage.FollowUpCode != "" {
		ref := triage.FollowUpCode
		if href := telegramFleetLink("/tasks/", ref); href != "" {
			ref = "[" + ref + "](" + href + ")"
		}
		details += "\n" + say(lang, "taskFailureFollowUp", ref)
	}
	return telegramCardSpec{
		Code: deref(row.Code), Context: code, Language: lang, Open: open, Warning: true,
		Summary: triage.Title, Details: details, CallbackPrefix: route + row.ID + ":",
		FleetURL: telegramFleetLink("/tasks/", firstString(code, deref(row.TaskID))),
		Options: []telegramCardOption{
			{Value: retryFailedTask, Label: say(lang, "taskFailureRetry", ""), Effect: say(lang, "taskFailureRetryEffect", "")},
			{Value: ackFailedTask, Label: say(lang, "taskFailureAck", ""), Effect: say(lang, "taskFailureAckEffect", "")},
		},
	}
}

// A bound room keeps the existing room route. Its creator must still have
// access and notifications enabled when the message is queued and sent.
func telegramRoomFailureSendAllowed(q *Request, questionID, workID string, now time.Time) (triage, allowed bool, err error) {
	row, err := q.db().TelegramQuestionGet(q.ctx(), questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var data telegramDecisionData
	if err := json.Unmarshal(row.Data, &data); err != nil || data.TaskFailureTriage == nil {
		return false, false, err
	}
	if row.State != "open" || workID == "" {
		return true, false, nil
	}
	work, err := q.db().TelegramWorkGet(q.ctx(), workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, false, nil
	}
	if err != nil || work.ClosedAt != nil || work.SessionID != deref(row.SessionID) {
		return true, false, err
	}
	creator := q.peopleSnapshot().person(work.CreatedBy)
	if creator == nil || creator.machine() {
		return true, false, nil
	}
	owner, err := resolveAccessTx(q.ctx(), q.tx, creator.Email)
	var refused *HTTPError
	if errors.As(err, &refused) && refused.Code == 403 {
		return true, false, nil
	}
	if err != nil || !mayAccessProjectID(owner, row.ProjectContext) {
		return true, false, err
	}
	settings, err := personSettings(q, owner.Email)
	if err != nil {
		return true, false, err
	}
	return true, telegramDecisionEnabled(settings.TelegramNotify, "choice", row.ProjectContext, now), nil
}

func init() {
	for key, words := range map[string][2]string{
		"taskFailureRetry":       {"Retry", "Повторить"},
		"taskFailureAck":         {"Acknowledge", "Подтвердить"},
		"taskFailureRetryEffect": {"Create a new task with the same brief.", "Создать новую задачу с тем же заданием."},
		"taskFailureAckEffect":   {"Clear the alert and keep the failed task in history.", "Убрать уведомление и сохранить задачу в истории."},
		"taskFailureFollowUp":    {"Follow-up created: %s", "Создана новая задача: %s"},
	} {
		telegramWords["en"][key], telegramWords["ru"][key] = words[0], words[1]
	}
}
