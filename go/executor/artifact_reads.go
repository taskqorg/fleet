package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"fleet/contract"
)

const artifactOpenTimeout = 3 * time.Second
const artifactBodyIdleTimeout = 60 * time.Second

var errArtifactSize = errors.New("artifact copy size differs from its verified size")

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
	download := &artifactDownload{ctx: ctx, client: c, candidates: candidates, request: read, size: size, idle: artifactBodyIdleTimeout}
	if f := download.nextCopy(); f != nil {
		return nil, f
	}
	return download, nil
}

// A failed stream resumes at the exact byte offset on another verified copy.
// The presigned URLs all name the same content hash.
type artifactDownload struct {
	ctx        context.Context
	client     *transferClient
	candidates []contract.ArtifactDownloadCandidate
	request    contract.HostArtifactGetRequest
	size       int64
	offset     int64
	idle       time.Duration

	current contract.ArtifactDownloadCandidate
	stream  *artifactDownloadBody
	retry   *failure
}

func (d *artifactDownload) nextCopy() *failure {
	var last *failure
	for len(d.candidates) > 0 {
		candidate := d.candidates[0]
		d.candidates = d.candidates[1:]
		if err := d.ctx.Err(); err != nil {
			return retryf("%s", err)
		}
		if candidate.StoreId != "" && !candidate.Loopback && tunnelBackingOff(candidate.StoreId) {
			d.retry = retryf("a verified artifact copy is waiting for store backoff")
			continue
		}
		body, f := d.client.openArtifactDownload(d.ctx, candidate.Url, d.offset, d.size)
		if f == nil {
			d.current, d.stream = candidate, body
			return nil
		}
		if err := d.ctx.Err(); err != nil {
			return retryf("%s", err)
		}
		d.recordFailure(candidate, f)
		last = f
	}
	if d.retry != nil {
		return d.retry
	}
	if last != nil {
		return last
	}
	return retryf("no verified artifact copy could be read")
}

func tunnelBackingOff(store string) bool {
	artifactTunnelBackoff.Lock()
	defer artifactTunnelBackoff.Unlock()
	if time.Now().Before(artifactTunnelBackoff.until[store]) {
		return true
	}
	delete(artifactTunnelBackoff.until, store)
	return false
}

func (d *artifactDownload) recordFailure(candidate contract.ArtifactDownloadCandidate, f *failure) {
	if d.ctx.Err() != nil {
		return
	}
	if candidate.StoreId != "" && f.storeTransport && !candidate.Loopback {
		artifactTunnelBackoff.Lock()
		artifactTunnelBackoff.until[candidate.StoreId] = time.Now().Add(5 * time.Second)
		artifactTunnelBackoff.Unlock()
	}
	if f.retry || candidate.StoreId != "" && f.storeTransport {
		d.retry = retryf("%s", f.msg)
	}
}

func (d *artifactDownload) Read(p []byte) (int, error) {
	for {
		n, err := d.stream.read(p, d.idle)
		d.offset += int64(n)
		switch err {
		case nil:
			return n, nil
		case io.EOF:
			if d.size < 0 || d.offset == d.size {
				d.observe()
				return n, err
			}
			err = errArtifactSize
		}
		if ctxErr := d.ctx.Err(); ctxErr != nil {
			return n, ctxErr
		}
		if err != errArtifactSize {
			d.recordFailure(d.current, &failure{retry: true, storeTransport: true, msg: err.Error()})
		}
		if len(d.candidates) == 0 || d.size >= 0 && d.offset >= d.size {
			return n, err
		}
		d.stream.Close()
		if f := d.nextCopy(); f != nil {
			return n, f
		}
		if n != 0 {
			return n, nil
		}
	}
}

func (d *artifactDownload) observe() {
	store := d.current.StoreId
	if store == "" || d.request.ArtifactId == "" {
		return
	}
	d.current.StoreId = ""
	ctx, stop := context.WithTimeout(d.ctx, 2*time.Second)
	defer stop()
	_ = hostDelivery(ctx, d.client.coordinator, d.client.url, d.client.token, contract.RouteArtifactsReadObserved.Path,
		contract.HostArtifactReadObservedRequest{HostId: d.client.host, Read: d.request, StoreId: store})
}

func (d *artifactDownload) Close() error { return d.stream.Close() }

// Opening includes the first byte. Resumed streams must return exactly the
// requested suffix, so a server ignoring Range cannot duplicate a prefix.
func (c *transferClient) openArtifactDownload(ctx context.Context, url string, offset, size int64) (*artifactDownloadBody, *failure) {
	attempt, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(artifactOpenTimeout, cancel)
	headers := http.Header{"Accept-Encoding": {"identity"}}
	if offset != 0 {
		headers.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, size-1))
	}
	res, f := c.storeDoContext(attempt, "GET", url, nil, headers)
	if f != nil {
		timer.Stop()
		cancel()
		return nil, f
	}
	closeBody := func() {
		timer.Stop()
		cancel()
		res.Body.Close()
	}
	if offset != 0 {
		want := fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size)
		if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Range") != want {
			closeBody()
			return nil, permanentf("store did not return the requested artifact range")
		}
	}

	reader := bufio.NewReader(res.Body)
	_, err := reader.Peek(1)
	timely := timer.Stop()
	if timely && attempt.Err() == nil {
		if err == nil || err == io.EOF && size <= 0 {
			return &artifactDownloadBody{body: res.Body, reader: reader, cancel: cancel}, nil
		}
		if err == io.EOF {
			closeBody()
			return nil, permanentf("%s", errArtifactSize)
		}
	}

	closeBody()
	if err == nil {
		err = context.DeadlineExceeded
	}
	return nil, &failure{retry: true, storeTransport: true, msg: "store body did not start: " + err.Error()}
}

type artifactDownloadBody struct {
	body   io.ReadCloser
	reader *bufio.Reader
	cancel context.CancelFunc
}

func (b *artifactDownloadBody) read(p []byte, idle time.Duration) (int, error) {
	timer := time.AfterFunc(idle, b.cancel)
	n, err := b.reader.Read(p)
	// Stop the transport idle timer before the caller processes these bytes.
	if !timer.Stop() {
		return n, context.DeadlineExceeded
	}
	return n, err
}

func (b *artifactDownloadBody) Close() error {
	b.cancel()
	return b.body.Close()
}
