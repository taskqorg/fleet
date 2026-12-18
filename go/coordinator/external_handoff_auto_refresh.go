package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Share the work-kit's common four-worker provider concurrency across both entry points.
var stallHandoffProviderSlots = make(chan struct{}, 4)

type stallRefreshCallResult struct{ err error }

// refreshStallHandoff takes short DB transactions around an uncached provider read.
// It confirms the same head; changing the head remains an explicit operator action.
func refreshStallHandoff(ctx context.Context, a *App, taskID string) error {
	var prior db.ExternalHandoff
	// Avoid taking GLOBAL for unrelated tasks and fresh handoffs.
	candidate := false
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}
		if task.ProjectID == nil {
			return nil
		}
		h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: *task.ProjectID, TaskID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		candidate = h.Active && !h.ObservedAt.After(now) && now.Sub(h.ObservedAt) >= 45*time.Second
		return nil
	}); err != nil || !candidate {
		return err
	}
	err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}
		if task.ProjectID == nil {
			return nil
		}
		h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: *task.ProjectID, TaskID: taskID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if !h.Active || h.ObservedAt.After(now) || now.Sub(h.ObservedAt) < 45*time.Second {
			return nil
		}
		valid, err := externalHandoffValid(q, task, h.ExecutionID, now, false)
		if err != nil || !valid {
			return err
		}
		prior = h
		return nil
	})
	if err != nil || prior.TaskID == "" {
		return err
	}
	parts := strings.Split(prior.Repository, "/")
	if len(parts) != 2 {
		return nil
	}
	select {
	case stallHandoffProviderSlots <- struct{}{}:
		defer func() { <-stallHandoffProviderSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	// The shared slot may have been busy. Recheck authority and identity after waiting.
	stillValid := false
	var attempt int64
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, prior.TaskID)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}
		valid, err := externalHandoffValid(q, task, prior.ExecutionID, time.Now().UTC(), false)
		if err != nil || !valid {
			return err
		}
		current, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: prior.ProjectID, TaskID: prior.TaskID})
		if err != nil {
			return err
		}
		check := current
		check.RefreshAttempt = prior.RefreshAttempt
		if check != prior {
			return nil
		}
		prior = current
		attempt, err = q.db().ExternalHandoffRefreshBegin(q.ctx(), db.ExternalHandoffRefreshBeginParams{ProjectID: prior.ProjectID, TaskID: prior.TaskID, ExecutionID: prior.ExecutionID, Generation: prior.Generation, ObservedAt: tsOf(&prior.ObservedAt)})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		stillValid = true
		return nil
	}); err != nil || !stillValid {
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	observed, err := observeHandoffGitHubPR(readCtx, a, prior.ProjectID, parts[0], parts[1], prior.Branch, prior.PullNumber)
	if err != nil || observed.Head != prior.HeadSha {
		return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), prior.TaskID); err != nil {
				return err
			}
			_, err := q.db().ExternalHandoffRefreshResult(q.ctx(), db.ExternalHandoffRefreshResultParams{Invalid: true, ObservedAt: tsOf(&prior.ObservedAt), ProjectID: prior.ProjectID, TaskID: prior.TaskID, ExecutionID: prior.ExecutionID, Generation: prior.Generation, Attempt: attempt})
			return err
		})
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		invalidate := func() error {
			_, err := q.db().ExternalHandoffRefreshResult(q.ctx(), db.ExternalHandoffRefreshResultParams{Invalid: true, ObservedAt: tsOf(&prior.ObservedAt), ProjectID: prior.ProjectID, TaskID: prior.TaskID, ExecutionID: prior.ExecutionID, Generation: prior.Generation, Attempt: attempt})
			return err
		}
		task, err := taskLoad(q, prior.TaskID)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}
		now := time.Now().UTC()
		if observed.ObservedAt.After(now) || now.Sub(observed.ObservedAt) > time.Minute {
			return invalidate()
		}
		valid, err := externalHandoffValid(q, task, prior.ExecutionID, now, false)
		if err != nil || !valid {
			return err
		}
		current, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: prior.ProjectID, TaskID: prior.TaskID})
		if err != nil {
			return err
		}
		if current.Generation != prior.Generation || !current.Active || current.ExecutionID != prior.ExecutionID || current.Provider != prior.Provider || current.Host != prior.Host || current.Repository != prior.Repository || current.PullNumber != prior.PullNumber || current.Branch != prior.Branch || current.HeadSha != prior.HeadSha {
			return nil
		}
		known, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{ProjectID: prior.ProjectID, Repo: prior.Repository, Provider: prior.Provider, ForgeHost: prior.Host, Branch: prior.Branch, Number: prior.PullNumber})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && known.ObservedAt.Valid && known.ObservedAt.Time.After(observed.ObservedAt) && (!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened") || known.Head != observed.Head) {
			return invalidate()
		}
		n, err := q.db().ExternalHandoffRefreshResult(q.ctx(), db.ExternalHandoffRefreshResultParams{ObservedAt: tsOf(&observed.ObservedAt), TaskID: prior.TaskID, ProjectID: prior.ProjectID, ExecutionID: prior.ExecutionID, Generation: prior.Generation, Attempt: attempt})
		if err != nil || n != 1 {
			return err
		}
		return audit(q, "task:"+prior.TaskID, "external-handoff-observed", nil, struct {
			ExecutionID string    `json:"executionId"`
			Generation  int64     `json:"generation"`
			Head        string    `json:"head"`
			ObservedAt  time.Time `json:"observedAt"`
		}{prior.ExecutionID, prior.Generation, prior.HeadSha, observed.ObservedAt}, auditExtra{ProjectID: &prior.ProjectID, Reason: "verified external handoff before stall decision"})
	})
}
