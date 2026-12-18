package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

type coldLinkedPublishingIdentity struct {
	ProjectID string    `json:"project_id"`
	ForgeHost string    `json:"forge_host"`
	Repo      string    `json:"repo"`
	Number    int64     `json:"number"`
	AfterAt   time.Time `json:"after_at"`
}

func (a *App) coldLinkedPublishingChanges(ctx context.Context, previous, next deliveryState, changed, warm map[string]bool) (map[string]bool, error) {
	keys := coldLinkedPublishingIdentities(previous, next, changed, warm)
	if len(keys) == 0 {
		return nil, nil
	}
	var out map[string]bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().ColdLinkedPublishingReceiptSeeds(q.ctx(), jsonBytes(keys))
		if err != nil {
			return err
		}
		out, err = coldLinkedEffectivePublishingChanges(q, previous, next, rows)
		return err
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func coldLinkedEffectivePublishingChanges(q *Request, previous, next deliveryState, rows []db.ColdLinkedPublishingReceiptSeedsRow) (map[string]bool, error) {
	type taskChange struct{ task, request string }
	type pair [2]*retainedPublishingBinding
	selected := map[taskChange]pair{}
	snapshots := [2]deliveryState{previous, next}
	for _, row := range rows {
		entry, ok := decodeRetainedPublishingEntry(row.Value, row.Field, row.At, row.TimeUnknown, row.Superseded)
		if !ok {
			continue
		}
		key := taskChange{task: row.TaskID, request: publishingRecordKey(entry.ProjectId, entry.PublishingRecord)}
		p := selected[key]
		binding := &retainedPublishingBinding{task: row.TaskID, entry: entry}
		for side, snapshot := range snapshots {
			if entry.eligible(snapshot) && (p[side] == nil || entry.laterThan(p[side].entry)) {
				p[side] = binding
			}
		}
		selected[key] = p
	}
	bindings := make([]retainedPublishingBinding, 0, len(selected))
	positions := map[*retainedPublishingBinding]int{}
	scopes := map[string]map[string]bool{}
	for _, p := range selected {
		for _, binding := range p {
			if binding == nil {
				continue
			}
			if _, known := positions[binding]; !known {
				positions[binding] = len(bindings)
				bindings = append(bindings, *binding)
			}
			entry := binding.entry
			repo := publishingRepositoryKey(entry.PublishingRecord)
			if scopes[repo] == nil {
				scopes[repo] = map[string]bool{}
			}
			scopes[repo][entry.ProjectId] = true
		}
	}
	effective, err := effectiveRetainedPublishingRecords(q, bindings)
	if err != nil || len(effective) == 0 {
		return nil, err
	}
	resolve := func(binding *retainedPublishingBinding) *cachedPublishingRecord {
		if binding == nil {
			return nil
		}
		return effective[positions[binding]]
	}
	beforeItems := publishingDeliveryItemsByRequest(previous, scopes)
	afterItems := publishingDeliveryItemsByRequest(next, scopes)
	out := map[string]bool{}
	for _, pair := range selected {
		before, after := resolve(pair[0]), resolve(pair[1])
		if before == nil && after == nil {
			continue
		}
		if before == nil {
			out[after.ProjectId] = true
			continue
		}
		project := before.ProjectId
		if !out[project] && (after == nil ||
			linkedPublishingDisplay(previous, before, beforeItems) != linkedPublishingDisplay(next, after, afterItems)) {
			out[project] = true
		}
	}
	return out, nil
}

type publishingDeliveryItems struct {
	items   []contract.DeliveryItem
	sources []string
}

func publishingDeliveryItemsByRequest(last deliveryState, scopes map[string]map[string]bool) map[string]publishingDeliveryItems {
	byRequest := map[string]publishingDeliveryItems{}
	for repo, projects := range scopes {
		r := last.repos[repo]
		if r == nil {
			continue
		}
		for _, project := range r.projects {
			if !projects[project] {
				continue
			}
			for _, item := range r.items {
				source := item.ProjectId
				item.ProjectId = project
				key := pubItemKey(project, deref(item.Provider), deref(item.Host), item.Repo, item.Number)
				rows := byRequest[key]
				rows.items = append(rows.items, item)
				rows.sources = append(rows.sources, source)
				byRequest[key] = rows
			}
		}
	}
	return byRequest
}

type linkedPublishingDisplayStatus struct {
	stage          contract.DeliveryStage
	head, mergedAt string
}

func linkedPublishingDisplay(last deliveryState, effective *cachedPublishingRecord, ordinary map[string]publishingDeliveryItems) linkedPublishingDisplayStatus {
	rec := effective.PublishingRecord
	base := ordinary[pubItemKey(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number)]
	// The overlay mutates its input; other tasks can share these base rows.
	display := overlayPublishingRecords(last, slices.Clone(base.items), base.sources, []contract.PublishingRecord{rec},
		map[string]time.Time{publishingRecordKey(rec.ProjectId, rec): effective.observedAt})[0]
	return linkedPublishingDisplayStatus{stage: display.Stage, head: deref(display.HeadSha), mergedAt: deref(display.Merged)}
}

func coldLinkedPublishingIdentities(previous, next deliveryState, changed, warm map[string]bool) []coldLinkedPublishingIdentity {
	var keys []coldLinkedPublishingIdentity
	for repository, current := range next.repos {
		ref, gitlab := strings.CutPrefix(repository, "gitlab:")
		host, slug, valid := strings.Cut(ref, "/")
		if !gitlab || !valid {
			continue
		}
		prior := previous.repos[repository]
		linked := map[string]bool{}
		for _, repo := range []*deliveryRepo{prior, current} {
			if repo == nil {
				continue
			}
			for id := range repo.ci.LinkedHeads {
				linked[id] = true
			}
			for id := range repo.ci.LinkedClosed {
				linked[id] = true
			}
		}
		for id := range linked {
			i := strings.LastIndexByte(id, '|')
			if i <= 0 {
				continue
			}
			project, number := id[:i], id[i+1:]
			if changed[project] || !slices.Contains(current.projects, project) {
				continue
			}
			n, err := strconv.ParseInt(number, 10, 64)
			if err != nil || n <= 0 || strconv.FormatInt(n, 10) != number {
				continue
			}
			rec := contract.PublishingRecord{Provider: contract.PublishingProviderGitlab, Host: host, Repo: slug, Number: n}
			if warm[publishingRecordKey(project, rec)] {
				continue
			}
			at, possible := coldPublishingChangeCutoff(prior, current, project, n)
			if possible {
				keys = append(keys, coldLinkedPublishingIdentity{ProjectID: project, ForgeHost: host, Repo: slug, Number: n, AfterAt: at})
			}
		}
	}
	return keys
}

// An observation's effect can change only at one of its request start times.
// Ignore pairs with no possible change. Older receipt seeds matter only if a
// receipt or cancellation for this identity crosses the first differing time.
func coldPublishingChangeCutoff(prior, current *deliveryRepo, project string, number int64) (time.Time, bool) {
	var starts []time.Time
	id := fmt.Sprintf("%s|%d", project, number)
	for _, repo := range []*deliveryRepo{prior, current} {
		if repo == nil || repo.problem != "" {
			continue
		}
		ci := repo.ci
		starts = append(starts, ci.LinkedHeads[id].StartedAt)
		if closed := ci.LinkedClosed[id]; closed.Project == project {
			starts = append(starts, closed.StartedAt)
		}
		if ci.ReadProject == project {
			if _, ok := ci.OpenHeads[number]; ok {
				starts = append(starts, ci.OpenListStartedAt)
			}
			_, merged := ci.MergedHeads[number]
			_, closed := ci.ClosedUnmerged[number]
			if merged || closed {
				starts = append(starts, ci.ClosedListStartedAt)
			}
		}
	}
	starts = slices.DeleteFunc(starts, time.Time.IsZero)
	if len(starts) == 0 {
		return time.Time{}, false
	}
	slices.SortFunc(starts, time.Time.Compare)
	differs := func(at time.Time) bool {
		return !samePublishingObservation(
			publishingObservationAt(prior, project, number, at),
			publishingObservationAt(current, project, number, at),
		)
	}
	if differs(starts[0].Add(-time.Nanosecond)) {
		return time.Time{}, true
	}
	for _, at := range starts {
		if differs(at) {
			return at, true
		}
	}
	return time.Time{}, false
}
