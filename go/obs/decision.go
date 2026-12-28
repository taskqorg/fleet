package obs

import (
	"context"
	"errors"
	"net/http"
	"strconv"
)

type DecisionOutcome string
type DecisionReason string

const (
	DecisionOK        DecisionOutcome = "ok"
	DecisionRefused   DecisionOutcome = "refused"
	DecisionError     DecisionOutcome = "error"
	DecisionCancelled DecisionOutcome = "cancelled"
	DecisionUnknown   DecisionOutcome = "unknown"

	ReasonNone        DecisionReason = "none"
	ReasonParameters  DecisionReason = "parameters"
	ReasonPermission  DecisionReason = "permission"
	ReasonConflict    DecisionReason = "conflict"
	ReasonCancelled   DecisionReason = "cancelled"
	ReasonTimeout     DecisionReason = "timeout"
	ReasonUnavailable DecisionReason = "unavailable"
	ReasonUnknown     DecisionReason = "unknown"

	DecisionVersion     = 1
	decisionPrefix      = "fleet.decision."
	decisionVersionAttr = decisionPrefix + "version"
	decisionOutcomeAttr = decisionPrefix + "outcome"
	decisionReasonAttr  = decisionPrefix + "reason"
)

type Decision struct {
	Version int             `json:"version"`
	Outcome DecisionOutcome `json:"outcome"`
	Reason  DecisionReason  `json:"reason"`
}

func NewDecision(outcome DecisionOutcome, reason DecisionReason) Decision {
	return Decision{Version: DecisionVersion, Outcome: outcome, Reason: reason}
}

// HTTPDecision describes what the status and observed error establish. A 404
// can conceal a scope refusal, so it carries no specific reason.
func HTTPDecision(status int, err error) Decision {
	if errors.Is(err, context.Canceled) {
		return NewDecision(DecisionCancelled, ReasonCancelled)
	}
	if err != nil {
		switch Classify(err) {
		case "timeout":
			return NewDecision(DecisionError, ReasonTimeout)
		case "network":
			return NewDecision(DecisionUnknown, ReasonUnavailable)
		}
	}
	switch status {
	case 400, 405, 413, 415, 422:
		return NewDecision(DecisionRefused, ReasonParameters)
	case 401, 403:
		return NewDecision(DecisionRefused, ReasonPermission)
	case 409, 423:
		return NewDecision(DecisionRefused, ReasonConflict)
	case 408, 504:
		return NewDecision(DecisionError, ReasonTimeout)
	case 429, 503:
		return NewDecision(DecisionError, ReasonUnavailable)
	case 499:
		return NewDecision(DecisionCancelled, ReasonCancelled)
	}
	switch {
	case status >= 500:
		return NewDecision(DecisionError, ReasonUnknown)
	case status >= 400:
		return NewDecision(DecisionRefused, ReasonUnknown)
	case status >= 200:
		return NewDecision(DecisionOK, ReasonNone)
	default:
		return NewDecision(DecisionUnknown, ReasonUnknown)
	}
}

func (s *Span) RecordDecision(d Decision) {
	if s != nil {
		s.Set(decisionVersionAttr, strconv.Itoa(d.Version))
		s.Set(decisionOutcomeAttr, string(d.Outcome))
		s.Set(decisionReasonAttr, string(d.Reason))
	}
}

// MarkDecision records a protocol decision which the outer status alone cannot describe.
func MarkDecision(w http.ResponseWriter, d Decision) {
	if r := findRecorder(w); r != nil {
		r.decision = d
	}
}

// Hosts ship spans over a protocol boundary. Unrecognized decision fields and
// incomplete or unsupported classifications carry no decision evidence.
func validDecisionAttrs(attrs map[string]string) bool {
	if attrs[decisionVersionAttr] != strconv.Itoa(DecisionVersion) {
		return false
	}
	switch DecisionOutcome(attrs[decisionOutcomeAttr]) {
	case DecisionOK, DecisionRefused, DecisionError, DecisionCancelled, DecisionUnknown:
	default:
		return false
	}
	switch DecisionReason(attrs[decisionReasonAttr]) {
	case ReasonNone, ReasonParameters, ReasonPermission, ReasonConflict, ReasonCancelled, ReasonTimeout, ReasonUnavailable, ReasonUnknown:
		return true
	default:
		return false
	}
}
