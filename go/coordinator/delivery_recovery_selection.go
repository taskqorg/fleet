package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const deliveryRecoverySelectionField = "delivery-recovery-selection"

var fleetDeliveryRepo = contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo}

type deliveryRecoverySelection struct {
	Selected         deliverySnapPR `json:"selected"`
	SupersededNumber int64          `json:"supersededNumber"`
	SupersededBranch string         `json:"supersededBranch"`
	SupersededHead   string         `json:"supersededHead"`
}

func (s deliveryRecoverySelection) supersededKey() string {
	return "github:github.com/" + githubPublicRepo + "#" + strconv.FormatInt(s.SupersededNumber, 10)
}

func (s deliveryRecoverySelection) retainedOpen(repo deliverySnapRepo) bool {
	revision := repo.CI.Changes[s.SupersededNumber]
	return !revision.Closed && revision.Branch == s.SupersededBranch && revision.Head == s.SupersededHead
}

func fleetDeliveryPRURL(number int64) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", githubPublicRepo, number)
}

func deliveryRecoverySelections(q *Request, tasks []string) (map[string]deliveryRecoverySelection, error) {
	rows, err := q.db().TaskDeliveryRecoverySelections(q.ctx(), tasks)
	if err != nil {
		return nil, err
	}
	out := make(map[string]deliveryRecoverySelection, len(rows))
	for _, row := range rows {
		var selection deliveryRecoverySelection
		if err := json.Unmarshal(row.Value, &selection); err != nil {
			return nil, err
		}
		out[row.TaskID] = selection
	}
	return out, nil
}

func (s deliveryRecoverySelection) installed(pr deliveryMergedPR, task db.Task, req taskCompletionReq, policy deliveryProjectPolicy) bool {
	destination := deref(task.ResultDestination)
	repo, _ := githubPRDestinationRepo(destination)
	if strings.Contains(destination, "/-/merge_requests/") || repo != "" && !strings.EqualFold(strings.Trim(repo, "`"), pr.Repo) {
		return false
	}
	return pr.Repo == githubPublicRepo && pr.URL == fleetDeliveryPRURL(pr.Number) &&
		pr.Number == s.Selected.Number && pr.HeadSHA == s.Selected.HeadSHA && pr.Branch == s.Selected.Branch &&
		(s.Selected.MergeSHA == "" || pr.MergeSHA == s.Selected.MergeSHA) &&
		installedSupersedingDelivery(pr, policy) && taskSelectsRetainedDelivery(task, req, pr, policy)
}

func (s deliveryRecoverySelection) snapshotInstallation(repo deliverySnapRepo, task db.Task, policy deliveryProjectPolicy) (deliveryMergedPR, bool) {
	req, err := taskAcceptancePolicy(task)
	if err != nil || repo.Problem != "" || !slices.Contains(repo.Projects, deref(task.ProjectID)) {
		return deliveryMergedPR{}, false
	}
	for _, item := range repo.Delivered {
		pr := item.deliveryMerge()
		pr.Delivered = item.SnapDelivered
		if s.installed(pr, task, req, policy) {
			return pr, true
		}
	}
	return deliveryMergedPR{}, false
}

func (s deliveryRecoverySelection) deliveryCandidates(row db.TaskDeliveryCandidatesRow, policy deliveryProjectPolicy, prs []deliveryMergedPR) []deliveryMergedPR {
	task := db.Task{ID: row.ID, ProjectID: &row.ProjectID, ResultDestination: &row.ResultDestination, CompletionRequirements: row.CompletionRequirements}
	req, err := taskAcceptancePolicy(task)
	if err != nil || !slices.ContainsFunc(prs, func(pr deliveryMergedPR) bool { return s.installed(pr, task, req, policy) }) {
		return prs
	}
	return slices.DeleteFunc(slices.Clone(prs), func(pr deliveryMergedPR) bool {
		return !pr.observedMerge && pr.URL == fleetDeliveryPRURL(s.SupersededNumber) &&
			pr.Branch == s.SupersededBranch && pr.HeadSHA == s.SupersededHead &&
			openRecoveryDeliveryStage(contract.DeliveryStage(pr.Stage))
	})
}

func recordDeliveryRecoverySelection(q *Request, taskID string, r contract.TaskDeliveryRecoverySelection) error {
	if r.SelectedNumber <= 0 || r.SupersededNumber <= 0 || r.SelectedNumber == r.SupersededNumber ||
		!contract.ValidPublishingSHA(r.SelectedHead) || !contract.ValidPublishingSHA(r.SupersededHead) {
		return fail(400, "Supply two distinct Fleet pull requests and their exact heads")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return err
	}
	t, err := taskRecoveryOperator(q, taskID)
	if err != nil {
		return err
	}
	if q.person == nil || (!fullAccess(q.person) && (deref(t.DirectedBy) != q.person.Email || !mayWriteProject(q.person))) {
		return fail(403, "An authorized task director or full-access operator must record the selection")
	}
	if t.State != db.TaskStateWaiting && t.State != db.TaskStateInProgress {
		return fail(409, "Delivery selection requires an in-progress or waiting task")
	}
	rows, err := q.db().DeliveryCIWorkers(q.ctx(), db.DeliveryCIWorkersParams{
		Repo: githubPublicRepo, Provider: fleetDeliveryRepo.Provider, Host: fleetDeliveryRepo.Host, Projects: []string{deref(t.ProjectID)},
	})
	if err != nil {
		return err
	}
	var selected, superseded db.DeliveryCIWorkersRow
	for _, row := range rows {
		if deref(row.TaskID) != taskID || row.Abandoned {
			continue
		}
		switch workerNumber(row.Number) {
		case r.SelectedNumber:
			selected = row
		case r.SupersededNumber:
			superseded = row
		}
	}
	if selected.Branch == "" || selected.Head != r.SelectedHead || superseded.Branch == "" ||
		superseded.Head != r.SupersededHead || superseded.State != "open" {
		return fail(409, "Both exact revisions must have managed publications on this task")
	}
	if executionID, ok := strings.CutPrefix(actor(q, ""), "execution:"); ok {
		run, err := getExecution(q, executionID)
		if err != nil {
			return err
		}
		if run.SessionID != "" && (run.SessionID == deref(selected.SessionID) || run.SessionID == deref(superseded.SessionID)) {
			return fail(403, "A publishing conversation cannot select its own delivery revision")
		}
	}
	selection := deliveryRecoverySelection{
		Selected:         deliverySnapPR{deliveryMergedPR: deliveryMergedPR{Number: r.SelectedNumber, HeadSHA: r.SelectedHead, Branch: selected.Branch}},
		SupersededNumber: r.SupersededNumber, SupersededHead: r.SupersededHead, SupersededBranch: superseded.Branch,
	}
	snap, err := savedDeliverySnapshot(q)
	if err != nil {
		return err
	}
	repo := snap.Repos[githubPublicRepo]
	pr, ok := selection.snapshotInstallation(repo, t, deliveryPolicyForProject(q, deref(t.ProjectID)))
	if !ok {
		return fail(409, "The selected pull request has no matching verified installation")
	}
	if !selection.retainedOpen(repo) {
		return fail(409, "The superseded revision needs a matching open delivery observation")
	}
	reviewed, err := deliveryRecoveryReviewed(q, deref(t.ProjectID), fleetDeliveryRepo, selected.Branch, r.SelectedHead)
	if err != nil {
		return err
	}
	if !reviewed {
		return fail(409, "The selected pull request needs recorded exact-head review")
	}

	selection.Selected = deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true}
	prior, err := deliveryRecoverySelections(q, []string{taskID})
	if err != nil {
		return err
	}
	old := prior[taskID]
	if !sameDeliveryRef(&old.Selected.deliveryMergedPR, &pr) || old.Selected.ReleaseTarget != pr.ReleaseTarget ||
		old.SupersededNumber != r.SupersededNumber || old.SupersededBranch != superseded.Branch || old.SupersededHead != r.SupersededHead {
		if err := audit(q, "task:"+taskID, deliveryRecoverySelectionField, prior[taskID], selection, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
		}
	}
	if err := clearSupersededRecovery(q, t, selection.supersededKey(), r.SupersededHead); err != nil {
		return err
	}
	return wakeTask(q, taskID)
}

func supersededRecoveryRevision(q *Request, t db.Task, change, branch, head string, requireRetainedOpen bool, current *deliverySnapRepo) (bool, error) {
	selections, err := deliveryRecoverySelections(q, []string{t.ID})
	if err != nil {
		return false, err
	}
	s, ok := selections[t.ID]
	if !ok || s.supersededKey() != change || s.SupersededHead != head || branch != "" && s.SupersededBranch != branch {
		return false, nil
	}
	if current == nil {
		snap, err := savedDeliverySnapshot(q)
		if err != nil {
			return false, err
		}
		repo := snap.Repos[githubPublicRepo]
		current = &repo
	}
	if requireRetainedOpen && !s.retainedOpen(*current) {
		return false, nil
	}
	_, installed := s.snapshotInstallation(*current, t, deliveryPolicyForProject(q, deref(t.ProjectID)))
	return installed, nil
}

func clearSupersededRecovery(q *Request, t db.Task, change, head string) error {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.Source != "task-recovery" || deref(p.ProjectID) != deref(t.ProjectID) ||
		jsonPathString(p.Data, "change") != change || jsonPathString(p.Data, "head") != head ||
		isClosedChangeProblem(p, deliveryRecoveryCause) {
		return nil
	}
	if p.QuestionID != nil {
		row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && row.State == db.QuestionStateOpen {
			var d workStallDecision
			if lenientDecode(row.Data, &d) != nil || d.ProblemID != p.ID || d.ClosedChange != nil ||
				deref(row.TaskID) != t.ID || deref(row.ProjectID) != deref(t.ProjectID) ||
				row.SessionID != nil || row.ExecutionID != nil || !isDeliveryCancelDecision(row, d) {
				return nil
			}
		}
	}
	return problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", "The authorized installed delivery selection supersedes this exact revision")
}
