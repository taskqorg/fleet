package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	Takeover    bool      `json:"takeover,omitempty"` // a person may still start a run (taskTakeoverHold)
}

const stallPrerequisiteWithdrawal = "recovery_prerequisite"

var observationChangeReference = regexp.MustCompile(
	`(?i)` +
		`https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)\b` +
		`|https?://[^/\s]+/([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)/-/merge_requests/([0-9]+)\b` +
		`|\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([0-9]+)\b` +
		`|\b([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)!([0-9]+)\b` +
		`|\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)[ \t]+(?:PR|pull request)[ \t]+#([0-9]+)\b` +
		`|\b([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)[ \t]+(?:MR|merge request)[ \t]+!([0-9]+)\b` +
		`|\b(?:PR|pull request)[ \t]+#([0-9]+)\b(?:[ \t]*(?:\(([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)\)|(?:in|on|for|of)[ \t]+([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)\b))?` +
		`|\b(?:MR|merge request)[ \t]+!([0-9]+)\b(?:[ \t]*(?:\(([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)\)|(?:in|on|for|of)[ \t]+([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+)\b))?`,
)

func firstObservationChangeRef(text string) (kind, repo string, number int64, ok bool) {
	ref := observationChangeReference.FindStringSubmatch(text)
	if ref == nil {
		return "", "", 0, false
	}
	var raw string
	switch {
	case ref[2] != "":
		kind, repo, raw = "pr", ref[1], ref[2]
	case ref[4] != "":
		kind, repo, raw = "mr", ref[3], ref[4]
	case ref[6] != "":
		kind, repo, raw = "pr", ref[5], ref[6]
	case ref[8] != "":
		kind, repo, raw = "mr", ref[7], ref[8]
	case ref[10] != "":
		kind, repo, raw = "pr", ref[9], ref[10]
	case ref[12] != "":
		kind, repo, raw = "mr", ref[11], ref[12]
	case ref[13] != "":
		kind, repo, raw = "pr", firstString(ref[14], ref[15]), ref[13]
	case ref[16] != "":
		kind, repo, raw = "mr", firstString(ref[17], ref[18]), ref[16]
	default:
		return "", "", 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return "", "", 0, false
	}
	return kind, repo, n, true
}

func observationMatchesInstalledChange(schedule db.Trigger, installed deliveryMergedPR) bool {
	if watchURL := strings.TrimSpace(jsonPathString(schedule.DeliveryWatch, "pullRequestUrl")); watchURL != "" {
		if !strings.EqualFold(watchURL, strings.TrimSpace(installed.URL)) {
			return false
		}
	}
	// The first change reference binds the observation. A later mention
	// of another change cannot change what the schedule is observing.
	kind, repo, number, ok := firstObservationChangeRef(schedule.Text)
	wantKind := "pr"
	if isGitLabDelivery(installed) {
		wantKind = "mr"
	}
	if !ok || kind != wantKind || number != installed.Number {
		return false
	}
	if repo != "" && !strings.EqualFold(repo, installed.Repo) {
		return false
	}
	return true
}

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
	if hold, err := taskTakeoverHold(q, t); err != nil {
		return none, err
	} else if hold != nil {
		return taskStallWait{Reason: hold.Reason, Ref: hold.Ref, Takeover: true}, nil
	}
	if wait, err := scheduledStallObservation(q, t, now); err != nil || wait != none {
		return wait, err
	}
	if deref(t.WaitReason) != awaitingReviewReplan && noStallPublicationPrerequisite(q, t.ID, *t.ProjectID) {
		return none, nil
	}
	change, open, err := liveReviewConvergencePR(q, t.ID, *t.ProjectID)
	if err != nil || !contract.ValidPublishingSHA(change.HeadSha) {
		return none, err
	}
	if open {
		// The merge of a change that a person finished outside Fleet reaches the retained delivery only: the publishing
		// receipts still show the refused head as open, and a merged change waits for no review replan.
		merged, err := retainedChangeMerged(q, t, change)
		if err != nil {
			return none, err
		}
		open = !merged
	}
	if open && deref(t.WaitReason) != awaitingReviewReplan {
		if wait, err := externalDeliveryStallWait(q, t, change); err != nil || wait != none {
			return wait, err
		}
	}
	return reviewReplanStallWait(q, t, change, open)
}

func retainedChangeMerged(q *Request, t db.Task, change db.TaskLatestPublishedPRRow) (bool, error) {
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && deref(proof.ProjectID) != deref(t.ProjectID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pr, err := retainedDelivery(proof)
	return err == nil && pr.MergedAt != "" && publishedChangeIs(change, pr), err
}

// publishedChangeIs: the change Fleet published last is the retained one; its head may be newer.
func publishedChangeIs(change db.TaskLatestPublishedPRRow, pr deliveryMergedPR) bool {
	return change.Number == pr.Number && strings.EqualFold(change.Repo, pr.Repo) &&
		strings.EqualFold(change.Host, urlHost(pr.URL)) && change.Branch == pr.Branch
}

type stallPublicationProbe struct {
	taskID, projectID string
	visibility        db.TxVisibilityRow
	needed            bool
}

// Only the card's Store.Read projection may avoid the full publication lookup.
func noStallPublicationPrerequisite(q *Request, taskID, projectID string) bool {
	read := q.questionPublication
	if !read.matches(q) {
		return false
	}
	queries, ctx := q.db(), q.ctx()
	visibility, err := queries.TxVisibility(ctx)
	if err != nil {
		return false
	}
	if probe := read.stallProbe; probe != nil && probe.taskID == taskID &&
		probe.projectID == projectID && probe.visibility == visibility {
		return !probe.needed
	}
	needed, err := queries.TaskStallHasPublicationPrerequisite(ctx, db.TaskStallHasPublicationPrerequisiteParams{
		TaskID: taskID, ProjectID: projectID,
	})
	if err != nil {
		return false
	}
	read.stallProbe = &stallPublicationProbe{taskID: taskID, projectID: projectID, visibility: visibility, needed: needed}
	return !needed
}

// observationScheduleParams: each task with a project and a code, and the pattern that names it.
func observationScheduleParams(tasks []db.Task) db.TaskStallObservationSchedulesParams {
	const after = `($|[^[:alnum:]_-])`
	var out db.TaskStallObservationSchedulesParams
	for _, t := range tasks {
		if t.ProjectID == nil || deref(t.Code) == "" {
			continue
		}
		out.TaskIds = append(out.TaskIds, t.ID)
		out.ProjectIds = append(out.ProjectIds, *t.ProjectID)
		out.ObservationPatterns = append(out.ObservationPatterns,
			`^[[:space:]]*(Fleet:[[:space:]]*)?(observe|read-only)[[:space:]]+`+regexp.QuoteMeta(*t.Code)+after)
	}
	return out
}

func scheduledStallObservation(q *Request, t db.Task, now time.Time) (taskStallWait, error) {
	var none taskStallWait
	if t.ProjectID == nil || deref(t.Code) == "" {
		return none, nil
	}
	check, err := taskLiveCheck(t)
	if err != nil {
		return none, nil // Invalid policy goes through its existing recovery path.
	}
	_, installed, ok, err := retainedTaskInstallation(q, t, nil)
	if err != nil || !ok || installed.Number <= 0 || installed.URL == "" {
		return none, err
	}
	if check != "" || registeredLiveCheck(t) != nil {
		verifiedAt, err := taskDeliveryMilestone(q, t, check, installed)
		if err != nil || verifiedAt != nil {
			return none, err
		}
	}
	schedules, err := q.db().TaskStallObservationSchedules(q.ctx(), observationScheduleParams([]db.Task{t}))
	if err != nil || len(schedules) == 0 {
		return none, err
	}
	var evidenceAt *time.Time
	var deliveredAt time.Time
	if check == "" && registeredLiveCheck(t) == nil {
		deliveredAt, _ = time.Parse(time.RFC3339Nano, installed.DeliveredAt)
		run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Earlier: true})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if err == nil && run.Kind == db.ExecutionKindAgentRun && deref(run.ProjectID) == *t.ProjectID &&
			run.Outcome == "succeeded" && run.EndedAt != nil {
			evidenceAt = run.EndedAt
		}
	}
	var next *time.Time
	var selected db.Trigger
	for _, row := range schedules {
		schedule := row.Trigger
		if !observationMatchesInstalledChange(schedule, installed) {
			continue
		}
		if check == "" && registeredLiveCheck(t) == nil && evidenceAt != nil {
			since := deliveredAt
			if schedule.EffectiveSince.After(since) {
				since = schedule.EffectiveSince
			}
			if !since.IsZero() && !evidenceAt.Before(since) {
				continue
			}
		}
		at := triggerNext(schedule, now)
		if at != nil && (next == nil || at.Before(*next)) {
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
		// A project grant or policy decision is a recorded approval only for a held, marked answer
		// on the exact-head review. Its admission blocker stays with technical Problems duty. Any
		// other grant or policy decision (open, declined, spent, another operation) holds nothing
		// and never hides an older external-authority decision on the same head.
		granted := d.Decision.Authority == "project_policy" || d.Decision.Authority == "project_grant"
		if granted {
			if held, err := heldReviewGrant(q, *t.ProjectID, d, row); err != nil {
				return none, err
			} else if !held {
				continue
			}
		} else if row.State != db.QuestionStateAnswered || row.AnsweredBy == nil {
			return none, nil // The newer decision carries its own authority.
		}
		for _, choice := range d.Decision.Choices {
			if choice.Label == deref(row.Answer) {
				reason := "Await the provider readback required by that decision."
				if granted {
					reason = "Its admission refusal is a technical blocker: Problems duty diagnoses it and keeps the approval, run limit and review fences unchanged."
				}
				return taskStallWait{Ref: row.ID, Head: target.Head, Duty: granted, Reason: fmt.Sprintf("%s recorded %q for %s, branch %s. %s %s",
					firstString(deref(row.Code), "The delivery decision"), choice.Label, change.Url, target.Branch, choice.Consequence, reason)}, nil
			}
		}
		return none, nil
	}
	return none, nil
}

// heldReviewGrant: the owner answered the marked grant for one exact-head record_code_review, its source
// blocker has stayed open since the card was asked and no review is recorded for that head. Labels never
// decide; closing the blocker (even if it later reopens) or a recorded review spends the hold.
func heldReviewGrant(q *Request, project string, d deliveryAuthorityQuestion, row db.Question) (bool, error) {
	target := d.Target
	if d.Decision.Authority != "project_policy" && d.Decision.Authority != "project_grant" || target.Operation != "record_code_review" ||
		row.State != db.QuestionStateAnswered || row.AnsweredBy == nil ||
		!slices.ContainsFunc(d.Decision.Choices, func(c contract.DeliveryAuthorityChoice) bool { return choiceGrants(c) && c.Label == deref(row.Answer) }) {
		return false, nil
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (p.State != "open" || p.Reopened != d.Reopened) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reviewed, err := deliveryRecoveryReviewed(q, project, contract.RepoRef{Provider: target.Provider, Host: target.Host, Slug: target.Repo}, target.Branch, target.Head)
	return err == nil && !reviewed, err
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
	wait, err := taskStallPrerequisite(q, t, time.Now())
	if wait.Takeover && personRequests(q) {
		return taskStallWait{}, err // a person decides what a takeover holds
	}
	return wait, err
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
