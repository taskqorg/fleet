package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type designRepair struct {
	Selection string   `json:"selection,omitempty"`
	Designer  string   `json:"designer,omitempty"`
	Previous  []string `json:"previous"`
	Hashes    []string `json:"hashes,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

func (r designRepair) fallback() string {
	if r.Reason == "" {
		return ""
	}
	return "\n\n" + r.Reason + " The managing bot or coordinator must recover the handoff."
}

func planDesignRepair(q *Request, ask *questionAsk, previous []string) (designRepair, error) {
	repair := designRepair{Previous: previous}
	t, err := taskLoad(q, ask.TaskID)
	if err != nil {
		return repair, err
	}
	reason, err := waitReason(q, t.ID)
	if err != nil {
		return repair, err
	}
	if taskStopped(t) || reason != "" {
		repair.Reason = "The task is stopped or has an earlier prerequisite."
		return repair, nil
	}
	writer, err := sessionByID(q, deref(ask.SessionID))
	if err != nil {
		return repair, err
	}
	if writer.TaskID != t.ID || writer.ProjectID != ask.ProjectID || writer.Role != "worker" || writer.Access != "write" {
		return repair, fail(403, "A selected-reference repair must come from the task's implementation writer")
	}
	selection, err := designSelection(q, t)
	if err != nil {
		return repair, err
	}
	selected, err := unsealedDesignRecord(selection)
	if err != nil {
		return repair, err
	}
	if selected == nil || len(selected.Artifacts) == 0 {
		repair.Reason = "The task has no current retained selection."
		return repair, nil
	}
	if err := unsealedBuildSource(q, selection, selected, selected.Repository); err != nil {
		if wait, ok := err.(*designBuildWait); ok {
			repair.Reason = wait.Error()
			return repair, nil
		}
		return repair, err
	}
	pins, ok, err := unsealedDesignArtifacts(q, ask.ProjectID, t.ID, previous)
	if err != nil {
		return repair, err
	}
	if !ok {
		return repair, fail(409, "The previous package must be stored on this task")
	}
	var designer string
	for _, pin := range selected.Artifacts {
		produced, err := designRepairProducer(q, pin.ArtifactId)
		if err != nil {
			return repair, err
		}
		if produced == "" || (designer != "" && produced != designer) {
			repair.Reason = "The current selection does not identify one original designer."
			return repair, nil
		}
		designer = produced
		repair.Hashes = append(repair.Hashes, pin.Sha256)
	}
	for _, pin := range pins {
		repair.Hashes = append(repair.Hashes, pin.Sha256)
	}
	recipient, err := sessionMaybe(q, designer)
	if err != nil {
		return repair, err
	}
	allowed, err := taskSessionAuthorized(q, recipient)
	if err != nil {
		return repair, err
	}
	if !allowed || recipient.TaskID != t.ID || recipient.ProjectID != ask.ProjectID ||
		recipient.Role != "designer" || recipient.Branch == nil || *recipient.Branch || recipient.PendingTransition != nil {
		repair.Reason = "The original detached designer is unavailable for this task."
		return repair, nil
	}
	profile, _ := recipient.profile()
	canSend, err := mayDirectTaskRun(q, q.person, *recipient, nil)
	if err != nil {
		return repair, err
	}
	if !canSend || !fleetDesigner(ask.ProjectID, profile.ID) {
		repair.Reason = "The current project and conversation grants do not permit the handoff."
		return repair, nil
	}
	repair.Selection, repair.Designer = selection.ID, designer
	return repair, nil
}

func designRepairProducer(q *Request, id string) (string, error) {
	a, err := q.db().ArtByID(q.ctx(), id)
	if err != nil || deref(a.ExecutionID) == "" {
		return "", err
	}
	run, err := executionMaybe(q, *a.ExecutionID)
	if err != nil || run == nil {
		return "", err
	}
	profile, _ := profileOf(run.AgentConfig)
	if run.TaskID != deref(a.TaskID) || run.ProjectID != deref(a.ProjectID) || !fleetDesigner(run.ProjectID, profile.ID) {
		return "", nil
	}
	return run.SessionID, nil
}

func sendDesignRepair(q *Request, ask questionAsk, repair designRepair) error {
	text := fmt.Sprintf("Repair retained evidence for the unchanged design selection %s. Task blocker %s.\n\n%s\n\nRead the attached previous package. Retain new supplemental originals and call question_ask with blocker technical, designRepair.questionId set to the task blocker ID, and designRepair.artifactIds naming the new files. Changes to the approved design still need the ordinary design decision.",
		repair.Selection, ask.ID, ask.Text)
	id := "design-repair:" + ask.ID
	oldTask := q.agentRunTask
	q.agentRunTask = ask.TaskID // question_ask already verified the execution-to-task link.
	defer func() { q.agentRunTask = oldTask }()
	// The bound writer's existing authority is checked by planDesignRepair and again by ordinary message admission.
	// Keep the normal sender attribution and the task's Holds. This is work requested within the same task.
	_, err := agentSubmitFrom(q, &contract.MessageSendRequest{
		SessionId: &repair.Designer, RequestId: &id, Text: &text, Attachments: repair.Previous,
	}, "", "", nil, nil, asks(q, fleetWake))
	return err
}

func designRepairAnswer(q *Request, row db.Question, repair designRepair, answer string, ids []any) (string, error) {
	receipt := "design-repair:" + row.ID
	messages, err := messagesBySession(q, repair.Designer, &receipt)
	if err != nil {
		return "", err
	}
	if len(messages) != 1 || messages[0].ExecutionID == "" {
		return "", fail(409, "The designer handoff has not finished")
	}
	runID := messages[0].ExecutionID
	run, err := getExecution(q, runID)
	if err != nil {
		return "", err
	}
	if len(ids) == 0 {
		if !run.terminal() {
			return "", fail(409, "The designer handoff has not finished")
		}
		// The ordinary question authority already applies. This reply carries an instruction,
		// without attesting that the original designer supplied a corrected package.
		return "The designer handoff ended without a supplemental package. Next step:\n" + answer, nil
	}
	if q.agent != "execution:"+runID {
		return "", fail(403, "The repair must come from the turn that received this handoff")
	}
	taskID, project := deref(row.TaskID), deref(row.ProjectID)
	if run.SessionID != repair.Designer || run.TaskID != taskID || run.ProjectID != project {
		return "", fail(403, "The repair must come from the original designer on this task")
	}
	profile, _ := profileOf(run.AgentConfig)
	if !fleetDesigner(project, profile.ID) || row.State != db.QuestionStateAnswered &&
		(run.terminal() || isTrue(run.StopRequested) || isTrue(run.TaskStopRequested)) {
		return "", fail(403, "The repair must come from an active Fleet designer")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return "", err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return "", err
	}
	selection, err := designSelection(q, t)
	if err != nil {
		return "", err
	}
	if taskStopped(t) || !openTask[string(t.State)] || selection.ID != repair.Selection {
		return "", fail(409, "The original repair no longer matches the active task and selection")
	}
	selected, err := unsealedDesignRecord(selection)
	if err != nil {
		return "", err
	}
	if selected == nil {
		return "", fail(409, "The design selection is unavailable")
	}
	if err := unsealedBuildSource(q, selection, selected, selected.Repository); err != nil {
		return "", err
	}
	var reply strings.Builder
	fmt.Fprintf(&reply, "%s\n\nSupplemental package for unchanged design selection %s:\n", answer, repair.Selection)
	for _, id := range ids {
		apiID, ok := id.(string)
		if !ok || !idOK(apiID) {
			return "", fail(400, "Expected original artifact IDs")
		}
		a, err := q.db().DesignOfferArtifact(q.ctx(), apiID)
		if err != nil {
			return "", err
		}
		if a.Role != "original" || a.State != "stored" || a.DeletedAt != nil || a.Size <= 0 ||
			deref(a.TaskID) != taskID || deref(a.ProjectID) != project || deref(a.ExecutionID) != runID ||
			!validDesignHash(a.ContentHash) || slices.Contains(repair.Hashes, a.ContentHash) {
			return "", fail(409, "The repair requires new original bytes retained by this designer on this task")
		}
		fmt.Fprintf(&reply, "- %s (SHA-256 %s)\n", a.ID, a.ContentHash)
	}
	return reply.String(), nil
}

// Check both placement and first handout while the ordinary start lock holds the task.
func taskStartBlocked(q *Request, executionID string) (bool, error) {
	if blocked, err := q.db().TaskStartPauseBlocked(q.ctx(), executionID); err != nil || blocked {
		return blocked, err
	}
	repair, err := q.db().DesignRepairStartQuestion(q.ctx(), &executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reason, err := waitReasonIgnoring(q, deref(repair.TaskID), repair.ID)
	return reason != "", err
}
