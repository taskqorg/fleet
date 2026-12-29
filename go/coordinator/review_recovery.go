package main

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const reviewBundleMediaType = "application/x-git-bundle"

var reviewBundleHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

type reviewRecoveryBinding struct {
	Number int64                         `json:"number"`
	Lease  string                        `json:"lease"`
	Branch string                        `json:"branch"`
	Bundle contract.ReviewBundleCheckout `json:"bundle"`
}

func bindReviewRecovery(q *Request, r *contract.SessionStartRequest, project, task, head string) (*reviewRecoveryBinding, error) {
	recovery := r.ReviewRecovery
	if recovery == nil {
		return nil, nil
	}
	branch, callerID := deref(r.ReviewBranch), deref(r.CallerExecutionId)
	if head == "" || recovery.Number <= 0 || !forgeSHAPattern.MatchString(recovery.ExpectedRemoteHeadSha) ||
		head == recovery.ExpectedRemoteHeadSha || !forgeArtifactPattern.MatchString(recovery.BundleArtifactId) {
		return nil, fail(400, "Review recovery requires the candidate head, previous head, PR number and stored Git bundle")
	}
	if project != "fleet" || task == "" || q.agentRunProject != project || callerID == "" || q.agent != "execution:"+callerID {
		return nil, fail(403, "Review recovery requires the authenticated writer of the named Fleet task")
	}
	if err := acquireTxLock(q, appRecoveryLock); err != nil {
		return nil, err
	}
	if err := lockActiveAppSource(q, callerID); err != nil {
		return nil, err
	}
	caller, err := getExecution(q, callerID)
	if err != nil {
		return nil, err
	}
	writer, err := sessionByID(q, caller.SessionID)
	if err != nil {
		return nil, err
	}
	if caller.ProjectID != project || caller.TaskID != task || writer.ProjectID != project || writer.TaskID != task ||
		writer.Access != "write" || !isTrue(writer.Branch) || writer.ArchivedAt != nil || writer.DirectorAccessRevokedAt != nil {
		return nil, fail(403, "Review recovery requires the active owning writer and its task")
	}
	dispatch, err := executionGetAs[dispatchExecution](q, callerID)
	if err != nil {
		return nil, err
	}
	if !publishes(&dispatch) {
		return nil, fail(403, "Review recovery requires the writer's publishing grant")
	}
	current, prefix, err := loadPublishingSettings(q, project)
	if err != nil {
		return nil, err
	}
	frozen, frozenPrefix, err := forgeProjectSettings(q, caller, project)
	if err != nil {
		return nil, err
	}
	profile, _ := profileOf(caller.AgentConfig)
	for _, settings := range []runSettings{current.runSettings, frozen} {
		ref, ok := forgeSelectedRepoRef(settings, deref(caller.HostID))
		if !ok || !projectpublisher.Required(ref) || settings.Execution == nil || !settings.Execution.Forge ||
			len(settings.Execution.Profiles) != 0 && !slices.Contains(settings.Execution.Profiles, profile.ID) {
			return nil, fail(403, "Review recovery requires the Fleet repository publishing grant")
		}
	}
	if prefix != frozenPrefix || branch != publicationExecutionBranch(prefix, caller) {
		return nil, fail(403, "Review recovery branch differs from the current grant")
	}
	// Review recovery keeps the publish_draft receipt proof; the status-read proof is rebase recovery only (T-FLT-1211).
	owned, err := q.db().AuditFleetRepublishOwned(q.ctx(), db.AuditFleetRepublishOwnedParams{
		ProjectID: project, Target: "publishing:" + projectpublisher.Repo, TaskID: task, Branch: branch, Number: strconv.FormatInt(recovery.Number, 10), StatusProof: false,
	})
	if err != nil {
		return nil, err
	}
	if !owned {
		return nil, fail(403, "Review recovery requires this task's existing published PR and branch")
	}
	artifact, err := artifactRow(withTx(q), q.app, recovery.BundleArtifactId)
	if err != nil {
		return nil, err
	}
	if artifact.State != "stored" || artifact.Role != "original" || deref(artifact.ProjectID) != project ||
		deref(artifact.TaskID) != task || deref(artifact.ExecutionID) == "" || artifact.MediaType != reviewBundleMediaType ||
		artifact.Size <= 0 || !reviewBundleHash.MatchString(artifact.ContentHash) {
		return nil, fail(409, "Review recovery requires a stored original Git bundle from the owning task")
	}
	source, err := getExecution(q, *artifact.ExecutionID)
	if err != nil {
		return nil, err
	}
	if source.ProjectID != project || source.TaskID != task || source.SessionID != writer.ID || publicationExecutionBranch(prefix, source) != branch {
		return nil, fail(403, "Review recovery bundle must come from the owning managed workspace")
	}
	op := projectpublisher.Operation{Branch: branch, Number: recovery.Number, Head: recovery.ExpectedRemoteHeadSha, Base: "main"}
	ctx, cancel := context.WithTimeout(q.ctx(), 10*time.Second)
	defer cancel()
	if err := resolveAppMergeTarget(ctx, &op, projectpublisher.Authorize); err != nil {
		return nil, err
	}
	if err := checkAppPublishingVeto(q, project, &op); err != nil {
		return nil, err
	}
	return &reviewRecoveryBinding{
		Number: op.Number, Lease: op.Head, Branch: op.Branch,
		Bundle: contract.ReviewBundleCheckout{ArtifactId: artifact.ID, Sha256: artifact.ContentHash, Size: artifact.Size},
	}, nil
}

// reviewRecoveryTask binds the task of a reviewed rebase from the authenticated writer execution
// when the caller names none, so the review limits apply to the writer's own task.
func reviewRecoveryTask(q *Request, r *contract.SessionStartRequest, project, task string) string {
	callerID := deref(r.CallerExecutionId)
	if r.ReviewRecovery == nil || task != "" || callerID == "" || q.agent != "execution:"+callerID {
		return task
	}
	if e, _ := executionMaybe(q, callerID); e != nil && e.ProjectID == project {
		return e.TaskID
	}
	return task
}
