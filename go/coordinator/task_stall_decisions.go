package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Project the addressed card's typed options. The answer transaction still checks the live stall and its authority.
func workStallRecovery(q *Request, include, exclude []string) ([]contract.WorkStallRecovery, error) {
	if q.person == nil || !q.person.Owner || q.person.machine() || q.agent != "" || q.caller != nil {
		return nil, nil
	}
	rows, err := q.db().WorkStallRecoveryRows(q.ctx(), db.WorkStallRecoveryRowsParams{
		AddressedPerson: q.person.Email, Include: append([]string{}, include...), Exclude: append([]string{}, exclude...),
	})
	if err != nil {
		return nil, err
	}
	var out []contract.WorkStallRecovery
	for _, row := range rows {
		var d workStallDecision
		if err := lenientDecode(row.Data, &d); err != nil {
			return nil, err
		}
		options := tgChoices(row.Options)
		if !d.HumanOnly || !d.StallEscalation || d.Escalation != "work-stall" ||
			d.Key == nil || len(d.Actions) != len(options) {
			continue
		}
		item := contract.WorkStallRecovery{DecisionId: row.DecisionID, TaskCode: deref(row.TaskCode), Title: row.Title}
		for i, action := range d.Actions {
			switch action {
			case "retry", "diagnose", "cancel":
				item.Choices = append(item.Choices, contract.WorkStallChoice{
					Action: action, Answer: options[i],
				})
			}
		}
		if len(item.Choices) > 0 {
			out = append(out, item)
		}
	}
	return out, nil
}

func stallDecisionContext(q *Request, p db.Problem, exclude string, generated bool) (workStallEvidence, db.Task, workStallDecision, bool, error) {
	var e workStallEvidence
	var t db.Task
	d := workStallDecision{ProblemID: p.ID, StallEscalation: true, HumanOnly: true}
	if err := lenientDecode(p.Data, &e); err != nil {
		return e, t, d, false, err
	}
	if e.TaskID != "" {
		var err error
		t, err = taskLoad(q, e.TaskID)
		if err != nil {
			return e, t, d, false, err
		}
		d.TaskCode = deref(t.Code)
	}
	key := e.stallKey(t, *p.StallSince)
	if e.Kind == "system" {
		key.SystemIncident, key.SystemEpisode = p.ID, p.Reopened
	}
	d.Key = &key
	var failureKey []byte
	if generated && key.Kind == "blocked" && key.ExecutionID != "" {
		failureKey = jsonBytes(map[string]string{
			"TaskID": key.TaskID, "ExecutionID": key.ExecutionID, "Kind": key.Kind, "Blocker": key.Blocker,
		})
	}
	seen, err := q.db().WorkStallDecisionSeen(q.ctx(), db.WorkStallDecisionSeenParams{
		ExcludeID: exclude, StallKey: jsonBytes(d.Key), ProblemID: p.ID, TaskCode: d.TaskCode,
		Since: tsOf(new(stallLegacySince(*p.StallSince, t))), FailureKey: failureKey,
	})
	return e, t, d, seen, err
}

func stallLegacySince(since time.Time, t db.Task) time.Time {
	if t.StateAt.After(since) {
		return t.StateAt
	}
	return since
}

func answeredWorkStallRoute(q *Request, p db.Problem, e workStallEvidence) (string, error) {
	owner := ownerEmail(q)
	if e.Kind != recoveryLeaseStall || e.TaskID == "" || e.ExecutionID == "" || owner == "" {
		return "", nil
	}
	return q.db().WorkStallAnsweredRoute(q.ctx(), db.WorkStallAnsweredRouteParams{
		TaskID: e.TaskID, ExecutionID: e.ExecutionID, ProjectID: p.ProjectID, OwnerEmail: owner,
	})
}

func askWorkStallDecision(q *Request, p db.Problem, supersedes string) (string, error) {
	e, t, d, seen, err := stallDecisionContext(q, p, supersedes, true)
	if err != nil || seen {
		return "", err
	}
	if route, err := answeredWorkStallRoute(q, p, e); err != nil || route != "" {
		return "", err
	}
	if e.TaskID != "" {
		// The audit's earlier signal may predate an operator pause or hold.
		if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
			return "", nil
		}
		paused, err := unscoped(q, func() (bool, error) {
			return q.db().TaskStallPausedPrerequisite(q.ctx(), t.ID)
		})
		if err != nil || paused {
			return "", err
		}
	}
	if d.Key.Kind == "question" {
		open, err := q.db().WorkStallSourceQuestionOpen(q.ctx(), d.Key.QuestionID)
		if err != nil || open {
			return "", err
		}
	}
	owner := ownerEmail(q)
	if owner == "" {
		return "", errors.New("work stall: Fleet owner is unavailable")
	}
	lang := "en"
	tp, err := q.db().TelegramPersonGet(q.ctx(), owner)
	if err == nil {
		lang = tp.Language
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	bot, err := stallDiagnosticBot(q, p)
	if err != nil {
		return "", err
	}
	if e.TaskID != "" && e.Kind != recoveryLeaseStall {
		if !openTask[string(t.State)] {
			return "", nil
		}
		_, _, err := stallRetryLatest(q, t, *d.Key, ownerStallRetry)
		if err != nil {
			var refusal *HTTPError
			if !errors.As(err, &refusal) || refusal.Code != 409 {
				return "", err
			}
		} else {
			d.Actions = append(d.Actions, "retry")
		}
	}
	if bot != nil {
		d.Actions = append(d.Actions, "diagnose")
	}
	if e.TaskID != "" {
		d.Actions = append(d.Actions, "cancel")
	}
	if len(d.Actions) == 0 {
		return "", nil
	}

	var options []string
	for _, action := range d.Actions {
		options = append(options, say(lang, "stall_"+action, ""))
	}
	d.Escalation = "work-stall"
	text := workStallCardText(e, t, lang)
	if e.OwnerOnly && (e.Kind == "blocked" || e.Kind == recoveryLeaseStall) {
		text = stallTaskName(t) + ". " + e.Reason
	}
	if e.QuestionID != "" {
		source, err := q.db().TaskQuestion(q.ctx(), e.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if source.Code != nil {
			text = say(lang, "stall_question_ref", stallTaskName(t)+" · "+*source.Code)
		}
	}
	if len(e.BlockedTaskCodes) != 0 {
		text += " " + say(lang, "stall_blocked_tasks", strings.Join(e.BlockedTaskCodes, ", "))
	}
	text, err = addWorkStallCardEvidence(q, p, e, &d, text, lang)
	if err != nil {
		return "", err
	}
	qid, err := askQuestionAs(q, questionAsk{
		Kind: "operator_decision", ProjectID: deref(p.ProjectID), Text: text,
		Options: jsonBytes(options), Data: jsonBytes(d), AskedBy: ptr("fleet"), DirectToOwner: true,
	})
	if err != nil {
		return "", err
	}
	if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: owner, ID: qid}); err != nil {
		return "", err
	}
	_, err = linkProblemEscalation(q, p.ID, qid)
	return qid, err
}

func withdrawDecidedRecoveryLeaseCard(q *Request, p db.Problem) error {
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || row.State != db.QuestionStateOpen || deref(row.AskedBy) != "fleet" {
		return err
	}
	var d workStallDecision
	if err := lenientDecode(row.Data, &d); err != nil {
		return err
	}
	if !d.StallEscalation || d.Escalation != "work-stall" || d.ProblemID != p.ID ||
		d.Key == nil || d.Key.Kind != recoveryLeaseStall {
		return nil
	}
	var e workStallEvidence
	if err := lenientDecode(p.Data, &e); err != nil {
		return err
	}
	if !sameStallKey(d.Key, e.Key) {
		return nil
	}
	route, err := answeredWorkStallRoute(q, p, e)
	if err != nil || route == "" {
		return err
	}
	if err := withdrawLifecycleDecision(q, row.ID, row.ProjectID, "The owner already chose the recovery route in "+route+"."); err != nil {
		return err
	}
	return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true, Phase: ptr("stuck")})
}

func addWorkStallCardEvidence(q *Request, p db.Problem, e workStallEvidence, d *workStallDecision, text, lang string) (string, error) {
	run, err := executionMaybe(q, e.ExecutionID)
	if err != nil {
		return "", err
	}
	if run != nil && run.Report != nil {
		if summary := strings.TrimSpace(deref(run.Report.Summary)); summary != "" {
			d.CardEvidence = append(d.CardEvidence, say(lang, "stall_worker_report", summary))
		}
	}
	if note := strings.TrimSpace(p.Note); note != "" {
		d.CardEvidence = append(d.CardEvidence, say(lang, "stall_duty_note", note))
	}
	if len(d.CardEvidence) > 0 {
		text += "\n\n" + strings.Join(d.CardEvidence, "\n\n")
	}
	return text, nil
}

func workStallCardText(e workStallEvidence, t db.Task, lang string) string {
	switch e.Kind {
	case "system":
		return say(lang, "stall_system", "")
	case "question", "idle":
		return say(lang, "stall_"+e.Kind, stallTaskName(t))
	}
	return say(lang, "stall_"+firstString(e.Blocker, "failed"), stallTaskName(t))
}

func stallTaskName(t db.Task) string {
	return strings.TrimSpace(deref(t.Code) + " " + t.Title)
}

func stallRetryLatest(q *Request, t db.Task, key workStallKey, mode string) (db.TaskAcceptanceExecutionRow, string, error) {
	var latest db.TaskAcceptanceExecutionRow
	if key.ExecutionID == "" || key.Kind == "question" {
		return latest, "", fail(409, "This stall has no worker turn to retry")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && latest.ID != key.ExecutionID {
		return latest, "", fail(409, "The worker turn is no longer current")
	}
	if err != nil {
		return latest, "", err
	}
	if _, err := taskResultRetryReady(q, t, latest, key.recoveryKind()); err != nil {
		return latest, "", err
	}
	signature, err := stallRetrySignature(q, t, key, latest, mode)
	return latest, signature, err
}

func taskResultRetryReady(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string) (*agentSession, error) {
	if err := recoveryControlReady(q, t, latest, kind, "retry", true); err != nil {
		return nil, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if proof.TaskID != "" {
		return nil, fail(409, "The task already has delivery evidence to reconcile")
	}
	s, err := taskRecoveryRetrySession(q, t, latest, kind, false, false)
	if err != nil {
		return nil, err
	}
	if busy, err := taskSessionBusy(q, s.ID); err != nil {
		return nil, err
	} else if busy {
		return nil, fail(409, "The task session is busy")
	}
	return s, nil
}

const stallDiagnosisInstructions = "Use problem_get to inspect retained evidence for this Problem, including task, execution and delivery evidence where applicable. Check uncertain effects before retrying. Use problem_recover to apply an eligible recovery action, including failing idle work with an evidence-based reason if no safe continuation or offer remains. If a prerequisite still prevents settlement, record it with problem_update. Use problem_escalate only for a product choice, an owner-only act or an authority decision."

func stallDiagnosticBot(q *Request, p db.Problem) (*botFull, error) {
	id, err := problemOwner(q, deref(p.ProjectID))
	if err != nil || id == nil {
		return nil, err
	}
	return readStallDutyBot(q, *id)
}

func readStallDutyBot(q *Request, id string) (*botFull, error) {
	bot, err := readBotFull(q, id)
	if errors.Is(err, errNotFound) || err == nil && bot.Paused {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := botAuthorityCheck(q, &bot); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return nil, nil
		}
		return nil, err
	}
	return &bot, nil
}

func (k workStallKey) recoveryKind() string {
	switch {
	case k.Kind == "idle":
		return "stalled"
	case k.Blocker == "incomplete":
		return "worker_incomplete"
	default:
		return "run_failed"
	}
}

// The answer transaction records and applies a choice together. Retries of an
// already committed answer return its record without executing the action again.
func applyWorkStallAnswer(q *Request, row db.Question, d workStallDecision, answer string) error {
	i := slices.Index(tgChoices(row.Options), answer)
	if i < 0 || i >= len(d.Actions) {
		return fail(400, "Choose one of the listed stall actions")
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil {
		return err
	}
	if p.State != "open" || p.StallSince == nil || deref(p.QuestionID) != row.ID ||
		d.Key.Kind == "system" && (p.ID != d.Key.SystemIncident || p.Reopened != d.Key.SystemEpisode) {
		return fail(409, "The stall has changed")
	}
	action := d.Actions[i]
	if action == "retry" {
		e, err := executionMaybe(q, d.Key.ExecutionID)
		if err != nil {
			return err
		}
		if e == nil || e.SessionID == "" {
			return fail(409, "The worker turn no longer has a session")
		}
		if err := kitLock(q, "session:"+e.SessionID); err != nil {
			return err
		}
	}
	t, err := currentWorkStall(q, *d.Key)
	if err != nil {
		return err
	}
	switch action {
	case "cancel":
		return cancelTask(q, t.ID)
	case "retry":
		latest, signature, err := stallRetryLatest(q, t, *d.Key, ownerStallRetry)
		if err != nil {
			return err
		}
		if err := authorizeTaskResultRetry(q, t.ID); err != nil {
			return err
		}
		if _, err := retryTaskRecovery(q, t, latest, d.Key.recoveryKind(), ""); err != nil {
			return err
		}
		return recordStallRetry(q, t, ownerStallRetry, signature)
	case "diagnose", "recheck":
		bot, err := stallDiagnosticBot(q, p)
		if err != nil {
			return err
		}
		if bot == nil {
			return fail(409, "The Problems duty bot is unavailable")
		}
		if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
			ID: p.ID, OwnerBotID: &bot.Id, Text: p.Text, Data: p.Data, Wake: true,
		}); err != nil {
			return err
		}
		input := fmt.Sprintf("The Fleet owner requested diagnosis and repair for %s. %s", problemCode(p.Seq), stallDiagnosisInstructions)
		_, _, admitted, err := admitBotWake(q, bot, botWakeReq{
			Cause: "work-stall", DedupKey: "stall-diagnose:" + row.ID, Text: input,
			SentBy: director(q), Source: "problem", Thread: problemSubject(p.ID), CheckPause: true,
		})
		if err != nil {
			return err
		}
		if !admitted {
			return fail(409, "The diagnosis could not be queued")
		}
		return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true, Phase: ptr("working")})
	}
	return fail(409, "The stall action is unavailable")
}

func currentWorkStall(q *Request, key workStallKey) (db.Task, error) {
	var t db.Task
	now := time.Now()
	stale := fail(409, "The stall has changed")
	if key.Kind == "system" {
		active, err := q.db().SystemWorkStall(q.ctx(), tsOf(new(now.Add(-time.Hour))))
		if err == nil && !active {
			err = stale
		}
		return t, err
	}
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), key.TaskID); err != nil {
		return t, err
	}
	t, err := taskLoad(q, key.TaskID)
	if err != nil {
		return t, err
	}
	if t.HeldBy != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused ||
		(key.Kind != "blocked" && key.Kind != recoveryLeaseStall && (string(t.State) != key.State || deref(t.WaitReason) != key.WaitReason)) {
		return t, stale
	}
	if key.Kind == recoveryLeaseStall {
		current, err := currentRecoveryLeaseStall(q, now, t.ID, time.UnixMicro(key.IdleSince))
		if err == nil && !current {
			err = stale
		}
		return t, err
	}
	if key.Kind == "idle" || key.Kind == "blocked" {
		if pending, err := taskGitLabInstallationPending(q, t.ID); err != nil {
			return t, err
		} else if pending {
			return t, stale
		}
		if installed, err := installedDeliverySupersedesStall(q, t.ID, key.ExecutionID); err != nil {
			return t, err
		} else if installed {
			return t, stale
		}
	}
	signals, err := q.db().TaskStallSignals(q.ctx(), db.TaskStallSignalsParams{NowAt: tsOf(&now), TaskID: &t.ID})
	if err != nil {
		return t, err
	}
	if key.Kind == "idle" {
		if len(signals) != 0 {
			return t, stale
		}
		cutoff := now.Add(-taskIdleInterval())
		ids, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{
			IdleBefore: tsOf(&cutoff), TaskID: &t.ID, IncludeOpenStall: true,
		})
		if err != nil {
			return t, err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return t, err
		}
		if len(ids) == 0 || latest.ID != key.ExecutionID || idleStallSince(t, latest, taskIdleInterval()).UnixMicro() != key.IdleSince {
			return t, stale
		}
		stages, err := taskDeliveryStages(q, []string{t.ID})
		if err != nil {
			return t, err
		}
		if deliveryInFlight(stages[t.ID]) {
			return t, stale
		}
	} else {
		if len(signals) == 0 {
			return t, stale
		}
		s := signals[0]
		current := workStallEvidence{TaskID: t.ID, ExecutionID: s.ExecutionID, QuestionID: s.QuestionID, Kind: s.StallKind, Blocker: s.Blocker}
		if !sameStallKey(new(current.stallKey(t, s.Since.Time)), &key) {
			return t, stale
		}
	}
	return t, nil
}

func init() {
	for name, words := range map[string][2]string{
		"stall_start":         {"%s. The worker failed to start.", "%s. Не удалось запустить исполнителя."},
		"stall_failed":        {"%s. The last worker run failed.", "%s. Последний запуск исполнителя завершился ошибкой."},
		"stall_incomplete":    {"%s. The worker stopped before finishing the task.", "%s. Исполнитель остановился, не завершив задачу."},
		"stall_idle":          {"%s. The task is open and no work has progressed.", "%s. Задача открыта, но работа не продвигается."},
		"stall_question":      {"%s. A question on this task is still waiting for an answer.", "%s. Вопрос по этой задаче остался без ответа."},
		"stall_question_ref":  {"%s still needs an answer.", "%s всё ещё ждёт ответа."},
		"stall_system":        {"Fleet has had eligible work for an hour without progress.", "Во Fleet уже час есть задачи, готовые к запуску, но работа не продвигается."},
		"stall_blocked_tasks": {"Blocked tasks: %s.", "Заблокированные задачи: %s."},
		"stall_worker_report": {"Worker report: %s", "Отчёт исполнителя: %s"},
		"stall_duty_note":     {"Duty bot note: %s", "Заметка дежурного бота: %s"},
		"stall_retry":         {"Retry task", "Повторить запуск"},
		"stall_diagnose":      {"Diagnose and fix the cause", "Диагностировать и починить причину"},
		"stall_cancel":        {"Cancel task", "Отменить задачу"},
	} {
		telegramWords["en"][name], telegramWords["ru"][name] = words[0], words[1]
	}
}
