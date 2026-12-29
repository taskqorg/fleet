package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// requiredReservationIntent is a prototype receipt for all project-bound
// reservation roles. It is not an acceptance proof or an upload completion.
type requiredReservationIntent struct {
	ArtifactID         string `json:"artifactId"`
	ExecutionID        string `json:"executionId"`
	ProjectID          string `json:"projectId"`
	Name               string `json:"name"`
	Hash               string `json:"hash"`
	Size               int64  `json:"size"`
	MediaType          string `json:"mediaType"`
	Scope              string `json:"scope"`
	Role               string `json:"role"`
	Required           bool   `json:"required"`
	DerivedFrom        string `json:"derivedFrom,omitempty"`
	PreviousArtifactID string `json:"previousArtifactId,omitempty"`
}

// registerRequiredReservationIntent stores an immutable idempotent receipt in
// the caller's transaction. Caller must authorize the host and execution and
// commit before any network call; this helper does not do either.
func registerRequiredReservationIntent(q *Request, in requiredReservationIntent) (bool, error) {
	if in.ArtifactID == "" || in.ExecutionID == "" || in.ProjectID == "" || in.Name == "" || in.Hash == "" || in.Size < 0 || in.MediaType == "" || in.Scope == "" || in.Role == "" {
		return false, fmt.Errorf("invalid required reservation intent")
	}
	// When task-bound, use the same task-before-execution order as acceptance.
	taskID, err := q.db().ReservationExecutionTask(q.ctx(), in.ExecutionID)
	if err != nil {
		return false, err
	}
	if taskID != nil {
		if err := q.db().TaskLifecycleLock(q.ctx(), *taskID); err != nil {
			return false, err
		}
	}
	current, err := q.db().ReservationExecutionTaskLock(q.ctx(), in.ExecutionID)
	if err != nil {
		return false, err
	}
	if taskID == nil && current.TaskID != nil {
		return false, reserveRefused(q.ctx(), "task_binding_changed", "Execution task binding changed; retry reservation")
	}
	if deref(taskID) != deref(current.TaskID) {
		return false, reserveRefused(q.ctx(), "task_binding_changed", "Execution task binding changed")
	}
	// A declaration may have committed during preflight, before there was an
	// intent for it to promote. Use the declaration read under the execution lock.
	if !in.Required && in.Role != contract.BlockedDiagnosticRole {
		var names []string
		if err := json.Unmarshal(current.RequiredArtifacts, &names); err != nil {
			return false, err
		}
		in.Required = contains(names, in.Name)
	}
	identity, err := json.Marshal(in)
	if err != nil {
		return false, err
	}
	// Acceptance fences required files and blocked diagnostics, which need a live run. Any other file is still kept: the
	// executor uploads MCP receipts and previews after the run ends, when automatic acceptance has usually happened. A run
	// that started after the acceptance (a later look at the finished task) keeps all its files.
	if taskID != nil && (in.Required || in.Role == contract.BlockedDiagnosticRole) {
		accepted, err := q.db().ReservationTaskAccepted(q.ctx(), in.ExecutionID)
		if err != nil {
			return false, err
		}
		if accepted {
			same, err := q.db().RequiredReservationIntentSame(q.ctx(), db.RequiredReservationIntentSameParams{ArtifactID: in.ArtifactID, ExecutionID: in.ExecutionID, ProjectID: in.ProjectID, Identity: identity})
			if errors.Is(err, pgx.ErrNoRows) || err == nil && (same == nil || !*same) {
				return false, reserveRefused(q.ctx(), "task_accepted", "Task has already accepted its result")
			}
			if err != nil {
				return false, err
			}
			return false, nil
		}
	}
	n, err := q.db().RequiredReservationIntentPut(q.ctx(), db.RequiredReservationIntentPutParams{ArtifactID: in.ArtifactID, ExecutionID: in.ExecutionID, ProjectID: in.ProjectID, Identity: identity})
	if err != nil {
		return false, err
	}
	if n == 1 {
		return true, nil
	}
	same, err := q.db().RequiredReservationIntentSame(q.ctx(), db.RequiredReservationIntentSameParams{ArtifactID: in.ArtifactID, ExecutionID: in.ExecutionID, ProjectID: in.ProjectID, Identity: identity})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("reservation intent unavailable")
	}
	if err != nil {
		return false, err
	}
	if same == nil || !*same {
		return false, reserveRefused(q.ctx(), "identity_changed", "Artifact reservation identity changed")
	}
	return false, nil
}

// matchRequiredReservationIntent checks an existing receipt without creating one.
// Missing receipts are legacy and remain outside the prototype's guarantee.
func matchRequiredReservationIntent(q *Request, in requiredReservationIntent) (bool, bool, error) {
	identity, err := json.Marshal(in)
	if err != nil {
		return false, false, err
	}
	same, err := q.db().RequiredReservationIntentSame(q.ctx(), db.RequiredReservationIntentSameParams{ArtifactID: in.ArtifactID, ExecutionID: in.ExecutionID, ProjectID: in.ProjectID, Identity: identity})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, same != nil && *same, nil
}

// admitArtifactReservation commits registration and its first claim together under the task lock.
func admitArtifactReservation(ctx context.Context, a *App, intent requiredReservationIntent, storeID string, preflightErr error) error {
	if preflightErr != nil {
		if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			_, err := registerRequiredReservationIntent(q, intent)
			return err
		}); err != nil {
			return err
		}
		return preflightErr
	}
	return claimReservation(ctx, a, intent.ArtifactID, storeID, true, nil, &intent)
}

// claimReservationInitiation is held durably until the matching artifact or
// copy is committed. An unknown network outcome deliberately retains it.
func claimReservationInitiation(ctx context.Context, a *App, id, storeID string, fresh bool, expected *copyRow) error {
	return claimReservation(ctx, a, id, storeID, fresh, expected, nil)
}

// claimReservation is the one place that decides who works on an artifact's upload. The claim names the store its attempt
// uses. A claim older than any request that could still hold it is taken over under its row lock, so exactly one retry
// asks that store what the attempt left, and only that retry then starts another upload.
func claimReservation(ctx context.Context, a *App, id, storeID string, fresh bool, expected *copyRow, intent *requiredReservationIntent) error {
	var stale *db.ReservationClaimStatusLockRow
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		stale = nil
		if intent != nil {
			if _, err := registerRequiredReservationIntent(q, *intent); err != nil {
				return err
			}
		}
		n, err := q.db().RequiredReservationIntentClaim(q.ctx(), db.RequiredReservationIntentClaimParams{ArtifactID: id, StoreID: storeID})
		if err != nil {
			return err
		}
		if n != 1 {
			status, err := q.db().ReservationClaimStatusLock(q.ctx(), id)
			if err != nil {
				return err
			}
			if !status.Overdue {
				return reserveBusy(ctx, "in_progress", "Reservation initiation is already in progress")
			}
			stale = &status
			// Taken over, still naming the old attempt's store. A claim from before claims named one cannot be proven.
			if status.InitiationStoreID != nil {
				if _, err := q.db().RequiredReservationIntentRelease(q.ctx(), id); err != nil {
					return err
				}
				if _, err := q.db().RequiredReservationIntentClaim(q.ctx(), db.RequiredReservationIntentClaimParams{ArtifactID: id, StoreID: *status.InitiationStoreID}); err != nil {
					return err
				}
			}
		}
		// A contender may have read the old state before a preceding claimant
		// committed. Re-read after acquiring the claim and roll it back if stale.
		if fresh {
			_, err := q.db().ArtReservation(q.ctx(), id)
			if err == nil {
				return reserveBusy(ctx, "changed", "Reservation appeared; retry the existing reservation")
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else {
			current, err := copyOf(q.ctx(), a, id, "")
			if err != nil {
				return err
			}
			if !expected.sameReservation(current) {
				return reserveBusy(ctx, "changed", "Reservation changed; retry the existing reservation")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if stale == nil {
		return nil
	}
	err = errors.New("the claim names no store")
	if stale.InitiationStoreID != nil {
		err = clearAttempt(ctx, a, id, stale.ExecutionID, *stale.InitiationStoreID)
	}
	if err != nil {
		log.Printf("artifact %s: reservation not settled: %v", id, err)
		if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			return problemRaise(q, "artifact-reservation", Problem{Cause: "problem:artifact-reservation:" + id, ProjectID: stale.ProjectID, Text: "Artifact reservation outcome is unknown after 30 minutes. Inspect the original store request and retained upload evidence before reconciliation. Do not start another upload without proof.", Data: map[string]string{"artifactId": id, "executionId": stale.ExecutionID}})
		}); err != nil {
			return err
		}
		return reserveRefused(ctx, "outcome_unknown", "Reservation outcome unknown; inspect its artifact-reservation Problem before reconciliation")
	}
	// The old attempt left nothing; the claim this retry holds now names the store of its own attempt.
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		if _, err := q.db().RequiredReservationIntentRelease(q.ctx(), id); err != nil {
			return err
		}
		_, err := q.db().RequiredReservationIntentClaim(q.ctx(), db.RequiredReservationIntentClaimParams{ArtifactID: id, StoreID: storeID})
		return err
	})
}
