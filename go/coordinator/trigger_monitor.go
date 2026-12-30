package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	triggerFireWindow    = 10 * time.Minute
	triggerMonitorSource = "trigger-monitor"

	nightlyPreset = "nightly-check"
	nightlyLimit  = 2 * time.Hour
)

type triggerPassCoverage struct {
	from, through, completed time.Time
}

func triggerMonitorGrace() time.Duration {
	return 3 * time.Duration(triggerTickMs()) * time.Millisecond
}

func (a *App) observeTriggerPass(start, completed time.Time) {
	coverage := triggerPassCoverage{from: start, through: start, completed: completed}
	if prior := a.triggerCoverage.Load(); prior != nil && start.Sub(prior.through) < triggerMonitorGrace() {
		coverage.from = prior.from
	}
	a.triggerCoverage.Store(&coverage)
}

func (a *App) observedTriggers(now time.Time) *triggerPassCoverage {
	coverage := a.triggerCoverage.Load()
	if coverage == nil || now.Sub(coverage.completed) >= triggerMonitorGrace() {
		return nil
	}
	return coverage
}

// Look back to the most recent daily slot so a missed check can remain overdue after midnight.
func triggerOverdueSlot(t db.Trigger, at time.Time) time.Time {
	switch t.WhenKind {
	case "every":
		if t.NextAt != nil {
			return *t.NextAt
		}
		return t.EffectiveSince
	case "at":
		if _, done := onceSlot(t); !done && !t.NextAt.After(at) {
			return *t.NextAt
		}
	case "daily":
		local, clock, ok := dailyClock(t, at)
		if !ok {
			return time.Time{}
		}
		day := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, local.Location())
		for _, date := range []time.Time{day, day.AddDate(0, 0, -1)} {
			slot := dailySlot(date, clock)
			if !slot.IsZero() && !slot.After(at) {
				if !slot.Before(t.EffectiveSince) && date.Format(dailyDate) > t.LastSlot {
					return slot
				}
				break
			}
		}
	}
	return time.Time{}
}

func triggerBurst(t db.Trigger, now time.Time) (count int, burst bool) {
	for _, fired := range t.ScheduledFires {
		if fired.After(now.Add(-triggerFireWindow)) && !fired.After(now) {
			count++
		}
	}
	if count >= 60 {
		return count, true
	}
	if count < 6 {
		return count, false
	}
	if t.WhenKind == "daily" {
		return count, true
	}
	gap := ms(t.EveryMs) - triggerTickMs()/2
	return count, gap > 0 && int64(count) >= 2*(triggerFireWindow.Milliseconds()/gap+1)
}

func observedTrigger(q *Request, row db.TriggerOverviewRow, now time.Time, coverage *triggerPassCoverage) (contract.TriggerMonitorState, string, error) {
	t := row.Trigger
	switch {
	case !t.Enabled:
		return "paused", "The schedule is paused.", nil
	case row.BotPaused:
		return "paused", "The target bot is paused.", nil
	case deref(t.LastError) == triggerPermissionWait:
		return "overdue", triggerPermissionWait, nil
	case t.WhenKind == "daily" && t.NextAt != nil && now.Before(*t.NextAt): // the operation said when (opWait)
		return "scheduled", deref(t.LastError), nil
	case t.WhenKind == "manual":
		if t.PresetID == youtrackPreset {
			return "manual", "Runs on verified YouTrack activity.", nil
		}
		return "manual", "Runs only when requested.", nil
	case coverage == nil || coverage.through.Before(t.EffectiveSince):
		return "unknown", "Fleet has no recent scheduler observation for this trigger.", nil
	}
	valid := ms(t.EveryMs) > 0
	if t.WhenKind == "daily" {
		_, _, valid = dailyClock(t, now)
	}
	if t.WhenKind == "at" {
		valid = t.NextAt != nil
	}
	if !valid {
		return "unknown", "Fleet could not read this trigger’s schedule.", nil
	}
	if count, burst := triggerBurst(t, now); burst {
		return "runaway", fmt.Sprintf("%d automatic firings in the last 10 minutes.", count), nil
	}
	due := triggerOverdueSlot(t, now)
	if !due.IsZero() && coverage.through.Sub(due) >= triggerMonitorGrace() && coverage.through.Sub(coverage.from) >= triggerMonitorGrace() {
		busy, err := triggerBusy(q, t)
		if err != nil {
			return "unknown", "", err
		}
		if busy {
			return "scheduled", "A queued wake is waiting for the target.", nil
		}
		return "overdue", "The scheduler is reporting. A due check has not completed.", nil
	}
	return "scheduled", "The scheduler is reporting.", nil
}

func triggerOverview(q *Request, request *contract.TriggerOverviewRequest) (contract.TriggerOverviewReply, error) {
	out := contract.TriggerOverviewReply{Rows: []contract.TriggerOverviewRow{}}
	rows, err := q.db().TriggerOverview(q.ctx())
	if err == nil {
		err = watchSessionsRead(q, rows)
	}
	if err != nil {
		return out, err
	}
	now := time.Now()
	usage, err := triggerUsage(q, deref(request.Period), now, rows)
	if err != nil {
		return out, err
	}
	coverage := q.app.observedTriggers(now)
	var setters []*string
	for _, r := range rows {
		t := r.Trigger
		state, evidence, err := observedTrigger(q, r, now, coverage)
		if err != nil {
			return out, err
		}
		row := contract.TriggerOverviewRow{
			Id: t.ID, Name: t.Name, Target: r.TargetName, When: contract.TriggerWhen(t.WhenKind),
			State: state, Evidence: evidence, EveryMs: t.EveryMs, DailyTime: optStr(t.DailyTime), DailyZone: optStr(t.DailyZone),
			LastFireAt: formatTimeOpt(t.LastFireAt), Revision: int64(t.Revision), Enabled: t.Enabled,
			SetBy: optStr(t.EnabledBy), Usage: usage[t.ID],
		}
		if row.CanEnable, err = triggerCanEnable(q, t); err != nil {
			return out, err
		}
		switch state {
		case "overdue":
			if due := triggerOverdueSlot(t, now); !due.IsZero() {
				row.NextAt = formatTimeOpt(&due)
			}
			if r.OverdueSeq > 0 {
				row.ProblemCode, row.Owner = ptr(problemCode(r.OverdueSeq)), optStr(r.OverdueOwner)
			}
		case "runaway":
			if r.RunawaySeq > 0 {
				row.ProblemCode, row.Owner = ptr(problemCode(r.RunawaySeq)), optStr(r.RunawayOwner)
			}
		case "scheduled":
			row.NextAt = formatTimeOpt(triggerNext(t, now))
		}
		out.Rows, setters = append(out.Rows, row), append(setters, row.SetBy)
	}
	if err := signText(q, setters...); err != nil {
		return out, err
	}
	out.WaitingBots, err = pausedBotRequests(q, nil, false)
	return out, err
}

// triggerCanEnable: the caller may switch, change or delete this trigger; a refusal or a gone target is false, not an error.
func triggerCanEnable(q *Request, t db.Trigger) (bool, error) {
	if !mayWriteProject(q.person) {
		return false, nil
	}
	target, err := triggerTargetOfRow(q, t)
	if err == nil {
		err = target.manages(q)
	}
	if err == nil {
		err = target.shownWritable(q)
	}
	var denied *HTTPError
	if err != nil && !errors.Is(err, errNotFound) && (!errors.As(err, &denied) || denied.Code >= 500) {
		return false, err
	}
	return err == nil, nil
}

func triggerUsage(q *Request, period string, now time.Time, triggers []db.TriggerOverviewRow) (map[string]*contract.TriggerUsage, error) {
	day := now.UTC().Truncate(24 * time.Hour)
	from, to := day, day.AddDate(0, 0, 1)
	switch period {
	case "":
	case "7d":
		from = day.AddDate(0, 0, -6)
	default:
		var err error
		from, err = time.Parse(time.DateOnly, period)
		if err != nil {
			return nil, fail(400, "Expected a UTC date or 7d")
		}
		to = from.AddDate(0, 0, 1)
	}
	usage := make(map[string]*contract.TriggerUsage, len(triggers))
	for _, row := range triggers {
		usage[row.Trigger.ID] = newTriggerUsage()
	}
	rows, err := triggerUsageRows(q, from, to, triggers)
	for _, bucket := range rows {
		if u := usage[bucket.Dimensions["trigger"]]; u != nil {
			addTriggerUsage(u, bucket)
		}
	}
	return usage, err
}

func newTriggerUsage() *contract.TriggerUsage {
	return &contract.TriggerUsage{ModelMs: ptr(0.0), SubscriptionUsd: ptr(0.0)}
}

// triggerUsageRows reads the runs of triggers once, split by verdict and by the further dimensions asked for.
func triggerUsageRows(q *Request, from, to time.Time, triggers []db.TriggerOverviewRow, split ...contract.AnalyticsDimension) ([]contract.AnalyticsBucketRow, error) {
	ids := make([]string, 0, len(triggers))
	for _, row := range triggers {
		ids = append(ids, row.Trigger.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	result, err := readAnalytics(q, &contract.AnalyticsQueryRequest{
		Window:     contract.AnalyticsWindow{From: jsonBytes(from), To: jsonBytes(to)},
		Dimensions: append([]contract.AnalyticsDimension{contract.AnalyticsDimensionTrigger, contract.AnalyticsDimensionQuiet}, split...),
		Filters:    &contract.AnalyticsFilter{Trigger: ids, Kind: []string{"agent_run"}},
		Measures:   []contract.AnalyticsMeasure{contract.AnalyticsMeasureExecutions, contract.AnalyticsMeasureApiMs, contract.AnalyticsMeasureCost},
	}, true)
	return result.Rows, err
}

func addTriggerUsage(u *contract.TriggerUsage, bucket contract.AnalyticsBucketRow) {
	runs := int64(*bucket.Measures["executions"].Value)
	u.Runs += runs
	switch bucket.Dimensions["quiet"] {
	case "true":
		u.NoAction += runs
	case "unknown":
		u.UnknownVerdicts += runs
	}
	model := bucket.Measures["api_ms"]
	if model.Basis == contract.ResourceBasisUnavailable || model.Value == nil {
		u.ModelMs = nil
	} else if u.ModelMs != nil {
		*u.ModelMs += *model.Value
	}
	if len(bucket.Cost) != 1 || bucket.Cost[0].Basis != contract.ResourceBasisSubscription ||
		deref(bucket.Cost[0].Currency) != "USD" || bucket.Cost[0].Value == nil {
		u.SubscriptionUsd = nil
	} else if u.SubscriptionUsd != nil {
		*u.SubscriptionUsd += *bucket.Cost[0].Value
	}
}

// nightlyFailure names the step at which a nightly check stopped; nil after its acceptance. Until the limit it has no
// text: the Problem of an earlier night stays as it is, and no new one opens.
func nightlyFailure(q *Request, t db.Trigger, now time.Time) (*Problem, error) {
	n, err := q.db().NightlyCheck(q.ctx(), db.NightlyCheckParams{BotID: *t.BotID, FiredAt: tstz(*t.LastFireAt)})
	if err != nil || n.Accepted {
		return nil, err
	}
	p := &Problem{Cause: "problem:trigger:nightly:" + t.ID, Rule: "nightly", ProjectID: deref(t.ProjectID), RefreshText: true}
	if now.Sub(*t.LastFireAt) < nightlyLimit {
		return p, nil
	}
	step := "acceptance"
	switch {
	case !n.Started:
		step = "not started"
	case n.TaskID == "":
		step = "task creation by the bot"
	case !n.Published:
		step = "write and publish"
	case !n.Reviewed:
		step = "review"
	default:
		pr, _, err := liveReviewConvergencePR(q, n.TaskID, deref(t.ProjectID))
		if err != nil {
			return nil, err
		}
		if pr.State != "MERGED" {
			step = "merge"
		}
	}
	if n.Waiting && n.Started {
		step = "not started (next: " + step + ")"
	}
	p.Text = strings.TrimSpace(t.Name+" "+n.Code) + ": no accepted task two hours after the start. Step: " + step + "."
	if n.Reason != "" {
		p.Text += " Reason: " + n.Reason
	}
	return p, nil
}

func triggerMonitorProblems(ctx context.Context, a *App, published *time.Time) error {
	var through time.Time
	err := a.store.Write(ctx, nil, []string{"problems:" + triggerMonitorSource}, func(q *Request) error {
		now := time.Now()
		coverage := a.observedTriggers(now)
		through = time.Time{}
		if coverage != nil {
			through = coverage.through
		}
		coverageChanged := through.IsZero() != published.IsZero()
		rows, err := q.db().TriggerOverview(q.ctx())
		if err != nil {
			return err
		}
		current := []Problem{}
		unknown, running := map[string]bool{}, map[string]bool{}
		for _, row := range rows {
			t := row.Trigger
			if t.Enabled && t.WhenKind != "manual" && t.EffectiveSince.After(*published) && !t.EffectiveSince.After(through) {
				coverageChanged = true
			}
			if t.PresetID == nightlyPreset && t.Enabled && !row.BotPaused && t.BotID != nil && t.LastFireAt != nil {
				failed, err := nightlyFailure(q, t, now)
				if err != nil {
					return err
				}
				if failed != nil && failed.Text != "" {
					failed.Data = map[string]int32{"scheduleRevision": t.Revision}
					failed.RefreshData = true
					current = append(current, *failed)
				} else if failed != nil {
					running[failed.Cause] = true
				}
			}
			state, evidence, err := observedTrigger(q, row, now, coverage)
			if err != nil {
				return err
			}
			if failed := deref(t.LastError); t.Op != "" && t.Enabled && failed != "" && !strings.HasPrefix(failed, triggerWaits) {
				current = append(current, Problem{Cause: "problem:trigger:failed:" + t.ID, Rule: "failed", ProjectID: deref(t.ProjectID),
					Text: t.Name + ". The last call of " + t.Op + " failed: " + failed, RefreshText: true,
					Data: map[string]int32{"scheduleRevision": t.Revision}})
			}
			switch state {
			case "unknown":
				unknown[t.ID] = true
			case "overdue", "runaway":
				name := t.Name
				if t.ProjectID == nil {
					name = "Conversation trigger"
				}
				current = append(current, Problem{
					Cause: "problem:trigger:" + string(state) + ":" + t.ID, Rule: string(state),
					ProjectID: deref(t.ProjectID), Text: name + ". " + evidence, RefreshText: true,
					Data: map[string]int32{"scheduleRevision": t.Revision},
				})
			}
		}
		if coverageChanged {
			if err := q.db().TriggerMonitorWake(q.ctx()); err != nil {
				return err
			}
		}
		return problemsSyncExcept(q, triggerMonitorSource, current, func(cause string) (*Problem, bool) {
			if running[cause] {
				return nil, true
			}
			_, rest, _ := strings.Cut(cause, "problem:trigger:")
			rule, triggerID, _ := strings.Cut(rest, ":")
			if unknown[triggerID] && rule != "nightly" {
				return &Problem{Cause: cause, Rule: rule, Text: "Fleet has no current scheduler observation for this trigger."}, true
			}
			return nil, false
		})
	})
	if err == nil {
		*published = through
	}
	return err
}
