package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const prCIRecovery = "pr-ci-wake"
const prCIMissingAfter = 10 * time.Minute

// A worker that ended with only CI pending is woken by the pipeline result. A pipeline that
// reports nothing this long after the run ended shows in stalls with its cause.
const (
	ciPendingStallAfter = 60 * time.Minute
	ciPendingRecovery   = "ci-pending"
)

// ciPendingStall reports the stall reason when the change's CI has stayed pending, with no
// result, for ciPendingStallAfter. The wait starts when the worker's run ended or when this CI
// attempt or queue entry started, whichever is later: a rerun hours after the run is a new wait.
func ciPendingStall(o deliveryRecoveryObservation, latest db.TaskAcceptanceExecutionRow) (since time.Time, reason string, ok bool) {
	if !(o.running || o.queued || len(o.absentCI) > 0 || o.missingCI != nil) || o.draft || o.rebase || o.closed || o.merged ||
		latest.EndedAt == nil || o.readAt.IsZero() {
		return time.Time{}, "", false
	}
	since = *latest.EndedAt
	starts := []time.Time{o.pendingSince}
	if !o.running && !o.queued {
		// CI that never started waits from this head's readiness, or from the check that may still lead to it.
		starts = []time.Time{o.headSince, o.headCIEndedAt}
		if o.headCIRunning {
			starts[1] = o.headCISince
		}
	}
	for _, start := range starts {
		if start.After(since) {
			since = start
		}
	}
	waited := o.readAt.Sub(since)
	if waited < ciPendingStallAfter {
		return time.Time{}, "", false
	}
	state := "required CI has not started"
	switch {
	case o.queued:
		state = "the change is queued in the merge queue"
	case o.running:
		state = "the pipeline is still running or queued"
	}
	return since, fmt.Sprintf("CI for %s at %s has been pending for %d minutes without a result: %s. Checks: %s",
		o.url, o.head, int(waited/time.Minute), state, firstString(o.checkURL, o.url+"/checks")), true
}

type deliveryCIAlert struct {
	Head  string `json:"head"`
	Check string `json:"check"`
	URL   string `json:"url"`
	Job   deliveryFailedCIJob
}

type deliveryFailedCIJob struct {
	id, run int64
}

func gitHubDeliveryFailedJob(ref contract.RepoRef, details string) deliveryFailedCIJob {
	prefix := "https://" + ref.Host + "/" + ref.Slug + "/actions/runs/"
	if len(details) <= len(prefix) || !strings.EqualFold(details[:len(prefix)], prefix) {
		return deliveryFailedCIJob{}
	}
	path, _, _ := strings.Cut(details[len(prefix):], "?")
	run, job, _ := strings.Cut(path, "/job/")
	runID, _ := strconv.ParseInt(run, 10, 64)
	jobID, _ := strconv.ParseInt(job, 10, 64)
	return deliveryFailedCIJob{id: jobID, run: runID}
}

func readDeliveryCheckExcerpt(ctx context.Context, target deliveryRecoveryTarget, read gitLabDeliveryRead, o *deliveryRecoveryObservation) {
	job := o.failedJob
	if job.id <= 0 || job.run <= 0 {
		o.logGap = "the forge did not identify a failed job on this head"
		return
	}
	var result contract.PublishingCILogsReply
	args := map[string]string{"host": target.ref.Host, "branch": target.worker.Branch,
		"head": o.head, "job_id": strconv.FormatInt(job.id, 10)}
	if err := readGitLabDelivery(ctx, read, "delivery_job_excerpt", args, &result); err != nil {
		o.logGap = "the scoped log read failed"
		return
	}
	run := result.RunId
	if target.ref.Provider == "gitlab" {
		run = result.PipelineId
	}
	if result.Provider != contract.PublishingProvider(target.ref.Provider) || result.Host != target.ref.Host ||
		!strings.EqualFold(result.Repo, target.ref.Slug) || result.Branch != target.worker.Branch ||
		result.HeadSha != o.head || result.JobId != job.id || valueOr(run) != job.run {
		o.logGap = "the log did not match the verified job, branch and head"
		return
	}
	windows := result.Windows
	if result.Tail != nil {
		windows = append(windows, *result.Tail)
	}
	for _, w := range windows {
		if w.Source == contract.PublishingCIWindowSourceLog && w.StartByte >= 0 &&
			w.StartByte < w.EndByte && w.EndByte <= int64(len(result.Excerpt)) {
			excerpt := result.Excerpt[w.StartByte:w.EndByte]
			if strings.TrimSpace(excerpt) == "" {
				continue
			}
			o.logExcerpt = excerpt
			if target.ref.Provider == "gitlab" {
				o.firstLine = firstString(deliveryFailureLine(o.logExcerpt), o.firstLine)
			}
			return
		}
	}
	o.logGap = "the forge did not return a usable log window"
}

type deliveryCIJob struct {
	ID         int64
	Name       string
	Status     string
	Conclusion string
	HeadSHA    string `json:"head_sha"`
	RunID      int64  `json:"run_id"`
	RunAttempt int64  `json:"run_attempt"`
	Steps      []struct{ Name, Conclusion string }
}

// missingRequiredCI is the alert for a ready head in any project whose required checks never appeared. It needs
// a complete list read, begun after the threshold, and no other check on the head that moved within it: a
// required check can depend on a job that has only just finished.
func missingRequiredCI(w db.DeliveryCIWorkersRow, o deliveryRecoveryObservation, startedAt time.Time, page string) *deliveryCIAlert {
	threshold := w.ReadyAt.Time.Add(prCIMissingAfter)
	if len(o.absentCI) == 0 || o.check != "" || o.running || len(o.cancelledChecks) > 0 ||
		!w.ReadyObserved || !w.ReadyAt.Valid || w.Head != o.head || !o.requiredCIComplete ||
		!startedAt.After(threshold) || !o.readAt.After(threshold) || o.readAt.Before(startedAt) ||
		o.headCIRunning || o.headCIEndedAt.Add(prCIMissingAfter).After(o.readAt) {
		return nil
	}
	return &deliveryCIAlert{Head: o.head, URL: o.url + page,
		Check: "Required CI did not start within ten minutes of readiness. Missing: " + strings.Join(o.absentCI, ", ")}
}

// deliveryHeadSince is the readiness of the observed head. For a head no managed receipt proves ready, such as an
// outside push, it is the forge's last change of the request: a wait never counts from another head.
func deliveryHeadSince(w db.DeliveryCIWorkersRow, head, updatedAt string) time.Time {
	if w.ReadyObserved && w.ReadyAt.Valid && w.Head == head {
		return w.ReadyAt.Time
	}
	return forgeTime(updatedAt)
}

// forgeTime reads a forge timestamp. Zero: absent or unreadable.
func forgeTime(s string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, s)
	return at
}

func deliveryCIEligible(pr ghPull) bool {
	return pr.Number > 0 && !pr.Draft && pr.Base.Ref == "main" &&
		strings.EqualFold(pr.Head.Repo.FullName, githubPublicRepo) && contract.ValidPublishingSHA(pr.Head.SHA)
}

func failedRequiredCI(conclusion string) bool {
	return conclusion == "failure" || conclusion == "timed_out" || conclusion == "startup_failure" || conclusion == "action_required"
}

func deliveryCIObservation(pr ghPull, ready, now time.Time, run ghRun, jobs []deliveryCIJob) *deliveryCIAlert {
	if !deliveryCIEligible(pr) {
		return nil
	}
	prURL := fmt.Sprintf("https://github.com/%s/pull/%d", githubPublicRepo, pr.Number)
	if run.ID == 0 && !ready.IsZero() && now.After(ready.Add(prCIMissingAfter)) {
		return &deliveryCIAlert{Head: pr.Head.SHA, Check: "No CI workflow run more than ten minutes after readiness", URL: prURL + "/checks"}
	}
	if run.HeadSHA != pr.Head.SHA {
		return nil
	}
	// With every part green, a failed go failed on its own (its tested-tree check) and is the job to report.
	split := ciSplitGoRun(jobs) && !ciGoPartsPassed(pr.Head.SHA, run, jobs)
	for _, job := range jobs {
		// Fleet's ruleset requires the go and app CI jobs. Other jobs are advisory.
		if !matchesCompletedRequiredCIJob(pr.Head.SHA, run, job, split) || !failedRequiredCI(job.Conclusion) {
			continue
		}
		name := job.Name
		for _, step := range job.Steps {
			if failedRequiredCI(step.Conclusion) {
				name += " / " + step.Name
				break
			}
		}
		return &deliveryCIAlert{Head: pr.Head.SHA, Check: name,
			URL: fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", githubPublicRepo, run.ID, job.ID),
			Job: deliveryFailedCIJob{id: job.ID, run: run.ID}}
	}
	return nil
}

// ciGoParts: the jobs behind the required go check (ci.yml). There go only needs them and fails unless each succeeded,
// so its own log names no failing test and a cancelled part makes it fail. In a run that has them they stand for go:
// a failure points at the job with the log, and a cancelled part stays a cancelled run that is rerun.
const ciBrowserPart = "browser-stability"

var ciGoParts = []string{"go-build", "go-test", "ui-stability", ciBrowserPart}

func ciSplitGoRun(jobs []deliveryCIJob) bool {
	return slices.ContainsFunc(jobs, func(j deliveryCIJob) bool { return slices.Contains(ciGoParts, j.Name) })
}

// ciGoPartsPassed: each part of go in this run attempt on head completed with success.
func ciGoPartsPassed(head string, run ghRun, jobs []deliveryCIJob) bool {
	for _, part := range ciGoParts {
		// Earlier workflows ran this suite inside ui-stability.
		if part == ciBrowserPart && !slices.ContainsFunc(jobs, func(j deliveryCIJob) bool { return j.Name == part }) {
			continue
		}
		if !slices.ContainsFunc(jobs, func(j deliveryCIJob) bool {
			return j.Name == part && matchesCompletedRequiredCIJob(head, run, j, true) && j.Conclusion == "success"
		}) {
			return false
		}
	}
	return true
}

// ciGoPartCheck: for a failed go check, the check of the part that made it fail (a failed part first, else a cancelled
// one), so the excerpt, the link and the annotations come from that job and a cancelled part reads as cancelled.
func ciGoPartCheck(runs []deliveryGitHubCheck, head string, gate deliveryGitHubCheck) deliveryGitHubCheck {
	if gate.Status != "completed" || !failedRequiredCI(gate.Conclusion) {
		return gate
	}
	var failed, cancelled deliveryGitHubCheck
	for _, part := range ciGoParts {
		var latest deliveryGitHubCheck
		for _, check := range runs {
			if check.Head == head && check.Name == part && check.App.ID == gate.App.ID && check.ID > latest.ID {
				latest = check
			}
		}
		switch {
		case latest.Status != "completed":
		case failedRequiredCI(latest.Conclusion) && failed.ID == 0:
			failed = latest
		case latest.Conclusion == "cancelled" && cancelled.ID == 0:
			cancelled = latest
		}
	}
	if failed.ID > 0 {
		return failed
	}
	if cancelled.ID > 0 {
		return cancelled
	}
	return gate
}

// ciGoPartsRunning: a part of go is unfinished in its latest check on head, since the earliest start among those.
func ciGoPartsRunning(runs []deliveryGitHubCheck, head string) (since time.Time, running bool) {
	for _, part := range ciGoParts {
		var latest deliveryGitHubCheck
		for _, check := range runs {
			if check.Head == head && check.Name == part && check.ID > latest.ID {
				latest = check
			}
		}
		if latest.ID != 0 && latest.Status != "completed" {
			since, running = earlier(since, forgeTime(latest.StartedAt)), true
		}
	}
	return since, running
}

// rollupRequiredCIFailed: a failed go or app in a status rollup; with the parts of go present, the parts stand for go.
func rollupRequiredCIFailed(rollup []struct{ Status, Conclusion, State, Name string }) bool {
	split := slices.ContainsFunc(rollup, func(c struct{ Status, Conclusion, State, Name string }) bool {
		return slices.Contains(ciGoParts, c.Name)
	})
	gateFailed, partsPassed := false, true
	for _, check := range rollup {
		state := firstString(check.Conclusion, check.State, check.Status)
		stage, _ := observedPublishingCheck(state)
		if requiredCIJobName(check.Name, split) && stage == contract.ThreadDeliveryStageChecksFailed {
			return true
		}
		if check.Name == "go" && stage == contract.ThreadDeliveryStageChecksFailed {
			gateFailed = true
		}
		if slices.Contains(ciGoParts, check.Name) && !strings.EqualFold(state, "success") {
			partsPassed = false
		}
	}
	// go failed on its own (its tree check) while every part passed.
	return gateFailed && partsPassed
}

func requiredCIJobName(name string, split bool) bool {
	if split {
		return name == "app" || slices.Contains(ciGoParts, name)
	}
	return name == "go" || name == "app"
}

func matchesCompletedRequiredCIJob(head string, run ghRun, job deliveryCIJob, split bool) bool {
	return requiredCIJobName(job.Name, split) && job.ID > 0 && job.HeadSHA == head &&
		job.RunID == run.ID && (job.RunAttempt == 0 || job.RunAttempt == run.Attempt) && job.Status == "completed"
}

// A granted rerun already tracks this head while it runs and hands the
// result back to the owner. Leave a refused or held handoff eligible here.
func publishingCIHandlesHead(q *Request, target deliveryRecoveryTarget, head string) (bool, error) {
	round := ciRecoveryRoundKey(target.ref.Host, target.ref.Slug, target.worker.Number, head)
	id, err := q.db().CIRecoveryActive(q.ctx(), round)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	row, err := q.db().CIRecoveryGet(q.ctx(), id)
	if err != nil {
		return false, err
	}
	switch row.State {
	case "queued", "rate_limited", "dispatch_unknown", "dispatched", "observing", "handoff_pending":
		return true, nil
	}
	return false, nil
}

// The automatic route spends the same round as worker and owner requests.
func reserveCancelledCIRerun(q *Request, t db.Task, target deliveryRecoveryTarget, o deliveryRecoveryObservation) (bool, error) {
	w, run := target.worker, o.cancelledRun
	if !projectpublisher.Serves(deref(t.ProjectID), target.ref) || !target.latestChange ||
		o.draft || o.rebase || o.head != w.Head || run.ID <= 0 || run.Attempt != 1 || w.ExecutionID == "" {
		return false, nil
	}
	if owned, err := publishingCIHandlesHead(q, target, o.head); err != nil || owned {
		return owned, err
	}
	reviewed, err := deliveryRecoveryReviewed(q, "fleet", target.ref, w.Branch, o.head)
	if err != nil || !reviewed {
		return false, err
	}
	veto, err := publishingVetoed(q, "fleet", target.ref.Slug, w.Number, w.Branch)
	if err != nil || veto {
		return veto, err
	}
	number := workerNumber(w.Number)
	round := ciRecoveryRoundKey(target.ref.Host, target.ref.Slug, w.Number, o.head)
	if _, err := q.db().CIRecoveryActive(q.ctx(), round); !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	payload, err := ciSource(q, "fleet", w.ExecutionID, "", true)
	if err != nil {
		code, _, _ := errorAnswer(err)
		if code == 403 || code == 404 || code == 409 {
			return false, nil
		}
		return false, err
	}
	p := payload.Target
	workflow, _, _ := strings.Cut(run.Path, "@")
	if payload.Task != t.ID || payload.Session != deref(w.SessionID) || p.BaseBranch != w.BaseBranch ||
		deref(p.Branch) != w.Branch || workflow != p.CiRecovery.Policy.Workflow {
		return false, nil
	}
	requestID, requestKey := cancelledCIRequest(target, o)
	if _, err := q.db().CIRequestGet(q.ctx(), requestKey); !errors.Is(err, pgx.ErrNoRows) {
		return false, err // A refused preflight must not loop on the same observation.
	}
	r := contract.PublishingRerunFailedRequest{ProjectId: t.ProjectID, ExpectedHeadSha: o.head, Number: number,
		RunId: run.ID, Attempt: run.Attempt, RequestId: requestID, Reason: "Required PR check cancelled"}
	_, err = enqueueCIRerun(q, &r, payload, requestKey, ciRecoveryRequest{
		Request: r, Session: payload.Session, Director: payload.Director, Actor: "program-worker", Source: w.ExecutionID,
	})
	return err == nil, err
}

func cancelledCIRequest(target deliveryRecoveryTarget, o deliveryRecoveryObservation) (id, key string) {
	id = fmt.Sprintf("cancelled-ci:%s:%d:%d", ciRecoveryRoundKey(target.ref.Host, target.ref.Slug, target.worker.Number, o.head), o.cancelledRun.ID, o.cancelledRun.Attempt)
	return id, sha256Text("fleet\x00" + id)
}

// refusedCancelledCIRerun says why Fleet's own rerun of the cancelled run was refused, "" when it was not. The Problem of
// the cancelled check carries it: a refusal that nobody reads stops every later rerun for the same cause.
func refusedCancelledCIRerun(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation) (string, error) {
	_, key := cancelledCIRequest(target, o)
	request, err := q.db().CIRequestGet(q.ctx(), key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	recovery, err := ciRecoveryRead(q, request.RecoveryID)
	if err != nil || recovery.Evidence == nil || recovery.Evidence.State != contract.PublishingCIStateRefused {
		return "", err
	}
	return ". Fleet's own rerun was refused: " + recovery.Evidence.Reason, nil
}
