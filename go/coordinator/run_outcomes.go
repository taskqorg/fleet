package main

import (
	"errors"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const RunOutcomeSuccess = "success"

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
	if class := runGatewayErrorClass(detail); class != contract.CallUnknown && f.Cause != "provider-limit" {
		return "connection-" + string(class), ""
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

func runGatewayErrorClass(detail string) contract.CallClass {
	code := detail
	switch prefix, rest, ok := strings.Cut(detail, ":"); {
	case ok && (prefix == "step" || prefix == "infra" || prefix == "unknown" || prefix == "turn.failed"):
		code = strings.TrimSpace(rest)
	case ok && prefix == "connection":
		_, code, _ = strings.Cut(rest, ":")
	}
	return contract.CallErrorClass(code)
}

// ingestRunOutcome observes the route of an ended agent run and stores the gateway failure a failed one is attributed to.
func ingestRunOutcome(q *Request, e db.Execution) error {
	if e.Kind != db.ExecutionKindAgentRun {
		return nil
	}
	if err := routeObserveRun(q, e); err != nil {
		return err
	}
	if e.State != db.ExecutionStateFailed || runGatewayErrorClass(deref(e.Problem)) == contract.CallUnknown {
		return nil
	}
	if _, err := q.db().RunAttributeGatewayFailure(q.ctx(), e.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}
