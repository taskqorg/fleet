package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	subscriptionStallRule   = "subscription-stall"
	subscriptionStallPrefix = "problem:subscription:"
)

type subscriptionStall struct {
	name, reason string
	count        int
	oldest       int64
	reading      *Reading
}

type subscriptionStallEvidence struct {
	Name              string   `json:"subscriptionName"`
	Value             *float64 `json:"value,omitempty"`
	ValueIsLowerBound *bool    `json:"valueIsLowerBound,omitempty"`
}

// dispatchQuotaWait retains the placement result as well as the wait detail
// it belongs to. Other dispatch exits can replace the detail independently.
type dispatchQuotaWait struct {
	Harness string `json:"harness"`
	ResetAt int64  `json:"resetAt,omitempty"`
	Detail  string `json:"detail"`
}

func quotaWaitOf(blocked []*candidate, first *candidate, detail string, now int64) *dispatchQuotaWait {
	if first == nil || first.Stop || unobservedQuotaWait(first) {
		return nil
	}
	var wait *dispatchQuotaWait
	unknownReset := false
	for _, c := range blocked {
		if subscriptionCause(c) != "limit" || c.quotaOnlyResetAt == nil || c.Harness == "" {
			continue
		}
		if wait == nil {
			wait = &dispatchQuotaWait{Harness: c.Harness, Detail: detail}
		}
		if c.Harness != wait.Harness {
			continue
		}
		at := *c.quotaOnlyResetAt
		if at <= now {
			unknownReset = true
		} else if wait.ResetAt == 0 || at < wait.ResetAt {
			wait.ResetAt = at
		}
	}
	if wait != nil {
		for _, c := range blocked {
			if c.Harness == wait.Harness && c.quotaNotConfirmed {
				return nil
			}
		}
		if unknownReset {
			wait.ResetAt = 0
		}
	}
	return wait
}

func unobservedQuotaWait(c *candidate) bool {
	return subscriptionCause(c) == "limit" && c.limitReading == nil
}

func expiredQuotaWait(wait *dispatchQuotaWait, detail string, now int64) bool {
	return wait != nil && wait.Detail == detail && wait.ResetAt != 0 && wait.ResetAt <= now
}

func currentQuotaWait(wait *dispatchQuotaWait, detail string, now int64) *dispatchQuotaWait {
	if wait == nil || wait.Harness == "" || wait.Detail != detail || expiredQuotaWait(wait, detail, now) {
		return nil
	}
	return wait
}

func quotaResetLabel(wait *dispatchQuotaWait, loc *time.Location) string {
	if wait.ResetAt == 0 {
		return "reset unknown"
	}
	return "resets " + time.UnixMilli(wait.ResetAt).In(loc).Format("15:04")
}

func quotaWaitSentence(wait *dispatchQuotaWait, loc *time.Location) string {
	return "Waiting for " + coverageHarnessLabel(wait.Harness) + " quota, " + quotaResetLabel(wait, loc)
}

func unknownSubscriptionStall(p db.Problem) *Problem {
	var data subscriptionStallEvidence
	_ = json.Unmarshal(p.Data, &data)
	id, reason, _ := strings.Cut(strings.TrimPrefix(p.Cause, subscriptionStallPrefix), ":")
	data = subscriptionStallEvidence{Name: firstString(data.Name, id)}
	message := fmt.Sprintf("Subscription %s (%s) · Wait count and queue time unknown.", data.Name, strings.ReplaceAll(reason, "-", " "))
	if reason == "limit" {
		message += " Next reset unknown."
	}
	return &Problem{Cause: p.Cause, Rule: subscriptionStallRule, Text: message, Data: data}
}

// subscriptionCause recognizes the existing placement keys. Other subscription
// causes continue through the dispatch Problems path.
func subscriptionCause(c *candidate) string {
	if c == nil || c.Subscription == nil {
		return ""
	}
	reason, ok := strings.CutPrefix(c.Cause, "subscription:"+c.Subscription.ID+":")
	if !ok {
		return ""
	}
	switch reason {
	case "limit", "paused", "not-ready", "refused":
		return reason
	}
	return ""
}

func (st *dispatchStalls) addSubscriptions(blocked []*candidate, queuedAt int64) {
	seen := map[string]bool{}
	for _, c := range blocked {
		reason := subscriptionCause(c)
		if reason == "" {
			continue
		}
		s := st.subscriptions[c.Cause]
		s.name, s.reason = firstString(deref(c.Subscription.Name), c.Subscription.ID), reason
		if !seen[c.Cause] {
			seen[c.Cause] = true
			s.count++
			if s.oldest == 0 || queuedAt > 0 && queuedAt < s.oldest {
				s.oldest = queuedAt
			}
		}
		s.reading = newerBlockingReading(s.reading, c.limitReading)
		st.subscriptions[c.Cause] = s
	}
}

func newerBlockingReading(current, observed *Reading) *Reading {
	if observed != nil && (current == nil || observed.At > current.At ||
		observed.At == current.At && observed.eventSeq > current.eventSeq) {
		return observed
	}
	return current
}

func (st *dispatchStalls) subscriptionFindings() []contract.Finding {
	if st == nil {
		return nil
	}
	findings := make([]contract.Finding, 0, len(st.subscriptions))
	for cause, s := range st.subscriptions {
		const stamp = "2006-01-02 15:04:05 MST"
		sinceText := " · Queue time unknown."
		if s.oldest > 0 {
			sinceText = " since " + time.UnixMilli(s.oldest).UTC().Format(stamp) + "."
		}
		count := fmt.Sprint(s.count)
		var lowerBound *bool
		if st.skipped {
			count = "at least " + count
			lowerBound = ptr(true)
		}
		runs := "runs"
		if s.count == 1 {
			runs = "run"
		}
		reason := strings.ReplaceAll(s.reason, "-", " ")
		message := fmt.Sprintf("Subscription %s (%s) · %s %s waiting%s", s.name, reason, count, runs, sinceText)
		if s.reason == "limit" {
			reset := "unknown"
			if s.reading != nil && s.reading.ResetsAt != nil {
				reset = time.UnixMilli(int64(*s.reading.ResetsAt)).UTC().Format(stamp)
			}
			message += " Next reset " + reset + "."
		}
		findings = append(findings, contract.Finding{Cause: "problem:" + cause, Rule: subscriptionStallRule,
			Subject: s.name, Text: &message, Value: float64(s.count), ValueIsLowerBound: lowerBound, Exemplars: []string{}})
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].Cause < findings[j].Cause })
	return findings
}
