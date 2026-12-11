package main

import (
	"errors"
	"regexp"
	"slices"
	"strconv"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const reviewBundleMediaType = "application/x-git-bundle"

var reviewBundleHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

type reviewRecoveryBinding struct {
	Request contract.ReviewRecoveryRequest `json:"request"`
	Branch  string                         `json:"branch"`
	Bundle  contract.ReviewBundleCheckout  `json:"bundle"`
}

func bindReviewRecovery(q *Request, r *contract.SessionStartRequest, project, task, head string) (*reviewRecoveryBinding, error) {
	recovery := r.ReviewRecovery
	if recovery == nil {
		return nil, nil
	}
	branch := deref(r.ReviewBranch)
	if head == "" || recovery.Number <= 0 || !forgeSHAPattern.MatchString(recovery.ExpectedRemoteHeadSha) ||
		head == recovery.ExpectedRemoteHeadSha || !forgeArtifactPattern.MatchString(recovery.BundleArtifactId) {
		return nil, fail(400, "Review recovery requires an exact candidate, the previous head, PR number and stored Git bundle")
	}
	if project != "fleet" || q.agentRunProject != project || q.agent == "" || q.agent != "execution:"+deref(r.CallerExecutionId) {
		return nil, fail(403, "Review recovery must be requested by the authenticated writer execution")
	}
	caller, err := getExecution(q, deref(r.CallerExecutionId))
	if err != nil {
		return nil, err
	}
	writer, err := sessionByID(q, caller.SessionID)
	if err != nil {
		return nil, err
	}
	if task == "" || caller.ProjectID != project || caller.TaskID != task ||
		writer.ProjectID != project || writer.TaskID != task || writer.Access != "write" || !isTrue(writer.Branch) ||
		writer.ArchivedAt != nil || writer.DirectorAccessRevokedAt != nil || caller.State != "running" || caller.unconfirmed() ||
		isTrue(caller.StopRequested) || isTrue(caller.TaskStopRequested) {
		return nil, fail(403, "Review recovery requires the active owning writer and its task")
	}
	dispatch, err := executionGetAs[dispatchExecution](q, caller.ID)
	if err != nil {
		return nil, err
	}
	if !publishes(&dispatch) {
		return nil, fail(403, "Review recovery requires the owning writer's publishing grant")
	}
	current, prefix, err := loadPublishingSettings(q, project)
	if err != nil {
		return nil, err
	}
	frozen, frozenPrefix, err := forgeProjectSettings(q, caller, project)
	if err != nil {
		return nil, err
	}
	for _, settings := range []runSettings{current.runSettings, frozen} {
		ref, ok := forgeSelectedRepoRef(settings, deref(caller.HostID))
		profile, _ := profileOf(caller.AgentConfig)
		if !ok || !projectpublisher.Required(ref) || settings.Execution == nil || !settings.Execution.Forge ||
			len(settings.Execution.Profiles) != 0 && !slices.Contains(settings.Execution.Profiles, profile.ID) {
			return nil, fail(403, "Review recovery requires the Fleet repository publishing grant")
		}
	}
	if prefix != frozenPrefix || branch != publicationExecutionBranch(prefix, caller) {
		return nil, fail(403, "Review recovery branch differs from the current grant")
	}
	op := projectpublisher.Operation{Branch: branch, Number: recovery.Number, Lease: recovery.ExpectedRemoteHeadSha}
	if err := checkAppRepublishOwnership(q, &op, task); err != nil {
		return nil, err
	}
	pr, err := q.db().AuditFleetReviewPRState(q.ctx(), db.AuditFleetReviewPRStateParams{
		Branch: branch, Number: strconv.FormatInt(op.Number, 10),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if pr.Field != "status" || pr.Source != caller.ID || pr.State != "OPEN" || pr.Head != op.Lease {
		return nil, fail(409, "Read current project-publishing status for the open PR and its exact remote head before requesting recovery review")
	}
	artifact, err := artifactRow(withTx(q), q.app, recovery.BundleArtifactId)
	if err != nil {
		return nil, err
	}
	if artifact.State != "stored" || artifact.Role != "original" || deref(artifact.ProjectID) != project ||
		deref(artifact.TaskID) != task || artifact.MediaType != reviewBundleMediaType ||
		artifact.Size <= 0 || !reviewBundleHash.MatchString(artifact.ContentHash) {
		return nil, fail(409, "Review recovery requires a stored original Git bundle from the owning task")
	}
	if !pr.ObservedAt.Valid || pr.ObservedAt.Time.Before(artifact.Created) {
		return nil, fail(409, "Refresh project-publishing status after saving the candidate bundle")
	}
	source, err := getExecution(q, deref(artifact.ExecutionID))
	if err != nil {
		return nil, err
	}
	if source.ProjectID != project || source.TaskID != task || source.SessionID != writer.ID || publicationExecutionBranch(prefix, source) != branch {
		return nil, fail(403, "Review recovery bundle must come from the owning writer's managed branch")
	}
	return &reviewRecoveryBinding{
		Request: *recovery, Branch: branch,
		Bundle: contract.ReviewBundleCheckout{ArtifactId: artifact.ID, Sha256: artifact.ContentHash, Size: artifact.Size},
	}, nil
}

func (b *reviewRecoveryBinding) matches(op *projectpublisher.Operation) bool {
	return b.Branch == op.Branch && b.Request.Number == op.Number && b.Request.ExpectedRemoteHeadSha == op.Lease
}

func checkAppRepublishOwnership(q *Request, op *projectpublisher.Operation, task string) error {
	owned, err := q.db().AuditFleetRepublishOwned(q.ctx(), db.AuditFleetRepublishOwnedParams{
		TaskID: task, Branch: op.Branch, Number: strconv.FormatInt(op.Number, 10),
	})
	if err != nil {
		return err
	}
	if !owned {
		return fail(403, "Rebase recovery requires this task's existing published PR and branch; resume its owning workspace or contact the orchestrator")
	}
	return checkAppPublishingVeto(q, op)
}
