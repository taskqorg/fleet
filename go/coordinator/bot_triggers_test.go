package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestBotAutomationScheduleClockChanges(t *testing.T) {
	// FLT-26: repeated local times must not repeat a wake and nonexistent local
	// times must not silently move to a different clock time.
	a := db.Trigger{WhenKind: "daily", Enabled: true, DailyTime: "02:30", DailyZone: "Europe/Paris"}
	spring := time.Date(2026, 3, 29, 12, 0, 0, 0, time.UTC)
	if _, due := dueDaily(a, spring); due {
		t.Fatal("woke on a nonexistent local slot")
	}
	next := nextDaily(a, spring)
	if next == nil || !next.Equal(time.Date(2026, 3, 30, 0, 30, 0, 0, time.UTC)) {
		t.Fatalf("expected next valid local date, got %v", next)
	}
	fall := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	date, due := dueDaily(a, fall)
	if !due {
		t.Fatal("no wake after repeated local hour")
	}
	a.LastSlot = date
	if _, due := dueDaily(a, fall.Add(time.Minute)); due {
		t.Fatal("repeated local date woke twice")
	}
}

// The scheduler's processed day applies to an effective schedule. Renaming it
// keeps the observation, while changing its time awaits a new observation.
func TestBotScheduleObservationFollowsEffectiveSchedule(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID, triggerID := newID(), newID()
	var bot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Schedule witness", "purpose": "Verify the daily schedule", "profileId": "pm"}}, owner, &bot)
	save := func(base int64, settings doc) contract.TriggerRecord {
		t.Helper()
		var reply contract.TriggerSaveReply
		e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": base, "settings": settings}, owner, &reply)
		return reply.Trigger
	}
	list := func() contract.TriggerRecord {
		t.Helper()
		var reply contract.TriggerListReply
		e.opInto(t, "trigger_list", doc{"botId": botID}, owner, &reply)
		if len(reply.Triggers) != 1 || reply.Triggers[0].Id != triggerID {
			t.Fatalf("list did not return the scheduled automation: %+v", reply.Triggers)
		}
		return reply.Triggers[0]
	}
	pass := func(now time.Time) string {
		t.Helper()
		if err := triggerPass(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		return now.Format(dailyDate)
	}
	before := save(0, doc{"name": "Daily", "when": "daily", "dailyTime": "09:30", "dailyZone": "UTC",
		"ifChanged": []string{"task"}, "enabled": true})
	if before.ObservedScheduleDay != nil {
		t.Fatal("a saved schedule already claims a scheduler observation")
	}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(36 * time.Hour)
	want := pass(now)
	if got := list(); deref(got.ObservedScheduleDay) != want {
		t.Fatalf("processed day = %q, want %q", deref(got.ObservedScheduleDay), want)
	}
	renamed := save(before.Revision, doc{"name": "Daily check", "text": "Readiness"})
	if renamed.Revision != before.Revision+1 || deref(renamed.ObservedScheduleDay) != want || deref(list().ObservedScheduleDay) != want {
		t.Fatal("renaming reset the observed schedule")
	}
	rescheduled := save(renamed.Revision, doc{"dailyTime": "10:15"})
	if rescheduled.ObservedScheduleDay != nil || list().ObservedScheduleDay != nil {
		t.Fatal("a changed time inherited the old scheduler observation")
	}
	want = pass(now.AddDate(0, 0, 1))
	if got := list(); deref(got.ObservedScheduleDay) != want {
		t.Fatalf("new processed day = %q, want %q", deref(got.ObservedScheduleDay), want)
	}
}

// A paused bot has a retained wake observation without an execution. It remains
// readable by id, in the bot history and in the originating automation scope.
func TestBotRunsIncludesLoggedSkips(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID, triggerID := newID(), newID()
	var bot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Paused test bot", "purpose": "Observe skipped wakes", "profileId": "pm"}}, owner, &bot)
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": 0,
		"settings": doc{"name": "Daily", "when": "daily", "dailyTime": "09:30", "dailyZone": "UTC", "enabled": true}}, owner, &saved)
	var paused map[string]any
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &paused)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(36 * time.Hour)
	for i := range 2 {
		if err := triggerPass(e.ctx, e.app, now.AddDate(0, 0, i)); err != nil {
			t.Fatal(err)
		}
	}
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": saved.Trigger.Revision,
		"settings": doc{"name": "Renamed after the skipped wake"}}, owner, &saved)
	list := func(q doc) contract.BotRunsReply {
		t.Helper()
		q["botId"] = botID
		var r contract.BotRunsReply
		e.opInto(t, "bot_runs", q, owner, &r)
		return r
	}
	first := list(doc{"limit": 1})
	if len(first.Runs) != 1 || !first.HasMore || first.NextAfter == nil {
		t.Fatalf("first wake page = %+v", first)
	}
	run := first.Runs[0]
	if run.State != contract.BotRunStateSkipped || run.ExecutionId != nil || run.SessionId != nil ||
		run.Automation == nil || run.Automation.Id != triggerID || run.Automation.Name != "Daily" ||
		run.Automation.Revision == nil || *run.Automation.Revision != 1 ||
		run.Cause != contract.BotRunCauseSchedule || deref(run.Reason) != "paused" {
		t.Fatalf("skipped wake = %+v", run)
	}
	next := list(doc{"limit": 1, "automationId": triggerID, "after": first.NextAfter})
	if len(next.Runs) != 1 || next.HasMore || next.Runs[0].Id == run.Id {
		t.Fatalf("scoped continuation = %+v", next)
	}
	if detail := list(doc{"automationId": triggerID, "runId": run.Id}); len(detail.Runs) != 1 || detail.Runs[0].Id != run.Id {
		t.Fatalf("direct wake detail = %+v", detail)
	}
	if outside := list(doc{"automationId": "another-trigger", "runId": run.Id}); len(outside.Runs) != 0 {
		t.Fatalf("wake escaped its automation scope: %+v", outside)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO trigger_log(trigger_id, request_id, project_id, reason)
		VALUES ($1, 'invented-legacy-failure', 'specq', 'failed'), ($1, 'invented-legacy-unknown', 'specq', 'old message')`, triggerID); err != nil {
		t.Fatal(err)
	}
	failed := list(doc{"automationId": triggerID, "state": "failed"})
	if len(failed.Runs) != 1 || failed.Runs[0].Automation == nil || failed.Runs[0].Automation.Revision != nil {
		t.Fatalf("legacy failure was lost or reported with an invented revision: %+v", failed)
	}
	unconfirmed := list(doc{"automationId": triggerID, "observation": "unconfirmed"})
	if len(unconfirmed.Runs) != 1 || unconfirmed.Runs[0].State != contract.BotRunStateUnknown {
		t.Fatalf("ambiguous legacy wake was presented as a known outcome: %+v", unconfirmed)
	}
}
