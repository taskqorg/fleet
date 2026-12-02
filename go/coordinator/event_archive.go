package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"fleet/coordinator/db"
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

type eventPayloadReader struct {
	q      *Request
	stores map[string]eventArchive
}

func (r *eventPayloadReader) read(e db.Event) ([]byte, error) {
	if e.ArchiveSha256 == nil {
		return restoreTextPayload(r.q, e.ProjectID, e.ExecutionID, e.Payload, e.PayloadRefs)
	}
	id := deref(e.ArchiveStore)
	if r.stores == nil {
		r.stores = make(map[string]eventArchive)
	}
	a, found := r.stores[id]
	if !found {
		stores, err := storeListAll(withTx(r.q), r.q.app)
		if err != nil {
			return nil, err
		}
		for _, s := range stores {
			if s.ID == id {
				a, err = openEventArchive(s)
				if err != nil {
					return nil, err
				}
				r.stores[id] = a
				found = true
				break
			}
		}
	}
	if !found {
		return nil, errors.New("event archive store is unavailable")
	}
	return a.read(r.q.ctx(), *e.ArchiveSha256)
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
		every(ctx, "payload-storage", time.Second, func(ctx context.Context) error {
			return payloadStoragePass(ctx, a)
		})
	})
}

func payloadStoragePass(ctx context.Context, a *App) error {
	var cmds []db.Command
	var events []db.Event
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		cmds, err = q.db().PayloadCommandsPending(q.ctx(), 64)
		if err != nil {
			return err
		}
		for _, textOnly := range []bool{true, false} {
			rows, err := q.db().PayloadEventsPending(q.ctx(), db.PayloadEventsPendingParams{TextOnly: textOnly, BatchSize: 64})
			if err != nil {
				return err
			}
			events = append(events, rows...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, c := range cmds {
		err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			payload, refs, err := compactTextPayload(q, c.Kind, true, c.ProjectID, c.ExecutionID, c.Payload)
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
			stores, archiveErr = storeList(ctx, a)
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
		if err := compactStoredEvent(ctx, a, e, dest); err != nil {
			return fmt.Errorf("compact %s payload: %w", kind, err)
		}
	}
	return archiveErr
}

func compactStoredEvent(ctx context.Context, a *App, e db.Event, archive *eventArchive) error {
	kind := deref(e.Type)
	p := db.PayloadEventCompactParams{
		ID: e.ID, ProjectID: e.ProjectID, SessionID: e.SessionID,
		Original: e.Payload, Payload: e.Payload, Digest: frameHash(eventFrameOf(e).value()),
	}
	if archive != nil {
		digest := payloadSHA(e.Payload)
		// The source row remains committed until the upload can be read back.
		if err := archive.put(ctx, digest, e.Payload); err != nil {
			return err
		}
		p.ArchiveStore, p.ArchiveSha256 = &archive.store.ID, &digest
		p.Payload = eventArchiveSummary(kind, e.Payload)
	}
	lock := []string(nil)
	if e.ExecutionID != nil {
		lock = []string{"execution:" + *e.ExecutionID}
	}
	return a.store.Write(ctx, nil, lock, func(q *Request) error {
		if compactEventKind(kind) {
			var err error
			p.Payload, p.Refs, err = compactTextPayload(q, kind, false, e.ProjectID, e.ExecutionID, e.Payload)
			if err != nil {
				return err
			}
		}
		n, err := q.db().PayloadEventCompact(q.ctx(), p)
		if err != nil || n == 0 {
			return err
		}
		if archive != nil {
			if err := objectLock(q.ctx(), q.tx, archive.store.ID, eventArchiveKey(*p.ArchiveSha256)); err != nil {
				return err
			}
			if _, err := archive.read(q.ctx(), *p.ArchiveSha256); err != nil {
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
