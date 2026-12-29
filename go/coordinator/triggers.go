// Triggers (docs/designs/fleet-triggers.md): one mechanism for timed and change wakes. A trigger puts its text into a
// session, or wakes a bot in its home session, when its time comes (every, daily, manual); with a change condition
// (ifChanged) it fires only when something in its focus changed since it last fired, and otherwise only counts a quiet
// check, so no model turn runs. One single-flight pass every FLEET_TRIGGER_TICK_MS and on every change wake. No caps.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const triggerPermissionWait = "Waiting for current project authority on the trigger target."

// triggerTickMs: the pass interval. A trigger every this often or less checks each pass, as the watch did.
func triggerTickMs() int64 { return envMs("FLEET_TRIGGER_TICK_MS", 15000).Milliseconds() }

// maxEveryMs: the longest interval a time.Duration holds (about 292 years); a longer one would wrap negative.
const maxEveryMs = int64(math.MaxInt64 / int64(time.Millisecond))

// triggerKinds: the change kinds a condition may name (the watch table in fleet-pm-agent.md section 5).
var triggerKinds = []string{"task", "question", "execution", "host", "limits", "problem", "delivery"}

func init() {
	op("trigger_list", triggerList)
	op("trigger_overview", triggerOverview)
	op("trigger_save", triggerSaveOp)
	op("trigger_revision_get", triggerRevisionGet)
	op("trigger_delete", triggerDeleteOp)
	op("trigger_run", triggerRunOp)
	onStart(func(ctx context.Context, a *App) {
		a.ensureRuntime()
		everyWake(ctx, "triggers", time.Duration(triggerTickMs())*time.Millisecond, a.botWakeCh, true, func(ctx context.Context, _ bool) error {
			return triggerPass(ctx, a, time.Now())
		})
		every(ctx, "trigger-calls", time.Duration(triggerTickMs())*time.Millisecond, func(ctx context.Context) error {
			return triggerCallPass(ctx, a, time.Now())
		})
		if _, production := productionAccount(); production {
			untilDone(ctx, "own-entries", time.Minute, func(ctx context.Context) error {
				return a.store.Write(ctx, nil, []string{GLOBAL}, ownEntries)
			})
		}
		var published time.Time
		every(ctx, "trigger-monitor", time.Minute, func(ctx context.Context) error {
			return triggerMonitorProblems(ctx, a, &published)
		})
	})
}

// triggerTarget: what a trigger wakes, read for a save, a check or a fire.
type triggerTarget struct {
	sessionID, botID string
	projectID        *string
	session          *watchSession // session target
	bot              *botFull      // bot target
	op               string        // an entry that calls an operation: no session and no bot, projectID set
	opInput          json.RawMessage
}

func (t triggerTarget) ref() (*string, *string) {
	if t.op != "" {
		return nil, nil
	}
	if t.bot != nil {
		return nil, &t.botID
	}
	return &t.sessionID, nil
}

// triggerTargetOf: the session or bot named, errNotFound when not visible.
func triggerTargetOf(q *Request, sessionID, botID string) (triggerTarget, error) {
	if (sessionID == "") == (botID == "") {
		return triggerTarget{}, fail(400, "Name the target: sessionId or botId")
	}
	if botID != "" {
		b, err := readBotFull(q, botID)
		if err != nil {
			return triggerTarget{}, err
		}
		return triggerTarget{botID: botID, projectID: &b.ProjectId, bot: &b}, nil
	}
	s, err := watchSessionOf(q, sessionID)
	if err == nil && s == nil {
		err = errNotFound
	}
	if err != nil {
		return triggerTarget{}, err
	}
	return triggerTarget{sessionID: sessionID, projectID: s.ProjectID, session: s}, nil
}

func triggerTargetOfRow(q *Request, t db.Trigger) (triggerTarget, error) {
	if t.Op != "" {
		return triggerTarget{projectID: t.ProjectID, op: t.Op, opInput: t.OpInput}, nil
	}
	return triggerTargetOf(q, deref(t.SessionID), deref(t.BotID))
}

// manages checks the trigger target and the projects its change watch could read.
func (t triggerTarget) manages(q *Request) error {
	if t.op != "" {
		return t.mayCall(q)
	}
	if byAgent(q) {
		run, err := revisionWriteRun(q, deref(t.projectID))
		if err != nil {
			return err
		}
		if (t.bot != nil && deref(run.BotID) != t.botID) || (t.bot == nil && deref(run.SessionID) != t.sessionID) {
			return fail(403, "Agent trigger settings require the calling conversation or its own bot")
		}
	}
	if t.bot != nil {
		return botDirects(q, t.bot.BotRecord)
	}
	if botID := deref(t.session.BotID); botID != "" {
		bot, err := readBot(q, botID)
		if err != nil {
			return err
		}
		return botDirects(q, bot)
	}
	if fullAccess(q.person) {
		return nil
	}
	if t.projectID == nil {
		if deref(t.session.DirectedBy) == q.person.Email {
			return nil
		}
		return fail(403, "Trigger settings require access to the private conversation")
	}
	if !mayAccessProjectID(q.person, *t.projectID) {
		return fail(403, "Trigger settings require access to the conversation’s project")
	}
	s, err := sessionByID(q, t.sessionID)
	if err != nil {
		return err
	}
	allowed, err := mayDirectTaskRun(q, q.person, s, nil)
	if err != nil {
		return err
	}
	if !allowed {
		return fail(403, "Trigger settings require the conversation’s current run grants")
	}
	return projectSetCheck(q, t.session.focus())
}

// writable: a session target whose task is cancelled takes no new triggers (taskAllowsWork).
// writable holds the bound task against cancellation for a write. Reads use shownWritable.
func (t triggerTarget) writable(q *Request) error {
	if t.session != nil {
		return taskAllowsWork(q, t.session.task())
	}
	return nil
}

// runMayStart: botRunMayStart for the bot the trigger wakes, in any of its conversations.
func (t triggerTarget) runMayStart(q *Request) error {
	if t.bot != nil {
		return botRunMayStart(q, t.bot.BotRecord)
	}
	if t.session == nil || deref(t.session.BotID) == "" {
		return nil
	}
	bot, err := readBot(q, *t.session.BotID)
	if err != nil {
		return err
	}
	return botRunMayStart(q, bot)
}

// shownWritable is writable for a read-only request: it takes no row lock.
func (t triggerTarget) shownWritable(q *Request) error {
	if t.session != nil {
		return taskShowsWork(q, t.session.task())
	}
	return nil
}

func formatTimeOpt(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func triggerSettingsOf(t db.Trigger) contract.TriggerSettings {
	s := contract.TriggerSettings{Name: t.Name, Text: t.Text, When: contract.TriggerWhen(t.WhenKind), IfChanged: t.IfChanged,
		Enabled: t.Enabled, EveryMs: t.EveryMs, PresetId: optStr(t.PresetID), DeliveryWatch: deliveryWatchOf(t)}
	if t.Shadow {
		s.Shadow = ptr(true)
	}
	if s.IfChanged == nil {
		s.IfChanged = []string{}
	}
	if t.DailyTime != "" {
		s.DailyTime, s.DailyZone = &t.DailyTime, &t.DailyZone
	}
	if t.WhenKind == "at" {
		s.At = formatTimeOpt(t.NextAt)
	}
	if t.Op != "" {
		s.Op, s.OpInput = &t.Op, t.OpInput
	}
	return s
}

func triggerRecord(t db.Trigger, now time.Time) contract.TriggerRecord {
	r := contract.TriggerRecord{Id: t.ID, SessionId: t.SessionID, BotId: t.BotID, ProjectId: t.ProjectID, Revision: int64(t.Revision),
		Settings: triggerSettingsOf(t), Fires: t.Fires, LastFireAt: formatTimeOpt(t.LastFireAt), QuietChecks: t.QuietChecks,
		QuietSince: formatTimeOpt(t.QuietSince), LastError: t.LastError}
	r.NextAt = formatTimeOpt(triggerNext(t, now))
	if t.WhenKind == "daily" {
		r.ObservedScheduleDay = t.ObservedScheduleDay
	}
	return r
}

// triggerNext: when the trigger next checks or fires; nil when paused or manual.
func triggerNext(t db.Trigger, now time.Time) *time.Time {
	if !t.Enabled {
		return nil
	}
	switch t.WhenKind {
	case "every":
		if t.NextAt == nil {
			return &now
		}
		return t.NextAt
	case "daily":
		if t.NextAt != nil && now.Before(*t.NextAt) {
			return t.NextAt
		}
		return nextDaily(t, now)
	case "at":
		if _, done := onceSlot(t); !done {
			return t.NextAt
		}
	}
	return nil
}

// onceSlot: the slot of a trigger with one time (when at), and whether that time was served already. The time stands in
// next_at and stays there after the firing; last_slot remembers it, so a new time fires again.
func onceSlot(t db.Trigger) (slot string, done bool) {
	if t.NextAt == nil {
		return "", true
	}
	slot = "at:" + fmt.Sprint(t.NextAt.UnixMilli())
	return slot, t.LastSlot == slot
}

// ranLate: a firing that came later than its time by more than the monitor's grace: Fleet stood still, or the target was
// busy. The time is served on the first pass after it; nothing is skipped.
func ranLate(due, at time.Time) bool { return at.Sub(due) > triggerMonitorGrace() }

// triggerDue: a timed trigger whose time has come; for daily also the local date it serves.
func triggerDue(t db.Trigger, now time.Time) (slot string, due bool) {
	if !t.Enabled {
		return "", false
	}
	switch t.WhenKind {
	case "every":
		if t.NextAt == nil {
			return fmt.Sprint(now.UnixMilli()), true
		}
		// Due within half a pass: a time just after this pass would otherwise wait a whole extra pass, so a trigger
		// every pass checked every second pass (30 s at the 15 s default).
		early := time.Duration(triggerTickMs()/2) * time.Millisecond
		return fmt.Sprint(t.NextAt.UnixMilli()), !now.Add(early).Before(*t.NextAt)
	case "daily":
		return dueDaily(t, now)
	case "at":
		slot, done := onceSlot(t)
		return slot, !done && !now.Before(*t.NextAt)
	}
	return "", false
}

const dailyDate = "2006-01-02"

func dailySlot(day, clock time.Time) time.Time {
	slot := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, day.Location())
	if slot.Day() != day.Day() || slot.Hour() != clock.Hour() || slot.Minute() != clock.Minute() {
		// A forward clock change can remove the requested local time.
		return time.Time{}
	}
	return slot
}

func dailyClock(t db.Trigger, now time.Time) (local, clock time.Time, ok bool) {
	loc, err := time.LoadLocation(t.DailyZone)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	clock, err = time.Parse("15:04", t.DailyTime)
	return now.In(loc), clock, err == nil
}

func dueDaily(t db.Trigger, now time.Time) (string, bool) {
	local, clock, ok := dailyClock(t, now)
	if !ok {
		return "", false
	}
	if t.NextAt != nil && now.Before(*t.NextAt) { // an operation answered "wait until" (opWait)
		return "", false
	}
	// Today's time once it has come. Before it, yesterday's when that one was never served (Fleet stood still, the
	// target was busy, an operation said wait): the last missed time is served once, late, and no older one. A time
	// from before the entry was made, switched on or changed (EffectiveSince) is never served late.
	for _, day := range []time.Time{local, local.AddDate(0, 0, -1)} {
		if slot := dailySlot(day, clock); !slot.IsZero() && !now.Before(slot) {
			date := day.Format(dailyDate)
			return date, !slot.Before(t.EffectiveSince) && date > t.LastSlot
		}
	}
	return local.Format(dailyDate), false
}

func nextDaily(t db.Trigger, now time.Time) *time.Time {
	local, clock, ok := dailyClock(t, now)
	if !ok {
		return nil
	}
	// Advance a calendar date at noon so transitions at the current clock time cannot move an iteration back into
	// the same date.
	day := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, local.Location())
	if last, err := time.ParseInLocation(dailyDate, t.LastSlot, local.Location()); err == nil && last.After(day) {
		day = time.Date(last.Year(), last.Month(), last.Day(), 12, 0, 0, 0, local.Location())
	}
	for i := 0; i < 400; i++ {
		slot := dailySlot(day, clock)
		if !slot.IsZero() && !slot.Before(now) && !slot.Before(t.EffectiveSince) && day.Format(dailyDate) > t.LastSlot {
			return &slot
		}
		day = day.AddDate(0, 0, 1)
	}
	return nil
}

// Presets (config/triggers/*.json).

func triggerPresets() ([]contract.TriggerPreset, error) {
	dir := filepath.Join(configDir(), "triggers")
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	out := []contract.TriggerPreset{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var p contract.TriggerPreset
		if err := json.Unmarshal(raw, &p); err != nil || p.Id != strings.TrimSuffix(filepath.Base(f), ".json") {
			log.Printf("trigger preset %s skipped: id %q, %v", f, p.Id, err) // one bad file never hides the others
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func triggerPreset(id string) (*contract.TriggerPreset, error) {
	ps, err := triggerPresets()
	if err != nil {
		return nil, err
	}
	for i := range ps {
		if ps[i].Id == id {
			return &ps[i], nil
		}
	}
	return nil, fail(400, "Unknown trigger preset "+id)
}

// applyTriggerInput: the input's fields over s.
func applyTriggerInput(s *contract.TriggerSettings, in *contract.TriggerSettingsInput) {
	if in == nil {
		return
	}
	if in.Name != nil {
		s.Name = *in.Name
	}
	if in.Text != nil {
		s.Text = *in.Text
	}
	if in.When != nil {
		s.When = *in.When
	}
	if in.EveryMs != nil {
		s.EveryMs = in.EveryMs
	}
	if in.DailyTime != nil {
		s.DailyTime = in.DailyTime
	}
	if in.DailyZone != nil {
		s.DailyZone = in.DailyZone
	}
	if in.At != nil {
		s.At = in.At
	}
	if in.IfChanged != nil { // [] clears the condition; absent keeps it
		s.IfChanged = in.IfChanged
	}
	if in.DeliveryWatch != nil {
		s.DeliveryWatch = in.DeliveryWatch
	}
	if in.Shadow != nil {
		s.Shadow = in.Shadow
	}
	if in.Op != nil { // "" clears it
		s.Op = optStr(*in.Op)
	}
	if in.OpInput != nil {
		s.OpInput = in.OpInput
	}
	if s.Op == nil {
		s.OpInput = nil
	}
	if in.Enabled != nil {
		s.Enabled = *in.Enabled
	}
}

// normalizeTriggerSettings: one settings value per meaning (fields the kind does not use cleared), or the 400 a
// person can act on.
func normalizeTriggerSettings(s *contract.TriggerSettings) error {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" {
		return fail(400, "Enter a trigger name")
	}
	if s.IfChanged == nil {
		s.IfChanged = []string{}
	}
	kinds := []string{}
	for _, k := range s.IfChanged {
		if !slices.Contains(triggerKinds, k) {
			return fail(400, "Unknown change kind "+k+": use "+strings.Join(triggerKinds, ", "))
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	s.IfChanged = kinds
	if slices.Contains(kinds, "delivery") {
		if !validDeliveryWatch(s.DeliveryWatch) {
			return fail(400, "Delivery requires deliveryWatch with projectId, a canonical HTTPS pull request URL and valid stages")
		}
	} else {
		s.DeliveryWatch = nil
	}
	if s.Shadow != nil && *s.Shadow {
		if len(kinds) == 0 || s.When == contract.TriggerWhenManual {
			return fail(400, "Shadow requires a timed change trigger")
		}
		for _, kind := range kinds {
			if kind != "task" && kind != "execution" && kind != "delivery" {
				return fail(400, "Shadow supports task, execution and delivery changes")
			}
		}
	}
	switch s.When {
	case "every":
		if s.EveryMs == nil || *s.EveryMs < 1 || *s.EveryMs > maxEveryMs {
			return fail(400, "Enter everyMs, a positive interval in milliseconds of at most 292 years")
		}
		s.DailyTime, s.DailyZone, s.At = nil, nil, nil
	case "daily":
		if deref(s.DailyTime) == "" {
			return fail(400, "Enter a daily wake time")
		}
		if deref(s.DailyZone) == "" {
			return fail(400, "Choose a time zone for the daily wake")
		}
		if err := validateBotSchedule(*s.DailyTime, *s.DailyZone); err != nil {
			return err
		}
		s.EveryMs, s.At = nil, nil
	case "at":
		at, err := time.Parse(time.RFC3339, deref(s.At))
		if err != nil {
			return fail(400, "Enter at, the one time, as RFC 3339 (2027-01-05T09:00:00Z)")
		}
		s.At = formatTimeOpt(&at) // one spelling, so a repeated save compares equal
		s.EveryMs, s.DailyTime, s.DailyZone = nil, nil, nil
	case "manual":
		s.EveryMs, s.DailyTime, s.DailyZone, s.At = nil, nil, nil, nil
	default:
		return fail(400, "Expected when: every, daily, at or manual")
	}
	return nil
}

// triggerSaveIn: one save, from trigger_save or session_command.
type triggerSaveIn struct {
	id              string
	baseRevision    int64
	restoreRevision *int64
	target          triggerTarget
	presetID        string // create: the preset its absent fields come from
	input           *contract.TriggerSettingsInput
}

// saveTrigger: create (baseRevision 0) or change one trigger. A change of when, the condition or enabling starts its
// schedule and change history from now; a change of name or text keeps them.
func saveTrigger(q *Request, in triggerSaveIn) (db.Trigger, error) {
	var none db.Trigger
	current, err := q.db().TriggerGet(q.ctx(), in.id)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if exists {
		if deref(current.SessionID) != in.target.sessionID || deref(current.BotID) != in.target.botID || (current.Op != "") != (in.target.op != "") {
			return none, errNotFound // the id belongs to another target
		}
	}
	var s contract.TriggerSettings
	switch {
	case in.restoreRevision != nil:
		if !exists || in.input != nil || in.presetID != "" {
			return none, fail(400, "Restore an existing trigger without settings or a preset")
		}
		revision, err := readTriggerRevision(q, current, *in.restoreRevision)
		if err != nil {
			return none, err
		}
		s = revision.Settings
	case exists:
		s = triggerSettingsOf(current)
	case in.presetID != "":
		p, err := triggerPreset(in.presetID)
		if err != nil {
			return none, err
		}
		if (p.Target == "bot") != (in.target.bot != nil) {
			return none, fail(400, "Preset "+p.Id+" is for a "+string(p.Target)+" target")
		}
		applyTriggerInput(&s, &p.Settings)
		s.PresetId = &p.Id
	}
	applyTriggerInput(&s, in.input)
	setter := actor(q, "fleet")
	if exists && strings.HasPrefix(setter, "execution:") && !current.Enabled && current.EnabledBy != "" &&
		current.EnabledBy != "fleet" && !strings.HasPrefix(current.EnabledBy, "execution:") {
		s.Enabled = false
	}
	if err := normalizeTriggerSettings(&s); err != nil {
		return none, err
	}
	if deref(s.PresetId) == youtrackPreset && (s.When != "manual" || len(s.IfChanged) != 0 || s.Text != "") {
		return none, fail(409, "YouTrack triggers run only for verified YouTrack activity")
	}
	if deref(s.Op) != in.target.op {
		return none, fail(400, "An entry keeps its kind: it wakes a bot or a conversation, or it calls an operation")
	}
	if in.target.op != "" {
		if len(s.IfChanged) > 0 || s.DeliveryWatch != nil || s.Shadow != nil && *s.Shadow || s.PresetId != nil {
			return none, fail(400, "An entry that calls an operation fires by time: no ifChanged, deliveryWatch, shadow or preset")
		}
		if err := checkOpInput(in.target.op, s.OpInput); err != nil {
			return none, err
		}
	}
	if in.target.bot == nil && slices.Contains(s.IfChanged, "problem") {
		return none, fail(400, "Change kind problem wakes a bot only: a problem goes to the bot that owns it")
	}
	if w := s.DeliveryWatch; w != nil {
		if byAgent(q) && w.ProjectId != deref(in.target.projectID) {
			return none, fail(403, "An agent can watch deliveries only in its execution project")
		}
		if in.target.bot != nil && w.ProjectId != in.target.bot.ProjectId {
			return none, fail(400, "Delivery watch project must match the bot project")
		}
		if in.target.session != nil {
			if focus := in.target.session.focus(); focus != nil && !slices.Contains(focus, w.ProjectId) {
				return none, fail(400, "Delivery watch project must be in the session focus")
			}
		}
	}
	if exists {
		same := triggerSettingsOf(current)
		normalizeTriggerSettings(&same)
		if triggerSettingsEqual(same, s) && (int64(current.Revision) == in.baseRevision || int64(current.Revision)-1 == in.baseRevision) {
			return current, nil // an unchanged retry
		}
		if int64(current.Revision) != in.baseRevision {
			return none, fail(409, "Trigger changed. Reload before saving")
		}
	} else if in.baseRevision != 0 {
		return none, fail(409, "Trigger no longer exists. Reload before saving")
	}
	now := time.Now()
	effectiveSince, cursor, nextAt := current.EffectiveSince, current.ChangeCursor, current.NextAt
	conditionChanged := !slices.Equal(current.IfChanged, s.IfChanged) ||
		!bytes.Equal(jsonBytes(deliveryWatchOf(current)), jsonBytes(s.DeliveryWatch))
	shadow := s.Shadow != nil && *s.Shadow
	activated := exists && current.Shadow && !shadow && s.Enabled
	var at *time.Time // when at: the one time; validated above
	if s.When == contract.TriggerWhenAt {
		if parsed, err := time.Parse(time.RFC3339, deref(s.At)); err == nil {
			at = &parsed
		}
	}
	atChanged := at != nil && (current.NextAt == nil || !current.NextAt.Equal(*at))
	if atChanged && !at.After(now) {
		return none, fail(400, "Enter a time that is still to come")
	}
	if !exists || current.Enabled != s.Enabled || current.Shadow != shadow || current.WhenKind != string(s.When) || ms(current.EveryMs) != ms(s.EveryMs) ||
		current.DailyTime != deref(s.DailyTime) || current.DailyZone != deref(s.DailyZone) || conditionChanged || atChanged {
		effectiveSince, nextAt = now, at
		if s.EveryMs != nil {
			next := now.Add(time.Duration(*s.EveryMs) * time.Millisecond)
			nextAt = &next
		}
		// A rule leaving shadow starts from here: what the shadow only observed, or did not reach, wakes nobody.
		if !exists || (s.Enabled && !current.Enabled) || conditionChanged || activated {
			if cursor, err = head(q.ctx(), q.tx); err != nil {
				return none, err
			}
		}
	}
	sessionID, botID := in.target.ref()
	if exists && current.Enabled == s.Enabled {
		setter = current.EnabledBy
	}
	var changed int64
	if !exists {
		changed, err = q.db().TriggerCreate(q.ctx(), db.TriggerCreateParams{ID: in.id, SessionID: sessionID, BotID: botID,
			ProjectID: in.target.projectID, Name: s.Name, PresetID: deref(s.PresetId), Text: s.Text, WhenKind: string(s.When),
			EveryMs: s.EveryMs, DailyTime: deref(s.DailyTime), DailyZone: deref(s.DailyZone), IfChanged: s.IfChanged,
			Enabled: s.Enabled, EffectiveSince: effectiveSince, ChangeCursor: cursor, NextAt: nextAt,
			DeliveryWatch: jsonBytes(s.DeliveryWatch), Shadow: shadow, EnabledBy: setter, Op: in.target.op, OpInput: s.OpInput})
	} else {
		changed, err = q.db().TriggerUpdate(q.ctx(), db.TriggerUpdateParams{ID: in.id, Revision: current.Revision, Name: s.Name,
			PresetID: deref(s.PresetId), Text: s.Text, WhenKind: string(s.When), EveryMs: s.EveryMs, DailyTime: deref(s.DailyTime),
			DailyZone: deref(s.DailyZone), IfChanged: s.IfChanged, Enabled: s.Enabled, EffectiveSince: effectiveSince,
			ChangeCursor: cursor, NextAt: nextAt, DeliveryWatch: jsonBytes(s.DeliveryWatch), Shadow: shadow, EnabledBy: setter})
	}
	if err != nil {
		return none, err
	}
	if changed != 1 {
		return none, fail(409, "Trigger changed. Reload before saving")
	}
	if exists && in.target.op != "" {
		if err := q.db().TriggerSetOp(q.ctx(), db.TriggerSetOpParams{ID: in.id, Op: in.target.op, OpInput: s.OpInput}); err != nil {
			return none, err
		}
	}
	if exists {
		// Keep the last pre-history revision before its settings leave the live row.
		if err := q.db().TriggerRevisionInsert(q.ctx(), db.TriggerRevisionInsertParams{
			TriggerID: in.id, Revision: current.Revision, Settings: jsonBytes(triggerSettingsOf(current)),
		}); err != nil {
			return none, err
		}
	}
	if activated {
		// The position the live rule starts from, kept beside the shadow records it ends.
		revision := int32(in.baseRevision + 1)
		if err := q.db().TriggerLogShadow(q.ctx(), db.TriggerLogShadowParams{
			TriggerID: in.id, RequestID: "live:" + fmt.Sprint(revision), ProjectID: in.target.projectID,
			Cause: ptr(string(jsonBytes([]triggerShadowMatch{{Seq: cursor, Text: "live from this position"}}))), TriggerRevision: &revision, BotID: botID,
		}); err != nil {
			return none, err
		}
	}
	provenance, err := revisionProvenance(q)
	if err != nil {
		return none, err
	}
	if err := q.db().TriggerRevisionInsert(q.ctx(), db.TriggerRevisionInsertParams{
		TriggerID: in.id, Revision: int32(in.baseRevision + 1), Settings: jsonBytes(s), Provenance: provenance,
	}); err != nil {
		return none, err
	}
	if err := audit(q, "trigger:"+in.id, "revision", in.baseRevision, in.baseRevision+1, auditExtra{ProjectID: in.target.projectID}); err != nil {
		return none, err
	}
	if q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return q.db().TriggerGet(q.ctx(), in.id)
}

// ms: an optional interval, 0 for none.
func ms(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func triggerSettingsEqual(a, b contract.TriggerSettings) bool {
	return a.Name == b.Name && a.Text == b.Text && a.When == b.When && ms(a.EveryMs) == ms(b.EveryMs) &&
		deref(a.DailyTime) == deref(b.DailyTime) && deref(a.DailyZone) == deref(b.DailyZone) && deref(a.At) == deref(b.At) &&
		slices.Equal(a.IfChanged, b.IfChanged) && a.Enabled == b.Enabled && deref(a.PresetId) == deref(b.PresetId) &&
		deref(a.Op) == deref(b.Op) && bytes.Equal(canonJSON(a.OpInput), canonJSON(b.OpInput)) &&
		(a.Shadow != nil && *a.Shadow) == (b.Shadow != nil && *b.Shadow) && bytes.Equal(jsonBytes(a.DeliveryWatch), jsonBytes(b.DeliveryWatch))
}

// Operations.

func triggerList(q *Request, r *contract.TriggerListRequest) (contract.TriggerListReply, error) {
	out := contract.TriggerListReply{Triggers: []contract.TriggerRecord{}, PassMs: triggerTickMs()}
	t, err := triggerTargetOf(q, deref(r.SessionId), deref(r.BotId))
	if err != nil {
		return out, err
	}
	out.CanManage = t.manages(q) == nil
	sessionID, botID := t.ref()
	rows, err := q.db().TriggerList(q.ctx(), db.TriggerListParams{SessionID: sessionID, BotID: botID})
	if err != nil {
		return out, err
	}
	now := time.Now()
	for _, row := range rows {
		rec := triggerRecord(row.Trigger, now)
		if row.LastState != "" { // a bot trigger that caused a run
			rec.LastRun = &contract.TriggerLastRun{State: contract.BotRunState(row.LastState), Observation: contract.BotRunObservation(row.LastObservation),
				Reason: optStr(row.LastReason), At: row.LastRunAt.Time.UTC().Format(time.RFC3339Nano)}
		}
		out.Triggers = append(out.Triggers, rec)
	}
	if out.Presets, err = triggerPresets(); err != nil {
		return out, err
	}
	out.Presets = slices.DeleteFunc(out.Presets, func(p contract.TriggerPreset) bool { return p.Id == youtrackPreset })
	return out, nil
}

func triggerRevisionGet(q *Request, r *contract.TriggerRevisionGetRequest) (contract.TriggerRevisionGetReply, error) {
	current, err := q.db().TriggerGet(q.ctx(), r.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	if err != nil {
		return contract.TriggerRevisionGetReply{}, err
	}
	target, err := triggerTargetOfRow(q, current)
	if err != nil {
		return contract.TriggerRevisionGetReply{}, err
	}
	if err := target.manages(q); err != nil {
		return contract.TriggerRevisionGetReply{}, err
	}
	return readTriggerRevision(q, current, r.Revision)
}

func readTriggerRevision(q *Request, current db.Trigger, revision int64) (contract.TriggerRevisionGetReply, error) {
	out := contract.TriggerRevisionGetReply{Id: current.ID, Revision: revision}
	if revision < 1 || revision > int64(current.Revision) {
		return out, errNotFound
	}
	row, err := q.db().TriggerRevisionGet(q.ctx(), db.TriggerRevisionGetParams{TriggerID: current.ID, Revision: int32(revision)})
	if errors.Is(err, pgx.ErrNoRows) {
		if revision == int64(current.Revision) {
			out.Settings = triggerSettingsOf(current)
			return out, nil
		}
		return out, errNotFound
	}
	if err != nil {
		return out, err
	}
	out.Provenance = revisionProvenanceOf(q, row.Provenance)
	err = json.Unmarshal(row.Settings, &out.Settings)
	return out, err
}

func triggerSaveOp(q *Request, r *contract.TriggerSaveRequest) (contract.TriggerSaveReply, error) {
	var out contract.TriggerSaveReply
	if deref(r.PresetId) == youtrackPreset {
		return out, fail(409, "Use youtrack_project_connect to provision this trigger")
	}
	if r.BaseRevision == 0 && !botIDPattern.MatchString(r.Id) { // migrated triggers keep their older ids
		return out, fail(400, "Expected a trigger UUID")
	}
	sessionID, botID := deref(r.SessionId), deref(r.BotId)
	if existing, err := q.db().TriggerGet(q.ctx(), r.Id); err == nil && sessionID == "" && botID == "" {
		sessionID, botID = deref(existing.SessionID), deref(existing.BotID)
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	t, err := triggerCallTarget(q, r, sessionID, botID)
	if err != nil {
		return out, err
	}
	if err := t.manages(q); err != nil {
		return out, err
	}
	if err := t.writable(q); err != nil {
		return out, err
	}
	saved, err := saveTrigger(q, triggerSaveIn{id: r.Id, baseRevision: r.BaseRevision, restoreRevision: r.RestoreRevision, target: t, presetID: deref(r.PresetId), input: r.Settings})
	if err != nil {
		return out, err
	}
	return contract.TriggerSaveReply{Trigger: triggerRecord(saved, time.Now())}, nil
}

// triggerManaged: the trigger id and its target, when the caller may manage it.
func triggerManaged(q *Request, id string) (db.Trigger, triggerTarget, error) {
	t, err := q.db().TriggerGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, triggerTarget{}, errNotFound
	}
	if err != nil {
		return t, triggerTarget{}, err
	}
	target, err := triggerTargetOfRow(q, t)
	if err != nil {
		return t, target, err
	}
	return t, target, target.manages(q)
}

func triggerDeleteOp(q *Request, r *contract.TriggerDeleteRequest) (contract.TriggerDeleteReply, error) {
	if err := agentMayCall(q, "trigger_delete"); err != nil { // session_command calls this past the gate
		return contract.TriggerDeleteReply{}, err
	}
	out := contract.TriggerDeleteReply{Id: r.Id}
	t, target, err := triggerManaged(q, r.Id)
	if err != nil {
		return out, err
	}
	n, err := q.db().TriggerDelete(q.ctx(), db.TriggerDeleteParams{ID: t.ID, Revision: int32(r.BaseRevision)})
	if err != nil {
		return out, err
	}
	if n != 1 {
		return out, fail(409, "Trigger changed. Reload before deleting")
	}
	out.Deleted = true
	return out, audit(q, "trigger:"+t.ID, "deleted", r.BaseRevision, nil, auditExtra{ProjectID: target.projectID})
}

func triggerRunOp(q *Request, r *contract.TriggerRunRequest) (contract.TriggerRunReply, error) {
	var out contract.TriggerRunReply
	t, target, err := triggerManaged(q, r.Id)
	if err != nil {
		return out, err
	}
	if t.PresetID == youtrackPreset {
		return out, fail(409, "YouTrack triggers run only for verified YouTrack activity")
	}
	if err := target.writable(q); err != nil {
		return out, err
	}
	if err := target.runMayStart(q); err != nil {
		return out, err
	}
	if t.Op != "" { // the call runs outside this transaction; the entry shows its result
		afterCommit(q, func() { triggerRunNow.Store(t.ID, true) })
		return contract.TriggerRunReply{Trigger: triggerRecord(t, time.Now()), Sent: true}, nil
	}
	sent, err := triggerCheck(q, t, target, time.Now(), true)
	if err != nil {
		return out, err
	}
	fresh, err := q.db().TriggerGet(q.ctx(), t.ID)
	return contract.TriggerRunReply{Trigger: triggerRecord(fresh, time.Now()), Sent: sent}, err
}

// Pass.

// triggerPass: every enabled timed trigger whose time has come, each in its own write (§Pass in the design).
func triggerPass(ctx context.Context, a *App, now time.Time) error {
	var due []db.Trigger
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().TriggerDue(q.ctx())
		for _, t := range rows {
			if _, ok := triggerDue(t, now); ok && t.Op == "" { // an entry that calls an operation: triggerCallPass
				due = append(due, t)
			}
		}
		return err
	}); err != nil {
		a.triggerCoverage.Store(nil)
		log.Printf("triggers: %v", err)
		return err
	}
	var errs error
	for _, t := range due {
		lock := GLOBAL
		if t.BotID != nil {
			lock = "bot:" + *t.BotID
		}
		var later laterPass
		err := a.store.Write(ctx, nil, []string{lock}, func(q *Request) error {
			later = laterPass{}
			q.later = &later
			return triggerOne(q, t.ID, now)
		})
		if err == nil && len(later.wakes) > 0 {
			err = sendLaterWakes(ctx, a, lock, later)
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("trigger %s: %w", t.ID, err))
			a.store.Write(ctx, nil, []string{lock}, func(q *Request) error {
				return q.db().TriggerSetError(q.ctx(), db.TriggerSetErrorParams{Error: err.Error(), ID: t.ID})
			})
		}
	}
	a.observeTriggerPass(now, time.Now())
	return errs
}

func triggerOne(q *Request, id string, now time.Time) error {
	t, err := q.db().TriggerGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, due := triggerDue(t, now); !due {
		return nil
	}
	target, err := triggerTargetOfRow(q, t)
	if errors.Is(err, errNotFound) {
		return nil // the target went; its rows go with it
	}
	if err != nil {
		return err
	}
	if target.session != nil {
		if task := target.session.task(); task != "" {
			if cancelled, err := q.db().TaskCancelled(q.ctx(), task); err != nil || cancelled {
				if err == nil {
					err = q.db().TriggerDeleteIDs(q.ctx(), []string{t.ID})
				}
				return err
			}
		}
	}
	_, err = triggerCheck(q, t, target, now, false)
	return err
}

// A disabled rule cannot start a queued automatic turn. Run now has
// its own request key and may still run when the rule is disabled.
func queuedTriggerDisabled(q *Request, m agentQueued) (bool, error) {
	if m.Source != "trigger" || m.TriggerID == "" ||
		strings.HasPrefix(m.RequestID, "trigger:"+m.TriggerID+":run:") ||
		(m.BotWake != nil && m.BotWake.Cause == "manual") {
		return false, nil
	}
	trigger, err := unscoped(q, func() (db.Trigger, error) {
		return q.db().TriggerGet(q.ctx(), m.TriggerID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // older queued wakes still follow their retained authority checks
	}
	if err != nil {
		return false, err
	}
	return !trigger.Enabled || (m.BotWake != nil && m.BotWake.Instance != 0 &&
		trigger.CreatedAt.UnixMicro() != m.BotWake.Instance), nil
}

// triggerBusy: the session still has a trigger message queued, or the bot is running a turn: the next pass
// covers everything, so the state stays.
func triggerBusy(q *Request, t db.Trigger) (bool, error) {
	if t.BotID == nil {
		return q.db().TriggerWakeQueued(q.ctx(), deref(t.SessionID))
	}
	// A bot's conversations run in parallel: only this trigger's own message still queued holds it.
	return q.db().BotTriggerWakeQueued(q.ctx(), db.BotTriggerWakeQueuedParams{BotID: t.BotID, Column2: t.ID})
}

type triggerAuthor struct {
	person       *Person
	project      string
	watchProject *string // nil keeps the conversation focus; an empty project scopes to private changes
}

// A stored trigger revision acts within the grants of the actor who configured it.
func triggerSendAuthority(q *Request, t db.Trigger, target triggerTarget, manual bool) (triggerAuthor, bool, error) {
	var author triggerAuthor
	if target.session == nil {
		return author, true, nil
	}
	saved, err := q.db().AuditTriggerAuthor(q.ctx(), db.AuditTriggerAuthorParams{TriggerID: t.ID, Revision: t.Revision, CreatedAt: tsOf(&t.CreatedAt)})
	missing := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !missing {
		return author, false, err
	}
	if saved.AgentSaved {
		author.watchProject = &saved.ProjectID
	}
	if deref(target.session.BotID) != "" {
		return author, true, nil
	}
	s, err := sessionByID(q, target.sessionID)
	if err != nil {
		return author, false, err
	}
	if s.ProjectID == "" && s.DirectorAccessRevokedAt != nil {
		return author, false, nil
	}
	if manual {
		author.person, author.project = q.person, q.agentRunProject
		return author, true, nil // triggerManaged checked the caller's current grants.
	}
	if missing || saved.Author == "fleet" {
		return author, true, nil // Legacy and coordinator triggers were admitted as work of the target.
	}
	author.person, err = resolvePersonLive(q, saved.Author)
	if err != nil {
		return author, false, err
	}

	if s.ProjectID == "" {
		return author, mayWriteProject(author.person) && (fullAccess(author.person) || author.person.Email == s.DirectedBy), nil
	}
	if saved.Delegated && isManagedMachinePrincipal(author.person) {
		author.project = deref(t.ProjectID)
		if author.project != s.ProjectID {
			return author, false, nil
		}
		author.person, err = taskMessageSender(q, saved.Author, author.project)
		if err != nil {
			return author, false, err
		}
	}
	allowed, err := mayDirectTaskRun(q, author.person, s, nil)
	if err != nil || !allowed {
		return author, allowed, err
	}
	return author, !slices.ContainsFunc(target.session.focus(), func(project string) bool {
		return !mayAccessProjectID(author.person, project)
	}), nil
}

// triggerCheck: one check of t; manual fires whatever the time and the condition say. Reports whether it sent.
func triggerCheck(q *Request, t db.Trigger, target triggerTarget, now time.Time, manual bool) (bool, error) {
	var directedBy string
	if target.bot != nil {
		directedBy = target.bot.Director
	} else {
		directedBy = deref(target.session.DirectedBy)
	}
	dir, err := resolvePersonLive(q, firstString(directedBy, ownerEmail(q)))
	if err != nil {
		return false, err
	}
	focusDenied := target.session != nil && slices.ContainsFunc(target.session.focus(), func(project string) bool {
		return !mayAccessProjectID(dir, project)
	})
	sender, authorized, err := triggerSendAuthority(q, t, target, manual)
	if err != nil {
		return false, err
	}
	if !mayWriteProject(dir) || (target.projectID != nil && !mayAccessProjectID(dir, *target.projectID)) || focusDenied || !authorized {
		if deref(t.LastError) == triggerPermissionWait {
			return false, nil
		}
		return false, q.db().TriggerSetError(q.ctx(), db.TriggerSetErrorParams{ID: t.ID, Error: triggerPermissionWait})
	}
	if !manual && !t.Shadow {
		if busy, err := triggerBusy(q, t); err != nil || busy {
			return false, err
		}
	}
	slot, _ := triggerDue(t, now)
	if manual {
		slot = "run:" + fmt.Sprint(now.UnixMilli())
	}
	cursor, limits := t.ChangeCursor, t.LimitsSignaled
	var parts []threadPart
	if len(t.IfChanged) > 0 {
		var err error
		if parts, cursor, limits, err = triggerChanges(q, t, target, dir, sender.watchProject, now, manual); err != nil {
			return false, err
		}
	}
	st := db.TriggerStateParams{ID: t.ID, ChangeCursor: cursor, NextAt: t.NextAt, LastSlot: t.LastSlot, Fires: t.Fires,
		ObservedEffectiveSince: t.EffectiveSince, LastFireAt: t.LastFireAt, QuietChecks: t.QuietChecks, QuietSince: t.QuietSince, LimitsSignaled: limits}
	if limits == nil {
		st.LimitsSignaled = []string{}
	}
	if !manual {
		if t.WhenKind == "daily" {
			st.LastSlot = slot
			st.ObservedScheduleDay = &slot
		} else if t.WhenKind == "at" {
			st.LastSlot = slot
		} else if t.EveryMs != nil {
			next := now.Add(time.Duration(*t.EveryMs) * time.Millisecond)
			st.NextAt = &next
		}
	}
	if t.Shadow {
		_, err := q.db().TriggerState(q.ctx(), st)
		return false, err
	}
	if len(t.IfChanged) > 0 && len(parts) == 0 && !manual {
		if ms(t.EveryMs) > triggerTickMs() { // a trigger checking each pass counts no quiet checks: they mean nothing
			st.QuietChecks++
			if st.QuietSince == nil {
				st.QuietSince = &now
			}
		}
		_, err := q.db().TriggerState(q.ctx(), st)
		return false, err
	}
	var shared []db.Trigger
	sharedScan := false
	if len(t.IfChanged) > 0 {
		// The message lists changes from the target's watches of this scope, from the earliest of their cursors.
		// Each of those watches starts after the shared scan (fleet-triggers.md, Pass step 4).
		all, sources, err := triggerTargetChanges(q, t, target, sender.watchProject)
		if err != nil {
			return false, err
		}
		if all.IfChanged != nil {
			sharedScan = true
			shared = sources[1:]
			if parts, cursor, st.LimitsSignaled, err = triggerChanges(q, all, target, dir, sender.watchProject, now, manual, sources...); err != nil {
				return false, err
			}
			if st.LimitsSignaled == nil {
				st.LimitsSignaled = []string{}
			}
			st.ChangeCursor = cursor
		}
	}
	sent := false
	if manual || len(t.IfChanged) == 0 || len(parts) > 0 {
		var err error
		sent, err = triggerSend(q, t, target, slot, parts, now, manual, sender)
		if err != nil {
			return false, err
		}
	}
	commit := func(q *Request, sent bool) error {
		// A one-time wake that was not sent (a paused bot, an archived conversation) stays due: it has no next time.
		if t.WhenKind == "at" && len(t.IfChanged) == 0 && !manual && !sent {
			return nil
		}
		if sharedScan && st.ChangeCursor != t.ChangeCursor {
			oldest, err := q.db().StreamOldestCursor(q.ctx(), []int64{t.ChangeCursor, st.ChangeCursor})
			if err != nil {
				return err
			}
			if oldest == st.ChangeCursor {
				st.ChangeCursor = t.ChangeCursor
			}
		}
		if sent {
			st.Fires, st.LastFireAt, st.QuietChecks, st.QuietSince = t.Fires+1, &now, 0, nil
		}
		changed, err := q.db().TriggerState(q.ctx(), st)
		if err != nil || changed == 0 {
			return err
		}
		if sent && !manual {
			if err := q.db().TriggerRecordScheduledFire(q.ctx(), db.TriggerRecordScheduledFireParams{
				ID: t.ID, EffectiveSince: t.EffectiveSince, FiredAt: tstz(now), Since: tstz(now.Add(-triggerFireWindow)),
			}); err != nil {
				return err
			}
		}
		if len(shared) == 0 {
			return nil
		}
		ids, revisions := make([]string, 0, len(shared)), make([]int32, 0, len(shared))
		for _, sibling := range shared {
			ids = append(ids, sibling.ID)
			revisions = append(revisions, sibling.Revision)
		}
		return q.db().TriggerShareCursor(q.ctx(), db.TriggerShareCursorParams{ChangeCursor: cursor, Ids: ids, Revisions: revisions})
	}
	if q.later != nil && len(q.later.wakes) > 0 {
		q.later.state = commit // after the wakes (sendLaterWakes)
		return sent, nil
	}
	return sent, commit(q, sent)
}

// triggerTargetChanges shares the earliest cursor across enabled watches of the same target and scope.
// IfChanged stays nil when no sibling shares the scan.
func triggerTargetChanges(q *Request, t db.Trigger, target triggerTarget, watchProject *string) (db.Trigger, []db.Trigger, error) {
	sessionID, botID := target.ref()
	rows, err := q.db().TriggerList(q.ctx(), db.TriggerListParams{SessionID: sessionID, BotID: botID})
	if err != nil {
		return t, nil, err
	}
	all, kinds, sources := t, slices.Clone(t.IfChanged), []db.Trigger{t}
	for _, r := range rows {
		o := r.Trigger
		if o.ID == t.ID || !o.Enabled || o.Shadow || len(o.IfChanged) == 0 {
			continue
		}
		author, allowed, err := triggerSendAuthority(q, o, target, false)
		if err != nil {
			return all, nil, err
		}
		// A narrower scan must never advance a broader trigger's cursor or inherit its changes.
		if !allowed || (watchProject == nil) != (author.watchProject == nil) || deref(watchProject) != deref(author.watchProject) {
			continue
		}
		sources = append(sources, o)
		for _, k := range o.IfChanged {
			// Limits signals are not change rows: each trigger keeps its own sent keys and signals them itself.
			if k != "limits" && !slices.Contains(kinds, k) {
				kinds = append(kinds, k)
			}
		}
	}
	if len(sources) == 1 {
		all.IfChanged = nil
		return all, nil, nil
	}
	cursors := make([]int64, 0, len(sources))
	for _, source := range sources {
		cursors = append(cursors, source.ChangeCursor)
	}
	all.ChangeCursor, err = q.db().StreamOldestCursor(q.ctx(), cursors)
	all.IfChanged = kinds
	return all, sources, err
}

// triggerSend: the trigger's message to its target.
// Changes go one message per subject (threads_bot.go changeThread), in the order the subjects first changed. A session
// target gets them in its threads; a bot target in its conversation for each subject (fleet-conversations.md#rules). A
// check without changes (a timed wake, Run now) is one message: in the session, or in the bot's trigger conversation.
func triggerSend(q *Request, t db.Trigger, target triggerTarget, slot string, all []threadPart, now time.Time, manual bool, sender triggerAuthor) (bool, error) {
	if sender.person != nil {
		originalPerson, originalProject := q.person, q.agentRunProject
		q.person, q.agentRunProject = sender.person, sender.project
		defer func() { q.person, q.agentRunProject = originalPerson, originalProject }()
	}
	if len(all) == 0 {
		return triggerSendOne(q, t, target, slot, nil, "", now, manual)
	}
	keys, lines := threadGroups(all)
	changes := map[string][]int64{}
	if target.session != nil && !manual {
		for _, part := range all {
			if part.ChangeSeq != 0 {
				changes[part.Thread] = append(changes[part.Thread], part.ChangeSeq)
			}
		}
	}
	if target.bot != nil && len(keys) > 1 && q.later != nil {
		// A pass waking a bot on several subjects (48 problems after a duty) sends each in its own transaction after
		// this one commits: one transaction for all held the bot's and every conversation's locks and a pool
		// connection for minutes (pass.triggers 334 s on prod, 2026-11-26), and the bot's own tool calls waited on
		// them. The trigger's state commits after the last of them (laterPass.state): a restart in between finds the same
		// changes and the same slot again, and each wake's dedup key makes a resend one turn.
		for _, k := range keys {
			q.later.wakes = append(q.later.wakes, laterWake{trigger: t, botID: target.bot.Id, slot: slot, parts: lines[k], thread: k, now: now, manual: manual})
		}
		return true, nil
	}
	if target.bot != nil {
		// Each subject's conversation takes its bot-subject lock before its session lock (botConversation), so one pass
		// waking several subjects takes all of them first, in lock order; otherwise the second subject's lock would
		// come after the first subject's session lock.
		locks := make([]string, 0, 2*len(keys))
		for _, k := range keys {
			subject := firstString(k, "trigger:"+t.ID)
			locks = append(locks, botSubjectLock(target.bot.Id, subject))
			// The subject's conversation, when it exists, is locked now too, in order with the others; a new one takes
			// its lock when it is created (acquireNewObjectLock).
			if id, err := q.db().BotConversationBySubject(q.ctx(), db.BotConversationBySubjectParams{BotID: &target.bot.Id, Subject: strPtr(subject)}); err == nil {
				locks = append(locks, "session:"+id)
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
		}
		if err := acquireTxLock(q, locks...); err != nil {
			return false, err
		}
	}
	sent := false
	for _, k := range keys {
		var ok bool
		var err error
		// A bot target: each subject's changes go to the bot's conversation for that subject, each its own turn.
		ok, err = triggerSendOne(q, t, target, slot, lines[k], k, now, manual, changes[k]...)
		if err != nil {
			return sent, err
		}
		sent = sent || ok
	}
	return sent, nil
}

// laterPass: a pass's wakes to send one transaction each, then its trigger state.
type laterPass struct {
	wakes []laterWake
	state func(*Request, bool) error
}

// laterWake: one subject's wake of a pass, sent after the pass's own transaction (sendLaterWakes).
type laterWake struct {
	trigger     db.Trigger
	botID, slot string
	parts       []string
	thread      string
	now         time.Time
	manual      bool
}

// sendLaterWakes: each subject's wake in its own transaction under the bot's lock, then the trigger's state. A failed
// wake (or a restart) leaves the state as it was, so the next pass finds the same changes and slot and resends; the
// wakes already sent are the same turns again (their dedup keys), the rest go.
func sendLaterWakes(ctx context.Context, a *App, lock string, later laterPass) error {
	var errs error
	sent := false
	for _, w := range later.wakes {
		delivered := false
		err := a.store.Write(ctx, nil, []string{lock}, func(q *Request) error {
			current, err := q.db().TriggerGet(q.ctx(), w.trigger.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if !current.EffectiveSince.Equal(w.trigger.EffectiveSince) {
				return nil // the saved schedule changed since this pass selected the wake
			}
			target, err := triggerTargetOfRow(q, current)
			if errors.Is(err, errNotFound) {
				return nil // the bot went
			}
			if err != nil {
				return err
			}
			delivered, err = triggerSendOne(q, current, target, w.slot, w.parts, w.thread, w.now, w.manual)
			return err
		})
		if err == nil {
			sent = sent || delivered
		} else {
			errs = errors.Join(errs, fmt.Errorf("wake %s: %w", w.thread, err))
		}
	}
	if errs != nil || later.state == nil {
		return errs // the state stays: the next pass sends the same wakes again, each once (dedup key)
	}
	return a.store.Write(ctx, nil, []string{lock}, func(q *Request) error { return later.state(q, sent) })
}

// triggerSendOne: the trigger's message to its target for one thread ("" the main thread).
func triggerSendOne(q *Request, t db.Trigger, target triggerTarget, slot string, parts []string, thread string, now time.Time, manual bool, changeSeqs ...int64) (bool, error) {
	var pmChange *pmChangeWake
	if taskID, taskSubject := strings.CutPrefix(thread, "task:"); !manual && len(parts) > 0 && taskSubject && target.isPM(q) {
		task, err := q.db().TaskGet(q.ctx(), taskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		// A task can change its waiting or pause reason without changing the rendered state.
		if err == nil {
			parts = slices.Compact(slices.Clone(parts))
			pmChange = &pmChangeWake{Subject: thread, Digest: sha256hex(jsonBytes(struct {
				Parts                   []string
				WaitReason, PauseReason *string
			}{parts, task.WaitReason, task.PauseReason}))}
		}
	}
	changes := ""
	if len(parts) > 0 {
		if !manual {
			botID := target.botID
			if target.session != nil {
				botID = deref(target.session.BotID)
			}
			if skip, err := botFailureOnlyWake(q, botID, parts); err != nil || skip {
				return false, err
			}
		}
		changes = fmt.Sprintf("Fleet: %d changes in your focus: %s", len(parts), strings.Join(parts, "; "))
	}
	rid := "trigger:" + t.ID + ":" + slot
	if thread != "" {
		rid += ":" + thread
	}
	legacyKey := rid
	if target.bot != nil || (target.session != nil && deref(target.session.BotID) != "") {
		sessionID, botID := target.ref()
		legacy, err := q.db().TriggerLegacyWakeExists(q.ctx(), db.TriggerLegacyWakeExistsParams{
			RequestID: &legacyKey, CreatedAt: &t.CreatedAt, SessionID: sessionID, BotID: botID,
		})
		if err != nil {
			return false, err
		}
		if !legacy {
			rid += ":" + fmt.Sprint(t.CreatedAt.UnixMicro())
		}
	}
	cause := "schedule"
	if manual {
		cause = "manual"
	} else if len(parts) > 0 {
		cause = "needs_you"
	}
	if pmChange != nil {
		if skipped, err := debouncePMChangeWake(q, t, target, pmChange, rid, now); err != nil || skipped {
			return false, err
		}
	}
	if target.bot == nil {
		text := strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{t.Text, changes}, func(s string) bool { return s == "" }), "\n"))
		if text == "" {
			text = "Fleet: trigger " + t.Name
		}
		if t.WhenKind == "at" && !manual && t.NextAt != nil && ranLate(*t.NextAt, now) {
			text += "\nFleet: this ran late; it was due " + t.NextAt.UTC().Format("2 Jan 2006 15:04 UTC") + "."
		}
		var wake *botWakeProvenance
		if pmChange != nil || (target.session != nil && deref(target.session.BotID) != "") {
			wake = &botWakeProvenance{Cause: cause, Name: t.Name, Revision: t.Revision, Instance: t.CreatedAt.UnixMicro(), PMChange: pmChange}
		}
		if manual {
			defer sendsPersonDecision(q)()
		}
		saver, err := triggerSaver(q, t.ID)
		if err != nil {
			return false, err
		}
		_, err = agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &target.sessionID, RequestId: &rid, Text: &text}, "trigger", t.ID, wake, nil, fleetFor(q, fleetSchedule).and(saver))
		if errors.Is(err, errArchivedRecipient) {
			return false, nil // P-2845: an archived conversation is no eligible recipient; history stays archived
		}
		if errors.Is(err, errBotAutomationsPaused) || errors.Is(err, errBotRuleDisabled) {
			return false, logBlockedTrigger(q, agentSession{BotID: deref(target.session.BotID), ProjectID: deref(t.ProjectID)}, &t, legacyKey, cause, err)
		}
		if err == nil && len(changeSeqs) > 0 {
			err = q.db().SessionTriggerChangesRecord(q.ctx(), db.SessionTriggerChangesRecordParams{
				SessionID: target.sessionID, ChangeSeqs: changeSeqs, RequestID: rid,
			})
		}
		return err == nil, err
	}
	b := target.bot
	head := fmt.Sprintf("Fleet: trigger wake in project %s.", b.ProjectId)
	switch {
	case manual:
		head = fmt.Sprintf("Fleet: manual run requested for %s (%s). Inspect your project state and handle any open work.", b.Settings.Name, b.ProjectId)
	case len(parts) > 0:
		head = triggerChangeText(b.ProjectId, parts)
	case t.WhenKind == "daily":
		head = fmt.Sprintf("Fleet: scheduled daily wake (%s %s) in project %s.", t.DailyTime, t.DailyZone, b.ProjectId)
	case t.WhenKind == "at" && t.NextAt != nil:
		head = fmt.Sprintf("Fleet: scheduled wake, once (%s) in project %s.", t.NextAt.UTC().Format("2 Jan 2006 15:04 UTC"), b.ProjectId)
		if ranLate(*t.NextAt, now) {
			head += " It ran late."
		}
	}
	subject := thread
	if subject == "" {
		subject = "trigger:" + t.ID // a timed wake or Run now: the trigger's own conversation
	}
	run, _, sent, err := admitBotWake(q, b, botWakeReq{Cause: cause, DedupKey: rid, LegacyKey: legacyKey, Text: head, FleetText: true, SentBy: "Fleet", Source: "trigger", Trigger: &t, Thread: subject, At: now, PMChange: pmChange})
	// A retry of a partially committed slot can confirm a wake from its retained run.
	return sent || run != nil, err
}

type pmChangeWake struct {
	Subject string `json:"subject"`
	Digest  string `json:"digest"`
}

// isPM: a target whose repeated task changes are one wake; a Problems duty bot is one whatever its profile.
func (t triggerTarget) isPM(q *Request) bool {
	if t.bot != nil {
		profile, duty := t.bot.Settings.ProfileId, t.bot.Settings.Duty
		return duty != nil && duty.Problems != nil || profile == "pm" || profile != "" && profile == presetSettingsOf(projectSettingsOf(q, t.bot.ProjectId)).Roles["pm"]
	}
	if t.session == nil {
		return false
	}
	profile, _ := profileOf(t.session.AgentConfig)
	return profile.ID == "pm" || t.session.Role == "pm"
}

func debouncePMChangeWake(q *Request, t db.Trigger, target triggerTarget, change *pmChangeWake, rid string, now time.Time) (bool, error) {
	session, bot := target.ref()
	instance := fmt.Sprint(t.CreatedAt.UnixMicro())
	skipID := instance + ":" + rid + ":" + change.Digest
	last, err := q.db().LatestPMChangeWake(q.ctx(), db.LatestPMChangeWakeParams{
		SessionID: session, BotID: bot, TriggerID: t.ID, Subject: change.Subject,
		Revision: fmt.Sprint(t.Revision), Instance: instance, Since: tstz(now.Add(-2 * time.Minute)), SkipRequestID: skipID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if last.Replay {
		return true, err
	}
	if err != nil || last.RequestID == rid || last.Digest != change.Digest {
		return false, err
	}
	_, span := obs.Start(q.ctx(), "trigger.pm-change-coalesced", obs.KindCheck)
	span.Set("fleet.trigger.id", t.ID)
	span.Set("fleet.subject", change.Subject)
	span.Set("fleet.wake.receipt", last.RequestID)
	span.Set("fleet.wake.request", rid)
	err = q.db().TriggerLogSkip(q.ctx(), db.TriggerLogSkipParams{
		TriggerID: t.ID, RequestID: skipID, LegacyRequestID: skipID,
		TriggerCreatedAt: tstz(t.CreatedAt), ProjectID: target.projectID,
		Reason: "Duplicate PM change wake (trace " + span.TraceID + ")",
		Cause:  ptr("needs_you"), TriggerName: &t.Name, TriggerRevision: &t.Revision, BotID: bot,
	})
	span.End(err)
	return err == nil, err
}

func triggerChangeText(project string, parts []string) string {
	return fmt.Sprintf("Fleet: %d changes in project %s: %s", len(parts), project, strings.Join(parts, "; "))
}

// triggerChanges: the changes after the trigger's cursor that its condition names, classified by trigger_focus.go,
// and the cursor and sent limits keys after them.
func triggerChanges(q *Request, t db.Trigger, target triggerTarget, dir *Person, watchProject *string, now time.Time, manual bool, sources ...db.Trigger) ([]threadPart, int64, []string, error) {
	var focus []string
	var self, botID string
	if target.bot != nil {
		focus = []string{target.bot.ProjectId}
		botID = target.botID
	} else {
		focus, self = target.session.focus(), target.sessionID
	}
	// A bot's conversation for one subject (a problem's) sees only the tasks it works, never the whole project: each
	// of HAL0's 48 problem conversations kept a project-wide focus watch (pm-watch), and every change in project fleet
	// woke all of them (129 of 178 HAL0 runs in 1.5 h, 2026-11-26). Its bot's own trigger wakes it for its subject.
	var subjectTasks map[string]bool
	if target.session != nil {
		sc, err := q.db().TriggerSubjectScope(q.ctx(), target.sessionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		botID = sc.BotID
		if sc.BotID != "" && sc.Subject != "" {
			ids, err := q.db().TriggerSubjectTasks(q.ctx(), &target.sessionID)
			if err != nil {
				return nil, t.ChangeCursor, t.LimitsSignaled, err
			}
			subjectTasks = map[string]bool{}
			for _, id := range ids {
				subjectTasks[id] = true
			}
		}
	}
	own, children := map[string]bool{}, map[string]bool{}
	selves := []string{}
	if self != "" {
		selves = append(selves, self)
	}
	if target.bot != nil { // every conversation of the bot is its own
		ids, err := q.db().BotSessionIDs(q.ctx(), &target.bot.Id)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		for _, id := range ids {
			if id != self {
				selves = append(selves, id)
			}
		}
	}
	if len(selves) > 0 {
		// Resolve direct children once, then look up executions by session ID. The old OR with a child
		// subquery scanned execution for every conversation of a bot on every check.
		ids, err := q.db().ChildSessionIDs(q.ctx(), selves)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		ids = append(ids, selves...)
		es, err := q.db().SessionExecutionIDs(q.ctx(), ids)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		for _, id := range es {
			own["execution:"+id] = true
		}
		for _, id := range ids {
			children[id] = true
		}
	}
	deliveryScopes, err := triggerDeliveryScopes(q, t, sources)
	if err != nil {
		return nil, t.ChangeCursor, t.LimitsSignaled, err
	}
	owed, err := triggerOwed(q, sources)
	if err != nil {
		return nil, t.ChangeCursor, t.LimitsSignaled, err
	}
	cursor := t.ChangeCursor
	var shadow []triggerShadowMatch
	parts, seen := []threadPart{}, map[string]bool{}
	for {
		page, next, resync, err := triggerPage(q.ctx(), q.tx, cursor, t.IfChanged, triggerPageRows)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		if resync {
			cursor = next
			parts = append(parts, threadPart{Thread: "fleet", Text: "change history after the last check was pruned; re-read your focus with task_page"})
			shadow = append(shadow, triggerShadowMatch{Text: parts[0].Text})
			break
		}
		suppressed, err := triggerSuppressedFailures(q, botID, page)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		received := map[int64]bool{}
		if self != "" && !manual && !t.Shadow && len(page) > 0 {
			seqs := make([]int64, 0, len(page))
			for _, c := range page {
				seqs = append(seqs, c.Seq)
			}
			rows, err := q.db().SessionTriggerChangesReceived(q.ctx(), db.SessionTriggerChangesReceivedParams{
				SessionID: self, ChangeSeqs: seqs,
			})
			if err != nil {
				return nil, t.ChangeCursor, t.LimitsSignaled, err
			}
			for _, seq := range rows {
				received[seq] = true
			}
		}
		for _, c := range page {
			if received[c.Seq] || !owed(c) {
				continue
			}
			p := deref(c.ProjectID)
			if watchProject != nil && p != *watchProject {
				continue
			}
			if c.Kind != "delivery" && subjectTasks != nil && (c.TaskId == nil || !subjectTasks[*c.TaskId]) {
				continue
			}
			if c.Kind == "problem" {
				continue // Owned problems are selected from their durable pending state below.
			}
			if !slices.Contains(t.IfChanged, string(c.Kind)) || (c.Kind != "task" && c.Kind != "delivery" && seen[string(c.Kind)+c.Id]) ||
				(c.Actor != nil && own[*c.Actor]) || (c.SessionId != nil && (children[*c.SessionId] || *c.SessionId == self)) ||
				(focus != nil && c.Kind != "host" && !slices.Contains(focus, p)) ||
				!mayAccessProjectID(dir, p) {
				continue
			}
			if c.Kind == "delivery" {
				ok, err := deliveryWatchMatches(c, deliveryScopes)
				if err != nil {
					return nil, t.ChangeCursor, t.LimitsSignaled, err
				}
				if !ok {
					continue
				}
			}
			if c.Kind == "execution" {
				if suppressed[c.Id] {
					continue
				}
				if c.ExecutionWatchSignal == nil {
					// Legacy rows all read the same current state. Check it once per page, without marking any
					// actual transition for this execution seen.
					key := "legacy-execution:" + c.Id
					if seen[key] {
						continue
					}
					seen[key] = true
				} else if *c.ExecutionWatchSignal == "" {
					continue
				}
			}
			// A task can make several transitions in one page; a superseded execution signal can precede a qualifying one.
			s, err := classify(q, c, target, manual)
			if err != nil {
				return nil, t.ChangeCursor, t.LimitsSignaled, err
			}
			if c.Kind != "task" && c.Kind != "delivery" && (s != "" || c.Kind != "execution" && c.Kind != "question") {
				seen[string(c.Kind)+c.Id] = true
			}
			if s != "" && c.Kind == "question" && c.Op == "I" && listsQuestions(target.bot, t) {
				continue // an open question addressed to the bot is an item of its list, below
			}
			if s != "" {
				thread := changeThread(c.Change)
				if c.Kind == "delivery" {
					thread = "delivery:" + p + ":" + c.Id
				}
				parts = append(parts, threadPart{Thread: thread, Text: s, ChangeSeq: c.Seq})
				if t.Shadow {
					shadow = append(shadow, triggerShadowMatch{Seq: c.Seq, At: formatTimeOpt(&c.At), Thread: thread, Text: s})
				}
			}
		}
		cursor = next
		// One page per pass: the cursor commits after it, so a long backlog (a busy hour of 50 runs, a pass lost to a
		// restart) moves forward page by page instead of being read whole again each pass and never committing
		// (pass.triggers ran 111 to 334 s on prod, 2026-11-26, and was cancelled by each release). The trigger runs
		// again at its next pass for the rest.
		break
	}
	if t.Shadow {
		events, err := triggerShadowFeed(q, t, dir, watchProject, t.ChangeCursor, cursor, own, children, shadow)
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		shadow = append(shadow, events...)
	}
	if t.Shadow && len(shadow) > 0 {
		if err := q.db().TriggerLogShadow(q.ctx(), db.TriggerLogShadowParams{
			TriggerID: t.ID, RequestID: "shadow:" + fmt.Sprint(t.Revision) + ":" + fmt.Sprint(cursor), ProjectID: t.ProjectID,
			Cause: ptr(string(jsonBytes(shadow))), TriggerRevision: &t.Revision, BotID: t.BotID,
		}); err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
	}
	if target.bot != nil && slices.Contains(t.IfChanged, "problem") {
		pending, err := q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: target.bot.Id, BatchAt: tstz(now)})
		if err != nil {
			return nil, t.ChangeCursor, t.LimitsSignaled, err
		}
		if !pending && listsQuestions(target.bot, t) {
			open, err := questionsDue(q, target.bot.Id, now)
			if err != nil {
				return nil, t.ChangeCursor, t.LimitsSignaled, err
			}
			pending = len(open) > 0
		}
		if pending {
			// Reserve the subject here. Admission reads the current batch while holding its locks.
			parts = append(parts, threadPart{Thread: problemsSubject})
		}
	}
	keys := t.LimitsSignaled
	if slices.Contains(t.IfChanged, "limits") {
		signals, sent, err := limitSignals(q, dir, t.LimitsSignaled)
		if err != nil {
			log.Printf("trigger %s: limits: %v", t.ID, err) // a limits read problem never blocks the other changes
		} else if len(signals) > 0 {
			for _, s := range signals {
				parts = append(parts, threadPart{Thread: "fleet:limits", Text: s})
			}
			keys = sent
		}
	}
	return parts, cursor, keys, nil
}

// triggerOwed: a shared scan starts at the earliest cursor of its sources, but owes a change only to a source that
// watches its kind and has not passed it: a rule that starts at the head never gets an older sibling's backlog.
func triggerOwed(q *Request, sources []db.Trigger) (func(change) bool, error) {
	if len(sources) < 2 {
		return func(change) bool { return true }, nil
	}
	at := make([]uint64, len(sources))
	for i, source := range sources {
		xid, err := q.db().StreamChangeXid(q.ctx(), source.ChangeCursor)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // no position, or a pruned one: before every row the log holds
		} else if err != nil {
			return nil, err
		}
		if at[i], err = strconv.ParseUint(xid, 10, 64); err != nil {
			return nil, err
		}
	}
	return func(c change) bool {
		xid, err := strconv.ParseUint(c.Xid, 10, 64)
		for i, source := range sources {
			if slices.Contains(source.IfChanged, string(c.Kind)) && (err != nil || xid > at[i] || xid == at[i] && c.Seq > source.ChangeCursor) {
				return true
			}
		}
		return false
	}, nil
}

// listsQuestions: a Problems duty bot gets the questions addressed to it with its Problems, in one batch.
func listsQuestions(b *botFull, t db.Trigger) bool {
	return b != nil && b.Settings.Duty != nil && b.Settings.Duty.Problems != nil && t.Enabled && slices.Contains(t.IfChanged, "problem")
}

// triggerShadowMatch: with a text, a message the rule would send; with an episode, a work event of the signal feed,
// whether or not the rule would wake on it.
type triggerShadowMatch struct {
	Seq         int64                      `json:"seq,omitempty"`
	At          *string                    `json:"at,omitempty"`
	Thread      string                     `json:"thread,omitempty"`
	Text        string                     `json:"text,omitempty"`
	Episode     string                     `json:"episode,omitempty"`
	Channel     contract.SignalChannelName `json:"channel,omitempty"`
	Consequence contract.SignalConsequence `json:"consequence,omitempty"`
	Cause       string                     `json:"cause,omitempty"`
	Woke        bool                       `json:"woke,omitempty"`
	Own         bool                       `json:"own,omitempty"` // the target's own run, which never wakes it
}

const triggerPageRows = 500

// triggerPage: since() for a trigger. It reads only the rows the condition can match, so a busy log does not outrun
// the pass, and a page that reaches the end moves the cursor to the head, so a quiet rule's cursor is never pruned.
func triggerPage(ctx context.Context, tx pgx.Tx, cursor int64, kinds []string, limit int) (out []change, next int64, resync bool, err error) {
	d := db.New(tx)
	if err = d.StreamActivityCopy(ctx); err != nil {
		return nil, cursor, false, err
	}
	xid := "0"
	if cursor > 0 {
		if xid, err = d.StreamChangeXid(ctx, cursor); errors.Is(err, pgx.ErrNoRows) {
			next, err = head(ctx, tx)
			return nil, next, true, err
		} else if err != nil {
			return nil, cursor, false, err
		}
	}
	to, err := head(ctx, tx)
	if err != nil || to == 0 || to == cursor {
		return nil, cursor, false, err
	}
	toXid, err := d.StreamChangeXid(ctx, to)
	if err != nil {
		return nil, cursor, false, err
	}
	// The horizon may read older than at the last pass; a cursor never goes back, or its changes would wake twice.
	if cursor > 0 {
		at, errAt := strconv.ParseUint(xid, 10, 64)
		end, errEnd := strconv.ParseUint(toXid, 10, 64)
		if err := errors.Join(errAt, errEnd); err != nil || end < at || end == at && to < cursor {
			return nil, cursor, false, err
		}
	}
	rows, err := d.StreamChangesWatched(ctx, db.StreamChangesWatchedParams{Xid: xid, Seq: cursor, ToXid: toXid, ToSeq: to,
		Kinds: kinds, Lim: int32(limit)})
	if err != nil {
		return nil, cursor, false, err
	}
	for _, r := range rows {
		out = append(out, changeOf(db.StreamChangesFirstRow(r)))
	}
	next = to
	if len(out) == limit {
		next = out[limit-1].Seq
	}
	return out, next, false, nil
}

// triggerShadowFeed: the signal feed's events between two positions of a shadow rule, in its project, marked with what
// the rule would do. The comparison over a day then reads one record: what the feed showed and what would have woken.
func triggerShadowFeed(q *Request, t db.Trigger, dir *Person, watchProject *string, from, to int64, own, children map[string]bool,
	matched []triggerShadowMatch) ([]triggerShadowMatch, error) {
	project := deref(t.ProjectID)
	if from == to || !mayAccessProjectID(dir, project) || watchProject != nil && *watchProject != project {
		return nil, nil
	}
	d, ctx := q.db(), q.ctx()
	position := func(seq int64) (uint64, error) {
		text, err := d.StreamChangeXid(ctx, seq)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // pruned; the resync entry says so
		} else if err != nil {
			return 0, err
		}
		return strconv.ParseUint(text, 10, 64)
	}
	fromXid, err := position(from)
	if err != nil {
		return nil, err
	}
	toXid, err := position(to)
	if err != nil {
		return nil, err
	}
	if from > 0 && fromXid == 0 {
		return nil, nil
	}
	woke := map[int64]bool{}
	for _, m := range matched {
		woke[m.Seq] = true
	}
	var out []triggerShadowMatch
	for {
		rows, err := d.SignalEvents(ctx, db.SignalEventsParams{Xid: strconv.FormatUint(fromXid, 10), Seq: from, Lim: signalMaxLimit})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			xid, err := strconv.ParseUint(row.XidText, 10, 64)
			if err != nil {
				return nil, err
			}
			if xid > toXid || xid == toXid && row.Seq > to {
				return out, nil
			}
			fromXid, from = xid, row.Seq
			if deref(row.ProjectID) != project || row.Kind == "execution" && deref(row.TaskID) == "" && deref(row.SessionID) != "" {
				continue // another project, or a person's conversation
			}
			var o signalObserved
			if len(row.WorkSnapshot) > 0 {
				if err := json.Unmarshal(row.WorkSnapshot, &o); err != nil {
					return nil, err
				}
			}
			e := signalEvent(row.Kind, row.ID, row.WorkState, row.WorkObservation, deref(row.TaskID), project, o)
			if e.Consequence == contract.SignalConsequenceProgress {
				continue
			}
			out = append(out, triggerShadowMatch{Seq: row.Seq, At: formatTimeOpt(&row.At), Episode: e.Episode, Channel: e.Channel,
				Consequence: e.Consequence, Cause: deref(e.Cause), Woke: woke[row.Seq],
				Own: row.Kind == "execution" && (own["execution:"+row.ID] || row.SessionID != nil && children[*row.SessionID])})
		}
		if len(rows) < signalMaxLimit {
			return out, nil
		}
	}
}

var errArchivedRecipient = errors.New("recipient conversation is archived")

// sessionTargetTrigger: the trigger wakes one conversation (not a bot, whose conversation botConversation reopens).
// A deleted trigger's wake keeps its target type through the conversation: a non-bot conversation is session-targeted.
func sessionTargetTrigger(q *Request, id string, s *agentSession) (bool, error) {
	t, err := unscoped(q, func() (db.Trigger, error) { return q.db().TriggerGet(q.ctx(), id) })
	if errors.Is(err, pgx.ErrNoRows) {
		return s.BotID == "", nil
	}
	return err == nil && t.BotID == nil && t.SessionID != nil, err
}

// archivedTriggerRecipient: a session-targeted trigger wake whose conversation is archived (checked by the caller
// under the session row lock).
func archivedTriggerRecipient(q *Request, s *agentSession, source, triggerID string) (bool, error) {
	if source != "trigger" || triggerID == "" || s.ArchivedAt == nil {
		return false, nil
	}
	return sessionTargetTrigger(q, triggerID, s)
}
