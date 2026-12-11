package main

import (
	"context"
	"io"
	"sync"
	"time"

	"fleet/contract"
)

var artifactTunnelBackoff = struct {
	sync.Mutex
	until map[string]time.Time
}{until: make(map[string]time.Time)}

func (c *transferClient) getArtifactCopies(ctx context.Context, legacyURL string, candidates []contract.ArtifactDownloadCandidate, read contract.HostArtifactGetRequest) (io.ReadCloser, *failure) {
	if len(candidates) == 0 {
		// An older coordinator and any already-journaled copy job still send one URL.
		candidates = []contract.ArtifactDownloadCandidate{{Url: legacyURL}}
	}
	last := retryf("no verified artifact copy could be read")
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, retryf("%s", err)
		}
		if candidate.StoreId != "" && !candidate.Loopback {
			artifactTunnelBackoff.Lock()
			wait := time.Now().Before(artifactTunnelBackoff.until[candidate.StoreId])
			if !wait {
				delete(artifactTunnelBackoff.until, candidate.StoreId)
			}
			artifactTunnelBackoff.Unlock()
			if wait {
				continue
			}
		}
		attempt, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(3*time.Second, cancel)
		r, f := c.storeDoContext(attempt, "GET", candidate.Url, nil)
		timer.Stop()
		if f == nil && attempt.Err() == nil {
			if candidate.StoreId != "" && read.ArtifactId != "" {
				// The bytes remain readable if the coordinator cannot record the observation.
				observed, stop := context.WithTimeout(ctx, 2*time.Second)
				_ = hostDelivery(observed, c.coordinator, c.url, c.token, contract.RouteArtifactsReadObserved.Path,
					contract.HostArtifactReadObservedRequest{HostId: c.host, Read: read, StoreId: candidate.StoreId})
				stop()
			}
			return &artifactDownloadBody{ReadCloser: r.Body, cancel: cancel}, nil
		}
		if r != nil {
			r.Body.Close()
		}
		if f == nil {
			f = &failure{retry: true, storeTransport: true, msg: "store request timed out"}
		}
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, retryf("%s", err)
		}
		if !candidate.Loopback && candidate.StoreId != "" && f.storeTransport {
			artifactTunnelBackoff.Lock()
			artifactTunnelBackoff.until[candidate.StoreId] = time.Now().Add(5 * time.Second)
			artifactTunnelBackoff.Unlock()
		}
		last = f
	}
	return nil, last
}

type artifactDownloadBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *artifactDownloadBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
