package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	eventArchiveThreshold = 8 * 1024
	// PDS18 runs the central coordinator and Garage. The coordinator's
	// FLEET_HOST_ID is a dispatch default and can name a different machine.
	coordinatorEventStoreID = "pds18"
)

func eventArchiveKey(digest string) string { return "event-payload/sha256/" + digest }

type eventArchive struct {
	store StoreRow
	s3    *S3
}

func (a eventArchive) read(ctx context.Context, digest string) ([]byte, error) {
	r, err := a.s3.get(ctx, a.store.Bucket, eventArchiveKey(digest), nil)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if payloadSHA(body) != digest || !json.Valid(body) {
		return nil, errors.New("event archive payload failed verification")
	}
	return body, nil
}

func (a eventArchive) put(ctx context.Context, digest string, body []byte) error {
	path := a.s3.path(a.store.Bucket, eventArchiveKey(digest))
	return drain(a.s3.sendContext(ctx, "PUT", path, nil, ctype("application/json"), body))
}

type eventArchiveReader struct {
	q      *Request
	stores map[string]eventArchive
}

// archive resolves a store on the request transaction before a download starts.
func (r *eventArchiveReader) archive(id string) (eventArchive, error) {
	if a, found := r.stores[id]; found {
		return a, nil
	}
	stores, err := storeListAll(withTx(r.q), r.q.app)
	if err != nil {
		return eventArchive{}, err
	}
	for _, s := range stores {
		if s.ID != id {
			continue
		}
		a, err := openEventArchive(s)
		if err != nil {
			return eventArchive{}, err
		}
		r.stores[id] = a
		return a, nil
	}
	return eventArchive{}, errors.New("event archive store is unavailable")
}

func openEventArchive(s StoreRow) (eventArchive, error) {
	client, err := s3For(&s, s.LocalEndpoint != nil && s.ID == coordinatorEventStoreID)
	return eventArchive{store: s, s3: client}, err
}

// The normalized transcript is the existing PostgreSQL read model for pagination,
// search and handoffs. Only fields read by SQL remain online after archival.
func eventArchiveSummary(kind string, raw []byte) []byte {
	var p rawObject
	if json.Unmarshal(raw, &p) != nil {
		return raw
	}
	d := p.object("data")
	pick := func(src rawObject, keys ...string) rawObject {
		dst := rawObject{}
		for _, k := range keys {
			if v, ok := src[k]; ok {
				dst[k] = v
			}
		}
		return dst
	}
	data := pick(d, "model", "type", "duration_api_ms")
	if normalized := d.object("fleetNormalized"); normalized != nil {
		n := pick(normalized, "blocks", "closes", "deltaOf", "opens", "lifecycle", "nativeUsage")
		if message := normalized.object("message"); message != nil {
			n["message"] = jsonBytes(pick(message, "id", "usage"))
		}
		if native := normalized.object("native"); native != nil && native.has("duration_api_ms") {
			n["native"] = jsonBytes(pick(native, "duration_api_ms"))
		}
		data["fleetNormalized"] = jsonBytes(n)
	}
	switch kind {
	case "item.completed":
		if item := d.object("item"); item != nil {
			i := pick(item, "type", "id", "server", "tool", "status")
			// Legacy draft recovery verifies the original request from this field.
			if item.text("tool") == "publish_draft" && (item.text("server") == "project-publishing" || item.text("server") == "project-forge") {
				i["error"] = jsonBytes(pick(item.object("error"), "message"))
				i["arguments"] = jsonBytes(pick(item.object("arguments"), "requestId", "expectedHeadSha", "title", "body"))
			}
			data["item"] = jsonBytes(i)
		}
	case "limit_reading":
		for k, v := range pick(d, "readings", "source", "quotaIdentityFingerprint") {
			data[k] = v
		}
		if account := d.object("native").object("result")["accountId"]; account != nil {
			data["native"] = jsonBytes(rawObject{"result": jsonBytes(rawObject{"accountId": account})})
		}
	}
	out := pick(p, "text", "sentBy", "attachments")
	out["data"] = jsonBytes(data)
	return jsonBytes(out)
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		// Each run reads past the quota and usage rows of the last 72 hours, about 100,000. No reader waits for its
		// result. 64 rows every 10 seconds are 23,040 an hour, about twice the busiest hours measured (2026-12-27: 11,800).
		every(ctx, "payload-storage", 10*time.Second, func(ctx context.Context) error {
			return payloadStoragePass(ctx, a)
		})
	})
}

type payloadStorageTime time.Duration

func (t *payloadStorageTime) start() func() {
	start := time.Now()
	return func() { *t += payloadStorageTime(time.Since(start)) }
}

func (t payloadStorageTime) set(span *obs.Span, name string) {
	if t > 0 {
		span.Set("fleet.payload_storage."+name+"_us", strconv.FormatInt(time.Duration(t).Microseconds(), 10))
	}
}

type payloadStorageTimingKey struct{}
type payloadStorageTiming struct {
	write, contentPut, text, event, lookup, put, verify, archiveLock payloadStorageTime
	admission, executionLock, archiveWait, sqlWork                   payloadStorageWriteStage
	settlement, endHooks, backoff                                    payloadStorageWriteStage
	attempts, begun, committed, retries                              int
}

type payloadStorageWriteStage struct{ total, max payloadStorageTime }

func (s *payloadStorageWriteStage) add(elapsed time.Duration) {
	s.total += payloadStorageTime(elapsed)
	s.max = max(s.max, payloadStorageTime(elapsed))
}

func (t *payloadStorageTiming) writeTx(ctx context.Context, store *Store, locks []string, fn func(*Request) error) error {
	tx := storeWriteTiming{lockObserver: &store.lockObserver}
	ctx = withWriteOperation(ctx, obs.PayloadStoragePass)
	ctx = context.WithValue(ctx, storeWriteTimingKey{}, &tx)
	text, contentPut, verify, archiveLock := t.text, t.contentPut, t.verify, t.archiveLock
	done := t.write.start()
	err := store.Write(ctx, nil, locks, fn)
	done()
	archiveWait := t.archiveLock - archiveLock
	// Store work already excludes the initial advisory lock. The content insert is inside text compaction.
	sqlWork := payloadStorageTime(tx.writeWork) - (t.text - text) + (t.contentPut - contentPut) - (t.verify - verify) - archiveWait
	t.admission.add(tx.writeAdmission)
	t.executionLock.add(tx.writeLock)
	t.archiveWait.add(time.Duration(archiveWait))
	t.sqlWork.add(time.Duration(sqlWork))
	t.settlement.add(tx.writeSettlement)
	t.endHooks.add(tx.endHooks)
	t.backoff.add(tx.writeBackoff)
	t.attempts += tx.writeAttempts
	t.begun += tx.writeBegun
	t.committed += tx.writeCommitted
	t.retries += tx.writeRetries
	for _, observation := range tx.lockObservations {
		observation.record(ctx)
	}
	return err
}

func (t *payloadStorageTiming) recordWriteStages(span *obs.Span) {
	if t.attempts == 0 {
		return
	}
	for _, field := range []struct {
		name  string
		stage payloadStorageWriteStage
	}{
		{"admission", t.admission}, {"execution_lock", t.executionLock}, {"archive_lock", t.archiveWait},
		{"sql_work", t.sqlWork}, {"settlement", t.settlement}, {"end_hooks", t.endHooks}, {"backoff", t.backoff},
	} {
		field.stage.total.set(span, "write_"+field.name)
		field.stage.max.set(span, "write_"+field.name+"_max")
	}
	span.Set("fleet.payload_storage.write_attempts", strconv.Itoa(t.attempts))
	span.Set("fleet.payload_storage.write_begun", strconv.Itoa(t.begun))
	span.Set("fleet.payload_storage.write_committed", strconv.Itoa(t.committed))
	span.Set("fleet.payload_storage.write_retries", strconv.Itoa(t.retries))
}

func payloadStoragePass(ctx context.Context, a *App) error {
	var cmds []db.Command
	var events []db.Event
	var commandQuery payloadStorageTime
	var eventQueries [2]payloadStorageTime
	readCtx, pending := obs.Start(ctx, "payload-storage.pending", obs.KindCheck)
	err := a.store.Read(readCtx, nil, func(q *Request) error {
		var err error
		done := commandQuery.start()
		cmds, err = q.db().PayloadCommandsPending(q.ctx(), 64)
		done()
		if err != nil {
			return err
		}
		for i, textOnly := range []bool{true, false} {
			done := eventQueries[i].start()
			rows, err := q.db().PayloadEventsPending(q.ctx(), db.PayloadEventsPendingParams{TextOnly: textOnly, BatchSize: 64})
			done()
			if err != nil {
				return err
			}
			events = append(events, rows...)
		}
		return nil
	})
	commandQuery.set(pending, "command_query")
	eventQueries[0].set(pending, "text_event_query")
	eventQueries[1].set(pending, "other_event_query")
	if err == nil {
		pending.Set("fleet.payload_storage.commands", strconv.Itoa(len(cmds)))
		pending.Set("fleet.payload_storage.events", strconv.Itoa(len(events)))
	}
	pending.End(err)
	if err != nil {
		return err
	}
	if len(cmds) == 0 && len(events) == 0 {
		return nil
	}
	processCtx, process := obs.Start(ctx, "payload-storage.process", obs.KindCheck)
	var timing payloadStorageTiming
	processCtx = context.WithValue(processCtx, payloadStorageTimingKey{}, &timing)
	err = processStoredPayloads(processCtx, a, cmds, events, &timing)
	// Store writes include text compaction and in-transaction Garage verification.
	// The content insert inside text compaction belongs to the Store write time.
	(timing.write - timing.text + timing.contentPut - timing.verify).set(process, "transaction")
	(timing.text - timing.contentPut + timing.event).set(process, "compaction")
	timing.lookup.set(process, "store_lookup")
	timing.put.set(process, "archive_put")
	timing.verify.set(process, "archive_verify")
	timing.recordWriteStages(process)
	process.End(err)
	return err
}

func processStoredPayloads(ctx context.Context, a *App, cmds []db.Command, events []db.Event, timing *payloadStorageTiming) error {
	for _, c := range cmds {
		err := timing.writeTx(ctx, a.store, nil, func(q *Request) error {
			done := timing.text.start()
			payload, refs, err := compactTextPayload(q, c.Kind, true, c.ProjectID, c.ExecutionID, c.Payload)
			done()
			if err != nil {
				return err
			}
			return q.db().PayloadCommandCompact(q.ctx(), db.PayloadCommandCompactParams{
				ID: c.ID, ProjectID: c.ProjectID, SessionID: c.SessionID, Original: c.Payload, Payload: payload, Refs: refs,
			})
		})
		if err != nil {
			return err
		}
	}
	var destination *eventArchive
	var archiveErr error
	for _, e := range events {
		kind := deref(e.Type)
		needsArchive := kind == "limit_reading" || kind == "usage.observation" ||
			kind == "item.completed" && len(e.Payload) > eventArchiveThreshold
		if needsArchive && destination == nil {
			if archiveErr != nil {
				continue
			}
			var stores []StoreRow
			done := timing.lookup.start()
			stores, archiveErr = storeList(ctx, a)
			done()
			if archiveErr == nil {
				archiveErr = errors.New("coordinator Garage store is unavailable")
				for _, s := range stores {
					if s.LocalEndpoint != nil && s.ID == coordinatorEventStoreID {
						archive, err := openEventArchive(s)
						archiveErr = err
						if err == nil {
							destination = &archive
						}
						break
					}
				}
			}
			if archiveErr != nil {
				continue
			}
		}
		var dest *eventArchive
		if needsArchive {
			dest = destination
		}
		if err := compactStoredEvent(ctx, a, e, dest, timing); err != nil {
			return fmt.Errorf("compact %s payload: %w", kind, err)
		}
	}
	return archiveErr
}

func compactStoredEvent(ctx context.Context, a *App, e db.Event, archive *eventArchive, timing *payloadStorageTiming) error {
	prepared := timing.event.start()
	kind := deref(e.Type)
	p := db.PayloadEventCompactParams{
		ID: e.ID, ProjectID: e.ProjectID, SessionID: e.SessionID,
		Original: e.Payload, Payload: e.Payload, Digest: frameHash(eventFrameOf(e).value()),
	}
	if archive != nil {
		digest := payloadSHA(e.Payload)
		prepared()
		// The source row remains committed until the upload can be read back.
		put := timing.put.start()
		err := archive.put(ctx, digest, e.Payload)
		put()
		if err != nil {
			return err
		}
		prepared = timing.event.start()
		p.ArchiveStore, p.ArchiveSha256 = &archive.store.ID, &digest
		p.Payload = eventArchiveSummary(kind, e.Payload)
	}
	lock := []string(nil)
	if e.ExecutionID != nil {
		lock = []string{"execution:" + *e.ExecutionID}
	}
	prepared()
	return timing.writeTx(ctx, a.store, lock, func(q *Request) error {
		if compactEventKind(kind) {
			var err error
			done := timing.text.start()
			p.Payload, p.Refs, err = compactTextPayload(q, kind, false, e.ProjectID, e.ExecutionID, e.Payload)
			done()
			if err != nil {
				return err
			}
		}
		n, err := q.db().PayloadEventCompact(q.ctx(), p)
		if err != nil || n == 0 {
			return err
		}
		if archive != nil {
			done := timing.archiveLock.start()
			err := objectLock(q.ctx(), q.tx, archive.store.ID, eventArchiveKey(*p.ArchiveSha256))
			done()
			if err != nil {
				return err
			}
			done = timing.verify.start()
			_, err = archive.read(q.ctx(), *p.ArchiveSha256)
			done()
			if err != nil {
				return err
			}
		}
		if e.ExecutionID == nil {
			return nil
		}
		switch kind {
		case "usage.observation":
			return q.db().PayloadUsageRollup(q.ctx(), db.PayloadUsageRollupParams{
				ID: e.ID, Payload: e.Payload,
			})
		case "limit_reading":
			return q.db().PayloadLimitRollup(q.ctx(), e.ID)
		}
		return nil
	})
}
