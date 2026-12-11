package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const RunOutcomeSuccess = "success"

// WorksState represents the per-combination readiness state shown in balance_view.
const (
	WorksYes     = "yes"
	WorksNo      = "no"
	WorksUnknown = "unknown"
)

const (
	// maxPreparationRequeues bounds how many times a failed preparation check
	// returns a task's run to the queue for another candidate before failing the task.
	maxPreparationRequeues = 3

	// consecutiveFailureThreshold is the number of consecutive deterministic
	// failures with the same cause before marking a combination not ready.
	consecutiveFailureThreshold = 2
)

// RunOutcomeKey identifies a (host, agentKind, account, project) combination.
type RunOutcomeKey struct {
	Host      string `json:"host"`
	AgentKind string `json:"agentKind"`
	Account   string `json:"account"`
	Project   string `json:"project"`
}

func normalizeOutcomeKey(host, agentKind, account, project string) RunOutcomeKey {
	return RunOutcomeKey{
		Host:      strings.TrimSpace(host),
		AgentKind: strings.ToLower(strings.TrimSpace(agentKind)),
		Account:   strings.TrimSpace(account),
		Project:   strings.TrimSpace(project),
	}
}

// RunOutcomeRecord classifies how a single run ended.
type RunOutcomeRecord struct {
	Host       string             `json:"host"`
	AgentKind  string             `json:"agentKind"`
	Account    string             `json:"account"`
	Project    string             `json:"project"`
	Cause      string             `json:"cause"`
	CheckName  string             `json:"checkName,omitempty"`
	IsCanary   bool               `json:"isCanary,omitempty"`
	Connection string             `json:"connection,omitempty"`
	TokenID    string             `json:"tokenId,omitempty"`
	CallClass  contract.CallClass `json:"callClass,omitempty"`
}

// CombinationReadiness tracks the readiness and failure streak of one
// (host, agentKind, account, project) combination.
type CombinationReadiness struct {
	Key                 RunOutcomeKey      `json:"key"`
	Works               string             `json:"works"` // "yes", "no", "unknown"
	Why                 string             `json:"why,omitempty"`
	LastCause           string             `json:"lastCause,omitempty"`
	LastCheck           string             `json:"lastCheck,omitempty"`
	ConsecutiveFailures int                `json:"consecutiveFailures"`
	NotReady            bool               `json:"notReady"`
	ProblemID           string             `json:"problemId,omitempty"`
	LastConnection      string             `json:"lastConnection,omitempty"`
	LastTokenID         string             `json:"lastTokenId,omitempty"`
	LastCallClass       contract.CallClass `json:"lastCallClass,omitempty"`
	CanaryCount         int                `json:"canaryCount"`
	LastCanaryAt        int64              `json:"lastCanaryAt,omitempty"`
}

const readinessCheckPrefix = "preparation failed: readiness-check-failed: "

// ClassifyRunOutcome maps a terminal run status and structured cause code
// to a registered vocabulary.json cause ID and optional readiness check name.
func ClassifyRunOutcome(status, detail string) (cause string, checkName string) {
	if status == "succeeded" {
		return RunOutcomeSuccess, ""
	}
	f := contract.PlainCause(detail, detail)
	if f == nil {
		return "other", ""
	}
	if strings.HasPrefix(detail, readinessCheckPrefix) {
		rest := strings.TrimPrefix(detail, readinessCheckPrefix)
		if idx := strings.Index(rest, ":"); idx > 0 {
			checkName = strings.TrimSpace(rest[:idx])
		} else {
			checkName = strings.TrimSpace(rest)
		}
	}
	return f.Cause, checkName
}

// IsDeterministicCause reports whether a vocabulary.json cause ID is a
// deterministic per-combination host/environment/login failure.
func IsDeterministicCause(cause string) bool {
	switch cause {
	case "host-checkout",
		"host-remote",
		"host-not-ready",
		"host-files",
		"host-login",
		"preparation":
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

// CombinationTracker maintains readiness state for (host, agentKind, account, project)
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

// ingestRunOutcome records the terminal outcome of an agent run into defaultCombinationTracker.
func ingestRunOutcome(q *Request, e db.Execution) error {
	if e.Kind != db.ExecutionKindAgentRun || e.State != db.ExecutionStateSucceeded && e.State != db.ExecutionStateFailed {
		return nil
	}
	status := "failed"
	if e.State == db.ExecutionStateSucceeded {
		status = "succeeded"
	}
	cause, check := ClassifyRunOutcome(status, deref(e.Problem))
	data := rawObject(recOf(json.RawMessage(e.Data)))
	var class contract.CallClass
	code := data.text("errorCode")
	if code == "" {
		prefix, rest, _ := strings.Cut(deref(e.Problem), ":")
		if prefix == "step" || prefix == "infra" || prefix == "unknown" {
			code, _, _ = strings.Cut(strings.TrimSpace(rest), ":")
		}
	}
	if status == "failed" && !IsDeterministicCause(cause) && data.text("connection") == "" {
		child, err := q.db().RunFailedGatewayCall(q.ctx(), db.RunFailedGatewayCallParams{RunID: e.ID, Code: code})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			data = rawObject(recOf(json.RawMessage(child)))
			code = data.text("errorCode")
		}
	}
	if code != "" {
		version, _ := jsonAs[int64](data["callFailureClasses"])
		class = contract.RecordedCallClass(code, version)
	}
	rec := RunOutcomeRecord{
		Host:       deref(e.HostID),
		AgentKind:  deref(e.Harness),
		Account:    deref(e.AccountID),
		Project:    deref(e.ProjectID),
		Cause:      cause,
		CheckName:  check,
		Connection: data.text("connection"), TokenID: data.text("tokenId"), CallClass: class,
	}
	afterCommit(q, func() { defaultCombinationTracker.RecordOutcome(rec, nowMs()) })
	return nil
}

// RecordOutcome updates the combination's readiness state and returns:
// - markedNotReady: true if this outcome caused the combination to become not ready
// - problemTitle: non-empty when a Problem should be opened for this combination
func (t *CombinationTracker) RecordOutcome(rec RunOutcomeRecord, now int64) (markedNotReady bool, problemTitle string) {
	key := normalizeOutcomeKey(rec.Host, rec.AgentKind, rec.Account, rec.Project)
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

	c.LastConnection, c.LastTokenID, c.LastCallClass = rec.Connection, rec.TokenID, rec.CallClass
	if rec.Cause == RunOutcomeSuccess {
		if rec.IsCanary {
			c.CanaryCount++
			c.LastCanaryAt = now
		}
		// For harnesses that grant write access inside the turn (Antigravity over ACP),
		// only a canary run clears a not-ready mark.
		if c.NotReady && RequiresCanaryProof(key.AgentKind) && !rec.IsCanary {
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

	if rec.CallClass != "" && rec.CallClass != contract.CallUnknown || !IsDeterministicCause(rec.Cause) {
		// Non-deterministic outcomes reset the consecutive deterministic failure streak.
		c.LastCause = ""
		c.LastCheck = ""
		c.ConsecutiveFailures = 0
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
		title := fmt.Sprintf("%s on %s (%s/%s/%s)", rec.Cause, key.Host, key.AgentKind, key.Account, key.Project)
		return true, title
	}
	return false, ""
}

// Get returns a copy of the readiness state for a combination.
func (t *CombinationTracker) Get(key RunOutcomeKey) CombinationReadiness {
	norm := normalizeOutcomeKey(key.Host, key.AgentKind, key.Account, key.Project)
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c, ok := t.items[norm]; ok {
		return *c
	}
	return CombinationReadiness{Key: norm, Works: WorksUnknown}
}

// IsRefused reports whether placement should refuse this combination as not ready.
func (t *CombinationTracker) IsRefused(key RunOutcomeKey) (bool, string) {
	norm := normalizeOutcomeKey(key.Host, key.AgentKind, key.Account, key.Project)
	t.mu.RLock()
	defer t.mu.RUnlock()
	if c, ok := t.items[norm]; ok && c.NotReady {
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
