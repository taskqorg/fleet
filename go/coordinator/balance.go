package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("balance_summary", balanceSummary)
	op("balance_view", balanceView)
	op("balance_roles", balanceRoles)
}

func balanceSummary(q *Request, _ *contract.BalanceSummaryRequest) (contract.BalanceSummaryReply, error) {
	// Each waiting run asks for the pause of its subscription; most wait on the same few.
	return memoReads(q, balanceSummaryRead)
}

func balanceSummaryRead(q *Request) (contract.BalanceSummaryReply, error) {
	var out contract.BalanceSummaryReply
	hosts, err := hostsLive(q)
	if err != nil {
		return out, err
	}
	executing := map[string]bool{}
	var outHosts []string
	for _, host := range hosts {
		if q.hubProject != "" && host.ProjectID != nil && *host.ProjectID != q.hubProject {
			continue
		}
		if host.executes() {
			executing[host.ID] = true
			if balanceIntake(host.Intake) == "out" {
				out.HostsOut++
				outHosts = append(outHosts, host.ID+" out")
			}
		}
	}
	project := optStr(q.hubProject)
	work, err := q.db().BalanceSummaryWork(q.ctx(), project)
	if err != nil {
		return out, err
	}
	nowAt := nowMs()
	groups := [2]*balanceGroupCount{newBalanceGroup("task"), newBalanceGroup("qualification")}
	var quota *dispatchQuotaWait
	var needs []balanceNeed
	for _, row := range work {
		g := groups[0]
		if row.Qualification {
			g = groups[1]
		}
		if row.State == "running" || row.HostID != nil {
			g.running++
			continue
		}
		run, err := executionGetAs[dispatchExecution](q, row.ID)
		if err != nil {
			return out, err
		}
		if !claimable(&run) {
			continue
		}
		g.queued++
		if !row.Qualification {
			need := balanceNeed{project: deref(run.projectID())}
			if run.Dispatch != nil {
				need.harness = run.Dispatch.Harness
			}
			needs = append(needs, need)
		}
		g.waits[balanceWaitReason(q, &run, nowAt)]++
		if wait := run.QuotaWait; !row.Qualification && wait != nil && wait.Detail == deref(run.WaitDetail) && balanceRunPause(q, &run) == "" &&
			(quota == nil || wait.ResetAt < quota.ResetAt) {
			quota = wait
		}
	}
	out.Running, out.Queued = groups[0].running, groups[0].queued
	for _, g := range groups {
		out.Groups = append(out.Groups, g.view())
	}
	byKind := map[string]int64{"agent": groups[0].running}
	if groups[0].running == 0 {
		delete(byKind, "agent")
	}
	running := make([]contract.BalanceLineRun, 0, len(byKind))
	for kind, count := range byKind {
		running = append(running, contract.BalanceLineRun{Kind: kind, Count: count})
	}
	slices.SortFunc(running, func(a, b contract.BalanceLineRun) int {
		if a.Count != b.Count {
			return int(b.Count - a.Count)
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	if outHosts == nil {
		outHosts = []string{}
	}
	now := "Next new task goes to available host."
	if out.Queued > 0 && len(executing) > 0 && int(out.HostsOut) == len(executing) {
		now = "New work waits because every eligible host is out."
	} else if quota != nil {
		now = quota.message(nowAt)
	}
	out.Line = contract.BalanceLine{
		Now:        now,
		Running:    running,
		Out:        outHosts,
		NeedsOwner: balanceMissingReadings(q, needs),
	}
	return out, nil
}

// balanceNeed: the agent kind and project of one queued run, what an account must serve to take it.
type balanceNeed struct{ harness, project string }

// balanceMissingReadings names each subscription whose quota data is missing and what it needs, so the Live line says
// which account lacks data instead of "Balance unknown": no reading, only stale ones (older than 6 minutes), or only
// readings from before their reset. It speaks only for accounts that could take the queued work (balanceAccountCanTake):
// an idle or paused account's readings age by design (a reading arrives with a run), so naming them would be a
// standing false alarm.
func balanceMissingReadings(q *Request, needs []balanceNeed) []string {
	out := []string{}
	if len(needs) == 0 {
		return out
	}
	k, err := loadDispatchContext(q, q.ctx())
	if err != nil {
		slog.Warn("balance: account data for missing quota readings", "err", err)
		return append(out, "Account data could not be read: reload to retry")
	}
	return balanceReadingGaps(k, q.hubProject, needs, nowMs())
}

func balanceReadingGaps(k *dispatchContext, hubProject string, needs []balanceNeed, now int64) []string {
	out := []string{}
	_, ordered := balanceAccountGroups(k.accounts, k.quotaAliases, hubProject)
	// A kind whose accounts never reported a quota reading has nothing to refresh: naming it would never clear.
	reports := map[string]bool{}
	for _, group := range ordered {
		if len(balanceAccountReadings(k, group[0])) > 0 {
			reports[deref(group[0].Harness)] = true
		}
	}
	for _, group := range ordered {
		account := group[0]
		if !reports[deref(account.Harness)] || !balanceAccountCanTake(account, needs) {
			continue
		}
		if why := balanceReadingGap(balanceAccountReadings(k, account), now); why != "" {
			name := deref(account.Name)
			if name == "" {
				name = account.ID
			}
			out = append(out, name+": "+why)
		}
	}
	return out
}

// balanceAccountCanTake: the account takes new work (not paused) of a queued run's kind and project.
func balanceAccountCanTake(a dispatchAccountRec, needs []balanceNeed) bool {
	if deref(a.Intake) == "paused" {
		return false
	}
	for _, n := range needs {
		if n.harness != "" && deref(a.Harness) != n.harness {
			continue
		}
		if n.project == "" || a.ProjectID == nil || *a.ProjectID == n.project || inList(a.takeProjects, n.project) {
			return true
		}
	}
	return false
}

// balanceReadingGap: why an account's quota readings cannot place work, with what is needed; empty when one is usable.
func balanceReadingGap(readings []Reading, now int64) string {
	if len(readings) == 0 {
		return "no quota reading yet; a run on it or a refresh on System › Balancing brings one"
	}
	newest, reset := int64(0), false
	for _, r := range readings {
		past := r.ResetsAt != nil && int64(*r.ResetsAt) <= now
		if !limitReadingStale(r.At, now) && !past {
			return ""
		}
		reset = reset || past
		newest = max(newest, r.At)
	}
	if reset {
		return "quota reading is from before its reset; refresh it on System › Balancing"
	}
	return "quota reading " + strconv.FormatInt(max(0, (now-newest)/60000), 10) + " min old; refresh it on System › Balancing"
}

type balanceGroupCount struct {
	kind            string
	running, queued int64
	waits           map[string]int64
}

func newBalanceGroup(kind string) *balanceGroupCount {
	return &balanceGroupCount{kind: kind, waits: map[string]int64{}}
}

func (g *balanceGroupCount) view() contract.BalanceGroup {
	out := contract.BalanceGroup{Kind: g.kind, Running: g.running, Queued: g.queued, Waits: []contract.BalanceWait{}}
	for _, reason := range slices.Sorted(maps.Keys(g.waits)) {
		out.Waits = append(out.Waits, contract.BalanceWait{Reason: reason, Count: g.waits[reason]})
	}
	return out
}

// balancePausedWithout: "Subscription X is Paused until T" without the name. The category and resume time stay.
func balancePausedWithout(detail string) string {
	if _, until, ok := strings.Cut(detail, " is Paused until "); ok {
		return "Subscription paused until " + until
	}
	return "Subscription paused"
}

// balanceRunPause: the live pause of the subscription a run waits on, with its resume time; "" when none. The run's
// pinned subscription is read now, so a quota observation on another route never hides it. Without a pin, the recorded
// pause counts only while it still is the run's wait detail, and gains the resume time of its subscription.
func balanceRunPause(q *Request, run *dispatchExecution) string {
	if run.Dispatch != nil {
		if p := pausedSubscription(q, deref(run.Dispatch.Account)); p != "" {
			return p
		}
	}
	w := run.PlacementWait
	if w == nil || w.Code != RefusalSubscriptionPaused || w.Detail != deref(run.WaitDetail) {
		return ""
	}
	if name, ok := strings.CutPrefix(w.Detail, "Subscription "); ok {
		if name, ok := strings.CutSuffix(name, " is Paused"); ok {
			if p := pausedSubscription(q, name); p != "" {
				return p
			}
		}
	}
	return w.Detail
}

// balanceWaitReason: the run's own recorded cause. A pause names its resume time and is never hidden by a quota observation.
func balanceWaitReason(q *Request, run *dispatchExecution, now int64) string {
	detail := deref(run.WaitDetail)
	if paused := balanceRunPause(q, run); paused != "" {
		if scopeOf(q.person) != nil {
			return balancePausedWithout(paused)
		}
		return paused
	}
	if scopeOf(q.person) != nil {
		// Details can name subscriptions, hosts and paths outside a scoped reader's visibility.
		if wait := run.QuotaWait; wait != nil && wait.Detail == detail {
			return wait.message(now)
		}
		if run.PlacementWait != nil && run.PlacementWait.Code != RefusalSubscriptionPaused {
			if label := placementStallLabel(run.PlacementWait.Code, run.PlacementWait.Detail); label != "" {
				return label
			}
		}
		return firstString(deref(run.WaitReason), "Waiting for placement")
	}
	if wait := run.QuotaWait; wait != nil && wait.Detail == detail {
		return wait.message(now)
	}
	return firstString(detail, "Waiting for placement")
}

func balanceProjects(q *Request, project *string) ([]string, error) {
	if project != nil && *project == "" {
		return nil, fail(400, "project: expected a project id")
	}
	projects, err := projectIDs(q)
	if err != nil {
		return nil, err
	}
	if project != nil && !slices.Contains(projects, *project) {
		return nil, fail(404, "Unknown project")
	}
	return projects, nil
}

func balanceView(q *Request, r *contract.BalanceViewRequest) (contract.BalanceViewReply, error) {
	var out contract.BalanceViewReply
	projects, err := balanceProjects(q, r.Project)
	if err != nil {
		return out, err
	}
	project := deref(r.Project)

	window := contract.BalanceWindow24h
	if r.Window != nil {
		window = *r.Window
	}
	k, err := loadDispatchContext(q, context.Background())
	if err != nil {
		return out, err
	}
	o := balanceWindowOptions(window, nowMs()) // after the loads: a poll that lands in between is not a reading from the future
	var hist map[string]map[string][]limitObs
	if o.windowHours > 0 {
		hist, err = limitHistory(withTx(q), q.app, o.now-int64(o.windowHours*hourMs), quotaLinks{aliases: k.quotaAliases, members: k.quotaMembers})
		if err != nil {
			return out, err
		}
	}
	out = contract.BalanceViewReply{
		ServerNow: o.now, Window: window, Hosts: []contract.BalanceHost{}, Subscriptions: []contract.BalanceSubscription{},
		Projects: []contract.BalanceProject{}, Suggestions: []contract.BalanceSuggestion{},
	}
	hostIDs, subscriptionIDs := []string{}, []string{}
	var targets []string
	for _, id := range k.hostIDs {
		host := k.hosts[id]
		if !inBalanceProject(host.ProjectID, project) {
			continue
		}
		hostIDs = append(hostIDs, id)
		targets = append(targets, "host:"+id)
	}
	for _, account := range k.accounts {
		if !inBalanceProject(account.ProjectID, project) {
			continue
		}
		subscriptionIDs = append(subscriptionIDs, account.ID)
		targets = append(targets, "account:"+account.ID)
	}
	for _, id := range projects {
		if project == "" || id == project {
			targets = append(targets, "project:"+id)
		}
	}
	changes, err := q.db().BalanceSettingChanges(q.ctx(), targets)
	if err != nil {
		return out, err
	}
	audit := map[string]map[string]db.BalanceSettingChangesRow{}
	for _, change := range changes {
		if audit[change.Target] == nil {
			audit[change.Target] = map[string]db.BalanceSettingChangesRow{}
		}
		audit[change.Target][change.Field] = change
	}
	queued, err := balanceQueued(q, r.Project, k)
	if err != nil {
		return out, err
	}
	groups, orderedGroups := balanceAccountGroups(k.accounts, k.quotaAliases, project)
	attribution, err := readBalanceWork(q, r.Project, hostIDs, groups)
	if err != nil {
		return out, err
	}
	budgets, err := budgetsList(q, &contract.BudgetsListRequest{})
	if err != nil {
		return out, err
	}
	out.Budgets = budgets.Budgets
	if project != "" {
		out.Budgets = slices.DeleteFunc(out.Budgets, func(b contract.Budget) bool { return b.Scope == "project" && b.ScopeId != project })
	}
	out.Queue = queued.rows
	out.CanEditProject = ptr(mayEditProject(q))
	out.AllocationComplete = ptr(project == "" && scopeOf(q.person) == nil)
	out.Spend, err = attribution.spend(q, r.Project, groups, o)
	if err != nil {
		return out, err
	}
	for _, id := range hostIDs {
		host := k.hosts[id]
		var slots *int64
		if effective := hostConcurrencyLimit(host, k.loads[id], o.now); effective > 0 {
			slots = &effective
		}
		work := attribution.hosts[id]
		if work == nil {
			work = []contract.BalanceWork{}
		}
		running := int64(0)
		for _, group := range work {
			running += int64(len(group.Running))
		}
		out.Hosts = append(out.Hosts, contract.BalanceHost{
			Id: id, CanEdit: ptr(fullAccess(q.person) || q.person.Email == deref(host.Holder)), Intake: balanceIntake(host.Intake), Cap: host.MaxConcurrent, Slots: slots, Running: running, Work: work, Load: balanceHostLoad(k.loads[id], o.now),
			IntakeChange:   balanceChange(audit["host:"+id]["intake"], host.Intake),
			CapChange:      balanceChange(audit["host:"+id]["maxConcurrent"], host.MaxConcurrent),
			QueuedAffected: queued.hosts[id],
		})
	}
	for _, group := range orderedGroups {
		account := group[0]
		id := account.ID
		sub := balanceSubscription(q, account, project, projects, hostIDs)
		sub.CanEdit = ptr(fullAccess(q.person) || q.person.Email == deref(account.Holder))
		if balanceTakeVisible(account.takeProjects, projects) {
			sub.TakeChange = ptr(balanceChange(audit["account:"+id]["take"], account.Take))
			if isTrue(sub.CanEdit) {
				sub.EditableTakeProjects = account.takeProjects
			}
		}
		sub.IntakeChange = balanceChange(audit["account:"+id]["intake"], account.Intake)
		preference := balancePreferenceView(k.accountPreferences[quotaAccountID(id, k.quotaAliases)], o.now)
		sub.Preference, sub.PreferenceChange = preference.Value, preference.Change
		sub.Usage, sub.ProjectUsage = attribution.usage[id], attribution.projectUsage[id]
		if sub.ProjectUsage == nil {
			sub.ProjectUsage = []contract.BalanceUsage{}
		}
		if sub.Usage == nil {
			sub.Usage = []contract.BalanceUsage{}
		}
		for i, member := range group {
			sub.AccountIds = append(sub.AccountIds, member.ID)
			if i == 0 {
				continue
			}
			login := balanceSubscription(q, member, project, projects, hostIDs)
			if sub.Intake == "out" {
				for j := range login.Logins {
					login.Logins[j].Intake = "out"
				}
			}
			sub.Logins = append(sub.Logins, login.Logins...)
			sub.CallerMayUse = sub.CallerMayUse || login.CallerMayUse
			for _, p := range login.TakeProjects {
				if !slices.Contains(sub.TakeProjects, p) {
					sub.TakeProjects = append(sub.TakeProjects, p)
				}
			}
		}
		sub.QueuedAffected = int64(len(queued.groupRuns(group, "", false)))
		quotaID := quotaAccountID(id, k.quotaAliases)
		if len(group) > 1 {
			sub.QuotaAccountId = &id
		}
		for _, reading := range balanceAccountReadings(k, account) {
			if !slices.Contains(hostIDs, deref(reading.HostID)) {
				reading.HostID = nil
			}
			period := balancePeriod(reading, hist[quotaID][reading.Period], o)
			sub.Periods = append(sub.Periods, period)
			if period.ExpectedUnused == nil || *period.ExpectedUnused <= 0 {
				continue
			}
			if runs := queued.groupRuns(group, reading.Period, true); len(runs) > 0 {
				out.Suggestions = append(out.Suggestions, contract.BalanceSuggestion{
					SubscriptionId: id, Period: reading.Period, ExpectedUnused: *period.ExpectedUnused,
					Until: int64(*reading.ResetsAt), QueuedAffected: int64(len(runs)), ExecutionIds: runs,
				})
			}
		}
		if len(sub.Periods) > 0 {
			sub.QuotaState = "observed"
		}
		out.Subscriptions = append(out.Subscriptions, sub)
	}
	heads, err := headTexts(q, "project")
	if err != nil {
		return out, err
	}
	costs := map[string][]contract.CostFigure{}
	for _, row := range out.Spend.ByProject {
		costs[row.Key] = row.Cost
	}
	for _, head := range heads {
		id := head.id
		if !slices.Contains(projects, id) || project != "" && id != project {
			continue
		}
		p := attribution.projects[id]
		if p == nil {
			p = &contract.BalanceProject{Id: id}
		}
		settings := projectHeadSettings(id, head.text)
		p.Only = balanceOnly(settings)
		p.Change = balanceChange(audit["project:"+id]["only"], recOf(settings["placement"])["only"])
		p.QueuedAffected = ptr(queued.projects[id])
		p.HostIds, p.SubscriptionIds = nonNilStrings(p.HostIds), nonNilStrings(p.SubscriptionIds)
		p.Spend = costs[id]
		if p.Spend == nil {
			p.Spend = []contract.CostFigure{}
		}
		out.Projects = append(out.Projects, *p)
	}
	settings, err := k.directorSettings(q, directorOf(q))
	if err != nil {
		return out, err
	}
	installation, err := k.directorSettings(q, installationBalanceKey)
	if err != nil {
		return out, err
	}
	out.ModelPreferences = make(map[string]contract.BalancePreferenceView, len(installation.ModelPreferences)+len(settings.ModelPreferences))
	for model, preference := range installation.ModelPreferences {
		out.ModelPreferences[model] = scopedBalancePreferenceView(preference, settings.ModelPreferences[model], o.now)
	}
	for model := range settings.ModelPreferences {
		out.ModelPreferences[model] = scopedBalancePreferenceView(installation.ModelPreferences[model], settings.ModelPreferences[model], o.now)
	}
	out.ModelClasses, out.ModelClassesReason, err = balanceModelClasses(q, installation, settings, queued.classes, o.now)
	if err != nil {
		return out, err
	}
	out.PlacementOrder = balancePlacementOrder(settings.Order)
	out.RecentPicks, err = balanceRecentPicks(q, r.Project, hostIDs, subscriptionIDs)
	if err != nil {
		return out, err
	}
	coding, _, err := readModelClass(q, codingClass, 0)
	if err != nil {
		var he *HTTPError
		if !asHTTP(err, &he) || (he.Code != 400 && he.Code != 404) {
			return out, err
		}
		coding = contract.ModelClassDefinition{}
	}
	stageOne := balanceStageOne(&out, k, coding, installation, settings, o.now)
	if installation.Weights != nil && validBalanceWeights(*installation.Weights) {
		stageOne.Weights = installation.Weights
		if err := balanceSharesProvenance(q, &stageOne, installation.Weights); err != nil {
			return out, err
		}
		var ready, blocked []string
		for i, kind := range balanceWeightKinds {
			if (*installation.Weights)[i] == 0 {
				continue
			}
			for _, entry := range stageOne.Agents {
				if entry.Id != kind {
					continue
				}
				switch {
				case entry.Availability == "Yes":
					ready = append(ready, entry.Name)
				case strings.HasPrefix(entry.Availability, "No · "):
					blocked = append(blocked, entry.Name+" cannot start. "+strings.TrimPrefix(entry.Availability, "No · "))
				}
			}
		}
		stageOne.Next = "No configured kind is confirmed ready."
		if len(ready) > 0 {
			stageOne.Next = strings.Join(ready, ", ") + " can start now."
		}
		stageOne.PreferredBlocked = strings.Join(blocked, " ")
	}
	stageOne.Starts, err = balanceNewStarts(q, r.Project)
	if err != nil {
		return out, err
	}
	stageOne.InstallationEditable = ptr(q.person != nil && fullAccess(q.person))
	out.StageOne = &stageOne
	return out, nil
}

func inBalanceProject(rowProject *string, project string) bool {
	return project == "" || rowProject == nil || *rowProject == project
}

func balanceIntake(raw *string) string {
	switch deref(raw) {
	case "paused":
		return "out"
	case "spare":
		return "spare"
	default:
		return "in"
	}
}

func balanceChange(a db.BalanceSettingChangesRow, current any) contract.BalanceChange {
	if a.Target == "" || !sameJSON(a.Value, jsonBytes(current)) {
		return contract.BalanceChange{}
	}
	expiry, _ := jsonAs[balanceExpiry](a.Payload)
	return contract.BalanceChange{SetBy: strPtr(a.SetBy), SetAt: ptr(a.At.UnixMilli()), Reason: strPtr(a.Reason), Until: expiry.Until}
}

func balanceTakeVisible(assigned, visible []string) bool {
	return !slices.ContainsFunc(assigned, func(id string) bool { return !slices.Contains(visible, id) })
}

func balanceSubscription(q *Request, account dispatchAccountRec, project string, projects, hostIDs []string) contract.BalanceSubscription {
	director := directorOf(q)
	sub := contract.BalanceSubscription{
		Id: account.ID, Name: account.Name, Harness: account.Harness, Intake: balanceIntake(account.Intake), SwitchPct: account.SwitchPct,
		Preference: "default", Holder: account.Holder, TakeProjects: []string{}, Logins: []contract.BalanceLogin{},
		Periods: []contract.BalancePeriod{}, QuotaState: "unknown",
		CallerMayUse: deref(account.Holder) == director || mayTakeAccount(q, director, project, account.takeProjects),
	}
	for _, id := range account.takeProjects {
		if slices.Contains(projects, id) {
			sub.TakeProjects = append(sub.TakeProjects, id)
		}
	}
	if project == "" && len(sub.TakeProjects) > 0 {
		sub.CallerMayUse = true
	}
	for _, binding := range account.parsedBindings {
		host := deref(binding.HostID)
		if !slices.Contains(hostIDs, host) {
			continue
		}
		state := deref(binding.Readiness)
		if state != "ready" && state != "unavailable" {
			state = "unknown"
		}
		check, _ := jsonAs[accountLastCheck](binding.LastCheck)
		if state == "unavailable" && check.Reason == "login-absent" {
			state = "not_logged_in"
		}
		observedAt, _ := jsonAs[*int64](binding.ObservedAt)
		sub.Logins = append(sub.Logins, contract.BalanceLogin{
			HostId: host, AccountId: account.ID, Binding: binding.Binding, Intake: sub.Intake,
			State: state, ObservedAt: observedAt, Reason: strPtr(check.Reason),
		})
	}
	return sub
}

func balancePeriod(r Reading, hist []limitObs, o limitOptions) contract.BalancePeriod {
	p := contract.BalancePeriod{Reading: contract.SubscriptionReading{
		Period: r.Period, Pct: r.Pct, Status: r.Status, ResetsAt: r.ResetsAt, At: r.At, HostId: r.HostID, State: r.State,
	}}
	if r.ResetsAt != nil && *r.ResetsAt >= float64(math.MaxInt64) {
		p.Reading.State = "unknown"
		p.UnknownReason = ptr("The reported reset time is out of range")
		return p
	}
	if limitReadingStale(r.At, o.now) {
		p.Reading.State = "stale"
		p.UnknownReason = ptr(r.ageLabel(o.now))
		return p
	}
	if r.ResetsAt != nil && *r.ResetsAt <= float64(o.now) {
		p.Reading.State = "unknown"
		p.UnknownReason = ptr("The reported window has reset")
		return p
	}
	if r.Pct == nil {
		if r.Status == nil {
			p.Reading.State = "unknown"
		}
		p.UnknownReason = ptr("The reading has no utilization percentage")
		return p
	}
	p.Left = ptr(100 - *r.Pct)
	p.Burn = limitBurn(hist, o)
	switch {
	case r.ResetsAt == nil:
		p.UnknownReason = ptr("The reading has no reset time")
	case o.windowHours == 0:
		p.UnknownReason = ptr("The current snapshot has no elapsed burn window")
	case p.Burn == nil:
		p.UnknownReason = ptr("The burn window has fewer than two utilization readings")
	default:
		p.ExpectedUnused = ptr(*p.Left - projectedLimitUse(*p.Burn, o.now, int64(*r.ResetsAt)))
	}
	return p
}

type balanceQueue struct {
	rows     []contract.BalanceQueuedRun
	hosts    map[string]int64
	classes  map[string]int64
	projects map[string]int64
	affected map[string][]string
	eligible map[string][]balanceEligibleRun // account, then queued execution
}

type balanceEligibleRun struct {
	id     string
	models []string
}

func (b balanceQueue) eligibleRuns(account, period string) []string {
	reading := Reading{Period: period}
	scoped := strings.HasPrefix(period, "weekly-") || strings.HasPrefix(period, "5h-")
	var ids []string
	for _, run := range b.eligible[account] {
		if !scoped || slices.ContainsFunc(run.models, func(candidate string) bool {
			return (candidate != "" || reading.antigravityGrouped()) && reading.appliesToModel(candidate)
		}) {
			ids = append(ids, run.id)
		}
	}
	return ids
}

func balanceQueued(q *Request, project *string, visible *dispatchContext) (balanceQueue, error) {
	counts := balanceQueue{
		rows:  []contract.BalanceQueuedRun{},
		hosts: map[string]int64{}, classes: map[string]int64{}, projects: map[string]int64{},
		eligible: map[string][]balanceEligibleRun{}, affected: map[string][]string{},
	}
	ids, err := q.db().BalanceQueuedIDs(q.ctx(), project)
	if err != nil || len(ids) == 0 {
		return counts, err
	}
	// Queue IDs come from the caller's scope. Evaluate the same capacity and requirements dispatch sees.
	// Return the visible queued execution IDs and count them only for visible hosts and accounts.
	scoped := scopeOf(q.person) != nil
	evaluate := func() (balanceQueue, error) {
		k := visible
		if scoped {
			k, err = loadDispatchContext(q, context.Background())
			if err != nil {
				return counts, err
			}
		}
		for _, id := range ids {
			run, err := executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return counts, err
			}
			if !claimable(&run) {
				continue
			}
			reason := run.WaitReason
			// Wait details can name resources outside a scoped reader's visibility.
			if !scoped && run.WaitDetail != nil {
				reason = run.WaitDetail
			}
			counts.rows = append(counts.rows, contract.BalanceQueuedRun{
				Id: run.ID, ProjectId: run.projectID(), At: run.CreatedAt, Reason: reason,
			})
			ready, err := balanceQueueAuthority(q, &run)
			if err != nil {
				return counts, err
			}
			if !ready {
				continue
			}
			if err := loadDispatchHomes(q, &run); err != nil {
				return counts, err
			}
			candidates, err := q.app.executionCandidates(q, &run, k)
			if err != nil {
				return counts, err
			}
			counts.add(candidates, run.ID)
			counts.projects[deref(run.projectID())]++
			profile, _ := profileOf(run.AgentConfig)
			if profile.ModelClass != "" {
				counts.classes[profile.ModelClass]++
			}
		}
		return counts, nil
	}
	if !scoped {
		return evaluate()
	}
	return unscoped(q, evaluate)
}

func balanceQueueAuthority(q *Request, e *dispatchExecution) (bool, error) {
	if allowed, _, err := taskAutomaticStartPreview(q, e.ID); err != nil || !allowed {
		return allowed, err
	}
	if e.BotContext != nil {
		if err := verifyQueuedBotAuthority(q, e.BotContext.BotID, deref(e.projectID()), deref(e.DirectedBy)); err != nil {
			var he *HTTPError
			if asHTTP(err, &he) && he.Code == 403 {
				return false, nil
			}
			return false, err
		}
	}
	if e.Dispatch.Reviewer != "" && e.ParentExecutionID != nil {
		ready, err := reviewParentReady(q, *e.ParentExecutionID)
		if !ready || err != nil {
			return ready, err
		}
	}
	if e.PipelineRunID != nil {
		id, err := q.db().PipelinePrimaryTaskForRun(q.ctx(), *e.PipelineRunID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if id != nil {
			task, err := taskLoad(q, *id)
			if errors.Is(err, errNotFound) {
				return false, nil
			}
			return !taskStopped(task), err
		}
	}
	return true, nil
}

func (b balanceQueue) add(cs []*candidate, executionID string) {
	hosts, accounts := map[string]bool{}, map[string]bool{}
	eligible := map[string][]string{}
	for _, c := range cs {
		hostCause := "host:" + c.Host
		if c.Host != "" && (c.Skipped == "" || c.Cause == hostCause+":paused" || c.Cause == hostCause+":concurrency") {
			hosts[c.Host] = true
		}
		if c.Subscription == nil {
			continue
		}
		id := c.Subscription.ID
		if c.Cause == "subscription:"+id+":paused" {
			accounts[id] = true
		}
		if c.Skipped == "" && c.binding != nil && c.binding.AccountID == id {
			accounts[id] = true
			if !slices.Contains(eligible[id], c.Model) {
				eligible[id] = append(eligible[id], c.Model)
			}
		}
	}
	for id := range hosts {
		b.hosts[id]++
	}
	for id := range accounts {
		b.affected[id] = append(b.affected[id], executionID)
	}
	for id, models := range eligible {
		b.eligible[id] = append(b.eligible[id], balanceEligibleRun{id: executionID, models: models})
	}
}

func balanceModelClasses(q *Request, installation, director contract.PersonSettings, queued map[string]int64, now int64) ([]contract.BalanceModelClass, *string, error) {
	if !fullAccess(q.person) && !hasRole(q.person, "architect") {
		return nil, ptr("Architect access is required to read model class definitions"), nil
	}
	rows, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: string(contract.DefinitionKindModelClass), live: true, current: true})
	if err != nil {
		return nil, nil, err
	}
	settings := effectiveBalanceSettings(installation, director, now)
	out := make([]contract.BalanceModelClass, 0, len(rows))
	for _, row := range rows {
		item := contract.BalanceModelClass{
			Id: row.ID, QueuedAffected: ptr(queued[row.ID]),
			Change: contract.BalanceChange{
				SetBy: strPtr(firstString(deref(row.Direct), deref(row.ByEmail), deref(row.ByExecution))),
				SetAt: ptr(row.At.UnixMilli()), Reason: strPtr(row.Message),
			},
		}
		class, err := contract.ParseModelClass(row.Content)
		if err != nil {
			item.UnknownReason = ptr("The stored model class has no valid candidate order")
			out = append(out, item)
			continue
		}
		item.Candidates = make([]contract.BalanceModelCandidate, 0, len(class.Candidates))
		for _, c := range orderedModelCandidates(class, settings, now) {
			harness := string(c.Harness)
			item.Candidates = append(item.Candidates, contract.BalanceModelCandidate{
				Harness: harness, Model: c.Model, Effort: c.Effort,
				HarnessPreference: scopedBalancePreferenceView(installation.HarnessPreferences[harness], director.HarnessPreferences[harness], now),
				ModelPreference:   scopedBalancePreferenceView(installation.ModelPreferences[c.Model], director.ModelPreferences[c.Model], now),
			})
		}
		out = append(out, item)
	}
	return out, nil, nil
}

func balancePreferenceView(setting contract.BalancePreferenceSetting, now int64) contract.BalancePreferenceView {
	out := contract.BalancePreferenceView{Value: effectivePreference(setting, now)}
	if setting.SetBy != "" && (setting.Until == nil || *setting.Until > now) {
		out.Change = contract.BalanceChange{
			Until: setting.Until, SetBy: &setting.SetBy, SetAt: &setting.SetAt, Reason: setting.Reason,
		}
	}
	return out
}

func scopedBalancePreferenceView(installation, director contract.BalancePreferenceSetting, now int64) contract.BalancePreferenceView {
	setting, source := effectiveBalancePreference(installation, director, now)
	out := balancePreferenceView(setting, now)
	out.Source = &source
	return out
}

// codingPreferencePreview compares each option with the current coding order.
func codingPreferencePreview(class contract.ModelClassDefinition, settings contract.PersonSettings, harness string, now int64) *contract.BalanceStageOneAgentCodingPreferences {
	settings.HarnessPreferences = maps.Clone(settings.HarnessPreferences)
	if settings.HarnessPreferences == nil {
		settings.HarnessPreferences = map[string]contract.BalancePreferenceSetting{}
	}
	base := orderedModelCandidates(class, settings, now)
	if len(base) == 0 {
		return nil
	}
	preview := func(value contract.BalancePreference) contract.BalanceCodingPreference {
		settings.HarnessPreferences[harness] = contract.BalancePreferenceSetting{Value: value}
		ordered := orderedModelCandidates(class, settings, now)
		return contract.BalanceCodingPreference{
			Harness: string(ordered[0].Harness), Model: ordered[0].Model,
			ChangesOrder: !slices.Equal(base, ordered),
		}
	}
	return &contract.BalanceStageOneAgentCodingPreferences{
		Prefer: preview(contract.BalancePreferencePrefer), Default: preview(contract.BalancePreferenceDefault),
		Avoid: preview(contract.BalancePreferenceAvoid),
	}
}

func balanceStageOne(out *contract.BalanceViewReply, k *dispatchContext, coding contract.ModelClassDefinition, installation, director contract.PersonSettings, now int64) contract.BalanceStageOne {
	computers := make([]contract.BalanceStageOneComputer, 0, len(out.Hosts))
	hostByID := make(map[string]contract.BalanceHost, len(out.Hosts))
	for _, h := range out.Hosts {
		hostByID[h.Id] = h
		computers = append(computers, contract.BalanceStageOneComputer{
			Id: h.Id, Name: h.Id, Running: h.Running, Slots: h.Slots, Value: h.Intake, Until: h.IntakeChange.Until,
		})
	}

	accounts := make([]contract.BalanceStageOneAccount, 0, len(out.Subscriptions))
	runningByHarness := map[string]int64{}
	subHarness := map[string]string{}
	for _, s := range out.Subscriptions {
		harness := deref(s.Harness)
		subHarness[s.Id] = harness
		subRunning := int64(0)
		for _, w := range s.ProjectUsage {
			subRunning += w.Runs
		}
		runningByHarness[harness] += subRunning
		var used, reset *int64
		for _, period := range s.Periods {
			if period.Reading.State != "known" || period.Reading.Pct == nil {
				continue
			}
			used = ptr(int64(*period.Reading.Pct))
			if period.Reading.ResetsAt != nil {
				reset = ptr(int64(*period.Reading.ResetsAt))
			}
			break
		}
		ready, unfinished := []string{}, []string{}
		for _, l := range s.Logins {
			if l.State == "ready" || l.State == "ok" {
				if !slices.Contains(ready, l.HostId) {
					ready = append(ready, l.HostId)
				}
			} else {
				if !slices.Contains(unfinished, l.HostId) {
					unfinished = append(unfinished, l.HostId)
				}
			}
		}
		name := deref(s.Name)
		if name == "" {
			name = s.Id
		}
		accounts = append(accounts, contract.BalanceStageOneAccount{
			Id: s.Id, Name: name, Running: subRunning, Value: s.Intake,
			Used: used, Reset: reset, Ready: ready, Unfinished: unfinished,
			SwitchPct: s.SwitchPct, CanEditQuota: s.CanEdit,
		})
	}

	harnessOrder := []struct{ id, name string }{
		{"codex", "Codex"},
		{"claude", "Claude"},
		{"antigravity", "Antigravity"},
	}
	agents := make([]contract.BalanceStageOneAgent, 0, len(harnessOrder))
	next := "Ordinary coding model order is unavailable."
	order := orderedModelCandidates(coding, effectiveBalanceSettings(installation, director, now), now)
	if len(order) > 0 {
		next = "First model for ordinary coding: " + order[0].Model + "."
	}
	preferredBlocked := ""
	for _, h := range harnessOrder {
		installed := balancePreferenceView(installation.HarnessPreferences[h.id], now)
		effective := scopedBalancePreferenceView(installation.HarnessPreferences[h.id], director.HarnessPreferences[h.id], now)
		avail, reason := stageOneHarnessAvailability(k, h.id, out.Subscriptions, hostByID, order, now)
		if len(order) > 0 && string(order[0].Harness) == h.id && reason != "" {
			preferredBlocked = h.name + " cannot start. " + reason
		}
		agents = append(agents, contract.BalanceStageOneAgent{
			Id: h.id, Name: h.name, Running: runningByHarness[h.id], Value: string(installed.Value), Availability: avail,
			Until: installed.Change.Until, Preference: &effective,
			CodingPreferences: codingPreferencePreview(coding, installation, h.id, now),
		})
	}

	queuedMap := map[string]int64{}
	var queuedReasons []string
	for _, q := range out.Queue {
		reason := deref(q.Reason)
		if reason == "" {
			reason = "Waiting for an available slot"
		}
		if _, ok := queuedMap[reason]; !ok {
			queuedReasons = append(queuedReasons, reason)
		}
		queuedMap[reason]++
	}
	queued := make([]contract.BalanceStageOneQueued, 0, len(queuedReasons))
	for _, r := range queuedReasons {
		queued = append(queued, contract.BalanceStageOneQueued{Count: queuedMap[r], Reason: r})
	}

	nowSplit := stageOneNowSplit(runningByHarness)
	windowSplit := stageOneSpendSplit(&out.Spend, subHarness)
	split := contract.BalanceStageOneSplit{
		Now: nowSplit,
		H24: windowSplit,
		D7:  windowSplit,
	}
	if out.Window == contract.BalanceWindowNow {
		split.H24 = nowSplit
		split.D7 = nowSplit
	}

	return contract.BalanceStageOne{
		Next:             next,
		PreferredBlocked: preferredBlocked,
		Queued:           queued,
		Agents:           agents,
		Accounts:         accounts,
		Computers:        computers,
		Split:            split,
	}
}

func stageOneHarnessAvailability(k *dispatchContext, harness string, subs []contract.BalanceSubscription, hosts map[string]contract.BalanceHost, order []contract.ModelClassCandidate, now int64) (avail, reason string) {
	hasSub := false
	hasIntakeSub := false
	var pausedHost, quotaBlock string
	var pausedUntil *int64
	for _, s := range subs {
		if deref(s.Harness) != harness {
			continue
		}
		hasSub = true
		if s.Intake == "out" {
			continue
		}
		hasIntakeSub = true
		for _, l := range s.Logins {
			if l.State != "ready" && l.State != "ok" {
				continue
			}
			h, ok := hosts[l.HostId]
			if !ok {
				continue
			}
			if h.Intake == "out" {
				pausedHost = h.Id
				pausedUntil = h.IntakeChange.Until
				continue
			}
			if s.SwitchPct != nil {
				if reason := stageOneQuotaBlock(k, s, l, harness, order, now); reason != "" {
					quotaBlock = reason
					continue
				}
			}
			return "Yes", ""
		}
	}
	if !hasSub {
		return "No · No account configured", "No account is configured."
	}
	if !hasIntakeSub {
		return "No · All accounts are paused", "All accounts are paused."
	}
	if quotaBlock != "" {
		return "No · " + quotaBlock, quotaBlock
	}
	if pausedHost != "" {
		if pausedUntil != nil && *pausedUntil > now {
			t := time.UnixMilli(*pausedUntil).UTC().Format("15:04")
			return "No · " + pausedHost + " is paused until " + t, "It is signed in only on " + pausedHost + ", which is paused until " + t + "."
		}
		return "No · " + pausedHost + " is paused", "It is signed in only on " + pausedHost + ", which is paused."
	}
	return "No · No ready login on an active computer", "No ready login on an active computer."
}

func stageOneQuotaBlock(k *dispatchContext, sub contract.BalanceSubscription, login contract.BalanceLogin, harness string, order []contract.ModelClassCandidate, now int64) string {
	index := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool { return a.ID == login.AccountId })
	if index < 0 {
		return "Account login unavailable"
	}
	binding := bindingOn(&k.accounts[index], login.HostId)
	quota := quotaAccountID(login.AccountId, k.quotaAliases)
	readings := placementReadings(k.readings[quota], k.localReadings[login.AccountId], sub.SwitchPct)
	var quotaReason, modelReason string
	for _, model := range order {
		if string(model.Harness) != harness {
			continue
		}
		if refusal := binding.classModelRefusal(harness, model.Model); refusal != "" {
			modelReason = "Login " + refusal
			continue
		}
		applicable := readings
		switch harness {
		case "antigravity":
			applicable = slices.DeleteFunc(slices.Clone(readings), func(r Reading) bool {
				return !r.antigravityGrouped() || !r.appliesToModel(model.Model)
			})
		case "claude":
			name := k.claudeQuotaModel(login.HostId, model.Model, nil)
			applicable = slices.DeleteFunc(slices.Clone(readings), func(r Reading) bool { return !r.appliesToClaudeModel(name) })
		}
		blocked, _, _ := placementLimit(sub.SwitchPct, applicable, now, limitRefreshInterval())
		if blocked == "" {
			return ""
		}
		quotaReason = blocked
	}
	if quotaReason != "" {
		return quotaReason
	}
	if modelReason != "" {
		return modelReason
	}
	return "No ordinary coding model is configured"
}

func stageOneNowSplit(running map[string]int64) []int64 {
	total := running["codex"] + running["claude"] + running["antigravity"]
	if total == 0 {
		return []int64{0, 0, 0, 0}
	}
	c := running["codex"] * 100 / total
	cl := running["claude"] * 100 / total
	a := 100 - c - cl
	return []int64{c, cl, a, 0}
}

func stageOneSpendSplit(spend *contract.BalanceSpend, subHarness map[string]string) []int64 {
	if spend == nil || len(spend.BySubscription) == 0 {
		return []int64{0, 0, 0, 0}
	}
	vals := map[string]float64{}
	var total float64
	for _, row := range spend.BySubscription {
		var sum float64
		for _, f := range row.Cost {
			if f.Value != nil && *f.Value > 0 {
				sum += *f.Value
			}
		}
		vals[subHarness[row.Key]] += sum
		total += sum
	}
	if total <= 0 {
		return []int64{0, 0, 0, 0}
	}
	c := int64(vals["codex"] * 100 / total)
	cl := int64(vals["claude"] * 100 / total)
	a := 100 - c - cl
	if a < 0 {
		a = 0
	}
	return []int64{c, cl, a, 0}
}

func balancePlacementOrder(order contract.DispatchOrder) []string {
	lines := []string{
		"A new run uses its fixed harness and model or its model class. Your active harness and model preferences order candidates within each model tier before dispatch applies the run's requirements.",
		"Eligible subscriptions follow the director's accounts and then the project take rules, with the project's subscription list used within each group.",
		"An explicit host or subscription choice constrains dispatch. Equally preferred routes use the least loaded eligible host, with spare hosts last.",
		"A continuation first tries its home host and login for the selected harness.",
	}
	if order == contract.DispatchOrderSoonestReset {
		lines[1] += " Your soonest-reset order then puts eligible subscriptions with a sooner reset first."
	}
	return lines
}

func balanceRecentPicks(q *Request, project *string, hosts, subscriptions []string) ([]contract.BalancePick, error) {
	out := []contract.BalancePick{}
	if len(hosts) == 0 {
		return out, nil
	}
	rows, err := q.db().BalanceRecentPicks(q.ctx(), db.BalanceRecentPicksParams{ProjectID: project, HostIds: hosts, SubscriptionIds: subscriptions})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var winner struct {
			candidate
			Move *placementMove `json:"move"`
		}
		if err := json.Unmarshal(row.Winner, &winner); err != nil {
			return nil, err
		}
		pick := contract.BalancePick{
			ExecutionId: row.ExecutionID, At: timeText(row.At), HostId: winner.Host,
			Harness: strPtr(winner.Harness), Model: strPtr(winner.Model), Effort: winner.Effort,
		}
		if winner.Subscription != nil {
			pick.SubscriptionId = &winner.Subscription.ID
		}
		if move := winner.Move; move != nil {
			if slices.Contains(hosts, move.Host) && (move.Account == nil || slices.Contains(subscriptions, *move.Account)) {
				reason := move.Reason
				if move.Note != "" {
					reason += ". " + move.Note
				}
				pick.PreviousHostId, pick.PreviousSubscriptionId, pick.Reason = &move.Host, move.Account, &reason
			}
			out = append(out, pick)
			continue
		}
		var dispatch dispatchSpec
		if err := lenientDecode(row.Dispatch, &dispatch); err != nil {
			return nil, err
		}
		moved := deref(dispatch.Last) != "" && (!sameText(dispatch.Last, &winner.Host) || !sameText(dispatch.LastAccount, pick.SubscriptionId))
		if !moved {
			pick.Reason = ptr("First eligible route in the recorded dispatch order")
		} else if slices.Contains(hosts, deref(dispatch.Last)) &&
			(deref(dispatch.LastAccount) == "" || slices.Contains(subscriptions, *dispatch.LastAccount)) {
			pick.PreviousHostId, pick.PreviousSubscriptionId = dispatch.Last, dispatch.LastAccount
			var candidates []*candidate
			if err := json.Unmarshal(row.Candidates, &candidates); err != nil {
				return nil, err
			}
			for _, c := range candidates {
				if c != nil && c.Host == *dispatch.Last && balanceCandidateAccount(c) == deref(dispatch.LastAccount) && c.Skipped != "" {
					pick.Reason = &c.Skipped
					break
				}
			}
		}
		out = append(out, pick)
	}
	return out, nil
}

func balanceCandidateAccount(c *candidate) string {
	if c.Subscription == nil {
		return ""
	}
	return c.Subscription.ID
}
