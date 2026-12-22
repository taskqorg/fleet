package main

import (
	"errors"
	"strings"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// writerDecisionMarker opens the line of a worker report that asks for a decision. The rest of the line is the
// question. The options are fixed: fix it here, someone else decides, or split the work.
const writerDecisionMarker = "decision needed"

var writerDecisionOptions = []string{"Fix here", "Someone else decides", "Split the work"}

// writerDecisionRequest: the question text of the first "Decision needed: ..." line of a worker summary.
func writerDecisionRequest(summary string) (string, bool) {
	for _, line := range strings.Split(summary, "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "-*#> ")
		if len(line) < len(writerDecisionMarker) || !strings.EqualFold(line[:len(writerDecisionMarker)], writerDecisionMarker) {
			continue
		}
		if text := strings.TrimSpace(strings.TrimLeft(line[len(writerDecisionMarker):], ":-— ")); text != "" {
			return text, true
		}
	}
	return "", false
}

// recordWriterDecision turns a decision request in a writer's report into a question for the task's managing
// bot (the project master), so it does not stay only in report text. One question per execution.
func recordWriterDecision(q *Request, executionID, taskID, projectID string, summary *string) error {
	text, ok := writerDecisionRequest(deref(summary))
	if !ok {
		return nil
	}
	if exists, err := q.db().QuestionRequestExists(q.ctx(), db.QuestionRequestExistsParams{TaskID: taskID, RequestID: "writer-decision:" + executionID}); err != nil || exists {
		return err // a repeated report of the same turn asks once
	}
	ask := questionAsk{
		Kind: "operator_decision", Text: text, TaskID: taskID, ProjectID: projectID,
		ExecutionID: ptr(executionID), AskedBy: ptr("execution:" + executionID),
		RequestID: ptr("writer-decision:" + executionID), Options: jsonBytes(writerDecisionOptions),
	}
	// A task without a managing bot goes to the project's PM bot (askQuestionAs addresses a managing bot itself).
	if bot, err := q.db().TaskManagingBot(q.ctx(), taskID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	} else if bot == "" && projectID != "" {
		bots, err := q.db().ProjectPMBots(q.ctx(), projectID)
		if err != nil {
			return err
		}
		if len(bots) > 0 {
			ask.AddressedTo = ptr("bot:" + bots[0])
		}
	}
	_, err := askQuestionAs(q, ask)
	return err
}
