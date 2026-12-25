package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Task-scoped reads can rebuild display records from retained receipts after a
// coordinator restart. They never repopulate the cache used by publishing mutations.
func publishingStatusRecords(q *Request, r *contract.PublishingStatusRequest, allowed map[string]bool, last deliveryState) ([]contract.PublishingRecord, map[string]time.Time, map[string]string, error) {
	records := make(map[string]cachedPublishingRecord)
	retainedSources := make(map[string]string)
	pubMu.Lock()
	for _, rec := range pubRecords {
		if allowed[rec.ProjectId] {
			records[publishingRecordKey(rec.ProjectId, rec.PublishingRecord)] = rec
		}
	}
	pubMu.Unlock()

	if q.tx != nil && deref(r.TaskId) != "" && len(allowed) > 0 {
		if err := addRetainedTaskPublishingRecords(q, *r.TaskId, slices.Collect(maps.Keys(allowed)), last, records, retainedSources); err != nil {
			return nil, nil, nil, err
		}
	}
	if q.tx != nil {
		if err := settleMergedPublishingRecords(q, records); err != nil {
			return nil, nil, nil, err
		}
	}
	recs := make([]contract.PublishingRecord, 0, len(records))
	observed := make(map[string]time.Time, len(records))
	for _, rec := range records {
		if !allowed[rec.ProjectId] {
			continue
		}
		if deref(r.RepoId) != "" && deref(rec.RepoId) != *r.RepoId && !strings.EqualFold(rec.Repo, *r.RepoId) {
			continue
		}
		if deref(r.Branch) != "" && deref(rec.Branch) != *r.Branch {
			continue
		}
		recs = append(recs, rec.PublishingRecord)
		observed[publishingRecordKey(rec.ProjectId, rec.PublishingRecord)] = rec.observedAt
	}
	return recs, observed, retainedSources, nil
}

// settleMergedPublishingRecords marks as merged each record whose merge Delivery retained. A receipt says what
// held when it was written, and the closed list that could correct it holds only the latest requests; a merged
// request never opens again, so a retained merge of the same URL settles the record for good.
func settleMergedPublishingRecords(q *Request, records map[string]cachedPublishingRecord) error {
	var p db.PublishingMergedChangesParams
	for _, rec := range records {
		if rec.Stage != string(contract.DeliveryStageMerged) && rec.Url != "" {
			p.Numbers, p.Urls, p.ProjectIds = append(p.Numbers, rec.Number), append(p.Urls, rec.Url), append(p.ProjectIds, rec.ProjectId)
		}
	}
	if len(p.Urls) == 0 {
		return nil
	}
	rows, err := q.db().PublishingMergedChanges(q.ctx(), p)
	if err != nil {
		return err
	}
	merged := make(map[string]db.PublishingMergedChangesRow, len(rows))
	for _, row := range rows {
		merged[row.Url] = row
	}
	for key, rec := range records {
		row, ok := merged[rec.Url]
		if !ok || rec.Stage == string(contract.DeliveryStageMerged) {
			continue
		}
		rec.Stage, rec.State = string(contract.DeliveryStageMerged), ptr("MERGED")
		rec.Since, rec.Merged = row.MergedAt, ptr(row.MergedAt)
		rec.IsDraft, rec.AutoMergeEnabled, rec.MergeMethod = nil, nil, nil
		if validCommitSHA(row.HeadSha) {
			rec.HeadSha = ptr(row.HeadSha)
		}
		records[key] = rec
	}
	return nil
}

// settleCachedPublishingRecords is settleMergedPublishingRecords for the cache, which the tasks' delivery stage reads.
func settleCachedPublishingRecords(q *Request) error {
	pubMu.Lock()
	records := maps.Clone(pubRecords)
	pubMu.Unlock()
	if err := settleMergedPublishingRecords(q, records); err != nil {
		return err
	}
	pubMu.Lock()
	defer pubMu.Unlock()
	for key, rec := range records {
		// A receipt that arrived during the read stands.
		if now, ok := pubRecords[key]; ok && now.observedAt.Equal(rec.observedAt) && now.Stage != rec.Stage {
			pubRecords[key] = rec
		}
	}
	return nil
}

func addRetainedTaskPublishingRecords(q *Request, task string, projects []string, last deliveryState, records map[string]cachedPublishingRecord, retainedSources map[string]string) error {
	rows, err := q.db().TaskPublishingStatusReceipts(q.ctx(), db.TaskPublishingStatusReceiptsParams{TaskID: task, ProjectIds: projects})
	if err != nil {
		return err
	}

	latest := make(map[string]retainedPublishingEntry)
	for _, row := range rows {
		entry, ok := decodeRetainedPublishingEntry(row.Value, row.Field, row.At, row.TimeUnknown, row.Superseded)
		if !ok || !entry.eligible(last) {
			continue
		}
		key := publishingRecordKey(entry.ProjectId, entry.PublishingRecord)
		if warm, exists := records[key]; exists && (deref(warm.SourceExecutionId) != "" ||
			warm.AutoMergeEnabled == nil || *warm.AutoMergeEnabled || warm.observedAt.IsZero()) {
			continue
		}
		if prior, known := latest[key]; !known || entry.laterThan(prior) {
			latest[key] = entry
		}
	}
	keys := make([]string, 0, len(latest))
	bindings := make([]retainedPublishingBinding, 0, len(latest))
	for key, entry := range latest {
		keys = append(keys, key)
		bindings = append(bindings, retainedPublishingBinding{task: task, entry: entry, cachedAt: records[key].observedAt})
	}
	effective, err := effectiveRetainedPublishingRecords(q, bindings)
	if err != nil {
		return err
	}
	for i, record := range effective {
		if record == nil {
			continue
		}
		key, entry := keys[i], bindings[i].entry
		if warm, hasWarm := records[key]; hasWarm {
			// A cache entry lacking the source can borrow the task link only
			// from its own verified cancellation. Leave the record itself intact.
			if deref(record.SourceExecutionId) == "" && sameTaskPublishingCancellation(warm, *record) {
				retainedSources[key] = deref(entry.SourceExecutionId)
			}
			continue
		}
		if deref(record.SourceExecutionId) == "" {
			retainedSources[key] = deref(entry.SourceExecutionId)
		}
		records[key] = *record
	}
	return nil
}

func retainedPublishingTimes(result json.RawMessage, field string, at time.Time, timeUnknown bool) (observedAt, stageAt time.Time) {
	observedAt, stageAt = publishingObservationTime(result), at
	if field == "publish_draft" {
		if timeUnknown || observedAt.After(at) {
			return time.Time{}, stageAt
		}
		if !observedAt.IsZero() {
			stageAt = observedAt
		}
	} else if observedAt.After(at) {
		observedAt = at
	}
	return observedAt, stageAt
}

func sameTaskPublishingCancellation(warm, retained cachedPublishingRecord) bool {
	return warm.observedAt.Equal(retained.observedAt) && warm.Stage == retained.Stage &&
		deref(warm.Branch) == deref(retained.Branch) && deref(warm.BaseBranch) == deref(retained.BaseBranch) &&
		deref(warm.HeadSha) == deref(retained.HeadSha)
}

type retainedPublishingEntry struct {
	cachedPublishingRecord
	at         time.Time
	superseded bool
}

func decodeRetainedPublishingEntry(value []byte, field string, at time.Time, timeUnknown, superseded bool) (retainedPublishingEntry, bool) {
	var body contract.PublishingHostRecord
	if json.Unmarshal(value, &body) != nil || body.Number <= 0 || !validCommitSHA(body.HeadSha) {
		return retainedPublishingEntry{}, false
	}
	observedAt, stageAt := retainedPublishingTimes(body.Result, field, at, timeUnknown)
	rec := publishingRecordToContract(&body, stageAt.UTC().Format(time.RFC3339))
	return retainedPublishingEntry{
		cachedPublishingRecord: cachedPublishingRecord{PublishingRecord: rec, observedAt: observedAt},
		at:                     at, superseded: superseded,
	}, true
}

// A superseded replay may still link a task to a newer verified provider head.
func (e retainedPublishingEntry) eligible(last deliveryState) bool {
	return !e.superseded || observedPublishing(last, e.PublishingRecord, e.observedAt).head != ""
}

func (e retainedPublishingEntry) laterThan(prior retainedPublishingEntry) bool {
	return e.observedAt.After(prior.observedAt) || e.observedAt.Equal(prior.observedAt) && e.at.After(prior.at)
}

type retainedPublishingBinding struct {
	task     string
	entry    retainedPublishingEntry
	cachedAt time.Time
}

type retainedPublishingHistoryKey struct {
	ProjectID   string     `json:"project_id"`
	Provider    string     `json:"provider"`
	Host        string     `json:"host"`
	Repo        string     `json:"repo"`
	Number      string     `json:"number"`
	Branch      string     `json:"branch"`
	BaseBranch  string     `json:"base_branch"`
	Head        string     `json:"head"`
	TaskID      string     `json:"task_id"`
	Since       *time.Time `json:"since"`
	CancelSince *time.Time `json:"cancel_since"`
}

func effectiveRetainedPublishingRecords(q *Request, bindings []retainedPublishingBinding) ([]*cachedPublishingRecord, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	keys := make([]retainedPublishingHistoryKey, len(bindings))
	effective := make([]*cachedPublishingRecord, len(bindings))
	for i, binding := range bindings {
		e := binding.entry
		k := retainedPublishingHistoryKey{
			ProjectID: e.ProjectId, Provider: string(e.Provider), Host: e.Host, Repo: e.Repo,
			Number: strconv.FormatInt(e.Number, 10), Branch: deref(e.Branch), BaseBranch: deref(e.BaseBranch),
			Head: deref(e.HeadSha), TaskID: binding.task,
		}
		if !e.observedAt.IsZero() {
			k.Since = &e.observedAt
		}
		if (!binding.cachedAt.IsZero() || isTrue(e.AutoMergeEnabled)) && k.Branch != "" {
			k.CancelSince = k.Since
			if k.CancelSince == nil {
				k.CancelSince = &e.at
			}
		}
		keys[i], effective[i] = k, &e.cachedPublishingRecord
	}
	rows, err := q.db().RetainedPublishingDisplayHistory(q.ctx(), jsonBytes(keys))
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		i := int(row.Candidate) - 1
		if effective[i] == nil {
			continue
		}
		e := bindings[i].entry
		if row.Field != "cancel_merge_request" {
			if retainedPublicationFenced(e.observedAt, row.Field, row.Value, row.At.Time, row.TimeUnknown) {
				effective[i] = nil
			}
			continue
		}
		cancelled, ok := retainedPublishingCancellation(row.Value, row.At.Time, *keys[i].CancelSince, effective[i].observedAt, bindings[i].cachedAt)
		if ok {
			effective[i] = &cancelled
		}
	}
	return effective, nil
}

func retainedPublicationFenced(since time.Time, field string, value []byte, at time.Time, timeUnknown bool) bool {
	if field == "retirement" || since.IsZero() {
		return true
	}
	var body contract.PublishingHostRecord
	if json.Unmarshal(value, &body) != nil {
		return true
	}
	observedAt := publishingObservationTime(body.Result)
	if timeUnknown || observedAt.After(at) || observedAt.IsZero() {
		observedAt = at
	}
	return !observedAt.Before(since)
}

// Accept a cancellation only for its selected queued head, with its own source time.
func retainedPublishingCancellation(value []byte, at, since, latest, cachedAt time.Time) (cachedPublishingRecord, bool) {
	var body contract.PublishingHostRecord
	if json.Unmarshal(value, &body) != nil {
		return cachedPublishingRecord{}, false
	}
	observedAt := publishingObservationTime(body.Result)
	if !observedAt.After(since) || !observedAt.After(latest) || observedAt.After(at) ||
		!cachedAt.IsZero() && !observedAt.Equal(cachedAt) {
		return cachedPublishingRecord{}, false
	}
	rec := publishingRecordToContract(&body, at.UTC().Format(time.RFC3339))
	if rec.AutoMergeEnabled == nil || *rec.AutoMergeEnabled {
		return cachedPublishingRecord{}, false
	}
	return cachedPublishingRecord{PublishingRecord: rec, observedAt: observedAt}, true
}
