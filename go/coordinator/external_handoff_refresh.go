package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// A negative provider observation is a coordinator fact, not an action by
// the former operator. It cannot grant coverage or change generation.
func recordFailedManualHandoffObservation(ctx context.Context, a *App, prior db.ExternalHandoff, attempt int64) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationCancelTimeout)
	defer cancel()
	return a.store.Write(cleanupCtx, nil, []string{GLOBAL}, func(w *Request) error {
		if err := w.db().TaskLifecycleLock(w.ctx(), prior.TaskID); err != nil {
			return err
		}
		n, err := w.db().ExternalHandoffRefreshResult(w.ctx(), db.ExternalHandoffRefreshResultParams{Invalid: true, ObservedAt: tsOf(&prior.ObservedAt), ProjectID: prior.ProjectID, TaskID: prior.TaskID, ExecutionID: prior.ExecutionID, Generation: prior.Generation, Attempt: attempt})
		if err != nil || n == 0 {
			return err
		}
		return audit(w, "task:"+prior.TaskID, "external-handoff-observation-failed", nil, struct {
			ExecutionID         string
			Generation, Attempt int64
		}{prior.ExecutionID, prior.Generation, attempt}, auditExtra{ProjectID: &prior.ProjectID, Reason: "coordinator recorded an inconclusive handoff observation"})
	})
}

// refreshExternalHandoff reads the same open request and advances only the expected generation and head.
func refreshExternalHandoff(q *Request, r *contract.TaskExternalHandoffRefreshRequest) (contract.TaskExternalHandoffRefreshReply, error) {
	var out contract.TaskExternalHandoffRefreshReply
	if !idOK(r.ProjectId) || !idOK(r.TaskId) || !idOK(r.ExecutionId) || r.ExpectedGeneration <= 0 ||
		!contract.ValidPublishingSHA(r.ExpectedHead) || strings.TrimSpace(r.RequestId) == "" {
		return out, fail(400, "Expected project, task, execution, generation, head and request identity")
	}
	payloadHash := sha256Text("refresh:" + string(jsonBytes(r)))
	var publication db.TaskLatestPublishedPRRow
	var prior db.ExternalHandoff
	var replay bool
	preflight := func(w *Request) error {
		if err := externalHandoffAuthority(w, r.ProjectId); err != nil {
			return err
		}
		task, err := taskLoad(w, r.TaskId)
		if err != nil {
			return err
		}
		if deref(task.ProjectID) != r.ProjectId {
			return fail(404, "Task unavailable")
		}
		receipt, err := w.db().ExternalHandoffRequestGet(w.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: r.ProjectId, RequestID: r.RequestId})
		if err == nil {
			if receipt.TaskID != r.TaskId || receipt.PayloadSha != payloadHash || receipt.Actor != actor(w, "fleet") || !handoffReceiptPrincipalMatches(w, receipt) {
				return fail(409, "Request identity conflict")
			}
			out.Generation, replay = receipt.Generation, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !openTask[string(task.State)] {
			return fail(409, "Task is closed")
		}
		prior, err = w.db().ExternalHandoffGet(w.ctx(), db.ExternalHandoffGetParams{ProjectID: r.ProjectId, TaskID: r.TaskId})
		if err != nil {
			return err
		}
		if !prior.Active || prior.Generation != r.ExpectedGeneration || prior.ExecutionID != r.ExecutionId || prior.HeadSha != r.ExpectedHead {
			return fail(409, "Handoff changed")
		}
		latest, err := w.db().TaskAcceptanceExecution(w.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &r.TaskId})
		if err != nil {
			return err
		}
		if latest.ID != r.ExecutionId {
			return fail(409, "Task execution changed")
		}
		publication, err = w.db().TaskLatestPublishedPR(w.ctx(), r.TaskId)
		if err != nil {
			return err
		}
		if publication.Provider != prior.Provider || publication.Host != prior.Host || !strings.EqualFold(publication.Repo, prior.Repository) ||
			publication.Number != prior.PullNumber || publication.Branch != prior.Branch || publication.SourceExecutionID == "" {
			return fail(409, "Published change changed")
		}
		source, err := executionMaybe(w, publication.SourceExecutionID)
		if err != nil {
			return err
		}
		if source == nil || source.TaskID != task.ID || source.ProjectID != r.ProjectId || source.SessionID == "" || latest.SessionID == nil || source.SessionID != *latest.SessionID {
			return fail(409, "Publication is not from the current task conversation")
		}
		return nil
	}
	if err := q.app.store.Read(q.ctx(), q, preflight); err != nil || replay {
		return out, err
	}
	initialPub, initialPrior := publication, prior
	parts := strings.Split(prior.Repository, "/")
	if len(parts) != 2 {
		return out, fail(409, "Invalid repository identity")
	}
	var attempt int64
	var err error
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(w *Request) error {
		if err := w.db().TaskLifecycleLock(w.ctx(), r.TaskId); err != nil {
			return err
		}
		if err := preflight(w); err != nil || replay {
			return err
		}
		if publication != initialPub || prior != initialPrior {
			return fail(409, "Handoff or publication changed")
		}
		attempt, err = w.db().ExternalHandoffRefreshBegin(w.ctx(), db.ExternalHandoffRefreshBeginParams{ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId, Generation: r.ExpectedGeneration, ObservedAt: tsOf(&prior.ObservedAt)})
		return err
	})
	if err != nil || replay {
		return out, err
	}
	observed, err := observeHandoffGitHubPR(q.ctx(), q.app, r.ProjectId, parts[0], parts[1], prior.Branch, prior.PullNumber)
	if err != nil {
		if e := recordFailedManualHandoffObservation(q.ctx(), q.app, initialPrior, attempt); e != nil {
			return out, e
		}
		return out, fail(503, "Handoff PR observation unavailable")
	}
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(w *Request) error {
		if err := w.db().TaskLifecycleLock(w.ctx(), r.TaskId); err != nil {
			return err
		}
		if err := preflight(w); err != nil || replay {
			return err
		}
		if publication != initialPub || prior.Generation != initialPrior.Generation || prior.HeadSha != initialPrior.HeadSha || prior.ExecutionID != initialPrior.ExecutionID || prior.Branch != initialPrior.Branch || prior.Repository != initialPrior.Repository || prior.RefreshAttempt != attempt {
			return fail(409, "Handoff or publication changed")
		}
		now := time.Now().UTC()
		if observed.ObservedAt.After(now) || now.Sub(observed.ObservedAt) > time.Minute {
			return fail(409, "PR observation expired")
		}
		known, err := w.db().TaskReviewChangeState(w.ctx(), db.TaskReviewChangeStateParams{
			ProjectID: r.ProjectId, Repo: publication.Repo, Provider: publication.Provider, ForgeHost: publication.Host, Branch: publication.Branch, Number: publication.Number,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && known.ObservedAt.Valid && known.ObservedAt.Time.After(observed.ObservedAt) &&
			(!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened") || known.Head != observed.Head) {
			return fail(409, "A newer publication observation conflicts with the handoff")
		}
		n, err := w.db().ExternalHandoffRefreshResult(w.ctx(), db.ExternalHandoffRefreshResultParams{ObservedAt: tsOf(&observed.ObservedAt), ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId, Generation: r.ExpectedGeneration, Attempt: attempt})
		if err != nil {
			return err
		}
		if n != 1 {
			return fail(409, "A newer handoff observation completed")
		}
		row, err := w.db().ExternalHandoffUpdate(w.ctx(), db.ExternalHandoffUpdateParams{
			ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId, ExpectedGeneration: r.ExpectedGeneration,
			HeadSha: observed.Head, ObservedAt: tsOf(&observed.ObservedAt), Active: true,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fail(409, "Handoff changed")
		}
		if err != nil {
			return err
		}
		_, err = w.db().ExternalHandoffRequestInsert(w.ctx(), db.ExternalHandoffRequestInsertParams{
			ProjectID: r.ProjectId, RequestID: r.RequestId, TaskID: r.TaskId, PayloadSha: payloadHash, Generation: row.Generation, Actor: actor(w, "fleet"), Principal: &w.person.Email,
		})
		if err != nil {
			return err
		}
		if err := audit(w, "task:"+r.TaskId, "external-handoff", prior, row, auditExtra{ProjectID: &r.ProjectId}); err != nil {
			return err
		}
		if err := withdrawTakenOverDeadlineCards(w, r.TaskId); err != nil {
			return err
		}
		if err := problemClose(w, taskRecoveryCause(r.TaskId, takeoverForgotten)); err != nil {
			return err
		}
		out.Generation = row.Generation
		return nil
	})
	if err != nil {
		// The write transaction rolled back. Record the failed observation in
		// its own transaction; attempt/generation guards protect newer results.
		if invalidateErr := recordFailedManualHandoffObservation(q.ctx(), q.app, initialPrior, attempt); invalidateErr != nil {
			return out, invalidateErr
		}
	}
	return out, err
}
