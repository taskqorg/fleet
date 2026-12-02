package main

import "slices"

type subscriptionRank struct {
	// Lower tiers are tried first: the configured default, then managed accounts, then unmanaged.
	tier       int
	preference int
	resetAt    float64
	spare      bool
}

// rankHostLoad only exchanges eligible routes of equal rank whose slot counts are known.
// The existing order decides ties and still applies wherever utilization cannot be compared.
func rankHostLoad(cs []*candidate) {
	groups := map[subscriptionRank][]int{}
	for i, c := range cs {
		if c.Skipped == "" && c.EffectiveSlots != nil {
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
		slices.SortStableFunc(routes, compareHostLoad)
		for i, position := range positions {
			cs[position] = routes[i]
		}
	}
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
