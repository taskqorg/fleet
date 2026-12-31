package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

type recoveryDeliveryScope struct {
	project, taskID              string
	repositories                 map[string]bool
	retainedRepo                 string
	retainedPath, retainedURL    string
	retainedNumber               int64
	retainedBranch, retainedHead string
	retainedStage                contract.DeliveryStage
	retainedOpenSince            time.Time
	retainedClosedAt             time.Time
	retainedForgeClosedAt        time.Time
	onlyRetainedChange           bool
}

func (s *recoveryDeliveryScope) matchesRetained(repo string, number int64, branch, head string) bool {
	return repo == s.retainedRepo && number == s.retainedNumber &&
		branch == s.retainedBranch && head == s.retainedHead
}

func (s *recoveryDeliveryScope) includesRepository(key string, repo *deliveryRepo) bool {
	name, gitlab := strings.CutPrefix(key, "gitlab:")
	if !gitlab {
		name = "github.com/" + name
	}
	return repo != nil && slices.Contains(repo.projects, s.project) && s.repositories[name]
}

// A failed read cannot establish continued progress or contradict an observed open request.
func stageAfterDeliveryPollFailure(stage contract.DeliveryStage, recovery *recoveryDeliveryScope) contract.DeliveryStage {
	if recovery != nil && openRecoveryDeliveryStage(stage) {
		return contract.DeliveryStagePrOpen
	}
	return ""
}

func failedRecoveryDeliveryStage(stage contract.DeliveryStage) bool {
	return stage == contract.DeliveryStagePrFailed || stage == contract.DeliveryStageMqFailed
}

// replaces: whether c is the task's newer open change on the branch of the retained failed or closed one, so that the
// next delivery pass normally retains c. The pass may never do so (the task names the old change, or both are open to
// different targets), so the answer holds only for the delivery proof stall limit after the last run, which polling
// does not extend.
func (c selectedDeliveryChange) replaces(old deliveryMergedPR, runEnded *time.Time, now time.Time) bool {
	return runEnded != nil && now.Before(runEnded.Add(deliveryProofStallLimit)) &&
		(old.Stage == "closed" || failedRecoveryDeliveryStage(contract.DeliveryStage(old.Stage))) &&
		taskDeliveryPending(c.stage) && c.number > old.Number && c.branch == old.Branch && strings.EqualFold(c.repo, old.Repo)
}

func openRecoveryDeliveryStage(stage contract.DeliveryStage) bool {
	switch stage {
	case contract.DeliveryStagePrOpen, contract.DeliveryStagePrCi, contract.DeliveryStageMqWait, contract.DeliveryStageMqCi,
		contract.DeliveryStagePrFailed, contract.DeliveryStageMqFailed:
		return true
	}
	return false
}

// A pull request links to a Fleet task through its branch. A session with a branch works on <prefix>/<session id>
// (executor sessionBranch), and its pull request keeps that head branch whether the worker opened it with gh or through
// project-forge, so the link needs no step from the worker and no stored row: it is read from the session each time.
// Branches of other tools (claude/<name>) name no session and link to nothing.

var sessionBranchID = regexp.MustCompile(`/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:-[0-9a-f]{64})?$`)

// branchSession: the session id a session branch names, or "".
func branchSession(branch string) string {
	if m := sessionBranchID.FindStringSubmatch(branch); m != nil {
		return m[1]
	}
	return ""
}

// branchTasks: the task of each named session that has one, by session id.
func branchTasks(q *Request, branches []string) (map[string]string, error) {
	ids := []string{}
	for _, b := range branches {
		if id := branchSession(b); id != "" {
			ids = append(ids, id)
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	// Map iteration can supply the same IDs in a different order for each
	// recovery preview. Give the request memo a stable key for the set.
	slices.Sort(ids)
	rs, err := q.db().DeliverySessionTasks(q.ctx(), slices.Compact(ids))
	for _, r := range rs {
		out[r.ID] = r.TaskID
	}
	return out, err
}

// sourceTasks: the session and task of each named source execution (a project-forge publishing record's
// sourceExecutionId) that has a task, its own or its session's, by execution id. A worker that renamed its branch before
// publishing through project-forge still links that way.
func sourceTasks(q *Request, executions []string) (map[string][2]string, error) {
	out := map[string][2]string{}
	if len(executions) == 0 {
		return out, nil
	}
	ids := slices.Clone(executions)
	slices.Sort(ids)
	rs, err := q.db().DeliverySourceTasks(q.ctx(), slices.Compact(ids))
	for _, r := range rs {
		out[r.ID] = [2]string{r.SessionID, r.TaskID}
	}
	return out, err
}

// linkDeliveryItems names the session and task of each item from a session branch.
func linkDeliveryItems(q *Request, items []contract.DeliveryItem) error {
	if q.tx == nil { // a caller without a transaction (a test of the reply alone) reads no links
		return nil
	}
	branches := make([]string, 0, len(items))
	for _, it := range items {
		branches = append(branches, deref(it.Branch))
	}
	tasks, err := branchTasks(q, branches)
	if err != nil {
		return err
	}
	for i, it := range items {
		if s := branchSession(deref(it.Branch)); s != "" {
			if t, ok := tasks[s]; ok {
				items[i].SessionId, items[i].TaskId = ptr(s), ptr(t)
			}
		}
	}
	return nil
}

// linkParkedDeliveryTasks enriches the Live projection after repository visibility and focus are applied.
func linkParkedDeliveryTasks(q *Request, items []contract.DeliveryItem, repositories map[string]*deliveryRepo, may func(string) bool) error {
	if q.tx == nil {
		return nil
	}
	type revision struct {
		Ordinal  int      `json:"ordinal"`
		Projects []string `json:"projects"`
		Provider string   `json:"provider"`
		Host     string   `json:"host"`
		Repo     string   `json:"repo"`
		Number   int64    `json:"number"`
		Branch   string   `json:"branch"`
		Head     string   `json:"head"`
	}
	var revisions []revision
	for index, item := range items {
		if !openRecoveryDeliveryStage(item.Stage) || !validCommitSHA(deref(item.HeadSha)) || deref(item.Branch) == "" {
			continue
		}
		provider, host := deref(item.Provider), deref(item.Host)
		key := (deliveryBlocker{Provider: provider, Host: host, Repo: item.Repo}).repositoryKey()
		repo := repositories[key]
		if repo == nil || repo.problem != "" {
			continue
		}
		projects := slices.DeleteFunc(slices.Clone(repo.projects), func(project string) bool { return !may(project) })
		revisions = append(revisions, revision{index, projects, provider, host, item.Repo, item.Number, deref(item.Branch), deref(item.HeadSha)})
	}
	if len(revisions) == 0 {
		return nil
	}
	rows, err := q.db().DeliveryParkedTasks(q.ctx(), jsonBytes(revisions))
	if err != nil {
		return err
	}
	for _, row := range rows {
		items[row.ObservedOrdinal].ParkedTaskState = ptr(contract.TaskState(row.State))
	}
	return nil
}

// taskDeliveryStages: for each of the given tasks with a pull request delivery still holds, the stage of its first one
// (the lowest number; a repository's own numbers, so the first repository by name on a tie across repositories). The
// stage follows publishing_status: a host receipt preserves installed evidence for the exact merged head. A record's
// source execution links it when its branch names no session.
func taskDeliveryStages(q *Request, taskIDs []string) (map[string]contract.DeliveryStage, error) {
	return selectTaskDeliveryStages(q, taskIDs, false, nil)
}

// Liveness and recovery prefer active delivery, then idle open requests, then other stages.
func taskDeliveryActivity(q *Request, taskIDs []string) (map[string]contract.DeliveryStage, error) {
	return selectTaskDeliveryStages(q, taskIDs, true, nil)
}

func selectTaskDeliveryStages(q *Request, taskIDs []string, useCurrentObservations bool, recovery *recoveryDeliveryScope) (map[string]contract.DeliveryStage, error) {
	changes, err := selectTaskDeliveryChanges(q, taskIDs, useCurrentObservations, recovery)
	if err != nil {
		return nil, err
	}
	out := make(map[string]contract.DeliveryStage, len(changes))
	for id, c := range changes {
		out[id] = c.stage
	}
	return out, nil
}

// selectedDeliveryChange is the change the delivery stage selector picked for a task: its stage and the exact change
// (repository, request number, branch, head, link and delivery cache key) that holds that stage. Every reader of "which
// change failed" (the recovery stage, the failed-delivery cause, the retry prompt and the failed-head wake) takes the
// change from here, so closure evidence (a closed record, this project's forge snapshot, a retirement receipt) is read
// in this one place.
type selectedDeliveryChange struct {
	stage                                  contract.DeliveryStage
	repo, branch, base, head, url, repoKey string
	number                                 int64
	observedAt                             time.Time
	sourceObserved                         bool
	draft                                  bool // the forge or the publishing record reports the change as a draft
	// retainedSuccessor: in recovery, the newest observation of the retained change (same forge repository, number and
	// branch) that is open at another head or merged, whichever change the selection keeps.
	retainedSuccessor *selectedDeliveryChange
}

// currentDraftObservation returns the live idle draft observation for this change,
// preferring a newer observed head of the same repository, request and branch over
// an older unlanded retained proof (such as an earlier pr_open or pr_ci head).
func (c selectedDeliveryChange) currentDraftObservation() selectedDeliveryChange {
	if c.retainedSuccessor != nil &&
		c.retainedSuccessor.stage == contract.DeliveryStagePrOpen &&
		c.retainedSuccessor.draft &&
		c.retainedSuccessor.repoKey == c.repoKey &&
		c.retainedSuccessor.number == c.number &&
		c.retainedSuccessor.branch == c.branch {
		return *c.retainedSuccessor
	}
	return c
}

func selectTaskDeliveryChanges(q *Request, taskIDs []string, useCurrentObservations bool, recovery *recoveryDeliveryScope) (map[string]selectedDeliveryChange, error) {
	type pr struct {
		url            string
		repo           string
		number         int64
		branch         string
		base           string
		head           string
		source         string
		stage          contract.DeliveryStage
		draft          bool
		delivery       contract.DeliveryItem
		repoKey        string
		observedAt     time.Time
		openObservedAt time.Time
		freshnessAt    time.Time
	}
	byKey := map[string]pr{}
	var closedAt, retainedOpenSince, retainedObservedAt time.Time
	var retainedKey string
	var retainedStage contract.DeliveryStage
	if recovery != nil {
		retainedOpenSince = recovery.retainedOpenSince
		retainedObservedAt = retainedOpenSince
		closedAt = recovery.retainedForgeClosedAt
		retainedStage = recovery.retainedStage
		if recovery.retainedRepo != "" {
			retainedKey = recovery.retainedRepo + "#" + strconv.FormatInt(recovery.retainedNumber, 10)
		}
	}
	deliveryMu.Lock()
	providerRepos := deliveryLast.repos
	for repoKey, r := range providerRepos {
		if recovery != nil {
			if !recovery.includesRepository(repoKey, r) {
				continue
			}
			if repoKey == recovery.retainedRepo {
				revision, listed := r.ci.Changes[recovery.retainedNumber]
				if revision.Closed && r.ci.ReadAt.After(closedAt) {
					closedAt = r.ci.ReadAt
				}
				if !listed && r.ci.OpenListComplete && r.ci.openListFormedAt().After(closedAt) {
					closedAt = r.ci.openListFormedAt()
				}
				if openRecoveryDeliveryStage(retainedStage) && r.problem != "" && !r.checkedAt.Before(retainedObservedAt) {
					retainedStage = contract.DeliveryStagePrOpen
				}
			}
		}
		for _, it := range r.items {
			if b := deref(it.Branch); b != "" && (useCurrentObservations || branchSession(b) != "") {
				stage := it.Stage
				if useCurrentObservations && r.problem != "" {
					stage = stageAfterDeliveryPollFailure(stage, recovery)
				}
				observedAt := r.ci.ReadAt
				// GitLab queue CI also depends on auto-merge from the open-list sample.
				queueFromOpenList := (stage == contract.DeliveryStageMqWait && (recovery == nil || !slices.Contains(r.ci.QueuedGroups, it.Number))) ||
					(stage == contract.DeliveryStageMqCi && deref(it.Provider) == string(contract.PublishingProviderGitlab))
				if (queueFromOpenList || recovery != nil && stage == contract.DeliveryStagePrOpen) && !r.ci.OpenListReadAt.IsZero() {
					observedAt = r.ci.OpenListReadAt
				}
				openObservedAt := observedAt
				if openRecoveryDeliveryStage(stage) && !r.ci.OpenListReadAt.IsZero() {
					openObservedAt = r.ci.openListFormedAt()
				}
				head := deref(it.HeadSha)
				if recovery != nil && openRecoveryDeliveryStage(stage) && !r.ci.OpenListReadAt.IsZero() &&
					recovery.matchesRetained(repoKey, it.Number, b, head) {
					// The retained row can be written after the open list was read.
					retainedStage = stage
					retainedOpenSince, retainedObservedAt = openObservedAt, observedAt
				}
				// In recovery, order positive observations by the last successful read.
				if useCurrentObservations && recovery == nil && r.problem != "" {
					observedAt = r.checkedAt
				}
				byKey[repoKey+"#"+strconv.FormatInt(it.Number, 10)] = pr{
					url: it.Url, repo: it.Repo, number: it.Number, branch: b, base: deref(it.BaseBranch), head: head, stage: stage,
					draft: it.IsDraft != nil && *it.IsDraft, delivery: it, repoKey: repoKey, observedAt: observedAt, openObservedAt: openObservedAt, freshnessAt: r.ci.OpenListStartedAt,
				}
			}
		}
	}
	deliveryMu.Unlock()
	pubMu.Lock()
	for _, cached := range pubRecords {
		rec := cached.PublishingRecord
		if recovery != nil && (rec.ProjectId != recovery.project || !recovery.repositories[strings.ToLower(rec.Host+"/"+rec.Repo)]) {
			continue
		}
		repoKey := deliveryBlocker{Provider: string(rec.Provider), Host: rec.Host, Repo: rec.Repo}.repositoryKey()
		repoKey = firstString(repoKey, strings.ToLower(rec.Repo))
		key := repoKey + "#" + strconv.FormatInt(rec.Number, 10)
		existing := byKey[key]
		b := deref(rec.Branch)
		base := deref(rec.BaseBranch)
		var freshnessAt time.Time
		head := deref(rec.HeadSha)
		openObservedAt := cached.observedAt
		if b == "" {
			b = existing.branch
		}
		stage := contract.DeliveryStage(rec.Stage)
		if !stage.Valid() {
			stage = contract.DeliveryStagePrOpen
		}
		if keepsInstalledDelivery(existing.delivery, rec) {
			stage = existing.delivery.Stage
		} else if useCurrentObservations {
			recordClosed := recovery != nil && strings.EqualFold(deref(rec.State), "closed")
			if recordClosed {
				stage = ""
				if retainedKey == key && cached.observedAt.After(closedAt) {
					closedAt = cached.observedAt
				}
			}
			if r := providerRepos[repoKey]; r != nil && (recovery == nil || recovery.includesRepository(repoKey, r)) {
				revision, listed := r.ci.Changes[rec.Number]
				closed := revision.Closed && !cached.observedAt.After(r.ci.ReadAt)
				omitted := !listed && r.ci.OpenListComplete && !cached.observedAt.After(r.ci.openListFormedAt())
				if (closed || omitted) && (recovery == nil || !deliveryLanded(stage)) { // the open list has no merged change
					continue
				}
				if r.problem != "" && !cached.observedAt.After(r.checkedAt) {
					stage = stageAfterDeliveryPollFailure(stage, recovery)
				}
			}
			keepProviderStage := !cached.observedAt.After(existing.observedAt)
			recordOpen := recovery != nil && strings.EqualFold(deref(rec.State), "open") && validCommitSHA(head)
			sameRevision := b == existing.branch && head == existing.head
			if recordClosed && openRecoveryDeliveryStage(existing.stage) {
				keepProviderStage = cached.observedAt.Before(existing.openObservedAt)
			} else if recordOpen && openRecoveryDeliveryStage(existing.stage) && !sameRevision {
				// Activity from the older revision cannot supersede a newer open observation.
				keepProviderStage = !cached.observedAt.After(existing.openObservedAt)
				if r := providerRepos[repoKey]; r != nil && head == recovery.retainedHead && !cached.observedAt.After(r.ci.OpenListReadAt) {
					// A record made while the list was read is not surely newer: the failed head never wins such a tie.
					keepProviderStage = true
				}
			}
			if existing.branch != "" && keepProviderStage {
				newerOpen := recordOpen && sameRevision && openRecoveryDeliveryStage(existing.stage) &&
					openObservedAt.After(existing.openObservedAt)
				stage, b, head = existing.stage, existing.branch, existing.head
				if !newerOpen {
					openObservedAt = existing.openObservedAt
					base = existing.base
					freshnessAt = existing.freshnessAt
				}
			} else if cached.observedAt.IsZero() && (deliveryInFlight(stage) || recovery != nil && stage == contract.DeliveryStagePrOpen) {
				stage = ""
			}
			// Clearing GitLab auto-merge leaves any observed same-head pipeline running.
			gitLabQueueCleared := rec.Provider == contract.PublishingProviderGitlab && rec.AutoMergeEnabled != nil &&
				!*rec.AutoMergeEnabled && existing.stage == contract.DeliveryStageMqCi
			if stage == contract.DeliveryStagePrOpen && rec.ChecksState == nil &&
				(existing.stage == contract.DeliveryStagePrCi || gitLabQueueCleared) &&
				existing.branch == b && validCommitSHA(head) && deref(existing.delivery.HeadSha) == head {
				stage = contract.DeliveryStagePrCi
			}
		}
		observedAt := cached.observedAt
		if !observedAt.After(existing.observedAt) {
			observedAt = existing.observedAt
		}
		newerRetainedObservation := observedAt.After(retainedObservedAt) ||
			observedAt.Equal(retainedObservedAt) && openObservedAt.After(retainedOpenSince)
		if recovery != nil && openRecoveryDeliveryStage(stage) && newerRetainedObservation &&
			recovery.matchesRetained(repoKey, rec.Number, b, head) {
			retainedStage, retainedOpenSince, retainedObservedAt = stage, openObservedAt, observedAt
		}
		if src := deref(rec.SourceExecutionId); branchSession(b) != "" || src != "" {
			draft := rec.IsDraft != nil && *rec.IsDraft
			if existing.branch == b && existing.head == head &&
				(head != deref(rec.HeadSha) || !cached.observedAt.After(existing.openObservedAt)) {
				draft = existing.draft
			}
			byKey[key] = pr{url: firstString(existing.url, rec.Url), repo: rec.Repo, number: rec.Number, branch: b, base: base, head: head, source: src, stage: stage, draft: draft,
				delivery: existing.delivery, repoKey: repoKey, observedAt: observedAt, openObservedAt: openObservedAt, freshnessAt: freshnessAt}
		}
	}
	pubMu.Unlock()
	out := map[string]selectedDeliveryChange{}
	if retainedKey != "" && openRecoveryDeliveryStage(retainedStage) &&
		(closedAt.IsZero() || closedAt.Before(retainedOpenSince)) &&
		(recovery.retainedClosedAt.IsZero() || recovery.retainedClosedAt.Before(retainedOpenSince)) {
		out[recovery.taskID] = selectedDeliveryChange{stage: retainedStage, repo: recovery.retainedPath,
			branch: recovery.retainedBranch, head: recovery.retainedHead, url: recovery.retainedURL,
			repoKey: recovery.retainedRepo, number: recovery.retainedNumber, observedAt: retainedObservedAt}
	}
	if len(byKey) == 0 || len(taskIDs) == 0 {
		return out, nil
	}
	prs := make([]pr, 0, len(byKey))
	branches, sources := make([]string, 0, len(byKey)), []string{}
	for key, p := range byKey {
		if key == retainedKey && openRecoveryDeliveryStage(p.stage) &&
			!closedAt.IsZero() && !p.openObservedAt.After(closedAt) {
			continue
		}
		prs = append(prs, p)
		branches = append(branches, p.branch)
		if p.source != "" {
			sources = append(sources, p.source)
		}
	}
	slices.SortFunc(prs, func(a, b pr) int {
		if a.number != b.number {
			return int(a.number - b.number)
		}
		return strings.Compare(a.repo, b.repo)
	})
	tasks, err := branchTasks(q, branches)
	if err != nil {
		return nil, err
	}
	bySource, err := sourceTasks(q, sources)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		pr
		task       string
		retirement int
	}
	var candidates []candidate
	var revisions []retirementRevision
	for _, p := range prs {
		if recovery != nil && recovery.onlyRetainedChange && (p.repoKey != recovery.retainedRepo || p.number != recovery.retainedNumber || p.branch != recovery.retainedBranch) {
			continue
		}
		if !p.stage.Valid() {
			continue
		}
		t, ok := tasks[branchSession(p.branch)]
		if !ok && p.source != "" {
			st, found := bySource[p.source]
			t, ok = st[1], found
		}
		if !ok || !slices.Contains(taskIDs, t) {
			continue
		}
		c := candidate{pr: p, task: t, retirement: -1}
		if recovery != nil && openRecoveryDeliveryStage(p.stage) && validCommitSHA(p.head) &&
			!recovery.matchesRetained(p.repoKey, p.number, p.branch, p.head) {
			host := "github.com"
			if path, gitlab := strings.CutPrefix(p.repoKey, "gitlab:"); gitlab {
				host, _, _ = strings.Cut(path, "/")
			}
			c.retirement = len(revisions)
			revisions = append(revisions, retirementRevision{Host: host, Repo: p.repo, Number: p.number, Branch: p.branch, Head: p.head})
		}
		candidates = append(candidates, c)
	}
	var closureTimes []string
	if len(revisions) > 0 {
		closureTimes, err = q.db().ForgeRetirementClosureTimes(q.ctx(), db.ForgeRetirementClosureTimesParams{
			ProjectID: recovery.project, Revisions: jsonBytes(revisions),
		})
		if err != nil {
			return nil, err
		}
	}
	var successor *selectedDeliveryChange
	for _, p := range candidates {
		t := p.task
		if recovery != nil && openRecoveryDeliveryStage(p.stage) && validCommitSHA(p.head) {
			retiredAt := recovery.retainedClosedAt
			if p.retirement >= 0 {
				retiredAt, err = parseRetirementTime(closureTimes[p.retirement])
				if err != nil {
					return nil, err
				}
			}
			if !retiredAt.IsZero() && !p.openObservedAt.After(retiredAt) {
				continue
			}
		}
		if recovery != nil && p.repoKey == recovery.retainedRepo && p.number == recovery.retainedNumber &&
			p.branch == recovery.retainedBranch && (changeObservation{head: p.head, stage: p.stage,
			open: taskDeliveryPending(p.stage), at: p.openObservedAt}).supersedesFailedHead(recovery.retainedHead, time.Time{}) && (successor == nil || p.openObservedAt.After(successor.observedAt)) {
			successor = &selectedDeliveryChange{stage: p.stage, repo: p.repo, branch: p.branch, base: p.base, head: p.head, url: p.url,
				repoKey: p.repoKey, number: p.number, draft: p.draft, observedAt: p.openObservedAt}
		}
		current, seen := out[t]
		stage := current.stage
		if seen && recovery != nil && current.repoKey == recovery.retainedRepo && current.number == recovery.retainedNumber &&
			current.head == recovery.retainedHead && p.repoKey == current.repoKey && p.number == current.number &&
			p.branch == current.branch && validCommitSHA(p.head) && p.head != current.head &&
			failedRecoveryDeliveryStage(current.stage) && failedRecoveryDeliveryStage(p.stage) {
			// The forge observes the retained request failing at a newer head: that head is the one that failed now.
			current.head, current.url = p.head, firstString(p.url, current.url)
			out[t] = current
			continue
		}
		if recovery != nil && recovery.onlyRetainedChange && seen && p.repoKey == current.repoKey && p.number == current.number && p.branch == current.branch && p.head == current.head && p.stage == current.stage && !p.freshnessAt.IsZero() {
			current.observedAt = p.freshnessAt
			current.sourceObserved = true
			out[t] = current
		}
		if seen && p.repoKey == current.repoKey && p.number == current.number &&
			p.branch == current.branch && p.head == current.head {
			current = out[t]
			current.draft = p.draft // Only the observation of this revision knows its draft state.
			out[t] = current
		}
		// A merge ends the failure of the same change, so nothing may still act on the retained failed head.
		landed := recovery != nil && deliveryLanded(p.stage) && failedRecoveryDeliveryStage(stage) &&
			p.repoKey == current.repoKey && p.number == current.number && p.branch == current.branch
		preferred := landed || useCurrentObservations && !deliveryInFlight(stage) && deliveryInFlight(p.stage) ||
			useCurrentObservations && !taskDeliveryPending(stage) && p.stage == contract.DeliveryStagePrOpen ||
			recovery != nil && !taskDeliveryPending(stage) && !openRecoveryDeliveryStage(stage) && openRecoveryDeliveryStage(p.stage)
		if !seen || preferred {
			out[t] = selectedDeliveryChange{stage: p.stage, repo: p.repo, branch: p.branch, base: p.base, head: p.head, url: p.url,
				repoKey: p.repoKey, number: p.number, draft: p.draft, observedAt: p.freshnessAt, sourceObserved: !p.freshnessAt.IsZero()}
		}
	}
	if successor != nil {
		if c, ok := out[recovery.taskID]; ok {
			c.retainedSuccessor = successor
			out[recovery.taskID] = c
		}
	}
	return out, nil
}
