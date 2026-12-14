package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const retirementQueue = "publishing-retirement"

func init() {
	hostRoute(contract.RoutePublishingRetirement, publishingRetirementRoute)
	kitRegister(&kitQueue{
		Name: retirementQueue, Period: 30 * time.Second, Limit: 16,
		Due: publishingRetirementsDue, Step: reconcilePublishingRetirement,
		Retry: kitRetry{Table: "forge_retirement", Key: "id",
			Guard: `forge_retirement.command_id IS NOT DISTINCT FROM $5::text AND forge_retirement.attempts=$6::int AND forge_retirement.state IN ('closing','closed')`,
			Class: func(error) string { return "publishing_retirement_retry_failed" }},
	})
}

func retirementID(project, request string) string {
	return sha256hex(jsonBytes([]string{project, request}))
}

func retirementMatches(row db.ForgeRetirement, payload contract.PublishingCommandPayload, operator string) bool {
	return row.ProjectID == payload.ProjectId && row.RequestID == payload.RequestId && row.DirectedBy == operator &&
		row.Provider == payload.Provider && row.ForgeHost == payload.Host && row.Repo == payload.Repo &&
		row.RepoID == deref(payload.RepoId) && row.RequestNumber == valueOr(payload.Number) &&
		row.SourceRef == deref(payload.Branch) && row.BaseRef == payload.BaseBranch && row.BranchPrefix == deref(payload.Prefix) &&
		row.ExpectedHeadSha == deref(payload.ExpectedHeadSha) && deref(row.ClosingComment) == deref(payload.Body) &&
		(row.KeepBranch == isTrue(payload.KeepBranch) || retirementKeepsRef(row) && isTrue(payload.KeepBranch))
}

const gcSupersededComment = "Closed automatically by Fleet: "

// legacySupersededDelete is true for a command that could delete the ref of a superseded GC closure.
// Refusing its coordinator checkpoints stops it before provider close or deletion.
func legacySupersededDelete(requestID, comment string, keep bool) bool {
	return !keep && strings.HasPrefix(requestID, publishingGCRequestPrefix) &&
		strings.HasPrefix(comment, gcSupersededComment+gcSuperseded)
}

// retirementKeepsRef is true for an explicit keep and for every automatic supersession closure,
// including one recorded before keep-branch was set for it.
func retirementKeepsRef(row db.ForgeRetirement) bool {
	return row.KeepBranch || strings.HasPrefix(row.RequestID, publishingGCRequestPrefix) &&
		strings.HasPrefix(deref(row.ClosingComment), gcSupersededComment+gcSuperseded)
}

func retirementRef(p contract.PublishingCommandPayload) contract.RepoRef {
	return contract.RepoRef{Provider: p.Provider, Host: p.Host, Slug: p.Repo}
}

func verifyRetirementGrant(q *Request, p contract.PublishingCommandPayload) error {
	settings, prefix, err := loadPublishingSettings(q, p.ProjectId)
	if err != nil {
		return err
	}
	ref, branch := retirementRef(p), deref(p.Branch)
	if settings.Execution == nil || !settings.Execution.Forge || prefix != deref(p.Prefix) ||
		!projectpublisher.ManagedCloseBranch(branch, prefix, p.BaseBranch) {
		return fail(403, "Publishing retirement is outside the current managed branch grant")
	}
	repoGranted := slices.ContainsFunc(settings.Repos, func(repo projectRepo) bool {
		bound, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		return ok && bound == ref && repo.ID == deref(p.RepoId) && firstString(repo.DefaultBranch, "main") == p.BaseBranch
	})
	if !repoGranted {
		return fail(403, "Publishing retirement repository grant changed")
	}
	return checkPublishingRetirementOwner(q, p.ProjectId, prefix, branch, ref, p.RequestId)
}

func checkPublishingRetirementOwner(q *Request, project, prefix, branch string, ref contract.RepoRef, requestID string) error {
	if strings.HasPrefix(requestID, publishingGCRequestPrefix) {
		_, err := publishingGCWithDeleted(q, func() (struct{}, error) {
			return struct{}{}, checkPublishingCloseOwner(q, project, prefix, branch, ref)
		})
		return err
	}
	return checkPublishingCloseOwner(q, project, prefix, branch, ref)
}

// General PR retirement requires full access. A scoped operator may carry out
// the close bound to their recorded review-convergence answer.
func mayRetirePublishingBranch(q *Request, operator *Person, p contract.PublishingCommandPayload) (bool, error) {
	projectID, requestID := p.ProjectId, p.RequestId
	if isViewer(operator) || !mayAccessProjectID(operator, projectID) {
		return false, nil
	}
	if strings.HasPrefix(requestID, reviewReplanClosePrefix) {
		return reviewReplanRetirementAuthorized(q, operator, p)
	}
	if fullAccess(operator) {
		return true, nil
	}
	if !strings.HasPrefix(requestID, reviewConvergenceClosePrefix) {
		return false, nil
	}
	row, err := q.db().ReviewConvergenceQuestionByCloseRequest(q.ctx(), requestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if deref(row.ProjectID) != projectID || row.State != db.QuestionStateAnswered {
		return false, nil
	}
	data, ok := jsonAs[questionData](row.Data)
	return ok && data.ReviewConvergence != nil && data.ReviewConvergence.AuthorizedActorEmail == operator.Email, nil
}

func publishingRetirementRoute(q *Request, b *contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error) {
	return publishingRetirementCheckpoint(q, b, false)
}

// The App adapter takes checkpoints in the coordinator. A host cannot report App closure proof.
func publishingRetirementCheckpoint(q *Request, b *contract.PublishingRetirementRequest, app bool) (contract.PublishingRetirementReply, error) {
	var reply contract.PublishingRetirementReply
	if b.HostId == "" || b.HostId != q.hostID() || b.ExecutionId == "" || b.CommandId == "" {
		return reply, fail(403, "Publishing retirement host rejected")
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(wq *Request) error {
		command, err := commandOf(wq, b.HostId, b.ExecutionId, b.CommandId, "Publishing retirement command rejected")
		if err != nil {
			return err
		}
		p, ok := jsonAs[contract.PublishingCommandPayload](command.Payload)
		if !ok || command.Kind != string(contract.CommandKindPublishing) || p.Action != projectpublisher.ClosePR ||
			p.ProjectId != command.ProjectID || p.RequestId == "" || valueOr(p.Number) <= 0 ||
			!contract.ValidPublishingSHA(deref(p.ExpectedHeadSha)) || projectpublisher.Required(retirementRef(p)) != app {
			return fail(403, "Publishing retirement is outside its command scope")
		}
		if !retirementCommandActive(command.Status) || (command.Status == "pending" && !isTrue(command.HandedOut)) {
			return fail(409, "Publishing retirement command is inactive")
		}
		execution, err := getExecution(wq, command.ExecutionID)
		if err != nil {
			return err
		}
		if execution.terminal() {
			return fail(409, "Publishing retirement execution is terminal")
		}
		operator := wq.peopleSnapshot().person(execution.DirectedBy)
		allowed, err := mayRetirePublishingBranch(wq, operator, p)
		if err != nil {
			return err
		}
		if !allowed || !hostHolderAllowsProject(wq, wq.host.Holder, p.ProjectId) {
			return fail(403, "Publishing retirement operator or host grant expired")
		}
		if err := verifyRetirementGrant(wq, p); err != nil {
			return err
		}
		reply, err = applyRetirementCheckpoint(wq, b, p, operator.Email)
		return err
	})
	return reply, err
}

func applyRetirementCheckpoint(q *Request, b *contract.PublishingRetirementRequest, p contract.PublishingCommandPayload, operator string) (contract.PublishingRetirementReply, error) {
	var none contract.PublishingRetirementReply
	id := retirementID(p.ProjectId, p.RequestId)
	row, err := q.db().ForgeRetirementGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		switch b.Checkpoint {
		case "lookup":
			return contract.PublishingRetirementReply{State: "new"}, nil
		case "begin":
			if valueOr(b.ProviderRepositoryId) <= 0 {
				return none, fail(400, "Publishing retirement requires an observed provider repository ID")
			}
			if legacySupersededDelete(p.RequestId, deref(p.Body), isTrue(p.KeepBranch)) {
				return none, fail(409, "Superseded retirement must keep the source ref")
			}
			if strings.HasPrefix(p.RequestId, publishingGCRequestPrefix) {
				if err := verifyPublishingGCBegin(q, p); err != nil {
					return none, err
				}
			}
			row, err = q.db().ForgeRetirementBegin(q.ctx(), db.ForgeRetirementBeginParams{
				ID: id, ProjectID: p.ProjectId, RequestID: p.RequestId, Provider: p.Provider, ForgeHost: p.Host, Repo: p.Repo,
				RepoID: deref(p.RepoId), ProviderRepositoryID: *b.ProviderRepositoryId, RequestNumber: *p.Number,
				SourceRef: deref(p.Branch), BaseRef: p.BaseBranch, BranchPrefix: deref(p.Prefix),
				ExpectedHeadSha: deref(p.ExpectedHeadSha), DirectedBy: operator, ClosingComment: p.Body, CommandID: &b.CommandId, KeepBranch: isTrue(p.KeepBranch),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return none, fail(409, "A retirement already owns this request")
			}
			return retirementReply(row), err
		default:
			return none, fail(409, "Publishing retirement intent is missing")
		}
	}
	if err != nil {
		return none, err
	}
	if !retirementMatches(row, p, operator) {
		return none, fail(409, "Publishing retirement request ID is bound to a different target or operator")
	}
	if (b.Checkpoint == "lookup" || b.Checkpoint == "preclose" || b.Checkpoint == "confirm") &&
		legacySupersededDelete(row.RequestID, deref(row.ClosingComment), isTrue(p.KeepBranch)) && retirementKeepsRef(row) {
		return none, fail(409, "Superseded retirement must keep the source ref")
	}
	if b.Checkpoint == "lookup" {
		if row.State == "closed" && deref(row.CommandID) != b.CommandId {
			return none, fail(409, "Publishing retirement is owned by a different active command")
		}
		return retirementReply(row), nil
	}
	if deref(row.CommandID) != b.CommandId {
		return none, fail(409, "Publishing retirement command changed")
	}
	switch b.Checkpoint {
	case "preclose":
		if row.State != "closing" {
			return none, fail(409, "Publishing retirement checkpoint is out of order")
		}
		if strings.HasPrefix(p.RequestId, publishingGCRequestPrefix) {
			if err := verifyPublishingGCBegin(q, p); err != nil {
				return none, err
			}
		}
		return retirementReply(row), nil
	case "confirm":
		// An older process reaches here after its provider close and deletes only once this succeeds.
		if strings.HasPrefix(p.RequestId, publishingGCRequestPrefix) && row.State == "closing" {
			if err := verifyPublishingGCBegin(q, p); err != nil {
				return none, err
			}
		}
		at, err := time.Parse(time.RFC3339Nano, deref(b.ClosedAt))
		if err != nil || at.IsZero() || deref(b.ClosedBy) == "" {
			return none, fail(400, "Publishing retirement requires attributable closure evidence")
		}
		row, err = advanceRetirement(q, row, "closed", b.ClosedAt, b.ClosedBy, nil)
		return retirementReply(row), err
	case "finish":
		var reason *string
		if strings.TrimSpace(deref(row.ClosingComment)) != "" {
			if retirementKeepsRef(row) {
				reason = ptr("close_pr closed the request; the requested closing comment is unconfirmed")
			} else {
				reason = ptr("close_pr removed the branch; the requested closing comment is unconfirmed")
			}
		}
		row, err = advanceRetirement(q, row, "done", nil, nil, reason)
		return retirementReply(row), err
	case "comment_confirmed":
		if row.BlockedReason == nil || strings.TrimSpace(deref(row.ClosingComment)) == "" {
			return none, fail(409, "Publishing retirement has no pending comment")
		}
		row, err = advanceRetirement(q, row, "done", nil, nil, nil)
		return retirementReply(row), err
	case "block":
		if deref(b.Reason) == "" {
			return none, fail(400, "Publishing retirement block requires a reason")
		}
		row, err = advanceRetirement(q, row, "blocked", nil, nil, b.Reason)
		return retirementReply(row), err
	default:
		return none, fail(409, "Publishing retirement was already admitted")
	}
}

func retirementReply(row db.ForgeRetirement) contract.PublishingRetirementReply {
	return contract.PublishingRetirementReply{
		State: row.State, ProviderRepositoryId: ptr(row.ProviderRepositoryID),
		ClosedAt: row.ClosedAt, ClosedBy: row.ClosedBy, Reason: row.BlockedReason,
	}
}

func advanceRetirement(q *Request, current db.ForgeRetirement, next string, at, actor, reason *string) (db.ForgeRetirement, error) {
	var none db.ForgeRetirement
	allowed := (current.State == "closing" && (next == "closed" || next == "blocked")) ||
		(current.State == "closed" && (next == "done" || next == "blocked")) ||
		(current.State == "done" && next == "done" && current.BlockedReason != nil && reason == nil)
	if !allowed {
		return none, fail(409, "Publishing retirement checkpoint is out of order")
	}
	row, err := q.db().ForgeRetirementAdvance(q.ctx(), db.ForgeRetirementAdvanceParams{
		ID: current.ID, CommandID: current.CommandID, BeforeState: current.State, NextState: next,
		ClosedAt: at, ClosedBy: actor, BlockedReason: reason,
	})
	if err != nil {
		return none, err
	}
	if next == "done" && current.State == "closed" {
		key := publishingRecordKey(row.ProjectID, contract.PublishingRecord{
			Provider: contract.PublishingProvider(row.Provider), Host: row.ForgeHost, Repo: row.Repo, Number: row.RequestNumber,
		})
		afterCommit(q, func() {
			pubMu.Lock()
			defer pubMu.Unlock()
			if saved := pubRecords[key]; deref(saved.HeadSha) == row.ExpectedHeadSha {
				delete(pubRecords, key)
			}
		})
		if strings.HasPrefix(row.RequestID, reviewConvergenceClosePrefix) {
			if err := completeReviewConvergenceAfterPRClose(q, row); err != nil {
				return row, err
			}
		}
	}
	if next == "blocked" {
		err = audit(q, "publishing:"+row.Repo, "retirement_blocked", current.State, row.State,
			auditExtra{ProjectID: &row.ProjectID, Reason: deref(reason)})
		if err == nil && strings.HasPrefix(row.RequestID, reviewConvergenceClosePrefix) {
			err = failReviewConvergencePRClose(q, row, deref(reason))
		}
	}
	if next == "closed" && strings.HasPrefix(row.RequestID, publishingGCRequestPrefix) {
		err = auditPublishingGCClosure(q, row)
	}
	return row, err
}

func retirementCommandActive(status string) bool {
	return status == "pending" || status == "accepted" || status == "started"
}

func queueRetirementCommand(q *Request, host string, payload contract.PublishingCommandPayload) (string, error) {
	row, err := q.db().ForgeRetirementGet(q.ctx(), retirementID(payload.ProjectId, payload.RequestId))
	if errors.Is(err, pgx.ErrNoRows) {
		return queueInitialRetirement(q, host, payload)
	}
	if err != nil {
		return "", err
	}
	if !retirementMatches(row, payload, q.person.Email) {
		return "", fail(409, "Publishing retirement request ID is bound to a different target or operator")
	}
	if row.State == "blocked" {
		return queuePublishingCommand(q, host, payload) // lookup returns a terminal or unconfirmed result without a write
	}
	active, err := q.db().ForgeRetirementCommandActive(q.ctx(), deref(row.CommandID))
	if err != nil {
		return "", err
	}
	if active {
		return deref(row.CommandID), nil
	}
	// A done retirement can still have a closing comment in flight. Share the
	// original command until it finishes, then use lookup for terminal results.
	if row.State != "closed" {
		return queuePublishingCommand(q, host, payload)
	}
	cmd, err := queuePublishingCommand(q, host, payload)
	if err != nil {
		return "", err
	}
	n, err := q.db().ForgeRetirementHandoff(q.ctx(), db.ForgeRetirementHandoffParams{
		ID: row.ID, PriorCommand: row.CommandID, NextCommand: &cmd,
	})
	if err == nil && n != 1 {
		err = fail(409, "Publishing retirement changed during handoff")
	}
	return cmd, err
}

func queueInitialRetirement(q *Request, host string, payload contract.PublishingCommandPayload) (string, error) {
	prior, err := q.db().ForgeRetirementInitialCommand(q.ctx(), db.ForgeRetirementInitialCommandParams{
		ProjectID: payload.ProjectId, RequestID: payload.RequestId,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return queuePublishingCommand(q, host, payload)
	}
	if err != nil {
		return "", err
	}
	stored, _ := jsonAs[commandBody](prior.Payload)
	p, ok := jsonAs[contract.PublishingCommandPayload](stored.Payload)
	if !ok || deref(prior.DirectedBy) != q.person.Email || p.Provider != payload.Provider || p.Host != payload.Host ||
		p.Repo != payload.Repo || deref(p.RepoId) != deref(payload.RepoId) || p.BaseBranch != payload.BaseBranch ||
		deref(p.Branch) != deref(payload.Branch) || deref(p.Prefix) != deref(payload.Prefix) ||
		valueOr(p.Number) != valueOr(payload.Number) || deref(p.ExpectedHeadSha) != deref(payload.ExpectedHeadSha) ||
		deref(p.Body) != deref(payload.Body) {
		return "", fail(409, "Publishing retirement request ID is bound to a different target or operator")
	}
	if isTrue(prior.Active) {
		return prior.ID, nil
	}
	return queuePublishingCommand(q, host, payload)
}

func publishingRetirementsDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rows, err := q.db().ForgeRetirementDue(q.ctx(), db.ForgeRetirementDueParams{Now: now, Lim: int32(limit)})
	claims := make([]*kitClaim, 0, len(rows))
	for _, row := range rows {
		claims = append(claims, &kitClaim{Key: row.ID, Attempts: int(row.Attempts), Guard: []any{row.CommandID, row.Attempts}})
	}
	return claims, err
}

func reconcilePublishingRetirement(q *Request, _ time.Time, claim *kitClaim) error {
	if err := kitLock(q, GLOBAL); err != nil {
		return err
	}
	row, err := q.db().ForgeRetirementGet(q.ctx(), claim.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.State != "closing" && row.State != "closed" {
		return nil
	}
	active, err := q.db().ForgeRetirementCommandActive(q.ctx(), deref(row.CommandID))
	if err != nil || active {
		return err
	}
	if row.State == "closing" {
		_, err := advanceRetirement(q, row, "blocked", nil, nil, ptr("Close was interrupted without attributable proof; branch left intact"))
		return err
	}
	operator := q.peopleSnapshot().person(row.DirectedBy)
	allowed, err := mayRetirePublishingBranch(q, operator, contract.PublishingCommandPayload{
		ProjectId: row.ProjectID, RequestId: row.RequestID, Provider: row.Provider, Host: row.ForgeHost,
		Repo: row.Repo, Number: &row.RequestNumber, Branch: &row.SourceRef, ExpectedHeadSha: &row.ExpectedHeadSha,
		KeepBranch: &row.KeepBranch,
	})
	if err != nil {
		return err
	}
	if !allowed {
		_, err := advanceRetirement(q, row, "blocked", nil, nil, ptr("Original operator lost publishing authority; branch left intact"))
		return err
	}
	request := *q
	request.person = operator
	_, host, _, err := resolvePublishingTarget(&request, publishingMutationParams{
		action: projectpublisher.ClosePR, requestID: row.RequestID, projectID: &row.ProjectID,
		repoID: &row.RepoID, repo: &row.Repo, branch: &row.SourceRef, number: &row.RequestNumber,
		expectedHeadSha: &row.ExpectedHeadSha, body: row.ClosingComment, keepBranch: retirementKeepsRef(row),
	})
	if err != nil {
		return fmt.Errorf("dispatch confirmed retirement: %w", err)
	}
	afterCommit(q, func() { q.app.wakeHost(host) })
	return nil
}

func publishAppRetirement(
	q *Request, b *contract.PublishingAppRequest, g appPublishingGrant,
	authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error),
) (contract.PublishingAppReply, error) {
	var reply contract.PublishingAppReply
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	result, err := projectpublisher.RunRetirement(ref, g.op, func(op projectpublisher.Operation) (projectpublisher.RetirementObservation, error) {
		var observation projectpublisher.RetirementObservation
		ctx, cancel := context.WithTimeout(q.ctx(), 30*time.Second)
		defer cancel()
		out, err := authorize(ctx, op)
		if err != nil {
			return observation, err
		}
		err = json.Unmarshal(out.Result, &observation)
		return observation, err
	}, func(next contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error) {
		next.HostId, next.ExecutionId, next.CommandId = b.HostId, b.ExecutionId, b.CommandId
		return publishingRetirementCheckpoint(q, &next, true)
	})
	if err != nil {
		reply.Error = ptr(err.Error())
		return reply, nil
	}
	result["requestId"] = g.request
	reply.Result = jsonBytes(result)
	return reply, nil
}
