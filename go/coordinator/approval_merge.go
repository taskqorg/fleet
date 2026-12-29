package main

import (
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
	ownerMergeRequest  = "owner-merge:" // the request ID of the approved merge, before the ID of its card
)

// ownerMergeState reads the task's change. over: why head is no longer the commit to merge. wait: what head still lacks.
func ownerMergeState(q *Request, project, task, head string) (pr db.TaskLatestPublishedPRRow, over, wait string, err error) {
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
	case pr.HeadSha != head:
		return pr, changedDeliveryHead, "", nil
	}
	changes, err := selectTaskDeliveryChanges(q, []string{task}, true, nil)
	if err != nil {
		return pr, "", "", err
	}
	reviewed, err := recordedPublishingReview(q, project, contract.RepoRef{Provider: pr.Provider, Host: pr.Host, Slug: pr.Repo}, pr.Branch, head, true)
	// A coordinator that has not read the forge since its start knows no stage: the host and the forge still check the head.
	if c := changes[task]; !reviewed || c.head == head && (c.draft || c.stage != contract.DeliveryStagePrOpen) {
		wait = "This commit is not ready to merge: it needs a ready change, passed checks and a passed independent review"
	}
	return pr, "", wait, err
}

// bindOwnerMerge makes the owner's merge card of a live-deploy card whose version is the head of the task's open change.
func bindOwnerMerge(q *Request, project, task string, scope *approvalScope) error {
	if scope.Action != "live-deploy" || task == "" || !contract.ValidPublishingSHA(scope.Version) {
		return nil
	}
	settings, _, err := loadPublishingSettings(q, project)
	if err != nil || settings.autoMerge() || settings.Execution == nil || !settings.Execution.Forge {
		return err
	}
	pr, over, wait, err := ownerMergeState(q, project, task, scope.Version)
	if err != nil || over != "" && over != changedDeliveryHead {
		return err // no open change: an ordinary card
	}
	pubMu.Lock()
	rec := pubRecords[publishingRecordKey(project, contract.PublishingRecord{Provider: contract.PublishingProvider(pr.Provider), Host: pr.Host, Repo: pr.Repo, Number: pr.Number})]
	pubMu.Unlock()
	if _, known := observedPublishingCheck(deref(rec.ChecksState)); wait == "" && (!known || deref(rec.HeadSha) != scope.Version) {
		wait = "Fleet has no result of the checks of this commit"
	}
	if over+wait != "" {
		return fail(409, over+wait+". Read project-publishing status, then ask for the current head")
	}
	if scope.Rollback == "" {
		return fail(400, "Name the way back in rollback")
	}
	scope.Action, scope.Risk, scope.Where = ownerMergeApproval, "radical", pr.Url
	scope.RequestID = "merge:" + pr.Url + "@" + scope.Version
	return nil
}

// ownerMergeHead is the commit that a merge card names; "" for every other question.
func ownerMergeHead(row db.Question) string {
	var data approvalQuestionData
	if lenientDecode(row.Data, &data) != nil || data.Approval.Action != ownerMergeApproval {
		return ""
	}
	return data.Approval.Version
}

// answerOwnerMerge requests the approved merge in the answer's transaction, so a refusal keeps the card open. The host
// reads the live head again before it merges, and the forge its checks.
func answerOwnerMerge(q *Request, row db.Question, answer string) error {
	head := ownerMergeHead(row)
	if head == "" || answer == approvalNo {
		return nil
	}
	if answer != ownerMergeYes {
		return fail(400, "Answer "+ownerMergeYes+" or "+approvalNo)
	}
	pr, over, wait, err := ownerMergeState(q, deref(row.ProjectID), deref(row.TaskID), head)
	if err != nil {
		return err
	}
	if over+wait != "" {
		return fail(409, over+wait)
	}
	_, host, _, err := resolvePublishingTarget(q, publishingMutationParams{action: "request_merge", requestID: ownerMergeRequest + row.ID,
		projectID: row.ProjectID, repo: ptr(pr.Host + "/" + pr.Repo), branch: &pr.Branch, number: &pr.Number, expectedHeadSha: &head, ownerMerge: true})
	var hold *mergeAdmissionHold
	if errors.As(err, &hold) {
		return fail(409, hold.Error())
	}
	if err == nil {
		afterCommit(q, func() { q.app.wakeHost(host) })
	}
	return err
}

// ownerMergeFailed tells the asking worker that the approved merge did not happen and why. The card no longer stands for
// its commit, so the owner can be asked again.
func ownerMergeFailed(q *Request, b *contract.PublishingHostRecord) error {
	id, ok := strings.CutPrefix(deref(b.RequestId), ownerMergeRequest)
	if !ok {
		return nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (ownerMergeHead(row) == "" || deref(row.ProjectID) != deref(b.ProjectId)) {
		return nil
	}
	if err != nil {
		return err
	}
	data := recOf(row.Data)
	card := recOf(data["approval"])
	card["requestId"] = jsonBytes(id)
	data["approval"] = jsonBytes(card)
	if err := q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: id, Data: jsonBytes(data)}); err != nil {
		return err
	}
	sid, runID := deref(row.SessionID), deref(row.ExecutionID)
	if err := kitLock(q, "session:"+sid); err != nil {
		return err
	}
	defer carriesPerson(q, deref(row.AnsweredBy))()
	text := "The owner approved the merge of commit " + ownerMergeHead(row) + ", but the merge failed:\n" + deref(b.Error) +
		"\nRead project-publishing status, repair the cause, then ask the owner again with approval_ask."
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
