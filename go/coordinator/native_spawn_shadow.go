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
func decideNativeSpawn(trigger, generation, prior string, e2big bool) string {
	switch {
	case trigger == "":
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

func observeNativeSpawn(q *Request, e *agentExecution, c *agentCommand, b *contract.Receipt) error {
	if c.Kind != string(contract.CommandKindStart) || c.Status == string(contract.ReceiptStatusStarted) || e.NativeSpawn != nil {
		return nil
	}
	report := *b.NativeSpawn
	e2big := report.Errno != nil && *report.Errno == contract.NativeSpawnErrnoE2BIG
	failed := b.Status == contract.ReceiptStatusFailed && e2big
	started := b.Status == contract.ReceiptStatusStarted && report.Errno == nil
	if report.Stage != contract.NativeSpawnStageNativeProcessSpawn || !(failed || started) {
		return nil
	}
	p := agentView[contract.StartPayload](c.Payload)
	if p.ObserveNativeSpawn == nil || started && (!*p.ObserveNativeSpawn || e.LaunchTriggerID == "") {
		return nil
	}
	generation := spawnGeneration(report.Generation)
	report.Generation = strPtr(generation)
	var prior string
	if e.LaunchTriggerID != "" && generation != "" {
		var err error
		prior, err = q.db().NativeSpawnFirstFailure(q.ctx(), db.NativeSpawnFirstFailureParams{
			ProjectID: e.ProjectID, TriggerID: e.LaunchTriggerID, HostID: b.HostId, Generation: generation,
		})
		if err != nil {
			return err
		}
	}
	decision := decideNativeSpawn(e.LaunchTriggerID, generation, prior, failed)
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
	return nil
}
