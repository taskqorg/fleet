package main

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type githubCIPRRef struct {
	Ref, SHA string
	Repo     struct {
		ID       int64
		FullName string `json:"full_name"`
	}
}

type githubCIPR struct {
	ID, Number int64
	State      string
	Draft      *bool `json:"draft"`
	Head, Base githubCIPRRef
}

type githubCICheck struct {
	deliveryGitHubCheck
	PullRequests []githubCIPR `json:"pull_requests"`
}

type githubCIProof struct {
	Change, Branch, Base, BaseSHA, Head, Check, JobURL string
	PullID, CheckID, JobID, RunID                      int64
}

type githubCIPublicationState string

const (
	githubCICurrent githubCIPublicationState = "current"
	githubCIChanged githubCIPublicationState = "changed"
)

type githubCIBroadPublication struct {
	baseSHA      string
	requireReady bool
}

type githubCIPublication struct {
	state        githubCIPublicationState
	observedAt   time.Time
	pullID       int64
	baseSHA      string
	priorPullID  int64
	priorBaseSHA string
	draft        *bool
	requireReady bool
}

type githubCIProbeResult struct {
	proof       *githubCIProof
	publication githubCIPublication
}

func githubCIPublicationFor(target deliveryRecoveryTarget, head string, pr githubCIPR, earlier *githubCIPR, at time.Time) githubCIPublication {
	// A complete target repository identity and state are needed before a
	// successful read can disprove the selected publication.
	if pr.ID <= 0 || pr.Number <= 0 || pr.Base.Repo.ID <= 0 ||
		!strings.EqualFold(pr.Base.Repo.FullName, target.ref.Slug) ||
		(pr.State != "open" && pr.State != "closed") {
		return githubCIPublication{}
	}
	w := target.worker
	result := githubCIPublication{state: githubCIChanged, observedAt: at, pullID: pr.ID, baseSHA: pr.Base.SHA, draft: pr.Draft}
	if earlier != nil {
		if pr.ID != earlier.ID || pr.Number != earlier.Number {
			result.priorPullID = earlier.ID
		}
		if contract.ValidPublishingSHA(pr.Base.SHA) && pr.Base.SHA != earlier.Base.SHA {
			result.priorBaseSHA = earlier.Base.SHA
		}
	}
	if pr.State == "closed" || strconv.FormatInt(pr.Number, 10) != w.Number ||
		(earlier != nil && (pr.ID != earlier.ID || pr.Base.Repo.ID != earlier.Base.Repo.ID)) {
		return result
	}
	if !contract.ValidPublishingSHA(pr.Head.SHA) || !contract.ValidPublishingSHA(pr.Base.SHA) ||
		pr.Head.Ref == "" || pr.Base.Ref == "" || pr.Head.Repo.ID <= 0 || pr.Head.Repo.FullName == "" {
		return githubCIPublication{}
	}
	draftChanged := earlier != nil && earlier.Draft != nil && pr.Draft != nil && *pr.Draft != *earlier.Draft
	result.requireReady = draftChanged && *pr.Draft
	if pr.Head.SHA != head || pr.Head.Ref != w.Branch || pr.Base.Ref != w.BaseBranch || draftChanged ||
		(earlier != nil && (pr.Base.SHA != earlier.Base.SHA || pr.Head.Repo.ID != earlier.Head.Repo.ID)) {
		return result
	}
	if pr.Head.Repo.ID != pr.Base.Repo.ID || !strings.EqualFold(pr.Head.Repo.FullName, target.ref.Slug) {
		return githubCIPublication{}
	}
	result.state = githubCICurrent
	return result
}

// probeGitHubRequiredFailure reads the exact PR, its required check and the Actions job.
// It runs outside admission transactions with a fresh project-authorized reader.
func probeGitHubRequiredFailure(ctx context.Context, target deliveryRecoveryTarget, head string, broad githubCIBroadPublication, read gitLabDeliveryRead) (githubCIProbeResult, error) {
	var result githubCIProbeResult
	w := target.worker
	if target.ref.Provider != "github" || target.ref.Host != "github.com" || !contract.ValidPublishingSHA(head) {
		return result, nil
	}
	pullArgs := map[string]string{"number": w.Number}
	observedAt := time.Now().UTC()
	var pr githubCIPR
	if err := readGitLabDelivery(ctx, read, "pull_get", pullArgs, &pr); err != nil {
		return result, err
	}
	result.publication = githubCIPublicationFor(target, head, pr, nil, observedAt)
	if result.publication.state != githubCICurrent {
		return result, nil
	}
	// The managed poll selects failed-CI recovery from a ready change. Compare
	// its base and draft observations to the first exact read before using it.
	if contract.ValidPublishingSHA(broad.baseSHA) && pr.Base.SHA != broad.baseSHA {
		result.publication.state = githubCIChanged
		result.publication.priorBaseSHA = broad.baseSHA
	}
	if broad.requireReady && pr.Draft != nil && *pr.Draft {
		result.publication.state = githubCIChanged
		result.publication.requireReady = true
	}
	if result.publication.state == githubCIChanged {
		return result, nil
	}
	if pr.Draft == nil {
		return githubCIProbeResult{}, nil
	}
	// The existing required-check observer qualifies the check name, integration,
	// conclusion and head. Exclude checks positively associated with a different
	// PR. Keep unlinked/ambiguous checks because they might supersede an older check.
	var candidates []githubCICheck
	scoped := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		body, err := read(ctx, tool, args)
		if err != nil || tool != "delivery_check_runs" {
			return body, err
		}
		var list struct {
			Total  *int              `json:"total_count"`
			Checks []json.RawMessage `json:"check_runs"`
		}
		if err := json.Unmarshal(body, &list); err != nil || list.Total == nil || *list.Total != len(list.Checks) {
			return body, err // the existing observer rejects incomplete data
		}
		kept := make([]json.RawMessage, 0, len(list.Checks))
		for _, raw := range list.Checks {
			var check githubCICheck
			if err := json.Unmarshal(raw, &check); err != nil {
				return nil, err
			}
			if len(check.PullRequests) == 1 {
				link := check.PullRequests[0]
				if link.ID > 0 && link.Number > 0 && link.ID != pr.ID && link.Number != pr.Number &&
					link.Base.Repo.ID == pr.Base.Repo.ID {
					continue
				}
			}
			kept, candidates = append(kept, raw), append(candidates, check)
		}
		list.Total, list.Checks = ptr(len(kept)), kept
		return jsonBytes(list), nil
	}
	observed, err := observeGitHubRecoveryChecks(ctx, target, scoped, deliveryRecoveryObservation{head: head})
	if err != nil {
		return result, err
	}
	// A fallback status or a provider policy branch without a REST check link
	// can report a failure but cannot prove an exact PR/check identity.
	if observed.failedJob.run <= 0 || observed.failedJob.id <= 0 {
		return result, nil
	}
	var selected *githubCICheck
	for i := range candidates {
		check := &candidates[i]
		if check.ID <= 0 || check.Head != head || check.Name != observed.check || check.App.Slug != "github-actions" ||
			check.Status != "completed" || !failedRequiredCI(check.Conclusion) ||
			gitHubDeliveryFailedJob(target.ref, check.DetailsURL) != observed.failedJob {
			continue
		}
		if selected != nil {
			return result, nil
		}
		selected = check
	}
	if selected == nil || len(selected.PullRequests) != 1 {
		return result, nil
	}
	link := selected.PullRequests[0]
	if link.ID != pr.ID || link.Number != pr.Number || link.Head.Ref != pr.Head.Ref ||
		link.Head.SHA != pr.Head.SHA || link.Head.Repo.ID != pr.Head.Repo.ID ||
		link.Base.Ref != pr.Base.Ref || link.Base.SHA != pr.Base.SHA || link.Base.Repo.ID != pr.Base.Repo.ID {
		return result, nil
	}
	var jobs struct {
		Total *int `json:"total_count"`
		Jobs  []struct {
			deliveryCIJob
			CheckRunURL string `json:"check_run_url"`
		}
	}
	runID := strconv.FormatInt(observed.failedJob.run, 10)
	if err := readGitLabDelivery(ctx, read, "run_jobs", map[string]string{"run_id": runID}, &jobs); err != nil {
		return result, err
	}
	if jobs.Total == nil || *jobs.Total != len(jobs.Jobs) {
		return result, nil
	}
	wantCheckURL := "https://api.github.com/repos/" + target.ref.Slug + "/check-runs/" + strconv.FormatInt(selected.ID, 10)
	matches := 0
	for _, job := range jobs.Jobs {
		if job.ID == observed.failedJob.id && job.RunID == observed.failedJob.run && job.HeadSHA == head &&
			job.Status == "completed" && job.Conclusion == selected.Conclusion && strings.EqualFold(job.CheckRunURL, wantCheckURL) {
			matches++
		}
	}
	if matches != 1 {
		return result, nil
	}
	observedAt = time.Now().UTC()
	var current githubCIPR
	if err := readGitLabDelivery(ctx, read, "pull_get", pullArgs, &current); err != nil {
		return githubCIProbeResult{}, err
	}
	result.publication = githubCIPublicationFor(target, head, current, &pr, observedAt)
	if result.publication.state != githubCICurrent {
		return result, nil
	}
	if current.Draft == nil {
		return githubCIProbeResult{}, nil
	}
	result.proof = &githubCIProof{Change: target.key(), Branch: pr.Head.Ref, Base: pr.Base.Ref, BaseSHA: pr.Base.SHA, Head: head,
		Check: selected.Name, JobURL: selected.DetailsURL, PullID: pr.ID, CheckID: selected.ID, JobID: observed.failedJob.id, RunID: observed.failedJob.run}
	return result, nil
}

// githubCIFailureRead carries the authority and binding used for one observation.
// The result may have no proof so a declined read can still reach the legacy fallback.
type githubCIFailureRead struct {
	binding recoveryHeadBinding
	started time.Time
	tools   []string
	githubCIProbeResult
}

func (p *githubCIProof) fingerprint() string {
	// GitHub may reuse a run ID for reruns. The verified check identifies the new job.
	return sha256hex(jsonBytes([]any{"github-required-failure", strings.ToLower(p.Change), p.PullID, p.Head, p.CheckID, p.RunID}))
}

func githubCIFailureBinding(target deliveryRecoveryTarget, head string) recoveryHeadBinding {
	w := target.worker
	return recoveryHeadBinding{Project: deref(w.ProjectID), Task: deref(w.TaskID), Provider: target.ref.Provider,
		Host: target.ref.Host, Repo: strings.ToLower(target.ref.Slug), Number: workerNumber(w.Number),
		Branch: w.Branch, Base: w.BaseBranch, Head: head}
}

func githubCIFailureReadBinding(q *Request, b recoveryHeadBinding) (recoveryHeadBinding, bool, error) {
	owner, _, ok := strings.Cut(b.Repo, "/")
	if !ok || b.Project == "" || b.Task == "" || b.Number <= 0 || b.Base == "" ||
		b.Provider != "github" || b.Host != "github.com" || !contract.ValidPublishingSHA(b.Head) ||
		!deliveryPolicyForProject(q, b.Project).repos[b.Host+"/"+b.Repo] {
		return b, false, nil
	}
	connection, _, keyed, err := githubConnectionOf(q, owner)
	if err != nil || !keyed {
		return b, false, err
	}
	b.Connection = connection
	granted, err := recoveryObservationToolsGranted(q, b, []string{"pull_get", "run_jobs"})
	return b, granted, err
}

func confirmGitHubCIFailure(ctx context.Context, app *App, b recoveryHeadBinding, broad githubCIBroadPublication) githubCIFailureRead {
	out := githubCIFailureRead{binding: b, started: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owner, repo, _ := strings.Cut(b.Repo, "/")
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo},
		worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(b.Number, 10), Branch: b.Branch,
			BaseBranch: b.Base, TaskID: &b.Task, ProjectID: &b.Project}}
	read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		out.tools = append(out.tools, tool)
		args["owner"], args["repo"] = owner, repo
		// Use the connection chosen in the request transaction without the
		// coordinator's normal read cache. Gateway still checks its project grants.
		return readForgeGateway(ctx, app, "github", b.Connection, b.Project, tool, args)
	}
	// An unavailable or incomplete provider read is not a verified CI identity.
	out.githubCIProbeResult, _ = probeGitHubRequiredFailure(ctx, target, b.Head, broad, read)
	return out
}

func githubCIFailureIdentity(q *Request, result githubCIFailureRead, expected recoveryHeadBinding) (string, error) {
	if result.proof == nil || result.started.IsZero() || time.Since(result.started) < 0 || time.Since(result.started) > time.Minute {
		return "", nil
	}
	binding, granted, err := githubCIFailureReadBinding(q, expected)
	if err != nil || !granted || binding != result.binding {
		return "", err
	}
	granted, err = recoveryObservationToolsGranted(q, binding, result.tools)
	if err != nil || !granted {
		return "", err
	}
	return result.proof.fingerprint(), nil
}

type githubCIRecordedPublication struct {
	Binding      string `json:"binding"`
	Changed      bool   `json:"changed"`
	ObservedMS   int64  `json:"observedMs"`
	PriorPullID  int64  `json:"priorPullId,omitempty"`
	PriorBaseSHA string `json:"priorBaseSha,omitempty"`
	RequireReady bool   `json:"requireReady,omitempty"`
}

// githubCIPublicationBlocked retains a disproof for this candidate across pollers
// and across later unavailable reads. Only a newer authorized read of the same
// publication can clear it. A different head or target has its own binding.
func githubCIPublicationBlocked(q *Request, expected recoveryHeadBinding, read githubCIFailureRead) (bool, error) {
	binding := expected
	binding.Connection = ""
	key := sha256hex(jsonBytes(binding))
	raw, err := q.db().GitHubCIPublicationLast(q.ctx(), db.GitHubCIPublicationLastParams{
		TaskTarget: "task:" + binding.Task, ProjectID: binding.Project, Binding: key,
	})
	var previous githubCIRecordedPublication
	if err == nil {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return false, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	fromRead := read.binding
	connection := fromRead.Connection
	fromRead.Connection = ""
	obs := read.publication
	if fromRead != binding || obs.state == "" || obs.observedAt.IsZero() {
		return previous.Changed, nil
	}
	at := obs.observedAt.UnixMilli()
	changed := obs.state == githubCIChanged
	if at < previous.ObservedMS || at == previous.ObservedMS && !changed {
		return previous.Changed, nil
	}
	if !changed {
		// A grant may disappear while the probe runs. Do not let a now-unauthorized
		// result clear a retained contradiction. A denial cannot spend the stale head.
		if !previous.Changed {
			return false, nil
		}
		current, granted, err := githubCIFailureReadBinding(q, binding)
		if err != nil || !granted || current.Connection != connection || time.Since(obs.observedAt) > time.Minute {
			return true, err
		}
		if previous.RequireReady {
			if obs.draft == nil || *obs.draft {
				return true, nil
			}
			granted, err := recoveryObservationToolsGranted(q, current, []string{"pull_get"})
			if err != nil || !granted {
				return true, err
			}
		}
		if previous.PriorPullID != 0 && obs.pullID != previous.PriorPullID {
			return true, nil
		}
		// The same head may still be open at a new base commit. Its old check
		// cannot clear the fence unless the prior base is restored or a required
		// failure is proved against the new base.
		if previous.PriorBaseSHA != "" && obs.baseSHA != previous.PriorBaseSHA {
			if proof, err := githubCIFailureIdentity(q, read, current); err != nil || proof == "" {
				return true, err
			}
		}
	}
	record := githubCIRecordedPublication{Binding: key, Changed: changed, ObservedMS: at}
	if changed {
		record.RequireReady = obs.requireReady || previous.Changed && previous.RequireReady
		record.PriorPullID = obs.priorPullID
		if previous.Changed && previous.PriorPullID != 0 {
			record.PriorPullID = previous.PriorPullID
		}
		record.PriorBaseSHA = obs.priorBaseSHA
		if previous.Changed && previous.PriorBaseSHA != "" {
			record.PriorBaseSHA = previous.PriorBaseSHA
		}
	}
	// Observations in the same millisecond can establish different requirements.
	if record == previous {
		return changed, nil
	}
	return changed, audit(q, "task:"+binding.Task, "github-ci-publication", nil, record, auditExtra{ProjectID: &binding.Project})
}

// githubFailedChangeBinding requires the task's current publication receipt to
// still identify the exact PR, source branch, target and head selected by recovery.
func githubFailedChangeBinding(t db.Task, c failedChange, receipt contract.PublishingHostRecord) (recoveryHeadBinding, bool) {
	if c.stage != contract.DeliveryStagePrFailed || receipt.Provider != "github" ||
		receipt.Host != "github.com" || !strings.EqualFold(c.repo, receipt.Repo) || receipt.Number != c.number ||
		receipt.Branch != c.branch || receipt.HeadSha != c.head || receipt.Url != c.url ||
		(!strings.EqualFold(receipt.State, "open") && !strings.EqualFold(receipt.State, "opened")) {
		return recoveryHeadBinding{}, false
	}
	return recoveryHeadBinding{Project: deref(t.ProjectID), Task: t.ID,
		Provider: "github", Host: receipt.Host, Repo: strings.ToLower(receipt.Repo), Number: receipt.Number,
		Branch: receipt.Branch, Base: deref(receipt.BaseBranch), Head: receipt.HeadSha}, true
}

func latestGitHubFailureBinding(q *Request, t db.Task, executionID string, target deliveryRecoveryTarget, head string) (recoveryHeadBinding, bool, error) {
	row, err := q.db().DeliveryCompletionReceipt(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return recoveryHeadBinding{}, false, nil
	}
	if err != nil {
		return recoveryHeadBinding{}, false, err
	}
	var receipt contract.PublishingHostRecord
	if err := json.Unmarshal(row.Value, &receipt); err != nil {
		return recoveryHeadBinding{}, false, err
	}
	b := githubCIFailureBinding(target, head)
	if receipt.Number != b.Number || receipt.Branch != b.Branch || deref(receipt.BaseBranch) != b.Base ||
		receipt.Provider != "github" || receipt.Host != b.Host || !strings.EqualFold(receipt.Repo, b.Repo) ||
		receipt.HeadSha != head || (!strings.EqualFold(receipt.State, "open") && !strings.EqualFold(receipt.State, "opened")) ||
		deref(t.ProjectID) != b.Project || t.ID != b.Task {
		return b, false, nil
	}
	return b, true, nil
}
