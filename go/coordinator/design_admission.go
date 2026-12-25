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

// Placement waits for the design workflow to admit the writer.
type designBuildWait struct{ reason string }

func (w *designBuildWait) Error() string { return w.reason }

// The failed start's savepoint has been rolled back. Cancel an unplaced writer
// only when there is no design work that can release its wait.
func retireOrphanedDesignWriter(q *Request, e *dispatchExecution, reason string) (bool, error) {
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return false, err
	}
	profile, _ := profileOf(s.AgentConfig)
	taskID := firstString(e.DeliveryID, s.DeliveryID, s.TaskID)
	if taskID == "" || fleetDesigner(deref(e.projectID()), profile.ID) {
		return false, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return false, err
	}
	task, err := taskLoad(q, taskID)
	if err != nil || !needsDesignSelection(task) {
		return false, err
	}
	choice, err := designSelection(q, task)
	if err != nil || hasDesignSelection(choice) || choice.State == db.QuestionStateOpen {
		return false, err
	}
	open, err := q.db().TaskOpenUnsealedDesignOffer(q.ctx(), &taskID)
	if err != nil || open {
		return false, err
	}
	active, err := q.db().DispActiveDesigner(q.ctx(), db.DispActiveDesignerParams{TaskID: taskID, DesignerProfile: designProfileID})
	if err != nil || active {
		return false, err
	}
	retained, err := q.db().TaskWriterWaitingOnLegacyDesignDeclaration(q.ctx(), db.TaskWriterWaitingOnLegacyDesignDeclarationParams{
		TaskID: taskID, ExecutionID: e.ID,
	})
	if err != nil || retained {
		return false, err
	}
	cancelled, err := executionTransition(q, e.ID, executionEvent{
		To: "cancelled", From: []string{"preparing"}, Observation: "confirmed", Problem: &reason,
	})
	if err != nil || !cancelled {
		return false, err
	}
	if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: e.ID}); err != nil {
		return false, err
	}
	return true, wakeTask(q, taskID)
}

const minorUIImpact = "minor-ui"
const minorUIEvidenceNotice = "Minor UI fast-track: retain ui-before-<head>.png, ui-after-<head>.png and ui-regression-<head>.md in this execution for the full candidate commit SHA. Capture a before and after pair for every affected state and retain any additional pairs with the task. Use the same route, state, fixture, viewport and theme on base and candidate. Run the regression tests on the candidate and record the revisions, screenshots, commands and passing results in the report."

func designImpactOf(requirements json.RawMessage) string {
	var r struct {
		VisualImpact string `json:"visualImpact"`
	}
	_ = json.Unmarshal(requirements, &r)
	return r.VisualImpact
}

const missingVisualImpactMessage = "Declare completionRequirements.visualImpact before the first implementation writer"

func undeclaredDesignImpact(t db.Task) bool {
	return deref(t.ProjectID) == "fleet" && designImpactOf(t.CompletionRequirements) == ""
}

func needsDesignSelection(t db.Task) bool {
	impact := designImpactOf(t.CompletionRequirements)
	return deref(t.ProjectID) == "fleet" && (impact == "visual" || impact == "unknown")
}

func minorUITask(t db.Task) bool {
	return deref(t.ProjectID) == "fleet" && designImpactOf(t.CompletionRequirements) == minorUIImpact
}

var errDesignImpactReduced = fail(409, "Task was reclassified and no longer needs a design turn")

var errTaskWaitingReviewReplan = &HTTPError{Code: 409, Msg: "The task is waiting for its review replan"}

var errPausedTaskTurn = fail(409, "The task is paused")

func taskAllowsSessionTurn(q *Request, s *agentSession, task string, starting bool) error {
	if task == "" {
		return nil
	}
	state, err := q.db().TaskStateForShare(q.ctx(), task)
	if err := taskStateAllowsWork(state, err); err != nil {
		return err
	}
	if starting && state == db.TaskStatePaused {
		return errPausedTaskTurn
	}
	if starting && err == nil {
		t, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		if taskStopped(t) {
			return errOutsideTaskTurn
		}
	}
	if s.Access != "read" && q.reviewReplanTask != task {
		t, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		if deref(t.WaitReason) == awaitingReviewReplan {
			return errTaskWaitingReviewReplan
		}
		if deref(t.WaitReason) == "question" {
			question, err := q.db().TaskReviewConvergenceQuestion(q.ctx(), task)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil && question.State == db.QuestionStateOpen {
				var data questionData
				if json.Unmarshal(question.Data, &data) == nil && data.ReviewConvergence != nil && data.ReviewConvergence.ReplanProblemID != "" {
					return fail(409, "The task is waiting for its review convergence decision")
				}
			}
		}
	}
	// taskAllowsWork share-locks the task against an impact update until turn admission commits.
	return taskDesignAllowsSessionTurn(q, s, task)
}

func taskDesignAllowsSessionTurn(q *Request, s *agentSession, task string) error {
	if task == "" || s.ProjectID != "fleet" {
		return nil
	}
	profile, _ := s.profile()
	if !fleetDesigner(s.ProjectID, profile.ID) {
		return nil
	}
	reduced, err := q.db().TaskDesignImpactReduced(q.ctx(), task)
	if err == nil && reduced {
		return errDesignImpactReduced
	}
	return err
}

func declareDesignImpact(q *Request, id, impact string, approvedQuestion bool) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	task, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	if deref(task.ProjectID) != "fleet" {
		return fail(400, "Design impact is a Fleet task declaration")
	}
	// Task completion requirements come from jsonb, so the first byte identifies the shape.
	legacy := len(task.CompletionRequirements) > 0 && task.CompletionRequirements[0] == '['
	if !jsonIsObject(task.CompletionRequirements) && !legacy {
		return fail(409, "Task completion requirements must be an object or legacy array to declare design impact")
	}
	previous := designImpactOf(task.CompletionRequirements)
	if previous == impact {
		return nil
	}
	switch task.State {
	case db.TaskStateCompleted, db.TaskStateCancelled, db.TaskStateFailed:
		return fail(409, "A terminal task cannot change its design declaration")
	}
	lighter := impact == "nonvisual" || impact == minorUIImpact
	if previous == "unknown" && lighter || previous == minorUIImpact && impact == "nonvisual" {
		return fail(409, "An enrolled visual task cannot move to a lighter workflow")
	}
	reducing := previous == "visual" && lighter
	var designCards []string
	if reducing {
		rows, err := q.db().DesignImpactQuestions(q.ctx(), db.DesignImpactQuestionsParams{TaskID: &id, Rework: ptr(designRework)})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.State == db.QuestionStateAnswered {
				return fail(409, "A task with a recorded design selection cannot move to a lighter workflow")
			}
			designCards = append(designCards, row.ID)
		}
	}
	prior, err := q.db().TaskPriorDesignWriterSessions(q.ctx(), &id)
	if err != nil {
		return err
	}
	if len(prior) > 0 {
		if needsDesignSelection(task) || impact != "visual" && impact != "unknown" {
			return fail(409, "After the first implementation writer, only promotion to full design is allowed")
		}
		if q.person == nil || !q.person.Owner && !(approvedQuestion && fullAccess(q.person)) {
			return fail(403, "Only the Fleet owner can promote a task after its first implementation writer")
		}
		if err := checkDesignPromotion(q, id); err != nil {
			return err
		}
		promotion := struct {
			Impact          string   `json:"impact"`
			RetiredSessions []string `json:"retiredSessions"`
		}{impact, prior}
		if err := audit(q, "task:"+id, "designImpactPromotion", previous, promotion, auditExtra{ProjectID: task.ProjectID}); err != nil {
			return err
		}
	}
	if err := q.db().TaskDeclareDesignImpact(q.ctx(), db.TaskDeclareDesignImpactParams{TaskID: id, Impact: impact}); err != nil {
		return err
	}
	if legacy && !lighter {
		// Keep the writers already queued on this task through the designer handoff.
		writers, err := q.db().TaskUnplacedDesignWriters(q.ctx(), &id)
		if err != nil {
			return err
		}
		declaration := struct {
			Impact         string   `json:"impact"`
			WaitingWriters []string `json:"waitingWriters,omitempty"`
		}{impact, writers}
		if err := audit(q, "task:"+id, "legacyDesignImpactDeclaration", previous, declaration, auditExtra{ProjectID: task.ProjectID}); err != nil {
			return err
		}
	}
	if reducing {
		if err := audit(q, "task:"+id, "designImpactReduction", previous, impact, auditExtra{ProjectID: task.ProjectID}); err != nil {
			return err
		}
		if err := questionsWithdraw(q, designCards); err != nil {
			return err
		}
		if err := problemClose(q, designPicturesCause(id)); err != nil {
			return err
		}
	}
	wakeDispatchAfter(q)
	return wakeTask(q, id)
}

func checkDesignPromotion(q *Request, task string) error {
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &task)
	if err != nil {
		return err
	}
	active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &task)
	if err != nil {
		return err
	}
	blocked, err := q.db().TaskDesignPromotionBlocked(q.ctx(), task)
	if err != nil {
		return err
	}
	deliveries, err := taskDeliveryStages(q, []string{task})
	if err != nil {
		return err
	}
	if pending || active || blocked || deliveries[task] != "" {
		return fail(409, "Promotion requires confirmed closure of linked work and an unpublished task without publishing commands")
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &task)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(offers))
	for _, offer := range offers {
		ids = append(ids, offer.ID)
	}
	return questionsWithdraw(q, ids)
}

// A design selection advances the task to its implementation conversation.
func designAnswerStartsImplementation(question db.Question) bool {
	if deref(question.Answer) == designRework {
		return false
	}
	var data struct {
		productChoiceData
		DesignOffer json.RawMessage `json:"designOffer"`
	}
	return json.Unmarshal(question.Data, &data) == nil &&
		(jsonGiven(data.DesignOffer) || data.Choice != nil && len(data.Choice.UnsealedArtifacts) > 0)
}

func designStageAllowsStart(t db.Task) error {
	if !openTask[string(t.State)] {
		return fail(409, "Design task is terminal")
	}
	if t.State == db.TaskStatePaused || t.HeldBy != nil {
		return &designBuildWait{"Design task is paused"}
	}
	return nil
}

func designRetiredSession(q *Request, t db.Task, session string) (bool, error) {
	if !needsDesignSelection(t) {
		return false, nil
	}
	return q.db().TaskDesignPromotionRetiredSession(q.ctx(), db.TaskDesignPromotionRetiredSessionParams{TaskID: t.ID, SessionID: session})
}

func activeDesignOffer(q *Request, task string) (db.Task, db.Question, error) {
	if task == "" {
		return db.Task{}, db.Question{}, nil
	}
	// Fence both intake enrollment and the first offer against dispatch.
	if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
		return db.Task{}, db.Question{}, err
	}
	t, err := taskLoad(q, task)
	if err != nil {
		return db.Task{}, db.Question{}, err
	}
	row, err := designSelection(q, t)
	if err == nil && row.ID == "" && needsDesignSelection(t) {
		err = designStageWait(q, task)
	}
	return t, row, err
}

// designStageWait names who acts before a selection: the owner once the designer's pictures are on a decision card,
// the designer before that and after a request for changes.
func designStageWait(q *Request, task string) error {
	offered, err := q.db().TaskOpenUnsealedDesignOffer(q.ctx(), &task)
	if err != nil {
		return err
	}
	if offered {
		return &designBuildWait{designWaitsForOwner}
	}
	return &designBuildWait{designWaitsForDesigner}
}

const (
	designWaitsForDesigner = "Waiting for design pictures from the designer"
	designWaitsForOwner    = "Waiting for the owner to choose a design"
)

const designPicturesRequest = "Fleet design stage: the designer finished without an open decision card. This task has no design pictures for the owner to choose from. Post the draft pictures you retained as one decision card: call question_ask with choice.options, choice.optionDetails (label, effect and imageArtifactIds for each option) and choice.unsealedArtifacts naming each option's stored draft artifacts. If no draft is stored yet, capture and store it first."

// askDesignerForPictures gives the task's designer one turn to post its drafts as a decision card when its last run
// succeeded without one. The request ID admits that turn once for each designer conversation. It reports a new turn.
func askDesignerForPictures(q *Request, t db.Task) (bool, error) {
	if !needsDesignSelection(t) {
		return false, nil
	}
	if choice, err := designSelection(q, t); err != nil || hasDesignSelection(choice) || choice.State == db.QuestionStateOpen {
		return false, err
	}
	if offered, err := q.db().TaskOpenUnsealedDesignOffer(q.ctx(), &t.ID); err != nil || offered {
		return false, err
	}
	card, err := q.db().DispLatestDesignCard(q.ctx(), &t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	// A withdrawal starts a fresh conversation. A rework answer reaches the designer through its reply wake.
	if card.State == db.QuestionStateWithdrawn || card.State == db.QuestionStateAnswered && deref(card.Answer) == designRework {
		return false, nil
	}
	id, err := q.db().DispLatestDesignerRun(q.ctx(), db.DispLatestDesignerRunParams{TaskID: t.ID, DesignerProfile: designProfileID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	designer, err := executionMaybe(q, id)
	if err != nil || designer == nil || designer.State != "succeeded" {
		return false, err
	}
	var turn *agentExecution
	err = withSavepoint(q, func(sub *Request) (err error) {
		turn, err = admitTaskContinuation(sub, t, designer, "design-pictures:"+t.ID, designPicturesRequest, fleetFor(sub, fleetTask))
		return err
	})
	var refused *HTTPError
	if errors.As(err, &refused) && refused.Code < 500 {
		// The conversation cannot take the turn: the wait text still names the designer, and designPicturesDeadEnd
		// tells the owner once the bounded wait is over.
		return false, nil
	}
	return err == nil && turn != nil && !turn.terminal(), err
}

// designPicturesWait bounds how long a design stage may sit with no decision card after the designer's last run.
const designPicturesWait = 30 * time.Minute

func designPicturesCause(task string) string { return "problem:design:" + task + ":no-pictures" }

// auditDesignPictures runs designPicturesDeadEnd for each listed task in the task lifecycle audit: the bounded wait
// needs no wake of its own and never holds a task wake open.
func auditDesignPictures(ctx context.Context, a *App, now time.Time) error {
	var rows []db.DesignPicturesWaitsRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		rows, err = q.db().DesignPicturesWaits(q.ctx(), db.DesignPicturesWaitsParams{DesignerProfile: designProfileID, Rework: designRework})
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, r := range rows {
		if !r.ProblemOpen && (r.Running || r.Since.Valid && now.Before(r.Since.Time.Add(designPicturesWait))) {
			continue // Nothing to raise yet and nothing to close.
		}
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskID); err != nil {
				return err
			}
			return designPicturesDeadEnd(q, now, r.TaskID)
		}))
	}
	return failed
}

// designPicturesDeadEnd opens one owner-visible problem when the designer's newest run succeeded without a decision
// card and none arrived within designPicturesWait, Fleet's one request for pictures included. The wait starts at the
// latest of the run's end, the task's last state change (so paused time does not count), a card withdrawal and a
// request turn that has not started. It never blocks or cancels anything. The problem closes when a card or a
// selection exists or the task closes; a new designer run without a card leaves it open.
func designPicturesDeadEnd(q *Request, now time.Time, id string) error {
	cause := designPicturesCause(id)
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return problemClose(q, cause)
	}
	if err != nil || deref(t.ProjectID) != "fleet" {
		return err // Only Fleet's own visual tasks have this design stage.
	}
	if !openTask[string(t.State)] || !needsDesignSelection(t) {
		return problemClose(q, cause)
	}
	if t.State == db.TaskStatePaused || t.HeldBy != nil {
		return nil // The owner holds the task: the open problem, if any, stays as it is.
	}
	choice, err := designSelection(q, t)
	if err != nil {
		return err
	}
	offered, err := q.db().TaskOpenUnsealedDesignOffer(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	if offered || hasDesignSelection(choice) || choice.State == db.QuestionStateOpen {
		return problemClose(q, cause)
	}
	rows, err := q.db().DesignPicturesWaits(q.ctx(), db.DesignPicturesWaitsParams{DesignerProfile: designProfileID, Rework: designRework, TaskID: &t.ID})
	if err != nil || len(rows) == 0 {
		return err
	}
	w := rows[0]
	// No designer run yet: placement and dispatch own that wait. A failed or cancelled run has its own recovery, and a
	// started turn is alive: the stall rules watch it.
	if w.RunState != string(db.ExecutionStateSucceeded) || w.Running || !w.Since.Valid || now.Before(w.Since.Time.Add(designPicturesWait)) {
		return nil
	}
	if open, err := q.db().ProblemIsOpen(q.ctx(), cause); err != nil || open {
		return err
	}
	subject := firstString(deref(t.Code), t.Title)
	return problemRaise(q, "design", Problem{Cause: cause, ProjectID: deref(t.ProjectID),
		Text: subject + " · The designer's last run ended without design pictures for the owner to choose from, and no decision card arrived within " +
			fmt.Sprintf("%d minutes", int(designPicturesWait.Minutes())) + ". Ask the designer in its conversation to post its drafts as a decision card, or cancel the task.",
		Data: map[string]string{"taskId": t.ID, "taskCode": deref(t.Code), "executionId": w.RunID, "sessionId": w.SessionID}})
}

func designSelection(q *Request, t db.Task) (db.Question, error) {
	if !needsDesignSelection(t) {
		return db.Question{}, nil
	}
	// The owner's choice of the designer's pictures admits until a later sealed offer is answered (design_unsealed.go).
	if unsealed, ok, err := unsealedDesignInForce(q, t.ID); err != nil || ok {
		return unsealed, err
	}
	row, err := q.db().LatestDesignOffer(q.ctx(), &t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, nil
	}
	return row, err
}

func hasDesignSelection(row db.Question) bool {
	return row.ID != "" && row.State == db.QuestionStateAnswered &&
		deref(row.AnsweredBy) != "" &&
		deref(row.Answer) != "" && deref(row.Answer) != designRework
}

func taskVisualStage(q *Request, t db.Task) (*contract.TaskVisualStage, error) {
	full := needsDesignSelection(t)
	if !full && !minorUITask(t) {
		return nil, nil
	}
	if t.State == db.TaskStateCompleted {
		return ptr(contract.TaskVisualStageDeliver), nil
	}
	if full {
		choice, err := designSelection(q, t)
		if err != nil {
			return nil, err
		}
		if !hasDesignSelection(choice) {
			if choice.State == db.QuestionStateOpen {
				return ptr(contract.TaskVisualStageDesignReview), nil
			}
			open, err := q.db().TaskOpenUnsealedDesignOffer(q.ctx(), &t.ID)
			if open && err == nil {
				return ptr(contract.TaskVisualStageDesignReview), nil
			}
			return ptr(contract.TaskVisualStageDesign), err
		}
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if latest.State == db.ExecutionStateSucceeded && latest.Observation == db.ObservationConfirmed && latest.Outcome != "failed" {
		_, err := visualResultEvidence(q, t, latest, "")
		if err == nil {
			return ptr(contract.TaskVisualStageDeliver), nil
		}
		var conflict *HTTPError
		if !errors.As(err, &conflict) || conflict.Code != 409 {
			return nil, err
		}
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ptr(contract.TaskVisualStageImplement), nil
	}
	if err != nil {
		return nil, err
	}
	pr, err := retainedDelivery(proof)
	if err != nil {
		return nil, err
	}
	if pr.Delivered {
		_, err := visualDeliveredResult(q, t, pr, false)
		if err == nil {
			return ptr(contract.TaskVisualStageDeliver), nil
		}
		var conflict *HTTPError
		if !errors.As(err, &conflict) || conflict.Code != 409 {
			return nil, err
		}
	}
	return ptr(contract.TaskVisualStageImplement), nil
}

func visualResultEvidence(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, head string) ([]string, error) {
	if run.Kind != db.ExecutionKindAgentRun || designStageExecution(run) {
		return nil, fail(409, "The visual task awaits a successful implementation execution")
	}
	if minorUITask(t) {
		return minorUIResultEvidence(q, t, run, head)
	}
	_, err := visualResultAdmissions(q, t, run.ID)
	return nil, err
}

func visualResultAdmissions(q *Request, t db.Task, executionID string) ([]string, error) {
	choice, err := designSelection(q, t)
	if err != nil {
		return nil, err
	}
	if !hasDesignSelection(choice) {
		return nil, fail(409, "The task awaits the Fleet owner's design selection")
	}
	var admission struct {
		Writer string   `json:"designBuildExecution"`
		Prior  []string `json:"priorDesignBuildExecutions"`
	}
	if err := json.Unmarshal(choice.Data, &admission); err != nil {
		return nil, err
	}
	if executionID != admission.Writer && !slices.Contains(admission.Prior, executionID) {
		return nil, fail(409, "The result was not admitted to implement the current design")
	}
	return append(admission.Prior, admission.Writer), nil
}

// minorUIResultEvidence: the publication gate reads the turn that marks the head ready or requests its merge, which
// can be a later turn than the one that pushed it. So when run holds no complete set for head, one turn of its
// conversation supplies it. Without such a set the refusal for run stands.
func minorUIResultEvidence(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, head string) ([]string, error) {
	ids, missing := minorUIEvidence(q, t, run.ID, head)
	var refused *HTTPError
	if head == "" || run.SessionID == nil || !errors.As(missing, &refused) || refused.Code != 409 {
		return ids, missing
	}
	turns, err := q.db().TaskConversationTurns(q.ctx(), db.TaskConversationTurnsParams{TaskID: &t.ID, SessionID: run.SessionID})
	if err != nil {
		return nil, err
	}
	for _, turn := range turns {
		ids, err := minorUIEvidence(q, t, turn, head)
		if err == nil {
			return ids, nil
		}
		if !errors.As(err, &refused) || refused.Code != 409 {
			return nil, err
		}
	}
	return nil, missing
}

func minorUIEvidence(q *Request, t db.Task, executionID, head string) ([]string, error) {
	artifacts, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &executionID, StoredOnly: true})
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, a := range artifacts {
		if a.Size <= 0 || a.TombstonedAt != nil || a.TaskID != nil && *a.TaskID != t.ID ||
			deref(a.ProjectID) != deref(t.ProjectID) {
			continue
		}
		media, _, _ := strings.Cut(a.MediaType, ";")
		files[a.Name+" "+media] = firstString(deref(a.LegacyID), a.ID)
	}
	if head != "" {
		return minorUIArtifactSet(files, head)
	}
	// Before a delivery is linked, use the newest complete candidate set.
	for i := len(artifacts) - 1; i >= 0; i-- {
		name, ok := strings.CutPrefix(artifacts[i].Name, "ui-regression-")
		candidate, markdown := strings.CutSuffix(name, ".md")
		if ok && markdown && validCommitSHA(candidate) {
			if ids, err := minorUIArtifactSet(files, candidate); err == nil {
				return ids, nil
			}
		}
	}
	return nil, fail(409, "Minor UI fast-track requires stored before and after screenshots and a regression report for one candidate head")
}

func minorUIArtifactSet(files map[string]string, head string) ([]string, error) {
	var ids []string
	for _, required := range []struct{ prefix, suffix, mime string }{
		{"ui-before-", ".png", "image/png"},
		{"ui-after-", ".png", "image/png"},
		{"ui-regression-", ".md", "text/markdown"},
	} {
		name := required.prefix + head + required.suffix
		id := files[name+" "+required.mime]
		if id == "" && required.suffix == ".md" {
			// Output collection labels a .md file text/plain; artifact_save labels it text/markdown.
			id = files[name+" text/plain"]
		}
		if id == "" {
			return nil, fail(409, "Minor UI fast-track requires stored "+name+" for this execution")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// admittedDesign checks the active decision of row for repo: a sealed selected option, or the owner's unsealed selection.
func admittedDesign(q *Request, row db.Question, repo string) (*contract.DesignReviewOption, *unsealedDesign, error) {
	unsealed, err := unsealedDesignRecord(row)
	if err != nil {
		return nil, nil, err
	}
	if unsealed != nil {
		return nil, unsealed, unsealedBuildSource(q, row, unsealed, repo)
	}
	selected, err := selectedBuildSource(q, row, repo)
	return selected, nil, err
}

func selectedBuildSource(q *Request, row db.Question, repo string) (*contract.DesignReviewOption, error) {
	s, err := designRecord(row)
	if err != nil {
		return nil, err
	}
	if s == nil || !hasDesignSelection(row) {
		if row.State == db.QuestionStateOpen {
			return nil, &designBuildWait{designWaitsForOwner}
		}
		return nil, designStageWait(q, deref(row.TaskID))
	}
	if ok, err := designChosenWithAuthority(q, deref(row.AnsweredBy)); err != nil {
		return nil, err
	} else if !ok {
		return nil, &designBuildWait{"The design selection was not made with Fleet owner authority"}
	}
	if repo != s.Request.Repository {
		return nil, &designBuildWait{"The build repository differs from the selected design"}
	}
	digest, err := designDigest(q, &s.Request, deref(row.ProjectID), deref(row.TaskID), deref(row.ExecutionID), true, false)
	if err != nil {
		return nil, err
	}
	if digest != s.Digest {
		return nil, &designBuildWait{"Selected design evidence has changed"}
	}
	for _, o := range s.Request.Options {
		if o.Key == deref(row.Answer) {
			return &o, nil
		}
	}
	return nil, &designBuildWait{"No retained source matches the selected option"}
}

func designWriter(row db.Question) (string, error) {
	var d struct {
		Execution string `json:"designBuildExecution"`
	}
	err := json.Unmarshal(row.Data, &d)
	return d.Execution, err
}

const designInputDirectory = "design-review"

// claimDesignInputs runs in the transaction that creates a start. The claim belongs to the
// execution, and a replacement command for that execution needs fresh exclusive targets.
// It also answers the notice of an unsealed selection; a sealed selection has none.
func claimDesignInputs(q *Request, task, id, commandID, repo string) ([]contract.InputArtifact, string, error) {
	t, row, err := activeDesignOffer(q, task)
	if err != nil {
		return nil, "", err
	}
	if undeclaredDesignImpact(t) {
		prior, err := q.db().TaskPriorDesignWriterSessions(q.ctx(), &task)
		if err != nil {
			return nil, "", err
		}
		if len(prior) == 0 {
			return nil, "", &designBuildWait{missingVisualImpactMessage}
		}
	}
	if needsDesignSelection(t) {
		if err := designStageAllowsStart(t); err != nil {
			return nil, "", err
		}
	}
	if minorUITask(t) {
		return nil, minorUIEvidenceNotice, nil
	}
	if row.ID == "" {
		return nil, "", nil
	}
	selected, unsealed, err := admittedDesign(q, row, repo)
	if err != nil {
		return nil, "", err
	}
	writer, err := designWriter(row)
	if err != nil {
		return nil, "", err
	}
	// An unsealed selection's own writer is among those unsealedWriterActive checks, where a deleted one has ended.
	if writer != "" && writer != id && unsealed == nil {
		previous, err := getExecution(q, writer)
		if err != nil {
			return nil, "", err
		}
		if !previous.terminal() {
			return nil, "", &designBuildWait{"Another execution is implementing this design"}
		}
	}
	// A writer of an unsealed selection keeps the task exclusive after a newer decision replaces its admission.
	if active, err := unsealedWriterActive(q, task, id); err != nil || active {
		if err == nil {
			err = &designBuildWait{"Another execution is implementing this design"}
		}
		return nil, "", err
	}
	prefix := designInputDirectory + "/" + id + "/" + commandID + "/"
	if writer != id {
		if err := q.db().AssignDesignWriter(q.ctx(), db.AssignDesignWriterParams{QuestionID: row.ID, ExecutionID: id}); err != nil {
			return nil, "", err
		}
	}
	if unsealed != nil {
		return unsealed.inputs(prefix), unsealedDesignNotice(row, unsealed), nil
	}
	inputs := []contract.InputArtifact{{ArtifactId: selected.SourceArtifactId, Path: prefix + "selected-source"}}
	for i, c := range selected.Cases {
		inputs = append(inputs, contract.InputArtifact{ArtifactId: c.RecipeArtifactId, Path: prefix + fmt.Sprintf("case-%d-recipe.json", i+1)})
	}
	return inputs, "", nil
}

func attachDesignSources(q *Request, task string, e *dispatchExecution, host, commandID string, p *contract.StartPayload) error {
	if task == "" {
		return nil
	}
	var snap projectSnapshot
	var settings runSettings
	_ = lenientDecode(e.ProjectSnapshot, &snap)
	_ = lenientDecode(snap.Settings, &settings)
	ref, _ := forgeSelectedRepoRef(settings, host)
	inputs, notice, err := claimDesignInputs(q, task, e.ID, commandID, ref.Host+"/"+ref.Slug)
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		if notice != "" {
			p.Text = ptr(deref(p.Text) + "\n\n" + notice)
		}
		return nil
	}
	retired, err := q.db().TaskDesignPromotionRetiredSession(q.ctx(), db.TaskDesignPromotionRetiredSessionParams{TaskID: task, SessionID: e.SessionID})
	if err != nil {
		return err
	}
	if retired {
		return fail(409, "Start a fresh implementation conversation for the promoted design")
	}
	for _, old := range p.Inputs {
		if strings.HasPrefix(old.Path, designInputDirectory+"/") || old.Path == designInputDirectory {
			return fail(409, "Input path collides with the selected design")
		}
	}
	p.Inputs = append(p.Inputs, inputs...)
	var text strings.Builder
	text.WriteString(deref(p.Text))
	if notice == "" {
		notice = "\n\nUse these selected design inputs for the current turn.\n"
	}
	text.WriteString(notice)
	for _, input := range inputs {
		fmt.Fprintf(&text, "\n- `$FLEET_INPUT_DIR/%s`", input.Path)
	}
	p.Text = ptr(text.String())
	return nil
}

// A replacement or withdrawal invalidates a writer's former selection before a new publishing command is issued.
func checkDesignPublication(q *Request, task, id, repo, action, head string) error {
	t, row, err := activeDesignOffer(q, task)
	if err == nil && row.ID == "" {
		if minorUITask(t) && (action == "mark_ready" || action == "request_merge") {
			if !forgeSHAPattern.MatchString(head) {
				return fail(409, "Minor UI fast-track requires the exact candidate head")
			}
			_, err = minorUIEvidence(q, t, id, head)
		}
		return err
	}
	if err == nil {
		err = activeDesignTask(q, task, deref(row.ProjectID))
	}
	if err == nil {
		_, _, err = admittedDesign(q, row, repo)
	}
	var pending *designBuildWait
	if errors.As(err, &pending) {
		return fail(409, pending.reason)
	}
	if err != nil {
		return err
	}
	writer, err := designWriter(row)
	if err != nil {
		return err
	}
	if id == "" || id != writer {
		return fail(409, "This execution has no build admission for the active design")
	}
	return nil
}

var fleetDesignTools = []string{"node", "pnpm", "browser"}

func fleetDesignCheckout(settings runSettings, host string) string {
	for _, repo := range settings.Repos {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if !ok || ref.Host+"/"+ref.Slug != fleetDesignRepository {
			continue
		}
		path := ""
		for _, env := range settings.Environments {
			if env.HostID != host || env.CheckoutPath == "" || env.Repo != nil && *env.Repo != repo.ID {
				continue
			}
			if path != "" {
				return "" // The preview requires an unambiguous checkout.
			}
			path = env.CheckoutPath
		}
		return path
	}
	return ""
}

// restrictFleetDesignStart narrows the preview's payload without changing shared project grants.
func restrictFleetDesignStart(p *contract.StartPayload, cfg rawObject, host string) error {
	if p.Project == nil || cfg == nil || deref(p.Harness) != "codex" {
		return fail(403, "Fleet design requires a sandboxed Codex project checkout")
	}
	var worktree contract.ProjectWorktree
	_ = json.Unmarshal(p.Project["worktree"], &worktree)
	p.Project["worktree"] = jsonBytes(contract.ProjectWorktree{
		BaseRef: worktree.BaseRef, StartFromOrigin: worktree.StartFromOrigin, EnvMode: ptr("worktree"),
	})
	p.Project["execution"] = jsonBytes(contract.ProjectExecution{
		Forge: ptr(false), Tools: fleetDesignTools, Profiles: []string{designProfileID},
	})
	var repos []contract.ProjectRepo
	var environments []contract.ProjectEnvironment
	if json.Unmarshal(p.Project["repos"], &repos) != nil || json.Unmarshal(p.Project["environments"], &environments) != nil {
		return fail(409, "Fleet design requires a configured Fleet repository and checkout")
	}
	var previewRepo *contract.ProjectRepo
	for _, repo := range repos {
		ref, ok := contract.ParseRepoRemote(deref(repo.Remote), deref(repo.Forge), deref(repo.Host))
		if ok && ref.Host+"/"+ref.Slug == fleetDesignRepository {
			previewRepo = &repo
			break
		}
	}
	if previewRepo == nil {
		return fail(403, "Fleet design requires the configured Fleet repository")
	}
	previewRepo.Connection = nil
	checkouts := []contract.ProjectEnvironment{}
	for _, env := range environments {
		if deref(env.HostId) == host && deref(env.CheckoutPath) != "" && (env.Repo == nil || deref(env.Repo) == deref(previewRepo.Id)) {
			checkouts = append(checkouts, contract.ProjectEnvironment{HostId: env.HostId, CheckoutPath: env.CheckoutPath, Repo: previewRepo.Id})
		}
	}
	if len(checkouts) != 1 {
		return fail(409, "Fleet design requires one configured Fleet checkout on this host")
	}
	// The executor stages pinned context from local Git objects before starting Codex.
	// Keep those named bindings after the primary checkout, without Git connections.
	previewRepos := []contract.ProjectRepo{*previewRepo}
	if raw := p.Project["contextSources"]; jsonGiven(raw) {
		sources, err := contract.ParseContextSources(raw)
		if err != nil {
			return fail(409, "Fleet design requires valid pinned context sources")
		}
		for _, source := range sources {
			if source.Repo == deref(previewRepo.Id) {
				continue
			}
			for _, repo := range repos {
				if deref(repo.Id) == source.Repo {
					repo.Connection = nil
					previewRepos = append(previewRepos, repo)
				}
			}
			for _, env := range environments {
				if deref(env.HostId) == host && deref(env.Repo) == source.Repo && deref(env.CheckoutPath) != "" {
					checkouts = append(checkouts, contract.ProjectEnvironment{HostId: env.HostId, CheckoutPath: env.CheckoutPath, Repo: env.Repo})
				}
			}
		}
	}
	p.Project["repos"], p.Project["environments"] = jsonBytes(previewRepos), jsonBytes(checkouts)
	p.WorkingDirectory = nil
	p.Setup, p.Branch, p.GitNetwork = ptr("skip"), ptr(false), ptr(false)
	cfg["settings"] = jsonBytes(struct {
		Sandbox bool `json:"sandbox"`
	}{true})
	cfg["collaborationTools"] = jsonBytes(false)
	cfg["mcpServers"] = jsonBytes([]contract.ProfileMcpGrant{})
	cfg["fleetTools"] = jsonBytes(true)
	delete(cfg, "delegationProfiles")
	return nil
}
