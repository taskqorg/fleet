package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"slices"

	"fleet/contract"
)

var balanceWeightKinds = func() (kinds [3]string) {
	for _, h := range contract.Vocabulary.Harnesses {
		if h.BalanceOrder > 0 {
			kinds[h.BalanceOrder-1] = h.ID
		}
	}
	return kinds
}()

func validBalanceWeights(weights []int64) bool {
	if len(weights) != len(balanceWeightKinds) {
		return false
	}
	var sum int64
	for _, weight := range weights {
		if weight < 0 || weight > 10 {
			return false
		}
		sum += weight
	}
	return sum == 10
}

func loadBalanceWeights(q *Request, lock bool) (balanceResource, error) {
	r := balanceResource{target: installationBalanceTarget, field: "weights"}
	if q.person != nil && !fullAccess(q.person) {
		return r, fail(403, "Owner authority is required to change installation shares")
	}
	if lock {
		if err := acquireTxLock(q, "person-setting:"+installationBalanceKey); err != nil {
			return r, err
		}
	}
	payload, err := balancePersonPayload(q, installationBalanceKey)
	if err != nil {
		return r, err
	}
	r.previous = nullRaw(payload["weights"])
	r.put = func(value json.RawMessage) error {
		if isNull(value) {
			delete(payload, "weights")
		} else {
			payload["weights"] = value
		}
		_, err := unscoped(q, func() (struct{}, error) {
			return struct{}{}, putPersonSettingPayload(q, installationBalanceKey, jsonBytes(payload))
		})
		return err
	}
	r.apply = func(k *dispatchContext, value json.RawMessage) {
		ps := k.settings[installationBalanceKey]
		ps.Weights, _ = jsonAs[*contract.BalanceWeights](value)
		k.settings[installationBalanceKey] = ps
	}
	return r, nil
}

type balanceDraw struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason,omitempty"`
}

// Order independently of prior starts. Sort all candidates for a kind together
// so fresh quota checks can block a route without changing the nominal draw.
func orderBalanceDraw(id string, weights []int64, candidates []*candidate) []*candidate {
	weight := make(map[string]int64, len(balanceWeightKinds))
	for i, kind := range balanceWeightKinds {
		weight[kind] = weights[i]
	}
	hash := sha256.Sum256([]byte(id))
	token := int64(binary.BigEndian.Uint64(hash[:8]) % 10)
	var drawn string
	for i, kind := range balanceWeightKinds {
		token -= weights[i]
		if token < 0 {
			drawn = kind
			break
		}
	}
	order := func(c *candidate) int64 {
		if c.Harness == drawn {
			return 11
		}
		return weight[c.Harness]
	}
	// Stable order preserves the existing model and resource ranking at equal weights.
	slices.SortStableFunc(candidates, func(a, b *candidate) int { return int(order(b) - order(a)) })
	for _, c := range candidates {
		c.drawnKind = drawn
		if weight[c.Harness] == 0 && c.Skipped == "" {
			c.Skipped = "Agent kind has no share for new conversations"
			c.Cause = "placement:balance-shares"
			c.limitAccount = nil
		}
	}
	return candidates
}

func describeBalanceDraw(candidates []*candidate, winner *candidate) *balanceDraw {
	if winner == nil || winner.drawnKind == "" {
		return nil
	}
	draw := &balanceDraw{Kind: winner.drawnKind}
	if winner.Harness != draw.Kind {
		draw.Reason = "No eligible route"
		for _, c := range candidates {
			if c.Harness == draw.Kind && c.Skipped != "" {
				draw.Reason = c.Skipped
				break
			}
		}
	}
	return draw
}

func shouldDrawBalance(e *dispatchExecution, installation contract.PersonSettings) bool {
	d := e.Dispatch
	return d != nil && e.SessionID != "" && e.ParentExecutionID == nil && d.Last == nil &&
		len(d.Homes) == 0 && e.NativeResumeOf == "" && e.ForkOfNativeSessionID == "" &&
		e.HandoffID == "" && installation.Weights != nil && validBalanceWeights(*installation.Weights)
}

func balanceNewStarts(q *Request, project *string) ([]contract.BalanceStart, error) {
	rows, err := q.db().BalanceNewStarts(q.ctx(), project)
	if err != nil {
		return nil, err
	}
	starts := make([]contract.BalanceStart, 0, len(rows))
	for _, row := range rows {
		var winner struct {
			Harness string       `json:"harness"`
			Draw    *balanceDraw `json:"draw"`
		}
		if err := json.Unmarshal(row, &winner); err != nil {
			return nil, err
		}
		start := contract.BalanceStart{Harness: winner.Harness}
		if winner.Draw != nil && winner.Draw.Kind != winner.Harness {
			start.Drawn = strPtr(winner.Draw.Kind)
			if fullAccess(q.person) {
				start.Reason = strPtr(winner.Draw.Reason)
			} else {
				start.Reason = ptr("No eligible route")
			}
		}
		starts = append(starts, start)
	}
	return starts, nil
}
