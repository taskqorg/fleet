package main

import (
	"fmt"
	"strings"
	"sync"
)

// Registered run outcome causes shared with the placement cause registry.
const (
	RunOutcomeSuccess            = "success"
	RunOutcomePreparationFailed  = "preparation_failed"
	RunOutcomeWorktreeUnwritable = "worktree_unwritable"
	RunOutcomeForgeUnreachable   = "forge_unreachable"
	RunOutcomeLoginRejected      = "login_rejected"
	RunOutcomeQuotaRejected      = "quota_rejected"
	RunOutcomeHarnessCrashed     = "harness_crashed"
	RunOutcomeUnknown            = "unknown"
)

// WorksState represents the per-combination readiness state shown in balance_view.
const (
	WorksYes     = "yes"
	WorksNo      = "no"
	WorksUnknown = "unknown"
)

const (
	// maxPreparationRequeues bounds how many times a failed preparation check
	// returns a task's run to the queue before failing the task.
	maxPreparationRequeues = 3

	// consecutiveFailureThreshold is the number of consecutive deterministic
	// failures with the same cause before marking a combination not ready.
	consecutiveFailureThreshold = 2
)

// RunOutcomeKey identifies a (host, agentKind, account) combination.
type RunOutcomeKey struct {
	Host      string `json:"host"`
	AgentKind string `json:"agentKind"`
	Account   string `json:"account"`
}

// RunOutcomeRecord classifies how a single run ended.
type RunOutcomeRecord struct {
	Host      string `json:"host"`
	AgentKind string `json:"agentKind"`
	Account   string `json:"account"`
	Project   string `json:"project"`
	Cause     string `json:"cause"`
	CheckName string `json:"checkName,omitempty"`
	IsCanary  bool   `json:"isCanary,omitempty"`
}

// CombinationReadiness tracks the readiness and failure streak of one
// (host, agentKind, account) combination.
type CombinationReadiness struct {
	Key                 RunOutcomeKey `json:"key"`
	Works               string        `json:"works"` // "yes", "no", "unknown"
	Why                 string        `json:"why,omitempty"`
	LastCause           string        `json:"lastCause,omitempty"`
	LastCheck           string        `json:"lastCheck,omitempty"`
	ConsecutiveFailures int           `json:"consecutiveFailures"`
	NotReady            bool          `json:"notReady"`
	ProblemID           string        `json:"problemId,omitempty"`
	CanaryCount         int           `json:"canaryCount"`
	LastCanaryAt        int64         `json:"lastCanaryAt,omitempty"`
}

// ClassifyRunOutcome maps a terminal run status and diagnostic message to a
// registered cause and optional preparation check name.
func ClassifyRunOutcome(status, detail string) (cause string, checkName string) {
	if status == "succeeded" {
		return RunOutcomeSuccess, ""
	}
	lower := strings.ToLower(detail)
	switch {
	case strings.Contains(lower, "preparation failed"):
		check := strings.TrimSpace(strings.TrimPrefix(lower, "preparation failed:"))
		if idx := strings.Index(check, ":"); idx > 0 {
			check = strings.TrimSpace(check[:idx])
		}
		return RunOutcomePreparationFailed, check
	case strings.Contains(lower, "read-only") ||
		strings.Contains(lower, "unreachable git directory") ||
		strings.Contains(lower, "cannot write") ||
		strings.Contains(lower, "permission denied"):
		return RunOutcomeWorktreeUnwritable, ""
	case strings.Contains(lower, "forge") ||
		strings.Contains(lower, "could not resolve host") ||
		strings.Contains(lower, "connection refused") && strings.Contains(lower, "git"):
		return RunOutcomeForgeUnreachable, ""
	case strings.Contains(lower, "login") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "authentication") ||
		strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "expired"):
		return RunOutcomeLoginRejected, ""
	case strings.Contains(lower, "quota") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "429") ||
		strings.Contains(lower, "insufficient_quota"):
		return RunOutcomeQuotaRejected, ""
	case strings.Contains(lower, "exited ") ||
		strings.Contains(lower, "crashed") ||
		strings.Contains(lower, "signal:") ||
		strings.Contains(lower, "panic:"):
		return RunOutcomeHarnessCrashed, ""
	default:
		return RunOutcomeUnknown, ""
	}
}

// IsDeterministicCause reports whether a cause is deterministic and should
// count toward marking a (host, agentKind, account) combination not ready.
func IsDeterministicCause(cause string) bool {
	switch cause {
	case RunOutcomePreparationFailed,
		RunOutcomeWorktreeUnwritable,
		RunOutcomeForgeUnreachable,
		RunOutcomeLoginRejected,
		RunOutcomeQuotaRejected,
		RunOutcomeHarnessCrashed:
		return true
	default:
		return false
	}
}

// RequiresCanaryProof reports whether a harness grants write access inside
// the turn (Antigravity over ACP) and therefore requires a canary run as proof
// that the combination works again.
func RequiresCanaryProof(agentKind string) bool {
	return strings.EqualFold(strings.TrimSpace(agentKind), "antigravity")
}

// CombinationTracker maintains in-memory readiness state for (host, agentKind, account)
// combinations. Safe for concurrent use.
type CombinationTracker struct {
	mu    sync.RWMutex
	items map[RunOutcomeKey]*CombinationReadiness
}

func NewCombinationTracker() *CombinationTracker {
	return &CombinationTracker{
		items: make(map[RunOutcomeKey]*CombinationReadiness),
	}
}

var defaultCombinationTracker = NewCombinationTracker()

// RecordOutcome updates the combination's readiness state and returns:
// - markedNotReady: true if this outcome caused the combination to become not ready
// - problemTitle: non-empty when a Problem should be opened for this combination
func (t *CombinationTracker) RecordOutcome(rec RunOutcomeRecord, now int64) (markedNotReady bool, problemTitle string) {
	key := RunOutcomeKey{Host: rec.Host, AgentKind: rec.AgentKind, Account: rec.Account}
	t.mu.Lock()
	defer t.mu.Unlock()

	c, ok := t.items[key]
	if !ok {
		c = &CombinationReadiness{
			Key:   key,
			Works: WorksUnknown,
		}
		t.items[key] = c
	}

	if rec.IsCanary {
		c.CanaryCount++
		c.LastCanaryAt = now
	}

	if rec.Cause == RunOutcomeSuccess {
		// For harnesses that grant write access inside the turn (Antigravity over ACP),
		// only a canary run clears a not-ready mark.
		if c.NotReady && RequiresCanaryProof(rec.AgentKind) && !rec.IsCanary {
			return false, ""
		}
		c.Works = WorksYes
		c.Why = ""
		c.LastCause = ""
		c.LastCheck = ""
		c.ConsecutiveFailures = 0
		c.NotReady = false
		c.ProblemID = ""
		return false, ""
	}

	if !IsDeterministicCause(rec.Cause) {
		return false, ""
	}

	if c.LastCause == rec.Cause {
		c.ConsecutiveFailures++
	} else {
		c.LastCause = rec.Cause
		c.LastCheck = rec.CheckName
		c.ConsecutiveFailures = 1
	}

	if c.ConsecutiveFailures >= consecutiveFailureThreshold && !c.NotReady {
		c.NotReady = true
		c.Works = WorksNo
		c.Why = rec.Cause
		if rec.CheckName != "" {
			c.Why = rec.Cause + ": " + rec.CheckName
		}
		title := fmt.Sprintf("%s on %s (%s/%s)", rec.Cause, rec.Host, rec.AgentKind, rec.Account)
		return true, title
	}
	return false, ""
}

// Get returns a copy of the readiness state for a combination.
func (t *CombinationTracker) Get(key RunOutcomeKey) CombinationReadiness {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c, ok := t.items[key]; ok {
		return *c
	}
	return CombinationReadiness{Key: key, Works: WorksUnknown}
}

// IsRefused reports whether placement should refuse this combination as not ready.
func (t *CombinationTracker) IsRefused(key RunOutcomeKey) (bool, string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c, ok := t.items[key]; ok && c.NotReady {
		return true, "combination not ready: " + c.Why
	}
	return false, ""
}

// ShouldRequeuePreparationFailure reports whether a failed preparation check
// should return the task's run to the queue for another candidate instead of
// failing the task, given the number of preparation requeues already attempted.
func ShouldRequeuePreparationFailure(requeueCount int) bool {
	return requeueCount < maxPreparationRequeues
}
