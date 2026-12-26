package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	agentLivenessSource = "agent-liveness"
	nativeInactivity    = "native_inactivity"
	attemptProbeSource  = "executor-attempt-observation"
	attemptProbeSilence = 2 * time.Minute
	attemptProbeEvery   = time.Minute
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, attemptProbeSource, attemptProbeEvery, func(ctx context.Context) error {
			return observeIncompleteAttempts(ctx, a, time.Now())
		})
		interval := envMs("FLEET_NATIVE_INACTIVITY_MS", int(time.Hour/time.Millisecond))
		if interval > 0 {
			every(ctx, agentLivenessSource, max(time.Millisecond, min(time.Minute, interval/4)), func(ctx context.Context) error {
				return interruptSilentTurns(ctx, a, time.Now(), interval)
			})
		}
	})
}

type livenessProblemData struct {
	ExecutionID string   `json:"executionId"`
	BotID       string   `json:"affectedBotId,omitempty"`
	Problem     string   `json:"normalizedProblem,omitempty"`
	LaunchIDs   []string `json:"launchIds,omitempty"`
}

func interruptSilentTurns(ctx context.Context, a *App, now time.Time, interval time.Duration) error {
	cutoff := now.Add(-interval)
	args := db.SilentNativeTurnsParams{Cutoff: tsOf(&cutoff)}
	var candidates []db.SilentNativeTurnsRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		candidates, err = q.db().SilentNativeTurns(q.ctx(), args)
		return err
	}); err != nil {
		return err
	}
	var errs error
	for _, candidate := range candidates {
		args.ID = &candidate.ID
		err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH, "execution:" + candidate.ID}, func(q *Request) error {
			if err := lockExecutionTask(q, candidate.ID); err != nil {
				return err
			}
			if err := q.db().DispExecLock(q.ctx(), candidate.ID); err != nil {
				return err
			}
			// Event ingestion holds the same execution lock. Progress and terminal receipts win a stale scan.
			still, err := q.db().SilentNativeTurns(q.ctx(), args)
			if err != nil || len(still) == 0 {
				return err
			}
			run := still[0]
			if _, err := requestExecutionStopWithPolicy(q, run.ID, false, nativeInactivity); err != nil {
				return err
			}
			return problemRaise(q, agentLivenessSource, Problem{
				Cause:     "problem:agent-inactivity:" + run.ID,
				Text:      fmt.Sprintf("Agent run %s had no native event for %s. Fleet requested a stop.", run.ID, interval),
				Rule:      nativeInactivity,
				ProjectID: run.ProjectID,
				Data:      livenessProblemData{ExecutionID: run.ID, BotID: run.BotID},
			})
		})
		errs = errors.Join(errs, err)
	}
	return errs
}

func attemptProbeTargets(q *Request, host string, now time.Time) ([]contract.AttemptProbeTarget, error) {
	cutoff := now.Add(-attemptProbeSilence)
	var targets []contract.AttemptProbeTarget
	err := q.app.store.Read(q.ctx(), nil, func(r *Request) error {
		rows, err := r.db().SilentNativeTurns(r.ctx(), db.SilentNativeTurnsParams{
			Cutoff: tsOf(&cutoff), HostID: &host, MissingList: true,
		})
		for _, row := range rows {
			targets = append(targets, contract.AttemptProbeTarget{ExecutionId: row.ID, CommandId: row.CommandID})
		}
		return err
	})
	return targets, err
}

func observeIncompleteAttempts(ctx context.Context, a *App, now time.Time) error {
	cutoff := now.Add(-attemptProbeSilence)
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		rows, err := q.db().SilentNativeTurns(q.ctx(), db.SilentNativeTurnsParams{
			Cutoff: tsOf(&cutoff), MissingList: true,
		})
		if err != nil {
			return err
		}
		var problems []Problem
		for _, run := range rows {
			detail := "No conclusive attempt probe. Check the executor journal reader and worker evidence."
			switch contract.AttemptProbeState(run.ProbeState) {
			case contract.AttemptProbeStateWorkerPresent:
				detail = "The worker lock is held. Check worker progress and command-loop stalls on the executor."
			case contract.AttemptProbeStateWorkerAbsent:
				detail = "The worker lock is free. Check owned processes and reconcile the retained launch on the executor."
			case contract.AttemptProbeStateDeliveryPending:
				detail = "The executor reports a worker exit or undelivered work. Check journal import and receipt delivery for this attempt."
			case contract.AttemptProbeStateJournalUnavailable:
				detail = "The executor could not read the attempt journal. Check SQLite and executor resource pressure."
			case contract.AttemptProbeStateSettled:
				detail = "The executor reports confirmed local cleanup and no undelivered work. Check coordinator receipt reconciliation."
			}
			problems = append(problems, Problem{
				Cause:     "problem:executor-attempt-observation:" + run.ID,
				ProjectID: run.ProjectID, Rule: attemptProbeSource, RefreshText: true, RefreshData: true,
				Text: fmt.Sprintf("Executor %s did not report an active execution list and run %s has no recent progress. %s Fleet checks again within one minute.", run.HostID, run.ID, detail),
				Data: map[string]any{
					"executionId": run.ID, "hostId": run.HostID, "probeState": firstString(run.ProbeState, "unknown"),
					"lastHeartbeatAt": run.LastSeenAt, "lastCommandPollAt": pollEvidenceTime(run.LastCommandPollAt),
					"lastActivityListAt": pollEvidenceTime(run.LastActivityListAt), "nextCheckAt": now.Add(attemptProbeEvery).UTC(),
				},
			})
		}
		return problemsSync(q, attemptProbeSource, problems)
	})
}

func pollEvidenceTime(value string) *time.Time {
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms <= 0 {
		return nil
	}
	return new(time.UnixMilli(ms).UTC())
}

func botLaunchCause(bot string) string { return "problem:bot-launch:" + bot }

// These are the event types that may prove launch. SQL checks the persisted payload for actual work.
var nativeLaunchWork = []string{"assistant", "item.completed", "turn.completed", "acp.update"}

func confirmedBotLaunchFailure(q *Request, executionID string) error {
	e, err := q.db().ExecutionByID(q.ctx(), executionID)
	if err != nil || e.BotID == nil || e.Observation != db.ObservationConfirmed {
		return err
	}
	problem := workProblem(deref(e.Problem))
	if problem == "no problem recorded" || strings.HasPrefix(problem, "unknown:") {
		return nil
	}
	if proven, err := q.db().HasNativeLaunchWork(q.ctx(), &executionID); err != nil || proven {
		return err
	}
	bot, err := q.db().BotLaunchOwner(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	cause := botLaunchCause(bot)
	if open, err := q.db().ProblemIsOpen(q.ctx(), cause); err != nil || open {
		return err
	}
	rows, err := q.db().BotRecentLaunches(q.ctx(), db.BotRecentLaunchesParams{BotID: bot, Cause: cause})
	if err != nil || len(rows) < 2 {
		return err
	}
	if rows[0].ID != executionID && rows[1].ID != executionID {
		return nil
	}
	if problem != workProblem(rows[0].Problem) || problem != workProblem(rows[1].Problem) {
		return nil
	}
	return problemRaise(q, agentLivenessSource, Problem{
		Cause: cause, Rule: "repeated_bot_launch_failure", ProjectID: deref(e.ProjectID),
		Text: "Two consecutive bot launches failed with the same problem. Fleet suppressed the bot's own failure wakes. " + problem,
		Data: livenessProblemData{ExecutionID: executionID, BotID: bot, Problem: problem, LaunchIDs: []string{rows[0].ID, rows[1].ID}},
	})
}

// firstBotLaunchWork returns a cause to clear after the batch is saved. A later record from an already working
// turn must not clear an episode opened by a different launch in another conversation.
func firstBotLaunchWork(q *Request, executionID string) (string, error) {
	hasWork, err := q.db().HasNativeLaunchWork(q.ctx(), &executionID)
	if err != nil || hasWork {
		return "", err
	}
	bot, err := q.db().BotLaunchOwner(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return botLaunchCause(bot), nil
}

func clearObservedBotLaunch(q *Request, executionID, cause string, late bool) error {
	proven, err := q.db().HasNativeLaunchWork(q.ctx(), &executionID)
	if err != nil || !proven {
		return err
	}
	if late {
		gate, err := q.db().ProblemOpenGet(q.ctx(), cause)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var data livenessProblemData
		if err := json.Unmarshal(gate.Data, &data); err != nil || !slices.Contains(data.LaunchIDs, executionID) {
			return err
		}
	}
	return problemsCloseOf(q, db.ProblemsOpenOfParams{Causes: []string{cause}}, "A later run of the bot did work.")
}

func suppressedBotFailures(q *Request, bot string, ids []string) ([]string, error) {
	return unscoped(q, func() ([]string, error) {
		return q.db().BotSuppressedFailures(q.ctx(), db.BotSuppressedFailuresParams{
			BotID: bot, Ids: ids, Cause: botLaunchCause(bot),
		})
	})
}

// The trigger's generated execution change lines carry the exact execution IDs. Compare recorded ownership rather
// than relying on the change's actor or session envelope, which can be absent on an execution state transition.
func botFailureOnlyWake(q *Request, bot string, lines []string) (bool, error) {
	if bot == "" || len(lines) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		start, ok := strings.CutPrefix(line, "execution ")
		id, signal, found := strings.Cut(start, " ")
		if !ok || !found || id == "" || signal != "failed" {
			return false, nil
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	suppressed, err := suppressedBotFailures(q, bot, ids)
	return len(suppressed) == len(ids), err
}

func triggerSuppressedFailures(q *Request, bot string, page []change) (map[string]bool, error) {
	if bot == "" {
		return nil, nil
	}
	var ids []string
	for _, c := range page {
		if c.Kind == "execution" && (c.ExecutionWatchSignal == nil || *c.ExecutionWatchSignal == "failed") {
			ids = append(ids, c.Id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := suppressedBotFailures(q, bot, ids)
	if err != nil {
		return nil, err
	}
	blocked := make(map[string]bool, len(rows))
	for _, id := range rows {
		blocked[id] = true
	}
	return blocked, nil
}

func queuedBotFailureWake(q *Request, m agentQueued) (bool, error) {
	prefix := "trigger:" + m.TriggerID + ":"
	key, rightTrigger := strings.CutPrefix(m.RequestID, prefix)
	slot, subject, grouped := strings.Cut(key, ":")
	// Only automatic change wakes carry a subject after their numeric or daily slot.
	if m.Source != "trigger" || m.TriggerID == "" || !rightTrigger || !grouped || slot == "run" || subject == "" {
		return false, nil
	}
	// Bot triggers put their generated line first. Session triggers append it after the configured text.
	first, _, _ := strings.Cut(m.Text, "\n")
	last := m.Text[strings.LastIndex(m.Text, "\n")+1:]
	head := first
	if !strings.Contains(first, " changes in project ") {
		head = last
	}
	before, changes, ok := strings.Cut(head, ": execution ")
	if !ok || !strings.HasPrefix(before, "Fleet: ") ||
		!strings.Contains(before, " changes in ") {
		return false, nil
	}
	bot, err := unscoped(q, func() (string, error) { return q.db().SessionBotID(q.ctx(), m.SessionID) })
	if err != nil {
		return false, err
	}
	return botFailureOnlyWake(q, bot, strings.Split("execution "+changes, "; "))
}
