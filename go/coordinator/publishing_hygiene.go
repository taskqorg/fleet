package main

import (
	"encoding/json"
	"errors"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const publishingHygienePrefix = "forge-hygiene:"

func matchesPublishingCloseState(step, state string) bool {
	switch step {
	case projectpublisher.PreviewClose, projectpublisher.PreviewBranchCleanup:
		return state == "PREVIEW"
	case projectpublisher.ConfirmBranchCleanup:
		return state == "BRANCH_ABSENT"
	default:
		return state == "CLOSED"
	}
}

func requireBranchCleanupReceipt(q *Request, project, prefix, branch, head string, ref contract.RepoRef, number int64) error {
	if prefix != "fleet" || !strings.HasPrefix(branch, "fleet/") {
		return fail(403, "Branch cleanup permits only an owned fleet/* branch")
	}
	owners, err := publishingGCOwnership(q, project, prefix, branch, ref)
	if err != nil {
		return err
	}
	active, err := q.db().PublishingGCSessionActive(q.ctx(), owners.session.ID)
	if err != nil {
		return err
	}
	if active {
		return fail(409, "The owning Fleet session still has an active execution")
	}
	n, err := q.db().PublishingGCPublishedCommits(q.ctx(), db.PublishingGCPublishedCommitsParams{
		ProjectID: &project, SessionID: &owners.session.ID, Repo: ref.Slug, Provider: ref.Provider, Host: ref.Host,
		Number: number, Branch: branch, Heads: []string{head},
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fail(409, "No exact Fleet publication receipt owns this repository, request, branch and head")
	}
	return nil
}

func publishingForgeHygiene(q *Request, r *contract.PublishingForgeHygieneRequest) (contract.PublishingForgeHygieneReply, error) {
	var out contract.PublishingForgeHygieneReply
	preview := strings.TrimSpace(string(recOf(q.body)["preview"]))
	if preview != "true" && preview != "false" {
		return out, fail(400, "Expected preview: true for preview or preview: false for confirmation")
	}
	if !r.Preview && r.Operation == "fleet_branches_cleanup" && byAgent(q) {
		return out, closed("remove anything for good")
	}
	if q.person == nil || !fullAccess(q.person) || !mayAccessProjectID(q.person, r.ProjectId) {
		return out, fail(403, "Forge hygiene requires a Fleet operator with full access to the project")
	}
	request := strings.TrimSpace(r.RequestId)
	if request == "" || r.Number <= 0 || !validForgeBranch(r.Branch) || !contract.ValidPublishingSHA(r.ExpectedHeadSha) {
		return out, fail(400, "Expected requestId, request number, managed branch and exact expectedHeadSha")
	}
	operation := string(r.Operation)
	identity := sha256Text(q.person.Email + "\x00" + r.ProjectId + "\x00" + request + "\x00" + operation)
	previewID := publishingHygienePrefix + "preview:" + identity
	p := publishingMutationParams{
		action: projectpublisher.ClosePR, requestID: previewID, projectID: &r.ProjectId, repoID: r.RepoId,
		branch: &r.Branch, number: &r.Number, expectedHeadSha: &r.ExpectedHeadSha, keepBranch: true,
		hygieneOperation: operation, hygieneStep: projectpublisher.PreviewClose,
	}
	if operation == "fleet_branches_cleanup" {
		p.hygieneStep = projectpublisher.PreviewBranchCleanup
	}
	if !r.Preview {
		var saved contract.PublishingForgeHygieneReply
		err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
			receipt, err := q.db().PublishingRequestResult(q.ctx(), db.PublishingRequestResultParams{
				ProjectID: r.ProjectId, Action: projectpublisher.ClosePR, RequestID: previewID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return fail(409, "Preview this exact forge hygiene request before confirming")
			}
			if err != nil {
				return err
			}
			if err := p.sameTarget(receipt.Request); err != nil {
				return err
			}
			var cmd contract.PublishingCommandPayload
			if json.Unmarshal(receipt.Request, &cmd) != nil || deref(cmd.HygieneStep) != p.hygieneStep ||
				json.Unmarshal(receipt.Result, &saved) != nil || saved.State != "PREVIEW" || saved.ProviderRepositoryId <= 0 {
				return fail(409, "A verified forge hygiene preview is missing")
			}
			// A default repository can change while the preview is open.
			p.repoID, p.repo = cmd.RepoId, ptr(cmd.Host+"/"+cmd.Repo)
			if operation == "fleet_branches_cleanup" && saved.BranchAbsent {
				return fail(409, "The preview found no source branch to remove; preview again if it reappeared")
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		p.requestID, p.hygieneRepoID, p.hygieneState = publishingHygienePrefix+"confirm:"+identity, saved.ProviderRepositoryId, saved.RequestState
		p.hygieneStep = ""
		if operation == "fleet_branches_cleanup" {
			p.hygieneStep = projectpublisher.ConfirmBranchCleanup
		}
		out, err = runPublishingMutation[contract.PublishingForgeHygieneReply](q, p)
		if err != nil {
			return out, err
		}
		if p.hygieneStep == "" {
			out.RequestState, out.ProviderRepositoryId = "closed", p.hygieneRepoID
		}
	} else {
		var err error
		out, err = runPublishingMutation[contract.PublishingForgeHygieneReply](q, p)
		if err != nil {
			return out, err
		}
	}
	out.RequestId = request
	return out, nil
}
