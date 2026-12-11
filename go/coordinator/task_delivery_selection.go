package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

type taskDeliverySelection struct {
	Request         contract.TaskDeliverySelection `json:"request"`
	Selected        deliveryMergedPR               `json:"selected"`
	DuplicateBranch string                         `json:"duplicateBranch"`
	DuplicateChange string                         `json:"duplicateChange"`
}

func taskDeliverySelections(q *Request, taskIDs []string) (map[string]taskDeliverySelection, error) {
	rows, err := q.db().TaskDeliverySelections(q.ctx(), taskIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]taskDeliverySelection, len(rows))
	for _, row := range rows {
		var selection taskDeliverySelection
		if err := json.Unmarshal(row.Selection, &selection); err != nil {
			return nil, err
		}
		out[row.TaskID] = selection
	}
	return out, nil
}

func selectionRequestRef(prURL string) (contract.RepoRef, int64, bool) {
	remote, number, gitlab := strings.Cut(prURL, "/-/merge_requests/")
	provider := "gitlab"
	if !gitlab {
		remote, number, _ = strings.Cut(prURL, "/pull/")
		provider = "github"
	}
	ref, ok := contract.ParseRepoRemote(remote, provider, "")
	n := workerNumber(number)
	return ref, n, ok && n > 0 && publishingGCURL(ref, n) == prURL
}

func selectionInstalled(pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	if strings.EqualFold(pr.Repo, githubPublicRepo) {
		return installedSupersedingDelivery(pr, policy)
	}
	return gitLabMerge(pr) && pr.GitLab != nil && taskDeliveryInstalled(pr) && deliveryRepositoryAllowed(policy, pr)
}

func (s taskDeliverySelection) installed(pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	return s.matchesSelected(pr) && selectionInstalled(pr, policy)
}

func (s taskDeliverySelection) matchesSelected(pr deliveryMergedPR) bool {
	return s.Selected.Number != 0 && pr.URL == s.Selected.URL && pr.Branch == s.Selected.Branch &&
		pr.HeadSHA == s.Selected.HeadSHA && pr.MergeSHA == s.Selected.MergeSHA
}

func (s taskDeliverySelection) excludes(change, branch, head string) bool {
	return s.DuplicateChange == change && s.DuplicateBranch == branch && s.Request.DuplicateHeadSha == head
}

func recordTaskDeliverySelection(q *Request, taskID string, r contract.TaskDeliverySelection) error {
	ref, number, valid := selectionRequestRef(r.PrUrl)
	duplicateRef, duplicateNumber, duplicateValid := selectionRequestRef(r.DuplicatePrUrl)
	if !valid || !duplicateValid || ref != duplicateRef || number == duplicateNumber ||
		!validCommitSHA(r.HeadSha) || !validCommitSHA(r.DuplicateHeadSha) {
		return fail(400, "Expected two distinct request URLs in one repository and their exact head SHAs")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return err
	}
	t, err := taskRecoveryOperator(q, taskID)
	if err != nil {
		return err
	}
	if q.person == nil || q.agent != "" || q.person.MachineProjects != nil ||
		(!q.person.Owner && q.person.Email != deref(t.DirectedBy)) {
		return fail(403, "Only the task director or Fleet owner can record a delivery selection")
	}
	selections, err := taskDeliverySelections(q, []string{taskID})
	if err != nil {
		return err
	}
	previous := selections[taskID]
	if previous.Request == r {
		return nil
	}
	project := deref(t.ProjectID)
	workers, err := q.db().DeliveryCIWorkers(q.ctx(), db.DeliveryCIWorkersParams{
		Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Projects: []string{project},
	})
	if err != nil {
		return err
	}
	selected, duplicate := managedSelectionWorker(workers, taskID, number), managedSelectionWorker(workers, taskID, duplicateNumber)
	if selected == nil || selected.Head != r.HeadSha || duplicate == nil || duplicate.Head != r.DuplicateHeadSha ||
		(duplicate.State != "open" && duplicate.State != "opened") {
		return fail(409, "The exact task publications were not found or the duplicate is no longer open")
	}
	snapshot, err := taskDeliverySelectionSnapshot(q)
	if err != nil {
		return err
	}
	if selectionSnapshotContradicts(snapshot, ref, project, duplicateNumber, *duplicate) {
		return fail(409, "A newer forge observation contradicts the duplicate publication")
	}
	proof, err := selectedInstallation(q, t, ref, r, selected.Branch, snapshot)
	if err != nil {
		return err
	}
	reviewed, err := deliveryRecoveryReviewed(q, project, ref, proof.Branch, proof.HeadSHA)
	if err != nil {
		return err
	}
	if !reviewed {
		return fail(409, "The selected delivery lacks recorded exact-head review")
	}
	target := deliveryRecoveryTarget{ref: ref, worker: *duplicate}
	selection := taskDeliverySelection{Request: r, Selected: proof, DuplicateBranch: duplicate.Branch, DuplicateChange: target.key()}
	if err := audit(q, "task:"+taskID, "delivery-selection", previous, selection, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return err
	}
	if err := observeTaskDeliveriesFor(q, snapshot.state().repos, taskID); err != nil {
		return err
	}
	if err := retireSupersededDeliveryProblem(q, t, target.key(), r.DuplicateHeadSha); err != nil {
		return err
	}
	return wakeTask(q, taskID)
}

func managedSelectionWorker(rows []db.DeliveryCIWorkersRow, taskID string, number int64) *db.DeliveryCIWorkersRow {
	for i := range rows {
		row := &rows[i]
		if deref(row.TaskID) == taskID && row.Number == strconv.FormatInt(number, 10) &&
			!row.Abandoned && row.Branch != "" {
			return row
		}
	}
	return nil
}

func taskDeliverySelectionSnapshot(q *Request) (deliverySnapshot, error) {
	var snapshot deliverySnapshot
	raw, err := q.db().DeliverySnapshotGet(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	err = json.Unmarshal(raw, &snapshot)
	return snapshot, err
}

func selectedInstallation(q *Request, t db.Task, ref contract.RepoRef, r contract.TaskDeliverySelection, branch string, snapshot deliverySnapshot) (deliveryMergedPR, error) {
	project := deref(t.ProjectID)
	policy := deliveryPolicyForProject(q, project)
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return deliveryMergedPR{}, err
	}
	eligible := func(pr deliveryMergedPR) bool {
		return pr.URL == r.PrUrl && pr.HeadSHA == r.HeadSha && pr.Branch == branch &&
			selectionInstalled(pr, policy) && selectionCompatible(t, req, pr, policy)
	}
	row, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err == nil && deref(row.ProjectID) == project {
		pr, err := scopedRetainedDelivery(q, row)
		if err != nil || eligible(pr) {
			return pr, err
		}
		if pr.URL == r.PrUrl && pr.HeadSHA == r.HeadSha && pr.Branch == branch && pr.RollbackConfirmed {
			return deliveryMergedPR{}, fail(409, "The selected installation was rolled back")
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return deliveryMergedPR{}, err
	}
	pr, err := selectionSnapshotInstallation(q, ref, project, snapshot, eligible)
	if err != nil || pr.Number != 0 {
		return pr, err
	}
	return deliveryMergedPR{}, fail(409, "The selected request has no matching verified installation under current task requirements")
}

func selectionSnapshotInstallation(q *Request, ref contract.RepoRef, project string, snapshot deliverySnapshot, eligible func(deliveryMergedPR) bool) (deliveryMergedPR, error) {
	if repo, ok := selectionSnapshotRepo(snapshot, ref, project); ok {
		for _, item := range repo.Delivered {
			pr := item.deliveryMerge()
			pr.Delivered = item.SnapDelivered
			if gitLabMerge(pr) {
				d, err := parseGitLabDeployment(projectSettingsOf(q, project)["delivery"])
				if err != nil {
					return deliveryMergedPR{}, err
				}
				pr = applyGitLabInstallation(d, pr, repo.GitLabInstalls[project][pr.MergeSHA])
			}
			if eligible(pr) {
				return pr, nil
			}
		}
	}
	return deliveryMergedPR{}, nil
}

func selectionSnapshotRepo(snapshot deliverySnapshot, ref contract.RepoRef, project string) (deliverySnapRepo, bool) {
	key := deliveryBlocker{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug}.repositoryKey()
	repo := snapshot.Repos[key]
	return repo, slices.Contains(repo.Projects, project) && repo.Problem == ""
}

func selectionSnapshotContradicts(snapshot deliverySnapshot, ref contract.RepoRef, project string, number int64, w db.DeliveryCIWorkersRow) bool {
	repo, ok := selectionSnapshotRepo(snapshot, ref, project)
	if !ok {
		return false
	}
	if revision, found := repo.CI.Changes[number]; found {
		return repo.CI.ReadAt.After(w.ReadyAt) && (revision.Closed ||
			revision.Branch != "" && revision.Branch != w.Branch || revision.Head != "" && revision.Head != w.Head)
	}
	return repo.CI.OpenListComplete && repo.CI.OpenListReadAt.After(w.ReadyAt)
}

func selectionRecoveryHead(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation, readErr error) (string, error) {
	if o.open && !o.closed && !o.merged {
		return o.head, nil
	}
	if readErr == nil || o.head != "" {
		return "", nil
	}
	snapshot, err := taskDeliverySelectionSnapshot(q)
	if err != nil {
		return "", err
	}
	w := target.worker
	repo, ok := selectionSnapshotRepo(snapshot, target.ref, deref(w.ProjectID))
	revision, found := repo.CI.Changes[workerNumber(w.Number)]
	if ok && found && !repo.CI.ReadAt.Before(w.ReadyAt) && !revision.Closed &&
		revision.Branch == w.Branch && revision.Head == w.Head {
		return w.Head, nil
	}
	return "", nil
}

func selectionCompatible(t db.Task, req taskCompletionReq, pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	destination := strings.TrimSpace(deref(t.ResultDestination))
	if ref, _, ok := selectionRequestRef(destination); ok && ref.Provider == "gitlab" && destination != pr.URL {
		return false
	}
	return taskSelectsRetainedDelivery(t, req, pr, policy)
}

func installedTaskDeliverySelection(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (taskDeliverySelection, error) {
	if deref(proof.ProjectID) != deref(t.ProjectID) {
		return taskDeliverySelection{}, nil
	}
	selections, err := taskDeliverySelections(q, []string{t.ID})
	if err != nil {
		return taskDeliverySelection{}, err
	}
	selection := selections[t.ID]
	current, err := selection.current(q, t, proof, pr)
	if !current || err != nil {
		return taskDeliverySelection{}, err
	}
	return selection, nil
}

func (s taskDeliverySelection) current(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (bool, error) {
	if s.Selected.Number == 0 || deref(proof.ProjectID) != deref(t.ProjectID) {
		return false, nil
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	req, err := taskAcceptancePolicy(t)
	if err != nil || !selectionCompatible(t, req, s.Selected, policy) {
		return false, nil
	}
	if s.matchesSelected(pr) && pr.Stage != "ambiguous" {
		return s.installed(pr, policy), nil
	}
	// Competing matches can occupy the task's retained proof. They retain
	// their normal acceptance fences while the snapshot proves this selection.
	snapshot, err := taskDeliverySelectionSnapshot(q)
	if err != nil {
		return false, err
	}
	ref, _, ok := selectionRequestRef(s.Request.PrUrl)
	if !ok {
		return false, nil
	}
	proven, err := selectionSnapshotInstallation(q, ref, deref(t.ProjectID), snapshot, func(candidate deliveryMergedPR) bool {
		return s.installed(candidate, policy)
	})
	return proven.Number != 0, err
}

func (s taskDeliverySelection) excludesActivity(q *Request, taskID, repoKey string, number int64, branch, head string) (bool, error) {
	if s.DuplicateBranch != branch || s.Request.DuplicateHeadSha != head {
		return false, nil
	}
	ref, n, ok := selectionRequestRef(s.Request.DuplicatePrUrl)
	key := deliveryBlocker{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug}.repositoryKey()
	if !ok || n != number || key != repoKey {
		return false, nil
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return false, err
	}
	return s.currentForTask(q, t, nil)
}

func (s taskDeliverySelection) currentForTask(q *Request, t db.Task, observed []deliveryMergedPR) (bool, error) {
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return false, err
	}
	for _, candidate := range observed {
		if s.matchesSelected(candidate) && (candidate.RollbackConfirmed || confirmedRolloutRollback(s.Selected, candidate.ObservedOn)) {
			return false, nil
		}
	}
	return s.current(q, t, proof, pr)
}

func retireSupersededDeliveryProblem(q *Request, t db.Task, change, head string) error {
	const reason = "An authorized installed delivery selection supersedes this exact change"
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.Source != "task-recovery" || deref(p.ProjectID) != deref(t.ProjectID) ||
		jsonPathString(p.Data, "change") != change || jsonPathString(p.Data, "head") != head {
		return nil
	}
	if p.QuestionID != nil {
		row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && row.State == db.QuestionStateOpen {
			var decision workStallDecision
			if lenientDecode(row.Data, &decision) != nil || decision.ProblemID != p.ID ||
				deref(row.TaskID) != t.ID || deref(row.ProjectID) != deref(t.ProjectID) ||
				row.SessionID != nil || row.ExecutionID != nil ||
				!isDeliveryCancelDecision(row, decision) || decision.ClosedChange != nil {
				return nil
			}
			if err := withdrawLifecycleDecision(q, row.ID, t.ProjectID, reason); err != nil {
				return err
			}
		}
	}
	return problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", reason)
}
