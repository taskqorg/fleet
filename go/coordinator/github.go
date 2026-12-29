// GitHub reads for the coordinator's own screens (Delivery, Runners): one tool of the github provider (providers.go),
// cached here so browsers never call GitHub. With the github connection the read goes through fleet-gateway with a
// token minted for it (revoked after, recorded as a tool_run like any call); without it the coordinator reads the
// public fleet repository unauthenticated, 60 requests an hour per address, so its cache lives longer.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fleet/contract"
	"fleet/githubapp"
	"fleet/obs"
	"fleet/projectpublisher"
)

// githubPublicRepo: the one repository read without a key.
const githubPublicRepo = "taskqorg/fleet"

var errGitHubAppAuth = errors.New("GitHub App authentication failed")

// keyedEntry holds the per-key mutex and active holder/waiter reference count for keyedLock.
type keyedEntry struct {
	sem  chan struct{} // capacity 1: a held slot is the lock, so a waiter can give up with its context
	refs int
}

// keyedLock serializes callers per key and removes idle entries once the last holder or waiter unlocks.
type keyedLock struct {
	mu      sync.Mutex
	entries map[string]*keyedEntry
}

// lockCtx waits for the key and gives up with ctx's error when ctx ends first.
func (k *keyedLock) lockCtx(ctx context.Context, key string) (func(), error) {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = map[string]*keyedEntry{}
	}
	e := k.entries[key]
	if e == nil {
		e = &keyedEntry{sem: make(chan struct{}, 1)}
		k.entries[key] = e
	}
	e.refs++
	k.mu.Unlock()
	release := func() {
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
	return func() {
		<-e.sem
		release()
	}, nil
}

var (
	githubMu    sync.Mutex // guards githubCache and githubRefused, never held across a read
	githubCache = map[string]githubCached{}
	githubLocks keyedLock
	// githubRefused: when the key last failed per tool (guarded by githubMu); for 5 min that tool of the public
	// repository is read publicly, so a key without a permission does not add a failed gateway call to every read.
	githubRefused = map[string]time.Time{}
)

// githubOnce: the cached reply of key when younger than ttl, else fetch's, stored when keep says so. Reads of one key
// run one at a time (a concurrent miss waits and gets the first one's reply); different keys never wait on each other,
// so a slow screen (Runners reads jobs run by run) does not hold up Delivery's pass.
func githubOnce(ctx context.Context, key string, ttl time.Duration, fetch func() ([]byte, error), keep func(error) bool) ([]byte, error) {
	observedAt, _ := ctx.Value(forgeReadAtKey{}).(*time.Time)
	startedAt, _ := ctx.Value(forgeStartedAtKey{}).(*time.Time)
	_, wait := deliverySpan(ctx, "forge-cache-wait")
	unlock, err := githubLocks.lockCtx(ctx, key)
	wait.End(err)
	if err != nil {
		return nil, err
	}
	defer unlock()
	githubMu.Lock()
	if len(githubCache) > 2000 {
		// ponytail: run_jobs adds a key per run; drop entries past every ttl (5 min).
		for k, c := range githubCache {
			if time.Since(c.at) > 10*time.Minute {
				delete(githubCache, k)
			}
		}
	}
	c, ok := githubCache[key]
	githubMu.Unlock()
	if ok && time.Since(c.at) < ttl {
		if startedAt != nil {
			*startedAt = c.startedAt
		}
		if observedAt != nil {
			*observedAt = c.at
		}
		return c.body, c.err
	}
	start := time.Now()
	body, err := fetch()
	at := time.Now()
	if startedAt != nil {
		*startedAt = start
	}
	if observedAt != nil {
		*observedAt = at
	}
	if keep(err) {
		githubMu.Lock()
		githubCache[key] = githubCached{at: at, body: body, err: err, startedAt: start}
		githubMu.Unlock()
	}
	return body, err
}

type forgeReadAtKey struct{}
type forgeStartedAtKey struct{}

type githubCached struct {
	startedAt time.Time
	at        time.Time
	body      []byte
	err       error
}

// githubConnectionOf: the connection holding the key for a repository owner, its row and whether the gateway can serve
// it (configured, intake open, an active key). GitHub credentials are scoped to one owner, so another owner's
// repositories use connection github-<owner> (lower case) when it exists, else github.
// An owner connection that cannot serve (no active key yet, intake closed) falls back to github.
func githubConnectionOf(q *Request, owner string) (name string, c *apiConnection, keyed bool, err error) {
	serves := func(n string) (*apiConnection, bool, error) {
		c, err := apiConnectionMaybe(q, "connection:"+n)
		if err != nil || c == nil || gatewayURL() == "" || c.Intake != "all" {
			return c, false, err
		}
		active, err := q.db().ConnHasActiveKey(q.ctx(), n)
		return c, active, err
	}
	if n := "github-" + strings.ToLower(owner); connName.MatchString(n) {
		if c, keyed, err = serves(n); err != nil || keyed {
			return n, c, keyed, err
		}
	}
	c, keyed, err = serves("github")
	return "github", c, keyed, err
}

// githubToolPath fills the catalogue path for public reads and cache keys.
func githubToolPath(tool string, args map[string]string) (string, error) {
	spec := gatewayProviders["github"].Tools[tool]
	if spec.Path == "" {
		return "", fmt.Errorf("github has no tool %s", tool)
	}
	pairs := []string{}
	for k, v := range args {
		if slices.Contains(spec.PathSegmentFields, k) {
			v = url.PathEscape(v)
		}
		pairs = append(pairs, "{"+k+"}", v)
	}
	path := strings.NewReplacer(pairs...).Replace(spec.Path)
	if strings.Contains(path, "{") {
		return "", fmt.Errorf("github %s: a path field is missing", tool)
	}
	return path, nil
}

// githubReadKey names a keyed read in the cache: its path, and for a GraphQL read (one path for every object) its
// variables too.
func githubReadKey(tool string, args map[string]string) (string, error) {
	path, err := githubToolPath(tool, args)
	if err == nil && gatewayProviders["github"].Tools[tool].Method != http.MethodGet {
		path += " " + string(jsonBytes(args))
	}
	return path, err
}

// githubRead: the reply body of tool with args (the path fields, e.g. owner and repo) for project's access check. A
// reply younger than 30 s (keyed) or 5 min (public) is served from the cache. keyed says which way it went.
func githubRead(ctx context.Context, a *App, project, tool string, args map[string]string) (body []byte, keyed bool, err error) {
	ctx, span := deliverySpan(ctx, "forge-read")
	defer func() { span.End(err) }()
	var connection string
	var appOnly bool
	isPublic := strings.EqualFold(args["owner"]+"/"+args["repo"], githubPublicRepo)
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		connection, _, keyed, err = githubConnectionOf(q, args["owner"])
		if err == nil && keyed && isPublic {
			var keys []connKey
			keys, err = connKeys(q, connection)
			appOnly = slices.ContainsFunc(keys, func(k connKey) bool {
				return k.State == "active" && deref(k.Kind) == githubapp.Kind
			})
		}
		return
	}); err != nil {
		return nil, false, fmt.Errorf("github connection of %s: %w", args["owner"], err)
	}
	path, err := githubToolPath(tool, args)
	if err != nil {
		return nil, keyed, err
	}
	key, err := githubReadKey(tool, args)
	if err != nil {
		return nil, keyed, err
	}
	ttl := 30 * time.Second
	if !keyed {
		ttl = 5 * time.Minute
		if args["owner"]+"/"+args["repo"] != githubPublicRepo {
			return nil, false, fmt.Errorf("no github key: only %s is read", githubPublicRepo)
		}
	}
	// A keyed reply is served only to the project its token was minted for; the public reply is the same for all.
	cacheKey := "public " + key
	if keyed {
		cacheKey = "key " + connection + " " + project + " " + key
	}
	public := func() ([]byte, error) {
		// A failed public read is kept too (a rate-limited address must not ask again before the cache expires), but
		// not a caller that left: its cancelled read says nothing about GitHub.
		return githubOnce(ctx, "public "+key, 5*time.Minute, func() ([]byte, error) {
			return forgePollRead(ctx, a, project, "github", "public", tool, func() ([]byte, providerPollReply, error) {
				return githubPublic(ctx, path)
			})
		}, func(err error) bool {
			var deferred *providerPollDeferred
			return ctx.Err() == nil && !errors.As(err, &deferred)
		})
	}
	githubMu.Lock()
	refused := time.Since(githubRefused[tool]) < 5*time.Minute
	githubMu.Unlock()
	if !keyed || refused && isPublic && !appOnly {
		body, err = public()
		return body, false, err
	}
	body, err = githubOnce(ctx, cacheKey, ttl, func() ([]byte, error) {
		return readForgeGateway(ctx, a, "github", connection, project, tool, args)
	}, func(err error) bool { return err == nil })
	if errors.Is(err, errNotGranted) {
		// A grant gap is the connection's settings, not a refused key: the keyless API would hide it behind its 60
		// reads an hour (403 for hours, 2026-11-26). The call is recorded and problem problem:grant:<connection> names the fix.
		return nil, true, err
	}
	// The gateway may adopt an App key after we resolved the connection.
	// Its actual auth failure takes precedence over the earlier key observation.
	if errors.Is(err, errGitHubAppAuth) {
		return nil, true, err
	}
	if err != nil && isPublic && !appOnly && ctx.Err() == nil {
		// A refused key (expired, wrong lifetime for the org) must not blank the public repository.
		var deferred *providerPollDeferred
		if !errors.As(err, &deferred) {
			log.Printf("github %s keyed: %v; read public", tool, err)
			githubMu.Lock()
			githubRefused[tool] = time.Now()
			githubMu.Unlock()
		}
		body, err = public()
		return body, false, err
	}
	return body, true, err
}

// githubReadKeyed: through the connection only, never the public fallback: the delivery history makes hundreds of
// reads, which must not spend the shared keyless budget. A tool the connection does not grant fails with the
// gateway's error (unknown-tool: connections_set_tools).
func githubReadKeyed(ctx context.Context, a *App, project, tool string, args map[string]string) ([]byte, error) {
	return readGitHubKeyed(ctx, a, project, tool, args, 30*time.Second)
}

func readGitHubKeyed(ctx context.Context, a *App, project, tool string, args map[string]string, ttl time.Duration) (_ []byte, err error) {
	ctx, span := deliverySpan(ctx, "forge-read")
	defer func() { span.End(err) }()
	var connection string
	var keyed bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		connection, _, keyed, err = githubConnectionOf(q, args["owner"])
		return
	}); err != nil {
		return nil, fmt.Errorf("github connection of %s: %w", args["owner"], err)
	}
	if !keyed {
		return nil, fmt.Errorf("no github key on connection %s", connection)
	}
	path, err := githubReadKey(tool, args)
	if err != nil {
		return nil, err
	}
	if ttl == 0 || tool == "delivery_required_branch" {
		// Resolve a moving ref at observation time.
		return readForgeGateway(ctx, a, "github", connection, project, tool, args)
	}
	return githubOnce(ctx, "key "+connection+" "+project+" "+path, ttl, func() ([]byte, error) {
		return readForgeGateway(ctx, a, "github", connection, project, tool, args)
	}, func(err error) bool { return err == nil })
}

// githubPublicBase overrides GitHub's API base for keyless reads; nil is https://api.github.com. Tests point it at a
// local server so no test reaches GitHub.
var githubPublicBase atomic.Pointer[string]

func githubPublic(ctx context.Context, path string) (_ []byte, _ providerPollReply, err error) {
	ctx, span := deliverySpan(ctx, "forge-request")
	defer func() { span.End(err) }()
	base := "https://api.github.com"
	if p := githubPublicBase.Load(); p != nil {
		base = *p
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
	if err != nil {
		return nil, providerPollReply{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "fleet-coordinator")
	res, err := (obs.Client("github", &http.Client{Timeout: 20 * time.Second})).Do(req)
	if err != nil {
		return nil, providerPollReply{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20+1))
	if err == nil && len(b) > 16<<20 {
		err = fmt.Errorf("GitHub reply over 16 MiB on %s", strings.SplitN(path, "?", 2)[0])
	}
	if err == nil && res.StatusCode != 200 {
		err = fmt.Errorf("GitHub %d on %s", res.StatusCode, strings.SplitN(path, "?", 2)[0])
	}
	return b, providerPollReply{status: int16(res.StatusCode)}, err
}

// readToks: one minted token per connection and project for the coordinator's own reads (GitHub screens, the Bugsink
// resolution pass), reused for readTokenTTL and then revoked. Minting
// and revoking per call (connCallFor) took about 12 s a read on PDS18 (two write transactions, a snapshot rewrite and a
// spool ingest); the delivery history makes hundreds. The calls become tool_runs when the token is revoked, marked
// systemActor coordinator: Fleet's own activity, kept under the project whose grant allowed the read but left out of
// its analytics and execution lists by default (docs/designs/fleet-analytics.md, System activity).
type readToken struct {
	token, exec string
	until       time.Time // its end: no new read takes it after
	users       int       // reads holding it (readTokenFor to its release)
}

const readTokenTTL = 5 * time.Minute

// readTokenGrace: how long past its end a read still holding a token keeps it; then it is revoked all the same.
const readTokenGrace = 5 * time.Second

var (
	readTokMu    sync.Mutex                // guards readToks, readTokEnds and every readToken's fields, never held across a mint
	readToks     = map[string]*readToken{} // the current token of a connection and project
	readTokLocks keyedLock                 // per connection and project, held across its mint
	// readTokEnds: every minted read token not yet revoked, by its execution (the current ones and those a newer token
	// replaced while a read still held them).
	readTokEnds = map[string]*readToken{}
	// readTokWake runs the read-tokens pass at once: a token's last read released it after its end.
	readTokWake = make(chan struct{}, 1)
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		// The pass is the backstop for a token whose end comes with no read holding it, or whose read outlasts its
		// grace; the release of the last read of an ended token wakes it, so that one is revoked when its read ends.
		everyWake(ctx, "read-tokens", 10*time.Second, readTokWake, false, func(ctx context.Context, _ bool) error { return readTokensEnd(ctx, a) })
	})
}

// readTokensEnd revokes the read tokens past their end that no read holds, and those past their grace, and ingests
// their calls.
func readTokensEnd(ctx context.Context, a *App) error {
	readTokMu.Lock()
	due := []string{}
	now := time.Now()
	for exec, t := range readTokEnds {
		if !now.Before(t.until) && (t.users == 0 || !now.Before(t.until.Add(readTokenGrace))) {
			due = append(due, exec)
			delete(readTokEnds, exec)
		}
	}
	for key, t := range readToks {
		if readTokEnds[t.exec] == nil {
			delete(readToks, key)
		}
	}
	readTokMu.Unlock()
	if len(due) == 0 {
		return nil
	}
	for _, exec := range due {
		// Each read token has its own synthetic execution_id; RevokeExecutionTokens is a guarded UPDATE
		// followed by coalesced publish(q) and needs no GLOBAL lock.
		if err := a.store.Write(ctx, nil, nil, func(q *Request) error { return revokeTokens(q, exec) }); err != nil {
			log.Printf("revoke %s: %v", exec, err)
		}
	}
	_, err := connIngestPass(ctx, a)
	return err
}

// readTokenFor: the read token of connection for project and its release, which the caller calls once its gateway
// calls are done. A token ended (readTokenTTL) and released by its last read is revoked then (readTokWake).
func readTokenFor(ctx context.Context, a *App, connection, project string) (string, func(), error) {
	return readTokenForActor(ctx, a, connection, project, "coordinator")
}

// gatewayReadCaller classifies the originating work, independently of the
// connection and cache key (Delivery and CI can share both).
func gatewayReadCaller(ctx context.Context, system string) string {
	if span := obs.From(ctx); span != nil {
		switch span.Name {
		case "pass.telegram-poll":
			return "telegram-poll"
		case "pass.delivery", "delivery.forge-token", "delivery.pins":
			return "delivery"
		case "pass.runners-ci":
			return "runners-ci"
		case "pass.youtrack-reconcile":
			return "youtrack-reconcile"
		}
	}
	if system == youtrackActor {
		return "youtrack"
	}
	return "read-token"
}

type gatewayMintCallerKey struct{}

func readTokenForActor(ctx context.Context, a *App, connection, project, system string) (string, func(), error) {
	if !connName.MatchString(connection) {
		return "", nil, fmt.Errorf("%s: connection-unavailable", connection)
	}
	key := connection + " " + project + " " + system
	caller := gatewayReadCaller(ctx, system)
	_, lockWait := gatewayTiming(ctx, "read-token-lock-wait", caller)
	_, pollWait := telegramPollStage(ctx, "read-token-lock")
	unlock, err := readTokLocks.lockCtx(ctx, key) // concurrent reads of one key share its mint; other keys never wait
	lockWait.End(err)
	if err != nil {
		pollWait.End(err)
		return "", nil, err
	}
	defer unlock()
	readTokMu.Lock()
	pollWait.End(nil)
	if t := readToks[key]; t != nil && time.Now().Before(t.until) {
		t.users++
		readTokMu.Unlock()
		return t.token, readTokRelease(t), nil
	} else if t != nil && t.users == 0 {
		wakeReadTokens() // ended and held by no read: revoked now, not at the next pass
	}
	readTokMu.Unlock()
	return mintReadToken(ctx, a, connection, project, system, nil, key, caller)
}

// Person-directed file staging uses a fresh credential. It cannot borrow a
// coordinator token or reuse one issued before the person's access changed.
func readTokenForPerson(ctx context.Context, a *App, connection, project, director string) (string, func(), error) {
	if !connName.MatchString(connection) {
		return "", nil, errConnUnavailable
	}
	const system = "coordinator"
	return mintReadToken(ctx, a, connection, project, system, &director, "", gatewayReadCaller(ctx, system))
}

func mintReadToken(ctx context.Context, a *App, connection, project, system string, director *string, cacheKey, caller string) (string, func(), error) {
	exec := connection + "-read:" + newID()
	var token string
	mintCtx, mint := gatewayTiming(ctx, "read-token-mint", caller)
	_, pollMint := telegramPollStage(ctx, "read-token-mint")
	err := a.store.Write(context.WithValue(mintCtx, gatewayMintCallerKey{}, caller), nil, []string{GLOBAL}, func(q *Request) error {
		if director != nil {
			person, err := resolveAccessTx(q.ctx(), q.tx, *director)
			if err != nil {
				return err
			}
			if !mayAccessProjectID(person, project) {
				return fail(403, "The run's director no longer has access to the project")
			}
		}
		m, err := mintGrantFor(q, mintRun{ExecutionID: &exec, DirectedBy: director, ProjectID: &project, Step: true, SystemActor: &system}, []string{connection})
		token = deref(m.Token)
		return err
	})
	mintErr := err
	if mintErr == nil && token == "" {
		mintErr = errConnUnavailable
	}
	mint.End(mintErr)
	pollMint.End(mintErr)
	if err != nil {
		return "", nil, fmt.Errorf("token for %s: %w", connection, err)
	}
	if token == "" {
		return "", nil, fmt.Errorf("%s: %w (not granted to %s, or intake closed)", connection, errConnUnavailable, project)
	}
	// Revoked at its end whatever happens next (its last read's release, else the read-tokens pass; a restart revokes it
	// too: revokeSteps); its calls are ingested then. The gateway must see the token before the call; a failed snapshot
	// revokes it at once.
	// ponytail: an access or intake change reaches a cached token within readTokenTTL plus readTokenGrace, not at the
	// next read.
	t := &readToken{token: token, exec: exec, until: time.Now().Add(readTokenTTL), users: 1}
	readTokMu.Lock()
	readTokEnds[exec] = t
	readTokMu.Unlock()
	if err := writeSnapshot(context.WithoutCancel(ctx), a, caller, "sync"); err != nil {
		readTokMu.Lock()
		t.until, t.users = time.Time{}, 0
		readTokMu.Unlock()
		if err := readTokensEnd(context.WithoutCancel(ctx), a); err != nil {
			log.Printf("ingest %s: %v", exec, err)
		}
		return "", nil, err
	}
	release := readTokRelease(t)
	if cacheKey == "" {
		return token, func() {
			readTokMu.Lock()
			t.until = time.Now()
			readTokMu.Unlock()
			release()
		}, nil
	}
	readTokMu.Lock()
	readToks[cacheKey] = t
	readTokMu.Unlock()
	return token, release, nil
}

// readTokRelease: the release of one read of t (once); the last read of an ended token wakes the pass that revokes it.
func readTokRelease(t *readToken) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			readTokMu.Lock()
			t.users--
			ended := t.users == 0 && !time.Now().Before(t.until)
			readTokMu.Unlock()
			if ended {
				wakeReadTokens()
			}
		})
	}
}

func wakeReadTokens() {
	select {
	case readTokWake <- struct{}{}:
	default:
	}
}

type forgePollRepoKey struct{}

func forgePollContext(ctx context.Context, host, repo string) context.Context {
	return context.WithValue(ctx, forgePollRepoKey{}, strings.ToLower(host+"/"+repo))
}

func forgePollRead(ctx context.Context, a *App, project, provider, route, tool string, fetch func() ([]byte, providerPollReply, error)) ([]byte, error) {
	if repo, ok := ctx.Value(forgePollRepoKey{}).(string); ok {
		return providerPoll(ctx, a, providerPollTarget{project: project, provider: provider, resource: repo, route: route, endpoint: tool}, fetch)
	}
	body, _, err := fetch()
	return body, err
}

type forgeTransientError struct {
	provider, tool, code string
	status               int
}

func (e *forgeTransientError) Error() string {
	return fmt.Sprintf("%s %s: %s %d", e.provider, e.tool, e.code, e.status)
}

func isTransientForgeHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return status >= 520 && status <= 524
}

func isTransientForgeGatewayFailure(code string, status int) bool {
	switch code {
	case "provider-timeout", "provider-unreachable", "provider-stalled", "provider-body",
		"client-timeout", "unreachable", "connection-lost",
		"draining", contract.GatewayBusyCode, "all-keys-cooling-down", "spool-failed":
		return true
	}
	if code == fmt.Sprintf("http-%d", status) || code == fmt.Sprintf("provider-%d", status) || code == fmt.Sprintf("edge-%d", status) {
		return isTransientForgeHTTPStatus(status)
	}
	return false
}

func isForgeAuthorityObservationReason(reason string) bool {
	lower := strings.ToLower(reason)
	for _, authority := range []string{
		"no-usable-key", "key-disabled-", "unknown-tool", "not-granted", "not granted",
		"connections_set_tools", "access-missing",
		"http-401", "http-403", "http-404", "provider-401", "provider-403", "provider-404",
		"http 401", "http 403", "http 404", "no github key", "no gitlab key",
	} {
		if strings.Contains(lower, authority) {
			return true
		}
	}
	return false
}

func isTransientObservationCause(cause string) bool {
	if cause == "" || isForgeAuthorityObservationReason(cause) {
		return false
	}
	lower := strings.ToLower(cause)
	for _, token := range []string{
		"provider-timeout", "provider-unreachable", "provider-stalled", "provider-body",
		"client-timeout", "connection-lost", "draining", contract.GatewayBusyCode, "all-keys-cooling-down", "spool-failed",
		": unreachable ",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	if strings.HasSuffix(lower, ": unreachable") {
		return true
	}
	for _, status := range []int{408, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524} {
		for _, prefix := range []string{"http-", "provider-", "edge-"} {
			if strings.Contains(lower, fmt.Sprintf("%s%d", prefix, status)) {
				return true
			}
		}
	}
	return false
}

func isTransientDeliveryObservationReason(reason string) bool {
	if reason == "" || isForgeAuthorityObservationReason(reason) {
		return false
	}
	found := false
	for line := range strings.Lines(reason) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !isTransientObservationCause(line) {
			return false
		}
		found = true
	}
	return found
}

func isTransientForgeReadError(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		found := false
		for _, sub := range errs {
			if sub == nil {
				continue
			}
			if !isTransientForgeReadError(sub) {
				return false
			}
			found = true
		}
		return found
	}
	var transient *forgeTransientError
	if errors.As(err, &transient) {
		return true
	}
	var he *HTTPError
	return errors.As(err, &he) && isTransientForgeHTTPStatus(he.Code)
}

// isDeferredDeliveryReadError reports whether err is a single providerPollDeferred cooldown
// or a joined error across multiple reads where every sub-error is individually deferred or
// transient. A joined error combining a non-deferred authority refusal (e.g. Checks API 403)
// with a bare or newly-entered fallback cooldown returns false so the authority refusal is
// never hidden.
func isDeferredDeliveryReadError(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs := joined.Unwrap()
		found := false
		for _, sub := range errs {
			if sub == nil {
				continue
			}
			if !isDeferredDeliveryReadError(sub) && !isTransientForgeReadError(sub) {
				return false
			}
			found = true
		}
		return found
	}
	var direct *providerPollDeferred
	return errors.As(err, &direct)
}

// forgeLabels names the repository and pull request of a provider read on its spans.
func forgeLabels(ctx context.Context, args map[string]string) context.Context {
	if args["owner"] != "" && args["repo"] != "" {
		ctx = obs.WithLabels(ctx, "fleet.repo", args["owner"]+"/"+args["repo"])
	}
	if n := firstString(args["number"], args["mr_iid"]); n != "" {
		ctx = obs.WithLabels(ctx, "fleet.pull", n)
	}
	return ctx
}

// readForgeGateway makes one provider call with the shared read token, recorded as a tool_run.
func readForgeGateway(ctx context.Context, a *App, provider, connection, project, tool string, args map[string]string) ([]byte, error) {
	ctx = forgeLabels(ctx, args)
	return forgePollRead(ctx, a, project, provider, connection, tool, func() (_ []byte, _ providerPollReply, err error) {
		if gatewayURL() == "" {
			return nil, providerPollReply{}, fmt.Errorf("%s %s: connection-unavailable", provider, tool)
		}
		tokenCtx, tokenSpan := deliverySpan(ctx, "forge-token")
		token, release, err := readTokenFor(tokenCtx, a, connection, project)
		tokenSpan.End(err)
		if err != nil {
			return nil, providerPollReply{}, err
		}
		defer release()
		ctx, request := deliverySpan(ctx, "forge-request")
		defer func() { request.End(err) }()
		spec := gatewayProviders[provider].Tools[tool]
		body, err := forgeGatewayBody(provider, spec, args)
		if err != nil {
			return nil, providerPollReply{}, err
		}
		if request != nil && provider == "github" && tool == "pull_get" && ctx.Value(ciRecoveryPullGetKey{}) == true {
			request.Set("fleet.delivery.ci_recovery_pull_get", "true")
		}
		line := gatewayCall(ctx, token, connection, tool, body, spec.Idempotent)
		reply := providerGatewayReply(line)
		// The gateway confirmed a failed read attempt. Keep the original call outcome
		// and back off the next automatic poll of this GET.
		if spec.Method == http.MethodGet && spec.Idempotent && line.CallId != "" &&
			line.Status == http.StatusGatewayTimeout && deref(line.ErrorCode) == "provider-timeout" {
			reply.status = http.StatusGatewayTimeout
		}
		if line.Outcome != contract.CallOutcomeOk {
			if tool == "publishing_gc_request" && reply.status == http.StatusNotFound {
				return nil, reply, errPublishingGCRequestMissing
			}
			code := deref(line.ErrorCode)
			if provider == "github" && code == "unknown-tool" {
				return nil, reply, fmt.Errorf("github %s: %w: connection %s lacks it (connections_set_tools)", tool, errNotGranted, connection)
			}
			if provider == "github" && strings.HasPrefix(code, githubapp.Kind+"-") {
				return nil, reply, fmt.Errorf("github %s: %w (%s, HTTP %d)", tool, errGitHubAppAuth, code, line.Status)
			}
			if githubRulesPlanUnavailable(provider, tool, line) {
				return []byte("[]"), providerPollReply{status: int16(line.Status), skipReason: "rules-plan-unavailable"}, nil
			}
			if isTransientForgeGatewayFailure(code, int(line.Status)) {
				return nil, reply, &forgeTransientError{provider: provider, tool: tool, code: code, status: int(line.Status)}
			}
			if provider == "gitlab" && (gitlabJobAccessLost(int(line.Status)) ||
				(line.Status >= 400 && line.Status < 500 && line.Status != http.StatusRequestTimeout && line.Status != http.StatusTooManyRequests)) {
				return nil, reply, fail(int(line.Status), fmt.Sprintf("GitLab %s: HTTP %d", tool, line.Status))
			}
			if tool == forgeStopTool { // its Problem quotes the forge
				return nil, reply, fmt.Errorf("%s %s: %s %d %s", provider, tool, code, line.Status, line.Output)
			}
			if tool == repoReadTokenTool && code != "intake-paused" { // a lasting refusal, for the host that asks; a pause ends
				return nil, reply, fail(403, fmt.Sprintf("%s %s: %s %d: %s", provider, tool, code, line.Status, deref(line.Detail)))
			}
			if tool == "file_at" && line.Detail != nil {
				return nil, reply, fmt.Errorf("%s %s: %s %d: %s", provider, tool, code, line.Status, *line.Detail)
			}
			return nil, reply, fmt.Errorf("%s %s: %s %d", provider, tool, code, line.Status)
		}
		return line.Output, reply, nil
	})
}

// githubRulesPlanUnavailable: a private repository on a plan without rulesets answers its branch rules read with
// GitHub's "Upgrade to GitHub Pro" 403 passed through by the gateway. It enforces no rules, so the read settles the
// poll (no backoff, no Problem) as an empty rule set. Any other 403, or a gateway refusal, stays an error.
func githubRulesPlanUnavailable(provider, tool string, line contract.CallLine) bool {
	return provider == "github" && tool == "delivery_required_checks" && line.CallId != "" &&
		deref(line.ErrorCode) == "http-403" && projectpublisher.GitHubRulesPlanUnavailable(int(line.Status), string(line.Output))
}

// forgeGatewayBody is the call body. A GitHub GraphQL read sends its fields as the variables of the catalogue's fixed
// query (the gateway adds the query): owner, repo and the pull request number, a GraphQL Int.
func forgeGatewayBody(provider string, spec contract.GatewayTool, args map[string]string) (any, error) {
	if provider != "github" || spec.Path != "/graphql" {
		return args, nil
	}
	type variables struct {
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Number int64  `json:"number"`
	}
	n, err := strconv.ParseInt(args["number"], 10, 64)
	if err != nil || n <= 0 || len(args) != 3 || args["owner"] == "" || args["repo"] == "" {
		return nil, fmt.Errorf("github GraphQL read takes owner, repo and a pull request number: %v", args)
	}
	return struct {
		Variables variables `json:"variables"`
	}{variables{args["owner"], args["repo"], n}}, nil
}

// gitlabConnectionOf finds an active gateway API connection for a GitLab host/owner (gitlab-<host>, gitlab-<owner>, or gitlab).
func gitlabConnectionOf(q *Request, host, owner, repoConn string) (name string, c *apiConnection, keyed bool, err error) {
	serves := func(n string) (*apiConnection, bool, error) {
		c, err := apiConnectionMaybe(q, "connection:"+n)
		if err != nil || c == nil || c.Provider != "gitlab" || gatewayURL() == "" || c.Intake != "all" {
			return c, false, err
		}
		active, err := q.db().ConnHasActiveKey(q.ctx(), n)
		return c, active, err
	}
	var candidates []string
	if repoConn != "" {
		candidates = append(candidates, repoConn)
	}
	if host != "" {
		h := strings.NewReplacer(".", "-", ":", "-").Replace(strings.ToLower(host))
		candidates = append(candidates, "gitlab-"+h)
	}
	if owner != "" {
		o := strings.NewReplacer("/", "-", ".", "-").Replace(strings.ToLower(owner))
		candidates = append(candidates, "gitlab-"+o)
	}
	candidates = append(candidates, "gitlab")
	for _, n := range candidates {
		if !connName.MatchString(n) {
			continue
		}
		if c, keyed, err = serves(n); err != nil || keyed {
			return n, c, keyed, err
		}
	}
	return "gitlab", nil, false, nil
}

func gitlabRead(ctx context.Context, a *App, project, host, owner, repoConn, tool string, args map[string]string) ([]byte, error) {
	return readGitlab(ctx, a, project, host, owner, repoConn, tool, args, 30*time.Second)
}

func readGitlab(ctx context.Context, a *App, project, host, owner, repoConn, tool string, args map[string]string, ttl time.Duration) (_ []byte, err error) {
	ctx, span := deliverySpan(ctx, "forge-read")
	defer func() { span.End(err) }()
	var connection string
	var keyed bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		connection, _, keyed, err = gitlabConnectionOf(q, host, owner, repoConn)
		return
	}); err != nil {
		return nil, fmt.Errorf("gitlab connection of %s: %w", host, err)
	}
	if !keyed {
		return nil, fmt.Errorf("no gitlab key on connection %s: %w", connection, errNotFound)
	}
	path := gatewayProviders["gitlab"].Tools[tool].Path
	if path == "" {
		return nil, fmt.Errorf("gitlab has no tool %s", tool)
	}
	pairs := []string{}
	for k, v := range args {
		pairs = append(pairs, "{"+k+"}", v)
	}
	path = strings.NewReplacer(pairs...).Replace(path)
	if strings.Contains(path, "{") {
		return nil, fmt.Errorf("gitlab %s: a path field is missing", tool)
	}
	read := func() ([]byte, error) {
		return readForgeGateway(ctx, a, "gitlab", connection, project, tool, args)
	}
	if ttl == 0 {
		body, err := read()
		if observedAt, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
			*observedAt = time.Now()
		}
		return body, err
	}
	return githubOnce(ctx, "key "+connection+" "+project+" "+host+" "+path, ttl, read, func(err error) bool { return err == nil })
}
