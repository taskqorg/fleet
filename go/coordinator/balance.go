package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("balance_summary", balanceSummary)
	op("balance_view", balanceView)
}

func balanceSummary(q *Request, _ *contract.BalanceSummaryRequest) (contract.BalanceSummaryReply, error) {
	var out contract.BalanceSummaryReply
	hosts, err := hostsLive(q)
	if err != nil {
		return out, err
	}
	executing := map[string]bool{}
	var outHosts []string
	for _, host := range hosts {
		if host.executes() {
			executing[host.ID] = true
			if balanceIntake(host.Intake) == "out" {
				out.HostsOut++
				outHosts = append(outHosts, host.ID+" out")
			}
		}
	}
	work, err := q.db().BalanceActiveWork(q.ctx(), nil)
	if err != nil {
		return out, err
	}
	byKind := map[string]int64{}
	for _, row := range work {
		if row.OccupiesSlot && executing[deref(row.HostID)] {
			out.Running++
			byKind["agent"]++
		}
	}
	queued, err := q.db().BalanceQueuedIDs(q.ctx(), nil)
	if err != nil {
		return out, err
	}
	for _, id := range queued {
		run, err := executionGetAs[dispatchExecution](q, id)
		if err != nil {
			return out, err
		}
		if claimable(&run) {
			out.Queued++
		}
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
	}
	out.Line = contract.BalanceLine{
		Now:        now,
		Running:    running,
		Out:        outHosts,
		NeedsOwner: []string{},
	}
	return out, nil
}

func balanceView(q *Request, r *contract.BalanceViewRequest) (contract.BalanceViewReply, error) {
	var out contract.BalanceViewReply
	project := deref(r.Project)
	if r.Project != nil && project == "" {
		return out, fail(400, "project: expected a project id")
	}
	projects, err := projectIDs(q)
	if err != nil {
		return out, err
	}
	if project != "" && !slices.Contains(projects, project) {
		return out, fail(404, "Unknown project")
	}

	window := contract.BalanceWindow24h
	if r.Window != nil {
		window = *r.Window
	}
	o := balanceWindowOptions(window, nowMs())
	k, err := loadDispatchContext(q, context.Background())
	if err != nil {
		return out, err
	}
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
		for _, reading := range k.readings[quotaID] {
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
	out.ModelClasses, out.ModelClassesReason, err = balanceModelClasses(q, settings, queued.classes, o.now)
	if err != nil {
		return out, err
	}
	out.PlacementOrder = balancePlacementOrder(settings.Order)
	out.RecentPicks, err = balanceRecentPicks(q, r.Project, hostIDs, subscriptionIDs)
	return out, err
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
		Id: account.ID, Name: account.Name, Harness: account.Harness, Intake: balanceIntake(account.Intake),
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
	model, scoped := strings.CutPrefix(period, "weekly-")
	var ids []string
	for _, run := range b.eligible[account] {
		if !scoped || slices.ContainsFunc(run.models, func(candidate string) bool {
			return candidate != "" && modelOffered([]string{model}, candidate)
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
		_, ready, err := delegationParentReady(q, *e.ParentExecutionID)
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
			return task.State != db.TaskStatePaused, err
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

func balanceModelClasses(q *Request, settings contract.PersonSettings, queued map[string]int64, now int64) ([]contract.BalanceModelClass, *string, error) {
	if !fullAccess(q.person) && !hasRole(q.person, "architect") {
		return nil, ptr("Architect access is required to read model class definitions"), nil
	}
	rows, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: string(contract.DefinitionKindModelClass), live: true, current: true})
	if err != nil {
		return nil, nil, err
	}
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
				HarnessPreference: balancePreferenceView(settings.HarnessPreferences[harness], now),
				ModelPreference:   balancePreferenceView(settings.ModelPreferences[c.Model], now),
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

func balancePlacementOrder(order contract.DispatchOrder) []string {
	lines := []string{
		"A new run uses its fixed harness and model or its model class. Your active harness and model preferences order that class before dispatch applies the run's requirements.",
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
				pick.PreviousHostId, pick.PreviousSubscriptionId, pick.Reason = &move.Host, move.Account, &move.Reason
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
