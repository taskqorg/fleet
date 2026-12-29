package main

import (
	"encoding/json"
	"errors"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The owner's merge (docs/contracts/project-publishing.md#the-owners-merge): in a project without auto-merge a live-deploy
// card for the exact head of the task's change is the owner's, and the owner's yes makes Fleet request that merge.
const (
	ownerMergeApproval = "merge"
	ownerMergeYes      = "Merge and deploy"
	ownerMergeOnlyYes  = "Merge this commit" // no deployment is on record
	ownerMergeRequest  = "owner-merge:"      // the request ID of the approved merge, before the ID of its card
)

// ownerMergeState reads the task's change. over: why the card's commit is no longer the one to merge. wait: what it lacks.
func ownerMergeState(q *Request, project, task string, card approvalScope) (pr db.TaskLatestPublishedPRRow, over, wait string, err error) {
	pr, err = q.db().TaskLatestPublishedPR(q.ctx(), task)
	if errors.Is(err, pgx.ErrNoRows) {
		return pr, supersededDeliveryQuestion, "", nil
	}
	if err != nil {
		return pr, "", "", err
	}
	pr, closed, err := observedReviewConvergencePR(q, project, pr)
	switch {
	case err != nil:
		return pr, "", "", err
	case closed:
		return pr, mergedDeliveryQuestion, "", nil
	case pr.HeadSha != card.Version || card.Action == ownerMergeApproval && pr.Url != card.Where:
		return pr, changedDeliveryHead, "", nil
	}
	if card.Action == ownerMergeApproval {
		if only, err := ownerMergeOnly(q, project, pr); err != nil || only != card.MergeOnly {
			return pr, "Whether this merge deploys has changed since this card", "", err
		}
	}
	if wait, err = failedReviewRefusal(q, task, pr.HeadSha); err != nil || wait != "" {
		return pr, "", wait, err
	}
	changes, err := selectTaskDeliveryChanges(q, []string{task}, true, nil)
	if err != nil {
		return pr, "", "", err
	}
	reviewed, err := recordedPublishingReview(q, project, ownerMergeChange(project, pr).ref, pr.Branch, pr.HeadSha, true)
	// A coordinator that has not read the forge since its start knows no stage: the host and the forge still check the head.
	if c := changes[task]; !reviewed || c.head == pr.HeadSha && (c.draft || c.stage != contract.DeliveryStagePrOpen) {
		wait = "This commit is not ready to merge: it needs a ready change, passed checks and a passed independent review"
	}
	return pr, "", wait, err
}

// failedReviewRefusal says that the commit's newest delivered independent review is a Fail, and names its report.
func failedReviewRefusal(q *Request, task, head string) (string, error) {
	r, err := failedReviewForHead(q, task, head)
	if err != nil || r.ArtifactID == "" {
		return "", err
	}
	return "The newest independent review of this commit failed (report " + r.ArtifactID + ")", nil
}

// ownerMergeOnly: the target branch, when the project's settings name no deploy jobs for it; "" when the merge deploys.
func ownerMergeOnly(q *Request, project string, pr db.TaskLatestPublishedPRRow) (string, error) {
	branch := firstString(pr.BaseBranch, "main")
	d, err := parseGitLabDeployment(projectSettingsOf(q, project)["delivery"])
	if err != nil || d != nil && (d.Branch == "" || d.Branch == branch) {
		return "", err
	}
	return branch, nil
}

func (a approvalScope) mergeYes() string {
	if a.MergeOnly != "" {
		return ownerMergeOnlyYes
	}
	return ownerMergeYes
}

func (a approvalScope) mergeEffect(lang string) string {
	if a.MergeOnly != "" {
		return say(lang, "effectMergeOnly", a.MergeOnly)
	}
	return say(lang, "effectMerge", "")
}

func ownerMergeChange(project string, pr db.TaskLatestPublishedPRRow) forgeChange {
	return forgeChange{project, contract.RepoRef{Provider: pr.Provider, Host: pr.Host, Slug: pr.Repo}, pr.Number}
}

// ownerMergeForge reads what only the forge knows: the result of the commit's checks, from GitLab now or else from the
// last status, and who stopped the change before.
func ownerMergeForge(q *Request, project, task string, pr db.TaskLatestPublishedPRRow) (wait, stop string, err error) {
	c := ownerMergeChange(project, pr)
	pubMu.Lock()
	rec := pubRecords[publishingRecordKey(project, contract.PublishingRecord{Provider: contract.PublishingProvider(pr.Provider), Host: pr.Host, Repo: pr.Repo, Number: pr.Number})]
	pubMu.Unlock()
	state, head := deref(rec.ChecksState), deref(rec.HeadSha)
	if pr.Provider == "gitlab" {
		read, ok := q.forgeReads[c]
		if !ok {
			return "", "", &forgeReadNeeded{c}
		}
		if read.err == nil {
			state, head = read.pr.checks, read.pr.HeadSHA
		}
	}
	if stage, known := observedPublishingCheck(state); !known || head != pr.HeadSha || stage != contract.ThreadDeliveryStagePrOpen {
		return "Fleet cannot read that the checks of this commit passed", "", nil
	}
	stops, read, err := knownHumanStops(q, task, c)
	if err == nil && !read {
		err = &forgeStopsNeeded{c}
	}
	if err != nil || len(stops) == 0 {
		return "", "", err
	}
	return "", strings.TrimSuffix(humanStopReason(c, stops), ". "+forgeStopRelease), nil
}

// ownerMergeProject: the project publishes changes and leaves every merge to the owner. Its writers get approval_ask.
func ownerMergeProject(q *Request, project string) (bool, error) {
	s, _, err := loadPublishingSettings(q, project)
	return err == nil && !s.autoMerge() && s.Execution != nil && s.Execution.Forge, err
}

// bindOwnerMerge makes the owner's merge card of a live-deploy card whose version is the head of the task's open change.
func bindOwnerMerge(q *Request, project, task string, scope *approvalScope) error {
	if scope.Action != "live-deploy" || task == "" || !contract.ValidPublishingSHA(scope.Version) {
		return nil
	}
	if ok, err := ownerMergeProject(q, project); err != nil || !ok {
		return err
	}
	pr, over, wait, err := ownerMergeState(q, project, task, *scope)
	if err != nil || over != "" && over != changedDeliveryHead {
		return err // no open change: an ordinary card
	}
	if over+wait == "" {
		wait, scope.Stop, err = ownerMergeForge(q, project, task, pr)
	}
	if err != nil {
		return err
	}
	if over+wait != "" {
		return fail(409, over+wait+". Read project-publishing status, then ask for the current head")
	}
	if scope.Rollback == "" {
		return fail(400, "Name the way back in rollback")
	}
	if scope.MergeOnly, err = ownerMergeOnly(q, project, pr); err != nil {
		return err
	}
	scope.What, scope.Rollback = strings.Join(strings.Fields(scope.What), " "), strings.Join(strings.Fields(scope.Rollback), " ")
	scope.Action, scope.Risk, scope.Where = ownerMergeApproval, "radical", pr.Url
	scope.RequestID = "merge:" + pr.Url + "@" + scope.Version
	return nil
}

// ownerMergeCard is the scope of a merge card; false for every other question.
func ownerMergeCard(row db.Question) (approvalScope, bool) {
	var data approvalQuestionData
	ok := lenientDecode(row.Data, &data) == nil && data.Approval.Action == ownerMergeApproval
	return data.Approval, ok
}

// answerOwnerMerge requests the approved merge in the answer's transaction, so a refusal keeps the card open. The host
// reads the live head again before it merges, and the forge its checks.
func answerOwnerMerge(q *Request, row db.Question, answer string) error {
	card, ok := ownerMergeCard(row)
	if !ok || answer == approvalNo {
		return nil
	}
	if answer != card.mergeYes() {
		return fail(400, "Answer "+card.mergeYes()+" or "+approvalNo)
	}
	project, task := deref(row.ProjectID), deref(row.TaskID)
	pr, over, wait, err := ownerMergeState(q, project, task, card)
	if err == nil && over+wait == "" {
		var stop string
		if wait, stop, err = ownerMergeForge(q, project, task, pr); stop != "" && stop != card.Stop {
			wait = "Somebody else stopped this change after Fleet asked: " + stop
		}
	}
	if err != nil {
		return err
	}
	if over+wait != "" {
		return fail(409, over+wait)
	}
	_, host, _, err := resolvePublishingTarget(q, publishingMutationParams{action: "request_merge", requestID: ownerMergeRequest + row.ID,
		projectID: row.ProjectID, repo: ptr(pr.Host + "/" + pr.Repo), branch: &pr.Branch, number: &pr.Number, expectedHeadSha: &card.Version, ownerMerge: true})
	var hold *mergeAdmissionHold
	if errors.As(err, &hold) {
		return fail(409, hold.Error())
	}
	if err == nil {
		afterCommit(q, func() { q.app.wakeHost(host) })
	}
	return err
}

// ownerMergeEnded: a host job failed or was cancelled. An approved merge that it carried and that sent no result (stopped,
// refused at the handover, lost with its host) is reported as failed.
func ownerMergeEnded(q *Request, execution, reason string) error {
	commands, err := executionCommands(q, execution, ptr(string(contract.CommandKindPublishing)), nil)
	if err != nil || len(commands) == 0 {
		return err
	}
	var p contract.PublishingCommandPayload
	if err := json.Unmarshal(commands[0].Payload, &p); err != nil {
		return err
	}
	if detail := commands[0].StopDetail; detail != "" && detail != "abandoned" {
		reason = detail
	}
	return ownerMergeFailed(q, p.RequestId, p.ProjectId, firstString(reason, "The host sent no result"))
}

// ownerMergeFailed tells the asking worker, once, that the approved merge has no success and why. The card no longer
// stands for its commit, so the owner can be asked again.
func ownerMergeFailed(q *Request, request, project, reason string) error {
	id, ok := strings.CutPrefix(request, ownerMergeRequest)
	if !ok {
		return nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	card, ok := ownerMergeCard(row)
	if !ok || card.RequestID == id || deref(row.ProjectID) != project {
		return nil
	}
	data := recOf(row.Data)
	card.RequestID = id
	data["approval"] = jsonBytes(card)
	if err := q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: id, Data: jsonBytes(data)}); err != nil {
		return err
	}
	sid, runID := deref(row.SessionID), deref(row.ExecutionID)
	if err := kitLock(q, "session:"+sid); err != nil {
		return err
	}
	defer carriesPerson(q, deref(row.AnsweredBy))()
	text := "The owner approved the merge of commit " + card.Version + ", but Fleet has no successful merge of it:\n" + reason +
		"\nRead project-publishing status first. If the change is still open, repair the cause, then ask the owner again with approval_ask."
	_, err = agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &sid, RequestId: ptr("failed:" + ownerMergeRequest + id), Text: &text},
		"wake", "", nil, nil, goesOnWith(runID, fleetWake).and(fleetFor(q, fleetWake)))
	var refused *HTTPError
	if errors.As(err, &refused) && refused.Code < 500 { // the receipt stays; Problems duty gets the reason
		t, err := taskLoad(q, deref(row.TaskID))
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, t, runID, sid, text+"\nThe worker could not be told: "+refused.Msg, "reply")
	}
	wakeDispatchAfter(q)
	return err
}
