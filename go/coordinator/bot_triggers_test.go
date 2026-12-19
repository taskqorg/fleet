package main

import (
	"errors"
	"slices"
	"strings"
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

// A pause applies to both rule targets, preserves addressed requests, and still permits a person to start a turn.
func TestBotPauseTurnRoutes(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID := newID()
	var savedBot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Pause fixture", "purpose": "Verify bot turn admission", "profileId": "pm"}}, owner, &savedBot)
	var sid string
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		bot, err := readBotFull(q, botID)
		if err != nil {
			return err
		}
		session, err := botConversation(q, &bot, "")
		sid = session.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var botRule string
	for _, target := range []doc{{"botId": botID}, {"sessionId": sid}} {
		target["id"], target["baseRevision"] = newID(), 0
		target["settings"] = doc{"name": "Pause fixture rule", "when": "daily", "dailyTime": "00:01", "dailyZone": "UTC", "enabled": true}
		var saved contract.TriggerSaveReply
		e.opInto(t, "trigger_save", target, owner, &saved)
		if target["botId"] != nil {
			botRule = saved.Trigger.Id
		}
	}
	var paused contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &paused)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(36 * time.Hour)
	if err := triggerPass(e.ctx, e.app, now); err != nil {
		t.Fatal(err)
	}

	for _, route := range []string{"wake:child-finished", "board:post", "ci-recovery:head", "reply:question"} {
		t.Run(route, func(t *testing.T) {
			if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
				out, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sid, RequestId: &route, Text: &route}, "wake")
				if err != nil {
					return err
				}
				if out.execution != nil || out.queued == nil || out.queued.Error != errBotAutomationsPaused.Error() {
					t.Errorf("addressed request was not held: %+v", out)
				}
				return agentPromoteOnly(q, sid)
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, route := range []string{"child-result", "native-reset", "pipeline", "delegation"} {
		t.Run(route, func(t *testing.T) {
			if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
				session, err := sessionLocked(q, sid)
				if err != nil {
					return err
				}
				// The provenance each production caller passes (delegation.go, pipeline_steps.go, task_native_resume.go).
				prov := &agentProvenance{AutomationSource: route}
				if route == "native-reset" {
					prov = &agentProvenance{Source: "wake", AutomationSource: "native-resume"}
				}
				for _, p := range []*agentProvenance{nil, prov} {
					if _, err = agentEnqueue(q, &session, route, route+":fixture", nil, nil, "", p); !errors.Is(err, errBotAutomationsPaused) {
						t.Errorf("direct route escaped pause (provenance %+v): %v", p, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}

	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,request_id,project_id,state,text,payload)
		VALUES ('legacy-agent-queued',$1,'legacy-agent-queued','specq','queued','Legacy agent request','{"traceActor":"execution:invented"}')`, sid)
	if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
		return agentPromoteOnly(q, sid)
	}); err != nil {
		t.Fatal(err)
	}

	var runs contract.BotRunsReply
	e.opInto(t, "bot_runs", doc{"botId": botID}, owner, &runs)
	if len(runs.Runs) != 2 {
		t.Fatalf("expected one skip per rule target, got %+v", runs.Runs)
	}
	for _, run := range runs.Runs {
		if run.ExecutionId != nil || run.State != contract.BotRunStateSkipped {
			t.Fatalf("rule admitted a run while paused: %+v", run)
		}
	}

	_, _, _, blocker := taskBlockerFixture(t, e, "specq", botID, testOwnerEmail, time.Now())
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		question, err := q.db().TaskQuestionForAnswer(q.ctx(), blocker)
		if err != nil {
			return err
		}
		return wakeTaskBlockerPM(q, botID, question)
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO problem(id, cause, source, rule, text, project_id, owner_bot_id, wake_reason)
		VALUES ('paused-fixture-problem', 'paused-fixture', 'fixture', 'fixture', 'Review the fixture Problem', 'specq', $1, 'new')`, botID)

	var bot contract.BotGetReply
	e.opInto(t, "bot_get", doc{"botId": botID}, owner, &bot)
	if bot.Waiting == nil || len(bot.Waiting.Requests) != 7 {
		t.Fatalf("bot detail did not report the waiting requests: %+v", bot.Waiting)
	}
	var overview contract.TriggerOverviewReply
	e.opInto(t, "trigger_overview", doc{}, owner, &overview)
	if len(overview.WaitingBots) != 1 || len(overview.WaitingBots[0].Requests) != 7 {
		t.Fatalf("trigger overview did not report the waiting requests: %+v", overview.WaitingBots)
	}
	for _, row := range overview.Rows {
		if row.Target != savedBot.Bot.Settings.Name || row.State != "paused" {
			t.Fatalf("trigger overview did not resolve bot pause: %+v", row)
		}
	}
	var msg map[string]any
	e.opInto(t, "message_send", doc{"sessionId": sid, "requestId": "human:fixture", "text": "Human message"}, owner, &msg)
	if msg["id"] == nil || msg["queued"] == true {
		t.Fatalf("human message did not start: %+v", msg)
	}
	var manual contract.BotRunReply
	e.opInto(t, "bot_run", doc{"botId": botID, "automationId": botRule, "requestId": "manual-fixture"}, owner, &manual)
	if !manual.Admitted || manual.Run == nil {
		t.Fatalf("Run now did not start: %+v", manual)
	}
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": false}, owner, &paused)
	var resumed int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message WHERE request_id LIKE 'bot-resume:%'").Scan(&resumed); err != nil || resumed != 1 {
		t.Fatalf("resume messages = %d, error = %v", resumed, err)
	}
}

// Owner decision, 2026-12-09 (T-FLT-771): a paused bot starts no run on its own initiative. Risk: five paused PM bots
// still started about three runs a minute (prod, 2026-12-09). A change wake recurs every pass while its Problem stays
// pending, so its skip is recorded once for the pause, not once per pass, and the Problem stays visible as waiting.
func TestPausedBotStartsNoAutomaticRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	botID, rule := newID(), newID()
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Paused PM", "purpose": "Verify pause", "profileId": "pm"}}, owner, &saved)
	var savedRule contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": rule, "botId": botID, "baseRevision": 0,
		"settings": doc{"name": "Problem duty", "when": "every", "everyMs": 15000, "enabled": true, "ifChanged": []string{"problem"}}}, owner, &savedRule)
	var paused contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &paused)
	if paused.Bot.PausedAt == nil || deref(paused.Bot.PausedBy) != testOwnerEmail {
		t.Fatalf("the pause does not say since when and by whom: %+v", paused.Bot)
	}
	lifecycleSQL(t, e, `INSERT INTO problem(id, cause, source, rule, text, project_id, owner_bot_id, wake_reason)
		VALUES ('paused-pm-problem', 'paused-pm', 'fixture', 'fixture', 'A Problem for the paused PM', 'specq', $1, 'new')`, botID)
	now := time.Now()
	for i := range 4 {
		if err := triggerPass(e.ctx, e.app, now.Add(time.Duration(i+1)*20*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	// The built-in wakes, as their call sites send them (task_stalls.go, task_blockers.go, decision_recommendation.go).
	wakes := []botWakeReq{
		{Cause: "work-stall", DedupKey: "stall:paused-pm-problem:0:first", SentBy: "fleet", Source: "trigger", Thread: problemsSubject},
		{Cause: "work-stall", DedupKey: "stall:paused-pm-problem:0:diagnosis", Text: "Diagnose", SentBy: "fleet", Source: "problem",
			Thread: problemSubject("paused-pm-problem"), FocusedProblem: "paused-pm-problem"},
		{Cause: "needs_you", DedupKey: "blocker-delivery:fixture:merged", Thread: "task:fixture", Text: "Delivery observed", SentBy: "Fleet", Source: "trigger"},
		{Cause: "decision-recommendation", DedupKey: "decision:fixture", Text: "Recommend", SentBy: "Fleet", Source: "trigger", Thread: "decision-recommendations"},
	}
	for range 2 { // a repeated pass over the same cause
		for _, wake := range wakes {
			if err := e.app.store.Write(e.ctx, nil, []string{"bot:" + botID, botSubjectLock(botID, wake.Thread)}, func(q *Request) error {
				b, err := readBotFull(q, botID)
				if err != nil {
					return err
				}
				run, _, _, err := admitBotWake(q, &b, wake)
				if run != nil {
					t.Errorf("%s started a run for a paused bot: %+v", wake.DedupKey, run)
				}
				return err
			}); err != nil {
				t.Fatalf("%s: %v", wake.DedupKey, err)
			}
		}
	}
	var runs, skips, held int
	var wakeReason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM execution x JOIN session s ON s.id = x.session_id WHERE s.bot_id = $1),
		(SELECT count(*) FROM trigger_log WHERE trigger_id = $2 AND state = 'skipped' AND reason = 'paused'),
		(SELECT count(*) FROM queued_message m JOIN session s ON s.id = m.session_id WHERE s.bot_id = $1 AND m.state = 'queued'),
		(SELECT coalesce(wake_reason, '') FROM problem WHERE id = 'paused-pm-problem')`, botID, rule).Scan(&runs, &skips, &held, &wakeReason); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("a paused bot started %d runs on its own initiative", runs)
	}
	if skips != 1 {
		t.Fatalf("the dropped change wake was recorded %d times over four passes, want once for the pause", skips)
	}
	if held != len(wakes) || wakeReason != "new" {
		t.Fatalf("held requests %d, Problem wake %q: a repeated pass must keep one request per cause and the Problem pending", held, wakeReason)
	}
	var bot contract.BotGetReply
	e.opInto(t, "bot_get", doc{"botId": botID}, owner, &bot)
	if bot.Waiting == nil || !slices.ContainsFunc(bot.Waiting.Requests, func(r string) bool { return strings.Contains(r, "A Problem for the paused PM") }) {
		t.Fatalf("the pending Problem is hidden while its owner is paused: %+v", bot.Waiting)
	}
}

// Preparing a command before Pause does not authorize its first handout after Pause.
func TestBotPauseFencesPreparedStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	const host = "pause-fixture-host"
	e.registerHost(t, host)
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": newID(), "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "Pause fixture", "purpose": "Verify prepared launch", "profileId": "pm"}}, owner, &saved)
	sid := deref(saved.Bot.ConversationId)
	var command dispatchStartCommand
	if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH, "session:" + sid}, func(q *Request) error {
		s, err := sessionLocked(q, sid)
		if err != nil {
			return err
		}
		run, err := agentEnqueue(q, &s, "An addressed child result", "child-result:fixture", nil, nil, "", nil)
		if err != nil {
			return err
		}
		queued, err := executionGetAs[dispatchExecution](q, run.ID)
		if err != nil {
			return err
		}
		command, err = e.app.startCommand(q, &queued, host, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	steer := agentCommand{ID: newID(), ExecutionID: command.ExecutionID, SessionID: sid, HostID: host,
		Kind: "steer", Status: "pending", HandedOut: ptr(false), Payload: jsonBytes(doc{"text": "Agent steer"})}
	if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sid}, func(q *Request) error {
		if err := commandPut(q, &steer); err != nil {
			return err
		}
		return queuedMessagePut(q, &agentQueued{ID: newID(), SessionID: sid, ProjectID: "specq", RequestID: "steer:fixture",
			State: "steering", Source: "agent", SteerCommandID: steer.ID, ExecutionID: command.ExecutionID, Text: "Agent steer"})
	}); err != nil {
		t.Fatal(err)
	}
	trigger := newID()
	var savedRule contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": trigger, "botId": saved.Bot.Id, "baseRevision": 0,
		"settings": doc{"name": "Problem duty", "when": "every", "everyMs": 15000, "enabled": true, "ifChanged": []string{"problem"}}}, owner, &savedRule)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,project_id,owner_bot_id,phase,wake_reason)
		VALUES ('working-problem','prepared-fixture','fixture','fixture','Working Problem','specq',$1,'working','changed')`, saved.Bot.Id)
	var problemStart, youtrackStart dispatchStartCommand
	if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH, "bot:" + saved.Bot.Id, botSubjectLock(saved.Bot.Id, problemsSubject), botSubjectLock(saved.Bot.Id, "task:youtrack-fixture")}, func(q *Request) error {
		b, err := readBotFull(q, saved.Bot.Id)
		if err != nil {
			return err
		}
		rule, err := q.db().TriggerGet(q.ctx(), trigger)
		if err != nil {
			return err
		}
		run, _, sent, err := admitBotWake(q, &b, botWakeReq{Cause: "needs_you", DedupKey: "problem-start:fixture",
			Thread: problemsSubject, Trigger: &rule, Source: "trigger", SentBy: "Fleet"})
		if err != nil {
			return err
		}
		if !sent || run == nil || run.ExecutionId == nil {
			t.Fatalf("fixture did not admit the Problem wake: %+v", run)
		}
		queued, err := executionGetAs[dispatchExecution](q, *run.ExecutionId)
		if err != nil {
			return err
		}
		problemStart, err = e.app.startCommand(q, &queued, host, nil)
		if err != nil {
			return err
		}
		taskConversation, err := botConversation(q, &b, "task:youtrack-fixture")
		if err != nil {
			return err
		}
		turn, err := agentEnqueue(q, &taskConversation, "A prepared YouTrack assignment", "youtrack:prepared-fixture", nil, nil, "",
			&agentProvenance{Source: "trigger", TriggerID: trigger})
		if err != nil {
			return err
		}
		review, err := executionGetAs[dispatchExecution](q, turn.ID)
		if err != nil {
			return err
		}
		youtrackStart, err = e.app.startCommand(q, &review, host, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var paused contract.BotPauseReply
	e.opInto(t, "bot_pause", doc{"botId": saved.Bot.Id, "paused": true}, owner, &paused)
	if err := e.app.store.Write(e.ctx, nil, []string{"host:" + host}, func(q *Request) error {
		hostDoc, err := hostRecordByID(q, host)
		if err != nil {
			return err
		}
		for _, id := range []string{command.ID, steer.ID, problemStart.ID, youtrackStart.ID} {
			rows, err := q.db().HostPollPending(q.ctx(), db.HostPollPendingParams{ID: &id, HostID: host})
			if err != nil {
				return err
			}
			if len(rows) != 1 {
				t.Fatalf("fixture did not prepare the command: %+v", rows)
			}
			got, err := e.app.pollReadyCommand(q, *hostDoc, pollCommandOf(rows[0], host), &pollCommandBatch{}, nil, false, pollCommandStartNeeds(rows[0]))
			if err != nil {
				return err
			}
			if got != nil {
				t.Errorf("prepared command escaped pause: %+v", got)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var handed bool
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.handed_out, coalesce(e.wait_reason, '')
		FROM command c JOIN execution e ON e.id = c.execution_id WHERE c.id = $1`, command.ID).Scan(&handed, &reason); err != nil || handed || reason != botPausedWaitReason {
		t.Fatalf("handed out=%v, wait reason=%q, err=%v", handed, reason, err)
	}
	var queued, startState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM queued_message WHERE request_id='steer:fixture'),
		(SELECT state FROM execution WHERE id=$1)`, problemStart.ExecutionID).Scan(&queued, &startState); err != nil ||
		queued != "queued" || startState != "cancelled" {
		t.Fatalf("steer=%q, prepared wake=%q, err=%v", queued, startState, err)
	}

	var waiting contract.BotGetReply
	e.opInto(t, "bot_get", doc{"botId": saved.Bot.Id}, owner, &waiting)
	if waiting.Waiting == nil || !slices.Contains(waiting.Waiting.Requests, "A prepared YouTrack assignment") {
		t.Fatalf("the prepared assignment was not visible after Pause: %+v", waiting.Waiting)
	}

}

// P-2845: a session-targeted trigger wake queued for a conversation that is archived before promotion is cancelled and
// the conversation stays archived; a bot-targeted trigger wake is left to the bot's own conversation rules.
func TestQueuedTriggerWakeSkipsArchivedConversation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "desiign"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0,
		"settings": doc{"name": "Archive fixture", "purpose": "Verify the queue", "profileId": "pm", "instructions": "fixture", "soul": "fixture"}},
		e.ownerHeaders(), &contract.BotSettingsSaveReply{})
	var first contract.BotRunReply
	e.opInto(t, "bot_run", doc{"botId": bot, "requestId": "archive-first", "text": "Invented first turn"}, e.ownerHeaders(), &first)
	if first.Run == nil || first.Run.ExecutionId == nil {
		t.Fatal("fixture did not admit a first turn")
	}
	sessionTrigger, botTrigger := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,enabled)
		VALUES($1,$2,$3,1,'Session fixture','','Invented','manual',true)`, sessionTrigger, first.SessionId, project)
	lifecycleSQL(t, e, `INSERT INTO trigger(id,bot_id,project_id,revision,name,preset_id,text,when_kind,enabled)
		VALUES($1,$2,$3,1,'Bot fixture','','Invented','manual',true)`, botTrigger, bot, project)
	queue := func(rid, trigger, at string) {
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,state,source,text,created_at,payload)
			VALUES($1,$2,$3,$4,'queued','trigger','Invented needs-you wake',now()+$5::interval,jsonb_build_object('triggerId',$6::text))`,
			newID(), first.SessionId, project, rid, at, trigger)
	}
	queue("archived-session-wake", sessionTrigger, "1 millisecond")
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", *first.Run.ExecutionId)
	lifecycleSQL(t, e, "UPDATE session SET archived_at=now() WHERE id=$1", first.SessionId)
	promote := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { return agentPromoteOnly(q, first.SessionId) }); err != nil {
			t.Fatal(err)
		}
	}
	state := func(rid string) (string, bool) {
		var st string
		var archived bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.state, s.archived_at IS NOT NULL FROM queued_message m JOIN session s ON s.id=m.session_id
			WHERE m.session_id=$1 AND m.request_id=$2`, first.SessionId, rid).Scan(&st, &archived); err != nil {
			t.Fatal(err)
		}
		return st, archived
	}
	promote()
	if st, archived := state("archived-session-wake"); st != "cancelled" || !archived {
		t.Fatalf("session-targeted wake state=%q archived=%v", st, archived)
	}
	queue("archived-bot-wake", botTrigger, "2 milliseconds")
	promote()
	if st, _ := state("archived-bot-wake"); st == "cancelled" {
		t.Fatal("a bot-targeted wake was cancelled by the session-targeted archive rule")
	}
}

// P-2845: a wake whose session-targeted trigger was deleted after queueing still skips an archived non-bot conversation.
func TestDeletedTriggerWakeSkipsArchivedPlainConversation(t *testing.T) {
	e := openTestCoordinator(t, false)
	sid := newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,archived_at) VALUES($1,'desiign',$2,now())`, sid, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,state,source,text,payload)
		VALUES($1,$2,'desiign','deleted-trigger-wake','queued','trigger','Invented wake','{"triggerId":"deleted-trigger"}')`, newID(), sid)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { return agentPromoteOnly(q, sid) }); err != nil {
		t.Fatal(err)
	}
	var st string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM queued_message WHERE session_id=$1`, sid).Scan(&st); err != nil || st != "cancelled" {
		t.Fatalf("state=%q (%v)", st, err)
	}
}
