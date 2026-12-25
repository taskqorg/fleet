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
	if q.person == nil || isViewer(q.person) {
		return nil, nil
	}
	rows, err := q.db().WorkStallRecoveryRows(q.ctx(), db.WorkStallRecoveryRowsParams{
		AnsweringExecution: strings.TrimPrefix(q.agent, "execution:"),
		Include:            append([]string{}, include...), Exclude: append([]string{}, exclude...),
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
		if !d.StallEscalation || d.Escalation != "work-stall" ||
			d.Key == nil || len(d.Actions) != len(options) {
			continue
		}
		stored, err := q.db().TaskQuestion(q.ctx(), row.DecisionID)
		if err != nil {
			return nil, err
		}
		cardRead := q
		if d.ClosedChange == nil && slices.Contains(d.Actions, "retry") {
			cardRead = withQuestionPublicationRead(q)
		}
		eligible, err := recoveryQuestionActions(cardRead, stored, d)
		if err != nil {
			return nil, err
		}
		item := contract.WorkStallRecovery{DecisionId: row.DecisionID, TaskCode: deref(row.TaskCode), Title: row.Title}
		for i, action := range d.Actions {
			if !slices.Contains(eligible, action) {
				continue
			}
			switch action {
			case "retry", "diagnose", "master", "cancel":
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

func stallDecisionContext(q *Request, p db.Problem, exclude string, generated bool) (workStallEvidence, db.Task, workStallDecision, string, error) {
	var e workStallEvidence
	var t db.Task
	d := workStallDecision{ProblemID: p.ID, StallEscalation: true}
	if err := lenientDecode(p.Data, &e); err != nil {
		return e, t, d, "", err
	}
	if e.TaskID != "" {
		var err error
		t, err = taskLoad(q, e.TaskID)
		if err != nil {
			return e, t, d, "", err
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
	decisionID, err := q.db().WorkStallMatchingDecision(q.ctx(), db.WorkStallMatchingDecisionParams{
		ExcludeID: exclude, StallKey: jsonBytes(d.Key), ProblemID: p.ID, TaskCode: d.TaskCode,
		Since: tsOf(new(stallLegacySince(*p.StallSince, t))), FailureKey: failureKey,
	})
	return e, t, d, decisionID, err
}

func stallLegacySince(since time.Time, t db.Task) time.Time {
	if t.StateAt.After(since) {
		return t.StateAt
	}
	return since
}

func askWorkStallDecision(q *Request, p db.Problem, supersedes string) (string, error) {
	e, t, d, decisionID, err := stallDecisionContext(q, p, supersedes, true)
	if err != nil {
		return "", err
	}
	if held, err := retainTaskStallWait(q, p, e, t, time.Now()); err != nil || held {
		return "", err
	}
	if decisionID != "" {
		return "", nil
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
		return "", nil // The source question carries the decision.
	}
	if current, err := blockedStallCurrent(q, p, d); err != nil || !current {
		return "", err
	}
	// Keep the technical Problem in duty while a verified external takeover covers its exact execution.
	// Never use that fact to suppress an owner-only decision or the first incomplete diagnosis.
	if e.TaskID != "" && e.ExecutionID != "" && e.OwnerOnlyReason == ownerOnlyNone &&
		(e.Kind == recoveryExhaustedStall || e.Kind == "blocked" && e.Blocker == "incomplete") {
		covered, err := externalHandoffCoversStall(q, t, e.ExecutionID, time.Now().UTC())
		if err != nil {
			return "", err
		}
		if covered && e.Kind == "blocked" {
			covered, err = q.db().ExternalHandoffPriorIncompleteDiagnosis(q.ctx(), db.ExternalHandoffPriorIncompleteDiagnosisParams{
				ProjectID: deref(t.ProjectID), TaskID: t.ID, ExecutionID: e.ExecutionID,
			})
			if err != nil {
				return "", err
			}
		}
		if covered {
			return "", nil
		}
	}
	if e.TaskID != "" && e.OwnerOnlyReason == ownerOnlyNone && prerequisiteWorkStall(d.Key.Kind) {
		// An open bot-addressed question already routes the task's prerequisite
		// (never for a confirmed owner-only blocker, which keeps its owner card).
		// The bot stages keep watching liveness; no second owner card is made.
		routed, err := q.db().TaskStallBotRoutedQuestion(q.ctx(), &t.ID)
		if err != nil || routed {
			return "", err
		}
	}
	if e.TaskID != "" && e.OwnerOnlyReason == ownerOnlyConnectionGrant {
		// The pending scoped grant request is the owner's decision for this missing
		// connection; a second generic card would duplicate it.
		if covered, err := pendingGrantProvisions(q, t.ID, e.BlockedConnection); err != nil || covered {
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

	recipient := *q
	recipient.person = q.peopleSnapshot().person(owner)
	t, d.Actions, err = eligibleWorkStallActions(&recipient, p, d, []string{"retry", "diagnose", "master", "cancel"})
	if err != nil {
		return "", err
	}
	var options, explain []string
	for _, action := range d.Actions {
		options = append(options, say(lang, "stall_"+action, ""))
		explain = append(explain, "• "+say(lang, "stall_"+action, "")+": "+say(lang, "stall_do_"+action, ""))
	}
	d.Escalation = "work-stall"
	text := workStallCardText(e, t, lang)
	d.Need = string(e.OwnerOnlyReason) // only then is it the owner's question (classify_question)
	if len(d.Actions) == 0 {
		if p.OwnerBotID != nil && (p.StallStage == nil || *p.StallStage != "owner") {
			return "", recoveryCardFault(q, p, "") // an earlier stage: its bot still works on the stall
		}
		if e.OwnerOnlyReason == ownerOnlyNone {
			return "", handUpStall(q, p)
		}
		d.Escalation = "only-you"
		text += " " + say(lang, "stall_no_recovery", "")
	}
	if len(explain) > 0 {
		text += "\n\n" + strings.Join(explain, "\n")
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
	reply, err := createProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", ProjectID: deref(p.ProjectID), Text: text,
		Options: jsonBytes(options), Data: jsonBytes(d), AskedBy: ptr("fleet"),
	}, owner)
	if err != nil {
		return "", err
	}
	return reply.QuestionId, nil
}

// checkedRecoveryControls is shared by recovery card construction and projection.
func checkedRecoveryControls(actions []string, check func(string) error) ([]string, error) {
	var eligible []string
	hasRecovery := false
	for _, action := range actions {
		if err := check(action); err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code < 500 {
				continue
			}
			return nil, err
		}
		eligible = append(eligible, action)
		hasRecovery = hasRecovery || !recoveryCancellation(action)
	}
	if !hasRecovery {
		return nil, nil
	}
	return eligible, nil
}

func recoveryCancellation(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "cancel", "cancel task", "cancel the task", "cancel this task", "отменить задачу":
		return true
	default:
		return false
	}
}

func linkedRecoveryQuestion(q *Request, p db.Problem) (db.Question, error) {
	if p.QuestionID == nil {
		return db.Question{}, nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.State != db.QuestionStateOpen {
		return db.Question{}, nil
	}
	return row, err
}

func recoveryCardFault(q *Request, p db.Problem, cardID string) error {
	owner := p.OwnerBotID
	if owner == nil {
		var err error
		owner, err = newProblemOwner(q, deref(p.ProjectID))
		if err != nil {
			return err
		}
	}
	data, err := recordMap(p.Data)
	if err != nil {
		return err
	}
	const fault = "no_eligible_controls"
	if cardID == "" && jsonPathString(p.Data, "cardFault") == fault && deref(owner) == deref(p.OwnerBotID) {
		return nil
	}
	const reason = "Fleet could not find an eligible recovery action. Problems duty owns the next step."
	if cardID != "" {
		if err := withdrawLifecycleDecision(q, cardID, p.ProjectID, reason); err != nil {
			return err
		}
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true}); err != nil {
			return err
		}
	}
	data["cardFault"] = jsonBytes(fault)
	if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
		ID: p.ID, Text: p.Text, Data: jsonBytes(data), OwnerBotID: owner, Wake: true,
	}); err != nil {
		return err
	}
	if q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return audit(q, "problem:"+p.ID, "recovery-card-fault", nil, fault, auditExtra{ProjectID: p.ProjectID, Reason: reason})
}

// handUpStall: nobody named what only the owner can give and no recovery action is left, so the coordinator holds the stall.
func handUpStall(q *Request, p db.Problem) error {
	const need = "No automatic recovery action is left for this work stall."
	n, err := q.db().ProblemHold(q.ctx(), db.ProblemHoldParams{ID: p.ID, By: "fleet", Need: need})
	if err != nil || n == 0 {
		return err
	}
	return audit(q, "problem:"+problemCode(p.Seq), "holder", nil, "coordinator", auditExtra{ProjectID: p.ProjectID, Reason: need})
}

func recoveryQuestionActions(q *Request, row db.Question, d workStallDecision) ([]string, error) {
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (p.State != "open" || deref(p.QuestionID) != row.ID) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if cc := d.ClosedChange; cc != nil {
		reason, err := deliveryPremiseOf(d, p).recordedInvalidation(q, row, true)
		if err != nil || reason != "" {
			return nil, err
		}
		if linked, err := closedChangeDecisionLinkedReplacement(q, deref(row.TaskID), deref(row.ProjectID), cc, row.AskedAt); err != nil || linked {
			return nil, err
		}
		return checkedRecoveryControls(cc.Actions, func(action string) error {
			_, err := checkClosedChangeAction(q, p, deref(row.TaskID), cc, action, cc.SessionID, row.AskedAt)
			return err
		})
	}
	if d.StallEscalation && d.Escalation == "work-stall" && d.DeliveryPremise == nil {
		preview := *q
		preview.ownerStallRetryPreview = true
		q = &preview
	}
	return genericPlans(q, func() ([]string, error) {
		_, eligible, err := eligibleWorkStallActions(q, p, d, d.Actions)
		return eligible, err
	})
}

// The stored stall premise must still describe the open Problem. Reads and the
// answer guard share this check so a card never advertises an action the guard refuses.
func stallPremiseCurrent(p db.Problem, d workStallDecision) bool {
	return p.StallSince != nil && d.Key != nil &&
		(d.Key.Kind != "system" || p.ID == d.Key.SystemIncident && p.Reopened == d.Key.SystemEpisode)
}

func blockedStallCurrent(q *Request, p db.Problem, d workStallDecision) (bool, error) {
	if d.Key == nil || d.Key.Kind != "blocked" || d.Key.TaskID == "" || d.Key.ExecutionID == "" {
		return true, nil
	}
	if !stallPremiseCurrent(p, d) {
		return false, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &d.Key.TaskID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return latest.ID == d.Key.ExecutionID, nil
}

func eligibleWorkStallActions(q *Request, p db.Problem, d workStallDecision, actions []string) (db.Task, []string, error) {
	if !stallPremiseCurrent(p, d) {
		return db.Task{}, nil, nil
	}
	finishObserve := q.startQuestionListGenericStall(questionListGenericStallObserve)
	t, err := observeWorkStall(q, *d.Key, false)
	finishObserve()
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return t, nil, nil
		}
		return t, nil, err
	}
	if wait, err := stallActionPrerequisite(q, p, t); err != nil || wait.Reason != "" {
		return t, nil, err
	}
	_, registered := txLockStates.Load(q.tx)
	preview := registered && !txWrites(q.tx)
	check := func(action string) error {
		if preview && (action == "diagnose" || action == "recheck") {
			return checkStallDiagnosticPreview(q, p)
		}
		if preview && action == "master" {
			return checkStallMasterPreview(q, p, t)
		}
		if action == "retry" {
			defer q.startQuestionListGenericStall(questionListGenericStallRetry)()
		}
		_, _, _, err := checkWorkStallAction(q, p, t, *d.Key, action)
		return err
	}
	eligible, err := checkedRecoveryControls(actions, check)
	if err == nil && len(eligible) == 0 && slices.Contains(actions, "cancel") && check("cancel") == nil {
		eligible = []string{"cancel"} // Cancel stays when it is the only eligible choice
	}
	if slices.Contains(eligible, "diagnose") {
		// The master is the fallback for a stall nobody on duty can take now.
		eligible = slices.DeleteFunc(eligible, func(a string) bool { return a == "master" })
	}
	return t, eligible, err
}

func checkWorkStallAction(q *Request, p db.Problem, t db.Task, key workStallKey, action string) (db.TaskAcceptanceExecutionRow, string, *botFull, error) {
	var latest db.TaskAcceptanceExecutionRow
	switch action {
	case "cancel":
		if t.ID != "" && slices.Contains(taskRules["cancel"].from, string(t.State)) {
			_, err := taskRecoveryOperator(q, t.ID)
			return latest, "", nil, err
		}
	case "retry":
		if t.ID != "" {
			latest, signature, err := stallRetryLatest(q, t, key, ownerStallRetry, deref(p.QuestionID))
			if err != nil {
				return latest, "", nil, err
			}
			return latest, signature, nil, checkTaskResultRetryAuthority(q, t.ID)
		}
	case "diagnose", "recheck":
		bot, err := stallDiagnosticBot(q, p)
		if err != nil {
			return latest, "", nil, err
		}
		if bot != nil {
			return latest, "", bot, nil
		}
	case "master":
		bot, err := stallMasterBot(q, p, t)
		if err != nil {
			return latest, "", nil, err
		}
		if bot != nil {
			return latest, "", bot, nil // an addressed item waits for a paused master until resume
		}
	}
	return latest, "", nil, fail(409, "The recovery action is unavailable")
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
	cause := fmt.Sprintf(stallWord(lang, "stall_cause"), firstString(e.Blocker, e.Kind, "unknown"), firstString(deref(t.WaitReason), "none"))
	message := firstString(e.Blocker, "failed")
	switch e.Kind {
	case "system":
		return say(lang, "stall_system", "")
	case "question", "idle":
		return say(lang, "stall_"+e.Kind, stallTaskName(t)) + " " + cause
	case handoffStall, silentStall, recoveryExhaustedStall, deliveryProofStall:
		message = e.Kind
	}
	text := say(lang, "stall_"+message, stallTaskName(t))
	if text == "" {
		// A blocker without its own sentence (for example nothing_delivered) still names the task and the cause.
		text = say(lang, "stall_other", stallTaskName(t))
	}
	reason, refusal, hasRefusal := strings.Cut(" "+e.Reason, " Automatic retry refused: ")
	if detail := strings.TrimSpace(reason); detail != "" &&
		(e.Kind == handoffStall || e.Kind == deliveryProofStall && (deref(t.WaitReason) == awaitingResult || deref(t.WaitReason) == awaitingRecovery)) {
		text = stallTaskName(t) + " " + cause + "\n\n" + detail
	} else {
		text += " " + cause
	}
	if hasRefusal {
		text += "\n\n" + say(lang, "stall_retry_refused", refusal)
	}
	return text
}

func stallWord(lang, key string) string {
	if w, ok := telegramWords[lang]; ok {
		return w[key]
	}
	return telegramWords["en"][key]
}

func stallTaskName(t db.Task) string {
	return strings.TrimSpace(deref(t.Code) + " " + t.Title)
}

func stallRetryLatest(q *Request, t db.Task, key workStallKey, mode, questionID string) (db.TaskAcceptanceExecutionRow, string, error) {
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
	if _, err := taskResultRetryReady(q, t, latest, key.recoveryKind(), questionID); err != nil {
		return latest, "", err
	}
	signature, err := stallRetrySignature(q, t, key, latest, mode)
	return latest, signature, err
}

func taskResultRetryReady(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, questionID string) (*agentSession, error) {
	defer sendsPersonDecision(q)()
	if err := recoveryControlReadyFor(q, t, latest, kind, "retry", txWrites(q.tx), false, questionID); err != nil {
		return nil, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if proof.TaskID != "" {
		if err := checkDeliveryRetry(q, t, latest.ID, false); err != nil {
			return nil, err
		}
		pr, err := scopedRetainedDelivery(q, proof)
		if err != nil {
			return nil, err
		}
		if retired, err := replanRetiredDelivery(q, t, proof, pr); err != nil {
			return nil, err
		} else if !retired {
			return nil, fail(409, "The task already has delivery evidence to reconcile")
		}
	}
	s, err := taskRecoveryRetrySession(q, t, latest, kind, false, false, false)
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

const stallDiagnosisInstructions = "Use problem_get to inspect retained evidence for this Problem, including task, execution and delivery evidence where applicable. Check uncertain effects before retrying. Use problem_recover to apply an eligible recovery action, including failing idle work with an evidence-based reason if no safe continuation or offer remains. If a prerequisite still prevents settlement, record it with problem_update. Use problem_escalate only when the owner must give money, access, a deletion or a design choice, or when a result would be lost, and name that need."

// stallConversationReady refuses (409) when the bot's Problem conversation holds a pending profile or project
// change the bot does not match: admitting the wake would fail before it queues (syncBotSessionCompatibility).
func stallConversationReady(q *Request, botID, project, profile, subject string) error {
	id, err := q.db().BotConversationBySubject(q.ctx(), db.BotConversationBySubjectParams{BotID: &botID, Subject: &subject})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	s, err := sessionMaybe(q, id)
	if err != nil || s == nil {
		return err
	}
	if !botTransitionMatches(s, &botFull{BotRecord: contract.BotRecord{ProjectId: project, Settings: contract.BotSettings{ProfileId: profile}}}) {
		return fail(409, "The recovery action is unavailable")
	}
	return nil
}

// stallDiagnosticCandidates: the bots that may take a Diagnose turn for p, in the order Fleet tries them: every
// Problems duty bot naming the project, else every system duty bot (a paused project duty never falls through to the
// system duty, as newProblemOwner). No PM bot (owner decision 2026-12-23). A work stall
// Problem admits any of them through checkRecoveryDuty (its stall stage is set).
func stallDiagnosticCandidates(q *Request, p db.Problem) ([]string, error) {
	duties, err := problemDuties(q)
	if err != nil {
		return nil, err
	}
	projectID := deref(p.ProjectID)
	var out []string
	add := func(id string) {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if projectProblemDuty(duties, projectID) != "" {
		for _, d := range duties {
			if slices.Contains(d.projects, projectID) {
				add(d.bot)
			}
		}
	} else {
		for _, d := range duties {
			if d.system {
				add(d.bot)
			}
		}
	}
	return out, nil
}

// stallMasterCandidates: the task's master is its managing bot (bot_task created or managed), a paused one included: an
// addressed item waits for it. A task without one has no master; the coordinator decides.
func stallMasterCandidates(q *Request, t db.Task) ([]string, error) {
	if t.ID == "" {
		return nil, nil
	}
	id, err := q.db().TaskManagingBot(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && id == "" {
		return nil, nil
	}
	return []string{id}, err
}

// stallDiagnosticBot: the first Diagnose candidate that would admit the wake now: authorized, not paused, and with a
// Problem conversation the wake can use. nil when nobody can take the turn.
func stallDiagnosticBot(q *Request, p db.Problem) (*botFull, error) {
	ids, err := stallDiagnosticCandidates(q, p)
	if err != nil {
		return nil, err
	}
	return firstAdmittedStallBot(q, ids, problemSubject(p.ID), false)
}

// stallMasterBot: the task's master that may take the addressed item now (a pause only delays it).
func stallMasterBot(q *Request, p db.Problem, t db.Task) (*botFull, error) {
	ids, err := stallMasterCandidates(q, t)
	if err != nil {
		return nil, err
	}
	return firstAdmittedStallBot(q, ids, problemSubject(p.ID), true)
}

func firstAdmittedStallBot(q *Request, ids []string, subject string, pausedOK bool) (*botFull, error) {
	for _, id := range ids {
		bot, err := readStallDutyBot(q, id)
		if err != nil {
			return nil, err
		}
		if bot == nil || bot.Paused && !pausedOK {
			continue
		}
		if err := stallConversationReady(q, bot.Id, bot.ProjectId, bot.Settings.ProfileId, subject); err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code < 500 {
				continue
			}
			return nil, err
		}
		return bot, nil
	}
	return nil, nil
}

func checkStallDiagnosticPreview(q *Request, p db.Problem) error {
	ids, err := stallDiagnosticCandidates(q, p)
	if err != nil {
		return err
	}
	return checkStallBotsPreview(q, ids, problemSubject(p.ID), false)
}

func checkStallMasterPreview(q *Request, p db.Problem, t db.Task) error {
	ids, err := stallMasterCandidates(q, t)
	if err != nil {
		return err
	}
	return checkStallBotsPreview(q, ids, problemSubject(p.ID), true)
}

// checkStallBotsPreview is the read-only twin of firstAdmittedStallBot: nil when one candidate passes.
func checkStallBotsPreview(q *Request, ids []string, subject string, pausedOK bool) error {
	for _, id := range ids {
		err := checkStallBotPreview(q, id, subject, pausedOK)
		var refusal *HTTPError
		if err == nil || !errors.As(err, &refusal) || refusal.Code >= 500 {
			return err
		}
	}
	return fail(409, "The recovery action is unavailable")
}

// checkStallBotPreview is the read-only twin of the bot checks: authority and wake admission.
func checkStallBotPreview(q *Request, id string, subject string, pausedOK bool) error {
	inputs, err := q.db().BotAuthorityInputs(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(409, "The recovery action is unavailable")
	}
	if err != nil {
		return err
	}
	if inputs.Paused && !pausedOK {
		return fail(409, "The recovery action is unavailable") // a paused bot would not admit the wake
	}
	if err := checkBotAuthority(q, inputs.Director, inputs.ProjectID, inputs.ProfileID); err != nil {
		return err
	}
	return stallConversationReady(q, id, inputs.ProjectID, inputs.ProfileID, subject)
}

func readStallDutyBot(q *Request, id string) (*botFull, error) {
	bot, err := readBotFull(q, id)
	if errors.Is(err, errNotFound) {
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
	if p.State != "open" || deref(p.QuestionID) != row.ID || !stallPremiseCurrent(p, d) {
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
	if action == "cancel" {
		eligible, err := recoveryQuestionActions(q, row, d)
		if err != nil {
			return err
		}
		if !slices.Contains(eligible, action) {
			return fail(409, "This stall no longer has an eligible recovery route")
		}
	}
	latest, signature, bot, err := checkWorkStallAction(q, p, t, *d.Key, action)
	if err != nil {
		return err
	}
	switch action {
	case "cancel":
		return cancelTask(q, t.ID)
	case "retry":
		if err := reauthorizeTaskRecovery(q, t); err != nil {
			return err
		}
		if _, err := retryTaskRecovery(q, t, latest, d.Key.recoveryKind(), "", ""); err != nil {
			return err
		}
		return recordStallRetry(q, t, ownerStallRetry, signature)
	case "diagnose", "recheck":
		if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
			ID: p.ID, OwnerBotID: &bot.Id, Text: p.Text, Data: p.Data, Wake: true,
		}); err != nil {
			return err
		}
		input := fmt.Sprintf("%s requested diagnosis and repair for %s. %s", actor(q, "Fleet"), problemCode(p.Seq), stallDiagnosisInstructions)
		_, _, admitted, err := admitBotWake(q, bot, botWakeReq{
			Cause: "work-stall", DedupKey: "stall-diagnose:" + row.ID, Text: input,
			SentBy: director(q), Source: "problem", Thread: problemSubject(p.ID),
		})
		if err != nil {
			return err
		}
		if !admitted {
			return fail(409, "The diagnosis could not be queued")
		}
		return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true, Phase: ptr("working")})
	case "master":
		// The master owns the Problem like a Diagnose bot, so the tools its instructions name (problem_update,
		// problem_escalate, problem_recover as the assigned bot) admit it. The addressed item below is the wake.
		if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
			ID: p.ID, OwnerBotID: &bot.Id, Text: p.Text, Data: p.Data,
		}); err != nil {
			return err
		}
		input := fmt.Sprintf("%s asked you to investigate %s. %s", actor(q, "Fleet"), problemCode(p.Seq), stallDiagnosisInstructions)
		_, _, admitted, err := admitBotWake(q, bot, botWakeReq{
			Cause: "work-stall", DedupKey: "stall-master:" + row.ID, Text: input, Addressed: true,
			SentBy: director(q), Source: "problem", Thread: problemSubject(p.ID),
		})
		if err != nil {
			return err
		}
		if !admitted {
			return fail(409, "The investigation could not be queued")
		}
		return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true, Phase: ptr("working")})
	}
	return fail(409, "The stall action is unavailable")
}

func currentWorkStall(q *Request, key workStallKey) (db.Task, error) {
	return observeWorkStall(q, key, true)
}

func observeWorkStall(q *Request, key workStallKey, lock bool) (db.Task, error) {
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
	if lock {
		if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), key.TaskID); err != nil {
			return t, err
		}
	}
	t, err := taskLoad(q, key.TaskID)
	if err != nil {
		return t, err
	}
	if key.Kind == legacyRecoveryDeadline || t.HeldBy != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused ||
		(key.Kind != "blocked" && (string(t.State) != key.State || deref(t.WaitReason) != key.WaitReason)) {
		return t, stale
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
	signals, err := workStallSignals(q, t.ID, now)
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
		stages, err := taskDeliveryActivity(q, []string{t.ID})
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
		"stall_start":              {"%s. The worker failed to start.", "%s. Не удалось запустить исполнителя."},
		"stall_failed":             {"%s. The last worker run failed.", "%s. Последний запуск исполнителя завершился ошибкой."},
		"stall_handoff":            {"%s. Fleet received no event within 15 minutes of assigning the run to a host.", "%s. Fleet не получила событий за 15 минут после назначения запуска на хост."},
		"stall_silent":             {"%s. Fleet received no progress updates from the run for an hour.", "%s. Fleet не получала сведений о ходе запуска в течение часа."},
		"stall_incomplete":         {"%s. The worker stopped before finishing the task.", "%s. Исполнитель остановился, не завершив задачу."},
		"stall_idle":               {"%s. The task is open and no work has progressed.", "%s. Задача открыта, но работа не продвигается."},
		"stall_recovery_exhausted": {"%s. Automatic recovery expired without a deliverable result.", "%s. Автоматическое восстановление завершилось без готового результата."},
		"stall_delivery_proof":     {"%s. The task has waited more than 30 minutes for delivery proof.", "%s. Задача ждёт подтверждения доставки более 30 минут."},
		"stall_question":           {"%s. A question on this task is still waiting for an answer.", "%s. Вопрос по этой задаче остался без ответа."},
		"stall_question_ref":       {"%s still needs an answer.", "%s всё ещё ждёт ответа."},
		"stall_system":             {"Fleet has had eligible work for an hour without progress.", "Во Fleet уже час есть задачи, готовые к запуску, но работа не продвигается."},
		"stall_no_recovery":        {"No automated recovery is available. How should Fleet proceed?", "Автоматическое восстановление недоступно. Как Fleet следует действовать?"},
		"stall_blocked_tasks":      {"Blocked tasks: %s.", "Заблокированные задачи: %s."},
		"stall_worker_report":      {"Worker report: %s", "Отчёт исполнителя: %s"},
		"stall_duty_note":          {"Duty bot note: %s", "Заметка дежурного бота: %s"},
		"stall_retry":              {"Retry task", "Повторить запуск"},
		"stall_retry_refused":      {"Automatic retry refused: %s", "Автоповтор отклонён: %s"},
		"stall_diagnose":           {"Diagnose and fix the cause", "Диагностировать и починить причину"},
		"stall_other":              {"%s. The task stopped without a deliverable result.", "%s. Задача остановилась без готового результата."},
		"stall_cause":              {"Cause: blocker %s, wait reason: %s.", "Причина: блокер %s, причина ожидания: %s."},
		"stall_do_retry":           {"run the worker again on this task.", "запустить исполнителя заново."},
		"stall_do_diagnose":        {"ask the duty bot to find and fix the cause.", "дежурный бот найдёт и исправит причину."},
		"stall_do_cancel":          {"stop and cancel the task.", "остановить и отменить задачу."},
		"stall_master":             {"Master investigates", "Мастер разберётся"},
		"stall_do_master":          {"send the stall to the task's master as an addressed item.", "мастер задачи получит остановку адресным сообщением."},
		"stall_cancel":             {"Cancel task", "Отменить задачу"},
	} {
		telegramWords["en"][name], telegramWords["ru"][name] = words[0], words[1]
	}
}

// pendingGrantProvisions: a pending scoped grant of this task covers the missing connection only when
// the provisioning naming function gives it exactly the reported name, and that name is the
// server-qualified form (<project>-<server>-<kind>...). A short name (no server) is free for any server, so it proves nothing and keeps the card.
// A YouTrack grant binds an existing connection and provisions none. Two servers whose IDs normalize to
// the same name segment make the name ambiguous, so it proves no server either.
func pendingGrantProvisions(q *Request, taskID, name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	ids, err := q.db().TaskStallPendingConnectionGrants(q.ctx(), &taskID)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	servers, err := q.db().AccessServerList(q.ctx())
	if err != nil {
		return false, err
	}
	segments := map[string]int{}
	for _, s := range servers {
		segments[accessServerSegment(s.ID)]++
	}
	for _, id := range ids {
		g, _, err := accessGrantGet(q, id)
		if err != nil {
			return false, err
		}
		if g.Kind == "youtrack" {
			continue
		}
		server := accessServerSegment(g.ServerID)
		if segments[server] != 1 {
			continue
		}
		if got, err := accessConnName(q, g); err != nil {
			return false, err
		} else if got == name && server != "" && strings.HasPrefix(got, accessConnBase(g.ProjectID)+"-"+server+"-"+g.Kind) {
			return true, nil
		}
	}
	return false, nil
}
