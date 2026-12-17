package main

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A completed publisher or list read supplies an interval, not a point in
// time. Confirm a competing head with a new uncached read that begins after
// both observations were visible to this transaction.
type recoveryHeadBinding struct {
	Project, Task, Provider, Host, Repo, Branch, Base, Head, ProofHash, Connection string
	Number                                                                         int64
	Stage                                                                          contract.DeliveryStage
	ObservedAt                                                                     time.Time
}
type recoveryHeadResult struct {
	Binding   recoveryHeadBinding
	Started   time.Time
	Matches   bool
	UsedTools []string
}

func recoveryPendingCandidate(q *Request, t db.Task, proof db.TaskDeliveryResult, old deliveryMergedPR, now time.Time) (recoveryHeadBinding, bool, error) {
	var none recoveryHeadBinding
	_ = now
	project := deref(t.ProjectID)
	if project == "" || deref(proof.ProjectID) != project || !deliveryRepositoryAllowed(deliveryPolicyForProject(q, project), old) {
		return none, false, nil
	}
	ref, err := url.Parse(old.URL)
	if err != nil || ref.Hostname() == "" {
		return none, false, nil
	}
	provider := "github"
	if strings.Contains(ref.Path, "/-/merge_requests/") {
		provider = "gitlab"
	}
	if provider == "github" && ref.Hostname() != "github.com" {
		return none, false, nil
	}
	pubMu.Lock()
	rows := make([]cachedPublishingRecord, 0, len(pubRecords))
	for _, r := range pubRecords {
		rows = append(rows, r)
	}
	pubMu.Unlock()
	var picked *cachedPublishingRecord
	for i := range rows {
		r := rows[i]
		rec := r.PublishingRecord
		if rec.ProjectId != project || string(rec.Provider) != provider || !strings.EqualFold(rec.Host, ref.Hostname()) || !strings.EqualFold(rec.Repo, old.Repo) || rec.Number != old.Number || deref(rec.Branch) != old.Branch || !validCommitSHA(deref(rec.HeadSha)) || deref(rec.HeadSha) == old.HeadSHA || !deliveryHeadInFlight(contract.DeliveryStage(rec.Stage)) || !strings.EqualFold(deref(rec.State), "open") {
			continue
		}
		if picked != nil && (deref(picked.HeadSha) != deref(rec.HeadSha) || picked.observedAt.Equal(r.observedAt)) {
			return none, true, nil
		}
		if picked == nil || r.observedAt.After(picked.observedAt) {
			copy := r
			picked = &copy
		}
	}
	if picked == nil {
		current, err := taskRecoveryDeliveryChange(q, t, proof, old)
		if err != nil {
			return none, false, err
		}
		if current.retainedSuccessor != nil {
			current = *current.retainedSuccessor
		}
		expected := deliveryBlocker{Provider: provider, Host: ref.Hostname(), Repo: old.Repo}.repositoryKey()
		if current.repoKey != expected || current.number != old.Number || current.branch != old.Branch || !validCommitSHA(current.head) || current.head == old.HeadSHA || !deliveryHeadInFlight(current.stage) {
			return none, false, nil
		}
		rec := cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProvider(provider), Host: ref.Hostname(), Repo: old.Repo, Number: old.Number, Branch: ptr(old.Branch), BaseBranch: ptr(current.base), HeadSha: ptr(current.head), Stage: string(current.stage), State: ptr("open")}, observedAt: current.observedAt}
		picked = &rec
	}
	owner, _, ok := strings.Cut(old.Repo, "/")
	if !ok {
		return none, true, nil
	}
	var name string
	var conn *apiConnection
	var keyed bool
	if provider == "github" {
		name, conn, keyed, err = githubConnectionOf(q, owner)
	} else {
		repos := projectRepoSpecs(q, project)
		index := slices.IndexFunc(repos, func(r projectRepo) bool {
			configured, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
			return ok && configured.Provider == provider && strings.EqualFold(configured.Host, ref.Hostname()) && strings.EqualFold(configured.Slug, old.Repo)
		})
		if index < 0 {
			return none, false, nil
		}
		configured := repos[index].Connection
		name, conn, keyed, err = gitlabConnectionOf(q, ref.Hostname(), owner, configured)
		if err == nil && configured != "" && name != configured {
			return none, true, nil
		}
	}
	if err != nil {
		return none, false, err
	}
	tool := "pull_get"
	if provider == "gitlab" {
		tool = "delivery_mr"
	}
	system := "coordinator"
	if !keyed || conn == nil || !runConnectionAllowed(q, *conn, mintRun{ProjectID: &project, Step: true, SystemActor: &system}) {
		return none, true, nil
	}
	// Internal coordinator methods are granted through their declared public
	// prerequisite. Use the same check again after the provider read.
	granted, err := recoveryObservationToolsGranted(q, recoveryHeadBinding{Project: project, Provider: provider, Connection: name}, []string{tool})
	if err != nil {
		return none, false, err
	}
	if !granted {
		return none, true, nil
	}
	r := picked.PublishingRecord
	base := deref(r.BaseBranch)
	if base == "" {
		return none, true, nil
	}
	if src := deref(r.SourceExecutionId); src != "" {
		found, err := sourceTasks(q, []string{src})
		if err != nil {
			return none, false, err
		}
		if found[src][1] != t.ID {
			return none, false, nil
		}
	} else {
		found, err := branchTasks(q, []string{old.Branch})
		if err != nil {
			return none, false, err
		}
		if found[branchSession(old.Branch)] != t.ID {
			return none, false, nil
		}
	}
	retired, err := recoveryRetirementClosedAt(q, db.ForgeRetirementClosedAtParams{ProjectID: project, ForgeHost: ref.Hostname(), Repo: old.Repo, RequestNumber: old.Number, SourceRef: old.Branch, HeadSha: deref(r.HeadSha)})
	if err != nil {
		return none, false, err
	}
	if !retired.IsZero() {
		return none, false, nil
	}
	return recoveryHeadBinding{Project: project, Task: t.ID, Provider: provider, Host: ref.Hostname(), Repo: old.Repo, Number: old.Number, Branch: old.Branch, Base: base, Head: deref(r.HeadSha), Stage: contract.DeliveryStage(r.Stage), ObservedAt: picked.observedAt, Connection: name, ProofHash: sha256Text(string(proof.Proof) + "\x00" + proof.VerificationKey)}, true, nil
}

func confirmRecoveryHead(ctx context.Context, app *App, b recoveryHeadBinding) recoveryHeadResult {
	out := recoveryHeadResult{Binding: b, Started: time.Now().UTC()}
	if b.Base == "" {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	owner, repo, ok := strings.Cut(b.Repo, "/")
	if !ok {
		return out
	}
	number := strconv.FormatInt(b.Number, 10)
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo}, worker: db.DeliveryCIWorkersRow{Number: number, Branch: b.Branch, Head: b.Head, BaseBranch: b.Base, ProjectID: &b.Project, TaskID: &b.Task}}
	var observation deliveryRecoveryObservation
	var err error
	switch b.Provider {
	case "github":
		read := func(c context.Context, tool string, args map[string]string) ([]byte, error) {
			out.UsedTools = append(out.UsedTools, tool)
			args["owner"], args["repo"] = owner, repo
			return readGitHubKeyed(c, app, b.Project, tool, args, 0)
		}
		observation, err = observeGitHubRecovery(ctx, target, read)
		if err != nil || observation.head != b.Head || observation.closed || observation.merged || observation.draft || observation.rebase || observation.check != "" || len(observation.cancelledChecks) > 0 || (!observation.running && !observation.queued) {
			return out
		}
		raw, e := read(ctx, "pull_get", map[string]string{"number": number})
		var pr ghPull
		out.Matches = e == nil && json.Unmarshal(raw, &pr) == nil && pr.Number == b.Number && pr.State == "open" && pr.Head.SHA == b.Head && pr.Head.Ref == b.Branch && pr.Base.Ref == b.Base && strings.EqualFold(pr.Head.Repo.FullName, b.Repo) && strings.EqualFold(pr.Base.Repo.FullName, b.Repo)
	case "gitlab":
		read := func(c context.Context, tool string, args map[string]string) ([]byte, error) {
			out.UsedTools = append(out.UsedTools, tool)
			args["project_id"] = url.PathEscape(b.Repo)
			return readForgeGateway(c, app, b.Provider, b.Connection, b.Project, tool, args)
		}
		observation, err = observeGitLabRecovery(ctx, target, read)
		if err != nil || observation.head != b.Head || observation.closed || observation.merged || observation.draft || observation.rebase || observation.check != "" || (!observation.running && !observation.queued) {
			return out
		}
		raw, e := read(ctx, "delivery_mr", map[string]string{"mr_iid": number})
		var mr glMR
		out.Matches = e == nil && json.Unmarshal(raw, &mr) == nil && gitLabRecoveryHeadMatches(b, mr)
	}
	return out
}

func gitLabRecoveryHeadMatches(b recoveryHeadBinding, mr glMR) bool {
	ref, err := url.Parse(mr.WebURL)
	if err != nil || ref.Scheme != "https" || ref.User != nil || !strings.EqualFold(ref.Host, b.Host) ||
		ref.Path != "/"+b.Repo+"/-/merge_requests/"+strconv.FormatInt(b.Number, 10) ||
		mr.IID != b.Number || mr.State != "opened" || mr.Draft || mr.WorkInProgress || mr.HasConflicts ||
		mr.SourceProjectID <= 0 || mr.SourceProjectID != mr.TargetProjectID ||
		mr.SHA != b.Head || mr.SourceBranch != b.Branch || mr.TargetBranch != b.Base {
		return false
	}
	pipeline := mr.HeadPipeline
	if pipeline == nil || pipeline.ID <= 0 || pipeline.SHA != b.Head {
		return false
	}
	return gitLabRecoveryPipelineInFlight(pipeline.Status) ||
		pipeline.Status == "success" && mr.MergeWhenPipelineSucceeds && mr.DetailedMergeStatus == "mergeable"
}

func recoveryObservationToolsGranted(q *Request, b recoveryHeadBinding, tools []string) (bool, error) {
	c, err := apiConnectionMaybe(q, "connection:"+b.Connection)
	if err != nil {
		return false, err
	}
	if c == nil || c.Provider != b.Provider || c.Intake != "all" {
		return false, nil
	}
	active, err := q.db().ConnHasActiveKey(q.ctx(), b.Connection)
	if err != nil || !active {
		return false, err
	}
	system := "coordinator"
	if !runConnectionAllowed(q, *c, mintRun{ProjectID: &b.Project, Step: true, SystemActor: &system}) {
		return false, nil
	}
	for _, tool := range tools {
		spec, ok := gatewayProviders[b.Provider].Tools[tool]
		if !ok {
			return false, nil
		}
		required := tool
		if spec.CoordinatorRequires != nil {
			if spec.ServiceActor == nil || *spec.ServiceActor != "coordinator" {
				return false, nil
			}
			required = *spec.CoordinatorRequires
		}
		if !slices.Contains(c.Tools, required) {
			return false, nil
		}
	}
	return len(tools) > 0, nil
}

func deliveryHeadInFlight(stage contract.DeliveryStage) bool {
	return stage == contract.DeliveryStagePrCi || stage == contract.DeliveryStageMqWait || stage == contract.DeliveryStageMqCi
}
