package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

const (
	requestBytes    = 1 << 20
	refusedBytes    = 64 << 10
	refusedPatience = 2 * time.Second
	providerBytes   = 16 << 20
	inFlightCalls   = 16
	// File tools (fleet-connections.md §9): defaults for a connection's limits that leave stallMs or answerMs out.
	defaultStall    = 60 * time.Second
	defaultAnswer   = 120 * time.Second
	copyBytes       = 32 << 10
	defaultSQLReads = 8
)

func nowMs() int64 { return time.Now().UnixMilli() }

func sha(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func isName(text string) bool {
	if text == "" || len(text) > 64 {
		return false
	}
	for _, c := range []byte(text) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func isHex(text string, length int) bool {
	if len(text) != length {
		return false
	}
	_, err := hex.DecodeString(text)
	return err == nil
}

func logf(format string, args ...any) { fmt.Fprintf(os.Stderr, "fleet-gateway: "+format+"\n", args...) }

func ptr[T any](v T) *T { return &v }

func contains(list []string, item string) bool {
	for _, x := range list {
		if x == item {
			return true
		}
	}
	return false
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---------------------------------------------------------------- configuration

type config struct {
	Listen                string `json:"listen"`
	Snapshot              string `json:"snapshot"`
	KeysDir               string `json:"keys_dir"`
	StateDir              string `json:"state_dir"`
	RequestTimeoutMs      uint64 `json:"request_timeout_ms"`
	DrainTimeoutMs        uint64 `json:"drain_timeout_ms"`
	HandoffDrainTimeoutMs uint64 `json:"handoff_drain_timeout_ms"`
	MaxConcurrentSQLReads int64  `json:"max_concurrent_sql_reads"`
	requestTimeout        time.Duration
	drainTimeout          time.Duration
	handoffDrainTimeout   time.Duration
	refreshEvery          time.Duration // snapshot poll; tests shorten it
}

func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	// ponytail: 10 minutes covers every bounded operation deadline; an upload that still progresses then is cut and reads
	// unknown. Raise it with TimeoutStopSec in deploy/infrastructure/fleet-gateway-handoff.conf.
	c := &config{RequestTimeoutMs: 30_000, DrainTimeoutMs: 35_000, HandoffDrainTimeoutMs: 600_000}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	for name, value := range map[string]string{"snapshot": c.Snapshot, "keys_dir": c.KeysDir, "state_dir": c.StateDir} {
		if value == "" {
			return nil, fmt.Errorf("config %s is required", name)
		}
	}
	c.requestTimeout = time.Duration(c.RequestTimeoutMs) * time.Millisecond
	c.drainTimeout = time.Duration(c.DrainTimeoutMs) * time.Millisecond
	c.handoffDrainTimeout = time.Duration(c.HandoffDrainTimeoutMs) * time.Millisecond
	c.refreshEvery = time.Second
	return c, nil
}

// ---------------------------------------------------------------- service

type disabledKey struct {
	status int
	at     int64
}

type cooldownKey struct {
	until int64
	setAt int64
}

type gateway struct {
	config      *config
	access      accessLinks // project access logins (access.go)
	client      *http.Client
	snapshot    atomic.Pointer[snapshot]
	refreshLock sync.Mutex
	seen        os.FileInfo // the snapshot file last read
	rejected    atomic.Uint64
	// Key values by fingerprint, read from <keys_dir>/<connection>/<fingerprint> when a snapshot names them.
	values sync.Map
	// App signing keys and installation tokens are process-local, keyed by fingerprint.
	githubApps sync.Map
	keyEnds    sync.Map // the last answer about each key's end day (usageReport)
	// Keys the provider refused here, persisted in <state>/disabled-keys.
	disabledLock sync.Mutex
	disabled     map[string]disabledKey
	// Keys temporarily cooling down after a configured failover status.
	cooldownLock sync.Mutex
	cooldown     map[string]cooldownKey
	// In-memory per-key selection count for least_used balancing.
	usedLock    sync.Mutex
	used        map[string]int64
	currentLock sync.Mutex
	current     map[string]int
	spool       *spool
	draining    atomic.Bool
	started     time.Time
	calls       atomic.Uint64
	// File calls in flight (/healthz transfers), and the cancel of each upload still staging, by call id: a stop
	// refuses those with draining, since nothing reached the provider yet.
	transfers       atomic.Int64
	handling        atomic.Int64 // /v1/call requests in their handler
	callSlots       chan struct{}
	sqlReads        atomic.Int64 // admitted SQL reads through the response write
	stagingLock     sync.Mutex
	staging         map[string]func()
	uploadSpaceLock sync.Mutex
	uploadReserved  uint64
}

func newGateway(c *config) (*gateway, error) {
	if err := os.MkdirAll(c.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("state directory: %w", err)
	}
	// Staged uploads live under <state>/files; a crash leaves *.part files, removed here.
	files := filepath.Join(c.StateDir, "files")
	if err := os.MkdirAll(files, 0o700); err != nil {
		return nil, fmt.Errorf("files directory: %w", err)
	}
	if left, _ := filepath.Glob(filepath.Join(files, "*.part")); len(left) > 0 {
		for _, part := range left {
			os.Remove(part)
		}
		logf("removed %d staged upload(s) left by an earlier process", len(left))
	}
	g := &gateway{config: c, disabled: map[string]disabledKey{}, cooldown: map[string]cooldownKey{}, used: map[string]int64{}, current: map[string]int{}, started: time.Now(), staging: map[string]func(){}, callSlots: make(chan struct{}, inFlightCalls),
		// Redirects are never followed: a 307/308 resends the method and body, which could charge a call twice.
		client: obs.Client("provider", &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 64}})}
	if err := os.MkdirAll(g.uploadDir(), 0o700); err != nil {
		return nil, fmt.Errorf("resumable directory: %w", err)
	}
	if err := syncDir(c.StateDir); err != nil {
		return nil, err
	}
	if text, err := os.ReadFile(filepath.Join(c.StateDir, "disabled-keys")); err == nil {
		for _, line := range strings.Split(string(text), "\n") {
			var id string
			var d disabledKey
			if n, _ := fmt.Sscanf(line, "%s %d %d", &id, &d.status, &d.at); n == 3 {
				g.disabled[id] = d
			}
		}
	}
	// The coordinator's file when valid, else this gateway's own retained copy of the last valid one.
	good := filepath.Join(c.StateDir, "snapshot.good.json")
	g.seen, _ = os.Stat(c.Snapshot) // stat before reading so a concurrent rename cannot hide a newer snapshot
	data, s, err := readSnapshot(c.Snapshot)
	if err == nil {
		if err := writeAtomic(good, data); err != nil {
			return nil, fmt.Errorf("retain snapshot: %w", err)
		}
	} else {
		var retained error
		if _, s, retained = readSnapshot(good); retained != nil {
			return nil, fmt.Errorf("no usable snapshot: coordinator: %v; retained: %v", err, retained)
		}
		logf("snapshot refused (%v); serving the retained copy", err)
	}
	if g.spool, err = openSpool(c.StateDir); err != nil {
		return nil, err
	}
	g.maintainUploads(time.Now())
	g.loadValues(s)
	g.snapshot.Store(s)
	return g, nil
}

type usageReportReply struct {
	At   int64            `json:"at"`
	Keys []usageReportRow `json:"keys"`
	Ends []usageReportRow `json:"ends"`
}

type usageReportRow struct {
	Connection string   `json:"connection"`
	Key        string   `json:"key"`
	Usage      *float64 `json:"usage"`
	Cycle      *float64 `json:"cycle,omitempty"`
	Unknown    string   `json:"unknown,omitempty"`
	ExpiresAt  *string  `json:"expiresAt,omitempty"`
	readAt     time.Time
}

// usageReport probes provider usage for active and disabled keys with a value (reconcile, §2). Once a day it also asks
// GitLab on which day each active key ends, and keeps that day alone. Without an answer the next report asks again.
func (g *gateway) usageReport(ctx context.Context) usageReportReply {
	s := g.snapshot.Load()
	rows, ends := []usageReportRow{}, []usageReportRow{}
	for name, c := range s.Connections {
		p := s.Providers[c.Provider]
		path, end := "/api/v4/personal_access_tokens/self", c.Provider == "gitlab"
		if !end && (p.Usage == nil || p.Usage.Path == "" || p.Usage.Field == "") {
			continue
		}
		if !end {
			path = p.Usage.Path
		}
		for _, k := range c.Keys {
			value, ok := g.value(k.Id)
			if k.State == "draining" || k.State == "retired" || end && k.State != "active" || !ok {
				continue
			}
			if held, ok := g.keyEnds.Load(k.Id); ok && end && time.Since(held.(usageReportRow).readAt) < 24*time.Hour {
				ends = append(ends, held.(usageReportRow))
				continue
			}
			row := usageReportRow{Connection: name, Key: k.Id}
			response, data, err := g.send(ctx, "GET", providerURL(p, value, path), deref(p.KeyHeader), keyInHeader(p, value), body{}, nil)
			switch {
			case errors.Is(err, context.DeadlineExceeded) && response == nil:
				row.Unknown = "usage request timed out"
			case response == nil:
				row.Unknown = fmt.Sprintf("usage request: %v", err)
			case response.StatusCode < 200 || response.StatusCode > 299:
				row.Unknown = fmt.Sprintf("usage HTTP %d", response.StatusCode)
			case err != nil:
				row.Unknown = "usage body cut off, too large or too slow"
			case end:
				var token map[string]json.RawMessage
				if json.Unmarshal(data, &token) != nil || json.Unmarshal(token["expires_at"], &row.ExpiresAt) != nil {
					row.Unknown = "usage reply has no expires_at"
				} else {
					row.readAt = time.Now()
					g.keyEnds.Store(k.Id, row)
				}
			default:
				if number, ok := floatAt(data, p.Usage.Field); ok {
					row.Usage = &number
					if p.Usage.Cycle != nil {
						if cycle, ok := floatAt(data, *p.Usage.Cycle); ok {
							row.Cycle = &cycle
						}
					}
				} else {
					row.Unknown = "usage reply has no " + p.Usage.Field
				}
			}
			if end {
				ends = append(ends, row)
			} else {
				rows = append(rows, row)
			}
		}
	}
	return usageReportReply{At: nowMs(), Keys: rows, Ends: ends}
}

type healthReply struct {
	CallFailureClasses int64                              `json:"callFailureClasses"`
	Status             string                             `json:"status"`
	Version            string                             `json:"version"`
	UptimeS            int                                `json:"uptime_s"`
	Snapshot           healthSnapshot                     `json:"snapshot"`
	Keys               healthKeys                         `json:"keys"`
	Spool              healthSpool                        `json:"spool"`
	Limits             map[string]*contract.GatewayLimits `json:"limits"`
	Transfers          int64                              `json:"transfers"`
}

type healthSnapshot struct {
	Revision string `json:"revision"`
	AgeS     int64  `json:"age_s"`
	Tokens   int    `json:"tokens"`
	Rejected uint64 `json:"rejected"`
}

type healthKeys struct {
	Total    int `json:"total"`
	Usable   int `json:"usable"`
	Disabled int `json:"disabled"`
}

type healthSpool struct {
	Lost         uint64 `json:"lost"`
	LostRecorded bool   `json:"lostRecorded"`
}

func (g *gateway) health() healthReply {
	s := g.snapshot.Load()
	keys, usable := 0, 0
	limits := map[string]*contract.GatewayLimits{}
	for name, c := range s.Connections {
		keys += len(c.Keys)
		usable += len(g.usable(c))
		if c.Limits != nil {
			limits[name] = c.Limits
		}
	}
	status := "ok"
	if g.draining.Load() {
		status = "draining"
	}
	g.disabledLock.Lock()
	disabled := len(g.disabled)
	g.disabledLock.Unlock()
	return healthReply{
		CallFailureClasses: contract.CallFailureClassesVersion,
		Status:             status,
		Version:            version,
		UptimeS:            int(time.Since(g.started).Seconds()),
		Snapshot: healthSnapshot{
			Revision: s.revision,
			AgeS:     max(nowMs()-s.GeneratedMs, 0) / 1000,
			Tokens:   len(s.tokens),
			Rejected: g.rejected.Load(),
		},
		Keys: healthKeys{
			Total:    keys,
			Usable:   usable,
			Disabled: disabled,
		},
		Spool: healthSpool{
			Lost:         g.spool.lost.Load(),
			LostRecorded: g.spool.lostRecorded.Load(),
		},
		Limits:    limits,
		Transfers: g.transfers.Load(),
	}
}

func bearer(r *http.Request) (string, bool) {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return strings.TrimSpace(value), ok
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.URL.Path == "/healthz" {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, g.health())
		return
	}
	// Loopback only: Caddy forwards /v1/call/* alone, so remote callers never reach this.
	if r.Method == "GET" && r.URL.Path == "/v1/usage" {
		t, ok := bearer(r)
		expected := g.snapshot.Load().UsageTokenSha256
		if !ok || expected == "" || sha(t) != expected {
			writeJSON(w, 401, map[string]string{"error": "unauthenticated", "reason": "the coordinator's usage token is required"})
			return
		}
		writeJSON(w, 200, g.usageReport(r.Context()))
		return
	}
	if r.Method == "POST" && r.URL.Path == tokenSpecsPath {
		g.serveTokenSpecs(w, r)
		return
	}
	route, _ := strings.CutPrefix(r.URL.Path, "/v1/call/")
	connectionName, toolName, found := strings.Cut(route, "/")
	toolName, meshyV2Read := strings.CutSuffix(toolName, contract.MeshyV2ReadSuffix)
	if r.Method != "POST" || !found || !strings.HasPrefix(r.URL.Path, "/v1/call/") || !isName(connectionName) || !isName(toolName) {
		writeJSON(w, 404, map[string]string{"error": "not-found", "reason": "unknown route"})
		return
	}
	g.handling.Add(1)
	defer g.handling.Add(-1)
	startedMs := nowMs()
	q := &request{id: fmt.Sprintf("%x-%x-%x", startedMs, os.Getpid(), g.calls.Add(1)-1), connection: connectionName, tool: toolName,
		startedMs: startedMs, begun: time.Now(), meshyV2Read: meshyV2Read}
	admissionID := q.id
	if t, ok := bearer(r); ok {
		q.run, q.bearer = g.authenticate(t), t
		if nonce := r.Header.Get(contract.GatewayWriteNonceHeader); (q.tool == "sql_execute" || q.tool == "site_call" || q.run != nil && q.run.AgentHub != nil && *q.run.AgentHub) && isHex(nonce, 32) {
			q.id = contract.GatewayWriteCallID(t, nonce)
		}
	}
	defer func() { obs.From(r.Context()).Set("fleet.call_id", q.id) }()
	if q.run != nil {
		// Take a slot before reading the body, and keep it through the spool and reply.
		// A slow provider or caller must not multiply the gateway's largest working buffers.
		wait, cancel := context.WithTimeout(r.Context(), g.config.requestTimeout)
		defer cancel()
		select {
		case g.callSlots <- struct{}{}:
			defer func() { <-g.callSlots }()
			cancel()
		case <-wait.Done():
			// No effect reached the provider. Reserve the nonce's call ID for
			// the retry that acquires a slot and can report the effect.
			q.id = admissionID
			if r.Context().Err() == nil {
				w.Header().Set("Connection", "close")
				g.finish(w, q, refusal(503, "error", contract.GatewayBusyCode, "the gateway is busy; retry later"), nil)
			} else {
				// The request reached the gateway but never acquired an admission slot.
				line := g.line(q, refusal(499, "error", "caller-cancelled", "the caller left while waiting for admission"))
				g.spool.append(line)
				obs.MarkDecision(w, line.ServiceDecision())
			}
			return
		}
	}
	// The tool is resolved before the body is read: an upload's body is the file, read only once the call is admitted.
	q.fileClient = r.Header.Get("X-Fleet-File-Client") == "1"
	g.resolve(q)
	// Only a registered tool is named: the request's span and the provider calls under it.
	if q.offered {
		ctx := obs.WithLabels(obs.WithLabels(r.Context(), "fleet.connection", q.connection), "fleet.tool", q.tool)
		obs.From(ctx).Set("fleet.connection", q.connection)
		obs.From(ctx).Set("fleet.tool", q.tool)
		r = r.WithContext(ctx)
	}
	if q.offered && q.t.File != nil && *q.t.File == contract.GatewayFileModeUpload {
		if r.Header.Get(contract.UploadModeHeader) != "" {
			g.serveResumableUpload(w, r, q)
		} else {
			g.serveUpload(w, r, q)
		}
		return
	}
	// Read the body before any refusal: closing on unread bytes resets the connection and loses the caller's reason.
	// Unauthenticated callers get a small, short read, so a slow or large body cannot hold the gateway.
	limit, patience := int64(refusedBytes), refusedPatience
	if q.run != nil {
		limit, patience = requestBytes, g.config.requestTimeout
	}
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(patience))
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	http.NewResponseController(w).SetReadDeadline(time.Time{})
	// A pause, budget block or tool change published while the body arrived applies to this call.
	g.resolve(q)
	a := admit(q)
	if a == nil && q.t.File != nil && *q.t.File == contract.GatewayFileModeUpload {
		// The tool became an upload tool while this JSON body arrived.
		a = refusal(400, "error", "file-expected", "an upload tool takes the file bytes as application/octet-stream with X-Fleet-Args")
	}
	if a == nil {
		if q.isSQLRead() {
			limit := g.config.MaxConcurrentSQLReads
			if limit <= 0 {
				limit = defaultSQLReads
			}
			if g.sqlReads.Add(1) > limit {
				g.sqlReads.Add(-1)
				g.finish(w, q, refusal(503, "error", contract.SQLReadBusy, "the gateway is busy with SQL reads; retry after earlier reads finish"), nil)
				return
			}
			defer g.sqlReads.Add(-1)
		}
		if q.connection == "telegram" && q.tool == "get_updates" {
			w.Header().Set(contract.GatewayAdmissionHeader, strconv.FormatInt(nowMs(), 10))
		}
		if a = g.serveJSON(w, r, q, raw, readErr); a == nil {
			return // a download streamed, with its started and completed spool lines
		}
	}
	g.finish(w, q, a, nil)
}

// spanRoute names a request's span by a known route, never by what the caller sent.
func spanRoute(r *http.Request) string {
	switch p := r.URL.Path; {
	case p == "/healthz" || p == "/v1/usage" || p == tokenSpecsPath:
		return r.Method + " " + p
	case strings.HasPrefix(p, "/v1/call/"):
		return r.Method + " /v1/call"
	}
	return "unmatched"
}

// serve answers on listener until stop closes, then drains for drain_timeout.
func serve(c *config, listener net.Listener, stop <-chan struct{}) error {
	spanDir := filepath.Join(c.StateDir, "spans")
	obs.SetSink(obs.Spool(spanDir)) // the coordinator drains it
	g, err := newGateway(c)
	if err != nil {
		listener.Close()
		return err
	}
	// serve returns only after the refresh loop has stopped: a refresh still writing state_dir would outlive the call.
	done, refreshed := make(chan struct{}), make(chan struct{})
	defer func() { close(done); <-refreshed }()
	errtrack.Go("gateway.refresh", func() {
		defer close(refreshed)
		tick := time.NewTicker(c.refreshEvery)
		drops := time.NewTicker(time.Minute)
		expire := time.NewTicker(time.Hour)
		defer tick.Stop()
		defer drops.Stop()
		defer expire.Stop()
		for {
			select {
			case <-tick.C:
				g.refresh(false)
			case <-drops.C:
				if lock := obs.LockSpool(spanDir); lock != nil {
					capDrops, counted := obs.SpoolCapDrops(lock)
					lock.Close()
					if counted {
						_, span := obs.Start(context.Background(), "telemetry.drops", obs.KindCheck)
						span.Set("fleet.span_dropped", strconv.FormatUint(capDrops+obs.SpoolLost(spanDir), 10))
						span.EndReading()
					}
				}
			case now := <-expire.C:
				g.maintainUploads(now)
			case <-done:
				return
			}
		}
	})
	// obs.Handler, as in the coordinator: a handler's panic reaches Bugsink through the errtrack hook.
	server := &http.Server{Handler: obs.Handler(g, spanRoute), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	errtrack.Go("gateway.serve", func() { served <- server.Serve(listener) })
	fmt.Printf("fleet-gateway: serving on %s\n", listener.Addr())
	notifyReady()
	select {
	case err := <-served:
		return err
	case <-stop:
	}
	// Stop accepting first. When another gateway then answers on the address (an update's handoff), it takes every new
	// call, and the accepted ones, staging uploads included, finish here within the longer drain.
	server.SetKeepAlivesEnabled(false) // an open connection carries no further call
	listener.Close()
	<-served // Serve dropped the listener, so Shutdown does not close it again and report that as a failed drain
	timeout := c.drainTimeout
	if g.handling.Load() > 0 && served200(listener.Addr().String()) {
		timeout = c.handoffDrainTimeout
		fmt.Printf("fleet-gateway: another gateway serves; finishing %d accepted call(s)\n", g.handling.Load())
	} else {
		// Uploads still staging answer draining at once (nothing reached the provider); posts in flight finish within the drain.
		g.stagingLock.Lock()
		g.draining.Store(true)
		for _, cancel := range g.staging {
			cancel()
		}
		g.stagingLock.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if server.Shutdown(ctx) != nil {
		logf("drain timed out; remaining calls are cut")
		server.Close()
		// A cut call still writes its spool line (a post cut at the drain end may have been stored).
		for end := time.Now().Add(5 * time.Second); g.handling.Load() > 0 && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
	}
	fmt.Printf("fleet-gateway: drained, lost spool lines: %d\n", g.spool.lost.Load())
	return nil
}

// served200: a gateway answers /healthz on address. The caller's own listener is closed, so the answer is a sibling's.
func served200(address string) bool {
	client := obs.Client("sibling", &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}})
	response, err := client.Get("http://" + address + "/healthz")
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}

// notifyReady tells systemd (Type=notify, fleet-gateway-next.service) that the snapshot and spool are loaded and the
// socket is served. A no-op without NOTIFY_SOCKET.
func notifyReady() {
	socket := os.Getenv("NOTIFY_SOCKET")
	if socket == "" {
		return
	}
	connection, err := net.Dial("unixgram", socket)
	if err == nil {
		_, err = connection.Write([]byte("READY=1"))
		connection.Close()
	}
	if err != nil {
		logf("readiness not reported: %v", err)
	}
}
