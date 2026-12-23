package main

import (
	"context"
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
	Project, Task, Provider, Host, Repo, Branch, Base, Head, Failed, ProofHash, Connection string
	Number                                                                                 int64
	Stage                                                                                  contract.DeliveryStage
	ObservedAt                                                                             time.Time
}
type recoveryHeadResult struct {
	Binding   recoveryHeadBinding
	Started   time.Time
	Outcome   recoveryHeadOutcome
	Refused   bool // the read failed for a reason that is not passing, for example access
	UsedTools []string
}

// recoveryHeadOutcome is what the forge says about an older failed head of the same change.
type recoveryHeadOutcome string

const (
	recoveryHeadUnread     recoveryHeadOutcome = ""            // no usable answer
	recoveryHeadDeferred   recoveryHeadOutcome = "deferred"    // the forge read can succeed on the next pass
	recoveryHeadSuperseded recoveryHeadOutcome = "superseded"  // the change merged, or its head moved on without a failure
	recoveryHeadBlocked    recoveryHeadOutcome = "blocked"     // the newer head has its own failure, needs a rebase or is closed
	recoveryHeadStillOld   recoveryHeadOutcome = "still-older" // the failed head is the live head
)

// changeObservation is one observation of a published change.
type changeObservation struct {
	head  string
	stage contract.DeliveryStage
	open  bool
	at    time.Time
}

func deliveryLanded(stage contract.DeliveryStage) bool {
	switch stage {
	case contract.DeliveryStageMerged, contract.DeliveryStageReleasing, contract.DeliveryStageInstalling, contract.DeliveryStageInstalled:
		return true
	}
	return false
}

// supersedesFailedHead is the one rule of the managed and the lifecycle recovery for a failure of an older head. A
// change merges once, so a merge ends every failure recorded before it. Another open head seen after the failure
// replaces it; its own failure is judged by its own observation.
func (o changeObservation) supersedesFailedHead(failed string, seen time.Time) bool {
	return deliveryLanded(o.stage) || o.open && validCommitSHA(o.head) && o.head != failed && o.at.After(seen)
}

// publishedHeadSupersedes: whether a publishing record of the change, newer than the forge read, supersedes its head.
func publishedHeadSupersedes(target deliveryRecoveryTarget, head string, readAt time.Time) bool {
	pubMu.Lock()
	defer pubMu.Unlock()
	rec, ok := pubRecords[publishingRecordKey(deref(target.worker.ProjectID), contract.PublishingRecord{
		Provider: contract.PublishingProvider(target.ref.Provider), Host: target.ref.Host, Repo: target.ref.Slug,
		Number: workerNumber(target.worker.Number),
	})]
	return ok && deref(rec.Branch) == target.worker.Branch && changeObservation{
		head: deref(rec.HeadSha), stage: contract.DeliveryStage(rec.Stage),
		open: strings.EqualFold(deref(rec.State), "open"), at: rec.observedAt,
	}.supersedesFailedHead(head, readAt)
}

// recoveryPendingCandidate finds a newer observation of the failed change. A merge is final; every other candidate
// needs confirmRecoveryHead. An open head without CI activity counts only when idle is set.
func recoveryPendingCandidate(q *Request, t db.Task, proof db.TaskDeliveryResult, old deliveryMergedPR, idle bool) (recoveryHeadBinding, bool, error) {
	var none recoveryHeadBinding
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
	current, err := taskRecoveryDeliveryChange(q, t, proof, old)
	if err != nil {
		return none, false, err
	}
	if current.retainedSuccessor != nil {
		current = *current.retainedSuccessor
	}
	sameChange := current.repoKey == (deliveryBlocker{Provider: provider, Host: ref.Hostname(), Repo: old.Repo}).repositoryKey() &&
		current.number == old.Number && current.branch == old.Branch
	if sameChange && deliveryLanded(current.stage) {
		return recoveryHeadBinding{Project: project, Task: t.ID, Provider: provider, Host: ref.Hostname(), Repo: old.Repo,
			Number: old.Number, Branch: old.Branch, Head: current.head, Stage: current.stage, ObservedAt: current.observedAt}, true, nil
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
		if !sameChange || !validCommitSHA(current.head) || current.head == old.HeadSHA ||
			!deliveryHeadInFlight(current.stage) && (!idle || current.stage != contract.DeliveryStagePrOpen) {
			return none, false, nil
		}
		rec := cachedPublishingRecord{PublishingRecord: contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProvider(provider), Host: ref.Hostname(), Repo: old.Repo, Number: old.Number, Branch: ptr(old.Branch), BaseBranch: ptr(current.base), HeadSha: ptr(current.head), Stage: string(current.stage), State: ptr("open")}, observedAt: current.observedAt}
		picked = &rec
	}
	// Without a way to ask the forge, only observed CI activity casts doubt on the failure.
	unverified := deliveryHeadInFlight(contract.DeliveryStage(picked.Stage))
	owner, _, ok := strings.Cut(old.Repo, "/")
	if !ok {
		return none, unverified, nil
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
			return none, unverified, nil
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
		return none, unverified, nil
	}
	// Internal coordinator methods are granted through their declared public
	// prerequisite. Use the same check again after the provider read.
	granted, err := recoveryObservationToolsGranted(q, recoveryHeadBinding{Project: project, Provider: provider, Connection: name}, []string{tool})
	if err != nil {
		return none, false, err
	}
	if !granted {
		return none, unverified, nil
	}
	r := picked.PublishingRecord
	base := deref(r.BaseBranch)
	if base == "" {
		return none, unverified, nil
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
	return recoveryHeadBinding{Project: project, Task: t.ID, Provider: provider, Host: ref.Hostname(), Repo: old.Repo, Number: old.Number, Branch: old.Branch, Base: base, Head: deref(r.HeadSha), Failed: old.HeadSHA, Stage: contract.DeliveryStage(r.Stage), ObservedAt: picked.observedAt, Connection: name, ProofHash: sha256Text(string(proof.Proof) + "\x00" + proof.VerificationKey)}, true, nil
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
	read := func(c context.Context, tool string, args map[string]string) ([]byte, error) {
		out.UsedTools = append(out.UsedTools, tool)
		if b.Provider == "github" {
			args["owner"], args["repo"] = owner, repo
			return readGitHubKeyed(c, app, b.Project, tool, args, 0)
		}
		args["project_id"] = url.PathEscape(b.Repo)
		return readForgeGateway(c, app, b.Provider, b.Connection, b.Project, tool, args)
	}
	observation, err := observeDeliveryRecovery(ctx, target, nil, read)
	switch {
	case isDeferredDeliveryReadError(err) || isTransientForgeReadError(err):
		out.Outcome = recoveryHeadDeferred
	case err == nil:
		out.Outcome = observation.recoveryOutcome(b.Failed, out.Started)
	default:
		out.Refused = true
	}
	return out
}

// recoveryOutcome classifies a live forge observation, begun at started, against an older failed head. Uncached reads
// leave readAt empty, so the start of the read is its time.
func (o deliveryRecoveryObservation) recoveryOutcome(failed string, started time.Time) recoveryHeadOutcome {
	stage := contract.DeliveryStagePrOpen
	if o.merged {
		stage = contract.DeliveryStageMerged
	}
	switch live := (changeObservation{head: o.head, stage: stage, open: !o.closed, at: started}); {
	case o.head == "":
		return recoveryHeadUnread
	case o.closed && !o.merged:
		return recoveryHeadBlocked
	case !live.supersedesFailedHead(failed, time.Time{}):
		return recoveryHeadStillOld
	case o.merged:
		return recoveryHeadSuperseded
	case o.check != "" || len(o.cancelledChecks) > 0 || o.base.Class == baseStateConflict || o.rebase && !o.draft:
		return recoveryHeadBlocked
	}
	return recoveryHeadSuperseded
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
