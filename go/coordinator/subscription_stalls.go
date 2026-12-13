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

// dispatchQuotaWait uses quota evidence from dispatch's blocked routes. The
// sentence contains no account names or host details.
type dispatchQuotaWait struct {
	Harness string `json:"harness"`
	ResetAt int64  `json:"resetAt"`
	Detail  string `json:"detail"`
}

func (w dispatchQuotaWait) message(now int64) string {
	harness := w.Harness
	switch harness {
	case "codex":
		harness = "Codex"
	case "claude":
		harness = "Claude"
	case "antigravity":
		harness = "Antigravity"
	}
	if w.ResetAt <= now {
		return "Waiting for a fresh " + harness + " quota reading"
	}
	return "Waiting for " + harness + " quota, resets " + time.UnixMilli(w.ResetAt).UTC().Format("Jan 2, 15:04 UTC")
}

func observedDispatchQuotaWait(blocked []*candidate, detail string, now int64) *dispatchQuotaWait {
	var wait *dispatchQuotaWait
	for _, c := range blocked {
		if c.Skipped == "" || c.Stop {
			return nil
		}
		if subscriptionCause(c) != "limit" || c.Harness == "" {
			continue
		}
		if c.quotaResetAt <= now {
			return nil
		}
		if wait == nil || c.quotaResetAt < wait.ResetAt {
			wait = &dispatchQuotaWait{Harness: c.Harness, ResetAt: c.quotaResetAt, Detail: detail}
		}
	}
	if wait != nil {
		for _, c := range blocked {
			// Dispatch checks quota before these host constraints. A bound route
			// that reached a host constraint passed quota admission.
			if c.Harness == wait.Harness && c.binding != nil && subscriptionCause(c) != "limit" &&
				(c.Cause == "host:"+c.Host+":concurrency" || c.Cause == "host:"+c.Host+":overloaded" ||
					c.Cause == "host:"+c.Host+":offline" || c.Cause == "host:"+c.Host+":updating") {
				return nil
			}
		}
	}
	return wait
}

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
