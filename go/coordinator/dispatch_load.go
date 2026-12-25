package main

import (
	"cmp"
	"math"
	"slices"
)

type subscriptionRank struct {
	// Lower tiers are tried first: the conversation preference, configured default, managed accounts, then unmanaged.
	tier       int
	loan       int // 0 own or permitted by a take rule, 1 the project's loan, 2 the installation's loan (fleet-people-access.md §6)
	preference int
	resetAt    float64
	spare      bool
}

func preferredAccount(c *candidate) bool { return c.subscriptionRank.tier < 0 }

// rankHostLoad only exchanges eligible routes of equal rank whose slot counts are known.
// Subscription list order decides utilization ties and still applies where load is unknown.
func rankHostLoad(cs []*candidate) {
	rankHostRoutes(cs, func(c *candidate) bool { return c.EffectiveSlots != nil }, compareHostLoad)
}

func rankHostRoutes(cs []*candidate, known func(*candidate) bool, compare func(*candidate, *candidate) int) {
	groups := map[subscriptionRank][]int{}
	for i, c := range cs {
		if c.Skipped == "" && known(c) {
			groups[c.subscriptionRank] = append(groups[c.subscriptionRank], i)
		}
	}
	for _, positions := range groups {
		if len(positions) < 2 {
			continue
		}
		routes := make([]*candidate, 0, len(positions))
		for _, i := range positions {
			routes = append(routes, cs[i])
		}
		slices.SortStableFunc(routes, compare)
		for i, position := range positions {
			cs[position] = routes[i]
		}
	}
}

func rankBusyHostsLast(cs []*candidate, loads map[string]*hostLoadObservation, now int64) {
	busy := func(c *candidate) int {
		if loads[c.Host].busy(now) {
			return 1
		}
		return 0
	}
	rankHostRoutes(cs, func(*candidate) bool { return true }, func(a, b *candidate) int { return cmp.Compare(busy(a), busy(b)) })
}

type hostHeadroom struct {
	ObservedAt int64   `json:"observedAt"`
	IdleCPUs   float64 `json:"idleCpus"`
	FreeSlots  int64   `json:"freeSlots"`
	Score      float64 `json:"score"`
}

func observedHostHeadroom(load *hostLoadObservation, slots, reserved, now int64) *hostHeadroom {
	if slots <= 0 || load == nil || load.UpdatedAt <= 0 || now-load.UpdatedAt >= hostLoadStaleMs ||
		load.Cpus == nil || *load.Cpus <= 0 || load.Load1 == nil || *load.Load1 < 0 || math.IsNaN(*load.Load1) || math.IsInf(*load.Load1, 0) {
		return nil
	}
	idle := max(0, float64(*load.Cpus)-*load.Load1)
	free := max(0, slots-reserved)
	return &hostHeadroom{ObservedAt: load.UpdatedAt, IdleCPUs: idle, FreeSlots: free, Score: idle * (float64(free) / float64(slots))}
}

func rankHostHeadroom(cs []*candidate) {
	rankHostRoutes(cs, func(c *candidate) bool { return c.Headroom != nil }, func(a, b *candidate) int {
		return cmp.Compare(b.Headroom.Score, a.Headroom.Score)
	})
}

func hostHeadroomWon(winner *candidate, cs []*candidate) bool {
	return winner.Headroom != nil && slices.ContainsFunc(cs, func(other *candidate) bool {
		return other.Host != winner.Host && other.Skipped == "" && other.Headroom != nil &&
			other.Harness == winner.Harness && other.Model == winner.Model && other.subscriptionRank == winner.subscriptionRank &&
			other.Headroom.Score < winner.Headroom.Score
	})
}

func compareHostLoad(a, b *candidate) int {
	// Counts and configured slots can be different across hosts. Compare ratios directly.
	ra := float64(*a.RunningAgents) / float64(*a.EffectiveSlots)
	rb := float64(*b.RunningAgents) / float64(*b.EffectiveSlots)
	switch {
	case ra < rb:
		return -1
	case ra > rb:
		return 1
	default:
		return 0
	}
}

func rankSubscriptionPreferences(cs []*candidate, k *dispatchContext, now int64) {
	changed := false
	for _, c := range cs {
		if c.Skipped != "" || c.Subscription == nil {
			continue
		}
		id := quotaAccountID(c.Subscription.ID, k.quotaAliases)
		switch effectivePreference(k.accountPreferences[id], now) {
		case "prefer":
			c.subscriptionRank.preference = -1
		case "avoid":
			c.subscriptionRank.preference = 1
		}
		changed = changed || c.subscriptionRank.preference != 0
	}
	if !changed {
		return
	}
	positions := map[int][]int{}
	for i, c := range cs {
		if c.Skipped == "" {
			tier := c.subscriptionRank.tier*10 + c.subscriptionRank.loan
			positions[tier] = append(positions[tier], i)
		}
	}
	for _, indices := range positions {
		ready := make([]*candidate, 0, len(indices))
		for _, i := range indices {
			ready = append(ready, cs[i])
		}
		slices.SortStableFunc(ready, func(a, b *candidate) int {
			return a.subscriptionRank.preference - b.subscriptionRank.preference
		})
		for j, i := range indices {
			cs[i] = ready[j]
		}
	}
}

// ownBeforeLoans moves a loan behind every non-loan route of the same kind, whatever its model or tier, and the project's loans
// before the installation's, whatever a spare host or a reset time ranked. Only slots of the same pair are exchanged,
// so the order across kinds that the share draw and the class set stays.
func ownBeforeLoans(cs []*candidate) {
	groups := map[string][]int{}
	for i, c := range cs {
		groups[c.Harness] = append(groups[c.Harness], i)
	}
	for _, positions := range groups {
		routes := make([]*candidate, len(positions))
		for j, i := range positions {
			routes[j] = cs[i]
		}
		slices.SortStableFunc(routes, func(a, b *candidate) int { return a.subscriptionRank.loan - b.subscriptionRank.loan })
		for j, i := range positions {
			cs[i] = routes[j]
		}
	}
}
