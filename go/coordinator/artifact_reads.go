package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sort"
	"sync"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

const storeProbeTimeout = 3 * time.Second

type objectProbeKey struct{ store, object string }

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
}{
	probes:  make(map[objectProbeKey]*objectProbe),
	backoff: make(map[string]time.Time),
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
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok && txWrites(tx) {
		afterCommit(backgroundRequest(ctx, a, tx), func() {
			writeStoreObjectObservation(ctx, a, s)
		})
		return
	}
	writeStoreObjectObservation(ctx, a, s)
}

func writeStoreObjectObservation(ctx context.Context, a *App, s *StoreRow) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeProbeTimeout)
	defer cancel()
	if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		return q.db().ArtStoreObjectObserved(q.ctx(), s.ID)
	}); err != nil {
		slog.Warn("store object observation failed", "store", s.ID, "err", err)
	}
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

		if t, err := s3For(s, coordinatorLoopback(s)); err != nil {
			probe.err = err
		} else {
			attempt, cancel := context.WithTimeout(ctx, storeProbeTimeout)
			probe.size, probe.err = t.objectSize(attempt, s.Bucket, key, t.once)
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
		if probe.err == nil && probe.size >= 0 {
			storeObjectObserved(ctx, a, s)
		}
		return probe.size, probe.err
	}
}

func ownStore(s *StoreRow, hostID string) bool {
	return hostID != "" && s.HostID == hostID && deref(s.LocalEndpoint) != ""
}

func orderedSources(ctx context.Context, a *App, x *Artifact, hostID string) ([]StoreRow, error) {
	ids, err := connDB(ctx, a).ArtReadableStores(ctx, x.ID)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	verified := make(map[string]bool, len(ids))
	for _, id := range ids {
		verified[id] = true
	}
	all, err := storeListAll(ctx, a)
	if err != nil {
		return nil, err
	}
	var copies []StoreRow
	for _, s := range all {
		if verified[s.ID] {
			copies = append(copies, s)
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
		t, err := s3For(&s, local)
		if err != nil {
			continue
		}
		body, err := t.getOnce(ctx, s.Bucket, keyOf(x), rng)
		if err == nil {
			expected := x.Size
			if len(rng) == 2 {
				expected = rng[1] - rng[0] + 1
			}
			return &observedArtifactBody{ReadCloser: body, remaining: expected, observed: func() {
				storeObjectObserved(ctx, a, &s)
			}}, nil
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

// A full response (or the complete requested range) is evidence. A 2xx
// header alone cannot keep an unreachable store fresh.
type observedArtifactBody struct {
	io.ReadCloser
	remaining int64
	observed  func()
}

func (r *observedArtifactBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.remaining -= int64(n)
	if err == io.EOF {
		if r.remaining != 0 {
			return n, io.ErrUnexpectedEOF
		}
		if r.observed != nil {
			r.observed()
			r.observed = nil
		}
	}
	return n, err
}

func coordinatorLoopback(s *StoreRow) bool {
	return s.ID == coordinatorEventStoreID && deref(s.LocalEndpoint) != ""
}

func presignedCopies(copies []StoreRow, x *Artifact, hostID string, seconds int, query map[string]string) ([]contract.ArtifactDownloadCandidate, *contract.ArtifactDownloadCandidate) {
	var candidates []contract.ArtifactDownloadCandidate
	legacy := -1
	legacyOwn := false
	for _, s := range copies {
		local := ownStore(&s, hostID)
		t, err := s3For(&s, local)
		if err == nil {
			ownHost := hostID != "" && s.HostID == hostID
			if s.State != "unreachable" && (legacy < 0 || ownHost && !legacyOwn ||
				ownHost == legacyOwn && s.ID < candidates[legacy].StoreId) {
				legacy, legacyOwn = len(candidates), ownHost
			}
			candidates = append(candidates, contract.ArtifactDownloadCandidate{
				StoreId: s.ID, Loopback: local, Url: t.Presign("GET", s.Bucket, keyOf(x), seconds, query),
			})
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	// Older hosts take one URL. Keep their prior local-first, then store-ID
	// order among non-unreachable stores.
	return candidates, &candidates[max(legacy, 0)]
}
