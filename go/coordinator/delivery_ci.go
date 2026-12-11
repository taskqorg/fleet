package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"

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
		if !matchesCompletedRequiredCIJob(pr.Head.SHA, run, job) || !failedRequiredCI(job.Conclusion) {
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

func matchesCompletedRequiredCIJob(head string, run ghRun, job deliveryCIJob) bool {
	return (job.Name == "go" || job.Name == "app") && job.ID > 0 && job.HeadSHA == head &&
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
