package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func mayWithdrawQuestion(q *Request, row db.Question) (bool, error) {
	if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(row.ProjectID)) && row.ProjectID != nil {
		return false, nil
	}
	if personal, err := personalDecisionOf(row); err != nil {
		return false, err
	} else if personal.any() {
		return personal.mayDecide(q), nil
	}
	eid, bound := strings.CutPrefix(q.agent, "execution:")
	if !bound && fullAccess(q.person) {
		return true, nil
	}
	if row.Kind != db.QuestionKindAgentQuestion && row.Kind != db.QuestionKindOperatorDecision {
		return false, nil
	}
	if row.AskedBy != nil && *row.AskedBy == actor(q, "") {
		return true, nil
	}
	if bound {
		if ok, err := dutyMayWithdrawSystemQuestion(q, row, eid); err != nil || ok {
			return ok, err
		}
		if row.TaskID != nil && row.SessionID != nil && row.ExecutionID != nil && deref(row.AskedBy) == "execution:"+*row.ExecutionID {
			link, err := q.db().TaskExecutionLink(q.ctx(), eid)
			if err != nil {
				return false, err
			}
			if deref(link.SessionID) == *row.SessionID && deref(link.TaskID) == *row.TaskID && deref(link.ProjectID) == deref(row.ProjectID) {
				return true, nil
			}
		}
	}
	data, err := taskBlockerDataOf(row)
	if err != nil || data.Blocker != "technical" {
		return false, err
	}
	if allowed, err := technicalBlockerMayWithdrawOrEscalate(q, row, data); err != nil || allowed {
		return allowed, err
	}
	// An admitted delivery pass can withdraw an obsolete blocker routed under the earlier policy.
	if !bound || len(data.BlockerDelivery) == 0 || data.BlockerBot == "" {
		return false, nil
	}
	return q.db().TaskBlockerAdmittedDeliveryPass(q.ctx(), db.TaskBlockerAdmittedDeliveryPassParams{
		Execution: eid, Bot: data.BlockerBot, ProjectID: deref(row.ProjectID), QuestionID: row.ID,
	})
}

func taskBlockerDataOf(row db.Question) (questionData, error) {
	var data questionData
	err := lenientDecode(row.Data, &data)
	return data, err
}

// answersInPerson reports whether q is a signed-in person answering on the site or in Telegram, by how the caller
// authenticated: not an agent run, an outside agent on the person's hub connection, a project app, a host, or a service
// credential such as site-agents.
func answersInPerson(q *Request) bool {
	p := q.person
	if p == nil || p.machine() || q.agent != "" || q.hubFleet != nil || q.hubProject != "" || q.caller != nil || q.host != nil {
		return false
	}
	entry := q.peopleSnapshot().person(p.Email)
	return entry == nil || !entry.machine()
}

// mayDecideTask reports whether q may settle what a task is waiting for: whoever has write access to its project, a person,
// an outside agent, a machine login, a bot or a run alike (fleet.md R7). Only the task's own runs, their reviewers and the
// helpers they started may not: they do not judge their own work or end a stop that was put on it. Fleet's automatic paths
// have no caller and decide nothing here.
func mayDecideTask(q *Request, task string) bool {
	if q.person == nil || isViewer(q.person) || q.caller != nil {
		return false
	}
	if q.agent == "" {
		return q.host == nil // a host speaks only for the agent whose call it carries
	}
	id, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || task == "" {
		return true
	}
	return !workOfTask(q, id, task)
}

// workOfTask: the run works for the task: it is the task's own, reviews it, or was started by such a run. A run that cannot
// be read counts as the task's own.
func workOfTask(q *Request, run, task string) bool {
	seen, next := map[string]bool{}, []string{run}
	for len(next) > 0 {
		id := next[0]
		next = next[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		e, err := getExecution(q, id)
		if err != nil {
			return true
		}
		if e.TaskID == task {
			return true
		}
		next = append(next, e.ParentExecutionID)
		if e.SessionID == "" {
			continue
		}
		s, err := sessionByID(q, e.SessionID)
		if err != nil || s.TaskID == task || s.ReviewTaskID == task {
			return true
		}
		next = append(next, s.CreatedByExecutionID, s.ParentExecutionID)
	}
	return false
}

// personalDecision: the fields of a question that a signed-in person decides in person (fleet-people-access.md#question-answer-authority).
type personalDecision struct {
	SiteAccessKeys json.RawMessage `json:"siteAccessKeys"`
	ModelLine      json.RawMessage `json:"modelLine"` // the cost of a model line's new model
}

func personalDecisionOf(row db.Question) (d personalDecision, err error) {
	return d, lenientDecode(row.Data, &d)
}

func (d personalDecision) any() bool { return jsonGiven(d.SiteAccessKeys) || jsonGiven(d.ModelLine) }

// mayDecide: site access and a model's cost need the owner, in person.
func (d personalDecision) mayDecide(q *Request) bool {
	return designChoiceAuthority(q) && (!d.any() || q.person.Owner) && answersInPerson(q)
}

func questionAnswerAuthority(q *Request, row db.Question) error {
	project := deref(row.ProjectID)
	if project == "" && (row.TaskID != nil || row.SessionID != nil) && (q.hubFleet != nil || !fullAccess(q.person)) {
		var err error
		project, err = q.db().TaskQuestionProject(q.ctx(), row.ID)
		if err != nil {
			return err
		}
	}
	if q.hubFleet != nil && (project != q.hubProject || row.Kind == db.QuestionKindSecret) {
		return fail(403, "This question is unavailable to outside agents in the selected project")
	}
	if isViewer(q.person) || !mayAccessProjectID(q.person, project) {
		return fail(403, "Answering a question requires project access with write permission")
	}
	if problemDecisionOf(row) != nil && (!answersInPerson(q) || !q.person.Owner) {
		return fail(403, "Only the Fleet owner in person can answer this Problem decision")
	}
	data := recOf(row.Data)
	if err := agentMayAnswer(q, data); err != nil {
		return err
	}
	if q.agent != "" {
		if q.agent == deref(row.AskedBy) {
			return fail(403, "The asking execution cannot answer its own question")
		}
		if q.agent == "execution:"+deref(row.ExecutionID) {
			return fail(403, "The producing execution cannot answer this question")
		}
		var stall workStallDecision
		if err := lenientDecode(row.Data, &stall); err != nil {
			return err
		}
		delivery, isDelivery := deliveryAuthorityOf(row.Data)
		if stall.Key != nil && q.agent == "execution:"+stall.Key.ExecutionID ||
			isDelivery && q.agent == "execution:"+delivery.Target.Execution {
			return fail(403, "The producing execution cannot answer this question")
		}
		// Older failure triage cards did not record their failed execution.
		if row.ExecutionID == nil && jsonGiven(data["taskFailureTriage"]) {
			run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: row.TaskID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if run.ID != "" && q.agent == "execution:"+run.ID {
				return fail(403, "The producing execution cannot triage its own failure")
			}
		}
	}
	if row.Kind == db.QuestionKindSecret && !mayAnswerKeyRequest(q) {
		return fail(403, "Only the owner answers a key request")
	}
	if ownerActionOf(row.Options) != nil && !q.person.Owner && !fullAccess(q.person) {
		return fail(403, "This action requires Fleet owner authority")
	}
	personal, err := personalDecisionOf(row)
	if err != nil {
		return err
	}
	if jsonGiven(personal.SiteAccessKeys) && !personal.mayDecide(q) {
		return fail(403, "Installation in the owner-managed browser store requires Fleet owner consent")
	}
	if jsonGiven(personal.ModelLine) && !personal.mayDecide(q) {
		return fail(403, "Only the Fleet owner accepts the cost of a new model")
	}
	if jsonGiven(data["designOffer"]) && !designChoiceAuthority(q) {
		return fail(403, "Fleet design approval requires Fleet owner authority")
	}
	if row.Kind == db.QuestionKindRating || jsonGiven(data["budget"]) {
		rating := labQuestion{Kind: string(row.Kind)}
		_ = json.Unmarshal(row.Options, &rating.Options)
		_ = json.Unmarshal(row.Data, &rating.Data)
		if err := labAnswerAuthority(q, rating); err != nil {
			return err
		}
	}
	if row.Kind == db.QuestionKindAcceptance {
		t, err := taskLoad(q, deref(row.TaskID))
		if err != nil {
			return err
		}
		var offer questionData
		if json.Unmarshal(row.Data, &offer) != nil {
			offer = questionData{}
		}
		if err := checkVisualGapAuthority(q, t, deref(row.ExecutionID), offer); err != nil {
			return err
		}
		return checkHumanAcceptance(q, t, actor(q, "operator"), offer.FailedCheckExecutionID != "")
	}
	if _, ok := data["approval"]; !ok {
		return nil // not an approval card
	}
	return approvalMayAnswer(q, row.ID)
}

func technicalBlockerMayWithdrawOrEscalate(q *Request, row db.Question, data questionData) (bool, error) {
	eid, bound := strings.CutPrefix(q.agent, "execution:")
	if !bound && q.person != nil && q.person.Owner {
		return true, nil
	}
	if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(row.ProjectID)) {
		return false, nil
	}
	holder := deref(row.AddressedTo)
	if botID, bot := strings.CutPrefix(holder, "bot:"); bot {
		if !bound {
			return false, nil
		}
		id, err := q.db().ExecutionBotID(q.ctx(), eid)
		return id != "" && id == botID, err
	}
	return !bound && data.BlockerBot != "" && holder != "" && q.person.Email == holder, nil
}

func auditTaskBlockers(ctx context.Context, a *App) error {
	var rows []db.Question
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		rows, err = q.db().TaskOpenTechnicalBlockers(q.ctx(), nil)
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, candidate := range rows {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := q.db().TaskQuestionForAnswer(q.ctx(), candidate.ID)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.State != db.QuestionStateOpen || row.TombstonedAt != nil) {
				return nil
			}
			if err != nil {
				return err
			}
			return reconcileTaskBlocker(q, row)
		}))
	}
	return failed
}

func reconcileTaskBlocker(q *Request, row db.Question) error {
	data, err := taskBlockerDataOf(row)
	if err != nil {
		return err
	}
	botID := firstString(data.BlockerBot, strings.TrimPrefix(deref(row.AddressedTo), "bot:"))
	if botID == "" || (data.BlockerBot == "" && !strings.HasPrefix(deref(row.AddressedTo), "bot:")) {
		return nil
	}
	t, err := taskLoad(q, deref(row.TaskID))
	if errors.Is(err, errNotFound) || err == nil && (!openTask[string(t.State)] || deref(t.ProjectID) != deref(row.ProjectID)) {
		return nil
	}
	if err != nil {
		return err
	}
	pass, err := q.db().TaskBlockerLastPass(q.ctx(), db.TaskBlockerLastPassParams{BotID: botID, ProjectID: deref(row.ProjectID), QuestionID: row.ID, TaskID: deref(row.TaskID)})
	if err == nil && data.UnansweredExecution != pass.ID {
		reason := pass.Summary
		if strings.TrimSpace(reason) == "" {
			reason, err = q.db().ReviewFinalReply(q.ctx(), db.ReviewFinalReplyParams{ExecutionID: &pass.ID, Completed: pass.State == db.ExecutionStateSucceeded})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if strings.TrimSpace(reason) == "" {
			reason = "The bot ended without recording an answer or a reason."
		}
		if err := q.db().TaskBlockerPassRecord(q.ctx(), db.TaskBlockerPassRecordParams{ID: row.ID, Execution: pass.ID, Reason: reason}); err != nil {
			return err
		}
		if err := audit(q, "question:"+row.ID, "unansweredExecution", optStr(data.UnansweredExecution), pass.ID,
			auditExtra{ProjectID: row.ProjectID, Reason: reason}); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Startup can recover a recent merge even if it has fallen out of the provider's list.
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err == nil {
		pr, err := retainedDelivery(proof)
		if err != nil {
			return err
		}
		fact, observed := taskBlockerDeliveryFact(pr, deliveryEvidence{})
		return observeTaskBlockerDelivery(q, t.ID, pr, observed, fact)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func taskBlockerDeliveryPending(q *Request, taskID string, pr deliveryMergedPR, observed time.Time, fact string) (bool, error) {
	if fact == "" || observed.IsZero() || pr.URL == "" || !validCommitSHA(pr.HeadSHA) {
		return false, nil
	}
	rows, err := q.db().TaskOpenTechnicalBlockers(q.ctx(), &taskID)
	if err != nil {
		return false, err
	}
	key := sha256Text(pr.URL + "\x00" + pr.HeadSHA + "\x00" + fact)
	for _, candidate := range rows {
		row, err := q.db().TaskQuestionForAnswer(q.ctx(), candidate.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.State != db.QuestionStateOpen || row.TombstonedAt != nil || observed.Before(row.AskedAt)) {
			continue
		}
		if err != nil {
			return false, err
		}
		data, err := taskBlockerDataOf(row)
		if err != nil {
			return false, err
		}
		if _, seen := data.BlockerDelivery[key]; seen {
			continue
		}
		botID := data.BlockerBot
		if id, ok := strings.CutPrefix(deref(row.AddressedTo), "bot:"); ok {
			botID = id
		}
		if botID != "" {
			return true, nil
		}
	}
	return false, nil
}

func observeTaskBlockerDelivery(q *Request, taskID string, pr deliveryMergedPR, observed time.Time, fact string) error {
	if fact == "" || observed.IsZero() || pr.URL == "" || !validCommitSHA(pr.HeadSHA) {
		return nil
	}
	rows, err := q.db().TaskOpenTechnicalBlockers(q.ctx(), &taskID)
	if err != nil {
		return err
	}
	for _, candidate := range rows {
		row, err := q.db().TaskQuestionForAnswer(q.ctx(), candidate.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.State != db.QuestionStateOpen || row.TombstonedAt != nil || observed.Before(row.AskedAt)) {
			continue
		}
		if err != nil {
			return err
		}
		data, err := taskBlockerDataOf(row)
		if err != nil {
			return err
		}
		key := sha256Text(pr.URL + "\x00" + pr.HeadSHA + "\x00" + fact)
		if _, seen := data.BlockerDelivery[key]; seen {
			continue
		}
		botID := data.BlockerBot
		if id, ok := strings.CutPrefix(deref(row.AddressedTo), "bot:"); ok {
			botID = id
		}
		if botID == "" {
			continue
		}
		if err := acquireTxLock(q, "bot:"+botID); err != nil {
			return err
		}
		b, err := readBotFull(q, botID)
		if errors.Is(err, errNotFound) || err == nil && (b.ProjectId != deref(row.ProjectID)) {
			dropReason := "stopped"
			if err == nil {
				dropReason = "project-mismatch"
			}
			name := "blocker-delivery"
			if logErr := q.db().TriggerLogSkip(q.ctx(), db.TriggerLogSkipParams{
				TriggerID: "wake:blocker-delivery", RequestID: "blocker-delivery:" + row.ID + ":" + key,
				LegacyRequestID: "blocker-delivery:" + row.ID + ":" + key, TriggerCreatedAt: tstz(time.Time{}),
				ProjectID: row.ProjectID, Reason: dropReason, Cause: ptr("needs_you"),
				TriggerName: &name, BotID: &botID,
			}); logErr != nil {
				return logErr
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := botAuthorityCheck(q, &b); err != nil {
			var denied *HTTPError
			if errors.As(err, &denied) && denied.Code < 500 {
				name := "blocker-delivery"
				if logErr := q.db().TriggerLogSkip(q.ctx(), db.TriggerLogSkipParams{
					TriggerID: "wake:blocker-delivery", RequestID: "blocker-delivery:" + row.ID + ":" + key,
					LegacyRequestID: "blocker-delivery:" + row.ID + ":" + key, TriggerCreatedAt: tstz(time.Time{}),
					ProjectID: row.ProjectID, Reason: "authority", Cause: ptr("needs_you"),
					TriggerName: &name, BotID: &botID,
				}); logErr != nil {
					return logErr
				}
				continue
			}
			return err
		}
		reason := fmt.Sprintf("%s · %s", fact, pr.URL)
		_, _, sent, err := admitBotWake(q, &b, botWakeReq{
			Cause: "needs_you", DedupKey: "blocker-delivery:" + row.ID + ":" + key, Thread: "task:" + taskID,
			Text:   fmt.Sprintf("Fleet observed %s for technical blocker %s. Check the current question and delivery. If the blocker is obsolete, use questions_withdraw with the question ID and a reason.", reason, deref(row.Code)),
			SentBy: "Fleet", Source: "trigger",
		})
		if err != nil {
			return err
		}
		if sent {
			if err := q.db().TaskBlockerDeliveryRecord(q.ctx(), db.TaskBlockerDeliveryRecordParams{ID: row.ID, Key: key, Reason: reason}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Publishing receipts cover exact-head status and closures observed outside periodic delivery reads.
func observePublishingTaskBlockers(q *Request, b *contract.PublishingHostRecord, observed time.Time) error {
	if deref(b.Action) != "status" && deref(b.Action) != "close_pr" {
		return nil
	}
	var fact string
	switch strings.ToLower(b.State) {
	case "merged":
		fact = "the change request merged"
	case "closed":
		fact = "the change request closed"
	case "open", "opened":
		pipeline := publishingFacts(*b).HeadPipeline
		if pipeline != nil && pipeline.SHA == b.HeadSha && pipeline.Status == "success" ||
			b.Provider == "github" && strings.EqualFold(deref(b.ChecksState), "SUCCESS") {
			fact = "the required pipeline passed"
		}
	}
	if fact == "" || !validCommitSHA(b.HeadSha) {
		return nil
	}
	pr := deliveryMergedPR{Repo: b.Repo, Branch: b.Branch, HeadSHA: b.HeadSha, URL: b.Url, Number: b.Number}
	matches, err := findTaskDeliveryMatches(q, []deliveryMergedPR{pr})
	if err != nil {
		return err
	}
	for _, match := range matches {
		if match.projectID == deref(b.ProjectId) {
			if err := observeTaskBlockerDelivery(q, match.taskID, pr, observed, fact); err != nil {
				return err
			}
		}
	}
	return nil
}

func taskBlockerDeliveryFact(pr deliveryMergedPR, ci deliveryEvidence) (string, time.Time) {
	switch {
	case pr.Stage == "ambiguous":
		return "", time.Time{}
	case pr.MergedAt != "":
		at, _ := time.Parse(time.RFC3339, pr.MergedAt)
		return "the change request merged", at
	case pr.Stage == "closed":
		at, _ := time.Parse(time.RFC3339, pr.ClosedAt)
		return "the change request closed", at
	}
	if r, ok := ci.Changes[pr.Number]; ok && !r.Closed && r.Branch == pr.Branch && r.Head == pr.HeadSHA &&
		r.Pipeline != nil && r.Pipeline.SHA == pr.HeadSHA && r.Pipeline.Status == "success" {
		at, _ := time.Parse(time.RFC3339, r.Pipeline.UpdatedAt)
		return "the required pipeline passed", at
	}
	// Fleet's public repository requires the ci.yml workflow. A successful unrelated workflow
	// or an auto-merge flag is insufficient. Consider the latest attempt, including active runs.
	if pr.Repo == githubPublicRepo {
		var latest ghRun
		for _, run := range ci.Runs {
			if run.HeadSHA == pr.HeadSHA && run.Branch == pr.Branch && strings.SplitN(run.Path, "@", 2)[0] == ".github/workflows/ci.yml" &&
				(run.ID > latest.ID || run.ID == latest.ID && run.Attempt > latest.Attempt) {
				latest = run
			}
		}
		if latest.Status == "completed" && latest.Conclusion == "success" {
			at, _ := time.Parse(time.RFC3339, latest.UpdatedAt)
			return "the required pipeline passed", at
		}
	}
	return "", time.Time{}
}

// fleetIssuedQuestion: the card was raised by Fleet itself, not by an agent or a person.
func fleetIssuedQuestion(row db.Question) bool {
	by := deref(row.AskedBy)
	return row.Kind == db.QuestionKindOperatorDecision && (by == "fleet" || strings.HasPrefix(by, "fleet:") || strings.HasPrefix(by, "system:"))
}

// withdrawableStallKinds are the stall kinds whose Fleet-issued work-stall card is purely technical.
// "question" stalls are excluded: the source question carries the decision.
var withdrawableStallKinds = []string{"idle", "blocked", handoffStall, silentStall, recoveryExhaustedStall, deliveryProofStall}

// ownerAuthorityCardKeys mark a card that carries an owner or person decision even when Fleet raised it.
var ownerAuthorityCardKeys = []string{"deliveryAuthority", "closedChange", "deliveryPremise", "productChoice",
	"taskFailureTriage", "access", "budget", "budgetAsk", "designOffer", "approval", "siteAccessKeys", "humanOnly", "reviewConvergence"}

// withdrawableFleetCard is the allowlist of Fleet-issued cards a PM or duty bot may withdraw. Only the
// technical work-stall recovery card qualifies (retry, diagnose or cancel; for example the
// recovery_exhausted "diagnose or cancel" card): escalation "work-stall", a stall of kind idle, blocked,
// handoff, silent or recovery_exhausted, and a stall Problem of the same project that records no
// owner-only reason. Everything else (authority, product and only-you escalations, delivery authority and
// the delivery cancel decision, product choices, task failure triage, access, budgets, design approvals,
// owner actions) stays with the owner or the asker.
func withdrawableFleetCard(q *Request, row db.Question) (bool, error) {
	if ownerActionOf(row.Options) != nil {
		return false, nil
	}
	data := recOf(json.RawMessage(row.Data))
	for _, k := range ownerAuthorityCardKeys {
		if jsonGiven(data[k]) {
			return false, nil
		}
	}
	var d workStallDecision
	if lenientDecode(row.Data, &d) != nil || !d.StallEscalation || d.Escalation != "work-stall" || d.Key == nil ||
		d.ProblemID == "" || !slices.Contains(withdrawableStallKinds, d.Key.Kind) || isDeliveryCancelDecision(row, d) {
		return false, nil
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var e workStallEvidence
	if lenientDecode(p.Data, &e) != nil || e.OwnerOnlyReason != ownerOnlyNone || deref(p.ProjectID) != deref(row.ProjectID) {
		return false, nil
	}
	return true, nil
}

// dutyMayWithdrawSystemQuestion: the project PM bot or a Problems-duty bot of the question's project may withdraw a
// Fleet-issued card on the withdrawableFleetCard allowlist whose condition no longer holds.
func dutyMayWithdrawSystemQuestion(q *Request, row db.Question, eid string) (bool, error) {
	project := deref(row.ProjectID)
	if !fleetIssuedQuestion(row) || project == "" {
		return false, nil
	}
	if ok, err := withdrawableFleetCard(q, row); err != nil || !ok {
		return false, err
	}
	bot, err := q.db().ExecutionBotID(q.ctx(), eid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // an unknown execution falls through to the other grants
	}
	if err != nil || bot == "" {
		return false, err
	}
	b, err := readBotFull(q, bot)
	if errors.Is(err, errNotFound) || err == nil && b.Paused {
		return false, nil // a paused bot withdraws nothing, by duty or as PM
	}
	if err != nil {
		return false, err
	}
	duties, err := problemDuties(q)
	if err != nil {
		return false, err
	}
	explicit := false
	for _, d := range duties {
		if slices.Contains(d.projects, project) {
			explicit = true
			if d.bot == bot {
				return true, nil // not paused: checked above
			}
		}
	}
	if !explicit && slices.ContainsFunc(duties, func(d problemDuty) bool { return d.bot == bot && d.system }) {
		return true, nil
	}
	if b.ProjectId != project {
		return false, nil
	}
	settings := projectSettingsOf(q, project)
	return settings != nil && b.Settings.ProfileId == firstString(presetSettingsOf(settings).Roles["pm"], "pm"), nil
}

// retainEnvironmentBlocker trusts the bound execution for task and host identity.
func retainEnvironmentBlocker(q *Request, eid, taskID, projectID, blocker, reason string) error {
	if blocker == string(contract.TaskResumePlacementPostgresqlFixture) && projectID != "fleet" {
		return fail(400, "PostgreSQL fixture placement is available only for Fleet tasks")
	}
	if err := lockExecutionTask(q, eid); err != nil {
		return err
	}
	if _, err := q.db().ExecutionLockState(q.ctx(), eid); err != nil {
		return err
	}
	run, err := q.db().ExecutionByID(q.ctx(), eid)
	if err != nil {
		return err
	}
	if run.Kind != db.ExecutionKindAgentRun || run.State != db.ExecutionStateRunning && run.State != db.ExecutionStateWaiting ||
		deref(run.TaskID) != taskID || deref(run.ProjectID) != projectID || deref(run.HostID) == "" {
		return fail(409, "Resume placement requires an active worker on this task and project")
	}
	task, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	if deref(task.ProjectID) != projectID || !openTask[string(task.State)] {
		return fail(409, "Resume placement requires an open task in this project")
	}
	session, err := dispatchSessionByID(q, deref(run.SessionID))
	if err != nil {
		return err
	}
	if deref(session.Role) != "worker" {
		return fail(403, "Only the task worker can report a resume placement requirement")
	}
	return q.db().ExecutionRetainEnvironmentBlocker(q.ctx(), db.ExecutionRetainEnvironmentBlockerParams{
		ExecutionID: eid, Blocker: blocker, Reason: reason,
	})
}

func taskNeedsPostgreSQLFixture(t db.Task, blockers []db.TaskEnvironmentBlockersRow) bool {
	var req taskCompletionReq
	_ = json.Unmarshal(t.CompletionRequirements, &req)
	return slices.Contains(req.RequiredCapabilities, contract.PostgreSQLFixtureTool) ||
		slices.ContainsFunc(blockers, func(b db.TaskEnvironmentBlockersRow) bool { return b.PostgresqlFixture })
}

func postgreSQLFixtureRefusal(host, platform string, capabilities []string) (RefusalCode, string, string) {
	if platform != string(contract.PlatformLinux) {
		return RefusalHostRequiredPlatform, "The Fleet PostgreSQL fixture requires a Linux executor", "host:" + host + ":required-platform"
	}
	if !contract.HasCapability(capabilities, contract.ToolCapability(contract.PostgreSQLFixtureTool)) {
		return RefusalHostTool, "No PostgreSQL fixture tools advertised on " + host, "host:" + host + ":tool:" + contract.PostgreSQLFixtureTool
	}
	return "", "", ""
}

func environmentHostRefusal(blockers []db.TaskEnvironmentBlockersRow, host, platform string) (RefusalCode, string, string) {
	for _, b := range blockers {
		if b.Linux && platform != string(contract.PlatformLinux) {
			return RefusalHostRequiredPlatform, "The task worker reported that this work requires Linux", "host:" + host + ":required-platform"
		}
	}
	for _, b := range blockers {
		if b.AvoidHost && b.HostID == host {
			reason := "The task worker asked to avoid " + host
			if b.AvoidReason != "" {
				reason += ": " + b.AvoidReason
			}
			return RefusalHostAvoided, reason, "host:" + host + ":avoided"
		}
	}
	return "", "", ""
}
