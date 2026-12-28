package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

const storeProbeTimeout = 3 * time.Second

var errArtifactReadSize = errors.New("artifact copy size differs from its verified size")

type objectProbeKey struct{ store, object string }

type storeObserveKey struct {
	store *Store
	id    string
}

type storeObserveState struct {
	running bool
	pending bool
}

type objectProbe struct {
	done      chan struct{}
	size      int64
	err       error
	abandoned bool
}

var artifactSources = struct {
	sync.Mutex
	probes  map[objectProbeKey]*objectProbe
	backoff map[string]time.Time
	observe map[storeObserveKey]*storeObserveState
}{
	probes:  make(map[objectProbeKey]*objectProbe),
	backoff: make(map[string]time.Time),
	observe: make(map[storeObserveKey]*storeObserveState),
}

func storeBackingOff(id string) bool {
	artifactSources.Lock()
	defer artifactSources.Unlock()
	until := artifactSources.backoff[id]
	if time.Now().Before(until) {
		return true
	}
	delete(artifactSources.backoff, id)
	return false
}

func storeReadFailure(ctx context.Context, id string, err error) {
	if ctx.Err() != nil || !storeTransportFailure(err) {
		return
	}
	artifactSources.Lock()
	artifactSources.backoff[id] = time.Now().Add(5 * time.Second)
	artifactSources.Unlock()
}

func storeTransportFailure(err error) bool {
	var status *S3Error
	if errors.As(err, &status) {
		return status.Status >= 500 || status.Status == 401 || status.Status == 403 ||
			status.Status == 408 || status.Status >= 300 && status.Status < 400
	}
	var transport net.Error
	return errors.As(err, &transport) || errors.Is(err, io.ErrUnexpectedEOF)
}

func storeObjectObserved(ctx context.Context, a *App, s *StoreRow) {
	if s == nil || a == nil || a.store == nil {
		return
	}
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok && txWrites(tx) {
		afterCommit(backgroundRequest(ctx, a, tx), func() {
			scheduleStoreObjectObservation(ctx, a, s)
		})
		return
	}
	scheduleStoreObjectObservation(ctx, a, s)
}

// scheduleStoreObjectObservation runs verified-EOF freshness writes asynchronously off the
// HTTP transfer path, serializing concurrent updates per store via a dirty flag so no
// completed read's freshness evidence is dropped and concurrent reads do not contend on
// the store row lock.
func scheduleStoreObjectObservation(ctx context.Context, a *App, s *StoreRow) {
	k := storeObserveKey{store: a.store, id: s.ID}
	artifactSources.Lock()
	st := artifactSources.observe[k]
	if st != nil && st.running {
		st.pending = true
		artifactSources.Unlock()
		return
	}
	st = &storeObserveState{running: true}
	artifactSources.observe[k] = st
	artifactSources.Unlock()

	storeCopy := *s
	detached := context.WithoutCancel(ctx)
	go func() {
		for {
			_ = writeStoreObjectObservation(detached, a, &storeCopy)
			artifactSources.Lock()
			if !st.pending {
				st.running = false
				delete(artifactSources.observe, k)
				artifactSources.Unlock()
				return
			}
			st.pending = false
			artifactSources.Unlock()
		}
	}()
}

func writeStoreObjectObservation(ctx context.Context, a *App, s *StoreRow) error {
	ctx, cancel := context.WithTimeout(ctx, storeProbeTimeout)
	defer cancel()
	freshnessDone := startReadPhase(ctx, "result.freshness")
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		return q.db().ArtStoreObjectObserved(q.ctx(), s.ID)
	})
	freshnessDone(err)
	if err != nil {
		slog.Warn("store object observation failed", "store", s.ID, "err", err)
	}
	return err
}

// flushStoreObjectObservations writes any in-flight or queued verified-EOF freshness
// observations inside the caller's transaction before ArtStoresSweep evaluates the stale
// cutoff, so a serving store with a queued freshness write can never be swept unreachable.
func flushStoreObjectObservations(q *Request) error {
	if q == nil || q.app == nil || q.app.store == nil {
		return nil
	}
	var ids []string
	artifactSources.Lock()
	for k := range artifactSources.observe {
		if k.store == q.app.store {
			ids = append(ids, k.id)
		}
	}
	artifactSources.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		if err := q.db().ArtStoreObjectObserved(q.ctx(), id); err != nil {
			return err
		}
	}
	return nil
}

// objectSizeProbe never consults store backoff. Recovery needs an answer for
// this key, even when another key's request failed on the store.
func objectSizeProbe(ctx context.Context, a *App, s *StoreRow, key string) (int64, error) {
	k := objectProbeKey{s.ID, key}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		artifactSources.Lock()
		if probe := artifactSources.probes[k]; probe != nil {
			artifactSources.Unlock()
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-probe.done:
				if probe.abandoned {
					continue
				}
				return probe.size, probe.err
			}
		}
		probe := &objectProbe{done: make(chan struct{})}
		artifactSources.probes[k] = probe
		artifactSources.Unlock()

		observed := false
		if t, err := s3For(s, coordinatorLoopback(s)); err != nil {
			probe.err = err
		} else {
			attempt, cancel := context.WithTimeout(ctx, storeProbeTimeout)
			probe.size, probe.err = t.objectSize(attempt, s.Bucket, key,
				func(ctx context.Context, method, path string, q, h map[string]string, body []byte) (*http.Response, error) {
					reply, err := t.request(ctx, t.readClient, method, path, q, h, body)
					observed = observed || err == nil
					return reply, err
				})
			cancel()
		}
		probe.abandoned = probe.err != nil && ctx.Err() != nil
		if probe.err != nil && !coordinatorLoopback(s) {
			storeReadFailure(ctx, s.ID, probe.err)
		}
		artifactSources.Lock()
		delete(artifactSources.probes, k)
		close(probe.done)
		artifactSources.Unlock()
		if observed {
			storeObjectObserved(ctx, a, s)
		}
		return probe.size, probe.err
	}
}

func ownStore(s *StoreRow, hostID string) bool {
	return hostID != "" && s.HostID == hostID && deref(s.LocalEndpoint) != ""
}

func orderedSources(ctx context.Context, a *App, x *Artifact, hostID string) ([]StoreRow, error) {
	return orderedSourcesFor(ctx, a, x, hostID, nil)
}

func orderedSourcesFor(ctx context.Context, a *App, x *Artifact, hostID string, scope *Scope) ([]StoreRow, error) {
	var copies []StoreRow
	_, hasTx := ctx.Value(txKey{}).(pgx.Tx)
	if !hasTx || (scope != nil && scope.ProjectIDs == "*") {
		rows, err := connDB(ctx, a).ArtReadableStoreRows(ctx, x.ID)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		copies = storeRowsOf(rows)
	} else {
		ids, err := connDB(ctx, a).ArtReadableStores(ctx, x.ID)
		if err != nil || len(ids) == 0 {
			return nil, err
		}
		verified := make(map[string]bool, len(ids))
		for _, id := range ids {
			verified[id] = true
		}
		var all []StoreRow
		if scope != nil {
			all, err = storeListAllWithScope(ctx, a, *scope)
		} else {
			all, err = storeListAll(ctx, a)
		}
		if err != nil {
			return nil, err
		}
		for _, s := range all {
			if verified[s.ID] {
				copies = append(copies, s)
			}
		}
	}
	rank := func(s StoreRow) int {
		switch {
		case ownStore(&s, hostID) || hostID == "" && coordinatorLoopback(&s):
			return 0
		case s.State == "reachable":
			return 1
		case s.State == "full":
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(copies, func(i, j int) bool { return rank(copies[i]) < rank(copies[j]) })
	return copies, nil
}

func openArtifactCopy(ctx context.Context, a *App, copies []StoreRow, x *Artifact, rng []int64) (readCloser, error) {
	for _, s := range copies {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		local := coordinatorLoopback(&s)
		if !local && storeBackingOff(s.ID) {
			continue
		}
		body, err := openArtifactBody(ctx, &s, keyOf(x), x.Size, rng, local)
		if err == nil {
			body.observed = func() { storeObjectObserved(ctx, a, &s) }
			if !local {
				body.failed = func(err error) { storeReadFailure(ctx, s.ID, err) }
			}
			return body, nil
		}
		if !local {
			storeReadFailure(ctx, s.ID, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fail(503, "Artifact unavailable: no verified copy could be read")
}

func openArtifactBody(ctx context.Context, s *StoreRow, key string, size int64, rng []int64, local bool) (*observedArtifactBody, error) {
	clientDone := startReadPhase(ctx, "result.copy-client")
	t, err := s3For(s, local)
	clientDone(err)
	if err != nil {
		return nil, err
	}
	attempt, cancel := context.WithCancel(ctx)
	stopOpeningDeadline := artifactReadDeadline(storeProbeTimeout, cancel)
	res, err := t.request(attempt, t.readClient, "GET", t.path(s.Bucket, key), nil, readHeaders(rng), nil)
	if err != nil {
		timely := stopOpeningDeadline()
		cancel()
		if !timely && ctx.Err() == nil && errors.Is(err, context.Canceled) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	expected := size
	valid := res.StatusCode == http.StatusOK
	if len(rng) == 2 {
		expected = rng[1] - rng[0] + 1
		valid = res.StatusCode == http.StatusPartialContent &&
			res.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", rng[0], rng[1], size)
	}
	reader := bufio.NewReader(res.Body)
	if !valid || res.ContentLength >= 0 && res.ContentLength != expected {
		err = errArtifactReadSize
	} else {
		firstByteDone := startReadPhase(ctx, "result.first-byte")
		_, err = reader.Peek(1)
		if err == io.EOF {
			err = errArtifactReadSize
			if expected == 0 {
				err = nil
			}
		}
		firstByteDone(err)
	}
	if !stopOpeningDeadline() && ctx.Err() == nil && (err == nil || errors.Is(err, context.Canceled)) {
		err = context.DeadlineExceeded
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		res.Body.Close()
		return nil, err
	}
	return &observedArtifactBody{body: res.Body, reader: reader, cancel: cancel,
		endTimeout: min(t.idle, storeProbeTimeout), remaining: expected}, nil
}

// Stop a phase's deadline without cancelling the HTTP request when the phase
// finishes in time. The request context still owns caller cancellation.
func artifactReadDeadline(timeout time.Duration, cancel context.CancelFunc) func() bool {
	deadline, release := context.WithTimeout(context.Background(), timeout)
	stop := context.AfterFunc(deadline, cancel)
	return func() bool {
		timely := stop() && deadline.Err() == nil
		release()
		return timely
	}
}

// A full response (or the complete requested range) is evidence. A 2xx
// header alone cannot keep an unreachable store fresh.
type observedArtifactBody struct {
	body       io.ReadCloser
	reader     *bufio.Reader
	cancel     context.CancelFunc
	endTimeout time.Duration
	remaining  int64
	observed   func()
	failed     func(error)
}

func (r *observedArtifactBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := r.reader.Read(p[:min(int64(len(p)), max(1, r.remaining))])
	r.remaining -= int64(n)
	if r.remaining < 0 {
		return 0, errArtifactReadSize
	}
	if r.remaining == 0 && err == nil {
		// Keep the final byte until the response framing is complete. In
		// particular a chunked body may never send its terminating chunk.
		stopEndDeadline := artifactReadDeadline(r.endTimeout, r.cancel)
		_, err = r.reader.Peek(1)
		if !stopEndDeadline() {
			err = context.DeadlineExceeded
		} else if err == nil {
			err = errArtifactReadSize
		}
		if err != io.EOF {
			n = max(0, n-1)
		}
	}
	if err == io.EOF {
		if r.remaining != 0 {
			return n, errArtifactReadSize
		}
		if r.observed != nil {
			r.observed()
			r.observed = nil
		}
	} else if err != nil && r.failed != nil {
		r.failed(err)
	}
	return n, err
}

func (r *observedArtifactBody) Close() error {
	r.cancel()
	return r.body.Close()
}

func coordinatorLoopback(s *StoreRow) bool {
	return s.ID == coordinatorEventStoreID && deref(s.LocalEndpoint) != ""
}

func presignedCopies(copies []StoreRow, x *Artifact, hostID string, seconds int, query map[string]string) []contract.ArtifactDownloadCandidate {
	var candidates []contract.ArtifactDownloadCandidate
	for _, s := range copies {
		local := ownStore(&s, hostID)
		t, err := s3For(&s, local)
		if err == nil {
			candidates = append(candidates, contract.ArtifactDownloadCandidate{
				StoreId: s.ID, Loopback: local, Url: t.Presign("GET", s.Bucket, keyOf(x), seconds, query),
			})
		}
	}
	return candidates
}
