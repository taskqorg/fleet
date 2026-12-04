package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	retryFailedTask     = "Retry"
	ackFailedTask       = "Acknowledge"
	noTaskFailureReason = "Failure reason unavailable."
)

type taskFailureTriage struct {
	Title         string `json:"title"`
	FollowUpCode  string `json:"followUpCode,omitempty"`
	RoomSessionID string `json:"roomSessionId,omitempty"`
}

func failureTaskTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return "Untitled task"
	}
	return title
}

func recordTaskFailure(q *Request, t db.Task, reason string) error {
	last, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if reason == "" {
		reason = noTaskFailureReason
		if last.Observation == db.ObservationConfirmed && last.State == db.ExecutionStateFailed {
			if failure := contract.PlainCause(deref(last.Problem), ""); failure != nil {
				reason = failure.Text
			}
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
		Text: reason, Options: jsonBytes([]string{retryFailedTask, ackFailedTask}),
		Data: jsonBytes(questionData{HumanOnly: true, TaskFailureTriage: &taskFailureTriage{
			Title: failureTaskTitle(t.Title), RoomSessionID: roomSession,
		}}),
	})
}

func mayTriageTaskFailure(q *Request, task db.Task) bool {
	p := q.person
	if p == nil || p.machine() || isViewer(p) || q.agent != "" || q.caller != nil {
		return false
	}
	person := q.peopleSnapshot().person(p.Email)
	return person != nil && !person.machine() && mayAccessProjectID(p, deref(task.ProjectID)) &&
		(fullAccess(p) || p.Email == deref(task.DirectedBy))
}

// answerTaskFailure runs with the decision row locked. The follow-up and answer
// have one transaction, so a rejected or interrupted creation cannot hide the failure.
func answerTaskFailure(q *Request, row db.Question, data questionData, answer, by string) (json.RawMessage, error) {
	task, err := taskLoad(q, deref(row.TaskID))
	if err != nil {
		return nil, err
	}
	if !mayTriageTaskFailure(q, task) || q.person.Email != by {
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
		id, err := insertTask(q, newTask{ProjectID: task.ProjectID, Title: failureTaskTitle(task.Title), ExpectedOutcome: task.ExpectedOutcome,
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

func telegramFailureExcerpt(text string, limit int) string {
	excerpt := telegramCardExcerpt(text, limit)
	if excerpt == "…" {
		if characters := []rune(strings.TrimSpace(text)); len(characters) > limit {
			return string(characters[:limit-1]) + "…"
		}
	}
	return excerpt
}

func telegramTaskFailureCard(row db.TelegramPrivateDecisionsRow, triage *taskFailureTriage, lang, route string, open bool) telegramCardSpec {
	code := deref(row.TaskCode)
	details := telegramFailureExcerpt(row.Text, 600)
	if triage.FollowUpCode != "" {
		ref := triage.FollowUpCode
		if href := telegramFleetLink("/tasks/", ref); href != "" {
			ref = "[" + ref + "](" + href + ")"
		}
		details += "\n" + say(lang, "taskFailureFollowUp", ref)
	}
	return telegramCardSpec{
		Code: deref(row.Code), Context: code, Language: lang, Open: open, Warning: true,
		Summary: telegramFailureExcerpt(failureTaskTitle(triage.Title), 400), Details: details, CallbackPrefix: route + row.ID + ":",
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
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	raw := recOf(json.RawMessage(row.Data))["taskFailureTriage"]
	if !jsonGiven(raw) {
		return false, false, nil
	}
	var decision taskFailureTriage
	if err := json.Unmarshal(raw, &decision); err != nil {
		return true, false, err
	}
	if row.State != "open" || workID == "" {
		return true, false, nil
	}
	work, err := q.db().TelegramWorkGet(q.ctx(), workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, false, nil
	}
	if err != nil || work.ClosedAt != nil || work.SessionID != decision.RoomSessionID {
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
