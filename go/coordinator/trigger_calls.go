// A Schedule entry that calls an operation (docs/designs/fleet-triggers.md, "An entry calls an operation"): a time
// plus one call of a Fleet operation with its input, made as whoever saved the entry last, through the operation's
// ordinary gate. The older form, an entry that wakes a bot or a conversation, is triggerCheck.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

// triggerOps: what an entry may call, with the line the Schedule page shows for it.
var triggerOps = map[string]string{
	"task_create":  "Creates a task",
	"pipeline_run": "Runs a method",
	"bot_run":      "Starts a bot",
	"message_send": "Tells a conversation",
	"fleet_job":    "Fleet's own work",
}

// fleetJobs: the jobs of fleet_job, with their Schedule lines; a new job is a row here and a case in fleetJob. Fleet itself, as the saver of an entry, calls these and
// nothing else.
var fleetJobs = map[string]string{
	"price-refresh": "Reads the providers' prices; a changed price waits in a Problem",
	"local-usage":   "Counts the closed UTC day's local Claude and Codex tokens on personal hosts",
	"paid-check":    "Keeps one Problem per service whose billed use lacks an amount or a price",
	"daily-summary": "Sends the owner the day's summary in Telegram",
	releaseJob:      "Starts Fleet's release when somebody has waited an hour for a merged change",
}

const releaseJob = "release"

const triggerWaits = "Waits until "

// opWait: an operation's answer "not now, at this time". The entry that called it keeps its time unserved, writes the
// answer down once and calls again then. To any other caller it is a 409.
type opWait struct {
	until time.Time
	why   string
}

func (w *opWait) Error() string {
	return triggerWaits + w.until.UTC().Format("2 Jan 15:04") + " UTC: " + w.why
}
func (w *opWait) Unwrap() error { return fail(409, w.Error()) }

func init() { op("fleet_job", fleetJob) }

func fleetJob(q *Request, r *contract.FleetJobRequest) (contract.FleetJobReply, error) {
	var out contract.FleetJobReply
	if _, ok := fleetJobs[r.Job]; !ok {
		return out, fail(400, "Unknown job "+r.Job)
	}
	if r.Job == "daily-summary" {
		now := time.Now()
		err := q.app.store.Write(q.ctx(), nil, []string{telegramWatchLock}, func(w *Request) (err error) {
			var note string
			note, err = telegramDailySummary(w, now, q.entrySlot)
			if out.Note = optStr(note); note != "" { // nothing was owed
				out.Nothing = ptr(true)
			}
			return err
		})
		return out, err
	}
	if _, production := productionAccount(); !production {
		return out, fail(409, r.Job+" runs on the production coordinator only")
	}
	if r.Job == releaseJob {
		if q.agent != "" {
			return out, closed("start Fleet's own release")
		}
		note, err := releaseLook(q, time.Now(), githubFleetRead(q.ctx(), q.app), func(q *Request) (contract.PublishingReleaseStartReply, error) {
			return startFleetRelease(q, projectpublisher.Authorize)
		})
		if out.Note = optStr(note); err == nil && note == "" {
			out.Nothing = ptr(true)
		}
		return out, err
	}
	if r.Job == "local-usage" {
		note, err := queueLocalUsage(q, time.Now().UTC())
		if out.Note = optStr(note); err == nil && note == "" {
			out.Nothing = ptr(true)
		}
		return out, err
	}
	if r.Job == "paid-check" {
		return out, paidPass(q.ctx(), q.app, time.Now())
	}
	return out, pricePass(q.ctx(), q.app, fetchProviderPrice, time.Now)
}

// withRequestID gives a call its own requestId where the operation takes one: one per time of the entry, so a repeat of
// the same time after a stop does nothing twice, and the next time acts again. A saved requestId never counts.
func withRequestID(name string, body json.RawMessage, id string) json.RawMessage {
	t, ok := requestTypes[name]
	args := map[string]json.RawMessage{}
	if len(body) > 0 && json.Unmarshal(body, &args) != nil || args == nil || !ok { // null leaves no map
		return body
	}
	for i := range t.NumField() {
		if strings.HasPrefix(t.Field(i).Tag.Get("json"), "requestId") {
			args["requestId"] = jsonBytes(id)
		}
	}
	return jsonBytes(args)
}

// boundAsAgent: through an entry an agent reaches exactly what it reaches by calling the operation itself. A run's
// message_send passes the binding of its own tool call (agentBoundArguments); an agent without a run saves no such entry.
func boundAsAgent(q *Request, name string, body json.RawMessage) (json.RawMessage, error) {
	if name != "message_send" || !byAgent(q) {
		return body, nil
	}
	run, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok {
		return nil, fail(403, "An entry that sends a message is saved by a person or by a run")
	}
	args := map[string]json.RawMessage{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &args); err != nil {
			return nil, fail(400, "The input of message_send is not an object")
		}
	}
	bound, err := agentBoundArguments(q, name, args, run)
	if err != nil {
		return nil, err
	}
	return jsonBytes(bound), nil
}

// checkOpInput decodes a saved input as the operation itself would: an input that a later release no longer accepts
// fails the same way at the call, and the entry shows Failed.
func checkOpInput(name string, body json.RawMessage) error {
	t, ok := requestTypes[name]
	if _, listed := triggerOps[name]; !ok || !listed {
		return fail(400, "A Schedule entry cannot call "+name)
	}
	body = withRequestID(name, body, "check")
	if err := exactKeys(body, t); err != nil {
		return err
	}
	v := reflect.New(t).Interface()
	if err := json.Unmarshal(body, v); err != nil {
		return fail(400, "Invalid opInput for "+name)
	}
	if c, ok := v.(interface{ Validate() error }); ok {
		if err := c.Validate(); err != nil {
			return fail(400, err.Error())
		}
	}
	if name == "fleet_job" {
		if _, ok := fleetJobs[jsonPathString(body, "job")]; !ok {
			return fail(400, "Unknown job")
		}
	}
	return nil
}

// canonJSON: one spelling of a JSON value, to compare an input with what PostgreSQL returns for it.
func canonJSON(b json.RawMessage) []byte {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	return jsonBytes(v)
}

// mayCall: an entry that calls an operation is saved, changed, paused and run by whoever may write in its project and
// may call that operation with that input himself. So an operation closed to agents stays closed to an agent's entry.
func (t triggerTarget) mayCall(q *Request) error {
	project := deref(t.projectID)
	if q.person == nil || !mayWriteIn(q.person, project) {
		return fail(403, "A Schedule entry of project "+project+" requires the right to write in it")
	}
	if _, ok := triggerOps[t.op]; !ok {
		return fail(400, "A Schedule entry cannot call "+t.op)
	}
	if byAgent(q) {
		if agentDenied(t.op) {
			return closed("call " + t.op)
		}
		if _, err := boundAsAgent(q, t.op, t.opInput); err != nil {
			return err
		}
		if _, err := revisionWriteRun(q, project); err != nil {
			return err
		}
	}
	sub := *q
	sub.body = t.opInput
	if err := declaredAuth(&sub, t.op); err != nil {
		return err
	}
	if err := agentMayCall(&sub, t.op); err != nil {
		return err
	}
	if g := opGates[t.op]; g != nil {
		return g(&sub)
	}
	return nil
}

// triggerCallTarget: the target of a save. With an operation (settings.op, or the saved one) and no sessionId or botId
// the entry has no target and stands under the project its input names, else under fleet.
func triggerCallTarget(q *Request, r *contract.TriggerSaveRequest, sessionID, botID string) (triggerTarget, error) {
	if r.Settings != nil && string(r.Settings.OpInput) == "null" {
		return triggerTarget{}, fail(400, "opInput is an object; leave it out for an operation without input")
	}
	existing, err := q.db().TriggerGet(q.ctx(), r.Id)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return triggerTarget{}, err
	}
	name, input := existing.Op, json.RawMessage(existing.OpInput)
	if r.Settings != nil && r.Settings.Op != nil {
		name = *r.Settings.Op
	}
	if r.Settings != nil && r.Settings.OpInput != nil {
		input = r.Settings.OpInput
	}
	if name == "" || sessionID != "" || botID != "" {
		return triggerTargetOf(q, sessionID, botID)
	}
	project := firstString(jsonPathString(input, "projectId"), "fleet")
	if found && deref(existing.ProjectID) != project {
		return triggerTarget{}, fail(400, "An entry stays in its project "+deref(existing.ProjectID)+": make a new entry for another project")
	}
	return triggerTarget{projectID: &project, op: name, opInput: input}, nil
}

// triggerRunNow: entries whose Run now was pressed; the next call pass serves them. A restart forgets them.
var triggerRunNow sync.Map

// triggerCallPass: every entry that calls an operation and is due or was asked for, one after another, outside the
// pass that wakes bots and conversations, so a long call holds only the other calls.
func triggerCallPass(ctx context.Context, a *App, now time.Time) error {
	var due []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().TriggerDue(q.ctx())
		for _, t := range rows {
			if _, ok := triggerDue(t, now); ok && t.Op != "" {
				due = append(due, t.ID)
			}
		}
		return err
	}); err != nil {
		return err
	}
	var errs error
	for _, id := range due {
		errs = errors.Join(errs, triggerCall(ctx, a, id, now, false))
	}
	triggerRunNow.Range(func(id, _ any) bool {
		triggerRunNow.Delete(id)
		errs = errors.Join(errs, triggerCall(ctx, a, id.(string), now, true))
		return true
	})
	return errs
}

// triggerCall serves one time of an entry: it marks the time as served first, so one time makes at most one call
// whatever the call does; then it calls the operation outside any transaction; then it writes the result on the entry
// and in the audit log (who called what). A failed call is not repeated: the entry reads Failed until its next time.
func triggerCall(ctx context.Context, a *App, id string, now time.Time, manual bool) error {
	var t db.Trigger
	var saver, slot string
	fire := false
	state := func(t db.Trigger) db.TriggerStateParams {
		return db.TriggerStateParams{ID: t.ID, ChangeCursor: t.ChangeCursor, NextAt: t.NextAt, LastSlot: t.LastSlot, Fires: t.Fires,
			ObservedEffectiveSince: t.EffectiveSince, LastFireAt: t.LastFireAt, QuietChecks: t.QuietChecks, QuietSince: t.QuietSince,
			LimitsSignaled: append([]string{}, t.LimitsSignaled...)}
	}
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
		fire = false
		if t, err = q.db().TriggerGet(q.ctx(), id); err != nil || t.Op == "" {
			if errors.Is(err, pgx.ErrNoRows) {
				err = nil
			}
			return err
		}
		due := manual
		if !manual {
			slot, due = triggerDue(t, now)
		}
		if !due {
			return nil
		}
		if saver, err = q.db().AuditTriggerSaver(q.ctx(), id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if manual {
			fire = true
			return nil
		}
		st := state(t)
		switch t.WhenKind {
		case "daily":
			st.LastSlot, st.ObservedScheduleDay, st.NextAt = slot, &slot, nil
		case "at":
			st.LastSlot = slot
		default:
			st.NextAt = ptr(now.Add(time.Duration(ms(t.EveryMs)) * time.Millisecond))
		}
		st.LastError = t.LastError
		n, err := q.db().TriggerState(q.ctx(), st)
		fire = err == nil && n == 1
		return err
	}); err != nil || !fire {
		return err
	}
	out, callErr := triggerCallAs(ctx, a, t, saver, slot)
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		fresh, err := q.db().TriggerGet(q.ctx(), id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		st := state(fresh)
		var wait *opWait
		// A call that found nothing to do leaves no trace: no audit line, no count, no change record.
		if reply, ok := out.(contract.FleetJobReply); ok && callErr == nil && reply.Nothing != nil && *reply.Nothing && deref(fresh.LastError) == "" {
			return nil
		}
		switch {
		case callErr == nil:
			st.Fires, st.LastFireAt = fresh.Fires+1, &now
		case errors.As(callErr, &wait) && !manual && t.WhenKind != "at":
			st.LastSlot, st.NextAt, st.LastError = t.LastSlot, &wait.until, ptr(wait.Error())
		default:
			st.LastError = ptr(callErr.Error())
		}
		if _, err := q.db().TriggerState(q.ctx(), st); err != nil {
			return err
		}
		if callErr == nil && !manual {
			if err := q.db().TriggerRecordScheduledFire(q.ctx(), db.TriggerRecordScheduledFireParams{
				ID: id, EffectiveSince: fresh.EffectiveSince, FiredAt: tstz(now), Since: tstz(now.Add(-triggerFireWindow)),
			}); err != nil {
				return err
			}
		}
		if wait != nil {
			return nil // written on the entry; not one audit line per try
		}
		result := struct {
			Op               string `json:"op"`
			ScheduleRevision int32  `json:"scheduleRevision"`
			As               string `json:"as"`
			Manual           bool   `json:"manual,omitempty"`
			Error            string `json:"error,omitempty"`
			Reply            string `json:"reply,omitempty"`
		}{Op: t.Op, ScheduleRevision: t.Revision, As: firstString(saver, "fleet"), Manual: manual}
		if callErr != nil {
			result.Error = callErr.Error()
		} else if reply := string(jsonBytes(out)); len(reply) <= 2000 {
			result.Reply = reply
		}
		return audit(q, "trigger:"+id, "called", nil, result, auditExtra{ProjectID: t.ProjectID})
	})
}

// triggerCallAs makes the call as whoever saved the entry last: a person as that person, a run as that run (with the
// agent mark, so what is closed to agents is refused), and Fleet itself, for the entries it made, only its own jobs.
func triggerCallAs(ctx context.Context, a *App, t db.Trigger, saver, slot string) (any, error) {
	var who *Person
	agent, input := "", json.RawMessage(t.OpInput)
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		email := saver
		switch {
		case fleetActor(saver):
			if t.Op != "fleet_job" {
				return fail(403, "Fleet itself calls only its own jobs: save the entry again as a person")
			}
			email = ownerEmail(q)
		case strings.HasPrefix(saver, "execution:"):
			run, err := q.db().ExecutionByID(q.ctx(), strings.TrimPrefix(saver, "execution:"))
			if err != nil {
				return fmt.Errorf("the run that saved this entry: %w", err)
			}
			email, agent = deref(run.DirectedBy), saver
		}
		// A login without an address (site-agents) is a person of the list too; a name nobody knows calls nothing.
		if who, err = resolvePersonLive(q, email); err != nil || who == nil {
			return cmp.Or(err, error(fail(403, "This entry was saved by "+saver+", which cannot call an operation: save it again as a person")))
		}
		if agent != "" {
			q.person, q.agent = who, agent
			input, err = boundAsAgent(q, t.Op, input)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if agent != "" && agentDenied(t.Op) {
		return nil, closed("call " + t.Op)
	}
	q := scopedRequest(ctx, a, who)
	q.agent = agent
	if t.WhenKind == "daily" {
		q.entrySlot = slot
	}
	return a.runOp(q, t.Op, withRequestID(t.Op, input, "entry:"+t.ID+":"+cmp.Or(slot, "now:"+newID())), nil)
}

// ownEntries: Fleet's own four jobs as entries, made once (production only). Afterwards they are steered in Schedule
// like any other entry; a deleted one comes back at the next start.
func ownEntries(q *Request) error {
	zone := "UTC"
	if email := ownerEmail(q); email != "" {
		settings, err := personSettings(q, email)
		if err != nil {
			return err
		}
		zone = dailySummaryLocation(settings).String()
	}
	now := time.Now()
	for _, e := range []struct {
		job, name, at, zone string
		every               time.Duration
	}{
		{"daily-summary", "Daily summary", fmt.Sprintf("%02d:00", dailySummaryHour), zone, 0},
		{"price-refresh", "Price refresh", "00:30", "UTC", 0},
		{"local-usage", "Local usage", "00:35", "UTC", 0},
		{"paid-check", "Paid use check", "00:40", "UTC", 0},
		{releaseJob, "Fleet release", "", "", releaseLookGap},
	} {
		when, every := "daily", (*int64)(nil)
		if e.every > 0 {
			when, every = "every", ptr(e.every.Milliseconds())
		}
		if _, err := q.db().TriggerCreate(q.ctx(), db.TriggerCreateParams{ID: "fleet-job:" + e.job, ProjectID: ptr("fleet"), Name: e.name,
			WhenKind: when, EveryMs: every, DailyTime: e.at, DailyZone: e.zone, IfChanged: []string{}, Enabled: true, EffectiveSince: now,
			DeliveryWatch: []byte("null"), EnabledBy: "fleet", Op: "fleet_job", OpInput: jsonBytes(map[string]string{"job": e.job})}); err != nil {
			return err
		}
	}
	return nil
}

// triggerDoes: the Schedule line of an entry that calls an operation.
func triggerDoes(t db.Trigger) string {
	input := json.RawMessage(t.OpInput)
	switch project := jsonPathString(input, "projectId"); t.Op {
	case "fleet_job":
		return fleetJobs[jsonPathString(input, "job")]
	case "task_create":
		return "Creates a task in " + project
	case "pipeline_run":
		return strings.TrimSpace("Runs a method in " + project)
	}
	return triggerOps[t.Op]
}
