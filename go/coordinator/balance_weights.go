package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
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

// loadInstallationSetting: the shares ("weights") or the capacity numbers of placement (capacityField).
func loadInstallationSetting(q *Request, field string, lock bool) (balanceResource, error) {
	r := balanceResource{target: installationBalanceTarget, field: field}
	if q.person != nil && !fullAccess(q.person) {
		return r, fail(403, "Owner authority is required to change an installation setting")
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
	r.previous = nullRaw(payload[field])
	r.put = func(value json.RawMessage) error {
		if isNull(value) {
			delete(payload, field)
		} else {
			payload[field] = value
		}
		_, err := unscoped(q, func() (struct{}, error) {
			return struct{}{}, putPersonSettingPayload(q, installationBalanceKey, jsonBytes(payload))
		})
		return err
	}
	if field == capacityField {
		r.apply = func(k *dispatchContext, value json.RawMessage) { k.memory.numbers = ptr(admissionOf(value)) }
		return r, nil
	}
	r.apply = func(k *dispatchContext, value json.RawMessage) {
		k.shares = &sharesExpiry{} // a preview carries no end time of the setting it replaces
		ps := k.settings[installationBalanceKey]
		ps.Weights, _ = jsonAs[*contract.BalanceWeights](value)
		k.settings[installationBalanceKey] = ps
	}
	return r, nil
}

// sharesExpiry: the end time of the installation's current shares and what returns then. Until is zero when the
// shares end at no time.
type sharesExpiry struct {
	Until    int64
	Fallback *contract.BalanceWeights
	live     bool // the last read found the shares in force: a claim after Until must re-rank
}

// currentSharesExpiry reads the latest shares change (the audit row, unscoped) and keeps its end time when it
// still describes the stored shares.
func currentSharesExpiry(q *Request, current *contract.BalanceWeights) (*sharesExpiry, error) {
	latest, err := balanceLatestChange(q, installationBalanceTarget, "weights")
	if errors.Is(err, pgx.ErrNoRows) {
		return &sharesExpiry{}, nil
	}
	if err != nil {
		return nil, err
	}
	expiry, _ := jsonAs[balanceExpiry](latest.Payload)
	if expiry.Until == nil || !sameJSON(latest.Value, jsonBytes(current)) {
		return &sharesExpiry{}, nil
	}
	fallback, _ := jsonAs[*contract.BalanceWeights](expiry.Fallback)
	return &sharesExpiry{Until: *expiry.Until, Fallback: fallback}, nil
}

// effectiveShares: shares are in force until their end time, read at the moment of use, not at the next
// expiry sweep. From the end time the earlier shares apply, so a pass that crosses it never places with them.
func (k *dispatchContext) effectiveShares(q *Request, ps contract.PersonSettings, now int64) (contract.PersonSettings, error) {
	if ps.Weights == nil {
		return ps, nil
	}
	if k.shares == nil {
		expiry, err := currentSharesExpiry(q, ps.Weights)
		if err != nil {
			return ps, err
		}
		k.shares = expiry
	}
	k.shares.live = k.shares.Until != 0 && k.shares.Until > now
	if k.shares.Until != 0 && k.shares.Until <= now {
		ps.Weights = k.shares.Fallback
	}
	return ps, nil
}

// balanceSharesProvenance: who set the shares in force, when, and the end time of a zero share with what returns
// then. The audit row is read unscoped, so a project-scoped reader sees it as the owner does.
func balanceSharesProvenance(q *Request, out *contract.BalanceStageOne, current *contract.BalanceWeights) error {
	row, err := unscoped(q, func() (db.BalanceWeightsChangeRow, error) { return q.db().BalanceWeightsChange(q.ctx()) })
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !sameJSON(row.Value, jsonBytes(current)) {
		return err
	}
	expiry, _ := jsonAs[balanceExpiry](row.Payload)
	note, _ := jsonAs[struct{ Reason string }](row.Payload)
	change := contract.BalanceChange{SetBy: strPtr(row.SetBy), SetAt: ptr(row.At.UnixMilli()), Reason: strPtr(note.Reason), Until: expiry.Until}
	out.WeightsChange = &change
	if expiry.Until != nil {
		out.WeightsRestores, _ = jsonAs[*contract.BalanceWeights](expiry.Fallback)
	}
	return signText(q, change.SetBy)
}

const (
	balanceSharesCause  = "placement:balance-shares"
	balanceSharesReason = "Agent kind has no share for new conversations"
)

type balanceDraw struct {
	Kind     string `json:"kind"`
	Reason   string `json:"reason,omitempty"`
	Override bool   `json:"override,omitempty"` // the winner's kind has a zero share and took the start: no kind with a share could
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
		c.drawnKind, c.noShare = drawn, weight[c.Harness] == 0
	}
	takeOver := shareOverride(candidates, weight)
	for _, c := range candidates {
		if !c.noShare {
			continue
		}
		c.zeroShare = c.Skipped == "" || passingCause(c.Cause)
		c.shareless = true
		if takeOver && c.Skipped == "" {
			c.shareOverride = true // a ready route of a zero-share kind takes the start: nothing with a share can
			continue
		}
		if shareExcludable(c) {
			excludeShare(c)
		}
	}
	return candidates
}

// shareUnusable: the route cannot serve the start and will not by itself within the wait: no subscription applies,
// it is paused or out of quota, or its host is out, removed or updating. A saturated route (slots or load full)
// is not unusable: it frees up, so the start keeps waiting on the share.
func shareUnusable(c *candidate) bool {
	if c.Skipped == "" {
		return false
	}
	if c.noRoute {
		return true
	}
	code, _ := ClassifyCauseString(c.Cause)
	switch code {
	case RefusalSubscriptionPaused, RefusalSubscriptionLimit, RefusalHostOffline, RefusalHostUpdating, RefusalHostPaused, RefusalHostAvoided,
		RefusalHostRemoved, RefusalPlacementOnlyHost, RefusalPlacementOnlySubscription, RefusalSubscriptionHarness, RefusalSubscriptionModel:
		return true
	}
	return eligibilityRefusal(code)
}

// shareOverride: every kind with a share is unusable (a kind with no route counts) and a zero-share kind has a
// ready route. A zero share then never leaves the start without a route (work-allocation.md, Zero share override).
func shareOverride(candidates []*candidate, weight map[string]int64) bool {
	ready := false
	for _, c := range candidates {
		if weight[c.Harness] == 0 {
			ready = ready || c.Skipped == ""
		} else if !shareUnusable(c) {
			return false
		}
	}
	return ready
}

func describeBalanceDraw(candidates []*candidate, winner *candidate) *balanceDraw {
	if winner == nil || winner.drawnKind == "" {
		return nil
	}
	draw := &balanceDraw{Kind: winner.drawnKind, Override: winner.shareOverride}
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
// A route-share skip (route health) waits on the owner share too: its own fallback never starts a zero-share kind.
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
			c.shareless = true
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
			start.Override = ptr(winner.Draw.Override)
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
