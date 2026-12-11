package main

import (
	"bufio"
	"context"
	"io"
	"sync"
	"time"

	"fleet/contract"
)

const artifactOpenTimeout = 3 * time.Second
const artifactBodyIdleTimeout = 60 * time.Second

var artifactTunnelBackoff = struct {
	sync.Mutex
	until map[string]time.Time
}{until: make(map[string]time.Time)}

func (c *transferClient) getArtifactCopies(ctx context.Context, legacyURL string, candidates []contract.ArtifactDownloadCandidate, read contract.HostArtifactGetRequest, size int64) (io.ReadCloser, *failure) {
	if len(candidates) == 0 {
		// Older coordinators and already-journaled copy jobs send one URL.
		candidates = []contract.ArtifactDownloadCandidate{{Url: legacyURL}}
		size = -1
	}
	var last, retry *failure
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
				retry = retryf("a verified artifact copy is waiting for store backoff")
				continue
			}
		}
		body, f := c.openArtifactDownload(ctx, candidate, size)
		if f == nil {
			if candidate.StoreId != "" && read.ArtifactId != "" {
				body.observed = func() {
					// The delivered bytes stand even when the coordinator cannot record the observation.
					observed, stop := context.WithTimeout(ctx, 2*time.Second)
					defer stop()
					_ = hostDelivery(observed, c.coordinator, c.url, c.token, contract.RouteArtifactsReadObserved.Path,
						contract.HostArtifactReadObservedRequest{HostId: c.host, Read: read, StoreId: candidate.StoreId})
				}
			}
			return body, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, retryf("%s", err)
		}
		if !candidate.Loopback && candidate.StoreId != "" && f.storeTransport {
			artifactTunnelBackoff.Lock()
			artifactTunnelBackoff.until[candidate.StoreId] = time.Now().Add(5 * time.Second)
			artifactTunnelBackoff.Unlock()
		}
		if f.retry || candidate.StoreId != "" && f.storeTransport {
			retry = retryf("%s", f.msg)
		}
		last = f
	}
	if retry != nil {
		return nil, retry
	}
	if last != nil {
		return nil, last
	}
	return nil, retryf("no verified artifact copy could be read")
}

// Opening includes the first byte, so a header-only stall still permits
// fallback before the caller consumes bytes from this candidate.
func (c *transferClient) openArtifactDownload(ctx context.Context, candidate contract.ArtifactDownloadCandidate, size int64) (*artifactDownloadBody, *failure) {
	attempt, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(artifactOpenTimeout, cancel)
	res, f := c.storeDoContext(attempt, "GET", candidate.Url, nil)
	if f != nil {
		timer.Stop()
		cancel()
		return nil, f
	}

	reader := bufio.NewReader(res.Body)
	_, err := reader.Peek(1)
	timely := timer.Stop()
	if timely && attempt.Err() == nil && (err == nil || err == io.EOF && size <= 0) {
		return &artifactDownloadBody{body: res.Body, reader: reader, cancel: cancel, remaining: size, sizeKnown: size >= 0}, nil
	}

	cancel()
	res.Body.Close()
	if err == nil {
		err = context.DeadlineExceeded
	}
	return nil, &failure{retry: true, storeTransport: true, msg: "store body did not start: " + err.Error()}
}

type artifactDownloadBody struct {
	body      io.ReadCloser
	reader    *bufio.Reader
	cancel    context.CancelFunc
	remaining int64
	sizeKnown bool
	observed  func()
}

func (b *artifactDownloadBody) Read(p []byte) (int, error) {
	timer := time.AfterFunc(artifactBodyIdleTimeout, b.cancel)
	n, err := b.reader.Read(p)
	// Stop the transport idle timer before the caller processes these bytes.
	timely := timer.Stop()
	b.remaining -= int64(n)
	if !timely && (err == nil || err == io.EOF) {
		return n, context.DeadlineExceeded
	}
	if err == io.EOF {
		if b.sizeKnown && b.remaining != 0 {
			return n, io.ErrUnexpectedEOF
		}
		if b.observed != nil {
			b.observed()
			b.observed = nil
		}
	}
	return n, err
}

func (b *artifactDownloadBody) Close() error {
	b.cancel()
	return b.body.Close()
}
