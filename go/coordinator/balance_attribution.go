package main

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

type balanceTask struct {
	project, id string
}

type balanceAttribution struct {
	projects     map[string]*contract.BalanceProject
	hosts        map[string][]contract.BalanceWork
	codes        map[balanceTask]*string
	usage        map[string][]contract.BalanceUsage
	projectUsage map[string][]contract.BalanceUsage
}

func readBalanceWork(q *Request, project *string, hostIDs []string, groups map[string]string) (balanceAttribution, error) {
	out := balanceAttribution{
		projects: map[string]*contract.BalanceProject{},
		hosts:    map[string][]contract.BalanceWork{},
		codes:    map[balanceTask]*string{},
	}
	rows, err := q.db().BalanceActiveWork(q.ctx(), project)
	if err != nil {
		return out, err
	}
	hostGroups := map[string]map[balanceTask]int{}
	for _, row := range rows {
		projectID, hostID := deref(row.ProjectID), deref(row.HostID)
		p := out.projects[projectID]
		if p == nil {
			p = &contract.BalanceProject{Id: projectID}
			out.projects[projectID] = p
		}
		if row.OccupiesSlot {
			p.Running++
		} else {
			p.Queued++
		}
		if sub := groups[deref(row.AccountID)]; sub != "" && !slices.Contains(p.SubscriptionIds, sub) {
			p.SubscriptionIds = append(p.SubscriptionIds, sub)
		}
		if !slices.Contains(hostIDs, hostID) {
			continue
		}
		if !slices.Contains(p.HostIds, hostID) {
			p.HostIds = append(p.HostIds, hostID)
		}
		key := balanceTask{projectID, deref(row.TaskID)}
		out.codes[key] = row.TaskCode
		if hostGroups[hostID] == nil {
			hostGroups[hostID] = map[balanceTask]int{}
		}
		i, exists := hostGroups[hostID][key]
		if !exists {
			i = len(out.hosts[hostID])
			hostGroups[hostID][key] = i
			out.hosts[hostID] = append(out.hosts[hostID], contract.BalanceWork{
				ProjectId: row.ProjectID, TaskId: row.TaskID, TaskCode: row.TaskCode,
				Running: []string{}, Queued: []string{},
			})
		}
		work := &out.hosts[hostID][i]
		if row.OccupiesSlot {
			work.Running = append(work.Running, row.ID)
		} else {
			work.Queued = append(work.Queued, row.ID)
		}
	}
	return out, nil
}

func balanceHostLoad(l *hostLoadObservation, now int64) contract.BalanceHostLoad {
	if l == nil || l.UpdatedAt <= 0 || now-l.UpdatedAt >= hostLoadStaleMs {
		return contract.BalanceHostLoad{}
	}
	out := contract.BalanceHostLoad{At: &l.UpdatedAt, Load1: l.Load1, Cpus: l.Cpus, MemFree: l.MemFree, MemTotal: l.MemTotal}
	if l.DiskSampleAt == 0 || now-l.DiskSampleAt < hostLoadStaleMs {
		out.DiskFree, out.DiskTotal = l.DiskFree, l.DiskTotal
		if l.DiskSampleAt > 0 {
			out.DiskSampleAt = &l.DiskSampleAt
		}
	}
	return out
}

func balanceWindowOptions(window contract.BalanceWindow, now int64) limitOptions {
	o := limitOptions{now: now}
	switch window {
	case contract.BalanceWindowNow:
		// The current queue has no elapsed burn window.
	case contract.BalanceWindow7d:
		o.windowHours = 7 * 24
	default:
		o.windowHours = 24
	}
	return o
}

func (a *balanceAttribution) spend(q *Request, project *string, groups map[string]string, o limitOptions) (contract.BalanceSpend, error) {
	var out contract.BalanceSpend
	from, by := time.UnixMilli(o.now-int64(o.windowHours*hourMs)), "balance"
	if o.windowHours == 0 {
		from, by = time.Unix(0, 0), "balance-now"
	}
	rows, err := q.db().AnalyticsSpendSummary(q.ctx(), db.AnalyticsSpendSummaryParams{
		WinFrom: from, WinTo: time.UnixMilli(o.now), ProjectID: project, SystemMode: "include", GroupBy: by,
	})
	if err != nil {
		return out, err
	}
	conns, err := q.db().APIConnections(q.ctx())
	if err != nil {
		return out, err
	}
	visible := map[string]string{}
	for _, c := range conns {
		if c.TombstonedAt == nil && inBalanceProject(c.ProjectID, deref(project)) {
			visible[c.Name], visible[c.ID] = c.ID, c.ID
		}
	}
	keyRows, err := q.db().ConnectionKeys(q.ctx(), nil)
	if err != nil {
		return out, err
	}
	keys := map[balanceAPIKey]string{}
	for _, key := range keyRows {
		if conn := visible[key.ConnectionID]; conn != "" && key.Fingerprint != nil {
			keys[balanceAPIKey{conn, *key.Fingerprint}] = key.ID
		}
	}
	var tasks []string
	for _, row := range rows {
		var key [4]string
		if row.DimKey == "unknown" {
			continue
		}
		if err := json.Unmarshal([]byte(row.DimKey), &key); err != nil {
			return out, err
		}
		if key[2] != "" {
			tasks = append(tasks, key[2])
		}
	}
	slices.Sort(tasks)
	codes, err := q.db().BalanceTaskCodes(q.ctx(), slices.Compact(tasks))
	if err != nil {
		return out, err
	}
	for _, row := range codes {
		a.codes[balanceTask{deref(row.ProjectID), row.ID}] = row.Code
	}
	return a.collectSpend(rows, groups, visible, keys)
}

type balanceAPIKey struct {
	connection, fingerprint string
}

func (a *balanceAttribution) collectSpend(rows []db.AnalyticsSpendSummaryRow, groups, connections map[string]string, keys map[balanceAPIKey]string) (contract.BalanceSpend, error) {
	project, subscription, apiKey := map[string]*spendBucketAcc{}, map[string]*spendBucketAcc{}, map[string]*spendBucketAcc{}
	unknown := newSpendBucketAcc()
	usage, projectUsage := map[usageKey]*spendBucketAcc{}, map[usageKey]*spendBucketAcc{}
	addUsage := func(m map[usageKey]*spendBucketAcc, key usageKey, row db.AnalyticsSpendSummaryRow) error {
		if m[key] == nil {
			m[key] = newSpendBucketAcc()
		}
		return m[key].add(row)
	}
	bucket := func(m map[string]*spendBucketAcc, key string) *spendBucketAcc {
		if m[key] == nil {
			m[key] = newSpendBucketAcc()
		}
		return m[key]
	}
	for _, row := range rows {
		// The key contains routing account ID, connection name, task ID and key fingerprint.
		// Receipts with expired telemetry have no resource attribution.
		var key [4]string
		if row.DimKey != "unknown" {
			if err := json.Unmarshal([]byte(row.DimKey), &key); err != nil {
				return contract.BalanceSpend{}, err
			}
		}
		p := bucket(project, firstString(row.ProjKey, "unknown"))
		if err := p.add(row); err != nil {
			return contract.BalanceSpend{}, err
		}
		target := unknown
		if sub := groups[key[0]]; sub != "" {
			target = bucket(subscription, sub)
			k := usageKey{sub, balanceTask{row.ProjKey, key[2]}}
			if err := addUsage(usage, k, row); err != nil {
				return contract.BalanceSpend{}, err
			}
			k.id = ""
			if err := addUsage(projectUsage, k, row); err != nil {
				return contract.BalanceSpend{}, err
			}
		} else if id := keys[balanceAPIKey{firstString(connections[key[0]], connections[key[1]]), key[3]}]; id != "" {
			target = bucket(apiKey, id)
		}
		if err := target.add(row); err != nil {
			return contract.BalanceSpend{}, err
		}
	}
	a.usage, a.projectUsage = balanceUsageRows(usage, a.codes), balanceUsageRows(projectUsage, a.codes)
	return contract.BalanceSpend{
		ByProject: spendRowsFromAcc(project, 0), BySubscription: spendRowsFromAcc(subscription, 0),
		ByApiKey: spendRowsFromAcc(apiKey, 0), Unattributed: unknown.costFigures(),
	}, nil
}

type usageKey struct {
	sub string
	balanceTask
}

func balanceUsageRows(usage map[usageKey]*spendBucketAcc, codes map[balanceTask]*string) map[string][]contract.BalanceUsage {
	out := map[string][]contract.BalanceUsage{}
	for k, b := range usage {
		item := contract.BalanceUsage{ProjectId: strPtr(k.project), TaskId: strPtr(k.id), TaskCode: codes[k.balanceTask], Runs: b.runs, Cost: b.costFigures()}
		if b.tinHave > 0 || b.toutHave > 0 {
			item.Tokens = ptr(b.tokensInt())
		}
		out[k.sub] = append(out[k.sub], item)
	}
	for _, items := range out {
		slices.SortFunc(items, func(x, y contract.BalanceUsage) int {
			if n := cmp.Compare(deref64(y.Tokens), deref64(x.Tokens)); n != 0 {
				return n
			}
			if n := cmp.Compare(y.Runs, x.Runs); n != 0 {
				return n
			}
			if n := cmp.Compare(deref(x.ProjectId), deref(y.ProjectId)); n != 0 {
				return n
			}
			return cmp.Compare(deref(x.TaskId), deref(y.TaskId))
		})
	}
	return out
}

// A quota identity is exposed only through its visible routing records. Prefer
// the canonical record when visible so recent picks and controls can join by ID.
func balanceAccountGroups(accounts []dispatchAccountRec, aliases map[string]string, project string) (map[string]string, [][]dispatchAccountRec) {
	var groups [][]dispatchAccountRec
	index := map[string]int{}
	for _, account := range accounts {
		if !inBalanceProject(account.ProjectID, project) {
			continue
		}
		id := quotaAccountID(account.ID, aliases)
		if i, ok := index[id]; ok {
			if account.ID == id {
				groups[i] = append([]dispatchAccountRec{account}, groups[i]...)
			} else {
				groups[i] = append(groups[i], account)
			}
			continue
		}
		index[id] = len(groups)
		groups = append(groups, []dispatchAccountRec{account})
	}
	ids := map[string]string{}
	for _, group := range groups {
		for _, member := range group {
			ids[member.ID] = group[0].ID
		}
	}
	return ids, groups
}

func (b balanceQueue) groupRuns(accounts []dispatchAccountRec, period string, eligible bool) []string {
	var ids []string
	for _, account := range accounts {
		runs := b.affected[account.ID]
		if eligible {
			runs = b.eligibleRuns(account.ID, period)
		}
		ids = append(ids, runs...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func balanceOnly(settings rawObject) contract.BalanceOnly {
	placement := recOf(settings["placement"])
	only, _ := jsonAs[contract.BalanceOnly](placement["only"])
	only.Hosts, only.Subscriptions = nonNilStrings(only.Hosts), nonNilStrings(only.Subscriptions)
	return only
}

func checkProjectPlacement(raw json.RawMessage) error {
	placement, ok := jsonAs[rawObject](raw)
	if !ok || len(placement) > 1 || len(placement) == 1 && placement["only"] == nil {
		return fail(400, "placement must contain only")
	}
	if len(placement) == 0 {
		return nil
	}
	_, err := parseBalanceOnly(placement["only"])
	return err
}

func parseBalanceOnly(raw json.RawMessage) (contract.BalanceOnly, error) {
	var out contract.BalanceOnly
	only, ok := jsonAs[rawObject](raw)
	if !ok {
		return out, fail(400, "placement.only must be an object")
	}
	for field, raw := range only {
		if field != "hosts" && field != "subscriptions" {
			return out, fail(400, "Unknown placement.only field")
		}
		ids, ok := jsonAs[[]string](raw)
		if !ok || slices.Contains(ids, "") {
			return out, fail(400, "placement.only lists must contain resource IDs")
		}
	}
	out, _ = jsonAs[contract.BalanceOnly](raw)
	return out, nil
}

func (k *dispatchContext) projectOnly(q *Request, id string) (contract.BalanceOnly, error) {
	if id == "" {
		return contract.BalanceOnly{}, nil
	}
	if only, ok := k.projectPlacement[id]; ok {
		return only, nil
	}
	text, found, err := headText(q, "project", id)
	if err != nil || !found {
		return contract.BalanceOnly{}, err
	}
	return balanceOnly(projectHeadSettings(id, text)), nil
}

func placementHostAllowed(only contract.BalanceOnly, id string) bool {
	return len(only.Hosts) == 0 || slices.Contains(only.Hosts, id)
}

func placementSubscriptionAllowed(only contract.BalanceOnly, account *dispatchAccountRec, aliases map[string]string) bool {
	if len(only.Subscriptions) == 0 {
		return true
	}
	return account != nil && (slices.Contains(only.Subscriptions, account.ID) ||
		slices.Contains(only.Subscriptions, quotaAccountID(account.ID, aliases)))
}

// Spend shows the same account groups and current readings as Balancing,
// independently of the requested spend window.
func spendQuotaAccounts(q *Request) ([]contract.SpendQuotaAccount, error) {
	k, err := loadDispatchContext(q, q.ctx())
	if err != nil {
		return nil, err
	}
	_, groups := balanceAccountGroups(k.accounts, k.quotaAliases, "")
	out := make([]contract.SpendQuotaAccount, 0, len(groups))
	o := limitsDefaults(nowMs())
	for _, group := range groups {
		a := group[0]
		row := contract.SpendQuotaAccount{Id: a.ID, Name: deref(a.Name), SwitchPct: a.SwitchPct}
		if row.Name == "" {
			row.Name = a.ID
		}
		for _, reading := range balanceAccountReadings(k, a) {
			current := balancePeriod(reading, nil, o).Reading
			if current.State == "known" && current.Pct != nil {
				row.Used, row.Reset = current.Pct, current.ResetsAt
				break
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func balanceAccountReadings(k *dispatchContext, a dispatchAccountRec) []Reading {
	readings := k.readings[quotaAccountID(a.ID, k.quotaAliases)]
	if deref(a.Harness) == "antigravity" && slices.ContainsFunc(readings, Reading.antigravityGrouped) {
		return slices.DeleteFunc(slices.Clone(readings), func(r Reading) bool { return !r.antigravityGrouped() })
	}
	return readings
}
