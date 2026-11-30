package main

import (
	"context"
	"encoding/hex"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

type nativeSpawnObservation struct {
	contract.NativeSpawnEvidence
	CommandID        string `json:"commandId"`
	ObservedAt       int64  `json:"observedAt"`
	Decision         string `json:"decision"`
	PriorExecutionID string `json:"priorExecutionId,omitempty"`
}

// decideNativeSpawn is an observation of an already settled spawn, with no admission or retry authority.
func decideNativeSpawn(scoped bool, generation, prior string, e2big bool) string {
	switch {
	case !scoped:
		return "unscoped"
	case generation == "":
		return "unknown_generation"
	case prior != "" && e2big:
		return "would_hold_failed"
	case prior != "":
		return "would_hold_started"
	case e2big:
		return "first_failure"
	default:
		return "no_matching_failure"
	}
}

func spawnGeneration(v *string) string {
	s := deref(v)
	if len(s) != 64 || strings.ToLower(s) != s {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func observeNativeSpawn(q *Request, e *agentExecution, c *agentCommand, b *contract.Receipt) {
	if c.Kind != string(contract.CommandKindStart) || c.Status == string(contract.ReceiptStatusStarted) || e.NativeSpawn != nil {
		return
	}
	report := *b.NativeSpawn
	e2big := report.Errno != nil && *report.Errno == contract.NativeSpawnErrnoE2BIG
	failed := b.Status == contract.ReceiptStatusFailed && e2big
	started := b.Status == contract.ReceiptStatusStarted && report.Errno == nil
	if report.Stage != contract.NativeSpawnStageNativeProcessSpawn || !(failed || started) {
		return
	}
	scoped := e.LaunchTriggerID != "" && e.SessionID != ""
	p := agentView[contract.StartPayload](c.Payload)
	if p.ObserveNativeSpawn == nil || started && (!*p.ObserveNativeSpawn || !scoped) {
		return
	}
	generation := spawnGeneration(report.Generation)
	report.Generation = strPtr(generation)
	var prior string
	var lookupErr error
	if scoped && generation != "" {
		prior, lookupErr = lookupNativeSpawnFirstFailure(q, db.NativeSpawnFirstFailureParams{
			ProjectID: e.ProjectID, TriggerID: e.LaunchTriggerID, SessionID: e.SessionID, HostID: b.HostId, Generation: generation,
		})
	}
	decision := decideNativeSpawn(scoped, generation, prior, failed)
	if lookupErr != nil {
		decision, prior = "unknown_lookup", ""
	}
	e.NativeSpawn = &nativeSpawnObservation{NativeSpawnEvidence: report, CommandID: c.ID,
		ObservedAt: nowMs(), Decision: decision, PriorExecutionID: prior}
	errno := ""
	if e2big {
		errno = string(contract.NativeSpawnErrnoE2BIG)
	}
	harness := "other"
	switch deref(p.Harness) {
	case "codex", "claude", "antigravity":
		harness = *p.Harness
	}
	afterCommit(q, func() {
		ctx := obs.WithRemote(context.Background(), deref(c.Traceparent))
		ctx = obs.WithRun(ctx, obs.Run{ExecutionID: e.ID, ProjectID: e.ProjectID})
		_, span := obs.Start(ctx, "launch.shadow", obs.KindInternal)
		span.Set("fleet.stage", string(report.Stage))
		span.Set("fleet.errno", errno)
		span.Set("fleet.harness", harness)
		span.Set("fleet.decision", decision)
		span.End(nil)
	})
}

// PostgreSQL statement errors abort the current transaction level. Keep a shadow lookup error inside a savepoint
// so the receipt can still settle. Connection loss or request cancellation can already fail the enclosing write.
func lookupNativeSpawnFirstFailure(q *Request, scope db.NativeSpawnFirstFailureParams) (string, error) {
	if err := exec(q, "SAVEPOINT native_spawn_lookup"); err != nil {
		return "", err
	}
	prior, err := q.db().NativeSpawnFirstFailure(q.ctx(), scope)
	if err != nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT native_spawn_lookup"); rollbackErr != nil {
			return "", rollbackErr
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT native_spawn_lookup"); releaseErr != nil {
		return "", releaseErr
	}
	return prior, err
}
