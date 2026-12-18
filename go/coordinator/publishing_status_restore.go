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

func addRetainedTaskPublishingRecords(q *Request, task string, projects []string, last deliveryState, records map[string]cachedPublishingRecord, retainedSources map[string]string) error {
	rows, err := q.db().TaskPublishingStatusReceipts(q.ctx(), db.TaskPublishingStatusReceiptsParams{TaskID: task, ProjectIds: projects})
	if err != nil {
		return err
	}

	type candidate struct {
		cachedPublishingRecord
		value []byte
		at    time.Time
	}
	latest := make(map[string]candidate)
	for _, row := range rows {
		var body contract.PublishingHostRecord
		if json.Unmarshal(row.Value, &body) != nil || body.Number <= 0 || !validCommitSHA(body.HeadSha) {
			continue
		}
		observedAt, stageAt := retainedPublishingTimes(body.Result, row)
		rec := publishingRecordToContract(&body, stageAt.UTC().Format(time.RFC3339))
		// A later replay can mark an admitted receipt superseded. Keep it only as
		// a link to a newer verified provider head. First-seen historical receipts
		// have no ordinary audit row and never reach this path.
		if row.Superseded && observedPublishing(last, rec, observedAt).head == "" {
			continue
		}
		key := publishingRecordKey(rec.ProjectId, rec)
		if warm, exists := records[key]; exists && (deref(warm.SourceExecutionId) != "" ||
			warm.AutoMergeEnabled == nil || *warm.AutoMergeEnabled || warm.observedAt.IsZero()) {
			continue
		}
		if prior, known := latest[key]; known && (observedAt.Before(prior.observedAt) ||
			observedAt.Equal(prior.observedAt) && !row.At.After(prior.at)) {
			continue
		}
		latest[key] = candidate{
			cachedPublishingRecord: cachedPublishingRecord{PublishingRecord: rec, observedAt: observedAt},
			at:                     row.At,
			value:                  row.Value,
		}
	}
	for key, entry := range latest {
		superseded, err := publishingReceiptSupersededInHistory(q, entry.PublishingRecord, entry.value, entry.observedAt)
		if err != nil {
			return err
		}
		if superseded {
			continue
		}
		record := entry.cachedPublishingRecord
		warm, hasWarm := records[key]
		if (hasWarm || isTrue(record.AutoMergeEnabled)) && deref(record.Branch) != "" {
			since := record.observedAt
			if since.IsZero() {
				since = entry.at
			}
			record, err = retainedTaskMergeCancellation(q, task, record, since, warm.observedAt)
			if err != nil {
				return err
			}
		}
		if hasWarm {
			// A cache entry lacking the source can borrow the task link only
			// from its own verified cancellation. Leave the record itself intact.
			if deref(record.SourceExecutionId) == "" && sameTaskPublishingCancellation(warm, record) {
				retainedSources[key] = deref(entry.SourceExecutionId)
			}
			continue
		}
		if deref(record.SourceExecutionId) == "" {
			retainedSources[key] = deref(entry.SourceExecutionId)
		}
		records[key] = record
	}
	return nil
}

func retainedPublishingTimes(result json.RawMessage, row db.TaskPublishingStatusReceiptsRow) (observedAt, stageAt time.Time) {
	observedAt, stageAt = publishingObservationTime(result), row.At
	if row.Field == "publish_draft" {
		if row.TimeUnknown || observedAt.After(row.At) {
			return time.Time{}, stageAt
		}
		if !observedAt.IsZero() {
			stageAt = observedAt
		}
	} else if observedAt.After(row.At) {
		observedAt = row.At
	}
	return observedAt, stageAt
}

func sameTaskPublishingCancellation(warm, retained cachedPublishingRecord) bool {
	return warm.observedAt.Equal(retained.observedAt) && warm.Stage == retained.Stage &&
		deref(warm.Branch) == deref(retained.Branch) && deref(warm.BaseBranch) == deref(retained.BaseBranch) &&
		deref(warm.HeadSha) == deref(retained.HeadSha)
}

// A confirmed cancellation of the selected queued head can clear the cold
// display or supply the warm display's task link. A warm link needs its own receipt.
func retainedTaskMergeCancellation(q *Request, task string, queued cachedPublishingRecord, since, cachedAt time.Time) (cachedPublishingRecord, error) {
	rows, err := q.db().TaskPublishingStatusCancelReceipts(q.ctx(), db.TaskPublishingStatusCancelReceiptsParams{
		ProjectID: queued.ProjectId, Repo: queued.Repo, ChangeNumber: strconv.FormatInt(queued.Number, 10),
		AfterAt: tsOf(&since), Provider: string(queued.Provider), Host: queued.Host, Branch: deref(queued.Branch),
		BaseBranch: deref(queued.BaseBranch), Head: deref(queued.HeadSha), TaskID: task,
	})
	if err != nil {
		return queued, err
	}
	latest := queued
	for _, row := range rows {
		var body contract.PublishingHostRecord
		if json.Unmarshal(row.Value, &body) != nil {
			continue
		}
		observedAt := publishingObservationTime(body.Result)
		if !observedAt.After(since) || !observedAt.After(latest.observedAt) || observedAt.After(row.At) ||
			!cachedAt.IsZero() && !observedAt.Equal(cachedAt) {
			continue
		}
		rec := publishingRecordToContract(&body, row.At.UTC().Format(time.RFC3339))
		if rec.AutoMergeEnabled == nil || *rec.AutoMergeEnabled {
			continue
		}
		latest = cachedPublishingRecord{PublishingRecord: rec, observedAt: observedAt}
	}
	return latest, nil
}
