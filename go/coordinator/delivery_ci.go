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

	"github.com/jackc/pgx/v5"
)

const prCIRecovery = "pr-ci-wake"
const prCIMissingAfter = 10 * time.Minute

type deliveryCIAlert struct {
	Head  string `json:"head"`
	Check string `json:"check"`
	URL   string `json:"url"`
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

func deliveryCIEligible(pr ghPull) bool {
	return pr.Number > 0 && !pr.Draft && pr.Base.Ref == "main" &&
		strings.EqualFold(pr.Head.Repo.FullName, githubPublicRepo) && contract.ValidPublishingSHA(pr.Head.SHA)
}

func deliveryCIWorkerPass(ctx context.Context, a *App, open []ghPull, now time.Time) {
	byNumber := map[string]ghPull{}
	var revisions []string
	for _, pr := range open {
		if deliveryCIEligible(pr) {
			number := strconv.FormatInt(pr.Number, 10)
			byNumber[number] = pr
			revisions = append(revisions, number+":"+pr.Head.SHA)
		}
	}
	if len(byNumber) == 0 {
		return
	}
	var workers []db.DeliveryCIWorkersRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		workers, err = q.db().DeliveryCIWorkers(q.ctx(), revisions)
		return err
	}); err != nil {
		log.Printf("delivery PR CI worker bindings: %v", err)
		return
	}
	for _, worker := range workers {
		pr := byNumber[worker.Number]
		if pr.Head.SHA != worker.Head || pr.Head.Ref != worker.Branch || deref(worker.SessionID) == "" {
			continue
		}
		if err := deliveryCIWorkerPoll(ctx, a, pr, worker, now); err != nil {
			log.Printf("delivery PR CI #%d: %v", pr.Number, err)
		}
	}
}

func deliveryCIWorkerPoll(ctx context.Context, a *App, pr ghPull, worker db.DeliveryCIWorkersRow, now time.Time) error {
	read := func(tool string, args map[string]string, into any) error {
		args["owner"], args["repo"] = ciOwner, ciRepo
		raw, err := githubReadKeyed(ctx, a, ciProject, tool, args)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, into)
	}
	var latest ghRun
	for _, event := range []string{"pull_request", "workflow_dispatch"} {
		var reply struct {
			Total *int    `json:"total_count"`
			Runs  []ghRun `json:"workflow_runs"`
		}
		if err := read("workflow_runs_sha", map[string]string{"workflow": deliveryWorkflow, "event": event, "sha": worker.Head}, &reply); err != nil {
			return err
		}
		if reply.Total == nil || reply.Runs == nil || *reply.Total != len(reply.Runs) {
			return errors.New("exact-head CI workflow list is incomplete")
		}
		for _, run := range reply.Runs {
			if run.HeadSHA != worker.Head || run.Event != event || run.ID <= 0 || run.Attempt <= 0 || run.Status == "" {
				return errors.New("exact-head CI workflow evidence does not match")
			}
			if run.Branch != pr.Head.Ref {
				continue
			}
			if run.ID > latest.ID || run.ID == latest.ID && run.Attempt > latest.Attempt {
				latest = run
			}
		}
	}
	var jobs []deliveryCIJob
	if latest.Status == "in_progress" || latest.Status == "completed" && latest.Conclusion != "success" {
		var reply struct {
			Jobs []deliveryCIJob `json:"jobs"`
		}
		if err := read("run_jobs", map[string]string{"run_id": strconv.FormatInt(latest.ID, 10)}, &reply); err != nil {
			return err
		}
		jobs = reply.Jobs
	}
	alert := deliveryCIObservation(pr, worker.ReadyAt, now, latest, jobs)
	if alert == nil {
		return nil
	}
	// Recheck the PR after collecting CI data so a changed head or a redraft
	// cannot dispatch a worker using the earlier open-list observation.
	var current struct {
		ghPull
		State string
	}
	if err := read("pull_get", map[string]string{"number": worker.Number}, &current); err != nil {
		return err
	}
	if current.State != "open" || !deliveryCIEligible(current.ghPull) || current.Number != pr.Number ||
		current.Head.SHA != pr.Head.SHA || current.Head.Ref != pr.Head.Ref {
		return nil
	}
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return admitDeliveryCIWorker(q, time.Now().UTC(), worker, *alert)
	})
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
	for _, job := range jobs {
		// Fleet's ruleset requires the go and app CI jobs. Other jobs are advisory.
		if (job.Name != "go" && job.Name != "app") || job.ID <= 0 || job.HeadSHA != pr.Head.SHA ||
			job.RunID != run.ID || job.RunAttempt != 0 && job.RunAttempt != run.Attempt || job.Status != "completed" || !failedRequiredCI(job.Conclusion) {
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
			URL: fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", githubPublicRepo, run.ID, job.ID)}
	}
	return nil
}

func admitDeliveryCIWorker(q *Request, now time.Time, worker db.DeliveryCIWorkersRow, alert deliveryCIAlert) error {
	id := deref(worker.TaskID)
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) || err == nil && (t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
		return nil
	}
	if err != nil {
		return err
	}
	if t.HeldBy != nil || deref(t.ProjectID) != ciProject || deref(t.ProjectID) != deref(worker.ProjectID) {
		return nil
	}
	target := db.DeliveryCIWakeSeenParams{TaskTarget: "task:" + t.ID, Head: alert.Head}
	if seen, err := q.db().DeliveryCIWakeSeen(q.ctx(), target); err != nil || seen {
		return err
	}
	if veto, err := q.db().AuditFleetRepublishVeto(q.ctx(), db.AuditFleetRepublishVetoParams{Number: worker.Number, Branch: worker.Branch}); err != nil || veto {
		return err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (latest.Kind != db.ExecutionKindAgentRun ||
		deref(latest.SessionID) != deref(worker.SessionID) || designStageExecution(latest)) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := recoveryControlReady(q, t, latest, prCIRecovery, "retry", true, false); err != nil {
		return deliveryCIAdmissionError(err)
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		return err
	}
	if owned, err := publishingCIHandlesHead(q, worker); err != nil || owned {
		return err
	}
	if _, err := q.db().TaskDeliveryProof(q.ctx(), t.ID); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	execution, err := executionMaybe(q, latest.ID)
	if err != nil || execution == nil {
		return err
	}
	execution.DirectedBy = deref(latest.DirectedBy)
	s, err := taskContinuationSession(q, t, execution)
	if err != nil {
		return deliveryCIAdmissionError(err)
	}
	recovery, err := q.db().TaskRecoveryGet(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	recovery, progress, err := taskRecoveryBudget(q, now, t, recovery)
	if err != nil {
		return err
	}
	// A fresh provider-confirmed head is independent evidence that delivery moved.
	const headMilestone = "pr-ci-head:"
	if recovery.Turns == 0 || slices.ContainsFunc(recovery.Progress, func(p string) bool {
		return strings.HasPrefix(p, headMilestone)
	}) {
		progress = append(progress, headMilestone+alert.Head)
	}
	if recoveryStopReason(now, recovery, progress) != "" {
		return nil
	}
	input := fmt.Sprintf("Fleet observed a CI blocker on PR #%s at %s. Check: %q. Details: %s\nRead the current publishing status and investigate this head using the existing task, worktree and delivery grants.",
		worker.Number, alert.Head, alert.Check, alert.URL)
	run, err := submitTaskContinuation(q, s, prCIRecovery+":"+alert.Head, input)
	if err != nil || run == nil {
		return err
	}
	if err := q.db().TaskRecoveryAdmit(q.ctx(), db.TaskRecoveryAdmitParams{TaskID: t.ID, ExecutionID: &run.ID, Progress: progress}); err != nil {
		return err
	}
	if err := closeTaskRecoveryKind(q, t.ID, "delivery"); err != nil {
		return err
	}
	wakeDispatchAfter(q)
	return audit(q, target.TaskTarget, prCIRecovery, nil, alert, auditExtra{ProjectID: t.ProjectID})
}

func deliveryCIAdmissionError(err error) error {
	var refused *HTTPError
	if errors.As(err, &refused) && refused.Code == 409 {
		return nil // The owning worker or task has a pending prerequisite.
	}
	return err
}

// A granted rerun already tracks this head while it runs and hands the
// result back to the owner. Leave a refused or held handoff eligible here.
func publishingCIHandlesHead(q *Request, worker db.DeliveryCIWorkersRow) (bool, error) {
	round := ciRecoveryRoundKey("github.com", githubPublicRepo, worker.Number, worker.Head)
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
	case "handoff":
		return deref(row.Handoff) == "submitted", nil
	}
	return false, nil
}
