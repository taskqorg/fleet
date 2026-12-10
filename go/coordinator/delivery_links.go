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
	retainedNumber               int64
	retainedBranch, retainedHead string
	retainedHeadObservedAt       time.Time
	retainedStage                contract.DeliveryStage
	retainedOpenSince            time.Time
	retainedClosedAt             time.Time
	retainedForgeClosedAt        time.Time
	needsIdle                    bool
	protectActive                bool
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
		if recovery.protectActive && deliveryInFlight(stage) {
			return stage
		}
		if recovery.needsIdle {
			// Retry needs known idle forge work. Unreadable open delivery is
			// still pending for this gate, even if it was previously idle.
			return contract.DeliveryStagePrCi
		}
		return contract.DeliveryStagePrOpen
	}
	return ""
}

func (repo *deliveryRepo) recoveryActiveHead(number int64, protectActive bool) string {
	if repo.problem != "" && !protectActive {
		return repo.partialActive[number]
	}
	if repo.recoveryList == nil {
		return ""
	}
	return repo.recoveryList.ActiveHeads[number]
}

func recoveryForgeStage(repo *deliveryRepo, task string, number int64, branch, head string, listedAt, activityAt time.Time, stage contract.DeliveryStage, needsIdle, protectActive bool) contract.DeliveryStage {
	if !openRecoveryDeliveryStage(stage) {
		return stage
	}
	if repo == nil || head == "" {
		if needsIdle && !deliveryInFlight(stage) {
			return contract.DeliveryStagePrCi
		}
		return stage
	}
	list := repo.recoveryList
	if list == nil {
		list = &deliveryRecoveryOpenList{}
	}
	exact := list.Exact[task+":"+strconv.FormatInt(number, 10)]
	if repo.problem != "" && !protectActive {
		pollStartedAt := repo.pollStartedAt
		if pollStartedAt.IsZero() {
			pollStartedAt = repo.checkedAt
		}
		if !exact.ReadAt.After(pollStartedAt) && (exact.Head != head || !exact.ActiveAt.After(pollStartedAt)) {
			exact = deliveryRecoveryHead{}
		}
		if !exact.ActiveAt.After(pollStartedAt) {
			exact.Active = false
		}
	}
	if exact.replacesHead(branch, head, listedAt) {
		if exact.Active || needsIdle && (exact.IdleAt.IsZero() || exact.IdleAt.Before(listedAt)) {
			return contract.DeliveryStagePrCi
		}
		return contract.DeliveryStagePrOpen
	}
	matches := exact.Branch == branch && exact.Head == head
	if repo.recoveryActiveHead(number, protectActive) == head ||
		exact.Branch == branch && exact.Active && !exact.ReadAt.IsZero() && (matches || !exact.ReadAt.Before(listedAt)) {
		return contract.DeliveryStagePrCi
	}
	idleAfter := listedAt
	if deliveryInFlight(stage) && !activityAt.IsZero() {
		idleAfter = activityAt
	}
	exactIdle := matches && !exact.IdleAt.IsZero() && !exact.IdleAt.Before(idleAfter)
	if needsIdle && !exactIdle && !deliveryInFlight(stage) {
		return contract.DeliveryStagePrCi
	}
	idle := list.IdleHeads[number]
	if deliveryInFlight(stage) && (exactIdle || !needsIdle && idle.Head == head && !idle.At.IsZero() && !idle.At.Before(idleAfter)) {
		return contract.DeliveryStagePrOpen
	}
	return stage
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
		if id := branchSession(b); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rs, err := q.db().DeliverySessionTasks(q.ctx(), ids)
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
	rs, err := q.db().DeliverySourceTasks(q.ctx(), executions)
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
	type pr struct {
		repo           string
		number         int64
		branch         string
		head           string
		source         string
		stage          contract.DeliveryStage
		delivery       contract.DeliveryItem
		repoKey        string
		observedAt     time.Time
		openObservedAt time.Time
		activityAt     time.Time
	}
	byKey := map[string]pr{}
	var closedAt, retainedOpenSince, retainedObservedAt, retainedActivityAt time.Time
	var retainedKey string
	var retainedStage contract.DeliveryStage
	if recovery != nil {
		retainedOpenSince = recovery.retainedOpenSince
		retainedObservedAt = retainedOpenSince
		retainedActivityAt = recovery.retainedHeadObservedAt
		closedAt = recovery.retainedForgeClosedAt
		retainedStage = recovery.retainedStage
		if recovery.retainedRepo != "" {
			retainedKey = recovery.retainedRepo + "#" + strconv.FormatInt(recovery.retainedNumber, 10)
		}
	}
	deliveryMu.Lock()
	providerRepos := deliveryLast.repos
	keylessRepos := deliveryLast.keyless
	keylessClosure := func(repoKey string, number int64) time.Time {
		if recovery == nil {
			return time.Time{}
		}
		return keylessRepos[recovery.project+":"+repoKey].ClosedHeads[number].At
	}
	if recovery != nil {
		if at := keylessClosure(recovery.retainedRepo, recovery.retainedNumber); at.After(closedAt) {
			closedAt = at
		}
	}
	for repoKey, r := range providerRepos {
		if recovery != nil {
			if !recovery.includesRepository(repoKey, r) {
				continue
			}
			if repoKey == recovery.retainedRepo {
				revision, listed := r.ci.Changes[recovery.retainedNumber]
				revisionAt := revision.ClosedAt
				if revisionAt.IsZero() {
					revisionAt = r.ci.ReadAt
				}
				if revision.Closed && revisionAt.After(closedAt) {
					closedAt = revisionAt
				}
				if !listed && r.ci.OpenListComplete && r.ci.OpenListReadAt.After(closedAt) {
					closedAt = r.ci.OpenListReadAt
				}
				if r.recoveryList != nil && r.recoveryList.ClosedHeads[recovery.retainedNumber].At.After(closedAt) {
					closedAt = r.recoveryList.ClosedHeads[recovery.retainedNumber].At
				}
				if openRecoveryDeliveryStage(retainedStage) && r.problem != "" && !r.checkedAt.Before(retainedObservedAt) {
					retainedStage = stageAfterDeliveryPollFailure(retainedStage, recovery)
				}
			}
		}
		items := r.items
		var recoveryList *deliveryRecoveryOpenList
		if recovery != nil && r.recoveryList != nil && r.recoveryList.Items != nil {
			recoveryList = r.recoveryList
			items = recoveryList.Items
		}
		for _, it := range items {
			if b := deref(it.Branch); b != "" && (useCurrentObservations || branchSession(b) != "") {
				openListAt := r.ci.OpenListReadAt
				if recoveryList != nil {
					openListAt = recoveryList.itemReadAt(it.Number)
				}
				if recovery != nil && openRecoveryDeliveryStage(it.Stage) && r.recoveryList != nil && r.recoveryList.supersededByClosure(it.Number, openListAt) {
					continue
				}
				stage := it.Stage
				if useCurrentObservations && r.problem != "" {
					stage = stageAfterDeliveryPollFailure(stage, recovery)
				}
				if recovery != nil && deref(it.HeadSha) != "" &&
					r.recoveryActiveHead(it.Number, recovery.protectActive) == deref(it.HeadSha) && openRecoveryDeliveryStage(stage) {
					stage = contract.DeliveryStagePrCi
				}
				observedAt := r.ci.ReadAt
				// GitLab queue CI also depends on auto-merge from the open-list sample.
				queueFromOpenList := (stage == contract.DeliveryStageMqWait && (recovery == nil || !slices.Contains(r.ci.QueuedGroups, it.Number))) ||
					(stage == contract.DeliveryStageMqCi && deref(it.Provider) == string(contract.PublishingProviderGitlab))
				if (recoveryList != nil || queueFromOpenList || recovery != nil && stage == contract.DeliveryStagePrOpen) && !openListAt.IsZero() {
					observedAt = openListAt
				}
				openObservedAt := observedAt
				if recovery != nil && openRecoveryDeliveryStage(stage) && !openListAt.IsZero() {
					openObservedAt = openListAt
				}
				head := deref(it.HeadSha)
				if recovery != nil && openRecoveryDeliveryStage(stage) && !openListAt.IsZero() &&
					recovery.matchesRetained(repoKey, it.Number, b, head) {
					// The retained row can be written after the open list was read.
					retainedStage = stage
					retainedOpenSince, retainedObservedAt = openObservedAt, observedAt
					retainedActivityAt = observedAt
				}
				// In recovery, order positive observations by the last successful read.
				if useCurrentObservations && recovery == nil && r.problem != "" {
					observedAt = r.checkedAt
				}
				byKey[repoKey+"#"+strconv.FormatInt(it.Number, 10)] = pr{
					repo: it.Repo, number: it.Number, branch: b, head: head, stage: stage,
					delivery: it, repoKey: repoKey, observedAt: observedAt, openObservedAt: openObservedAt, activityAt: observedAt,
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
		head := deref(rec.HeadSha)
		openObservedAt := cached.observedAt
		activityAt := cached.observedAt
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
			if at := keylessClosure(repoKey, rec.Number); !at.IsZero() && !cached.observedAt.After(at) {
				continue
			}
			if r := providerRepos[repoKey]; r != nil && (recovery == nil || recovery.includesRepository(repoKey, r)) {
				revision, listed := r.ci.Changes[rec.Number]
				revisionAt := revision.ClosedAt
				if revisionAt.IsZero() {
					revisionAt = r.ci.ReadAt
				}
				closed := revision.Closed && !cached.observedAt.After(revisionAt)
				omitted := !listed && r.ci.OpenListComplete && !cached.observedAt.After(r.ci.OpenListReadAt)
				recoveryClosed := recovery != nil && r.recoveryList != nil && r.recoveryList.supersededByClosure(rec.Number, cached.observedAt)
				if closed || omitted || recoveryClosed {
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
			}
			if existing.branch != "" && keepProviderStage {
				newerOpen := recordOpen && sameRevision && openRecoveryDeliveryStage(existing.stage) &&
					openObservedAt.After(existing.openObservedAt)
				stage, b, head = existing.stage, existing.branch, existing.head
				activityAt = existing.activityAt
				if !newerOpen {
					openObservedAt = existing.openObservedAt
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
				activityAt = existing.activityAt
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
			retainedActivityAt = activityAt
		}
		if src := deref(rec.SourceExecutionId); branchSession(b) != "" || src != "" {
			byKey[key] = pr{repo: rec.Repo, number: rec.Number, branch: b, head: head, source: src, stage: stage,
				delivery: existing.delivery, repoKey: repoKey, observedAt: observedAt, openObservedAt: openObservedAt, activityAt: activityAt}
		}
	}
	pubMu.Unlock()
	out := map[string]contract.DeliveryStage{}
	if retainedKey != "" && openRecoveryDeliveryStage(retainedStage) &&
		(closedAt.IsZero() || closedAt.Before(retainedOpenSince)) &&
		(recovery.retainedClosedAt.IsZero() || recovery.retainedClosedAt.Before(retainedOpenSince)) {
		retainedStage = recoveryForgeStage(providerRepos[recovery.retainedRepo], recovery.taskID, recovery.retainedNumber, recovery.retainedBranch, recovery.retainedHead, recovery.retainedHeadObservedAt, retainedActivityAt, retainedStage, recovery.needsIdle, recovery.protectActive)
		out[recovery.taskID] = retainedStage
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
	for _, p := range prs {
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
		if recovery != nil && openRecoveryDeliveryStage(p.stage) && validCommitSHA(p.head) {
			retiredAt := recovery.retainedClosedAt
			if !recovery.matchesRetained(p.repoKey, p.number, p.branch, p.head) {
				host := "github.com"
				if path, gitlab := strings.CutPrefix(p.repoKey, "gitlab:"); gitlab {
					host, _, _ = strings.Cut(path, "/")
				}
				var err error
				retiredAt, err = recoveryRetirementClosedAt(q, db.ForgeRetirementClosedAtParams{
					ProjectID: recovery.project, ForgeHost: host, Repo: p.repo,
					RequestNumber: p.number, SourceRef: p.branch, HeadSha: p.head,
				})
				if err != nil {
					return nil, err
				}
			}
			if !retiredAt.IsZero() && !p.openObservedAt.After(retiredAt) {
				continue
			}
		}
		if recovery != nil {
			p.stage = recoveryForgeStage(providerRepos[p.repoKey], t, p.number, p.branch, p.head, p.openObservedAt, p.activityAt, p.stage, recovery.needsIdle, recovery.protectActive)
		}
		stage, seen := out[t]
		preferred := useCurrentObservations && !deliveryInFlight(stage) && deliveryInFlight(p.stage) ||
			useCurrentObservations && !taskDeliveryPending(stage) && p.stage == contract.DeliveryStagePrOpen ||
			recovery != nil && !taskDeliveryPending(stage) && !openRecoveryDeliveryStage(stage) && openRecoveryDeliveryStage(p.stage)
		if !seen || preferred {
			out[t] = p.stage
		}
	}
	return out, nil
}
