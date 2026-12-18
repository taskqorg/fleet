package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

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
	identity, err := json.Marshal(in)
	if err != nil {
		return false, err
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
		return false, fail(409, "Artifact reservation identity changed")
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

// claimReservationInitiation is held durably until the matching artifact or
// copy is committed. An unknown network outcome deliberately retains it.
func claimReservationInitiation(ctx context.Context, a *App, id string, fresh bool, expected *copyRow) error {
	var unresolved bool
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		n, err := q.db().RequiredReservationIntentClaim(q.ctx(), id)
		if err != nil {
			return err
		}
		if n != 1 {
			var project, execution string
			var overdue bool
			err := q.tx.QueryRow(q.ctx(), `SELECT project_id,execution_id,initiating AND coalesce(initiation_started_at,created_at) <= now()-interval '30 minutes' FROM required_reservation_intent WHERE artifact_id=$1 FOR UPDATE`, id).Scan(&project, &execution, &overdue)
			if err != nil {
				return err
			}
			if !overdue {
				return fail(503, "Reservation initiation is already in progress")
			}
			if err := problemRaise(q, "artifact-reservation", Problem{Cause: "problem:artifact-reservation:" + id, ProjectID: project, Text: "Artifact reservation outcome is unknown after 30 minutes. Inspect the original store request and retained upload evidence before reconciliation. Do not start another upload without proof.", Data: map[string]string{"artifactId": id, "executionId": execution}}); err != nil {
				return err
			}
			unresolved = true
			return nil
		}
		// A contender may have read the old state before a preceding claimant
		// committed. Re-read after acquiring the claim and roll it back if stale.
		if fresh {
			_, err := q.db().ArtReservation(q.ctx(), id)
			if err == nil {
				return fail(503, "Reservation appeared; retry the existing reservation")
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
				return fail(503, "Reservation changed; retry the existing reservation")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if unresolved {
		return fail(409, "Reservation outcome unknown; inspect its artifact-reservation Problem before reconciliation")
	}
	return nil
}
