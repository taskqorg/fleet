package main

import (
	"errors"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const pmRolloverStrategy = "pm_rollover"

// Dispatch holds the conversation lock and stores the handoff, reset and next command together.
func stagePMRollover(q *Request, e *dispatchExecution, s *dispatchSession, d dispatchSpec, profileID string, settings rawObject) error {
	if deref(s.NativeSessionID) == "" || e.FreshContext {
		return nil
	}
	project := deref(d.ProjectID)
	pm := deref(s.Role) == "pm" || profileID == "pm"
	if !pm && deref(s.BotID) != "" && profileID != "" {
		pm = profileID == presetSettingsOf(settings).Roles["pm"]
	}
	if !pm {
		return nil
	}
	seq, err := q.db().PMRolloverBoundary(q.ctx(), db.PMRolloverBoundaryParams{
		ExecutionID: e.ID, SessionID: s.ID, SinceSeq: s.PMRolloverSeq,
		TurnLimit: envInt64("FLEET_PM_ROLLOVER_TURNS", 100), InputLimit: envInt64("FLEET_PM_ROLLOVER_INPUT_TOKENS", 0),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	turns, err := transcriptRecent(q, s.ID, project, e.ID)
	if err != nil {
		return err
	}
	to := agentSession{ID: s.ID, AgentConfig: s.AgentConfig, Account: deref(s.Account), ProjectID: project,
		WorkingDirectory: deref(d.WorkingDirectory), WorkspaceKey: deref(d.WorkspaceKey)}
	inherited, err := forkHandoffSnapshot(q, s.ID, project, agentView[agentForkOf](s.rest["forkOf"]))
	if err != nil {
		return err
	}
	var snapshots []*agentHandoff
	if inherited != nil {
		snapshots = append(snapshots, inherited)
	}
	source := "session " + s.ID
	if last := deref(d.Last); last != "" && last != deref(e.HostID) {
		source += " on host " + last + " (pushed work and retained results carry over)"
	}
	// Write a rollover packet even when the conversation has yet to run in the selected project.
	h, err := makeHandoff(q, &to, turns, pmRolloverStrategy, source, snapshots...)
	if err != nil {
		return err
	}
	if s.PendingHandoffID != "" {
		prior, err := handoffGet(q, s.PendingHandoffID)
		if err != nil {
			return err
		}
		prior.State = "superseded"
		if err := handoffPut(q, &prior); err != nil {
			return err
		}
	}
	s.NativeSessionID, s.ForkNativeSessionID = nil, ""
	delete(s.rest, "nativeSessionId")
	delete(s.rest, "forkNativeSessionId")
	delete(s.rest, "nativeSessions")
	s.PMRolloverSeq, s.PendingHandoffID = seq, h.ID
	return dispatchSessionPut(q, s)
}
