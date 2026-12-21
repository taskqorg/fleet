package main

import (
	"errors"
	"fleet/contract"
	"slices"
	"testing"
	"time"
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

// The stall card's choices follow who would be admitted now (T-FLT-1224).
func TestStallCardChoicesFollowAdmission(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	const manager = "d1111111-2222-4333-8444-555555555556"
	const hal0 = "d2222222-2222-4333-8444-555555555556"
	for _, bot := range []struct{ id, name string }{{manager, "Fleet PM"}, {hal0, "HAL0"}} {
		settings := doc{"name": bot.name, "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}
		if bot.id == hal0 {
			settings["duty"] = doc{"problems": doc{"system": true}}
		}
		e.opInto(t, "bot_settings_save", doc{"botId": bot.id, "projectId": "specq", "baseRevision": 0, "settings": settings}, headers, &doc{})
	}
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id='specq',title='Verify the workspace',code=NULL WHERE id=$1`, id)
	lifecycleSQL(t, e, `UPDATE session SET project_id='specq' WHERE id=$1`, sid)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='specq', started_at=NULL,ended_at=now(),
	  data=jsonb_build_object('report',jsonb_build_object('outcome','failed','summary','Invented failure')) WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind,created_by)
	 VALUES($1,$2,'specq','managed',$3)`, manager, id, testOwnerEmail)
	now := time.Now()
	pass := func() {
		t.Helper()
		if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	var automatic string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM task_recovery WHERE task_id=$1 AND turns=1`, id).Scan(&automatic); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',observation='confirmed',started_at=NULL,ended_at=now(),
	  data=data||jsonb_build_object('report',jsonb_build_object('outcome','failed','summary','Invented failure')) WHERE id=$1`, automatic)
	pass()
	choices := func(candidates ...string) []string {
		t.Helper()
		var out []string
		err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "worker_incomplete"))
			if err != nil {
				return err
			}
			_, _, d, _, err := stallDecisionContext(q, p, "", false)
			if err != nil {
				return err
			}
			recipient := *q
			recipient.person = q.peopleSnapshot().person(ownerEmail(q))
			_, out, err = eligibleWorkStallActions(&recipient, p, d, candidates)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	pause := func(bot string, paused bool) {
		e.opInto(t, "bot_pause", doc{"botId": bot, "paused": paused}, headers, &contract.BotPauseReply{})
	}
	all := []string{"retry", "diagnose", "master", "cancel"}
	if got := choices(all...); !slices.Contains(got, "diagnose") || slices.Contains(got, "master") {
		t.Fatalf("an admitted duty bot offers Diagnose and no master choice, got %v", got)
	}
	pause(hal0, true)
	if got := choices(all...); slices.Contains(got, "diagnose") || !slices.Contains(got, "master") || !slices.Contains(got, "cancel") {
		t.Fatalf("with the duty bot paused: no Diagnose, Master investigates, Cancel kept; got %v", got)
	}
	pause(manager, true)
	if got := choices(all...); slices.Contains(got, "diagnose") {
		t.Fatalf("with all bots paused Diagnose is not offered, got %v", got)
	}
	// No managing bot and nobody to diagnose: Cancel stays alone.
	lifecycleSQL(t, e, `DELETE FROM bot_task WHERE task_id=$1`, id)
	if got := choices("diagnose", "master", "cancel"); !slices.Equal(got, []string{"cancel"}) {
		t.Fatalf("Cancel must stay alone, got %v", got)
	}
}
