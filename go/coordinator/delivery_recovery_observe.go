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
	"fleet/coordinator/db"
)

type deliveryGitHubCheck struct {
	ID         int64
	Name       string
	Status     string
	Conclusion string
	Head       string `json:"head_sha"`
	URL        string `json:"html_url"`
	App        struct{ ID int64 }
	Output     struct{ Summary string }
}

// Repository activity lists are filtered. An omitted head needs an exact
// unfiltered run read before its earlier activity can be cleared.
func githubRecoveryConfirmedIdle(ctx context.Context, ref contract.RepoRef, item contract.DeliveryItem, wasQueued bool, read gitLabDeliveryRead) deliveryActivityEnd {
	head := deref(item.HeadSha)
	var reply struct {
		Total *int    `json:"total_count"`
		Runs  []ghRun `json:"workflow_runs"`
	}
	var readAt time.Time
	if err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &readAt), read,
		"delivery_head_workflows", map[string]string{"sha": head}, &reply); err != nil ||
		reply.Total == nil || reply.Runs == nil || *reply.Total != len(reply.Runs) || readAt.IsZero() {
		return deliveryActivityEnd{}
	}
	for _, run := range reply.Runs {
		if run.HeadSHA != head || run.Status != "completed" && (run.Branch == deref(item.Branch) || run.Branch == "") {
			return deliveryActivityEnd{}
		}
	}
	if !wasQueued {
		return deliveryActivityEnd{idleAt: readAt}
	}
	target := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(item.Number, 10)}}
	o, err := observeGitHubRecoveryQueue(ctx, target, read, deliveryRecoveryObservation{head: head})
	if err != nil {
		return deliveryActivityEnd{}
	}
	if o.closed || o.merged {
		return deliveryActivityEnd{closedAt: o.readAt, closedHead: o.head}
	}
	if o.idleReadAt.IsZero() || o.idleReadAt.Before(readAt) {
		return deliveryActivityEnd{idleAt: o.idleReadAt}
	}
	return deliveryActivityEnd{idleAt: readAt}
}

func observeGitHubRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	w := target.worker
	o := deliveryRecoveryObservation{}
	var pr ghPull
	readAt := context.WithValue(ctx, forgeReadAtKey{}, &o.readAt)
	if err := readGitLabDelivery(readAt, read, "pull_get", map[string]string{"number": w.Number}, &pr); err != nil {
		return o, err
	}

	if strconv.FormatInt(pr.Number, 10) != w.Number || !strings.EqualFold(pr.Head.Repo.FullName, target.ref.Slug) ||
		pr.Head.Ref != w.Branch || pr.Base.Ref != w.BaseBranch || !contract.ValidPublishingSHA(pr.Head.SHA) {
		return o, errors.New("GitHub pull request no longer matches its managed repository, branch or target")
	}
	o.head, o.url, o.mergeState = pr.Head.SHA, pr.URL, pr.MergeState
	o.closed, o.merged = pr.State == "closed", pr.MergedAt != nil
	if o.closed {
		o.stateReadAt = o.readAt
		if !o.merged && pr.Head.Repo.FullName != "" && pr.Head.Ref != "" && target.checkSourceBranch {
			var branch struct{ Name string }
			err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, new(time.Time)), read, "delivery_required_branch", map[string]string{"ref": w.Branch}, &branch)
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
	o.open, o.stateReadAt = true, o.readAt
	mergeable := ""
	if pr.Mergeable != nil {
		mergeable = strconv.FormatBool(*pr.Mergeable)
	}
	o.baseBranch = firstString(pr.Base.Ref, w.BaseBranch)
	o.base = forgeBaseState("github", mergeable, pr.MergeState, false, o.head, o.readAt)
	recordDeliveryBaseObservation(deref(w.ProjectID), target.ref.Provider, target.ref.Host, target.ref.Slug, pr.Number, w.Branch, o.baseBranch, o.base)
	o.draft = pr.Draft
	o.rebase = o.base.Class == baseStateConflict || o.base.Class == baseStateBehind
	checked, err := observeGitHubRecoveryChecks(ctx, target, read, o)
	if err != nil && target.ref.Slug == githubPublicRepo && target.worker.BaseBranch == "main" {
		checked, err = observeFleetWorkflowRecovery(ctx, target, read, checked, err)
		checked.activityUnknown = true // Action runs alone do not cover every required check source.
	}
	if err != nil && (o.draft || o.rebase) {
		checked.activityUnknown = true
		return checked, nil
	}
	if err != nil || checked.running {
		return checked, err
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
		o.activityUnknown = true
		if o.headMoved {
			return o, &providerPollDeferred{until: time.Now()}
		}
		return o, nil
	}
	var queueReadAt time.Time
	if err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &queueReadAt), read,
		"delivery_merge_queue_entry", map[string]string{"number": target.worker.Number}, &reply); err != nil {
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
	if !queueReadAt.IsZero() && queueReadAt.Before(o.stateReadAt) {
		return unread("pull request observation predates the exact state read")
	}
	switch pr.State {
	case "MERGED", "CLOSED":
		if !validCommitSHA(pr.HeadRefOid) || queueReadAt.IsZero() {
			return unread("terminal pull request observation lacks a valid head or read time")
		}
		o.head, o.closed, o.merged = pr.HeadRefOid, true, pr.State == "MERGED"
		o.stateReadAt, o.readAt = queueReadAt, queueReadAt
		return o, nil
	case "OPEN":
		if !validCommitSHA(pr.HeadRefOid) {
			return unread("open pull request observation lacks a valid head")
		}
	default:
		return unread("unknown pull request state " + pr.State)
	}
	if pr.HeadRefOid != o.head {
		// A push between the REST and GraphQL reads: the next poll reads the new head.
		log.Printf("delivery recovery %s: head moved from %s to %s between reads, pass deferred", target.key(), o.head, pr.HeadRefOid)
		o.headMoved = true
		if queueReadAt.IsZero() {
			return o, &providerPollDeferred{until: time.Now()}
		}
		o.head, o.stateReadAt = pr.HeadRefOid, queueReadAt
		o.activityUnknown = true
	}
	if queueReadAt.After(o.stateReadAt) {
		o.stateReadAt = queueReadAt
	}
	if len(pr.MergeQueueEntry) == 0 {
		return unread("missing merge queue entry field")
	}
	var e *struct{ State string }
	if err := json.Unmarshal(pr.MergeQueueEntry, &e); err != nil {
		return unread("invalid merge queue entry field")
	}
	if e != nil {
		switch e.State {
		case "QUEUED", "AWAITING_CHECKS", "MERGEABLE", "LOCKED":
			o.queued = true
			o.activeAt = queueReadAt
		case "UNMERGEABLE":
		default:
			return unread("unknown merge queue state " + e.State)
		}
	}
	if o.headMoved {
		return o, &providerPollDeferred{until: time.Now()}
	}
	if !o.queued && !o.activityUnknown {
		o.idleReadAt = queueReadAt
	}
	return o, nil
}

type deliveryRequiredCheck struct {
	Context       string
	IntegrationID int64 `json:"integration_id"`
}

func gitLabPipelineActive(status string) bool {
	switch status {
	case "created", "waiting_for_resource", "preparing", "waiting_for_callback", "pending", "running", "canceling", "scheduled", "manual":
		return true
	}
	return false
}

func githubRequiredRecoveryChecks(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead) ([]deliveryRequiredCheck, error) {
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
			return nil, err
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
			return nil, err
		}
		if branch.Name != target.worker.BaseBranch {
			return nil, errors.New("GitHub returned required checks for a different target branch")
		}
		for _, name := range branch.Protection.StatusChecks.Contexts {
			if !slices.ContainsFunc(required, func(check deliveryRequiredCheck) bool { return check.Context == name }) {
				required = append(required, deliveryRequiredCheck{Context: name})
			}
		}
	}
	return required, nil
}

func observeGitHubRecoveryChecks(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation) (deliveryRecoveryObservation, error) {
	required, rulesErr := githubRequiredRecoveryChecks(ctx, target, read)
	var checks struct {
		Total *int                  `json:"total_count"`
		Runs  []deliveryGitHubCheck `json:"check_runs"`
	}
	var checksAt time.Time
	checksErr := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &checksAt), read, "delivery_check_runs",
		map[string]string{"sha": o.head}, &checks)
	if checksErr == nil && (checks.Total == nil || *checks.Total != len(checks.Runs)) {
		checksErr = errors.New("GitHub exact-head check list is incomplete")
	}
	if !checksAt.IsZero() && checksAt.Before(o.readAt) {
		o.readAt = checksAt
	}
	for _, check := range checks.Runs {
		if check.Head == o.head && check.ID > 0 && check.Status != "completed" {
			o.running = true
			o.activeAt = checksAt
		}
	}
	slices.SortFunc(required, func(a, b deliveryRequiredCheck) int { return strings.Compare(a.Context, b.Context) })
	missing := map[string]bool{}
	var failedCheck deliveryGitHubCheck
	for _, name := range required {
		if name.Context == "code-review" {
			continue // Verified review has a separate custody and completion path.
		}
		var latest deliveryGitHubCheck
		for _, check := range checks.Runs {
			if check.Head != o.head || check.Name != name.Context || name.IntegrationID != 0 && check.App.ID != name.IntegrationID {
				continue
			}
			if check.ID > latest.ID {
				latest = check
			}
		}
		if latest.ID == 0 {
			missing[name.Context] = true
			continue
		}
		if latest.Status != "completed" {
			continue
		}
		if o.check != "" || !failedRequiredCI(latest.Conclusion) && latest.Conclusion != "cancelled" {
			continue
		}
		failedCheck = latest
		o.check, o.checkURL = latest.Name, firstString(latest.URL, o.url+"/checks")
		o.firstLine = firstString(deliveryFailureLine(latest.Output.Summary), latest.Conclusion)
	}
	// The same required context can have both a check run and a classic status.
	var statuses struct {
		SHA      string
		Total    *int `json:"total_count"`
		Statuses []struct {
			Context, State, Description string
			URL                         string `json:"target_url"`
		}
	}
	var statusAt time.Time
	if err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &statusAt), read, "commit_status",
		map[string]string{"ref": o.head}, &statuses); err != nil {
		if len(missing) == 0 && rulesErr == nil && checksErr == nil {
			o.activityUnknown = true
			return o, nil
		}
		return o, errors.Join(rulesErr, checksErr, err)
	}
	if statuses.SHA != o.head {
		return o, errors.New("GitHub returned commit statuses for a different head")
	}
	if statuses.Total == nil || *statuses.Total != len(statuses.Statuses) {
		o.activityUnknown = true
	}
	if !statusAt.IsZero() && statusAt.Before(o.readAt) {
		o.readAt = statusAt
	}
	for _, status := range statuses.Statuses {
		if status.State == "pending" {
			o.running = true
			if statusAt.After(o.activeAt) {
				o.activeAt = statusAt
			}
		}
	}
	for _, check := range required {
		if check.Context == "code-review" {
			continue
		}
		for _, status := range statuses.Statuses {
			if status.Context != check.Context {
				continue
			}
			if check.IntegrationID == 0 {
				delete(missing, check.Context)
			}
			switch status.State {
			case "pending":
			case "failure", "error":
				if o.check == "" {
					o.check, o.firstLine, o.checkURL = status.Context, firstString(status.Description, status.State), firstString(status.URL, o.url+"/checks")
				}
			case "success":
			default:
				o.activityUnknown = true
			}
			break
		}
	}
	o.activityUnknown = o.activityUnknown || len(missing) > 0
	if failedCheck.ID != 0 {
		var annotations []struct {
			Level   string `json:"annotation_level"`
			Message string
		}
		if err := readGitLabDelivery(ctx, read, "delivery_check_annotations",
			map[string]string{"id": strconv.FormatInt(failedCheck.ID, 10)}, &annotations); err != nil {
			return o, err
		}
		for _, annotation := range annotations {
			if annotation.Level == "failure" && annotation.Message != "" {
				o.firstLine = firstString(deliveryFailureLine(annotation.Message), strings.TrimSpace(strings.SplitN(annotation.Message, "\n", 2)[0]))
				break
			}
		}
	}

	return o, errors.Join(rulesErr, checksErr)
}

// Fleet's existing Actions route remains usable when the connection has
// Actions access and lacks Checks API access.
func observeFleetWorkflowRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation, checksErr error) (deliveryRecoveryObservation, error) {
	var latest ghRun
	for _, event := range []string{"pull_request", "workflow_dispatch"} {
		var runs struct {
			Total *int    `json:"total_count"`
			Runs  []ghRun `json:"workflow_runs"`
		}
		var at time.Time
		if err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &at), read, "workflow_runs_sha",
			map[string]string{"workflow": deliveryWorkflow, "event": event, "sha": o.head}, &runs); err != nil {
			return o, errors.Join(checksErr, err)
		}
		if runs.Total == nil || *runs.Total != len(runs.Runs) {
			return o, errors.New("GitHub exact-head workflow list is incomplete")
		}
		if !at.IsZero() && at.Before(o.readAt) {
			o.readAt = at
		}
		for _, run := range runs.Runs {
			if run.HeadSHA != o.head || run.Branch != target.worker.Branch || run.Event != event {
				continue
			}
			if run.Status != "completed" {
				o.running = true
				if at.After(o.activeAt) {
					o.activeAt = at
				}
			}
			if run.ID > latest.ID || run.ID == latest.ID && run.Attempt > latest.Attempt {
				latest = run
			}
		}
	}
	if latest.ID != 0 {
		var jobs struct{ Jobs []deliveryCIJob }
		if err := readGitLabDelivery(ctx, read, "run_jobs", map[string]string{"run_id": strconv.FormatInt(latest.ID, 10)}, &jobs); err != nil {
			return o, errors.Join(checksErr, err)
		}
		number, _ := strconv.ParseInt(target.worker.Number, 10, 64)
		pr := ghPull{Number: number}
		pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = o.head, githubPublicRepo, target.worker.BaseBranch
		if fail := deliveryCIObservation(pr, target.worker.ReadyAt, o.readAt, latest, jobs.Jobs); fail != nil {
			o.check, o.checkURL = fail.Check, fail.URL
		}
	}
	return o, nil
}

func observeGitLabRecovery(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	w := target.worker
	o := deliveryRecoveryObservation{}
	var mr struct {
		glMR
		Pipeline  json.RawMessage `json:"head_pipeline"`
		AutoMerge *bool           `json:"merge_when_pipeline_succeeds"`
	}
	readAt := context.WithValue(ctx, forgeReadAtKey{}, &o.readAt)
	if err := readGitLabDelivery(readAt, read, "delivery_mr", map[string]string{"mr_iid": w.Number}, &mr); err != nil {
		return o, err
	}

	if strconv.FormatInt(mr.IID, 10) != w.Number || mr.SourceProjectID <= 0 || mr.SourceProjectID != mr.TargetProjectID ||
		mr.SourceBranch != w.Branch || mr.TargetBranch != w.BaseBranch || !contract.ValidPublishingSHA(mr.SHA) {
		return o, errors.New("GitLab merge request no longer matches its managed repository, branch or target")
	}
	o.head, o.url, o.mergeState = mr.SHA, mr.WebURL, mr.DetailedMergeStatus
	o.closed, o.merged = mr.State == "closed", mr.State == "merged"
	if o.closed || o.merged {
		o.stateReadAt = o.readAt
		if o.closed && !o.merged && mr.SourceBranch != "" && target.checkSourceBranch {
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
	o.open, o.stateReadAt = true, o.readAt
	if mr.AutoMerge != nil {
		mr.MergeWhenPipelineSucceeds = *mr.AutoMerge
	}
	mergeKnownIdle := mr.AutoMerge != nil && !mr.MergeWhenPipelineSucceeds &&
		mr.DetailedMergeStatus != "" && mr.DetailedMergeStatus != "checking" && mr.DetailedMergeStatus != "unchecked" && mr.DetailedMergeStatus != "preparing"
	o.baseBranch = firstString(mr.TargetBranch, w.BaseBranch)
	o.base = forgeBaseState("gitlab", "", mr.DetailedMergeStatus, mr.HasConflicts, o.head, o.readAt)
	recordDeliveryBaseObservation(deref(w.ProjectID), target.ref.Provider, target.ref.Host, target.ref.Slug, mr.IID, w.Branch, o.baseBranch, o.base)
	o.draft = mr.Draft || mr.WorkInProgress
	o.rebase = o.base.Class == baseStateConflict || o.base.Class == baseStateBehind
	// GitLab reports a running pipeline that is not the head pipeline, such as a merge train's.
	o.running = mr.DetailedMergeStatus == "ci_still_running"
	if o.running {
		o.activeAt = o.readAt
	}
	var p *glMRPipeline
	if len(mr.Pipeline) > 0 {
		if err := json.Unmarshal(mr.Pipeline, &p); err != nil {
			o.activityUnknown = true
			return observeGitLabRecoveryActivity(ctx, target, read, o), err
		}
		if p == nil && mergeKnownIdle && !o.running {
			o.idleReadAt = o.readAt
		}
	}
	if p == nil || p.ID <= 0 || p.SHA != mr.SHA {
		o.activityUnknown = o.idleReadAt.IsZero() && !o.running
		return observeGitLabRecoveryActivity(ctx, target, read, o), nil
	}
	if gitLabPipelineActive(p.Status) {
		o.running = true
		o.activeAt = o.readAt
		return o, nil
	}
	switch p.Status {
	case "success", "failed", "canceled", "skipped":
		o.queued = p.Status == "success" && mr.MergeWhenPipelineSucceeds && mr.DetailedMergeStatus == "mergeable"
		if o.queued {
			o.activeAt = o.readAt
		}
		if mergeKnownIdle && !o.running {
			o.idleReadAt = o.readAt
		}
		o.activityUnknown = !mergeKnownIdle && !o.queued && !o.running
		o = observeGitLabRecoveryActivity(ctx, target, read, o)
		if !o.running && !o.draft && !o.rebase && (p.Status == "failed" || p.Status == "canceled") {
			return observeGitLabRecoveryFailedPipeline(ctx, read, o, p)
		}
	default:
		o.activityUnknown = !o.running
		return observeGitLabRecoveryActivity(ctx, target, read, o), nil
	}
	return o, nil
}

func observeGitLabRecoveryActivity(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o deliveryRecoveryObservation) deliveryRecoveryObservation {
	if !validCommitSHA(o.head) || o.closed || o.merged || o.running || o.queued {
		return o
	}
	refs := gitLabPipelineRefs(workerNumber(target.worker.Number), target.worker.Branch)
	for _, tool := range []string{"delivery_head_pipelines", "delivery_head_child_pipelines"} {
		var pipelines []glPipeline
		var readAt time.Time
		err := readGitLabDelivery(context.WithValue(ctx, forgeReadAtKey{}, &readAt), read,
			tool, map[string]string{"sha": o.head}, &pipelines)
		if err != nil || pipelines == nil || len(pipelines) >= 100 || readAt.IsZero() {
			o.activityUnknown = true
		}
		for _, pipeline := range pipelines {
			if pipeline.SHA != o.head || pipeline.Ref == "" {
				o.activityUnknown = true
				continue
			}
			if !slices.Contains(refs[:], pipeline.Ref) {
				continue
			}
			if gitLabPipelineActive(pipeline.Status) {
				o.running = true
				o.activeAt = readAt
				continue
			}
			switch pipeline.Status {
			case "success", "failed", "canceled", "skipped":
			default:
				o.activityUnknown = true
			}
		}
		if o.running {
			break
		}
		if !readAt.IsZero() && readAt.Before(o.idleReadAt) {
			o.idleReadAt = readAt
		}
	}
	if o.activityUnknown || o.running {
		o.idleReadAt = time.Time{}
	}
	return o
}

func gitLabRecoveryQueueEnd(ctx context.Context, ref contract.RepoRef, item contract.DeliveryItem, read gitLabDeliveryRead) deliveryActivityEnd {
	target := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{
		Number: strconv.FormatInt(item.Number, 10), Branch: deref(item.Branch), BaseBranch: deref(item.BaseBranch),
	}}
	o, err := observeGitLabRecovery(ctx, target, read)
	if err == nil && (o.closed || o.merged) {
		return deliveryActivityEnd{closedAt: o.readAt, closedHead: o.head}
	}
	if err != nil || o.head != deref(item.HeadSha) || o.running || o.queued || o.activityUnknown || !o.open {
		return deliveryActivityEnd{}
	}
	return deliveryActivityEnd{idleAt: o.idleReadAt}
}

func observeGitLabRecoveryFailedPipeline(ctx context.Context, read gitLabDeliveryRead, o deliveryRecoveryObservation, p *glMRPipeline) (deliveryRecoveryObservation, error) {
	type job struct {
		ID            int64
		Name          string
		Status        string
		AllowFailure  bool   `json:"allow_failure"`
		URL           string `json:"web_url"`
		FailureReason string `json:"failure_reason"`
	}
	var jobs []job
	if err := readGitLabDelivery(ctx, read, "pipeline_jobs", map[string]string{"pipeline_id": strconv.FormatInt(p.ID, 10)}, &jobs); err != nil {
		return o, err
	}
	slices.SortFunc(jobs, func(a, b job) int { return strings.Compare(a.Name, b.Name) })
	o.check, o.firstLine, o.checkURL = "GitLab pipeline", p.Status, o.url
	for _, job := range jobs {
		if job.ID <= 0 || job.AllowFailure || job.Status != "failed" && job.Status != "canceled" {
			continue
		}
		o.check, o.checkURL = job.Name, firstString(job.URL, o.url)
		raw, err := read(ctx, "job_log", map[string]string{"job_id": strconv.FormatInt(job.ID, 10)})
		if err != nil {
			return o, err
		}
		var trace struct{ Text string }
		if err := json.Unmarshal(raw, &trace); err != nil {
			return o, fmt.Errorf("GitLab job log is unreadable: %w", err)
		}
		o.firstLine = firstString(deliveryFailureLine(trace.Text), job.FailureReason, job.Status)
		break
	}
	return o, nil
}

// Only the hash of the diagnostic is retained by the recovery ledger. Raw
// forge output stays in the scoped CI tool and is never added to a wake.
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
