package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"time"

	"fleet/coordinator/db"
)

const publicLimitsBars = 22

type publicLimitsSnapshot struct {
	Version     int                        `json:"version"`
	GeneratedMs int64                      `json:"generatedMs"`
	Accounts    []publicLimitsSubscription `json:"accounts"`
}

type publicLimitsSubscription struct {
	Provider string               `json:"provider"`
	Number   int                  `json:"number"`
	Status   string               `json:"status"`
	Windows  []publicLimitsWindow `json:"windows"`
	Months   [2]publicLimitsMonth `json:"months"`
}

type publicLimitsWindow struct {
	Period    string                     `json:"period"`
	Pct       *float64                   `json:"pct"`
	UpdatedMs *int64                     `json:"updatedMs"`
	ResetsMs  *int64                     `json:"resetsMs"`
	Day       [publicLimitsBars]*float64 `json:"day"`
	Week      [publicLimitsBars]*float64 `json:"week"`
}

type publicLimitsMonth struct {
	Month           string   `json:"month"`
	ListPriceUSD    *float64 `json:"listPriceUsd"`
	InputTokens     *int64   `json:"inputTokens"`
	OutputTokens    *int64   `json:"outputTokens"`
	EstimatedResets *int     `json:"estimatedResets"`
	Partial         bool     `json:"partial"`
}

// publicLimitsHistory is the pass's last full read. Closed readings do not change, so for an hour the pass reads again
// only the readings since cut, which lies before that read for readings that were still being written.
type publicLimitsHistory struct {
	cut     int64
	links   quotaLinks
	samples map[string]map[string][]limitObs
}

func (h *publicLimitsHistory) read(ctx context.Context, a *App, now time.Time, since int64, links quotaLinks) (map[string]map[string][]limitObs, error) {
	if h.samples == nil || now.UnixMilli()-h.cut > hourMs || !maps.Equal(h.links.aliases, links.aliases) || !maps.Equal(h.links.members, links.members) {
		samples, err := limitHistory(ctx, a, since, links)
		if err == nil {
			*h = publicLimitsHistory{cut: now.Add(-10 * time.Minute).UnixMilli(), links: links, samples: samples}
		}
		return samples, err
	}
	recent, err := limitHistory(ctx, a, h.cut, links)
	if err != nil {
		return nil, err
	}
	return joinLimitHistory(h.samples, recent, h.cut), nil
}

// joinLimitHistory: the samples of past before cut, then those of recent.
func joinLimitHistory(past, recent map[string]map[string][]limitObs, cut int64) map[string]map[string][]limitObs {
	out := map[string]map[string][]limitObs{}
	for i, history := range []map[string]map[string][]limitObs{past, recent} {
		for account, periods := range history {
			if out[account] == nil {
				out[account] = map[string][]limitObs{}
			}
			for period, samples := range periods {
				for _, x := range samples {
					if i == 1 || x.at < cut {
						out[account][period] = append(out[account][period], x)
					}
				}
			}
		}
	}
	return out
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		if dir := os.Getenv("FLEET_PUBLIC_LIMITS_DIR"); dir != "" {
			var past publicLimitsHistory
			every(ctx, "public-limits", time.Minute, func(ctx context.Context) error {
				var snapshot publicLimitsSnapshot
				if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
					snapshot, err = collectPublicLimits(q, time.Now().UTC(), &past)
					return err
				}); err != nil {
					return err
				}
				return writePublicLimits(dir, snapshot)
			})
		}
	})
}

func writePublicLimits(dir string, snapshot publicLimitsSnapshot) error {
	f, err := os.CreateTemp(dir, ".limits-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(snapshot)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "limits.json"))
}

func collectPublicLimits(q *Request, now time.Time, past *publicLimitsHistory) (publicLimitsSnapshot, error) {
	snapshot := publicLimitsSnapshot{Version: 1, GeneratedMs: now.UnixMilli(), Accounts: []publicLimitsSubscription{}}
	links, err := activeQuotaLinks(q)
	if err != nil {
		return snapshot, err
	}
	accounts, err := accountsAll(q)
	if err != nil {
		return snapshot, err
	}
	groups := make(map[string][]account)
	var ids []string
	for _, a := range accounts {
		if a.ProjectID != nil || a.TombstonedAt != nil || len(publicLimitsPeriods(deref(a.Harness))) == 0 {
			continue
		}
		root := quotaAccountID(a.ID, links.aliases)
		groups[root] = append(groups[root], a)
		ids = append(ids, a.ID)
	}
	// History for a public root must not incorporate a project-scoped routing account.
	for _, a := range accounts {
		root := quotaAccountID(a.ID, links.aliases)
		if a.ProjectID != nil && root != a.ID {
			delete(links.aliases, a.ID)
			delete(links.members, a.ID)
		}
	}

	current := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	previous := current.AddDate(0, -1, 0)
	ctx := withTx(q)
	history, err := past.read(ctx, q.app, now, previous.AddDate(0, 0, -7).UnixMilli(), links)
	if err != nil {
		return snapshot, err
	}
	latest, _, err := latestReadings(ctx, q.app, links)
	if err != nil {
		return snapshot, err
	}
	spend, err := q.db().PublicLimitsMonthlySpend(q.ctx(), db.PublicLimitsMonthlySpendParams{
		AccountIds: ids, Since: previous, BeforeAt: now,
	})
	if err != nil {
		return snapshot, err
	}
	monthly := make(map[string][2]publicLimitsMonth)
	for _, row := range spend {
		root := quotaAccountID(deref(row.AccountID), links.aliases)
		m := monthly[root]
		i := 0
		if row.Month.Before(current) {
			i = 1
		}
		if row.Priced > 0 {
			v := valueOr(m[i].ListPriceUSD) + row.Usd
			m[i].ListPriceUSD = &v
		}
		if row.InputCount > 0 {
			v := valueOr(m[i].InputTokens) + row.InputTokens
			m[i].InputTokens = &v
		}
		if row.OutputCount > 0 {
			v := valueOr(m[i].OutputTokens) + row.OutputTokens
			m[i].OutputTokens = &v
		}
		m[i].Partial = m[i].Partial || row.Partial
		monthly[root] = m
	}

	numbers := make(map[string]int)
	for _, a := range accounts {
		members := groups[a.ID]
		if len(members) == 0 || a.ProjectID != nil || a.TombstonedAt != nil {
			continue
		}
		provider := deref(a.Harness)
		periods := publicLimitsPeriods(provider)
		if len(periods) == 0 {
			continue
		}
		status, err := publicLimitsStatus(q, members)
		if err != nil {
			return snapshot, err
		}
		numbers[provider]++
		sub := publicLimitsSubscription{Provider: provider, Number: numbers[provider], Status: status, Months: monthly[a.ID]}
		sub.Months[0].Month, sub.Months[1].Month = current.Format("2006-01"), previous.Format("2006-01")
		for _, period := range periods {
			samples := history[a.ID][period]
			window := publicLimitsWindow{Period: period,
				Day:  publicLimitsFold(samples, snapshot.GeneratedMs, 24*hourMs),
				Week: publicLimitsFold(samples, snapshot.GeneratedMs, 7*24*hourMs),
			}
			for _, r := range latest[a.ID] {
				if r.Period == period {
					window.UpdatedMs = &r.At
					if r.State == "known" {
						window.Pct = r.Pct
					}
					if r.ResetsAt != nil && *r.ResetsAt > 0 {
						reset := int64(*r.ResetsAt)
						window.ResetsMs = &reset
					}
					break
				}
			}
			publicLimitsResets(samples, snapshot.GeneratedMs, current.UnixMilli(), previous.UnixMilli(), &sub.Months)
			sub.Windows = append(sub.Windows, window)
		}
		snapshot.Accounts = append(snapshot.Accounts, sub)
	}
	return snapshot, nil
}

func publicLimitsPeriods(provider string) []string {
	switch provider {
	case "claude", "codex":
		return []string{"weekly"}
	case "antigravity":
		return []string{"5h-gemini-models", "weekly-gemini-models", "5h-claude-and-gpt-models", "weekly-claude-and-gpt-models"}
	}
	return nil
}

func publicLimitsStatus(q *Request, accounts []account) (string, error) {
	var bound, online, reauth bool
	for _, a := range accounts {
		for _, binding := range a.Bindings {
			if deref(binding.HostID) == "" {
				continue
			}
			bound = true
			beat, err := accountHostBeat(q, *binding.HostID)
			if err != nil {
				return "", err
			}
			if accountBeatOnline(q, beat) {
				online = true
				reauth = reauth || binding.AuthFailedAt > 0 || binding.Login != nil
				if binding.AuthFailedAt == 0 && deref(binding.Readiness) == "ready" {
					return "Available", nil
				}
			}
		}
	}
	if bound && !online {
		return "Host offline", nil
	}
	if reauth {
		return "Account re-auth pending", nil
	}
	return "Unknown", nil
}

func publicLimitsFold(samples []limitObs, now, span int64) [publicLimitsBars]*float64 {
	var bars [publicLimitsBars]*float64
	from := now - span
	for _, sample := range samples {
		if sample.pct != nil && sample.at >= from && sample.at <= now {
			i := min(publicLimitsBars-1, (sample.at-from)*publicLimitsBars/span)
			bars[i] = sample.pct
		}
	}
	return bars
}

func publicLimitsResets(samples []limitObs, now, current, previous int64, months *[2]publicLimitsMonth) {
	var last int64
	for _, sample := range samples {
		if sample.at > now || sample.resetsAt == nil || *sample.resetsAt <= 0 {
			continue
		}
		reset := *sample.resetsAt
		if sample.at >= previous {
			i := 0
			if sample.at < current {
				i = 1
			}
			if months[i].EstimatedResets == nil {
				months[i].EstimatedResets = new(int)
			}
		}
		if last >= previous && reset > last && sample.at >= last {
			i := 0
			if last < current {
				i = 1
			}
			v := valueOr(months[i].EstimatedResets) + 1
			months[i].EstimatedResets = &v
		}
		last = max(last, reset)
	}
}
