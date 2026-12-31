package main

// Artifact routes: host artifact protocol, store registration, result bytes and preview, artifact and store operations,
// subscription limits, the built app, and the store/lease ticker.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"fleet/projectpublisher"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

func init() {
	// Long routes: each takes short transactions around its store calls.
	hostRoute(contract.RouteArtifactsReserve, replyOf[contract.ArtifactReserveRequest, contract.ArtifactReserveReply](artifactReserve))
	hostRoute(contract.RouteArtifactsParts, replyOf[contract.ArtifactPartsRequest, contract.ArtifactPartsReply](artifactParts))
	hostRoute(contract.RouteArtifactsCommit, replyOf[contract.ArtifactCommitRequest, contract.ArtifactStateReply](artifactCommit))
	hostRoute(contract.RouteArtifactsVerified, replyOf[contract.ArtifactVerifiedRequest, contract.ArtifactStateReply](artifactVerified))
	hostRoute(contract.RouteArtifactsRenew, replyOf[contract.ArtifactLeaseRequest, contract.ArtifactStateReply](artifactRenew))
	hostRoute(contract.RouteArtifactsFailed, replyOf[contract.ArtifactFailedRequest, contract.ArtifactStateReply](artifactRefused))
	hostRoute(contract.RouteArtifactsDeclare, executionOwned(func(b *contract.ArtifactDeclareRequest) string { return b.ExecutionId },
		replyOf[contract.ArtifactDeclareRequest, contract.OkReply](artifactDeclare)))
	hostRoute(contract.RouteArtifactsGet, replyOf[contract.HostArtifactGetRequest, contract.ArtifactGetReply](func(q *Request, b *contract.HostArtifactGetRequest) (any, error) {
		x, err := hostMayRead(q, b)
		if errors.Is(err, errCaptureTransport) {
			return captureTransportView(q, b, x)
		}
		if err != nil {
			return nil, err
		}
		return artifactView(fleetScreenshotReadContext(q.ctx(), x.restrictedReadAuthorized), q.app, x.ID, q.hostID())
	}))
	hostRoute(contract.RouteArtifactsRead, func(q *Request, b *contract.HostArtifactGetRequest) (any, error) {
		x, err := hostMayRead(q, b)
		if errors.Is(err, errCaptureTransport) {
			return nil, fail(403, "Capture transport is available only through the owning execution")
		}
		if err != nil {
			return nil, err
		}
		_, open, err := artifactRead(fleetScreenshotReadContext(q.ctx(), x.restrictedReadAuthorized), q.app, x.ID, nil)
		if err != nil {
			return nil, err
		}
		return streamed(q.ctx(), open, x.MediaType, nil), nil
	})
	hostRoute(contract.RouteArtifactsReadObserved, func(q *Request, b *contract.HostArtifactReadObservedRequest) (contract.OkReply, error) {
		x, err := hostMayRead(q, &b.Read)
		if errors.Is(err, errCaptureTransport) {
			// Reuse the same execution and grant check as the private presigned download.
			_, err = captureTransportView(q, &b.Read, x)
		}
		if err != nil {
			return contract.OkReply{}, err
		}
		copies, err := connDB(q.ctx(), q.app).ArtReadableStores(q.ctx(), x.ID)
		if err != nil {
			return contract.OkReply{}, err
		}
		if x.State != "stored" || !contains(copies, b.StoreId) {
			return contract.OkReply{}, fail(409, "Artifact no longer has this readable copy")
		}
		return contract.OkReply{Ok: true}, q.app.store.Write(q.ctx(), nil, nil, func(w *Request) error {
			return w.db().ArtStoreObjectObserved(w.ctx(), b.StoreId)
		})
	})
	hostRoute(contract.RouteArtifactsList, executionOwned(func(b *contract.HostArtifactListRequest) string { return b.ExecutionId }, hostArtifactList))
	hostRoute(contract.RouteStores, replyOf[contract.StoresRequest, contract.StoresReply](func(q *Request, b *contract.StoresRequest) (any, error) {
		return storeRegister(q, q.hostID(), &b.Store, q.host.Holder)
	}))
	hostRoute(contract.RouteStoresReport, func(q *Request, b *contract.StoreReportRequest) (contract.OkReply, error) {
		host := q.hostID()
		now := time.Now().UnixMilli()
		for _, report := range b.Stores {
			if storeIDPattern.MatchString(report.Id) {
				recordStoreReport(q.ctx(), host, report, "", now)
			}
		}
		writeDone := timeStoreReportStage(q, "write")
		err := q.app.store.Write(q.ctx(), nil, []string{"host:" + host}, func(wq *Request) error {
			_, err := storesObserve(wq, host, b.Stores, "")
			return err
		})
		writeDone()
		if err != nil {
			return contract.OkReply{}, err
		}
		return contract.OkReply{Ok: true}, nil
	})
	route(resultBytesRoute, resultBytes)
	route("GET /api/results/{id}/preview", resultPreview)

	op("artifact_list", opArtifactList)
	op("artifact_get", func(q *Request, r *contract.ArtifactGetRequest) (contract.ArtifactView, error) {
		v, err := artifactView(fleetScreenshotReadContext(withTx(q), fleetScreenshotReader(q.person)), q.app, truncate(r.ArtifactId, 200), "")
		if err != nil || v.TaskId == nil {
			return v, err
		}
		// The viewer names the task by its code (OR-38), as artifact_list rows do.
		cs, err := q.db().ArtTaskCodes(q.ctx(), []string{*v.TaskId})
		if len(cs) > 0 {
			v.TaskCode = cs[0].Code
		}
		return v, err
	})
	op("artifact_purge", func(q *Request, r *contract.ArtifactPurgeRequest) (contract.ArtifactPurgeReply, error) {
		if err := operatorOnly(q); err != nil {
			return contract.ArtifactPurgeReply{}, err
		}
		return artifactPurge(withTx(q), q.app, r.ContentHash, r.ProjectId, r.Scope, r.Reason)
	})
	op("stores_list", func(q *Request, _ *contract.StoresListRequest) (contract.StoresListReply, error) {
		all, err := storeList(withTx(q), q.app)
		if err != nil {
			return contract.StoresListReply{}, err
		}
		problems := []map[string]json.RawMessage{}
		stores := make([]contract.StoreView, 0, len(all))
		for _, s := range all {
			stores = append(stores, contract.StoreView{Id: s.ID, HostId: s.HostID, Bucket: s.Bucket, Endpoint: s.Endpoint, LocalEndpoint: s.LocalEndpoint, State: s.State,
				CapacityBytes: s.CapacityBytes, UsedBytes: s.UsedBytes, FreeSpaceWarningBytes: s.FreeSpaceWarningBytes, RequiresLogon: s.RequiresLogon, Zone: s.Zone, Holder: s.Holder})
			if s.State == "full" {
				problems = append(problems, recOf(storeFull{Kind: "store-full", StoreID: s.ID, HostID: s.HostID, CapacityBytes: s.CapacityBytes,
					FreeSpaceWarningBytes: s.FreeSpaceWarningBytes, Actions: []string{"store_set_free_space_warning", "project artifact_locations", "artifact_rule_confirm"}}))
			}
		}
		for _, p := range lastPlacementProblems() {
			if pid := p.projectID; q.person == nil || fullAccess(q.person) || pid != nil && mayAccessProjectID(q.person, *pid) {
				problems = append(problems, recOf(p.fields))
			}
		}
		return contract.StoresListReply{Stores: stores, Problems: problems}, nil
	})
	op("store_set_free_space_warning", func(q *Request, b *contract.StoreSetFreeSpaceWarningRequest) (contract.StoreSetFreeSpaceWarningReply, error) {
		var none contract.StoreSetFreeSpaceWarningReply
		if err := operatorOnly(q); err != nil {
			return none, err
		}
		if !storeIDPattern.MatchString(b.StoreId) {
			return none, fail(400, "Invalid store id")
		}
		var v *int64
		if b.Bytes != nil {
			if *b.Bytes < 0 || *b.Bytes != float64(int64(*b.Bytes)) {
				return none, fail(400, "Expected bytes or null")
			}
			v = ptr(int64(*b.Bytes))
		}
		state, err := storeTransition(q, b.StoreId, storeEvent{SetWarning: true, WarningBytes: v})
		if err != nil {
			return none, err
		}
		return contract.StoreSetFreeSpaceWarningReply{Id: b.StoreId, State: state}, nil
	})
	op("subscription_limits", subscriptionLimits)
	// changes_since: the stream's read for the app's catch-up and polling fallback; no cursor is the head.
	op("changes_since", func(q *Request, r *contract.ChangesSinceRequest) (contract.ChangesSinceReply, error) {
		limit := 500
		if r.Limit != nil {
			limit = max(1, min(1000, int(*r.Limit)))
		}
		if r.Cursor == nil {
			setHTTPSpanAttr(q.ctx(), "fleet.changes_since.mode", "head")
			var c int64
			err := observePhase(q.ctx(), "changes_since.head", func(ctx context.Context) (err error) {
				c, err = head(ctx, q.tx)
				return
			})
			return contract.ChangesSinceReply{Changes: []contract.Change{}, Cursor: c}, err
		}
		if *r.Cursor < 0 {
			return contract.ChangesSinceReply{}, fail(400, "Invalid cursor")
		}
		setHTTPSpanAttr(q.ctx(), "fleet.changes_since.mode", "incremental")
		var (
			cs           []change
			next         int64
			resync, held bool
		)
		err := observePhase(q.ctx(), "changes_since.read", func(ctx context.Context) (err error) {
			cs, next, resync, held, err = since(ctx, q.tx, *r.Cursor, limit)
			return
		})
		if err != nil {
			return contract.ChangesSinceReply{}, err
		}
		out := contract.ChangesSinceReply{Changes: make([]contract.Change, 0, len(cs)), Cursor: next}
		for _, c := range cs {
			out.Changes = append(out.Changes, c.Change)
		}
		if resync {
			out.Resync = &resync
		}
		if held {
			out.Held = &held
		}
		return out, nil
	})

	appRoutes()

	// Stores a host has not reported for 2 minutes are unreachable; expired upload leases fail. Single flight per tick.
	// Reconcile artifact waits independently of the copy, purge, retention and lease work, and once at start (before the
	// server takes requests), so a restart recovers a callback it missed without waiting a tick.
	onStart(func(ctx context.Context, a *App) {
		a.ensureRuntime()
		if err := reconcileArtifactWaits(ctx, a); err != nil {
			log.Printf("recover artifact waits: %v", err)
		}
		everyWake(ctx, "artifact-waits", placementTick, a.artifactWaitsCh, false, func(ctx context.Context, _ bool) error {
			return reconcileArtifactWaits(ctx, a)
		})
		every(ctx, "placement", placementTick, func(ctx context.Context) error {
			sweep := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return storesSweepUnreachable(q, storeUnseenMS)
			})
			if sweep != nil {
				log.Printf("store sweep: %v", sweep)
			}
			_, _, err := runPlacement(ctx, a)
			if err != nil {
				log.Printf("placement: %v", err)
			}
			return errors.Join(sweep, err)
		})
	})
}

// decodeValid: required keys at every depth (hostKeys), body into T, then T's generated Validate (enums, nested structs, required lists
// not null); strict refuses unknown fields.
func decodeValid[T any, P interface {
	*T
	Validate() error
}](body []byte, strict bool) (*T, error) {
	t := new(T)
	// Required keys present, and none named only case-insensitively (HostID): readBody checks the exact hostId key.
	if err := hostKeys(body, reflect.TypeOf(*t)); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(t); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return nil, fail(400, "Invalid "+te.Field+": expected "+te.Type.String())
		}
		return nil, fail(400, "Invalid body")
	}
	if err := P(t).Validate(); err != nil {
		return nil, fail(400, err.Error())
	}
	return t, nil
}

// hostMayRead: a host reads an artifact for its own open command that names it (delivery files, copies, verify), or for
// its own execution in the artifact's project, or a start/script input of that execution. Lab examples never.
func hostMayRead(q *Request, b *contract.HostArtifactGetRequest) (*Artifact, error) {
	a, ctx := q.app, q.ctx()
	x, err := artifactRow(ctx, a, truncate(b.ArtifactId, 200))
	if err != nil {
		return nil, err
	}
	capture, err := isCaptureTransport(ctx, a, x)
	if err != nil {
		return nil, err
	}
	if capture {
		return x, errCaptureTransport
	}
	hostID := q.hostID()
	if x.ProjectID != nil {
		if !mayAccessProjectID(q.peopleSnapshot().person(q.host.Holder), *x.ProjectID) {
			return nil, fail(403, "Artifact not readable by this host")
		}
	}
	d := connDB(ctx, a)
	siteScreenshot := x.MediaType == contract.SiteScreenshotMediaType
	names := func(id any) bool { return id == x.ID || x.LegacyID != nil && id == *x.LegacyID }
	if deref(b.CommandId) != "" {
		if c, err := d.ArtCommandOf(ctx, deref(b.CommandId)); err == nil && c.HostID == hostID && (c.Status == "pending" || c.Status == "accepted" || c.Status == "started") {
			var p commandArtifacts
			json.Unmarshal(c.Payload, &p)
			switch c.Kind {
			case "delivery-step":
				for _, f := range p.Files {
					if !siteScreenshot && names(f.ArtifactID) {
						return x, nil
					}
				}
			case string(contract.CommandKindPublishing):
				var publication contract.PublishingCommandPayload
				if !siteScreenshot && hostID == projectpublisher.Executor && json.Unmarshal(c.Payload, &publication) == nil &&
					x.ProjectID != nil && publication.ProjectId == *x.ProjectID && projectpublisher.PushAction(publication.Action) {
					var allowed bool
					err := a.store.Read(ctx, q, func(read *Request) error {
						var err error
						allowed, err = publishingPackCommandRead(read, publication, x.ID)
						return err
					})
					if err != nil || allowed {
						return x, err
					}
				}
			case "artifact-copy", "artifact-verify":
				if names(p.ArtifactID) {
					x.restrictedReadAuthorized = true
					return x, nil
				}
			}
		}
	}
	if deref(b.ExecutionId) != "" && x.Role != "example" {
		e, err := execGet(ctx, a, *b.ExecutionId)
		if err != nil {
			return nil, err
		}
		if e.HostID != hostID {
			return nil, fail(403, "Execution rejected")
		}
		if fleetScreenshot(ctx, a, x) {
			var run agentExecution
			if err := a.store.Read(ctx, q, func(read *Request) error {
				var err error
				run, err = getExecution(read, e.ID)
				return err
			}); err != nil || run.ProjectID != deref(x.ProjectID) {
				return nil, errNotFound
			}
			person, err := a.resolveAccess(ctx, firstString(run.TakenFrom, run.DirectedBy))
			if err != nil || !fleetScreenshotReader(person) {
				return nil, errNotFound
			}
			x.restrictedReadAuthorized = true
		}
		if x.ExecutionID != nil && *x.ExecutionID == e.ID || e.ProjectID != nil && x.ProjectID != nil && *e.ProjectID == *x.ProjectID {
			return x, nil
		}
		if siteScreenshot {
			return nil, fail(403, "Site screenshot must stay in its source project")
		}
		ps, err := d.ArtStartPayloads(ctx, db.ArtStartPayloadsParams{ExecutionID: &e.ID, HostID: &hostID})
		if err != nil {
			return nil, err
		}
		for _, raw := range ps {
			var p commandArtifacts
			json.Unmarshal(raw, &p)
			for _, i := range p.Inputs {
				if i.ArtifactID == x.ID {
					return x, nil
				}
			}
		}
	}
	return nil, fail(403, "Artifact not readable by this host")
}

func publishingPackCommandRead(q *Request, publication contract.PublishingCommandPayload, target string) (bool, error) {
	seen := map[string]bool{}
	var child *Artifact
	for id := deref(publication.PackArtifactId); id != ""; {
		if seen[id] {
			return false, fail(409, "Publishing pack dependency cycle")
		}
		seen[id] = true
		pack, err := artifactRow(q.ctx(), q.app, id)
		if err != nil {
			return false, err
		}
		if pack.State != "stored" || pack.MediaType != projectpublisher.PackMediaType ||
			deref(pack.ProjectID) != publication.ProjectId || projectpublisher.PackHead(pack.Name) == "" {
			return false, nil
		}
		if child == nil {
			if projectpublisher.PackHead(pack.Name) != deref(publication.ExpectedHeadSha) {
				return false, nil
			}
		} else if err := verifyPublishingPackParent(q, child, pack); err != nil {
			return false, err
		}
		if pack.ID == target {
			return true, nil
		}
		child, id = pack, deref(pack.DerivedFrom)
	}
	return false, nil
}

func verifyPublishingPackParent(q *Request, child, parent *Artifact) error {
	task := deref(child.TaskID)
	if task == "" || task != deref(parent.TaskID) || parent.Seq >= child.Seq || parent.ID == child.ID ||
		deref(parent.ProjectID) != deref(child.ProjectID) || parent.Scope != child.Scope || parent.State != "stored" ||
		parent.MediaType != projectpublisher.PackMediaType || projectpublisher.PackHead(parent.Name) == "" {
		return fail(409, "Publishing pack dependency belongs to another task or is newer than its child")
	}
	source, err := getExecution(q, deref(child.ExecutionID))
	if err != nil {
		return err
	}
	prior, err := getExecution(q, deref(parent.ExecutionID))
	if err != nil {
		return err
	}
	if source.SessionID == "" || source.SessionID != prior.SessionID ||
		publicationExecutionBranch("", source) != publicationExecutionBranch("", prior) {
		return fail(409, "Publishing pack dependency belongs to another workspace")
	}
	return nil
}

// commandArtifacts: the artifacts a command payload names (a delivery step's files, a copy or verification, a start or
// script input); an id of another type names none.
type commandArtifacts struct {
	ArtifactID any `json:"artifactId"`
	Files      []struct {
		ArtifactID any `json:"artifactId"`
	} `json:"files"`
	Inputs []struct {
		ArtifactID any `json:"artifactId"`
	} `json:"inputs"`
}

// storeFull: the stores_list problem of a full store, with its actions.
type storeFull struct {
	Kind                  string   `json:"kind"`
	StoreID               string   `json:"storeId"`
	HostID                string   `json:"hostId"`
	CapacityBytes         *int64   `json:"capacityBytes"`
	FreeSpaceWarningBytes *int64   `json:"freeSpaceWarningBytes"`
	Actions               []string `json:"actions"`
}

// hostArtifactListPage: the artifacts of one host listing; an agent pages on with nextCursor.
const hostArtifactListPage = 50

// hostArtifactList: artifact_list for an agent: its own project's artifacts, or its own execution's without a project;
// newest first, one page per call, so no listing returns an unbounded reply.
func hostArtifactList(q *Request, b *contract.HostArtifactListRequest) (any, error) {
	a, ctx := q.app, q.ctx()
	if err := a.store.Read(ctx, q, func(read *Request) error {
		link, err := read.db().TaskExecutionLink(read.ctx(), b.ExecutionId)
		if err != nil || link.SessionID == nil {
			return err
		}
		s, err := sessionMaybe(read, *link.SessionID)
		if err == nil && s != nil && isWorkReportCheck(deliveryCheckOf(s.rest)) {
			return fail(403, "The work-report check cannot list artifacts")
		}
		return err
	}); err != nil {
		return nil, err
	}
	e, err := execGet(ctx, a, truncate(b.ExecutionId, 200))
	if err != nil {
		return nil, err
	}
	bf := contract.HostArtifactListFilter{}
	if b.Filter != nil {
		bf = *b.Filter
	}
	// An empty page for a task or a run outside the project would read as "it has no files".
	outside := func(what, id string) error {
		return fail(400, "No "+what+" "+id+" in the project of this run; artifact_list lists only that project")
	}
	if ref := deref(bf.TaskId); ref != "" {
		id := ref
		if err := a.store.Read(ctx, q, func(q *Request) (err error) { // a long route holds no transaction of its own
			if taskCodeRef.MatchString(ref) {
				if id, err = taskIDByCode(q, ref); err != nil {
					return err
				}
			}
			t, err := taskLoad(q, id)
			if errors.Is(err, errNotFound) || err == nil && deref(t.ProjectID) != deref(e.ProjectID) {
				return outside("task", ref)
			}
			return err
		}); err != nil {
			return nil, err
		}
		bf.TaskId = &id
	}
	if ref := deref(bf.ExecutionId); ref != "" && ref != e.ID {
		run, err := execGet(ctx, a, ref)
		if err != nil {
			return nil, err
		}
		if deref(run.ProjectID) != deref(e.ProjectID) {
			return nil, outside("execution", ref)
		}
	}
	limit := int64(hostArtifactListPage)
	f := listFilter{TaskID: bf.TaskId, MediaType: bf.MediaType, ProjectID: e.ProjectID, NoExamples: true, Limit: &limit}
	if e.ProjectID == nil {
		f.ExecutionID = &e.ID
	} else {
		f.ExecutionID = bf.ExecutionId
	}
	if bf.Cursor != nil {
		before, err := strconv.ParseInt(*bf.Cursor, 10, 64)
		if err != nil || before <= 0 {
			return nil, fail(400, "Expected cursor from nextCursor")
		}
		f.Before = &before
	}
	l, err := artifactList(ctx, a, f)
	if err != nil {
		return nil, err
	}
	out := contract.HostArtifactListReply{Artifacts: l}
	if int64(len(l)) > limit {
		out.Artifacts = l[:limit]
		out.NextCursor = ptr(strconv.FormatInt(out.Artifacts[limit-1].Seq, 10))
	}
	return out, nil
}

// opArtifactList: artifact_list. projectIds and excludeProjectIds are read as sent: a null item is work outside projects,
// which the typed list of strings cannot hold.
func opArtifactList(q *Request, r *contract.ArtifactListRequest) (contract.ArtifactListReply, error) {
	var ids struct {
		ProjectIDs        []*string `json:"projectIds"`
		ExcludeProjectIDs []*string `json:"excludeProjectIds"`
	}
	json.Unmarshal(q.body, &ids)
	f := listFilter{ExecutionID: r.ExecutionId, TaskID: r.TaskId, MediaType: r.MediaType, ProjectID: r.ProjectId, Q: r.Q, States: r.States, Since: r.Since,
		ProjectIDs: ids.ProjectIDs, ExcludeProjectIDs: ids.ExcludeProjectIDs, Limit: r.Limit, Before: r.Before}
	if r.Limit != nil && *r.Limit <= 0 {
		return contract.ArtifactListReply{}, fail(400, "Expected positive integer limit")
	}
	ctx := withTx(q)
	rows, err := artifactList(ctx, q.app, f)
	if err == nil {
		err = withTaskCodes(q, rows)
	}
	if err == nil {
		err = artifactWorkFacts(ctx, q.app, rows)
	}
	if err != nil {
		return contract.ArtifactListReply{}, err
	}
	out := contract.ArtifactListReply{Artifacts: rows}
	if f.Limit != nil && int64(len(rows)) > *f.Limit {
		out.Artifacts = rows[:*f.Limit]
		out.NextBefore = ptr(out.Artifacts[*f.Limit-1].Seq)
	}
	if len(f.States) == 0 && f.Before == nil && (f.Limit == nil || int64(len(rows)) <= *f.Limit) {
		counts := zeroCounts(contract.Vocabulary.Lists["results"].States)
		for _, row := range out.Artifacts {
			counts[row.State]++
		}
		out.Counts = counts
	} else {
		counts, err := artifactCounts(ctx, q.app, f)
		if err != nil {
			return contract.ArtifactListReply{}, err
		}
		out.Counts = counts
	}
	return out, nil
}

type readCloser = interface {
	Read([]byte) (int, error)
	Close() error
}

// streamed: the bytes of an open store object as a raw response (status 200 unless set by head).
func streamed(ctx context.Context, open func() (readCloser, error), media string, head func(http.Header) int) raw {
	return func(w http.ResponseWriter) error {
		openDone := startReadPhase(ctx, "result.copy-open")
		r, err := open()
		openDone(err)
		if err != nil {
			return err
		}
		defer r.Close()
		if media == "" {
			media = "application/octet-stream"
		}
		w.Header().Set("Content-Type", media)
		code := 200
		if head != nil {
			code = head(w.Header())
		}
		transferDone := startReadPhase(ctx, "result.transfer")
		w.WriteHeader(code)
		// The client sets the pace of its download: the time its writes block is not Fleet's latency (obs/schema.sql
		// latency_ns). Opening and reading the stored copy stay counted.
		out := &clientWriter{ResponseWriter: w}
		_, err = io.Copy(out, r)
		setHTTPSpanAttr(ctx, "fleet.outside_wait_ns", strconv.FormatInt(out.wait.Nanoseconds(), 10))
		transferDone(err)
		if err != nil {
			panic(http.ErrAbortHandler) // headers are out; do not finish a broken response
		}
		return nil
	}
}

func stored(q *Request) (*Artifact, error) {
	x, _, err := storedArtifact(q)
	return x, err
}

func storedArtifact(q *Request) (*Artifact, bool, error) {
	id := q.r.PathValue("id")
	code := strings.ToUpper(id)
	var x *Artifact
	if strings.HasPrefix(code, "R-") && codePattern.FindString(code) == code {
		r, err := q.db().ArtByCode(q.ctx(), code)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, errNotFound
		}
		if err != nil {
			return nil, false, err
		}
		row := artifactOf(r)
		x = &row
	} else {
		var err error
		x, err = artifactRow(withTx(q), q.app, id)
		if err != nil {
			return nil, false, err
		}
	}
	if x.State != "stored" {
		return nil, false, fail(404, "Not found")
	}
	restrictedScreenshot := false
	if x.MediaType == contract.SiteScreenshotMediaType {
		read := currentScreenshotPolicy(q.ctx(), q.app, deref(x.ProjectID)).Read
		restrictedScreenshot = read != "project"
		if read == "off" || (restrictedScreenshot && !fleetScreenshotReader(q.person)) {
			return nil, false, errNotFound
		}
	}
	return x, restrictedScreenshot, nil
}

var rangePattern = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)

// resultBytes: agent output is untrusted; no scripts run, types without a view download, one Range part for paged text.
func resultBytes(q *Request) (any, error) {
	metadataDone := startReadPhase(q.ctx(), "result.metadata")
	x, restrictedScreenshot, err := storedArtifact(q)
	metadataDone(err)
	if err != nil {
		return nil, err
	}
	ctx, a := q.ctx(), q.app
	// Use the stored declaration for both full and partial responses.
	media, size := x.MediaType, x.Size
	viewable := regexp.MustCompile(`^(image|video|text)/|^application/(json|xml)`).MatchString(media)
	head := func(h http.Header) {
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; media-src 'self'")
		h.Set("Accept-Ranges", "bytes")
		if restrictedScreenshot {
			h.Set("Cache-Control", "private, no-store")
		}
		if !viewable {
			h.Set("Content-Disposition", `attachment; filename="`+regexp.MustCompile(`[^\w.-]+`).ReplaceAllString(x.Name, "_")+`"`)
		}
	}
	m := rangePattern.FindStringSubmatch(q.r.Header.Get("Range"))
	var rng []int64
	if m != nil && size > 0 && (m[1] != "" || m[2] != "") {
		a1, _ := strconv.ParseInt(m[1], 10, 64)
		a2, _ := strconv.ParseInt(m[2], 10, 64)
		start, end := a1, size-1
		if m[1] == "" {
			start = max(0, size-a2)
		} else if m[2] != "" {
			end = min(a2, size-1)
		}
		if start >= size || start > end {
			return raw(func(w http.ResponseWriter) error {
				head(w.Header())
				w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
				w.WriteHeader(416)
				return nil
			}), nil
		}
		rng = []int64{start, end}
	}
	selectDone := startReadPhase(ctx, "result.copy-selection")
	open, err := artifactReadStored(fleetScreenshotReadContext(ctx, fleetScreenshotReader(q.person)), a, x, rng, requestDatabaseScope(q), true)
	selectDone(err)
	if err != nil {
		return nil, err
	}
	return streamed(ctx, open, media, func(h http.Header) int {
		head(h)
		if rng == nil {
			return 200
		}
		h.Set("Content-Range", "bytes "+strconv.FormatInt(rng[0], 10)+"-"+strconv.FormatInt(rng[1], 10)+"/"+strconv.FormatInt(size, 10))
		h.Set("Content-Length", strconv.FormatInt(rng[1]-rng[0]+1, 10))
		return 206
	}), nil
}

var refPattern = regexp.MustCompile(`(?i)(\b(?:src|href)\s*=\s*["'])([^"'#?]+)((?:[?#][^"']*)?["'])`)
var schemePattern = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:|^//`)
var resourceType = regexp.MustCompile(`^(image|font|audio|video)/|^text/css\b|javascript\b`)

// resultPreview: an HTML or SVG result runs in a sandbox without allow-same-origin and with connect-src 'none'; the page's
// own sibling files (same execution) are inlined as data: URLs, since the opaque origin carries no Access cookie.
func resultPreview(q *Request) (any, error) {
	x, err := stored(q)
	if err != nil {
		return nil, err
	}
	media := x.MediaType
	if !regexp.MustCompile(`^(text/html|image/svg\+xml)\b`).MatchString(media) {
		return nil, fail(415, "No interactive preview for "+media)
	}
	ctx, a := q.ctx(), q.app
	csp := func(h http.Header) int {
		h.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals; default-src 'none'; script-src https: 'unsafe-inline' 'unsafe-eval' data: blob:; style-src https: 'unsafe-inline' data:; img-src https: data: blob:; media-src https: data: blob:; font-src https: data:; connect-src 'none'; form-action 'none'; frame-ancestors 'self'")
		return 200
	}
	if !strings.HasPrefix(media, "text/html") || x.ExecutionID == nil {
		_, open, err := artifactRead(ctx, a, x.ID, nil)
		if err != nil {
			return nil, err
		}
		return streamed(ctx, open, media, csp), nil
	}
	page, err := artifactBytes(ctx, a, x.ID, x.Size)
	if err != nil {
		return nil, err
	}
	found, err := connDB(withTx(q), a).ArtOfExecution(withTx(q), db.ArtOfExecutionParams{ExecutionID: x.ExecutionID, StoredOnly: true})
	if err != nil {
		return nil, err
	}
	siblings := artRows(found)
	byPath := map[string]*Artifact{}
	for i := range siblings {
		byPath[siblings[i].Name] = &siblings[i]
	}
	dir := strings.Split(x.Name, "/")
	dir = dir[:len(dir)-1]
	inline := map[string]string{}
	html := string(page)
	for _, m := range refPattern.FindAllStringSubmatch(html, -1) {
		ref := m[2]
		if schemePattern.MatchString(ref) || strings.HasPrefix(ref, "/") {
			continue
		}
		if _, ok := inline[ref]; ok {
			continue
		}
		parts := append([]string{}, dir...)
		for _, seg := range strings.Split(ref, "/") {
			if seg == ".." {
				if len(parts) > 0 {
					parts = parts[:len(parts)-1]
				}
			} else if seg != "" && seg != "." {
				parts = append(parts, seg)
			}
		}
		f := byPath[strings.Join(parts, "/")]
		if f == nil || fleetScreenshot(ctx, a, f) || !resourceType.MatchString(f.MediaType) {
			continue
		}
		b, err := artifactBytes(ctx, a, f.ID, f.Size)
		if err != nil {
			return nil, err
		}
		inline[ref] = "data:" + f.MediaType + ";base64," + base64.StdEncoding.EncodeToString(b)
	}
	out := refPattern.ReplaceAllStringFunc(html, func(all string) string {
		m := refPattern.FindStringSubmatch(all)
		if d, ok := inline[m[2]]; ok {
			return m[1] + d + regexp.MustCompile(`^[?#][^"']*`).ReplaceAllString(m[3], "")
		}
		return all
	})
	return raw(func(w http.ResponseWriter) error {
		w.Header().Set("Content-Type", media)
		csp(w.Header())
		_, err := io.WriteString(w, out)
		return err
	}), nil
}

// ---- provider limit readings ----

type Reading struct {
	Period          string   `json:"period"`
	Pct             *float64 `json:"pct"`
	Status          *string  `json:"status"`
	ResetsAt        *float64 `json:"resetsAt"`
	At              int64    `json:"at"`
	HostID          *string  `json:"hostId"`
	State           string   `json:"state"`
	eventSeq        int64
	activeRejection *Reading
}

func quotaReadingsLatest(ctx context.Context, a *App, links quotaLinks, traceCtx context.Context) ([]db.AccountQuotaReadingsLatestRow, error) {
	ids := make([]string, 0, len(links.members))
	for id := range links.members {
		ids = append(ids, id)
	}
	queries := connDB(ctx, a)
	params := db.AccountQuotaReadingsLatestParams{
		MemberIds: ids,
		Members:   jsonBytes(links.members),
	}
	var sqlSpan *obs.Span
	if traceCtx != nil {
		_, sqlSpan = obs.Start(traceCtx, "dispatch.context.quota-verified-history.sql", obs.KindInternal)
	}
	rows, err := queries.AccountQuotaReadingsLatest(ctx, params)
	sqlSpan.End(err)
	return rows, err
}

func quotaReadings(ctx context.Context, a *App, links quotaLinks, since time.Time, traceCtx context.Context) ([]db.AccountQuotaReadingsRow, error) {
	ids := make([]string, 0, len(links.members))
	for id := range links.members {
		ids = append(ids, id)
	}
	queries := connDB(ctx, a)
	params := db.AccountQuotaReadingsParams{
		MemberIds: ids,
		Members:   jsonBytes(links.members),
		Since:     since,
	}
	var sqlSpan *obs.Span
	if traceCtx != nil {
		_, sqlSpan = obs.Start(traceCtx, "dispatch.context.quota-verified-history.sql", obs.KindInternal)
	}
	rows, err := queries.AccountQuotaReadings(ctx, params)
	sqlSpan.End(err)
	return rows, err
}

func currentLimitReading(raw json.RawMessage, host *string, at time.Time, seq int64, now int64) Reading {
	var v limitReading
	_ = json.Unmarshal(raw, &v)
	r := Reading{Period: "unknown", At: at.UnixMilli(), HostID: host, State: "known", eventSeq: seq}
	if period, ok := jsonAs[string](v.Period); ok {
		r.Period = period
	}
	if pct, ok := jsonAs[float64](v.Pct); ok && pct >= 0 && pct <= 100 {
		r.Pct = &pct
	}
	if status, ok := jsonAs[string](v.Status); ok {
		r.Status = &status
	}
	if reset, ok := jsonAs[float64](v.ResetsAt); ok {
		r.ResetsAt = &reset
		if reset <= float64(now) {
			r.State = "unknown"
		}
	}
	return r
}

// latestReadings keeps proven shared readings and separate route-local evidence.
func latestReadings(ctx context.Context, a *App, links quotaLinks) (map[string][]Reading, map[string][]Reading, error) {
	return latestReadingsWithTrace(ctx, a, links, nil)
}

func latestReadingsWithTrace(ctx context.Context, a *App, links quotaLinks, traceCtx context.Context) (map[string][]Reading, map[string][]Reading, error) {
	var latest *obs.Span
	if traceCtx != nil {
		_, latest = obs.Start(traceCtx, "dispatch.context.quota-route-latest", obs.KindInternal)
	}
	rows, err := connDB(ctx, a).ArtLimitReadings(ctx)
	latest.End(err)
	if err != nil {
		return nil, nil, err
	}
	shared, local := map[string][]Reading{}, map[string][]Reading{}
	now := nowMs()
	for _, row := range rows {
		r := currentLimitReading(row.Reading, row.HostID, row.UpdatedAt, row.EventSeq, now)
		if row.RejectedAt != nil && row.RejectionSeq != nil {
			rejected := currentLimitReading(row.Rejection, row.RejectedOn, *row.RejectedAt, *row.RejectionSeq, now)
			r.activeRejection = &rejected
		}
		if links.members[row.AccountID] != "" {
			local[row.AccountID] = append(local[row.AccountID], r)
		} else {
			shared[row.AccountID] = append(shared[row.AccountID], r)
		}
	}
	if len(links.members) != 0 {
		var historyCtx context.Context
		var history *obs.Span
		if traceCtx != nil {
			historyCtx, history = obs.Start(traceCtx, "dispatch.context.quota-verified-history", obs.KindInternal)
		}
		verified, err := quotaReadingsLatest(ctx, a, links, historyCtx)
		history.End(err)
		if err != nil {
			return nil, nil, err
		}
		for _, row := range verified {
			id := quotaAccountID(row.AccountID, links.aliases)
			r := currentLimitReading(row.Reading, row.HostID, row.UpdatedAt, row.EventSeq, now)
			current := shared[id]
			i := slices.IndexFunc(current, func(p Reading) bool { return p.Period == r.Period })
			if i < 0 {
				shared[id] = append(current, r)
			} else if r.eventSeq > current[i].eventSeq {
				current[i] = r
			}
		}
	}
	return shared, local, nil
}

// placementReadings keeps the reporting account's newer limit signal until verified.
func placementReadings(shared, local []Reading, switchPct *float64) []Reading {
	var out []Reading
	switchAt := 100.0
	if switchPct != nil {
		switchAt = *switchPct
	}
	for _, r := range local {
		if r.ResetsAt == nil || (deref(r.Status) != "rejected" && (r.Pct == nil || *r.Pct < switchAt)) {
			continue
		}
		i := slices.IndexFunc(shared, func(p Reading) bool { return p.Period == r.Period })
		if i >= 0 && r.eventSeq <= shared[i].eventSeq {
			continue
		}
		if out == nil {
			out = slices.Clone(shared)
		}
		out = append(out, r)
	}
	if out == nil {
		return shared
	}
	return out
}

// appliesToModel uses the window period, which is retained for both legacy run events and native usage reads.
func (r Reading) appliesToModel(model string) bool {
	scoped, ok := strings.CutPrefix(r.Period, "weekly-")
	if !ok {
		scoped, ok = strings.CutPrefix(r.Period, "5h-")
	}
	switch scoped {
	case contract.AntigravityGeminiGroup, contract.AntigravityClaudeGPTGroup:
		group := contract.AntigravityQuotaGroup(model)
		return group == "" || group == scoped
	default:
		return !ok || modelOffered([]string{scoped}, model)
	}
}

func (r Reading) antigravityGrouped() bool {
	return strings.HasSuffix(r.Period, "-"+contract.AntigravityGeminiGroup) ||
		strings.HasSuffix(r.Period, "-"+contract.AntigravityClaudeGPTGroup)
}

func limitReadingStale(at, now int64) bool {
	return at > 0 && now-at > (6*time.Minute).Milliseconds()
}

func (r Reading) ageLabel(now int64) string {
	return "read " + strconv.FormatInt(max(0, (now-r.At)/60000), 10) + " min ago"
}

func (r Reading) staleLabel(now int64) string {
	return "stale " + r.Period + " quota reading, " + r.ageLabel(now)
}

func (r Reading) appliesToClaudeModel(model string) bool {
	switch modelKey(model) {
	case "", "default":
		return true // Claude resolves the model using account and provider settings.
	case "best":
		return r.appliesToModel("opus") || r.appliesToModel("fable")
	case "opusplan":
		return r.appliesToModel("opus") || r.appliesToModel("sonnet")
	default:
		return r.appliesToModel(model)
	}
}

// placementLimit returns the quota skip, its reading, and the oldest probe attempt that can satisfy a refresh.
// An expired reading can request a probe while remaining unknown to placement.
func placementLimit(switchPct *float64, list []Reading, now int64, interval time.Duration) (string, *Reading, time.Time) {
	reason, reading, probe, _ := placementLimitWithReset(switchPct, list, now, interval)
	return reason, reading, probe
}

func placementLimitWithReset(switchPct *float64, list []Reading, now int64, interval time.Duration) (string, *Reading, time.Time, int64) {
	observed := func(r *Reading) string {
		if r.At <= 0 {
			return "reading time unknown"
		}
		readAt := "read " + time.UnixMilli(r.At).UTC().Format("2006-01-02 15:04:05.000 UTC")
		if limitReadingStale(r.At, now) {
			return "stale " + r.Period + " quota reading, " + readAt
		}
		return readAt
	}
	var rejected, best, latest *Reading
	var resetAt int64
	var probeSince time.Time
	sw := 100.0
	if switchPct != nil {
		sw = *switchPct
	}
	cutoff := now - interval.Milliseconds()
	for i := range list {
		r := &list[i]
		expired := r.ResetsAt != nil && *r.ResetsAt <= float64(now)
		if expired || r.At > 0 && r.At <= cutoff {
			since := cutoff
			if expired {
				since = max(since, int64(*r.ResetsAt))
			}
			if at := time.UnixMilli(since); at.After(probeSince) {
				probeSince = at
			}
		}
		// A usage observation determines refresh timing. A separately retained
		// provider rejection remains authoritative for admission until reset.
		if stop := r.activeRejection; stop != nil && stop.ResetsAt != nil && *stop.ResetsAt > float64(now) {
			r = stop
			expired = false
		}
		denied := deref(r.Status) == "rejected"
		over := r.Pct != nil && *r.Pct >= sw
		if expired || r.ResetsAt == nil || r.State != "known" || !denied && !over {
			continue
		}
		resetAt = max(resetAt, int64(*r.ResetsAt))
		if limitReadingStale(r.At, now) {
			stale := *r
			stale.State = "stale"
			r = &stale
		}
		latest = newerBlockingReading(latest, r)
		if denied && rejected == nil {
			rejected = r
		}
		if over && (best == nil || *r.Pct > *best.Pct) {
			best = r
		}
	}
	if rejected != nil {
		label := "provider limit reached"
		if rejected.antigravityGrouped() {
			label = "provider quota reached"
		}
		return label + " (" + rejected.Period + "), " + observed(rejected), latest, probeSince, resetAt
	}
	if best == nil {
		return "", nil, probeSince, 0
	}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	if switchPct == nil {
		return "subscription full; reading " + f(*best.Pct) + " % (" + best.Period + "), " + observed(best), latest, probeSince, resetAt
	}
	return "switch point " + f(sw) + " %; reading " + f(*best.Pct) + " % (" + best.Period + "), " + observed(best), latest, probeSince, resetAt
}

// ---- the built app (FLEET_APP_DIR, default dist/app): hashed assets immutable, entry files revalidated ----

var appScreen func(http.ResponseWriter, *http.Request) bool
var uiHashFn func() string

func currentUIHash() string {
	if uiHashFn == nil {
		return ""
	}
	return uiHashFn()
}

var uiEntryAssetRe = regexp.MustCompile(`(?:src|href)="(/assets/(?:main|app)-[^"]+\.(?:js|css))"`)

// uiAssetSignature returns the sorted entry script/stylesheet paths matching app/src/version.ts's own(),
// falling back to a SHA-256 prefix of html when no hashed entry assets appear.
func uiAssetSignature(html []byte) string {
	matches := uiEntryAssetRe.FindAllSubmatch(html, -1)
	if len(matches) == 0 {
		sum := sha256.Sum256(html)
		return hex.EncodeToString(sum[:8])
	}
	parts := make([]string, 0, len(matches))
	for _, m := range matches {
		parts = append(parts, string(m[1]))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func appRoutes() {
	dir, _ := filepath.Abs(envOr("FLEET_APP_DIR", "dist/app"))
	backendCommit := ownReleaseCommit()
	// An incompatible independently installed UI never survives a backend rollback.
	appDir := func() string {
		if cur, _, ok := selectedUIRelease(); ok {
			return cur
		}
		return dir
	}
	var hashCache struct {
		mu   sync.Mutex
		path string
		mod  time.Time
		size int64
		sig  string
	}
	uiHashFn = func() string {
		p := filepath.Join(appDir(), "index.html")
		info, err := os.Stat(p)
		if err != nil {
			return ""
		}
		hashCache.mu.Lock()
		defer hashCache.mu.Unlock()
		if hashCache.path == p && hashCache.mod.Equal(info.ModTime()) && hashCache.size == info.Size() {
			return hashCache.sig
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		hashCache.path, hashCache.mod, hashCache.size, hashCache.sig = p, info.ModTime(), info.Size(), uiAssetSignature(b)
		return hashCache.sig
	}
	file := func(name, media, cache string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, err := os.ReadFile(filepath.Join(appDir(), name))
			if err != nil {
				writeError(w, fail(404, "App not built"))
				return
			}
			w.Header().Set("Cache-Control", cache)
			w.Header().Set("Content-Type", media)
			w.Write(b)
		}
	}
	publicRoute("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		target := "/live"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
	})
	assets := http.StripPrefix("/assets/", http.FileServer(noDirs{http.Dir(filepath.Join(dir, "assets"))}))
	publicRoute("GET /assets/", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		aw := &assetCacheWriter{ResponseWriter: w}
		span := obs.From(r.Context())
		if span != nil {
			span.Set("fleet.assets.before_handler_us", strconv.FormatInt(start.Sub(span.StartTime()).Microseconds(), 10))
			defer func() {
				span.Set("fleet.assets.handler_us", strconv.FormatInt(time.Since(start).Microseconds(), 10))
				span.Set("fleet.assets.write_us", strconv.FormatInt(aw.writeTime.Microseconds(), 10))
			}()
		}
		if root := os.Getenv("FLEET_UI_ROOT"); root != "" {
			name := strings.TrimPrefix(r.URL.Path, "/assets/")
			if name != "" && filepath.Base(name) == name {
				readStart := time.Now()
				b, err := os.ReadFile(filepath.Join(root, "assets", name))
				if span != nil {
					span.Set("fleet.assets.pool_read_us", strconv.FormatInt(time.Since(readStart).Microseconds(), 10))
				}
				if err == nil {
					span.Set("fleet.assets.source", "pool")
					http.ServeContent(aw, r, name, time.Time{}, bytes.NewReader(b))
					return
				}
			}
		}
		span.Set("fleet.assets.source", "bundled")
		assets.ServeHTTP(aw, r)
	})
	publicRoute("GET /sw.js", file("sw.js", "text/javascript", "no-store"))
	// The bundled UI has no release.json; it still reports itself, so a watcher sees which UI is selected.
	publicRoute("GET /ui-release.json", func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(filepath.Join(appDir(), "release.json")); err == nil {
			file("release.json", "application/json", "no-store")(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"kind": "bundled", "version": version, "backendVersion": version})
	})
	manifest, icon := regexp.MustCompile(`^[a-z]+\.webmanifest$`), regexp.MustCompile(`^[a-z0-9-]+\.svg$`)
	publicRoute("GET /manifests/{name}", func(w http.ResponseWriter, r *http.Request) {
		if n := r.PathValue("name"); manifest.MatchString(n) {
			file("manifests/"+n, "application/manifest+json", "no-cache")(w, r)
			return
		}
		writeError(w, fail(404, "Unknown manifest"))
	})
	publicRoute("GET /icons/{name}", func(w http.ResponseWriter, r *http.Request) {
		if n := r.PathValue("name"); icon.MatchString(n) {
			file("icons/"+n, "image/svg+xml", "no-cache")(w, r)
			return
		}
		writeError(w, fail(404, "Unknown icon"))
	})
	// The app shell for every page path outside /api/: the app redirects earlier routes to their target routes and shows its
	// own not-found page (app/src/routes.ts), so no page path answers the JSON 404. A root file name (`/favicon.ico`) is not
	// a page and stays a 404; an item id deeper down may hold a dot (`/system/hosts/mac.local`).
	appScreen = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "GET" && r.Method != "HEAD" {
			return false
		}
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") || (strings.Count(r.URL.Path, "/") == 1 && strings.Contains(r.URL.Path, ".")) {
			return false
		}
		screenDir, manifest, separateUI := selectedUIRelease()
		if !separateUI {
			screenDir = dir
			manifest = uiManifest{Version: version, Commit: backendCommit}
		}
		b, err := os.ReadFile(filepath.Join(screenDir, "index.html"))
		if err != nil {
			return false
		}
		w.Header().Set("X-Fleet-Document-Release", documentRelease(version, backendCommit, manifest.Version, manifest.Commit))
		sum := sha256.Sum256(b)
		etag := `"` + hex.EncodeToString(sum[:16]) + `"`
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write(b)
		return true
	}

}

// assetCacheWriter sets immutable caching only on 200 OK so 404/error responses are never poisoned in browser or edge caches.
type assetCacheWriter struct {
	http.ResponseWriter
	wroteHeader bool
	writeTime   time.Duration
}

func (w *assetCacheWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code == http.StatusOK {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-store")
		}
	}
	start := time.Now()
	w.ResponseWriter.WriteHeader(code)
	w.writeTime += time.Since(start)
}

func (w *assetCacheWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	start := time.Now()
	n, err := w.ResponseWriter.Write(b)
	w.writeTime += time.Since(start)
	return n, err
}

func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimSpace(part)
		tag = strings.TrimPrefix(tag, "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}
	return false
}

// noDirs: no directory listings under /assets/.
type noDirs struct{ fs http.FileSystem }

func (n noDirs) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err == nil && st.IsDir() {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}

// operatorOnly: purge and store settings change every project's bytes; the owner or an architect only (TypeScript let any
// person call them, inside row-level security).
func operatorOnly(q *Request) error {
	if q.person == nil || !(fullAccess(q.person) || contains(q.person.Roles, "architect")) {
		return fail(403, "Architect role required")
	}
	return nil
}

// withTaskCodes: each row's task code (D17) as taskCode, in one query; none when the task has none or is out of scope.
func withTaskCodes(q *Request, rows []contract.ArtifactRow) error {
	ids := []string{}
	for _, r := range rows {
		if deref(r.TaskId) != "" {
			ids = append(ids, *r.TaskId)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	cs, err := q.db().ArtTaskCodes(q.ctx(), ids)
	code := map[string]*string{}
	for _, c := range cs {
		code[c.ID] = c.Code
	}
	for i := range rows {
		rows[i].TaskCode = code[deref(rows[i].TaskId)]
	}
	return err
}
