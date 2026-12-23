package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func wakeFixedProblems(q *Request, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	inserted, err := q.db().TaskProblemWake(q.ctx(), ids)
	if err != nil || len(inserted) == 0 {
		return err
	}
	return kitNotify(q, taskWakeQueue)
}

func linkedProblemLandings(q *Request, projects []string, candidates []deliveryMergedPR) ([]db.TaskLandedProblemsRow, error) {
	var fixes []string
	var at []pgtype.Timestamptz
	for _, pr := range candidates {
		landedAt, err := time.Parse(time.RFC3339, pr.DeliveredAt)
		if pr.Delivered && pr.URL != "" && err == nil {
			fixes = append(fixes, pr.URL)
			at = append(at, tsOf(&landedAt))
		}
	}
	if len(projects) == 0 || len(fixes) == 0 {
		return nil, nil
	}
	return q.db().TaskLandedProblems(q.ctx(), db.TaskLandedProblemsParams{ProjectIds: projects, Fixes: fixes, LandingTimes: at})
}

func wakeLandedProblemFixes(q *Request, projects []string, candidates []deliveryMergedPR) error {
	rows, err := linkedProblemLandings(q, projects, candidates)
	if err != nil {
		return err
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return wakeFixedProblems(q, ids)
}

func fanOutProblemWake(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	if w.CursorID == nil {
		if err := retireProblemTask(q, w.SourceID); err != nil {
			return "", time.Time{}, err
		}
	}
	ids, err := q.db().TaskProblemDependents(q.ctx(), db.TaskProblemDependentsParams{
		ProblemID: w.SourceID, AfterID: deref(w.CursorID), BatchSize: taskWakeCohort,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	for _, id := range ids {
		if err := q.db().TaskProblemDependentWake(q.ctx(), db.TaskProblemDependentWakeParams{WakeID: w.ID, TaskID: id}); err != nil {
			return "", time.Time{}, err
		}
	}
	if len(ids) > 0 {
		if err := kitNotify(q, taskWakeQueue); err != nil {
			return "", time.Time{}, err
		}
	}
	if len(ids) < taskWakeCohort {
		return "affected tasks scheduled", time.Time{}, nil
	}
	return "", now, q.db().TaskWakeAdvance(q.ctx(), db.TaskWakeAdvanceParams{ID: w.ID, CursorID: ptr(ids[len(ids)-1])})
}

func deliverProblemWake(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	id := deref(w.TaskID)
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return "", time.Time{}, err
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) || err == nil && !openTask[string(t.State)] {
		return "task closed", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if t.State == db.TaskStatePaused || t.HeldBy != nil {
		return "task paused or held", now.Add(time.Minute), nil
	}
	if scheduledAhead(t, now) {
		return "scheduled", *t.NotBefore, nil
	}
	p, err := q.db().ProblemGet(q.ctx(), w.SourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Problem unavailable", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if fmt.Sprintf("problem-task:%s:%d:%s", p.ID, p.Reopened, id) != w.ID {
		return "Problem occurrence superseded", time.Time{}, nil
	}
	if p.ProjectID != nil && deref(t.ProjectID) != *p.ProjectID {
		return "task project changed", time.Time{}, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	if refused, err := taskRetryRefused(q, t.ID, latest.ID); err != nil || refused {
		return "retry prerequisite", time.Time{}, err
	}
	if err := recoveryControlReady(q, t, latest, "problem_unblocked", "retry", true, false); err != nil {
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code == 409 {
			return conflict.Msg, now.Add(time.Minute), nil
		}
		return "", time.Time{}, err
	}
	// A newer turn that started after the resolution already has custody.
	if latest.StartedAt != nil && latest.StartedAt.After(w.CreatedAt) {
		return "superseded by newer work", time.Time{}, nil
	}
	code := problemCode(p.Seq)
	resolution := "confirmed the linked fix landed"
	if p.State == "closed" {
		resolution = "closed the Problem"
	}
	message := fmt.Sprintf("Fleet %s for %s, which your task report named. Read back the current state and continue the existing task. Leave uncertain external actions untouched until their outcome is confirmed.", resolution, code)
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	if e != nil {
		e.DirectedBy = deref(latest.DirectedBy)
	}
	blocked, err := taskRecoveryReplayBlocked(q, id, latest.SessionID)
	if err != nil {
		return "", time.Time{}, err
	}
	if !blocked && deref(latest.Problem) != "unknown:abandoned" {
		run, err := admitTaskContinuation(q, t, e, w.ID, message, fleetFor(q, fleetRecovery))
		var conflict *HTTPError
		if err == nil && run != nil {
			return "ordinary message admitted", time.Time{}, nil
		}
		if err == nil {
			return "conversation busy or owner input pending", now.Add(time.Minute), nil
		}
		if !errors.As(err, &conflict) || conflict.Code != 409 {
			return "", time.Time{}, err
		}
	}
	return "continuation needs duty recovery", time.Time{}, taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID), code+" cleared, but the task cannot safely continue automatically.", "problem_unblocked")
}

func auditTaskLiveness(ctx context.Context, a *App, now time.Time) error {
	cutoff := now.Add(-taskIdleInterval())
	args := db.TaskLivenessDueParams{IdleBefore: tsOf(&cutoff)}
	var ids []string
	var stages map[string]contract.DeliveryStage
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().TaskLivenessDue(q.ctx(), args)
		if err != nil {
			return err
		}
		stages, err = taskDeliveryActivity(q, ids)
		return err
	}); err != nil {
		return err
	}
	var failed error
	processed := 0
	for _, id := range ids {
		if deliveryInFlight(stages[id]) {
			continue
		}
		if processed == taskWakeCohort {
			break
		}
		processed++
		finishing := false
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			current, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{IdleBefore: tsOf(&cutoff), TaskID: &id})
			if err != nil || len(current) == 0 {
				return err
			}
			stages, err := taskDeliveryActivity(q, []string{id})
			if err != nil || deliveryInFlight(stages[id]) {
				return err
			}
			if pending, err := taskGitLabInstallationPending(q, id); err != nil || pending {
				return err
			}
			active, err := q.db().TaskCancelLinkedExecutions(q.ctx(), db.TaskCancelLinkedExecutionsParams{
				TaskID: &id, IdleBefore: tsOf(&cutoff),
			})
			if err != nil || len(active) != 0 {
				return err
			}
			t, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			if finishingOutside(t) {
				finishing = true
				return nil // the owner took the work outside Fleet: an idle task is expected
			}
			if hold, err := taskTakeoverHold(q, t); err != nil {
				return err
			} else if hold != nil {
				finishing = true // auditForgottenTakeovers watches it
				return nil
			}
			reason := "The task is idle with no execution, pending wake or human decision carrying its work."
			if t.State == db.TaskStateWaiting && (deref(t.WaitReason) == awaitingRecovery || deref(t.WaitReason) == awaitingResult) {
				problem, err := q.db().TaskRecoveryProblemFind(q.ctx(), t.ID)
				if err == nil {
					reason = problemCode(problem.Seq) + " · " + problem.Text
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if _, err := q.db().TaskBotAcceptance(q.ctx(), &id); err == nil {
				reason = "An acceptance offer remained addressed to a bot after the idle interval. Use problem_recover with offer to return the retained offer to people."
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if installed, err := installedDeliverySupersedesStall(q, id, latest.ID); err != nil || installed {
				return err
			}
			since := idleStallSince(t, latest, now.Sub(cutoff))
			return recordWorkStall(q, now, since, deref(t.ProjectID), firstString(deref(t.Code), t.Title), workStallEvidence{
				TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: latest.ID, Kind: "idle", Reason: reason,
			})
		}))
		if finishing {
			processed-- // a task finishing outside Fleet takes no slot, so it cannot starve an overdue task behind it
		}
	}
	return failed
}

func taskIdleInterval() time.Duration {
	return max(time.Millisecond, envMs("FLEET_TASK_LIVENESS_IDLE_MS", int(taskIdleLimit/time.Millisecond)))
}

func idleStallSince(t db.Task, latest db.TaskAcceptanceExecutionRow, idle time.Duration) time.Time {
	last := t.UpdatedAt
	if latest.EndedAt != nil && latest.EndedAt.After(last) {
		last = *latest.EndedAt
	}
	return last.Add(idle)
}

func deliveryInFlight(stage contract.DeliveryStage) bool {
	switch stage {
	case contract.DeliveryStagePrCi, contract.DeliveryStageMqWait,
		contract.DeliveryStageMqCi, contract.DeliveryStageReleasing, contract.DeliveryStageInstalling:
		return true
	}
	return false
}

// An idle open PR is pending delivery even though it is not making progress.
func taskDeliveryPending(stage contract.DeliveryStage) bool {
	return stage == contract.DeliveryStagePrOpen || deliveryInFlight(stage)
}

func returnBotAcceptance(q *Request, id string, project, holder *string, reason string) (bool, error) {
	n, err := q.db().TaskReturnBotAcceptance(q.ctx(), db.TaskReturnBotAcceptanceParams{ID: id, Holder: holder})
	if err != nil || n == 0 {
		return false, err
	}
	return true, audit(q, "question:"+id, "addressedTo", deref(holder), "people", auditExtra{ProjectID: project, Reason: reason})
}

func settleBotAcceptancePass(q *Request, executionID string) error {
	_, err := unscoped(q, func() (struct{}, error) {
		rows, err := q.db().TaskBotAcceptancesInPass(q.ctx(), executionID)
		if err != nil {
			return struct{}{}, err
		}
		for _, row := range rows {
			moved, err := returnBotAcceptance(q, row.ID, row.ProjectID, row.AddressedTo, "The bot pass ended without an acceptance answer.")
			if err != nil {
				return struct{}{}, err
			}
			if moved && row.TaskID != nil {
				if err := closeTaskRecoveryKind(q, *row.TaskID, "stalled"); err != nil {
					return struct{}{}, err
				}
			}
		}
		return struct{}{}, nil
	})
	return err
}
