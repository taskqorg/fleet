package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

type deliveryGitHubCheck struct {
	ID         int64
	Name       string
	Status     string
	Conclusion string
	Head       string `json:"head_sha"`
	URL        string `json:"html_url"`
	DetailsURL string `json:"details_url"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"completed_at"`
	App        struct {
		ID   int64
		Slug string
	}
	Output struct{ Summary string }
}

func observeGitHubRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	w := target.worker
	o := deliveryRecoveryObservation{}
	var pr ghPull
	var pullStartedAt time.Time
	readAt := context.WithValue(ctx, forgeReadAtKey{}, &o.readAt)
	readAt = context.WithValue(readAt, forgeStartedAtKey{}, &pullStartedAt)
	if err := readGitLabDelivery(readAt, read, "pull_get", map[string]string{"number": w.Number}, &pr); err != nil {
		return o, err
	}
	o.startedAt = pullStartedAt

	if strconv.FormatInt(pr.Number, 10) != w.Number || !strings.EqualFold(pr.Head.Repo.FullName, target.ref.Slug) ||
		pr.Head.Ref != w.Branch || pr.Base.Ref != w.BaseBranch || !contract.ValidPublishingSHA(pr.Head.SHA) {
		return o, errors.New("GitHub pull request no longer matches its managed repository, branch or target")
	}
	o.head, o.url, o.mergeState = pr.Head.SHA, pr.URL, pr.MergeState
	o.headSince = deliveryHeadSince(w, o.head, pr.UpdatedAt)
	o.closed, o.merged = pr.State == "closed", pr.MergedAt != nil
	if o.closed {
		o.closedAt, _ = time.Parse(time.RFC3339Nano, pr.ClosedAt)
		if !o.merged && pr.Head.Repo.FullName != "" && pr.Head.Ref != "" {
			var branch struct{ Name string }
			err := readGitLabDelivery(ctx, read, "delivery_required_branch", map[string]string{"ref": w.Branch}, &branch)
			if err == nil && branch.Name == w.Branch {
				o.branchPresent = true
			} else if err != nil {
				var he *HTTPError
				if !errors.As(err, &he) || he.Code != 404 {
					o.branchErr = err
				}
			}
		}
		return o, nil
	}
	if pr.State != "open" {
		return o, errors.New("GitHub returned an unknown pull request state")
	}
	mergeable := ""
	if pr.Mergeable != nil {
		mergeable = strconv.FormatBool(*pr.Mergeable)
	}
	o.baseBranch = firstString(pr.Base.Ref, w.BaseBranch)
	o.base = forgeBaseState("github", mergeable, pr.MergeState, false, o.head, o.readAt)
	recordDeliveryBaseObservation(deref(w.ProjectID), target.ref.Provider, target.ref.Host, target.ref.Slug, pr.Number, w.Branch, o.baseBranch, o.base)
	o.draft = pr.Draft
	o.managedDraft = o.draft && projectpublisher.Required(target.ref) && o.baseBranch == "main"
	o.rebase = o.base.Class == baseStateConflict || o.base.Class == baseStateBehind
	if o.draft || o.rebase {
		return o, nil
	}
	checked, err := observeGitHubRecoveryChecks(ctx, target, read, o)
	if projectpublisher.Required(target.ref) && target.worker.BaseBranch == "main" {
		// Checks are shared across workflow events on the same SHA. Observe the PR
		// attempt even when a newer manual run reports green for the same job names.
		fromRuns, runErr := observeFleetWorkflowRecovery(ctx, target, read, o, err)
		if err != nil || runErr == nil && (fromRuns.cancelledRun.ID > 0 || (len(checked.cancelledChecks) > 0 && fromRuns.running)) {
			// The fallback can supply a known run, but a failed primary read cannot prove its absence.
			fromRuns.missingCI = nil
			checked, err = fromRuns, runErr
		} else if runErr == nil && fromRuns.missingCI != nil && checked.requiredCIComplete && !checked.requiredCIObserved &&
			pullStartedAt.After(w.ReadyAt.Time.Add(prCIMissingAfter)) && !o.readAt.Before(pullStartedAt) &&
			checked.readAt.After(w.ReadyAt.Time.Add(prCIMissingAfter)) {
			checked.missingCI = fromRuns.missingCI
			if fromRuns.readAt.Before(checked.readAt) {
				checked.readAt = fromRuns.readAt
			}
		} else if err == nil && runErr == nil && len(fromRuns.absentCI) > 0 {
			checked.missingCI = missingRequiredCI(w, checked, pullStartedAt, "/checks")
		}
	}
	if err != nil || checked.check != "" || len(checked.cancelledChecks) > 0 || checked.running {
		return checked, err
	}
	if !(projectpublisher.Required(target.ref) && w.BaseBranch == "main") {
		// Fleet's own rule above also proves that no workflow run exists.
		checked.missingCI = missingRequiredCI(w, checked, pullStartedAt, "/checks")
	}
	return observeGitHubRecoveryQueue(ctx, target, read, checked)
}

// A pull request waiting in GitHub's merge queue shows no running check on its head and no REST field: only the
// GraphQL merge queue entry says a merge is in flight, as GitLab's merge-when-pipeline-succeeds does. An entry GitHub
// marks UNMERGEABLE, or none (removed after a failed group or a conflict), leaves the observation as it was.
// The read only adds evidence: when it fails the observation stays as the REST reads made it (logged, never a
// recovery read error), and a push between the two reads defers the pass to the next poll.
func observeGitHubRecoveryQueue(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation) (deliveryRecoveryObservation, error) {
	var reply struct {
		Data struct {
			Repository *struct {
				PullRequest *struct {
					Number          int64
					State           string
					HeadRefOid      string
					MergeQueueEntry json.RawMessage
				}
			}
		}
		Errors []json.RawMessage
	}
	unread := func(reason string) (deliveryRecoveryObservation, error) {
		log.Printf("delivery recovery %s: merge queue entry unread, kept the REST observation: %s", target.key(), reason)
		// A complete absence proof also needs the change to be out of the merge queue.
		o.missingCI = nil
		return o, nil
	}
	var queueAt, queueStartedAt time.Time
	queueRead := context.WithValue(ctx, forgeReadAtKey{}, &queueAt)
	queueRead = context.WithValue(queueRead, forgeStartedAtKey{}, &queueStartedAt)
	if err := readGitLabDelivery(queueRead, read, "delivery_merge_queue_entry", map[string]string{"number": target.worker.Number}, &reply); err != nil {
		// A deferred or suppressed read too: the REST observation decides this pass, as before the queue read.
		return unread(err.Error())
	}
	if len(reply.Errors) > 0 {
		return unread("GraphQL errors " + string(jsonBytes(reply.Errors)))
	}
	if reply.Data.Repository == nil || reply.Data.Repository.PullRequest == nil {
		return unread("no repository or pull request in the reply")
	}
	pr := reply.Data.Repository.PullRequest
	if strconv.FormatInt(pr.Number, 10) != target.worker.Number {
		return unread("the reply names pull request " + strconv.FormatInt(pr.Number, 10))
	}
	switch pr.State {
	case "MERGED":
		// The queue merged it after the REST read.
		o.closed, o.merged = true, true
		o.missingCI = nil
		return o, nil
	case "CLOSED":
		o.closed = true
		o.missingCI = nil
		return o, nil
	}
	if o.missingCI != nil && (pr.State != "OPEN" || queueAt.IsZero() || queueAt.Before(queueStartedAt) ||
		!queueStartedAt.After(target.worker.ReadyAt.Time.Add(prCIMissingAfter))) {
		o.missingCI = nil
	}
	if pr.HeadRefOid != o.head {
		// A push between the REST and GraphQL reads: the next poll reads the new head.
		log.Printf("delivery recovery %s: head moved from %s to %s between reads, pass deferred", target.key(), o.head, pr.HeadRefOid)
		return o, &providerPollDeferred{until: time.Now()}
	}
	var entry *struct{ State, EnqueuedAt string }
	if len(pr.MergeQueueEntry) == 0 {
		o.missingCI = nil
		return o, nil
	}
	if err := json.Unmarshal(pr.MergeQueueEntry, &entry); err != nil {
		return unread("invalid merge queue entry")
	}
	if entry != nil {
		switch entry.State {
		case "QUEUED", "AWAITING_CHECKS", "MERGEABLE", "LOCKED":
			o.queued, o.pendingSince = true, forgeTime(entry.EnqueuedAt)
		case "UNMERGEABLE":
			// GitHub confirmed the entry is no longer moving toward merge.
		default:
			o.missingCI = nil
		}
	}
	if o.missingCI != nil && queueAt.Before(o.readAt) {
		o.readAt = queueAt
	}
	return o, nil
}

type deliveryRequiredCheck struct {
	Context       string
	IntegrationID int64 `json:"integration_id"`
}

func observeGitHubRecoveryChecks(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation) (deliveryRecoveryObservation, error) {
	if contract.DeclaresNoMergeQueue(deref(target.worker.ProjectID), target.ref, target.worker.BaseBranch) {
		return observeDeclaredGitHubCI(ctx, target, read, o)
	}
	var rules []struct {
		Type       string
		Parameters struct {
			Checks []deliveryRequiredCheck `json:"required_status_checks"`
		}
	}
	var required []deliveryRequiredCheck
	if target.ref.Slug == githubPublicRepo && target.worker.BaseBranch == "main" {
		required = []deliveryRequiredCheck{{Context: "go"}, {Context: "app"}}
	} else {
		err := readGitLabDelivery(ctx, read, "delivery_required_checks", map[string]string{"ref": target.worker.BaseBranch}, &rules)
		if err != nil {
			return o, err
		}
		for _, rule := range rules {
			if rule.Type == "required_status_checks" {
				required = append(required, rule.Parameters.Checks...)
			}
		}
		var branch struct {
			Name       string
			Protection struct {
				StatusChecks struct{ Contexts []string } `json:"required_status_checks"`
			}
		}
		if err := readGitLabDelivery(ctx, read, "delivery_required_branch", map[string]string{"ref": target.worker.BaseBranch}, &branch); err != nil {
			return o, err
		}
		if branch.Name != target.worker.BaseBranch {
			return o, errors.New("GitHub returned required checks for a different target branch")
		}
		for _, name := range branch.Protection.StatusChecks.Contexts {
			if !slices.ContainsFunc(required, func(check deliveryRequiredCheck) bool { return check.Context == name }) {
				required = append(required, deliveryRequiredCheck{Context: name})
			}
		}
	}
	if len(required) == 0 {
		return o, nil
	}
	var checks struct {
		Total *int                  `json:"total_count"`
		Runs  []deliveryGitHubCheck `json:"check_runs"`
	}
	var checksAt, checksStartedAt time.Time
	checkRead := context.WithValue(ctx, forgeReadAtKey{}, &checksAt)
	checkRead = context.WithValue(checkRead, forgeStartedAtKey{}, &checksStartedAt)
	if err := readGitLabDelivery(checkRead, read, "delivery_check_runs",
		map[string]string{"sha": o.head}, &checks); err != nil {
		return o, err
	}
	if checks.Total == nil || *checks.Total != len(checks.Runs) {
		return o, errors.New("GitHub exact-head check list is incomplete")
	}
	if !checksAt.IsZero() && checksAt.Before(o.readAt) {
		o.readAt = checksAt
	}
	o.requiredCIComplete = checks.Runs != nil && !checksAt.Before(checksStartedAt) &&
		!checksAt.IsZero() && checksStartedAt.After(target.worker.ReadyAt.Time.Add(prCIMissingAfter))
	for _, check := range checks.Runs {
		if check.Head == o.head {
			o.sawCheck(check.Status == "completed", check.StartedAt, check.EndedAt)
		}
	}
	slices.SortFunc(required, func(a, b deliveryRequiredCheck) int { return strings.Compare(a.Context, b.Context) })
	var missing []deliveryRequiredCheck
	var cancelled []deliveryCancelledCheck
	for _, name := range required {
		if name.Context == "code-review" {
			continue // Verified review has a separate custody and completion path.
		}
		var latest deliveryGitHubCheck
		for _, check := range checks.Runs {
			if check.Head == o.head && check.Name == name.Context && (name.IntegrationID == 0 || check.App.ID == name.IntegrationID) && check.ID > latest.ID {
				latest = check
			}
		}
		if name.Context == "go" && projectpublisher.Required(target.ref) {
			// GitHub creates the go check only when its parts have ended. An older go beside a running part is a rerun.
			if since, running := ciGoPartsRunning(checks.Runs, o.head); running {
				o.requiredCIObserved, o.running = true, true
				o.pendingSince = earlier(o.pendingSince, since)
				continue
			}
		}
		if latest.ID == 0 {
			missing = append(missing, name)
			continue
		}
		if name.Context == "go" {
			latest = ciGoPartCheck(checks.Runs, o.head, latest)
		}
		o.requiredCIObserved = true
		if latest.Status != "completed" {
			o.running = true
			o.pendingSince = earlier(o.pendingSince, forgeTime(latest.StartedAt))
			continue
		}
		if latest.Conclusion == "cancelled" {
			cancelled = append(cancelled, deliveryCancelledCheck{latest.Name, firstString(latest.URL, o.url+"/checks")})
		}
		if !failedRequiredCI(latest.Conclusion) || o.check != "" {
			continue
		}
		var providerAnnotations []struct {
			Level   string `json:"annotation_level"`
			Message string
		}
		if err := readGitLabDelivery(ctx, read, "delivery_check_annotations",
			map[string]string{"id": strconv.FormatInt(latest.ID, 10)}, &providerAnnotations); err != nil {
			return o, err
		}
		o.check, o.checkURL = latest.Name, firstString(latest.URL, o.url+"/checks")
		if latest.App.Slug == "github-actions" {
			o.failedJob = gitHubDeliveryFailedJob(target.ref, latest.DetailsURL)
		}
		o.firstLine = deliveryFailureLine(latest.Output.Summary)
		for _, annotation := range providerAnnotations {
			if annotation.Level == "failure" && annotation.Message != "" {
				o.firstLine = firstString(deliveryFailureLine(annotation.Message), strings.TrimSpace(strings.SplitN(annotation.Message, "\n", 2)[0]))
				break
			}
		}
		o.firstLine = firstString(o.firstLine, latest.Conclusion)
	}
	if o.check != "" {
		if projectpublisher.Required(target.ref) {
			o.cancelledChecks = cancelled
		}
		return o, nil
	}
	checked, err := observeGitHubRecoveryStatuses(ctx, read, o, missing, target.worker.ReadyAt.Time)
	if err == nil && checked.check == "" {
		checked.cancelledChecks = cancelled
	}
	return checked, err
}

func observeDeclaredGitHubCI(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation) (deliveryRecoveryObservation, error) {
	var reply struct {
		Errors []json.RawMessage
		Data   struct {
			Repository struct {
				PullRequest struct {
					Number                  int64
					BaseRefName, HeadRefOid string
					Commits                 struct {
						Nodes []struct {
							Commit struct {
								OID               string
								StatusCheckRollup *struct {
									Contexts struct {
										PageInfo struct{ HasNextPage *bool }
										Nodes    []struct {
											Name, Status, Conclusion, DetailsURL string // Empty for a commit status.
											StartedAt, CompletedAt               string
											CheckSuite                           struct {
												App         struct{ Slug string }
												WorkflowRun struct{ Workflow struct{ ID, Name string } }
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	var readAt, startedAt time.Time
	declaredRead := context.WithValue(context.WithValue(ctx, forgeReadAtKey{}, &readAt), forgeStartedAtKey{}, &startedAt)
	if err := readGitLabDelivery(declaredRead, read, "delivery_declared_ci",
		map[string]string{"number": target.worker.Number}, &reply); err != nil {
		return o, err
	}
	pr := reply.Data.Repository.PullRequest
	if len(reply.Errors) != 0 || strconv.FormatInt(pr.Number, 10) != target.worker.Number ||
		pr.BaseRefName != target.worker.BaseBranch || pr.HeadRefOid != o.head ||
		len(pr.Commits.Nodes) != 1 || pr.Commits.Nodes[0].Commit.OID != o.head {
		return o, errors.New("GitHub did not return declared CI for the exact pull request head")
	}
	if !readAt.IsZero() && readAt.Before(o.readAt) {
		o.readAt = readAt
	}
	absent := func() (deliveryRecoveryObservation, error) {
		o.absentCI = []string{contract.LeadAssistantCIJob}
		o.requiredCIComplete = !startedAt.IsZero() && !readAt.Before(startedAt)
		return o, nil
	}
	rollup := pr.Commits.Nodes[0].Commit.StatusCheckRollup
	if rollup == nil {
		return absent() // GitHub has no check or status at all for this head.
	}
	contexts := rollup.Contexts
	if contexts.PageInfo.HasNextPage == nil || *contexts.PageInfo.HasNextPage {
		return o, errors.New("GitHub exact-head check list is incomplete")
	}
	var workflowID string
	for _, check := range contexts.Nodes {
		if check.Name == "" {
			continue
		}
		o.sawCheck(check.Status == "COMPLETED", check.StartedAt, check.CompletedAt)
		workflow := check.CheckSuite.WorkflowRun.Workflow
		if check.Name != contract.LeadAssistantCIJob || workflow.Name != "CI" || workflow.ID == "" ||
			check.CheckSuite.App.Slug != "github-actions" {
			continue
		}
		if workflowID != "" && workflow.ID != workflowID {
			return o, errors.New("GitHub returned more than one CI workflow on the pull request head")
		}
		workflowID = workflow.ID
		if check.Status != "COMPLETED" {
			o.running = true
			o.pendingSince = earlier(o.pendingSince, forgeTime(check.StartedAt))
			continue
		}
		switch conclusion := strings.ToLower(check.Conclusion); {
		case conclusion == "success":
		case failedRequiredCI(conclusion) || conclusion == "cancelled":
			o.check, o.firstLine, o.checkURL = check.Name, conclusion, firstString(check.DetailsURL, o.url+"/checks")
			o.failedJob = gitHubDeliveryFailedJob(target.ref, check.DetailsURL)
		default:
			return o, errors.New("required CI / check has no passing conclusion on the pull request head")
		}
	}
	if workflowID == "" {
		return absent()
	}
	return o, nil
}

func observeGitHubRecoveryStatuses(ctx context.Context, read gitLabDeliveryRead, o deliveryRecoveryObservation, missing []deliveryRequiredCheck, readyAt time.Time) (deliveryRecoveryObservation, error) {
	if len(missing) == 0 {
		return o, nil
	}
	// GitHub supports both Checks API runs and classic commit statuses.
	var statuses struct {
		SHA      string
		Total    *int `json:"total_count"`
		Statuses []struct {
			Context, State, Description string
			URL                         string `json:"target_url"`
			UpdatedAt                   string `json:"updated_at"`
		}
	}
	var statusAt, statusStartedAt time.Time
	statusRead := context.WithValue(ctx, forgeReadAtKey{}, &statusAt)
	statusRead = context.WithValue(statusRead, forgeStartedAtKey{}, &statusStartedAt)
	if err := readGitLabDelivery(statusRead, read, "commit_status",
		map[string]string{"ref": o.head}, &statuses); err != nil {
		return o, err
	}
	if statuses.SHA != o.head {
		return o, errors.New("GitHub returned commit statuses for a different head")
	}
	if !statusAt.IsZero() && statusAt.Before(o.readAt) {
		o.readAt = statusAt
	}
	o.requiredCIComplete = o.requiredCIComplete && statuses.Total != nil && statuses.Statuses != nil &&
		*statuses.Total == len(statuses.Statuses) && !statusAt.IsZero() && !statusAt.Before(statusStartedAt) &&
		statusStartedAt.After(readyAt.Add(prCIMissingAfter))
	for _, required := range missing {
		found := false
		for _, status := range statuses.Statuses {
			if status.Context != required.Context {
				continue
			}
			o.requiredCIObserved, found = true, true
			switch status.State {
			case "pending":
				o.running = true
				o.pendingSince = earlier(o.pendingSince, forgeTime(status.UpdatedAt))
			case "failure", "error":
				o.check, o.firstLine, o.checkURL = status.Context, firstString(status.Description, status.State), firstString(status.URL, o.url+"/checks")
				return o, nil
			}
			break
		}
		if !found && !forgeChecksSatisfied(o.mergeState) {
			o.absentCI = append(o.absentCI, required.Context)
		}
	}
	return o, nil
}

// forgeChecksSatisfied: GitHub itself reports the change mergeable, so none of its required checks is outstanding.
func forgeChecksSatisfied(mergeState string) bool {
	switch strings.ToLower(mergeState) {
	case "clean", "has_hooks", "unstable":
		return true
	}
	return false
}

// sawCheck records one check of the head.
func (o *deliveryRecoveryObservation) sawCheck(completed bool, started, ended string) {
	if !completed {
		o.headCIRunning, o.headCISince = true, earlier(o.headCISince, forgeTime(started))
	} else if at := forgeTime(ended); at.After(o.headCIEndedAt) {
		o.headCIEndedAt = at
	}
}

func earlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// Fleet's existing Actions route remains usable when the connection has
// Actions access and lacks Checks API access.
func observeFleetWorkflowRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation, checksErr error) (deliveryRecoveryObservation, error) {
	type workflowRun struct {
		ghRun
		StartedAt string `json:"run_started_at"` // of this attempt
	}
	var latest workflowRun
	emptySince := o.readAt
	completeEmpty := !emptySince.IsZero()
	for _, event := range []string{"pull_request", "workflow_dispatch"} {
		var runs struct {
			Total *int          `json:"total_count"`
			Runs  []workflowRun `json:"workflow_runs"`
		}
		var at, startedAt time.Time
		readAt := context.WithValue(ctx, forgeReadAtKey{}, &at)
		readAt = context.WithValue(readAt, forgeStartedAtKey{}, &startedAt)
		if err := readGitLabDelivery(readAt, read, "workflow_runs_sha",
			map[string]string{"workflow": deliveryWorkflow, "event": event, "sha": o.head}, &runs); err != nil {
			return o, errors.Join(checksErr, err)
		}
		if runs.Total == nil || *runs.Total != len(runs.Runs) {
			return o, errors.New("GitHub exact-head workflow list is incomplete")
		}
		if !at.IsZero() && at.Before(o.readAt) {
			o.readAt = at
		}
		completeEmpty = completeEmpty && runs.Runs != nil && *runs.Total == 0 &&
			!startedAt.IsZero() && !at.IsZero() && !at.Before(startedAt)
		if startedAt.Before(emptySince) {
			emptySince = startedAt
		}
		for _, run := range runs.Runs {
			if run.HeadSHA == o.head && run.Branch == target.worker.Branch && run.Event == event &&
				(run.ID > latest.ID || run.ID == latest.ID && run.Attempt > latest.Attempt) {
				latest = run
			}
		}
		// A manual dispatch cannot replace the check attached to the PR.
		if latest.ID != 0 {
			break
		}
	}
	number, _ := strconv.ParseInt(target.worker.Number, 10, 64)
	pr := ghPull{Number: number}
	pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = o.head, target.ref.Slug, target.worker.BaseBranch
	if latest.ID == 0 {
		w := target.worker
		if completeEmpty && deref(w.ProjectID) == "fleet" && w.ReadyObserved && w.ReadyAt.Valid && w.Head == o.head {
			o.missingCI = deliveryCIObservation(pr, w.ReadyAt.Time, emptySince, ghRun{}, nil)
		}
		return o, nil
	}
	var jobs struct{ Jobs []deliveryCIJob }
	if err := readGitLabDelivery(ctx, read, "run_jobs", map[string]string{"run_id": strconv.FormatInt(latest.ID, 10)}, &jobs); err != nil {
		return o, errors.Join(checksErr, err)
	}
	if latest.Status == "completed" && (latest.Conclusion == "cancelled" || latest.Conclusion == "failure") {
		split := ciSplitGoRun(jobs.Jobs)
		for _, job := range jobs.Jobs {
			if matchesCompletedRequiredCIJob(o.head, latest.ghRun, job, split) && job.Conclusion == "cancelled" {
				url := fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", githubPublicRepo, latest.ID, job.ID)
				o.cancelledChecks = append(o.cancelledChecks, deliveryCancelledCheck{job.Name, url})
				if latest.Event == "pull_request" {
					o.cancelledRun = latest.ghRun
				}
			}
		}
	}
	if fail := deliveryCIObservation(pr, target.worker.ReadyAt.Time, o.readAt, latest.ghRun, jobs.Jobs); fail != nil {
		o.check, o.checkURL = fail.Check, fail.URL
		o.failedJob = fail.Job
	}
	o.running = latest.Status != "completed"
	if !o.running && !slices.ContainsFunc(jobs.Jobs, func(j deliveryCIJob) bool {
		return requiredCIJobName(j.Name, false) || requiredCIJobName(j.Name, true)
	}) {
		o.absentCI = []string{"go", "app"} // The run ended before it created a required job, as with an invalid workflow file.
	}
	if o.running {
		o.pendingSince = forgeTime(latest.StartedAt)
	}
	return o, nil
}

func observeGitLabRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	w := target.worker
	o := deliveryRecoveryObservation{}
	var mr glMR
	var startedAt time.Time
	readAt := context.WithValue(ctx, forgeReadAtKey{}, &o.readAt)
	readAt = context.WithValue(readAt, forgeStartedAtKey{}, &startedAt)
	if err := readGitLabDelivery(readAt, read, "delivery_mr", map[string]string{"mr_iid": w.Number}, &mr); err != nil {
		return o, err
	}
	o.startedAt = startedAt

	if strconv.FormatInt(mr.IID, 10) != w.Number || mr.SourceProjectID <= 0 || mr.SourceProjectID != mr.TargetProjectID ||
		mr.SourceBranch != w.Branch || mr.TargetBranch != w.BaseBranch || !contract.ValidPublishingSHA(mr.SHA) {
		return o, errors.New("GitLab merge request no longer matches its managed repository, branch or target")
	}
	o.head, o.url, o.mergeState = mr.SHA, mr.WebURL, mr.DetailedMergeStatus
	o.headSince = deliveryHeadSince(w, o.head, mr.UpdatedAt)
	o.closed, o.merged = mr.State == "closed", mr.State == "merged"
	if o.closed || o.merged {
		o.closedAt, _ = time.Parse(time.RFC3339Nano, mr.ClosedAt)
		if o.closed && !o.merged && mr.SourceBranch != "" {
			var branch struct{ Name string }
			err := readGitLabDelivery(ctx, read, "delivery_branch", map[string]string{"branch": w.Branch}, &branch)
			if err == nil && branch.Name == w.Branch {
				o.branchPresent = true
			} else if err != nil {
				var he *HTTPError
				if !errors.As(err, &he) || he.Code != 404 {
					o.branchErr = err
				}
			}
		}
		return o, nil
	}
	if mr.State != "opened" {
		return o, errors.New("GitLab returned an unknown merge request state")
	}
	o.baseBranch = firstString(mr.TargetBranch, w.BaseBranch)
	o.base = forgeBaseState("gitlab", "", mr.DetailedMergeStatus, mr.HasConflicts, o.head, o.readAt)
	recordDeliveryBaseObservation(deref(w.ProjectID), target.ref.Provider, target.ref.Host, target.ref.Slug, mr.IID, w.Branch, o.baseBranch, o.base)
	o.draft = mr.Draft || mr.WorkInProgress
	o.queueLabelled = slices.Contains(mr.Labels, contract.GitLabMergeQueueLabel)
	if contract.GitLabQueueWaits(o.queueLabelled, mr.DetailedMergeStatus, mr.HasConflicts) {
		o.base.Class, o.queued = baseStateCurrent, true // the queue rebases it at its turn
	}
	o.rebase = o.base.Class == baseStateConflict || o.base.Class == baseStateBehind
	if o.draft || o.rebase {
		return o, nil
	}
	// GitLab reports a running pipeline that is not the head pipeline, such as a merge train's.
	o.running = mr.DetailedMergeStatus == "ci_still_running"
	p := mr.HeadPipeline
	// GitLab records a skip marker in the head commit as a pipeline that ran no job.
	if mr.DetailedMergeStatus == "ci_must_pass" && (p == nil || p.SHA == mr.SHA && p.Status == "skipped") {
		o.absentCI = []string{"GitLab pipeline"}
		o.requiredCIComplete = !startedAt.IsZero()
		o.missingCI = missingRequiredCI(w, o, startedAt, "/pipelines")
		return o, nil
	}
	if p == nil || p.ID <= 0 || p.SHA != mr.SHA {
		return o, nil
	}
	o.pendingSince = forgeTime(p.UpdatedAt) // A waiting pipeline changes only with its status.
	switch {
	case gitLabRecoveryPipelineInFlight(p.Status):
		o.running = true
	case p.Status == "success":
		o.queued = o.queued || mr.MergeWhenPipelineSucceeds && mr.DetailedMergeStatus == "mergeable"
	case p.Status == "failed" || p.Status == "canceled":
		o.queued = false // a failed pipeline is recovered, also on a change that waits in the queue
		return observeGitLabRecoveryFailedPipeline(ctx, read, o, p, w.Head)
	}
	return o, nil
}

func gitLabRecoveryPipelineInFlight(status string) bool {
	switch status {
	case "created", "waiting_for_resource", "preparing", "pending", "running", "scheduled":
		return true
	}
	return false
}

func observeGitLabRecoveryFailedPipeline(ctx context.Context, read gitLabDeliveryRead, o deliveryRecoveryObservation, p *glMRPipeline, publishedHead string) (deliveryRecoveryObservation, error) {
	type job struct {
		ID            int64
		Name          string
		Status        string
		AllowFailure  bool   `json:"allow_failure"`
		URL           string `json:"web_url"`
		FailureReason string `json:"failure_reason"`
	}
	var jobs []job
	jobErr := readGitLabDelivery(ctx, read, "pipeline_jobs", map[string]string{"pipeline_id": strconv.FormatInt(p.ID, 10)}, &jobs)
	if jobErr != nil && (p.Status != "failed" || o.head != publishedHead) {
		return o, jobErr
	}
	o.check, o.firstLine, o.checkURL = "GitLab pipeline", p.Status, o.url
	if p.Status == "failed" {
		o.failedGitLabPipeline = p.ID
	}
	if jobErr != nil {
		// The MR proved the failed pipeline on the published head. Discard any partial job data.
		return o, nil
	}
	slices.SortFunc(jobs, func(a, b job) int { return strings.Compare(a.Name, b.Name) })
	for _, job := range jobs {
		if job.ID <= 0 || job.AllowFailure || job.Status != "failed" && job.Status != "canceled" {
			continue
		}
		o.check, o.checkURL = job.Name, firstString(job.URL, o.url)
		if job.Status == "failed" {
			o.failedJob = deliveryFailedCIJob{id: job.ID, run: p.ID}
			if p.Status == "canceled" {
				o.canceledGitLabPipeline = p.ID
			}
		}
		o.firstLine = firstString(job.FailureReason, job.Status)
		break
	}
	return o, nil
}

// The ledger retains only a hash of the diagnostic used to recognize retries.
func deliveryFailureLine(text string) string {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error:") || strings.Contains(lower, "failed:") || strings.HasPrefix(lower, "failure:") {
			return line
		}
	}
	return ""
}
