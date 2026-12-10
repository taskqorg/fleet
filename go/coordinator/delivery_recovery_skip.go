package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type deliveryRecoverySkip struct {
	Change     string    `json:"change"`
	Head       string    `json:"head"`
	Cause      string    `json:"cause"`
	ObservedAt time.Time `json:"observedAt,omitzero"`
}

type deliveryRecoveryOpenList struct {
	Items        []contract.DeliveryItem         `json:"items"`
	ReadAt       time.Time                       `json:"readAt"`
	Exact        map[string]deliveryRecoveryHead `json:"exact,omitempty"`
	KeylessTasks []string                        `json:"keylessTasks,omitempty"`
	OlderReads   map[int64]time.Time             `json:"olderReads,omitempty"`
	ActiveHeads  map[int64]string                `json:"activeHeads,omitempty"`
	ActiveQueue  map[int64]bool                  `json:"activeQueue,omitempty"`
	IdleHeads    map[int64]deliveryRecoveryIdle  `json:"idleHeads,omitempty"`
	ClosedHeads  map[int64]deliveryRecoveryIdle  `json:"closedHeads,omitempty"`
}

type deliveryActivityEnd struct {
	idleAt, closedAt time.Time
	closedHead       string
}

type deliveryRecoveryIdle struct {
	Head string    `json:"head"`
	At   time.Time `json:"at"`
}

type deliveryRecoveryHead struct {
	Branch    string    `json:"branch"`
	Head      string    `json:"head"`
	ReadAt    time.Time `json:"readAt"`
	TaskID    string    `json:"taskId"`
	ProjectID string    `json:"projectId,omitempty"`
	Open      bool      `json:"open,omitempty"`
	Closed    bool      `json:"closed,omitempty"`
	Active    bool      `json:"active,omitempty"`
	Busy      bool      `json:"busy,omitempty"`
	IdleAt    time.Time `json:"idleAt,omitzero"`
}

func deliveryRecoveryHeadKey(w db.DeliveryCIWorkersRow) string {
	return deref(w.TaskID) + ":" + w.Number
}

func (open deliveryRecoveryOpenList) withItems(items []contract.DeliveryItem, at time.Time, complete bool, revisions map[int64]deliveryRevision) deliveryRecoveryOpenList {
	next := deliveryRecoveryOpenList{Items: items, ReadAt: at, Exact: open.Exact, ClosedHeads: maps.Clone(open.ClosedHeads)}
	for _, item := range items {
		if openRecoveryDeliveryStage(item.Stage) && at.After(open.ClosedHeads[item.Number].At) {
			delete(next.ClosedHeads, item.Number)
		}
	}
	for number, revision := range revisions {
		if !revision.Closed {
			continue
		}
		closedAt := revision.ClosedAt
		if closedAt.IsZero() {
			closedAt = at
		}
		if closedAt.IsZero() || closedAt.Before(next.ClosedHeads[number].At) {
			continue
		}
		if next.ClosedHeads == nil {
			next.ClosedHeads = map[int64]deliveryRecoveryIdle{}
		}
		next.ClosedHeads[number] = deliveryRecoveryIdle{Head: revision.Head, At: closedAt}
	}
	if !complete || len(open.Items) > 0 {
		seen := make(map[int64]bool, len(items))
		for _, item := range items {
			if openRecoveryDeliveryStage(item.Stage) {
				seen[item.Number] = true
			}
		}
		for _, item := range open.Items {
			if seen[item.Number] || !openRecoveryDeliveryStage(item.Stage) ||
				open.supersededByClosure(item.Number, open.itemReadAt(item.Number)) ||
				complete && branchSession(deref(item.Branch)) == "" {
				continue
			}
			if next.OlderReads == nil {
				next.Items = slices.Clone(items)
				next.OlderReads = make(map[int64]time.Time)
			}
			next.Items = append(next.Items, item)
			next.OlderReads[item.Number] = open.itemReadAt(item.Number)
		}
	}
	for _, item := range next.Items {
		if next.supersededByClosure(item.Number, next.itemReadAt(item.Number)) {
			continue
		}
		if idle := open.IdleHeads[item.Number]; idle.Head == deref(item.HeadSha) &&
			!idle.At.IsZero() && !idle.At.Before(next.itemReadAt(item.Number)) && !revisions[item.Number].Closed {
			if next.IdleHeads == nil {
				next.IdleHeads = map[int64]deliveryRecoveryIdle{}
			}
			next.IdleHeads[item.Number] = idle
		}
		head := open.ActiveHeads[item.Number]
		if head == "" || head != deref(item.HeadSha) || !openRecoveryDeliveryStage(item.Stage) || revisions[item.Number].Closed {
			continue
		}
		if next.ActiveHeads == nil {
			next.ActiveHeads = map[int64]string{}
		}
		next.ActiveHeads[item.Number] = head
		if open.ActiveQueue[item.Number] {
			if next.ActiveQueue == nil {
				next.ActiveQueue = map[int64]bool{}
			}
			next.ActiveQueue[item.Number] = true
		}
	}
	if complete || len(revisions) > 0 {
		var exact map[string]deliveryRecoveryHead
		for key, fact := range open.Exact {
			number, err := strconv.ParseInt(strings.TrimPrefix(key, fact.TaskID+":"), 10, 64)
			if err != nil {
				continue
			}
			if closure := next.ClosedHeads[number]; !closure.At.IsZero() && !closure.At.Before(fact.ReadAt) {
				if exact == nil {
					exact = maps.Clone(open.Exact)
				}
				exact[key] = deliveryRecoveryHead{
					TaskID: fact.TaskID, ProjectID: fact.ProjectID, Branch: fact.Branch, ReadAt: closure.At,
					Head: firstString(closure.Head, fact.Head), Closed: true,
				}
				continue
			}
			if at.IsZero() || at.Before(fact.ReadAt) || !complete || slices.ContainsFunc(next.Items, func(item contract.DeliveryItem) bool {
				return item.Number == number && openRecoveryDeliveryStage(item.Stage)
			}) {
				continue
			}
			if exact == nil {
				exact = maps.Clone(open.Exact)
			}
			delete(exact, key)
		}
		if exact != nil {
			next.Exact = exact
		}
	}
	return next
}

func (open deliveryRecoveryOpenList) supersededByClosure(number int64, observedAt time.Time) bool {
	closed := open.ClosedHeads[number].At
	return !closed.IsZero() && !observedAt.After(closed)
}

func (fact deliveryRecoveryHead) replacesHead(branch, head string, listedAt time.Time) bool {
	return fact.Open && fact.Branch == branch && fact.Head != head && validCommitSHA(fact.Head) && fact.ReadAt.After(listedAt)
}

func (open deliveryRecoveryOpenList) newerExactHead(item contract.DeliveryItem) bool {
	head, branch := deref(item.HeadSha), deref(item.Branch)
	number := strconv.FormatInt(item.Number, 10)
	at := open.itemReadAt(item.Number)
	for key, fact := range open.Exact {
		if key == fact.TaskID+":"+number && fact.replacesHead(branch, head, at) {
			return true
		}
	}
	return false
}

func (open deliveryRecoveryOpenList) exactSuperseded(key string, fact deliveryRecoveryHead) bool {
	number := workerNumber(strings.TrimPrefix(key, fact.TaskID+":"))
	if open.supersededByClosure(number, fact.ReadAt) {
		return true
	}
	return open.itemReadAt(number).After(fact.ReadAt) && slices.ContainsFunc(open.Items, func(item contract.DeliveryItem) bool {
		head := deref(item.HeadSha)
		return item.Number == number && deref(item.Branch) == fact.Branch && openRecoveryDeliveryStage(item.Stage) &&
			validCommitSHA(head) && head != fact.Head
	})
}

func (open deliveryRecoveryOpenList) withExactFacts(facts map[string]deliveryRecoveryHead) deliveryRecoveryOpenList {
	open.Exact = facts
	closed := maps.Clone(open.ClosedHeads)
	latest := map[int64]deliveryRecoveryHead{}
	for key, fact := range facts {
		number, err := strconv.ParseInt(strings.TrimPrefix(key, fact.TaskID+":"), 10, 64)
		if err != nil || !fact.ReadAt.After(closed[number].At) || !fact.Open && !fact.Closed {
			continue
		}
		if fact.ReadAt.After(latest[number].ReadAt) || fact.ReadAt.Equal(latest[number].ReadAt) && fact.Closed {
			latest[number] = fact
		}
	}
	for number, fact := range latest {
		if fact.Closed {
			if closed == nil {
				closed = map[int64]deliveryRecoveryIdle{}
			}
			closed[number] = deliveryRecoveryIdle{Head: fact.Head, At: fact.ReadAt}
		} else if fact.Open {
			delete(closed, number)
		}
	}
	open.ClosedHeads = closed
	return open
}

func (open deliveryRecoveryOpenList) withActivity(ctx context.Context, activity deliveryRecoveryActivity) deliveryRecoveryOpenList {
	if len(open.Items) == 0 {
		return open
	}
	heads, queue, idle := map[int64]string{}, map[int64]bool{}, map[int64]deliveryRecoveryIdle{}
	closed := maps.Clone(open.ClosedHeads)
	for _, item := range open.Items {
		head := deref(item.HeadSha)
		if !openRecoveryDeliveryStage(item.Stage) || !validCommitSHA(head) {
			continue
		}
		if open.supersededByClosure(item.Number, open.itemReadAt(item.Number)) {
			continue
		}
		previous := open.ActiveHeads[item.Number] == head
		queued := activity.mergeQueue[deliveryQueueHead{item.Number, head}]
		active := queued || activity.gitLabRunning(item.Number, deref(item.Branch), head) || activity.workflowHeads[deref(item.Branch)+":"+head]
		if !active {
			lastIdle := open.IdleHeads[item.Number]
			if !lastIdle.At.IsZero() && lastIdle.Head == head {
				idle[item.Number] = lastIdle
				continue
			}
			if !previous && (open.OlderReads[item.Number].IsZero() || !deliveryInFlight(item.Stage)) {
				continue
			}
			if activity.confirmIdle != nil {
				wasQueued := open.ActiveQueue[item.Number] || item.Stage == contract.DeliveryStageMqWait || item.Stage == contract.DeliveryStageMqCi
				result := activity.confirmIdle(ctx, item, wasQueued)
				if !result.closedAt.IsZero() && !result.closedAt.Before(open.itemReadAt(item.Number)) {
					if closed == nil {
						closed = map[int64]deliveryRecoveryIdle{}
					}
					closed[item.Number] = deliveryRecoveryIdle{Head: firstString(result.closedHead, head), At: result.closedAt}
					continue
				}
				if !result.idleAt.IsZero() && !result.idleAt.Before(open.itemReadAt(item.Number)) {
					idle[item.Number] = deliveryRecoveryIdle{Head: head, At: result.idleAt}
					continue
				}
			}
		}
		heads[item.Number] = head
		if queued || previous && open.ActiveQueue[item.Number] {
			queue[item.Number] = true
		}
	}
	open.ActiveHeads, open.ActiveQueue, open.IdleHeads, open.ClosedHeads = heads, queue, idle, closed
	if len(closed) > 0 && len(open.Exact) > 0 {
		exact := maps.Clone(open.Exact)
		for key, fact := range exact {
			number, err := strconv.ParseInt(strings.TrimPrefix(key, fact.TaskID+":"), 10, 64)
			if err == nil && open.supersededByClosure(number, fact.ReadAt) {
				delete(exact, key)
			}
		}
		open.Exact = exact
	}
	return open
}

// A restored key can bring a repository back without a previous shared sample.
// Keep open requests already observed for its projects until a complete list
// or an explicit closed record supersedes them.
func deliveryRecoveryWithOpenList(prev deliveryState, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, items []contract.DeliveryItem, at time.Time, complete bool, revisions map[int64]deliveryRevision) deliveryRecoveryOpenList {
	key := mergePermissionTarget(ref, "").repositoryKey()
	var previous []deliveryRecoveryOpenList
	for _, project := range projects {
		if prior, ok := prev.keyless[project+":"+key]; ok {
			previous = append(previous, prior)
		}
	}
	if len(previous) == 0 {
		return open.withItems(items, at, complete, revisions)
	}
	prior := map[int64]contract.DeliveryItem{}
	priorRead := map[int64]time.Time{}
	priorActive := map[int64]string{}
	priorQueue := map[int64]bool{}
	priorIdle := map[int64]deliveryRecoveryIdle{}
	priorClosed := maps.Clone(open.ClosedHeads)
	if priorClosed == nil {
		priorClosed = map[int64]deliveryRecoveryIdle{}
	}
	exact := maps.Clone(open.Exact)
	if exact == nil {
		exact = map[string]deliveryRecoveryHead{}
	}
	add := func(list deliveryRecoveryOpenList) {
		for _, item := range list.Items {
			readAt := list.itemReadAt(item.Number)
			if _, exists := prior[item.Number]; !exists || readAt.After(priorRead[item.Number]) {
				prior[item.Number], priorRead[item.Number] = item, readAt
			}
			if active := list.ActiveHeads[item.Number]; active != "" && active == deref(item.HeadSha) {
				if priorActive[item.Number] != active {
					delete(priorQueue, item.Number)
				}
				priorActive[item.Number] = active
				if list.ActiveQueue[item.Number] {
					priorQueue[item.Number] = true
				}
			}
			if idle := list.IdleHeads[item.Number]; idle.Head == deref(item.HeadSha) && idle.At.After(priorIdle[item.Number].At) {
				priorIdle[item.Number] = idle
			}
		}
	}
	add(open)
	for _, last := range previous {
		add(last)
		for number, closure := range last.ClosedHeads {
			if closure.At.After(priorClosed[number].At) {
				priorClosed[number] = closure
			}
		}
		for key, fact := range last.Exact {
			if _, exists := exact[key]; !exists || fact.ReadAt.After(exact[key].ReadAt) {
				exact[key] = fact
			}
		}
	}
	open.Items = make([]contract.DeliveryItem, 0, len(prior))
	for _, item := range prior {
		open.Items = append(open.Items, item)
	}
	slices.SortFunc(open.Items, func(a, b contract.DeliveryItem) int {
		return cmp.Compare(a.Number, b.Number)
	})
	open.OlderReads = priorRead
	open.ActiveHeads = priorActive
	open.ActiveQueue = priorQueue
	open.IdleHeads = priorIdle
	open.ClosedHeads = priorClosed
	open.Exact = exact
	return open.withItems(items, at, complete, revisions)
}

func (open deliveryRecoveryOpenList) itemReadAt(number int64) time.Time {
	if older, ok := open.OlderReads[number]; ok {
		return older
	}
	return open.ReadAt
}

func (open deliveryRecoveryOpenList) metadata() *deliveryRecoveryOpenList {
	if len(open.Exact) == 0 && len(open.KeylessTasks) == 0 && len(open.OlderReads) == 0 && len(open.ActiveHeads) == 0 && len(open.IdleHeads) == 0 && len(open.ClosedHeads) == 0 {
		return nil
	}
	if len(open.OlderReads) == 0 {
		open.Items = nil // The complete sample already has these items.
	}
	return &open
}

func (repo *deliveryRepo) recoveryOpenList() deliveryRecoveryOpenList {
	if repo.recoveryList != nil {
		open := *repo.recoveryList
		if open.Items == nil {
			open.Items = repo.items
		}
		return open
	}
	at := repo.ci.OpenListReadAt
	if at.IsZero() {
		at = repo.checkedAt
	}
	return deliveryRecoveryOpenList{Items: repo.items, ReadAt: at}
}

func deliveryKeylessRecoveryPass(ctx context.Context, a *App, prev deliveryState, repos map[contract.RepoRef][]string) map[string]deliveryRecoveryOpenList {
	keyless := map[string]deliveryRecoveryOpenList{}
	for ref, projects := range repos {
		key := mergePermissionTarget(ref, "").repositoryKey()
		for _, project := range projects {
			cacheKey := project + ":" + key
			last, retained := prev.keyless[cacheKey]
			if p := prev.repos[key]; p != nil && slices.Contains(p.projects, project) && (!retained || p.problem == "") {
				last = p.recoveryOpenList()
			}
			last = deliveryCIWorkerPass(ctx, a, ref, []string{project}, deliveryRecoveryActivity{}, last, nil)
			if !last.ReadAt.IsZero() || len(last.Exact) > 0 || len(last.KeylessTasks) > 0 || len(last.ClosedHeads) > 0 {
				keyless[cacheKey] = last
			}
		}
	}
	return keyless
}

// A failed first open-list read after key restoration cannot replace the
// previously authorized project observation.
func deliveryRecoveryWithoutOpenList(ctx context.Context, a *App, prev deliveryState, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, read deliveryRecoveryRead) (deliveryRecoveryOpenList, map[string]deliveryRecoveryOpenList) {
	if read == nil {
		return deliveryCIWorkerPass(ctx, a, ref, projects, deliveryRecoveryActivity{}, open, nil), nil
	}
	var remaining []string
	retained := map[string]deliveryRecoveryOpenList{}
	activity := deliveryRecoveryActivity{}
	repo := mergePermissionTarget(ref, "").repositoryKey()
	for _, project := range projects {
		key := project + ":" + repo
		if previous, ok := prev.keyless[key]; ok {
			retained[key] = deliveryCIWorkerPass(ctx, a, ref, []string{project}, activity, previous, read)
		} else {
			remaining = append(remaining, project)
		}
	}
	if len(remaining) > 0 {
		open = deliveryCIWorkerPass(ctx, a, ref, remaining, activity, open, read)
	}
	return open, retained
}

// Call under the task lifecycle lock so concurrent passes cannot repeat a skip.
func (target deliveryRecoveryTarget) skip(q *Request, head, cause string) error {
	id, project := deref(target.worker.TaskID), deref(target.worker.ProjectID)
	next := deliveryRecoverySkip{Change: target.key(), Cause: cause}
	fallbackHead, fallbackAt := target.worker.Head, recoveryBindingObservedAt(target.worker)
	if target.proofHead != "" && (fallbackHead == "" || target.proofAt.After(fallbackAt)) {
		fallbackHead, fallbackAt = target.proofHead, target.proofAt
	}
	if target.listedHead != "" && (fallbackHead == "" || !target.listedAt.Before(fallbackAt)) {
		fallbackHead, fallbackAt = target.listedHead, target.listedAt
	}
	if head != "" && (fallbackHead == "" || !target.exactAt.Before(fallbackAt)) {
		fallbackHead, fallbackAt = head, target.exactAt
	}
	params := db.DeliveryRecoveryLastSkipParams{TaskTarget: "task:" + id, ProjectID: project, Change: next.Change}
	last, err := q.db().DeliveryRecoveryLastSkip(q.ctx(), params)
	var prior deliveryRecoverySkip
	if err == nil {
		if err := json.Unmarshal(last.Value, &prior); err != nil {
			return err
		}
		priorAt := prior.ObservedAt
		if priorAt.IsZero() {
			priorAt = last.At
		}
		if prior.Head != "" && !fallbackAt.After(priorAt) {
			fallbackHead, fallbackAt = prior.Head, priorAt
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	next.Head, next.ObservedAt = fallbackHead, fallbackAt
	if next.Head == prior.Head && next.Cause == prior.Cause {
		return nil
	}
	return audit(q, params.TaskTarget, "delivery-recovery-skip", nil, next, auditExtra{ProjectID: &project})
}

func recoveryBindingObservedAt(w db.DeliveryCIWorkersRow) time.Time {
	if !w.ObservedAt.Valid || w.ObservedAt.Time.IsZero() || w.ObservedAt.Time.After(w.ReadyAt) {
		return w.ReadyAt
	}
	return w.ObservedAt.Time
}

func (target deliveryRecoveryTarget) skipPass(ctx context.Context, a *App, head, cause string) error {
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), deref(target.worker.TaskID)); err != nil {
			return err
		}
		if cause == "forge-closed" || cause == "forge-merged" {
			task := db.Task{ID: deref(target.worker.TaskID), ProjectID: target.worker.ProjectID}
			if err := settleDeliveryRecoveryProblem(q, task, target, true, cause == "forge-merged"); err != nil {
				return err
			}
		}
		return target.skip(q, head, cause)
	})
}

// The open list also knows about changes opened outside managed publishing.
func deliveryRecoveryBranchSkips(ctx context.Context, a *App, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, workers []db.DeliveryCIWorkersRow, proofs map[string]recoveryOpenProof, cause string) error {
	var targets []deliveryRecoveryTarget
	listed := open
	listed.ClosedHeads = nil
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		targets, err = deliveryRecoveryBranchTargets(q, ref, projects, listed, workers)
		return err
	}); err != nil {
		return err
	}
	var openTargets, closedTargets []deliveryRecoveryTarget
	for _, matched := range targets {
		target := open.target(ref, matched.worker).withOpenProof(proofs[deliveryRecoveryHeadKey(matched.worker)])
		number := workerNumber(target.worker.Number)
		if open.supersededByClosure(number, open.itemReadAt(number)) && !target.proofAt.After(target.closedAt) {
			closedTargets = append(closedTargets, target)
		} else if cause != "" {
			openTargets = append(openTargets, target)
		}
	}
	if cause == "" {
		for _, w := range workers {
			target := open.target(ref, w).withOpenProof(proofs[deliveryRecoveryHeadKey(w)])
			if w.State == "merged" || w.State == "closed" || w.Abandoned {
				continue // The pass already recorded this terminal receipt.
			}
			if !target.closedAt.IsZero() && !target.proofAt.After(target.closedAt) {
				closedTargets = append(closedTargets, target)
			}
		}
	}
	return errors.Join(writeDeliveryRecoverySkips(ctx, a, openTargets, cause),
		writeDeliveryRecoverySkips(ctx, a, closedTargets, "forge-closed"))
}

func deliveryRecoveryBranchFacts(ctx context.Context, a *App, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, workers []db.DeliveryCIWorkersRow, activity deliveryRecoveryActivity) map[string]deliveryRecoveryHead {
	facts := maps.Clone(open.Exact)
	if facts == nil {
		facts = map[string]deliveryRecoveryHead{}
	}
	if activity.observeBranch == nil || len(open.Items) == 0 {
		return facts
	}
	var targets []deliveryRecoveryTarget
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		targets, err = deliveryRecoveryBranchTargets(q, ref, projects, open, workers)
		return err
	}); err != nil {
		log.Printf("delivery recovery %s branch activity: %v", ref.Slug, err)
		return facts
	}
	for _, target := range targets {
		worker := target.worker
		key := deliveryRecoveryHeadKey(worker)
		previous := open.Exact[key]
		if previous.Branch != worker.Branch {
			previous = deliveryRecoveryHead{}
		}
		o, err := observeDeliveryRecovery(ctx, target, activity, func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
			return activity.observeBranch(ctx, deref(worker.ProjectID), tool, args)
		})
		if target.supersedes(o) {
			continue
		}
		facts[key] = previous.observed(worker, o, err)
	}
	return facts
}

func deliveryRecoveryBranchTargets(q *Request, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, workers []db.DeliveryCIWorkersRow) ([]deliveryRecoveryTarget, error) {
	var branches []string
	for _, it := range open.Items {
		if openRecoveryDeliveryStage(it.Stage) {
			branches = append(branches, deref(it.Branch))
		}
	}
	tasks, err := branchTasks(q, branches)
	if err != nil {
		return nil, err
	}
	var targets []deliveryRecoveryTarget
	for _, it := range open.Items {
		id := tasks[branchSession(deref(it.Branch))]
		if id == "" || !openRecoveryDeliveryStage(it.Stage) || open.supersededByClosure(it.Number, open.itemReadAt(it.Number)) {
			continue
		}
		number := strconv.FormatInt(it.Number, 10)
		if slices.ContainsFunc(workers, func(w db.DeliveryCIWorkersRow) bool {
			return w.Number == number && deref(w.TaskID) == id
		}) {
			continue // Managed recovery records the outcome for this task and change.
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if t.State == db.TaskStateWaiting && slices.Contains(projects, deref(t.ProjectID)) {
			targets = append(targets, open.target(ref, db.DeliveryCIWorkersRow{
				TaskID: &id, ProjectID: t.ProjectID, Number: number, Branch: deref(it.Branch), BaseBranch: deref(it.BaseBranch),
			}))
		}
	}
	return targets, nil
}

type recoveryOpenProof struct {
	taskID    string
	projectID *string
	change    deliveryMergedPR
}

func deliveryRecoveryOpenProofs(ctx context.Context, a *App, ref contract.RepoRef, projects []string) (map[string]recoveryOpenProof, error) {
	proofs := map[string]recoveryOpenProof{}
	err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().DeliveryRecoveryOpenProofs(q.ctx(), db.DeliveryRecoveryOpenProofsParams{Projects: projects, Repo: ref.Slug})
		if err != nil {
			return err
		}
		for _, row := range rows {
			pr, err := retainedDelivery(row)
			if err == nil && pr.Number > 0 && strings.EqualFold(pr.URL, publishingGCURL(ref, pr.Number)) {
				key := row.TaskID + ":" + strconv.FormatInt(pr.Number, 10)
				proofs[key] = recoveryOpenProof{taskID: row.TaskID, projectID: row.ProjectID, change: pr}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return proofs, nil
}

func (target deliveryRecoveryTarget) withOpenProof(proof recoveryOpenProof) deliveryRecoveryTarget {
	if proof.taskID != "" && target.worker.Branch == proof.change.Branch &&
		deref(target.worker.ProjectID) == deref(proof.projectID) {
		target.proofHead, target.proofAt = proof.change.HeadSHA, proof.change.HeadObservedAt
	}
	return target
}

func deliveryRecoveryUnavailableSkips(ctx context.Context, a *App, ref contract.RepoRef, projects []string, open deliveryRecoveryOpenList, workers []db.DeliveryCIWorkersRow, proofs map[string]recoveryOpenProof, cause string) ([]string, error) {
	var targets []deliveryRecoveryTarget
	terminal := map[string]bool{}
	for _, worker := range workers {
		if worker.State == "merged" || worker.Abandoned || open.target(ref, worker).withOpenProof(proofs[deliveryRecoveryHeadKey(worker)]).knownClosed() {
			terminal[deliveryRecoveryHeadKey(worker)] = true
		}
	}
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		targets, err = deliveryRecoveryBranchTargets(q, ref, projects, open, workers)
		if err != nil {
			return err
		}
		for _, w := range workers {
			if terminal[deliveryRecoveryHeadKey(w)] {
				continue
			}
			number, err := strconv.ParseInt(w.Number, 10, 64)
			if err == nil && open.supersededByClosure(number, recoveryBindingObservedAt(w)) {
				continue
			}
			targets = append(targets, open.target(ref, w))
		}
		for key, fact := range open.Exact {
			number, ok := strings.CutPrefix(key, fact.TaskID+":")
			if !ok || terminal[key] || !fact.Open || !slices.Contains(projects, fact.ProjectID) || slices.ContainsFunc(targets, func(target deliveryRecoveryTarget) bool {
				return deref(target.worker.TaskID) == fact.TaskID && target.worker.Number == number
			}) {
				continue
			}
			t, err := taskLoad(q, fact.TaskID)
			if errors.Is(err, errNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if (t.State == db.TaskStateInProgress || t.State == db.TaskStateWaiting) && deref(t.ProjectID) == fact.ProjectID {
				targets = append(targets, open.target(ref, db.DeliveryCIWorkersRow{
					TaskID: &fact.TaskID, ProjectID: t.ProjectID, Number: number, Branch: fact.Branch,
				}))
			}
		}
		// Scoped retained proof can identify waiting work even when the repository disappeared.
		for key, proof := range proofs {
			pr := proof.change
			if terminal[key] || open.supersededByClosure(pr.Number, pr.HeadObservedAt) {
				continue
			}
			number := strconv.FormatInt(pr.Number, 10)
			i := slices.IndexFunc(targets, func(target deliveryRecoveryTarget) bool {
				return deref(target.worker.TaskID) == proof.taskID && target.worker.Number == number
			})
			if i < 0 {
				i = len(targets)
				targets = append(targets, open.target(ref, db.DeliveryCIWorkersRow{
					TaskID: &proof.taskID, ProjectID: proof.projectID, Number: number, Branch: pr.Branch,
				}))
			}
			targets[i] = targets[i].withOpenProof(proof)
		}
		return nil
	})
	var taskIDs []string
	for _, target := range targets {
		taskID := deref(target.worker.TaskID)
		if !slices.Contains(taskIDs, taskID) {
			taskIDs = append(taskIDs, taskID)
		}
	}
	return taskIDs, errors.Join(err, writeDeliveryRecoverySkips(ctx, a, targets, cause))
}

func (open deliveryRecoveryOpenList) target(ref contract.RepoRef, w db.DeliveryCIWorkersRow) deliveryRecoveryTarget {
	target := deliveryRecoveryTarget{ref: ref, worker: w}
	for _, it := range open.Items {
		if strconv.FormatInt(it.Number, 10) == w.Number && deref(it.Branch) == w.Branch {
			target.listedHead, target.listedAt = deref(it.HeadSha), open.itemReadAt(it.Number)
			if openRecoveryDeliveryStage(it.Stage) {
				target.openAt = target.listedAt
			}
			target.activeHead = open.ActiveHeads[it.Number]
			break
		}
	}
	if exact := open.Exact[deliveryRecoveryHeadKey(w)]; exact.Branch == w.Branch && exact.Head != "" && !exact.ReadAt.Before(target.listedAt) {
		target.listedHead, target.listedAt = exact.Head, exact.ReadAt
		if exact.Open {
			target.openAt = exact.ReadAt
		}
	}
	closure := open.ClosedHeads[workerNumber(w.Number)]
	if !closure.At.IsZero() && !closure.At.Before(recoveryBindingObservedAt(w)) && !closure.At.Before(target.listedAt) {
		target.closedAt, target.openAt = closure.At, time.Time{}
		target.listedHead, target.listedAt = firstString(closure.Head, target.listedHead, w.Head), closure.At
	}
	return target
}

func (target deliveryRecoveryTarget) knownClosed() bool {
	bindingAt := recoveryBindingObservedAt(target.worker)
	return target.worker.State == "closed" && !target.openAt.After(bindingAt) && !target.proofAt.After(bindingAt)
}

func writeDeliveryRecoverySkips(ctx context.Context, a *App, targets []deliveryRecoveryTarget, cause string) error {
	var errs []error
	for _, target := range targets {
		if err := target.skipPass(ctx, a, "", cause); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
