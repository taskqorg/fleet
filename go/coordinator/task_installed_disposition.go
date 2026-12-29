package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type taskAcceptancePolicyView struct {
	requirements taskCompletionReq
	err          error
	human        bool
	visual       bool
	minorUI      bool
}

func acceptancePolicyView(t db.Task) taskAcceptancePolicyView {
	req, err := taskAcceptancePolicy(t)
	return taskAcceptancePolicyView{
		requirements: req, err: err, human: err == nil && req.Acceptance == "human",
		visual: designImpactOf(t.CompletionRequirements) == "visual", minorUI: minorUITask(t),
	}
}

func (p taskAcceptancePolicyView) autoAccept(pr deliveryMergedPR) bool {
	return p.err == nil && !p.human && !p.visual && (!p.minorUI || backendOnlyInstalledChange(pr)) &&
		(p.requirements.AutoAccept == nil || *p.requirements.AutoAccept)
}

type installedTaskDisposition struct {
	delivery deliveryMergedPR
	policy   taskAcceptancePolicyView
	project  deliveryProjectPolicy
	blocked  string
}

// evaluateInstalledDisposition is read-only. Controls apply their changes under
// TaskLifecycleLock and evaluate the same retained installation again.
func evaluateInstalledDisposition(q *Request, t db.Task, cache *recoveryReadinessCache, now time.Time) (installedTaskDisposition, error) {
	d := installedTaskDisposition{policy: acceptancePolicyView(t), project: deliveryPolicyForProject(q, deref(t.ProjectID))}
	_, pr, installed, err := retainedTaskInstallation(q, t, cache)
	if err != nil || !installed || t.AcceptedAt != nil {
		return d, err
	}
	d.delivery = pr
	if t.State == db.TaskStatePaused || t.HeldBy != nil {
		d.blocked = "The task is paused or held. Resume or release it first."
		return d, nil
	}
	if wait, err := scheduledStallObservation(q, t, now); err != nil || wait.Reason != "" {
		d.blocked = wait.Reason
		return d, err
	}
	return d, nil
}

func (d installedTaskDisposition) autoAccept(explicit bool) bool {
	return d.blocked == "" && d.project.autoAccept && (!explicit || d.project.autoAcceptConfigured) && d.policy.autoAccept(d.delivery)
}

func (d installedTaskDisposition) ready() error {
	if d.blocked != "" {
		return fail(409, d.blocked)
	}
	return nil
}

func installedChangeLabel(pr deliveryMergedPR) string {
	change, installed := fmt.Sprintf("PR #%d", pr.Number), firstString(pr.ReleaseTarget, pr.MergeSHA)
	if isGitLabDelivery(pr) {
		change = fmt.Sprintf("MR !%d", pr.Number)
		if pr.GitLab != nil {
			installed = pr.GitLab.SHA
		}
	}
	return fmt.Sprintf("%s in %s is installed. Published head %s. Installed revision %s.",
		change, pr.Repo, pr.HeadSHA, installed)
}

// installedHumanOffer selects an installed change, independently of result
// selection. The recorded gap must still match when a person accepts it.
func installedHumanOffer(q *Request, t db.Task, pending bool) (deliveryMergedPR, string, error) {
	var none deliveryMergedPR
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil || d.delivery.URL == "" {
		return none, "", err
	}
	pr := d.delivery
	if err := d.ready(); err != nil {
		return none, "", err
	}
	if !openTask[string(t.State)] {
		return none, "", fail(409, "The task is closed.")
	}
	active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &t.ID)
	if err != nil {
		return none, "", err
	}
	if pending || active {
		return none, "", fail(409, "Task work or a queued continuation is still pending.")
	}
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		if err == nil {
			err = fail(409, "The task has an unresolved "+reason)
		}
		return none, "", err
	}
	if err := experimentRefusal(q, t.ID, nil); err != nil {
		return none, "", err
	}
	if d.policy.err != nil || !deliveryRepositoryAllowed(d.project, pr) || !taskSelectsRetainedDelivery(t, d.policy.requirements, pr, d.project) {
		return none, "", fail(409, installedChangeLabel(pr)+" Correct the task's acceptance requirements or linked change.")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, "", err
	}
	if !d.policy.visual && !d.policy.minorUI && !d.policy.human &&
		latest.Observation == db.ObservationConfirmed && deref(latest.Problem) != "unknown:abandoned" {
		return none, "", nil
	}
	if err := checkInstalledGapPrerequisites(q, t, pr, latest.ID); err != nil {
		return none, "", err
	}
	publication, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, "", err
	}
	mergedAt, mergedErr := time.Parse(time.RFC3339, pr.MergedAt)
	if mergedErr == nil && publication.PublishedAt.After(mergedAt) &&
		(publication.Number != pr.Number || publication.HeadSha != pr.HeadSHA ||
			!strings.EqualFold(publication.Repo, pr.Repo) || !strings.EqualFold(publication.Host, urlHost(pr.URL))) {
		return none, "", fail(409, fmt.Sprintf("%s The task later published change #%d in %s at head %s.",
			installedChangeLabel(pr), publication.Number, publication.Repo, publication.HeadSha))
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: latest.SessionID})
	if err != nil || reply {
		if err == nil {
			err = fail(409, "An answer continuation is pending.")
		}
		return none, "", err
	}
	if err := checkRecoveryOriginalUpload(q, t, pr); err != nil {
		return none, "", err
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, "", pr)
	if err != nil || rejected {
		if rejected {
			err = fail(409, installedChangeLabel(pr)+" A person reopened this result.")
		}
		return none, "", err
	}
	var gaps []string
	check, err := taskLiveCheck(t)
	if err != nil {
		return none, "", err
	}
	if check != "" {
		verified, err := taskDeliveryVerified(q, t, check, pr)
		if err != nil {
			return none, "", err
		}
		if !verified {
			gaps = append(gaps, "No passing live check for this installation ("+check+").")
		}
	}
	record := func(err error) error {
		var refusal *HTTPError
		if errors.Is(err, errPurgedOriginal) || errors.Is(err, errPurgedPublisherOriginal) ||
			errors.Is(err, errUnstoredPublisherOriginal) {
			return err
		}
		if errors.As(err, &refusal) && refusal.Code == 409 {
			gaps = append(gaps, refusal.Msg)
			return nil
		}
		return err
	}
	_, _, err = selectDeliveredResult(q, t, pr, false)
	if len(gaps) > 0 && errors.Is(err, errAcceptanceLiveCheckProof) {
		// Live proof gates ordinary selection before it reaches the publisher.
		// Read that publisher independently to disclose missing design evidence.
		if d.policy.visual || d.policy.minorUI {
			_, err = visualPublishedResult(q, t, pr, !deliverySuppliesResult(t, pr), false, false)
		} else {
			err = checkDeliveredImplementationReport(q, t, pr)
		}
	}
	if err := record(err); err != nil {
		return none, "", err
	}
	if len(gaps) > 0 && latestEndedFailed(latest) {
		summary, err := failedTurnSummary(q, latest)
		if err != nil {
			return none, "", err
		}
		gaps = append(gaps, "The latest turn reported: "+truncateRunes(summary, 500))
	}
	if len(gaps) == 0 {
		return none, "", nil
	}
	return pr, strings.Join(gaps, " "), nil
}

func checkInstalledGapPrerequisites(q *Request, t db.Task, pr deliveryMergedPR, latestID string) error {
	if needsDesignSelection(t) {
		choice, err := designSelection(q, t)
		if err != nil {
			return err
		}
		if !hasDesignSelection(choice) {
			return fail(409, "The Fleet owner must select a design before acceptance.")
		}
	}
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: urlHost(pr.URL),
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if needsDesignSelection(t) {
		if publisher.ExecutionID == "" {
			return fail(409, "Fleet has no publishing receipt for the exact installed visual change.")
		}
		if _, err := visualResultAdmissions(q, t, publisher.ExecutionID); err != nil {
			return err
		}
	}
	for _, id := range []string{publisher.ExecutionID, latestID} {
		if id == "" {
			continue
		}
		deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
			ExecutionID: &id, TaskID: &t.ID, ProjectID: t.ProjectID,
		})
		if err != nil {
			return err
		}
		if deleted {
			return errPurgedOriginal
		}
	}
	return nil
}

func retainInstalledHumanOffer(q *Request, t db.Task, pr deliveryMergedPR, gap, by string) error {
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	text := installedChangeLabel(pr) + " " + gap + " Accepting records these items as unverified."
	return retainDeliveredResult(q, t.ID, "", text, by,
		jsonBytes(questionData{Delivery: &pr, HumanOnly: true, InstalledGap: gap, ArtifactIds: []string{}}), open)
}

// Only complete provider observations can narrow minor UI acceptance. Unknown
// paths, renames out of UI and any non-backend path keep the evidence gate.
type installedChangedFile struct {
	Path     string `json:"filename"`
	Previous string `json:"previous_filename,omitempty"`
	Status   string `json:"status"`
}

func backendOnlyInstalledChange(pr deliveryMergedPR) bool {
	if !taskDeliveryInstalled(pr) || len(pr.ChangedFiles) == 0 {
		return false
	}
	backend := func(path string) bool {
		return strings.HasPrefix(path, "go/") &&
			(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".sql"))
	}
	for _, file := range pr.ChangedFiles {
		if !backend(file.Path) || file.Previous != "" && !backend(file.Previous) {
			return false
		}
		switch file.Status {
		case "added", "removed", "modified", "changed":
		case "renamed", "copied":
			if file.Previous == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func mayAcceptInstalledGap(q *Request, t db.Task, pr deliveryMergedPR) bool {
	if !mayEditProject(q) || !mayDecideTask(q, t.ID) {
		return false
	}
	// Only the owner, or an agent that acts for the owner, may waive screenshot
	// evidence when UI scope is known to include UI or could not be established.
	return !minorUITask(t) || backendOnlyInstalledChange(pr) || q.person.Owner
}

// A reopened, rejected installation stays rejected. When the old turn cannot
// be continued, use the managed fresh-writer admission and its publishing fence.
func planReopenedInstalledWork(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, operatorRetry bool) (*deliveryMergedPR, error) {
	if !operatorRetry || !taskAwaitingRecovery(t) || !answersInPerson(q) ||
		latest.Observation == db.ObservationConfirmed {
		return nil, nil
	}
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil || d.delivery.URL == "" {
		return nil, err
	}
	rejections, err := q.db().TaskDeliveryRejections(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range rejections {
		var data questionData
		if json.Unmarshal(r.Data, &data) == nil && data.HumanOnly && data.Delivery != nil && sameRejectedDelivery(*data.Delivery, d.delivery) {
			if err := d.ready(); err != nil {
				return nil, err
			}
			worker := presetSettingsOf(projectSettingsOf(q, deref(t.ProjectID))).Roles["worker"]
			if worker == "" || roleProfile(q, worker) == nil {
				return nil, fail(409, "Configure the project's worker role before retrying the reopened task.")
			}
			if _, err := taskRetryDirector(q, t); err != nil {
				return nil, err
			}
			return &d.delivery, nil
		}
	}
	return nil, nil
}

func startReopenedInstalledWork(q *Request, t db.Task, p db.Problem, pr deliveryMergedPR, reason string) (*string, error) {
	director, err := taskRetryDirector(q, t)
	if err != nil {
		return nil, err
	}
	req := contract.SessionStartRequest{
		ProjectId: t.ProjectID, TaskId: &t.ID, Role: ptr("worker"), Access: ptr(contract.SessionAccess("write")),
		Branch: ptr(true), StartFresh: ptr(true),
		RequestId: ptr(fmt.Sprintf("reopen-installed:%s:%d", p.ID, p.Reopened)),
		Text: ptr(installedChangeLabel(pr) + " A person reopened this result: " + reason +
			" Work from the current base on the new managed branch. Preserve the earlier installation and its records."),
	}
	person, body := q.person, q.body
	defer borrowsPerson(q)()
	q.person, q.body = director, jsonBytes(req)
	start, err := sessionStart(q, &req)
	q.person, q.body = person, body
	if err != nil {
		return nil, err
	}
	var executionID string
	if err := json.Unmarshal(start.ExecutionId, &executionID); err != nil || executionID == "" {
		return nil, fail(409, "Fleet could not start the fresh worker turn.")
	}
	if err := audit(q, "task:"+t.ID, "reopen_work", pr, executionID,
		auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
		return nil, err
	}
	return &executionID, nil
}
