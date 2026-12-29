// Subscriptions and replay (docs/designs/fleet-telemetry.md#subscriptions-and-replay): signals_read reads the work
// transitions of the change feed with the state, cause and owner fleet_change() observed, by channel and view, and
// signals_ack stores how far one reader got. Reads change nothing and nothing here wakes anyone.
package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("signals_read", signalsRead)
	op("signals_ack", signalsAck)
}

const (
	signalLimit, signalMaxLimit = 500, 1000
	// The feed keeps 24 hours (StreamPruneChanges); a position this old may have lost rows behind it.
	signalHistory = 23 * time.Hour
	// The Hub cuts a reply at 64 KiB in the middle (agentHubMaxReplyBytes): a cut page under a whole cursor would be
	// acknowledged with events the reader never saw. So a page ends by size too, and the cursor stops with it.
	signalReplyBytes, signalSnapshotBytes = 48 << 10, 32 << 10
)

var signalChannels = []contract.SignalChannel{
	{Channel: contract.SignalChannelNameLaunch, Recipient: "dispatcher", Action: "Check why placement refused and the time to start."},
	{Channel: contract.SignalChannelNameServices, Recipient: "duty", Action: "See which executor, gateway or browser refused and which work it hit."},
	{Channel: contract.SignalChannelNameTools, Recipient: "agent", Action: "Fix the parameters, permission or conflict, or take the allowed next step."},
	{Channel: contract.SignalChannelNameResults, Recipient: "task owner", Action: "Check the required result and resume the work."},
	{Channel: contract.SignalChannelNameCompleteness, Recipient: "master", Action: "See lag, a gap or an uncovered source and start reconciliation."},
}

var signalNotes = []string{
	"A single refused tool call is not in the feed: the caller has its reply, and analytics_impact counts it.",
	"Details are read with task_get, execution_get and problem_get under their own access checks.",
}

var (
	signalName = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	signalWord = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,29}$`)
)

// signalSubscription: the stored name of a reader's position. A proven task run has names of its own, so it never moves
// its director's position, and each filter has its own, so a changed filter cannot skip what the old one left out.
func signalSubscription(q *Request, name, filter string) (string, error) {
	if !signalName.MatchString(name) {
		return "", fail(400, "subscription: 1 to 64 letters, digits, '.', '_', ':' or '-'")
	}
	if q.agentRunTask != "" {
		name = "task:" + q.agentRunTask + "/" + name
	}
	return name + "/" + filter, nil
}

type signalCursor struct {
	xid    uint64
	seq    int64
	at     time.Time
	filter string
}

func (c signalCursor) String() string {
	return strconv.FormatUint(c.xid, 10) + "." + strconv.FormatInt(c.seq, 10) + "." + strconv.FormatInt(c.at.Unix(), 10) + "." + c.filter
}

func parseSignalCursor(s string) (c signalCursor, err error) {
	parts := strings.Split(s, ".")
	bad := fail(400, "cursor: pass the cursor of a signals_read reply")
	if len(parts) != 4 || !signalWord.MatchString("f"+parts[3]) {
		return c, bad
	}
	var unix int64
	var e1, e2, e3 error
	c.xid, e1 = strconv.ParseUint(parts[0], 10, 64)
	c.seq, e2 = strconv.ParseInt(parts[1], 10, 64)
	unix, e3 = strconv.ParseInt(parts[2], 10, 64)
	if errors.Join(e1, e2, e3) != nil || c.seq < 0 || unix > time.Now().Add(time.Minute).Unix() {
		return c, bad
	}
	c.at, c.filter = time.Unix(unix, 0).UTC(), parts[3]
	return c, nil
}

func signalFilter(r *contract.SignalsReadRequest, view contract.SignalView) string {
	projects, channels, consequences := slices.Clone(r.ProjectIds), slices.Clone(r.Channels), slices.Clone(r.Consequences)
	slices.Sort(projects)
	slices.Sort(channels)
	slices.Sort(consequences)
	sum := sha256.Sum256(jsonBytes([]any{view, projects, channels, consequences}))
	return hex.EncodeToString(sum[:6])
}

// signalEntry: an event with what decides its visibility and never leaves the coordinator.
type signalEntry struct {
	contract.SignalEvent
	conversation bool // a run of a conversation without a task
}

type signalSelect struct {
	person, task string // the reader, and the task of a proven task run
	view         contract.SignalView
	projects     []string
	channels     []contract.SignalChannelName
	consequences []contract.SignalConsequence
}

func (s signalSelect) takes(e signalEntry) bool {
	owner, task := deref(e.Owner), deref(e.TaskId)
	switch {
	case e.conversation && owner != s.person: // another person's conversation is not reported
		return false
	case s.task != "" && task != s.task:
		return false
	case s.view == contract.SignalViewWorker && s.task == "" && owner != s.person:
		return false
	case len(s.projects) > 0 && !slices.Contains(s.projects, deref(e.ProjectId)):
		return false
	case len(s.channels) > 0 && !slices.Contains(s.channels, e.Channel):
		return false
	case len(s.consequences) > 0:
		return slices.Contains(s.consequences, e.Consequence)
	}
	return s.view != contract.SignalViewMaster || e.Consequence != contract.SignalConsequenceProgress
}

// signalObserved: what fleet_change() stored with a transition (change.work_snapshot).
type signalObserved struct {
	Cause   string `json:"cause"`
	Owner   string `json:"owner"`
	Rule    string `json:"rule"`
	Source  string `json:"source"`
	Task    string `json:"task"`
	Episode int64  `json:"episode"`
}

// signalEvent classifies one observation into a closed channel, consequence and cause code; stored free text stays here.
func signalEvent(kind, ref, state, observation, task, project string, o signalObserved) signalEntry {
	e := contract.SignalEvent{Kind: kind, Ref: ref, State: state, Episode: kind + ":" + ref, Owner: optStr(o.Owner),
		ProjectId: optStr(project), Channel: contract.SignalChannelNameResults, Consequence: contract.SignalConsequenceProgress}
	cause := ""
	switch kind {
	case "task":
		task = ref
		cause = signalTaskCause(o.Cause)
		switch state {
		case "failed":
			e.Consequence = contract.SignalConsequenceFailed
		case "waiting":
			e.Consequence = contract.SignalConsequenceBlocked
		case "held", "paused":
			e.Consequence = contract.SignalConsequenceHeld
		case "completed":
			e.Consequence = contract.SignalConsequenceSucceeded
		}
	case "execution":
		terminal := state == "succeeded" || state == "failed" || state == "cancelled"
		switch {
		case observation == "unconfirmed" && !terminal:
			e.Consequence, e.Channel = contract.SignalConsequenceFailed, contract.SignalChannelNameServices
			cause = "unconfirmed"
		case state == "preparing" && o.Cause != "":
			e.Consequence, e.Channel = contract.SignalConsequenceBlocked, contract.SignalChannelNameLaunch
			cause = signalTaskCause(o.Cause)
		case state == "waiting":
			e.Consequence = contract.SignalConsequenceBlocked
		case state == "succeeded":
			e.Consequence = contract.SignalConsequenceSucceeded
		case state == "failed" || state == "cancelled":
			if state == "failed" {
				e.Consequence = contract.SignalConsequenceFailed
			}
			cause, e.Channel = signalRunCause(o.Cause)
		}
	case "problem":
		task = o.Task
		e.Episode += ":" + strconv.FormatInt(o.Episode, 10)
		cause = signalProblemCause(o)
		e.Channel = signalProblemChannel(o)
		e.Consequence = contract.SignalConsequenceFailed
		if state == "closed" {
			e.Consequence = contract.SignalConsequenceResolved
		}
	}
	e.TaskId, e.Cause = optStr(task), optStr(cause)
	return signalEntry{SignalEvent: e}
}

func signalTaskCause(raw string) string {
	switch {
	case raw == "" || signalWord.MatchString(raw):
		return raw
	case strings.HasPrefix(raw, "awaiting live-check"):
		return "live-check"
	case raw == "awaiting recovery" || raw == "awaiting result":
		return strings.ReplaceAll(raw, " ", "-")
	}
	return "other"
}

func signalRunCause(raw string) (string, contract.SignalChannelName) {
	if raw == "" {
		return "", contract.SignalChannelNameResults
	}
	// A pipeline step that failed carries its child's own problem.
	raw = strings.TrimPrefix(raw, "step:failed: ")
	// The vocabulary names the cause. The gateway's class counts only where it says nothing: a class alone would send
	// every refused parameter, right and secret to duty under one cause.
	cause := contract.PlainCause(raw, raw).Cause
	// problemOf writes infra: or step: by what placement does next, not by what was refused, and the vocabulary lists
	// a code (budget-reached) under one of them.
	if code, ok := strings.CutPrefix(raw, "infra:"); ok && cause == "step" {
		cause = contract.PlainCause("step:"+code, raw).Cause
	}
	if cause == "step" || cause == "other" {
		if class := runGatewayErrorClass(raw); class != contract.CallUnknown {
			cause = "connection-" + string(class)
		}
	}
	channel := contract.SignalChannelNameServices
	switch cause {
	case "unplaceable":
		channel = contract.SignalChannelNameLaunch
	case "bad-request", "provider-rejected", "key", "budget", "secret", "reference", "bot-no-operations",
		"push-unconfirmed", "authority-denied", "connection-caller", "connection-key":
		channel = contract.SignalChannelNameTools
	case "nothing_delivered", "stopped", "agent-turn", "script-failed", "step":
		channel = contract.SignalChannelNameResults
	}
	// The readiness check that failed (tool:browser, checkout) is part of the common cause; its message is not.
	if rest, ok := strings.CutPrefix(raw, readinessCheckPrefix); ok {
		if fields := strings.Fields(rest); len(fields) > 0 && impactName.MatchString(fields[0]) {
			cause += ":" + strings.TrimSuffix(fields[0], ":")
		}
	}
	return cause, channel
}

func signalProblemCause(o signalObserved) string {
	switch {
	case o.Source == "task-recovery":
		if kind := o.Cause[strings.LastIndex(o.Cause, ":")+1:]; signalWord.MatchString(kind) {
			return o.Source + ":" + kind
		}
		return o.Source
	case o.Source == deliveryGapSource: // its cause names the task
		return o.Source
	case o.Source != "agent" && impactName.MatchString(o.Cause): // an agent's own cause is its free text
		return impactSafeClass(o.Cause)
	}
	return o.Rule
}

func signalProblemChannel(o signalObserved) contract.SignalChannelName {
	switch {
	case o.Source == "task-recovery":
		return contract.SignalChannelNameResults
	case o.Source == "dispatch" || o.Rule == "dispatch" || o.Rule == "placement-defect" || o.Rule == "reviewer-placement":
		return contract.SignalChannelNameLaunch
	case o.Source == "agent-gaps" || o.Rule == "agent-run-gap":
		return contract.SignalChannelNameTools
	case strings.HasPrefix(o.Rule, "absence") || strings.HasPrefix(o.Cause, "problem:telemetry:"):
		return contract.SignalChannelNameCompleteness
	}
	return contract.SignalChannelNameServices
}

func signalsRead(q *Request, r *contract.SignalsReadRequest) (contract.SignalsReadReply, error) {
	out := contract.SignalsReadReply{Events: []contract.SignalEvent{}, Channels: []contract.SignalChannel{}, Notes: signalNotes}
	pick := signalSelect{person: q.person.Email, task: q.agentRunTask, view: r.View, projects: r.ProjectIds,
		channels: r.Channels, consequences: r.Consequences}
	if pick.task != "" {
		pick.view = contract.SignalViewWorker
	}
	for _, id := range r.ProjectIds {
		if !mayAccessProjectID(q.person, id) {
			return out, fail(404, "Unknown project")
		}
	}
	for _, c := range signalChannels {
		if len(r.Channels) == 0 || slices.Contains(r.Channels, c.Channel) {
			out.Channels = append(out.Channels, c)
		}
	}
	filter := signalFilter(r, pick.view)
	name, err := signalSubscription(q, r.Subscription, filter)
	if err != nil {
		return out, err
	}
	d, ctx := q.db(), q.ctx()
	// The horizon reads pg_stat_activity's copy of this transaction (stream.go, since).
	if err := d.StreamActivityCopy(ctx); err != nil {
		return out, err
	}
	var from signalCursor
	known := false
	if r.After != nil {
		if from, err = parseSignalCursor(*r.After); err != nil {
			return out, err
		}
		if from.filter != filter {
			return out, fail(400, "after: that cursor belongs to another view or filter")
		}
		known = true
	} else {
		p, err := d.SignalPosition(ctx, db.SignalPositionParams{Person: pick.person, Subscription: name})
		if err == nil {
			xid, err := strconv.ParseUint(p.Xid, 10, 64)
			if err != nil {
				return out, err
			}
			from, known = signalCursor{xid: xid, seq: p.Seq, at: p.SeenAt, filter: filter}, true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
	}
	now := time.Now().UTC()
	var grouped []signalEntry
	used := 0 // bytes of the events in the reply
	if !known || from.at.Before(now.Add(-signalHistory)) {
		gap := contract.SignalGap{Reason: "new-subscription", Snapshot: []contract.SignalEvent{}}
		since := now.Add(-signalHistory)
		if known {
			// What the feed still holds after the position follows below; only what it pruned is lost.
			gap.Reason, gap.Since, since = "history-expired", ptr(from.at.Format(time.RFC3339)), from.at
		}
		entries, truncated, err := signalSnapshot(q, r.ProjectIds, since)
		if err != nil {
			return out, err
		}
		gap.SnapshotTruncated = truncated
		for _, e := range entries {
			if pick.takes(e) {
				size := len(jsonBytes(e.SignalEvent)) + 1
				if used+size > signalSnapshotBytes {
					gap.SnapshotTruncated = true
					break
				}
				used += size
				gap.Snapshot = append(gap.Snapshot, e.SignalEvent)
				grouped = append(grouped, e)
			}
		}
		out.Gap = &gap
	}
	if !known {
		head, err := d.SignalHead(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			head, err = db.SignalHeadRow{XidText: "0"}, nil
		}
		if err != nil {
			return out, err
		}
		xid, err := strconv.ParseUint(head.XidText, 10, 64)
		if err != nil {
			return out, err
		}
		from = signalCursor{xid: xid, seq: head.Seq, at: now, filter: filter}
	}
	limit := signalLimit
	if r.Limit != nil {
		limit = int(min(max(*r.Limit, 1), signalMaxLimit))
	}
	var rows []db.SignalEventsRow
	if known {
		rows, err = d.SignalEvents(ctx, db.SignalEventsParams{Xid: strconv.FormatUint(from.xid, 10), Seq: from.seq, Lim: int32(limit)})
		if err != nil {
			return out, err
		}
	}
	if out.Held, err = d.StreamChangesHeld(ctx); err != nil {
		return out, err
	}
	out.More = len(rows) == limit
	next := from
	for _, row := range rows {
		xid, err := strconv.ParseUint(row.XidText, 10, 64)
		if err != nil {
			return out, err
		}
		var o signalObserved
		if len(row.WorkSnapshot) > 0 {
			if err := json.Unmarshal(row.WorkSnapshot, &o); err != nil {
				return out, err
			}
		}
		e := signalEvent(row.Kind, row.ID, row.WorkState, row.WorkObservation, deref(row.TaskID), deref(row.ProjectID), o)
		e.conversation = row.Kind == "execution" && deref(row.TaskID) == "" && deref(row.SessionID) != ""
		e.Id, e.Version, e.At = e.Episode+"#"+strconv.FormatInt(row.Seq, 10), row.Seq, row.At.UTC().Format(time.RFC3339Nano)
		if pick.takes(e) {
			size := len(jsonBytes(e.SignalEvent)) + 1
			if used+size > signalReplyBytes {
				out.More = true // this row starts the next page
				break
			}
			used += size
			out.Events = append(out.Events, e.SignalEvent)
			grouped = append(grouped, e)
		}
		next.xid, next.seq, next.at = xid, row.Seq, row.At.UTC()
	}
	// A reader that reached the end has seen everything up to now: an idle feed must not look like lost history.
	if known && !out.More && !out.Held {
		next.at = now
	}
	out.Cursor = next.String()
	if pick.view == contract.SignalViewDuty {
		out.Groups = signalGroups(grouped)
	}
	return out, nil
}

// signalSnapshot: the current state to reconcile from after a gap; not the transitions that were lost.
func signalSnapshot(q *Request, projects []string, since time.Time) (out []signalEntry, truncated bool, err error) {
	d, ctx := q.db(), q.ctx()
	projects = append([]string{}, projects...)
	add := func(e signalEntry, at time.Time) {
		e.Id, e.At, e.Current = "snapshot:"+e.Episode, at.UTC().Format(time.RFC3339Nano), ptr(true)
		out = append(out, e)
	}
	tasks, err := d.SignalSnapshotTasks(ctx, projects)
	if err != nil {
		return nil, false, err
	}
	for _, t := range tasks {
		state := string(t.State)
		if deref(t.PauseReason) == "held" {
			state = "held"
		}
		add(signalEvent("task", t.ID, state, "", "", deref(t.ProjectID),
			signalObserved{Cause: cmp.Or(deref(t.PauseReason), deref(t.WaitReason)), Owner: t.Owner}), t.StateAt)
	}
	runs, err := d.SignalSnapshotRuns(ctx, db.SignalSnapshotRunsParams{Since: since, ProjectIds: projects})
	if err != nil {
		return nil, false, err
	}
	for _, x := range runs {
		cause := deref(x.Problem)
		if x.State == "preparing" {
			cause = deref(x.WaitReason)
		}
		e := signalEvent("execution", x.ID, string(x.State), string(x.Observation), deref(x.TaskID), deref(x.ProjectID),
			signalObserved{Cause: cause, Owner: x.Owner})
		e.conversation = deref(x.TaskID) == "" && deref(x.SessionID) != ""
		add(e, x.UpdatedAt)
	}
	problems, err := d.SignalSnapshotProblems(ctx, projects)
	if err != nil {
		return nil, false, err
	}
	for _, p := range problems {
		add(signalEvent("problem", p.ID, p.State, "", "", deref(p.ProjectID), signalObserved{Cause: p.Cause, Rule: p.Rule,
			Source: p.Source, Task: p.TaskID, Owner: p.Owner, Episode: int64(p.Reopened)}), p.PhaseAt)
	}
	return out, len(tasks) == 500 || len(runs) == 500 || len(problems) == 500, nil
}

// signalGroups: one group per channel and cause of what failed or waits, with the work it hit.
func signalGroups(entries []signalEntry) []contract.SignalGroup {
	out := []contract.SignalGroup{}
	at := map[string]int{}
	for _, e := range entries {
		if e.Cause == nil || e.Consequence != contract.SignalConsequenceFailed && e.Consequence != contract.SignalConsequenceBlocked {
			continue
		}
		key := string(e.Channel) + "\x00" + *e.Cause
		i, ok := at[key]
		if !ok {
			i = len(out)
			at[key] = i
			out = append(out, contract.SignalGroup{Channel: e.Channel, Cause: *e.Cause, TaskIds: []string{}})
		}
		out[i].Events++
		if task := deref(e.TaskId); task != "" && !slices.Contains(out[i].TaskIds, task) {
			out[i].TaskIds = append(out[i].TaskIds, task)
		}
	}
	slices.SortStableFunc(out, func(a, b contract.SignalGroup) int { return cmp.Compare(len(b.TaskIds), len(a.TaskIds)) })
	return out
}

func signalsAck(q *Request, r *contract.SignalsAckRequest) (contract.SignalsAckReply, error) {
	out := contract.SignalsAckReply{Cursor: r.Cursor}
	c, err := parseSignalCursor(r.Cursor)
	if err != nil {
		return out, err
	}
	name, err := signalSubscription(q, r.Subscription, c.filter)
	if err != nil {
		return out, err
	}
	n, err := q.db().SignalPositionSave(q.ctx(), db.SignalPositionSaveParams{Person: q.person.Email, Subscription: name,
		Xid: strconv.FormatUint(c.xid, 10), Seq: c.seq, SeenAt: c.at})
	out.Saved = n > 0
	return out, err
}
