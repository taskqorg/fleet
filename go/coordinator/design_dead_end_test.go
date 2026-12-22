package main

import (
	"testing"

	"fleet/contract"
)

// rewakeTask makes the task's lifecycle wake due again, as a run's end or an answer does.
func rewakeTask(t *testing.T, e *testCoordEnv, task string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES ('task:'||$1,'task',$1,$1,'fleet')
		ON CONFLICT (id) DO UPDATE SET disposition=NULL, attempts=0, last_error=NULL, next_attempt_at=now(), revision=task_wake.revision+1`, task)
}

// postDesignCard is the designer's decision card with its one stored picture.
func postDesignCard(t *testing.T, e *testCoordEnv, designer, picture string) string {
	t.Helper()
	request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	request.agent = "execution:" + designer
	const option = "draft"
	asked, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
		ProjectId: "fleet", RequestId: "dead-end-card:" + designer, Text: "Use this layout?", Choice: &contract.ProductChoice{
			Decision: ptr("Use this layout?"), OnSilence: ptr("Implementation waits for a decision."), Options: []string{option},
			OptionDetails: map[string]contract.ProductChoiceOption{
				option: {Label: ptr("Accept this layout"), Effect: ptr("Build the proposed layout."), ImageArtifactIds: []string{picture}},
			},
			UnsealedArtifacts: map[string][]string{option: {picture}},
		},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return asked.(contract.QuestionAskReply).Id
}
