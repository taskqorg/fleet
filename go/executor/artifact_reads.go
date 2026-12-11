package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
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

func (c *transferClient) artifactDownloadView(req contract.HostArtifactGetRequest) (contract.ArtifactGetReply, *failure) {
	// Older replies can omit size. Keep their unknown length distinct from
	// the zero-byte length of a stored empty artifact.
	view := contract.ArtifactGetReply{Size: -1}
	route := contract.RouteArtifactsGet.Path
	raw, f := c.post(route, req)
	if f != nil {
		return view, f
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		return view, retryf("coordinator %s reply: %s", route, err)
	}
	return view, nil
}

func (c *transferClient) getArtifactCopies(ctx context.Context, legacyURL string, candidates []contract.ArtifactDownloadCandidate, read contract.HostArtifactGetRequest, size int64) (io.ReadCloser, *failure) {
	if len(candidates) == 0 {
		// Older coordinators and already-journaled copy jobs send one URL.
		candidates = []contract.ArtifactDownloadCandidate{{Url: legacyURL}}
	}
	download := &artifactDownload{ctx: ctx, client: c, candidates: candidates, request: read, size: size, idle: artifactBodyIdleTimeout}
	if f := download.nextCopy(); f != nil {
		return nil, f
	}
	return download, nil
}

// Another copy can replace a failed stream only before any bytes escape.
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
		if artifactURLExpired(candidate.Url) {
			last = permanentf("artifact download URL expired")
			continue
		}
		if candidate.StoreId != "" && !candidate.Loopback && tunnelBackingOff(candidate.StoreId) {
			d.retry = retryf("a verified artifact copy is waiting for store backoff")
			continue
		}
		body, f := d.client.openArtifactDownload(d.ctx, candidate.Url, d.size)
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

func artifactURLExpired(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	query := u.Query()
	signedAt, err := time.Parse("20060102T150405Z", query.Get("X-Amz-Date"))
	seconds, parseErr := strconv.ParseInt(query.Get("X-Amz-Expires"), 10, 64)
	return err == nil && parseErr == nil && seconds >= 0 && seconds <= 7*24*60*60 &&
		!time.Now().Before(signedAt.Add(time.Duration(seconds)*time.Second))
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
	if len(p) == 0 {
		return 0, nil
	}
	for {
		idle := d.idle
		if d.size >= 0 {
			left := d.size - d.offset
			p = p[:min(int64(len(p)), max(1, left))]
			if left == 0 {
				idle = min(idle, artifactOpenTimeout)
			}
		}
		n, err := d.stream.read(p, idle)
		if d.size >= 0 && int64(n) > d.size-d.offset {
			n, err = 0, errArtifactSize
		}
		switch err {
		case nil:
			d.offset += int64(n)
			return n, nil
		case io.EOF:
			if d.size < 0 || d.offset+int64(n) == d.size {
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
		if len(d.candidates) == 0 || d.offset != 0 {
			return 0, err
		}
		d.stream.Close()
		if f := d.nextCopy(); f != nil {
			return 0, f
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

// Opening includes the first byte, so an empty or stalled response can
// fall back before bytes reach the caller.
func (c *transferClient) openArtifactDownload(ctx context.Context, url string, size int64) (*artifactDownloadBody, *failure) {
	attempt, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(artifactOpenTimeout, cancel)
	headers := http.Header{"Accept-Encoding": {"identity"}}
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
	if res.StatusCode != http.StatusOK || size >= 0 && res.ContentLength > size {
		closeBody()
		return nil, permanentf("%s", errArtifactSize)
	}
	if res.ContentLength >= 0 && res.ContentLength < size {
		closeBody()
		return nil, retryf("%s", errArtifactSize)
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
			return nil, retryf("%s", errArtifactSize)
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
