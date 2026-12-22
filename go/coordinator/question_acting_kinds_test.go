package main

import (
	"errors"
	"slices"
	"testing"
)

// Every question's answer changes work (T-FLT-1224): the allowed kinds, and each creation shape that has no handler.
func TestQuestionAnswerActsAtCreation(t *testing.T) {
	want := []string{"operator_decision", "agent_question", "acceptance", "rating", "secret"}
	if !slices.Equal(actingQuestionKinds, want) {
		t.Fatalf("allowed kinds = %v, want %v", actingQuestionKinds, want)
	}
	run, session := "run-1", "session-1"
	asked := "execution:" + run
	for _, c := range []struct {
		name string
		ask  questionAsk
		acts bool
	}{
		{"unknown kind", questionAsk{Kind: "notice", TaskID: "task-1"}, false},
		{"empty kind", questionAsk{Kind: "", TaskID: "task-1"}, false},
		{"project decision without task, asker or action", questionAsk{Kind: "operator_decision", ProjectID: "specq", AskedBy: new("owner@test")}, false},
		{"project decision with empty data", questionAsk{Kind: "operator_decision", ProjectID: "specq", Data: []byte(`{}`)}, false},
		{"host override notice", questionAsk{Kind: "operator_decision", Options: jsonBytes([]string{"ok"}), Data: []byte(`{"notice":"owner-override"}`)}, false},
		{"project-only product choice", questionAsk{Kind: "operator_decision", ProjectID: "specq", AskedBy: new("owner@test"),
			Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, false},
		{"project-only choice with same pictures", questionAsk{Kind: "operator_decision", ProjectID: "specq",
			Data: []byte(`{"productChoice":{"options":["A"]},"samePicturesAs":"Q-1"}`)}, false},
		{"task product choice", questionAsk{Kind: "operator_decision", TaskID: "task-1", Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, true},
		{"product choice asked from a run", questionAsk{Kind: "agent_question", ExecutionID: &run, SessionID: &session, AskedBy: &asked,
			Data: []byte(`{"productChoice":{"options":["A","B"]}}`)}, true},
		{"taskless launch flag alone", questionAsk{Kind: "agent_question", ProjectID: "specq", Data: []byte(`{"taskLaunch":true}`)}, false},
		{"session without its asking run", questionAsk{Kind: "agent_question", ProjectID: "specq", SessionID: &session, AskedBy: new("owner@test")}, false},
		{"task decision", questionAsk{Kind: "operator_decision", TaskID: "task-1"}, true},
		{"asked from a run", questionAsk{Kind: "agent_question", ExecutionID: &run, SessionID: &session, AskedBy: &asked}, true},
		{"Problem decision", questionAsk{Kind: "operator_decision", Data: []byte(`{"problemId":"p-1"}`)}, true},
		{"approval", questionAsk{Kind: "operator_decision", ProjectID: "specq", Data: []byte(`{"approval":{"requestId":"r"}}`)}, true},
		{"acceptance", questionAsk{Kind: "acceptance", TaskID: "task-1"}, true},
		{"rating", questionAsk{Kind: "rating"}, true},
		{"secret", questionAsk{Kind: "secret", ProjectID: "specq"}, true},
	} {
		err := checkQuestionAnswerActs(c.ask)
		var refusal *HTTPError
		if c.acts && err != nil {
			t.Errorf("%s refused: %v", c.name, err)
		}
		if !c.acts && (!errors.As(err, &refusal) || refusal.Code != 400) {
			t.Errorf("%s created without an acting answer: %v", c.name, err)
		}
	}
}
