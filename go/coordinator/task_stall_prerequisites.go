package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type taskStallWait struct {
	Reason      string    `json:"reason"`
	Ref         string    `json:"ref"`
	Head        string    `json:"head,omitempty"`
	Duty        bool      `json:"duty,omitempty"`
	ScheduledAt time.Time `json:"scheduledAt,omitzero"`
}

const stallPrerequisiteWithdrawal = "recovery_prerequisite"

var observationChangeReference = regexp.MustCompile(`(?i)\b(?:PR|pull request)[ \t]+#([0-9]+)\b|\b(?:MR|merge request)[ \t]+!([0-9]+)\b`)

func prerequisiteWorkStall(kind string) bool {
	return kind == "idle" || kind == "blocked" || kind == recoveryExhaustedStall
}

func taskStallPrerequisite(q *Request, t db.Task, now time.Time) (taskStallWait, error) {
	var none taskStallWait
	if t.State != db.TaskStateWaiting || t.HeldBy != nil || t.ProjectID == nil {
		return none, nil
	}
	switch deref(t.WaitReason) {
	case awaitingResult, awaitingRecovery, awaitingDeliveryProof, awaitingLiveCheckProof, awaitingReviewReplan:
	default:
		return none, nil
	}
	if wait, err := scheduledStallObservation(q, t, now); err != nil || wait != none {
		return wait, err
	}
	change, open, err := liveReviewConvergencePR(q, t.ID, *t.ProjectID)
	if err != nil || !contract.ValidPublishingSHA(change.HeadSha) {
		return none, err
	}
	if open && deref(t.WaitReason) != awaitingReviewReplan {
		if wait, err := externalDeliveryStallWait(q, t, change); err != nil || wait != none {
			return wait, err
		}
	}
	return reviewReplanStallWait(q, t, change, open)
}

var qualifiedChangeReference = regexp.MustCompile(`(?i)((?:[[:alnum:]_.-]+/)+[[:alnum:]_.-]+)(?:/(?:pull|-/merge_requests)/|#|!)([0-9]+)\b`)

// sameRepository: an unqualified reference means the installed repository; a qualified one must name its
// path, or the installed change's own host followed by that path.
func sameRepository(ref, repo, changeURL string) bool {
	if ref == "" || strings.EqualFold(ref, repo) {
		return true
	}
	host, rest, found := strings.Cut(ref, "/")
	u, err := url.Parse(changeURL)
	return found && err == nil && strings.EqualFold(host, u.Hostname()) && strings.EqualFold(rest, repo)
}

// firstObservedChange returns the repository (empty when unqualified) and number of the first change
// reference. The first reference binds the observation; a later mention cannot change it.
func firstObservedChange(text string, gitlab bool) (repo, number string, ok bool) {
	group := 1
	if gitlab {
		group = 2
	}
	bare := observationChangeReference.FindStringSubmatchIndex(text)
	qual := qualifiedChangeReference.FindStringSubmatchIndex(text)
	if qual != nil && (bare == nil || qual[0] < bare[0]) {
		return text[qual[2]:qual[3]], text[qual[4]:qual[5]], true
	}
	if bare == nil || bare[2*group] < 0 {
		return "", "", false
	}
	return "", text[bare[2*group]:bare[2*group+1]], true
}

func scheduledStallObservation(q *Request, t db.Task, now time.Time) (taskStallWait, error) {
	var none taskStallWait
	if t.ProjectID == nil {
		return none, nil
	}
	// A task without a typed live check can still wait for a scheduled observation of its installation.
	if _, err := taskLiveCheck(t); err != nil {
		return none, nil // Invalid policy goes through its existing recovery path.
	}
	_, installed, ok, err := retainedTaskInstallation(q, t, nil)
	if err != nil || !ok || installed.Number <= 0 || installed.URL == "" || deref(t.Code) == "" {
		return none, err
	}
	const after = `($|[^[:alnum:]_-])`
	changeGroup := 1
	if gitLabMerge(installed) {
		changeGroup = 2
	}
	schedules, err := q.db().TaskStallObservationSchedules(q.ctx(), db.TaskStallObservationSchedulesParams{
		TaskID: t.ID, ProjectID: *t.ProjectID,
		ObservationPattern: `^[[:space:]]*(Fleet:[[:space:]]*)?(observe|read-only)[[:space:]]+` + regexp.QuoteMeta(*t.Code) + after,
	})
	if err != nil {
		return none, err
	}
	var next *time.Time
	var selected db.Trigger
	number := strconv.FormatInt(installed.Number, 10)
	installedAt, _ := time.Parse(time.RFC3339, installed.DeliveredAt)
	for _, schedule := range schedules {
		repo, ref, ok := firstObservedChange(schedule.Text, changeGroup == 2)
		if !ok || ref != number || !sameRepository(repo, installed.Repo, installed.URL) {
			continue
		}
		// A follow-up that already ran after installation recorded its evidence: it is mature and ends the wait.
		if schedule.LastFireAt != nil && !schedule.LastFireAt.Before(installedAt) {
			continue
		}
		at := triggerNext(schedule, now)
		if _, due := triggerDue(schedule, now); due && schedule.Enabled {
			at = &now // An unserved slot that is already due is about to run: still pending.
		}
		if at != nil && !at.Before(now) && (next == nil || at.Before(*next)) {
			next, selected = at, schedule
		}
	}
	if next == nil {
		return none, nil
	}
	return taskStallWait{Ref: selected.ID, Head: installed.HeadSHA, ScheduledAt: next.UTC(), Reason: fmt.Sprintf("Await %q at %s UTC for the required observation of installed %s.",
		selected.Name, next.UTC().Format("2006-01-02 15:04"), installed.URL)}, nil
}

func externalDeliveryStallWait(q *Request, t db.Task, change db.TaskLatestPublishedPRRow) (taskStallWait, error) {
	var none taskStallWait
	rows, err := q.db().TaskStallExternalDecisions(q.ctx(), db.TaskStallExternalDecisionsParams{TaskID: t.ID, ProjectID: *t.ProjectID})
	if err != nil {
		return none, err
	}
	for _, row := range rows {
		d, ok := deliveryAuthorityOf(row.Data)
		target := d.Target
		if !ok || target.Task != t.ID || target.Provider != change.Provider || !strings.EqualFold(target.Host, change.Host) ||
			!strings.EqualFold(target.Repo, change.Repo) || target.Number != change.Number || target.Branch != change.Branch || target.Head != change.HeadSha {
			continue
		}
		if row.State != db.QuestionStateAnswered || row.AnsweredBy == nil {
			return none, nil // The newer decision carries its own authority.
		}
		for _, choice := range d.Decision.Choices {
			if choice.Label == deref(row.Answer) {
				return taskStallWait{Ref: row.ID, Head: target.Head, Reason: fmt.Sprintf("%s recorded %q for %s, branch %s. %s Await the provider readback required by that decision.",
					firstString(deref(row.Code), "The delivery decision"), choice.Label, change.Url, target.Branch, choice.Consequence)}, nil
			}
		}
		return none, nil
	}
	return none, nil
}

func reviewReplanStallWait(q *Request, t db.Task, change db.TaskLatestPublishedPRRow, open bool) (taskStallWait, error) {
	var none taskStallWait
	reducerReady := false
	if deref(t.WaitReason) == awaitingReviewReplan {
		wait, ready, err := exactReviewReplanWait(q, t, change)
		if err != nil || wait != none {
			return wait, err
		}
		reducerReady = ready
	}
	if !open {
		return none, nil
	}
	raw, err := q.db().TaskStallLatestReviewRefusal(q.ctx(), db.TaskStallLatestReviewRefusalParams{TaskID: t.ID, ProjectID: *t.ProjectID})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	var refusal reviewConvergenceAudit
	if err := lenientDecode(raw, &refusal); err != nil {
		return none, err
	}
	switch refusal.Action {
	case "refused_after_escalation", "replan_pending":
	default:
		return none, nil
	}
	if refusal.RequestedHead != change.HeadSha || refusal.WriterExecutionID == "" || refusal.WriterExecutionID != change.SourceExecutionID ||
		refusal.WriterSessionID == "" || change.Branch == "" {
		return none, nil
	}
	ref := contract.RepoRef{Provider: change.Provider, Host: change.Host, Slug: change.Repo}
	if reviewed, err := deliveryRecoveryReviewed(q, *t.ProjectID, ref, change.Branch, change.HeadSha); err != nil || reviewed {
		return none, err
	}
	if reducerReady && refusal.Action == "replan_pending" && refusal.Replan != nil {
		return taskStallWait{Ref: change.Url, Head: change.HeadSha, Reason: fmt.Sprintf("Await the review replan reducer for %s, branch %s.", change.Url, change.Branch)}, nil
	}
	if deref(t.WaitReason) != awaitingReviewReplan {
		if wait, _, err := exactReviewReplanWait(q, t, change); err != nil || wait != none {
			return wait, err
		}
	}
	return taskStallWait{Ref: change.Url, Head: change.HeadSha, Duty: true,
		Reason: fmt.Sprintf("Problems duty must reconcile the missing typed review replan for %s at its refused head on branch %s. Carry forward the recorded scope and use the exact-head review replan controls. Preserve the draft and branch pending that binding.",
			change.Url, change.Branch)}, nil
}

// The reducer can begin a replan only when there is no earlier replan or that
// replan finished. An unfinished mismatch belongs to technical recovery.
func exactReviewReplanWait(q *Request, t db.Task, change db.TaskLatestPublishedPRRow) (taskStallWait, bool, error) {
	p, replan, err := reviewReplanLoad(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskStallWait{}, true, nil
	}
	if err != nil || p.State != "open" || deref(p.ProjectID) != deref(t.ProjectID) ||
		replan.Finished || !reviewReplanSamePR(change, replan.Change) {
		return taskStallWait{}, replan.Finished, err
	}
	return taskStallWait{Ref: p.ID, Head: change.HeadSha, Reason: fmt.Sprintf("Await the existing typed review replan for %s, branch %s.", change.Url, change.Branch)}, false, nil
}

// Record the prerequisite on the current Problem and retire only its generated
// generic decision. This path never submits task work or provider actions.
func retainTaskStallWait(q *Request, p db.Problem, evidence workStallEvidence, t db.Task, now time.Time) (bool, error) {
	if !prerequisiteWorkStall(evidence.Kind) || evidence.OwnerOnlyReason != ownerOnlyNone || t.ID == "" {
		return false, nil
	}
	wait, err := taskStallPrerequisite(q, t, now)
	if err != nil {
		return false, err
	}
	if wait.Reason == "" && evidence.RecoveryWait == nil {
		return false, nil
	}
	var previous taskStallWait
	data, err := recordMap(p.Data)
	if err != nil {
		return false, err
	}
	if evidence.RecoveryWait != nil {
		previous = *evidence.RecoveryWait
	}
	held := wait != (taskStallWait{})
	owner := p.OwnerBotID
	if held {
		row, err := linkedRecoveryQuestion(q, p)
		if err != nil {
			return true, err
		}
		if row.ID != "" {
			if !genericStallQuestion(row, p.ID) {
				return true, nil // Leave a genuine or typed decision in charge.
			}
			if err := withdrawLifecycleDecisionWithKind(q, row.ID, p.ProjectID, wait.Reason, stallPrerequisiteWithdrawal); err != nil {
				return true, err
			}
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true}); err != nil {
				return true, err
			}
		}
		if wait.Duty && p.Phase != "snoozed" {
			owner, err = newProblemOwner(q, deref(p.ProjectID))
			if err != nil {
				return true, err
			}
			if owner == nil && p.OwnerBotID != nil {
				currentDuty, err := problemOwner(q, deref(p.ProjectID))
				if err != nil {
					return true, err
				}
				if deref(currentDuty) == *p.OwnerBotID {
					owner = p.OwnerBotID // A paused duty keeps its existing Problem.
				}
			}
		}
	}
	if wait == previous && deref(owner) == deref(p.OwnerBotID) {
		return held, nil
	}
	text := p.Text
	if previous.Reason != "" {
		text = strings.TrimSuffix(text, " "+previous.Reason)
	}
	delete(data, "recoveryWait")
	if held {
		data["recoveryWait"] = jsonBytes(wait)
		text += " " + wait.Reason
	}
	wake := wait.Duty && owner != nil && p.Phase != "snoozed"
	if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
		ID: p.ID, Text: text, Data: jsonBytes(data), OwnerBotID: owner, Wake: wake,
	}); err != nil {
		return held, err
	}
	if wake && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return held, nil
}

func stallActionPrerequisite(q *Request, p db.Problem, t db.Task) (taskStallWait, error) {
	if jsonPathString(p.Data, "ownerOnlyReason") != "" || !prerequisiteWorkStall(jsonPathString(p.Data, "stallKind")) {
		return taskStallWait{}, nil
	}
	return taskStallPrerequisite(q, t, time.Now())
}

func stallQuestionPrerequisite(q *Request, row db.Question, problemID string) (taskStallWait, error) {
	var none taskStallWait
	if problemID == "" || !genericStallQuestion(row, problemID) {
		return none, nil
	}
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (p.State != "open" || deref(p.QuestionID) != row.ID) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	id := jsonPathString(p.Data, "taskId")
	if id == "" {
		return none, nil
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	return stallActionPrerequisite(q, p, t)
}

func genericStallQuestion(row db.Question, problemID string) bool {
	var d questionData
	if row.Kind != db.QuestionKindOperatorDecision || deref(row.AskedBy) != "fleet" ||
		lenientDecode(row.Data, &d) != nil || d.ReviewConvergence != nil {
		return false
	}
	var stall workStallDecision
	return lenientDecode(row.Data, &stall) == nil && stall.StallEscalation && stall.ProblemID == problemID &&
		(stall.Escalation == "work-stall" || stall.Escalation == "only-you") && stall.ClosedChange == nil &&
		stall.DeliveryPremise == nil && jsonPathString(row.Data, "deliveryAuthority.authority") == ""
}
