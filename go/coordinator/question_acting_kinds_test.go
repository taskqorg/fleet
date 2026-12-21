package main

import (
	"errors"
	"fleet/contract"
	"slices"
	"testing"
)

func TestActingQuestionKinds(t *testing.T) {
	want := []string{"operator_decision", "agent_question", "acceptance", "rating", "secret"}
	if !slices.Equal(actingQuestionKinds, want) {
		t.Fatalf("allowed kinds = %v, want %v", actingQuestionKinds, want)
	}
	for _, k := range want {
		if err := checkActingQuestionKind(k); err != nil {
			t.Errorf("%s refused: %v", k, err)
		}
	}
	for _, k := range []string{"", "notice", "deadline", "info"} {
		if err := checkActingQuestionKind(k); err == nil {
			t.Errorf("kind %q accepted without an acting handler", k)
		}
	}
}

// Diagnose is offered only when the duty bot would be admitted now (T-FLT-1224).
func TestStallDiagnoseOfferedOnlyWhenBotAdmitted(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID := newID()
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Duty PM", "purpose": "Verify diagnose offer", "profileId": "pm"}}, owner, &saved)
	admitted := func() error {
		return e.app.store.Write(e.ctx, nil, []string{"bot:" + botID}, func(q *Request) error {
			b, err := readBotFull(q, botID)
			if err != nil {
				return err
			}
			return stallWakeAdmitted(&b)
		})
	}
	if err := admitted(); err != nil {
		t.Fatalf("an active duty bot must be admitted: %v", err)
	}
	var paused contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &paused)
	var refusal *HTTPError
	if err := admitted(); !errors.As(err, &refusal) || refusal.Code != 409 {
		t.Fatalf("a paused bot must make Diagnose unavailable (409), got %v", err)
	}
}
