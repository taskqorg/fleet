package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strings"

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

const (
	balanceSharesCause  = "placement:balance-shares"
	balanceSharesReason = "Agent kind has no share for new conversations"
)

type balanceDraw struct {
	Kind     string `json:"kind"`
	Reason   string `json:"reason,omitempty"`
	Override bool   `json:"override,omitempty"`
}

// maxZeroShareWindow: a zero share ends within this long (work-allocation.md, Owner-set shares).
const maxZeroShareWindow = 7 * 24 * 60 * 60 * 1000

// checkZeroShareEnd: shares with a zero need an end time at most seven days ahead.
func checkZeroShareEnd(tokens []int64, until *int64, now int64) error {
	if !slices.Contains(tokens, 0) {
		return nil
	}
	if until == nil {
		return fail(400, "until is required when a share is zero: the zero ends and the earlier shares return at that time")
	}
	if *until > now+maxZeroShareWindow {
		return fail(400, "until must be at most 7 days ahead when a share is zero")
	}
	return nil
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
		if weight[c.Harness] == 0 {
			c.zeroShare = c.Skipped == "" || passingCause(c.Cause)
			c.shareReady = c.Skipped == "" && c.stopBudget == nil
			if shareExcludable(c) {
				excludeShare(c)
			}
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
	if winner.shareOverride != "" {
		draw.Override, draw.Reason = true, winner.shareOverride
	}
	return draw
}

func shouldDrawBalance(e *dispatchExecution, installation contract.PersonSettings, marked bool) bool {
	return !marked && newConversationStart(e) && e.SessionID != "" && e.ParentExecutionID == nil &&
		installation.Weights != nil && validBalanceWeights(*installation.Weights)
}

// newConversationStart: a start with no native conversation to continue, fork, resume or hand off.
func newConversationStart(e *dispatchExecution) bool {
	d := e.Dispatch
	return d != nil && d.Last == nil && len(d.Homes) == 0 && e.NativeResumeOf == "" &&
		e.ForkOfNativeSessionID == "" && e.HandoffID == ""
}

// shareExcludable: a route that could start, or one that is only saturated, waits on the share. A binding
// refusal, a reached stop budget and any other skip keep their own disposition and reason.
func shareExcludable(c *candidate) bool {
	return c.Skipped == "" || isBackpressureCause(c.Cause)
}

// excludeShare marks a route whose kind has no share. A saturated route that also reached a stop budget keeps
// that stop and its reason: the budget loop leaves a saturated skip in place and notes the stop here.
func excludeShare(c *candidate) {
	if c.stopBudget != nil {
		skipCandidate(c, RefusalBudgetReached, "budget:"+c.stopBudget.id+":reached", c.stopBudget.reason)
		c.Stop = true
	} else {
		skipCandidate(c, RefusalPlacementBalanceShares, balanceSharesCause, balanceSharesReason)
	}
	c.limitAccount = nil
}

// sessionMarkedStart: the session already holds a native fork or a pending handoff for this start, which only
// the dispatch command carries onto the execution (agentDecorateStart), so the execution alone looks new.
func sessionMarkedStart(q *Request, e *dispatchExecution) (bool, error) {
	if e.SessionID == "" {
		return false, nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil && (s.ForkNativeSessionID != "" && deref(s.NativeSessionID) == "" || s.PendingHandoffID != ""), err
}

// excludeZeroShare applies a zero share to a new conversation whose profile fixes one agent kind
// (work-allocation.md, Owner-set shares). The run waits with the reason; it is never moved or failed here.
// A child keeps its parent's kind, except a review, which is a conversation of its own.
func excludeZeroShare(e *dispatchExecution, installation contract.PersonSettings, marked bool, candidates []*candidate) {
	if marked || !newConversationStart(e) || e.ParentExecutionID != nil && e.Dispatch.Reviewer == "" ||
		installation.Weights == nil || !validBalanceWeights(*installation.Weights) {
		return
	}
	fixed := firstString(e.Dispatch.Harness, harnessOfProfile(e.AgentConfig))
	for _, c := range candidates {
		i := slices.Index(balanceWeightKinds[:], firstString(c.Harness, fixed))
		if i >= 0 && (*installation.Weights)[i] == 0 {
			c.zeroShare = c.Skipped == "" || passingCause(c.Cause)
			if shareExcludable(c) {
				excludeShare(c)
			}
		}
	}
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
			if winner.Draw.Override {
				start.Override = ptr(true)
			}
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

// applyShareOverride: a zero share never leaves a queued task with no route. When no route can start and every
// kind with a share is unusable (no subscription applies, paused, out of quota), the first route of a zero-share
// kind that could have started takes the task, and the decision records the override and why. A route that was
// itself skipped (a subscription pause included) stays skipped, and a kind with a share that is only saturated
// keeps the wait. Idempotent: the first pass marks the route.
func applyShareOverride(cs []*candidate) {
	var ready *candidate
	var why string
	for _, c := range cs {
		switch {
		case c.shareOverride != "" || c.Skipped == "" || c.isHome:
			return
		case c.shareReady:
			if ready == nil {
				ready = c
			}
		case c.zeroShare || c.Harness == "":
		case strings.HasSuffix(c.Cause, ":overloaded") || strings.HasSuffix(c.Cause, ":concurrency"):
			return
		case why == "" && c.drawnKind == c.Harness:
			why = c.Skipped
		}
	}
	if ready == nil {
		return
	}
	if why == "" {
		why = "no kind with a share can start it"
	}
	ready.Skipped, ready.Cause, ready.Stop, ready.shareReady = "", "", false, false
	ready.shareOverride = "Share of " + ready.Harness + " is 0, used because no kind with a share could take the task: " + why
}
