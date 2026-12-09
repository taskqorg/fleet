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

func TestDeferredBotWakeLeavesReplacedScheduleAlone(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID, triggerID := newID(), newID()
	var bot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Schedule witness", "purpose": "Verify a replaced schedule", "profileId": "pm"}}, owner, &bot)
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": 0,
		"settings": doc{"name": "Daily", "when": "daily", "dailyTime": "09:30", "dailyZone": "UTC", "enabled": true}}, owner, &saved)
	load := func() db.Trigger {
		t.Helper()
		var trigger db.Trigger
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			trigger, err = q.db().TriggerGet(q.ctx(), triggerID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return trigger
	}
	old := load()
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": saved.Trigger.Revision,
		"settings": doc{"when": "every", "everyMs": 86400000, "ifChanged": []string{"task"}}}, owner, &saved)
	fresh := load()
	if old.EffectiveSince.Equal(fresh.EffectiveSince) || fresh.NextAt == nil {
		t.Fatalf("fixture did not replace the effective schedule: %+v", fresh)
	}
	staleSlot := "2026-12-04"
	if err := sendLaterWakes(e.ctx, e.app, "bot:"+botID, laterPass{
		wakes: []laterWake{{trigger: old, botID: botID, slot: staleSlot}},
		state: func(q *Request, _ bool) error {
			n, err := q.db().TriggerState(q.ctx(), db.TriggerStateParams{ID: triggerID, ObservedEffectiveSince: old.EffectiveSince,
				LastSlot: staleSlot, ObservedScheduleDay: &staleSlot, ChangeCursor: old.ChangeCursor, Fires: 1, LimitsSignaled: []string{}})
			if n != 0 {
				t.Errorf("deferred state wrote %d stale rows", n)
			}
			return err
		},
	}); err != nil {
		t.Fatal(err)
	}
	after := load()
	if after.NextAt == nil || !after.NextAt.Equal(*fresh.NextAt) || after.ChangeCursor != fresh.ChangeCursor ||
		after.LastSlot != fresh.LastSlot || after.ObservedScheduleDay != nil || after.Fires != fresh.Fires {
		t.Fatalf("the old pass altered the replacement: %+v", after)
	}
	var runs contract.BotRunsReply
	e.opInto(t, "bot_runs", doc{"botId": botID}, owner, &runs)
	if len(runs.Runs) != 0 {
		t.Fatalf("the old pass admitted a wake after replacement: %+v", runs)
	}
}

func TestReplacementAutomationStartsItsOwnWakeOnTheSameDate(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID, triggerID := newID(), newID()
	var bot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Schedule witness", "purpose": "Verify automation instance identity", "profileId": "pm"}}, owner, &bot)
	var saved contract.TriggerSaveReply
	save := func(name, at string) {
		t.Helper()
		e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": 0,
			"settings": doc{"name": name, "when": "daily", "dailyTime": at, "dailyZone": "UTC", "enabled": true}}, owner, &saved)
	}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(36 * time.Hour)
	pass := func() contract.BotRunsReply {
		t.Helper()
		if err := triggerPass(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
		var history contract.BotRunsReply
		e.opInto(t, "bot_runs", doc{"botId": botID, "automationId": triggerID}, owner, &history)
		return history
	}
	save("Original daily", "09:30")
	original := pass()
	if len(original.Runs) != 1 || original.Runs[0].ExecutionId == nil {
		t.Fatalf("original daily wake = %+v", original)
	}
	var deleted contract.TriggerDeleteReply
	e.opInto(t, "trigger_delete", doc{"id": triggerID, "baseRevision": saved.Trigger.Revision}, owner, &deleted)
	save("Replacement daily", "10:15")
	var list contract.TriggerListReply
	e.opInto(t, "trigger_list", doc{"botId": botID}, owner, &list)
	if len(list.Triggers) != 1 || list.Triggers[0].LastRun != nil {
		t.Fatalf("the replacement inherited the original outcome: %+v", list)
	}
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", *original.Runs[0].ExecutionId)
	history := pass()
	if len(history.Runs) != 2 || history.Runs[0].Id == original.Runs[0].Id ||
		history.Runs[0].Automation == nil || history.Runs[0].Automation.Name != "Replacement daily" {
		t.Fatalf("the replacement did not admit a distinct wake: %+v", history)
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
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO trigger_log(trigger_id, request_id, project_id, reason, bot_id)
		VALUES ($1, 'invented-legacy-failure', 'specq', 'failed', $2), ($1, 'invented-legacy-unknown', 'specq', 'old message', $2)`, triggerID, botID); err != nil {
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

	start := func(id string) contract.BotRunReply {
		t.Helper()
		var r contract.BotRunReply
		e.opInto(t, "bot_run", doc{"botId": botID, "automationId": triggerID, "requestId": id}, owner, &r)
		return r
	}
	started, queued := start("started-wake"), start("queued-wake")
	if started.Run == nil || started.Run.ExecutionId == nil || queued.Run != nil || queued.SessionId != started.SessionId {
		t.Fatalf("fixture did not start and queue separate wakes: %+v %+v", started, queued)
	}
	previousRevision, previousName := saved.Trigger.Revision, saved.Trigger.Settings.Name
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": previousRevision,
		"settings": doc{"name": "Renamed before queued turn starts"}}, owner, &saved)
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", *started.Run.ExecutionId)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return agentPromoteOnly(q, started.SessionId)
	}); err != nil {
		t.Fatal(err)
	}
	var deleted contract.TriggerDeleteReply
	e.opInto(t, "trigger_delete", doc{"id": triggerID, "baseRevision": saved.Trigger.Revision}, owner, &deleted)
	manual := list(doc{"automationId": triggerID, "cause": "manual"})
	if len(manual.Runs) != 2 {
		t.Fatalf("executed wakes did not survive automation removal: %+v", manual)
	}
	var promotedExecution string
	for _, run := range manual.Runs {
		if run.ExecutionId == nil || run.Automation == nil || run.Automation.Name != previousName ||
			run.Automation.Revision == nil || *run.Automation.Revision != previousRevision {
			t.Fatalf("executed wake lost its admission metadata: %+v", run)
		}
		if *run.ExecutionId != *started.Run.ExecutionId {
			promotedExecution = *run.ExecutionId
		}
	}
	lifecycleSQL(t, e, "UPDATE message SET payload=payload-'botWake' WHERE execution_id=$1", *started.Run.ExecutionId)
	if legacy := list(doc{"automationId": triggerID, "runId": started.Run.Id}); len(legacy.Runs) != 1 ||
		legacy.Runs[0].Automation == nil || legacy.Runs[0].Automation.Revision != nil {
		t.Fatalf("older execution must remain scoped with an unavailable revision: %+v", legacy)
	}
	if detail := list(doc{"automationId": triggerID, "runId": run.Id}); len(detail.Runs) != 1 || detail.Runs[0].Id != run.Id {
		t.Fatalf("skipped wake did not survive automation removal: %+v", detail)
	}
	var other contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": newID(), "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Another bot", "purpose": "Verify wake scope", "profileId": "pm"}}, owner, &other)
	e.opInto(t, "bot_pause", doc{"botId": other.Bot.Id, "paused": true}, owner, &paused)
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": other.Bot.Id, "baseRevision": 0,
		"settings": doc{"name": "Reused trigger ID", "when": "daily", "dailyTime": "09:30", "dailyZone": "UTC", "enabled": true}}, owner, &saved)
	var otherTriggers contract.TriggerListReply
	e.opInto(t, "trigger_list", doc{"botId": other.Bot.Id}, owner, &otherTriggers)
	if len(otherTriggers.Triggers) != 1 || otherTriggers.Triggers[0].LastRun != nil {
		t.Fatalf("a replacement adopted a different bot's skipped wake: %+v", otherTriggers)
	}
	for range 2 {
		if err := triggerPass(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
	}
	var replacementRuns contract.BotRunsReply
	e.opInto(t, "bot_runs", doc{"botId": other.Bot.Id, "automationId": triggerID}, owner, &replacementRuns)
	if len(replacementRuns.Runs) != 1 || replacementRuns.Runs[0].Id == run.Id ||
		replacementRuns.Runs[0].State != contract.BotRunStateSkipped || replacementRuns.Runs[0].Automation == nil ||
		replacementRuns.Runs[0].Automation.Name != "Reused trigger ID" {
		t.Fatalf("replacement did not retain its own skip for the same slot: %+v", replacementRuns)
	}

	subjectTrigger := newID()
	e.opInto(t, "trigger_save", doc{"id": subjectTrigger, "sessionId": started.SessionId, "baseRevision": 0,
		"settings": doc{"name": "Subject wake", "when": "manual", "enabled": true}}, owner, &saved)
	var fired contract.TriggerRunReply
	e.opInto(t, "trigger_run", doc{"id": subjectTrigger}, owner, &fired)
	if !fired.Sent {
		t.Fatal("subject trigger did not admit a wake")
	}
	e.opInto(t, "trigger_save", doc{"id": subjectTrigger, "sessionId": started.SessionId, "baseRevision": saved.Trigger.Revision,
		"settings": doc{"name": "Renamed subject wake"}}, owner, &saved)
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", promotedExecution)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return agentPromoteOnly(q, started.SessionId)
	}); err != nil {
		t.Fatal(err)
	}
	subject := list(doc{"automationId": subjectTrigger})
	if len(subject.Runs) != 1 || subject.Runs[0].Cause != contract.BotRunCauseManual || subject.Runs[0].Automation == nil ||
		subject.Runs[0].Automation.Name != "Subject wake" || subject.Runs[0].Automation.Revision == nil ||
		*subject.Runs[0].Automation.Revision != 1 {
		t.Fatalf("the subject conversation wake lost its admission provenance: %+v", subject)
	}
}

// An ordinary message queued behind a bot turn resumes when the project grant returns.
func TestBotQueuedMessageWaitsForProjectPermission(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, operator = "desiign", "member@trial.test"
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = operator
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0,
		"settings": doc{"name": "Permission fixture", "purpose": "Verify the queue", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}},
		member, &contract.BotSettingsSaveReply{})
	var first contract.BotRunReply
	e.opInto(t, "bot_run", doc{"botId": bot, "requestId": "permission-first", "text": "Invented first turn"}, member, &first)
	if first.Run == nil || first.Run.ExecutionId == nil {
		t.Fatal("fixture did not admit a first turn")
	}
	send := func(id string) {
		t.Helper()
		var reply contract.MessageSendReply
		e.opInto(t, "message_send", doc{"sessionId": first.SessionId, "requestId": id, "text": "Invented queued message"},
			e.ownerHeaders(), &reply)
		if queued, _ := jsonBool(reply["queued"]); !queued {
			t.Fatalf("message %s did not queue: %+v", id, reply)
		}
	}
	send("permission-pending")
	blocker := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,session_id,text,state,addressed_to)
		VALUES($1,'operator_decision',$2,$3,'Invented technical blocker','open','bot:'||$4)`, blocker, project, first.SessionId, bot)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,state,source,text,created_at,payload)
		VALUES($1,$2,$3,'blocker:'||$4,'queued','trigger','Invented technical wake',now()+interval '1 millisecond',
			'{"botWake":{"cause":"needs_you"}}')`, newID(), first.SessionId, project, blocker)
	lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1 AND object_kind='project' AND object_id=$2", operator, project)
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", *first.Run.ExecutionId)
	promote := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			return agentPromoteOnly(q, first.SessionId)
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id, wantState, wantReason string) {
		t.Helper()
		var state, reason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(payload->>'error','')
			FROM queued_message WHERE session_id=$1 AND request_id=$2`, first.SessionId, id).
			Scan(&state, &reason); err != nil || state != wantState || reason != wantReason {
			t.Fatalf("%s state=%q reason=%q (%v)", id, state, reason, err)
		}
	}
	promote()
	const reason = "Bot director no longer has access to project " + project
	check("permission-pending", "queued", reason)
	check("blocker:"+blocker, "failed", reason)
	send("permission-arrived")
	check("permission-arrived", "queued", reason)

	lifecycleSQL(t, e, "INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1,'project',$2)", operator, project)
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['viewer'] WHERE email=$1", operator)
	promote()
	check("permission-pending", "queued", reason)
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['operator'] WHERE email=$1", operator)
	promote()
	check("permission-pending", "started", "")
	check("permission-arrived", "queued", reason)
}
