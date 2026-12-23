package main

import (
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("task_external_handoff", beginExternalHandoff)
	op("task_external_handoff_end", endExternalHandoff)
	op("task_external_handoff_refresh", refreshExternalHandoff)
}

// externalHandoffAuthority revalidates the current operator from both the live snapshot and definitions.
// It keeps the original request's narrowed identity and never adopts additional permissions.
func externalHandoffAuthority(q *Request, project string) error {
	denied := fail(403, "External handoff needs an authorized operator")
	if q.person == nil || q.app.peopleSnapshot().person(q.person.Email) == nil {
		return denied
	}
	// This transaction may follow an external read. Re-resolve the request's current
	// access and RLS scope from the authoritative definitions on this transaction.
	if err := refreshRequestAccess(q); err != nil {
		return err
	}
	if q.person == nil || (!q.person.Owner && !fullAccess(q.person)) {
		return denied
	}
	if q.app.peopleSnapshot().person(q.person.Email) == nil {
		return denied
	}
	return taskRetryAuthority(q, project)
}

// A replay must use the person originally bound to the actor. Legacy direct-person
// receipts remain valid; a legacy execution receipt requires a fresh refresh.
func handoffReceiptPrincipalMatches(q *Request, receipt db.ExternalHandoffRequest) bool {
	if q.person == nil {
		return false
	}
	if receipt.Principal == nil {
		return !strings.HasPrefix(receipt.Actor, "execution:")
	}
	return *receipt.Principal == q.person.Email
}

// beginExternalHandoff records a handoff. From then on Fleet starts no agent for the task by itself (taskTakeoverHold);
// a run that is already going continues. It grants no publication. The only question it ends here is an owner card of
// the 30-minute rule that it makes false (withdrawTakenOverDeadlineCards); the stall pass withdraws a generic card.
func beginExternalHandoff(q *Request, r *contract.TaskExternalHandoffRequest) (contract.TaskExternalHandoffReply, error) {
	var out contract.TaskExternalHandoffReply
	if !idOK(r.ProjectId) || !idOK(r.TaskId) || !idOK(r.ExecutionId) || strings.TrimSpace(r.RequestId) == "" {
		return out, fail(400, "Expected project, task, execution and request identity")
	}
	payloadHash := sha256Text("begin:" + string(jsonBytes(r)))
	var publication db.TaskLatestPublishedPRRow
	var replay bool
	preflight := func(w *Request) error {
		if err := externalHandoffAuthority(w, r.ProjectId); err != nil {
			return err
		}
		t, err := taskLoad(w, r.TaskId)
		if err != nil {
			return err
		}
		if deref(t.ProjectID) != r.ProjectId {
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
		if !openTask[string(t.State)] {
			return fail(409, "Task is closed")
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
		if publication.Provider != "github" || publication.Host != "github.com" || publication.SourceExecutionID == "" ||
			publication.Number <= 0 || publication.Branch == "" {
			return fail(409, "Task has no matching GitHub publication")
		}
		source, err := executionMaybe(w, publication.SourceExecutionID)
		if err != nil {
			return err
		}
		if source == nil || source.TaskID != t.ID || source.ProjectID != r.ProjectId || source.SessionID == "" ||
			latest.SessionID == nil || source.SessionID != *latest.SessionID {
			return fail(409, "Publication is not from the current task conversation")
		}
		return nil
	}
	if err := q.app.store.Read(q.ctx(), q, preflight); err != nil || replay {
		return out, err
	}
	parts := strings.Split(publication.Repo, "/")
	if len(parts) != 2 {
		return out, fail(409, "Invalid repository identity")
	}
	observed, err := observeHandoffGitHubPR(q.ctx(), q.app, r.ProjectId, parts[0], parts[1], publication.Branch, publication.Number)
	if err != nil {
		return out, fail(503, "Handoff PR observation unavailable")
	}
	initial := publication
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(w *Request) error {
		if err := w.db().TaskLifecycleLock(w.ctx(), r.TaskId); err != nil {
			return err
		}
		if err := preflight(w); err != nil || replay {
			return err
		}
		if publication != initial {
			return fail(409, "Published change moved")
		}
		now := time.Now().UTC()
		if observed.ObservedAt.After(now) || now.Sub(observed.ObservedAt) > time.Minute {
			return fail(409, "PR observation expired")
		}
		known, err := w.db().TaskReviewChangeState(w.ctx(), db.TaskReviewChangeStateParams{
			ProjectID: r.ProjectId, Repo: publication.Repo, Provider: publication.Provider,
			ForgeHost: publication.Host, Branch: publication.Branch, Number: publication.Number,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && known.ObservedAt.Valid && known.ObservedAt.Time.After(observed.ObservedAt) &&
			(!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened") || known.Head != observed.Head) {
			return fail(409, "A newer publication observation conflicts with the handoff")
		}
		row, err := w.db().ExternalHandoffCreate(w.ctx(), db.ExternalHandoffCreateParams{
			ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId, Provider: "github", Host: "github.com",
			Repository: observed.Repository, PullNumber: observed.Number, Branch: observed.Branch,
			HeadSha: observed.Head, ObservedAt: tsOf(&observed.ObservedAt),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			if r.ExpectedGeneration == nil || r.PreviousExecutionId == nil {
				return fail(409, "Expected the previous handoff generation and execution")
			}
			row, err = w.db().ExternalHandoffReopen(w.ctx(), db.ExternalHandoffReopenParams{
				ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId,
				PreviousExecutionID: *r.PreviousExecutionId, ExpectedGeneration: *r.ExpectedGeneration,
				Provider: "github", Host: "github.com", Repository: observed.Repository, PullNumber: observed.Number,
				Branch: observed.Branch, HeadSha: observed.Head, ObservedAt: tsOf(&observed.ObservedAt),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return fail(409, "Previous handoff is active or changed")
			}
		}
		if err != nil {
			return err
		}
		_, err = w.db().ExternalHandoffRequestInsert(w.ctx(), db.ExternalHandoffRequestInsertParams{
			ProjectID: r.ProjectId, RequestID: r.RequestId, TaskID: r.TaskId, PayloadSha: payloadHash,
			Generation: row.Generation, Actor: actor(w, "fleet"), Principal: &w.person.Email,
		})
		if err != nil {
			return err
		}
		if err := audit(w, "task:"+r.TaskId, "external-handoff", nil, row, auditExtra{ProjectID: &r.ProjectId}); err != nil {
			return err
		}
		if err := withdrawTakenOverDeadlineCards(w, r.TaskId); err != nil {
			return err
		}
		out.Generation = row.Generation
		return nil
	})
	return out, err
}

// endExternalHandoff gives the task back: Fleet decides its next action again. It grants no other action.
func endExternalHandoff(q *Request, r *contract.TaskExternalHandoffEndRequest) (contract.TaskExternalHandoffEndReply, error) {
	var out contract.TaskExternalHandoffEndReply
	if !idOK(r.ProjectId) || !idOK(r.TaskId) || !idOK(r.ExecutionId) || r.ExpectedGeneration <= 0 || strings.TrimSpace(r.RequestId) == "" {
		return out, fail(400, "Expected project, task, execution, generation and request identity")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return out, err
	}
	if err := externalHandoffAuthority(q, r.ProjectId); err != nil {
		return out, err
	}
	task, err := taskLoad(q, r.TaskId)
	if err != nil {
		return out, err
	}
	if deref(task.ProjectID) != r.ProjectId {
		return out, fail(404, "Task unavailable")
	}
	payloadHash := sha256Text("end:" + string(jsonBytes(r)))
	receipt, err := q.db().ExternalHandoffRequestGet(q.ctx(), db.ExternalHandoffRequestGetParams{ProjectID: r.ProjectId, RequestID: r.RequestId})
	if err == nil {
		if receipt.TaskID != r.TaskId || receipt.PayloadSha != payloadHash || receipt.Actor != actor(q, "fleet") || !handoffReceiptPrincipalMatches(q, receipt) {
			return out, fail(409, "Request identity conflict")
		}
		out.Generation = receipt.Generation
		return out, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	current, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: r.ProjectId, TaskID: r.TaskId})
	if err != nil {
		return out, err
	}
	if !current.Active || current.Generation != r.ExpectedGeneration || current.ExecutionID != r.ExecutionId {
		return out, fail(409, "Handoff changed")
	}
	row, err := q.db().ExternalHandoffUpdate(q.ctx(), db.ExternalHandoffUpdateParams{
		ProjectID: r.ProjectId, TaskID: r.TaskId, ExecutionID: r.ExecutionId, ExpectedGeneration: r.ExpectedGeneration,
		HeadSha: current.HeadSha, ObservedAt: tsOf(&current.ObservedAt), Active: false,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fail(409, "Handoff changed")
	}
	if err != nil {
		return out, err
	}
	_, err = q.db().ExternalHandoffRequestInsert(q.ctx(), db.ExternalHandoffRequestInsertParams{
		ProjectID: r.ProjectId, RequestID: r.RequestId, TaskID: r.TaskId, PayloadSha: payloadHash,
		Generation: row.Generation, Actor: actor(q, "fleet"), Principal: &q.person.Email,
	})
	if err != nil {
		return out, err
	}
	if err := audit(q, "task:"+r.TaskId, "external-handoff", current, row, auditExtra{ProjectID: &r.ProjectId}); err != nil {
		return out, err
	}
	out.Generation = row.Generation
	return out, resumeAfterTakeover(q, task)
}
