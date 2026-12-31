package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	randv2 "math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"fleet/cidiagnostics"
	"fleet/contract"
	"fleet/githubapp"
	"fleet/obs"
)

// answer is the outcome of one call, ready for the caller and for the spool.
type answer struct {
	status             int
	body               []byte
	retryAfter         string
	outcome            string
	err                string
	key                string
	usage              *float64
	tokens             *contract.CallTokens // a model tool's split (usageFields), with model
	model              string
	disabled           int // HTTP status that disabled `key`, or 0
	attemptedAt        int64
	retriedAfterStatus *int64
	// A provider 403 on this key, or a plan or credit limit (432, 433): the provider's message and status. Recorded, never
	// disabling (one bad body must not take out keys; credits come back with a top-up or the next billing cycle).
	problem       *string
	problemStatus int
	// What a project access call read (the SQL text, the file path): its spool line's detail.
	detail  string
	fileKey string // only the in-process keyed download lookup consumes this value
	// The SQLSTATE of a database driver error: a structured, non-sensitive cause beside the generic error code.
	sqlState string
}

func refusal(status int, outcome, code, reason string) *answer {
	body, _ := json.Marshal(map[string]string{"error": code, "reason": reason})
	return &answer{status: status, body: body, outcome: outcome, err: code}
}

// body is a provider request body: JSON bytes, or a file body (an upload's multipart) opened afresh for each send.
type body struct {
	data                   []byte
	uncertainOnServerError bool
	omitProviderBody       bool
	meshyV2Read            bool
	ciLog                  *deliveryCILog
	ciArtifact             *deliveryCIArtifact
	githubArtifact         bool
	readRepo               string // repo_read_token: the one repository (owner/name) the answered token reads
	// A file body: its reader, length and content type. stall bounds each read of it, answer the wait for the response
	// headers after its last byte.
	open          func() io.Reader
	length        int64
	contentType   string
	stall, answer time.Duration
}

// errStalled: a file body's provider stopped reading it, or did not answer within answerMs of its last byte.
// errUnsent: the timeout came before the provider read any byte of the file body, so it cannot have stored it.
// errNoBody: the request failed (no connection, a reset) before the provider read any byte of the file.
var errStalled, errUnsent, errNoBody = errors.New("provider stalled"), errors.New("provider read nothing"), errors.New("file not sent")

// progress resets the stall timer on each read of a file body, and switches it to the answer wait at its end. Each
// response progress (a first byte, every 1xx) resets it to the stall limit, so a provider that starts answering and
// stops is still cut after stallMs, also when the body ends after that (no answer wait once answering began). Once
// the request returned (done), reads no longer touch the timer.
type progress struct {
	io.Reader
	timer           *time.Timer
	stall, answer   time.Duration
	lock            sync.Mutex
	read, answering bool
	done            bool // the request returned: later reads no longer touch the timer
}

func (p *progress) Read(b []byte) (int, error) {
	p.lock.Lock()
	reader := p.Reader
	p.lock.Unlock()
	n, err := reader.Read(b)
	p.lock.Lock()
	defer p.lock.Unlock()
	p.read = true
	switch {
	case p.done:
	case err == io.EOF && !p.answering:
		p.timer.Reset(p.answer)
	default:
		p.timer.Reset(p.stall) // also while the provider already answers: a body still sent is progress
	}
	return n, err
}

// reopen starts the body again for a transport retry.
func (p *progress) reopen(r io.Reader) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.Reader = r
	p.read = false // the transport retries only a body it wrote nothing of
}

// answered: the provider sent response bytes; the rest of its headers must follow within the stall limit.
func (p *progress) answered() {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.answering = true
	p.timer.Reset(p.stall)
}

// finish ends the timer's tracking of the body (the request returned) and reports whether any byte of it was read.
func (p *progress) finish() bool {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.done = true
	return p.read
}

// providerURL: the request URL of a tool path; a keyPath provider (Telegram's /bot<key>) carries the key in it.
func providerURL(p provider, value, path string) string {
	if k := deref(p.KeyPath); k != "" {
		return p.BaseUrl + k + value + path
	}
	return p.BaseUrl + path
}

// keyInHeader: the key value a header carries; none when the URL carries it.
func keyInHeader(p provider, value string) string {
	if deref(p.KeyPath) != "" {
		return ""
	}
	return value
}

// send makes one provider request; the timeout covers the answer and, separately, reading its body.
// Cancelling caller ends the request too; it does not undo what the provider already did.
func (g *gateway) send(caller context.Context, method, url, keyHeader, value string, b body, headers map[string]string) (*http.Response, []byte, error) {
	ctx, cancel := context.WithCancel(caller)
	defer cancel()
	var timedOut atomic.Bool
	var reader io.Reader
	var file *progress
	wait := g.config.requestTimeout
	switch {
	case b.open != nil:
		file = &progress{Reader: b.open(), stall: b.stall, answer: b.answer}
		reader, wait = file, b.stall
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotFirstResponseByte: file.answered,
			Got1xxResponse:       func(int, textproto.MIMEHeader) error { file.answered(); return nil }})
	case b.data != nil:
		reader = bytes.NewReader(b.data)
	}
	timer := time.AfterFunc(wait, func() { timedOut.Store(true); cancel() })
	defer timer.Stop()
	if file != nil {
		file.lock.Lock()
		file.timer = timer
		file.lock.Unlock()
	}
	request, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case value == "": // the key rides in the URL path (keyPath): no key header
	case keyHeader != "":
		request.Header.Set(keyHeader, value)
	default:
		request.Header.Set("Authorization", "Bearer "+value)
	}
	request.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		request.Header.Set(k, v)
	}
	if file != nil {
		// After the tool's headers: the multipart boundary is never replaced.
		request.ContentLength = b.length
		// A kept-alive connection the provider closed before any byte was written is retried by the transport.
		request.GetBody = func() (io.ReadCloser, error) { file.reopen(b.open()); return io.NopCloser(file), nil }
		request.Header.Set("Content-Type", b.contentType)
	}
	response, err := g.client.Do(request)
	if file != nil {
		// Always called: it also stops late body reads from touching the timer re-armed for the reply below.
		sent := file.finish()
		switch {
		case err != nil && timedOut.Load() && !sent:
			return nil, nil, errUnsent
		case err != nil && timedOut.Load():
			return nil, nil, errStalled
		case err != nil && !sent:
			return nil, nil, errNoBody // also when the caller left before the transport read any byte
		}
	}
	if err != nil {
		if timedOut.Load() {
			return nil, nil, context.DeadlineExceeded
		}
		return nil, nil, err
	}
	defer response.Body.Close()
	if b.githubArtifact && response.StatusCode == http.StatusFound {
		return response, nil, nil
	}
	if b.meshyV2Read && response.StatusCode >= 400 {
		// The status is the diagnostic. There is no reason to read an upstream error body.
		return response, nil, nil
	}
	timer.Reset(g.config.requestTimeout)
	if response.ContentLength > providerBytes {
		return response, nil, errBody{errors.New("too large")}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, providerBytes+1))
	if err == nil && len(data) > providerBytes {
		err = errors.New("too large")
	}
	return response, data, errBody{err}.orNil()
}

// errBody marks a failure after the provider answered, so the caller tells it from no answer.
type errBody struct{ error }

func (e errBody) orNil() error {
	if e.error == nil {
		return nil
	}
	return e
}

const (
	defaultCooldownSec      = int64(60)
	defaultQuotaCooldownSec = int64(3600)
)

func hasFailoverStatus(p *contract.GatewayKeyPolicy, status int) bool {
	return p != nil && slices.Contains(p.FailoverStatuses, int64(status))
}

func cooldownDurationSec(p *contract.GatewayKeyPolicy, status int, retryAfterHeader string) int64 {
	cooldownSec := defaultCooldownSec
	quotaCooldownSec := defaultQuotaCooldownSec
	if p != nil {
		if p.CooldownSeconds != nil && *p.CooldownSeconds > 0 {
			cooldownSec = *p.CooldownSeconds
		}
		if p.QuotaCooldownSeconds != nil && *p.QuotaCooldownSeconds > 0 {
			quotaCooldownSec = *p.QuotaCooldownSeconds
		}
	}
	if ra, err := strconv.ParseInt(strings.TrimSpace(retryAfterHeader), 10, 64); err == nil && ra > 0 {
		return max(ra, cooldownSec)
	}
	if status == 432 {
		return quotaCooldownSec
	}
	return cooldownSec
}

func (g *gateway) setCooldown(id string, setAt, until int64) {
	g.cooldownLock.Lock()
	defer g.cooldownLock.Unlock()
	if cur, ok := g.cooldown[id]; ok && cur.until > until {
		return
	}
	g.cooldown[id] = cooldownKey{until: until, setAt: setAt}
}

func (g *gateway) advanceCurrent(name string) {
	g.currentLock.Lock()
	g.current[name]++
	g.currentLock.Unlock()
}

// orderedKeys returns candidate keys in the order dictated by c.KeyPolicy, filtering out disabled and
// cooling-down keys. If active non-disabled keys exist but all are cooling down, it returns nil and a positive
// Retry-After duration in seconds.
func (g *gateway) orderedKeys(name string, c connection, meshyV2Read bool) ([]contract.GatewayKey, int64) {
	appOnly := slices.ContainsFunc(c.Keys, func(k contract.GatewayKey) bool {
		return k.State == "active" && deref(k.Kind) == githubapp.Kind
	})
	g.disabledLock.Lock()
	active := make([]contract.GatewayKey, 0, len(c.Keys))
	for _, k := range c.Keys {
		if appOnly && deref(k.Kind) != githubapp.Kind {
			continue
		}
		if d, off := g.disabled[k.Id]; k.State == "active" && (!off || k.EnabledAt != nil && *k.EnabledAt > d.at) {
			active = append(active, k)
		}
	}
	g.disabledLock.Unlock()
	if len(active) == 0 {
		return nil, 0
	}

	now := nowMs()
	var earliestUntil int64
	ready := make([]contract.GatewayKey, 0, len(active))
	g.cooldownLock.Lock()
	for _, k := range active {
		if cd, ok := g.cooldown[k.Id]; ok {
			if now >= cd.until || (k.EnabledAt != nil && *k.EnabledAt > cd.setAt) {
				if !meshyV2Read {
					delete(g.cooldown, k.Id)
				}
				ready = append(ready, k)
			} else if earliestUntil == 0 || cd.until < earliestUntil {
				earliestUntil = cd.until
			}
			continue
		}
		ready = append(ready, k)
	}
	g.cooldownLock.Unlock()
	if len(ready) == 0 {
		return nil, max(int64(1), (earliestUntil-now+999)/1000)
	}
	if meshyV2Read {
		// The same ready key wins across both reads without advancing production balancing.
		key := slices.MinFunc(ready, func(a, b contract.GatewayKey) int { return cmp.Compare(a.Id, b.Id) })
		return []contract.GatewayKey{key}, 0
	}

	strategy := contract.GatewayKeyStrategySticky
	if c.KeyPolicy != nil && c.KeyPolicy.Strategy != nil && *c.KeyPolicy.Strategy != "" {
		strategy = *c.KeyPolicy.Strategy
	}
	n := len(ready)
	out := make([]contract.GatewayKey, n)
	switch strategy {
	case contract.GatewayKeyStrategyRoundRobin:
		g.currentLock.Lock()
		start := g.current[name]
		g.current[name] = start + 1
		g.currentLock.Unlock()
		start = ((start % n) + n) % n
		for i := range ready {
			out[i] = ready[(start+i)%n]
		}
	case contract.GatewayKeyStrategyLeastUsed:
		g.currentLock.Lock()
		offset := g.current[name]
		g.current[name] = offset + 1
		g.currentLock.Unlock()
		offset = ((offset % n) + n) % n
		type candidate struct {
			key   contract.GatewayKey
			usage int64
			tie   int
		}
		g.usedLock.Lock()
		cands := make([]candidate, n)
		for i, k := range ready {
			u := g.used[k.Id]
			if k.Usage != nil {
				u += *k.Usage
			}
			cands[i] = candidate{key: k, usage: u, tie: (i - offset + n) % n}
		}
		slices.SortFunc(cands, func(a, b candidate) int {
			if diff := cmp.Compare(a.usage, b.usage); diff != 0 {
				return diff
			}
			return cmp.Compare(a.tie, b.tie)
		})
		g.used[cands[0].key.Id]++
		g.usedLock.Unlock()
		for i, cand := range cands {
			out[i] = cand.key
		}
	default:
		g.currentLock.Lock()
		start := g.current[name]
		g.currentLock.Unlock()
		start = ((start % n) + n) % n
		for i := range ready {
			out[i] = ready[(start+i)%n]
		}
	}
	return out, 0
}

func (g *gateway) call(ctx context.Context, name string, c connection, p provider, t tool, path string, b body) (result *answer) {
	retryDeadline := time.Now().Add(g.config.requestTimeout)
	retried, attempted := false, false
	keys, retryAfterSec := g.orderedKeys(name, c, b.meshyV2Read)
	if len(keys) == 0 {
		if retryAfterSec > 0 {
			a := refusal(503, "error", "all-keys-cooling-down", "all active keys are cooling down; retry later")
			a.retryAfter = strconv.FormatInt(retryAfterSec, 10)
			return a
		}
		return refusal(503, "error", "no-usable-key", "no active key; the holder or the owner must act")
	}
	lastFailure := ""
	for step, key := range keys {
		id := key.Id
		hasNext := step+1 < len(keys)
		attemptedAt := nowMs()
		var value, rejectedAppToken string
		var installation *githubAppInstallation
		var appToken *githubAppToken
		mint := func() (*githubAppToken, *answer) {
			return g.mintGitHubAppToken(ctx, p, installation, id, attemptedAt, "")
		}
		if deref(key.Kind) == githubapp.Kind {
			if !t.Idempotent || t.File != nil || (t.Method != http.MethodGet &&
				(t.Method != http.MethodPost || t.Path != "/graphql" || t.Inject["query"] == nil)) {
				return refusal(403, "error", "github-app-read-only", "GitHub App connections serve read tools only")
			}
			entry, ok := g.githubApps.Load(id)
			if !ok {
				return githubAppFailure(id, attemptedAt, 502, "github-app-credential-unavailable", "The stored GitHub App credential could not be loaded")
			}
			installation = entry.(*githubAppInstallation)
			if b.readRepo != "" {
				return g.repoReadToken(ctx, p, installation, id, attemptedAt, b.readRepo)
			}
			token, failure := installation.token(ctx, mint)
			if failure != nil {
				return failure
			}
			appToken, value = token, token.Value
		} else if b.readRepo != "" {
			return refusal(403, "error", "not-granted", "only a GitHub App key gives a repository read token")
		} else {
			var ok bool
			value, ok = g.value(id)
			if !ok {
				lastFailure = "key " + id + " has no value file"
				continue
			}
		}
		send := func(ctx context.Context) (*http.Response, []byte, error) {
			if b.ciArtifact != nil {
				return g.readDeliveryCIArtifact(ctx, *b.ciArtifact, value)
			}
			if b.ciLog != nil {
				return g.readDeliveryCILog(ctx, *b.ciLog, value)
			}
			return g.send(ctx, t.Method, providerURL(p, value, path), deref(p.KeyHeader), keyInHeader(p, value), b, t.Headers)
		}
		attempted = true
		response, data, err := send(ctx)
		if !retried && err == nil && b.open == nil && githubReadRetry(c, t, response) {
			retryCtx, cancel := context.WithDeadline(ctx, retryDeadline)
			delay := 200*time.Millisecond + randv2.N(200*time.Millisecond)
			if time.Until(retryDeadline) > delay && waitForRetry(retryCtx, delay) {
				retried = true
				status := int64(response.StatusCode)
				defer func() {
					if result != nil {
						result.retriedAfterStatus = &status
					}
				}()
				retryAt := nowMs()
				if reply, payload, retryErr := send(retryCtx); retryErr == nil {
					response, data, attemptedAt = reply, payload, retryAt
				} else {
					err = ctx.Err()
				}
			} else {
				err = ctx.Err()
			}
			cancel()
		}
		if installation != nil && response != nil && response.StatusCode == http.StatusUnauthorized {
			installation.invalidate(appToken)
			if ctx.Err() != nil {
				return refusal(499, "error", "caller-cancelled", "the caller cancelled the GitHub read")
			}
			status := int64(http.StatusUnauthorized)
			defer func() {
				if result != nil {
					result.retriedAfterStatus = &status
				}
			}()
			attemptedAt = nowMs()
			refreshed, failure := installation.token(ctx, mint)
			if failure != nil {
				return failure
			}
			rejectedAppToken = value
			appToken, value = refreshed, refreshed.Value
			response, data, err = send(ctx)
			if response != nil && response.StatusCode == http.StatusUnauthorized {
				installation.invalidate(appToken)
				return githubAppFailure(id, attemptedAt, http.StatusUnauthorized, "github-app-token-rejected", "GitHub refused the refreshed installation token with HTTP 401")
			}
		}
		var cut errBody
		switch {
		case errors.Is(err, errNoBody) && ctx.Err() != nil:
			a := refusal(499, "error", "caller-cancelled", "the caller cancelled the call before the file was sent")
			a.key = id
			return a
		case errors.Is(err, errNoBody):
			a := refusal(502, "error", "provider-unreachable", "no byte of the file reached the provider; nothing was stored")
			a.key = id
			return a
		case err != nil && ctx.Err() != nil:
			// The caller left: no failover, and a request already sent may still have been charged.
			a := refusal(499, "unknown", "caller-cancelled", "the caller cancelled the call")
			a.key = id
			return a
		case errors.Is(err, errUnsent):
			// No byte of the file was read: the provider cannot have stored it.
			a := refusal(504, "error", "provider-stalled", "the provider did not take the file in time; nothing was stored")
			a.key = id
			return a
		case errors.Is(err, errStalled):
			// Part of the file, or all of it, reached the provider: a write may have happened.
			a := refusal(504, "unknown", "provider-stalled", "the provider stopped reading the file or did not answer in time")
			a.key = id
			return a
		case errors.Is(err, context.DeadlineExceeded) && response == nil:
			a := refusal(504, "unknown", "provider-timeout", "the provider did not answer in time")
			a.key = id
			return a
		case errors.As(err, &cut):
			a := refusal(502, "unknown", "provider-body", "the provider reply was cut off, too large or too slow")
			a.key = id
			return a
		case err != nil:
			// No HTTP answer on this key: try the next one only when sending again cannot charge twice.
			var op *net.OpError
			lastFailure = "transport"
			if errors.As(err, &op) && op.Op == "dial" {
				lastFailure = "connect"
			}
			if b.meshyV2Read {
				a := refusal(502, "error", "provider-unreachable", "the Meshy v2 check got no answer on the selected key")
				a.key, a.attemptedAt = id, attemptedAt
				return a
			}
			if !t.Idempotent {
				a := refusal(502, "unknown", "provider-unreachable", "no answer; the call is not sent again")
				a.key = id
				return a
			}
			g.advanceCurrent(name)
			continue
		}
		status := response.StatusCode
		if status == http.StatusForbidden && c.Provider == "healthchecks" {
			if a := healthchecksForbidden(t); a != nil {
				a.key = id
				return a
			}
		}
		if b.githubArtifact && status == http.StatusFound {
			_, limit, _, _ := limits(c)
			a := g.downloadGitHubArtifact(ctx, response.Header.Values("Location"), limit, value, rejectedAppToken)
			a.key, a.attemptedAt = id, attemptedAt
			return a
		}
		if b.githubArtifact && status >= 200 && status < 300 {
			a := refusal(502, "error", "artifact-response", "GitHub did not return a signed artifact redirect")
			a.key, a.attemptedAt = id, attemptedAt
			return a
		}
		if status >= 300 && status <= 399 {
			// Not followed; whether the provider acted before redirecting is not known.
			a := refusal(502, "unknown", "provider-redirect", fmt.Sprintf("the provider answered HTTP %d; the redirect is not followed", status))
			a.key = id
			return a
		}
		if !b.meshyV2Read && installation == nil && ((status == 401 && !isInsufficientScope401(response, data)) || status == 402) {
			if b.open == nil && hasNext && c.KeyPolicy != nil && len(c.KeyPolicy.FailoverStatuses) > 0 {
				g.onDisabled(id, status, attemptedAt)
				g.advanceCurrent(name)
				continue
			}
			a := refusal(502, "error", fmt.Sprintf("key-disabled-%d", status), fmt.Sprintf("the provider refused key %s with HTTP %d; the key is disabled", id, status))
			a.key, a.disabled, a.attemptedAt = id, status, attemptedAt
			return a
		}
		callForbidden := status == http.StatusForbidden && t.ForbiddenIsCall != nil && *t.ForbiddenIsCall
		if hasFailoverStatus(c.KeyPolicy, status) && !(c.Provider == "github" && callForbidden) {
			cdSec := cooldownDurationSec(c.KeyPolicy, status, response.Header.Get("Retry-After"))
			now := nowMs()
			g.setCooldown(id, now, now+cdSec*1000)
			g.advanceCurrent(name)
			if b.open == nil && hasNext {
				continue
			}
		}
		if c.Provider == contract.ProjectHTTPProvider {
			return g.projectHTTPAnswer(response, data, c, id, attemptedAt, b.uncertainOnServerError)
		}
		// Success and every other provider reply, quota and 429 included, reach the caller unchanged, except that a key
		// value the provider echoed is replaced: the caller never sees a key.
		retryAfter := response.Header.Get("Retry-After")
		if b.meshyV2Read {
			retryAfter = ""
		}
		if c.Provider == "healthchecks" {
			keys := [][]byte{[]byte(value)}
			data = redactProviderReply(data, keys)
			retryAfter = safeProviderRetryAfter(retryAfter, keys)
		} else if bytes.Contains(data, []byte(value)) {
			data = bytes.ReplaceAll(data, []byte(value), []byte("[key]"))
		}
		if rejectedAppToken != "" {
			data = bytes.ReplaceAll(data, []byte(rejectedAppToken), []byte("[key]"))
		}
		if installation != nil {
			if _, err := strconv.ParseInt(retryAfter, 10, 64); err != nil {
				if _, err := http.ParseTime(retryAfter); err != nil {
					retryAfter = ""
				}
			}
		}
		if b.omitProviderBody {
			// GitLab project replies can include runner tokens.
			data = []byte("{}")
		}
		if contract.ForgeHygieneProvider(c.Provider) {
			var fields map[string]json.RawMessage
			if status >= 200 && status <= 299 && t.Method == http.MethodGet {
				// Project replies can carry other settings and secrets such as GitLab runner tokens.
				_ = json.Unmarshal(data, &fields)
				for name := range fields {
					if name != "id" && name != "full_name" && name != "path_with_namespace" && !contract.ForgeHygieneSettingAllowed(c.Provider, name) {
						delete(fields, name)
					}
				}
			}
			data, _ = json.Marshal(fields)
		}

		// A text tool's reply (Bugsink's Markdown stacktrace) reaches the caller as {"text": ...}: callers read JSON only.
		if t.TextReply != nil && *t.TextReply && status >= 200 && status <= 299 && !json.Valid(data) {
			// nonUtf8: a literal U+FFFD in the text is not told from a replaced byte otherwise.
			data, _ = json.Marshal(struct {
				Text    string `json:"text"`
				NonUTF8 bool   `json:"nonUtf8,omitempty"`
			}{strings.ToValidUTF8(string(data), "\ufffd"), !utf8.Valid(data)})
		}
		a := &answer{status: status, body: data, retryAfter: retryAfter, outcome: "ok", key: id, attemptedAt: attemptedAt}
		if t.FileFrom != nil && deref(t.FileFrom.KeyPrefix) != "" {
			a.fileKey = value
		}
		field := "usage." + t.Unit
		if t.UsageField != nil {
			field = *t.UsageField
		}
		counts := !b.meshyV2Read
		if w := t.UsageWhen; w != nil && counts {
			state := stringAt(data, w.Field)
			counts = state == w.Equals || slices.Contains(w.Or, state)
			if slices.Contains(w.Free, state) {
				a.usage = new(float64)
			}
		}
		if f := t.UsageFields; f != nil && counts && status >= 200 && status <= 299 {
			if tokens, model, ok := tokensAt(data, b.data, f); ok {
				if total, ok := tokenSum(tokens.Input, tokens.Output, ptrValue(tokens.CacheRead), ptrValue(tokens.CacheWrite)); ok {
					amount := float64(total)
					a.usage, a.tokens, a.model = &amount, tokens, model
				}
			}
		}
		// Without a split (no usageFields, or a reply they do not read), the usage amount alone: a connection budget
		// still counts a model call whose reply names no model.
		if a.usage == nil && (t.UsageFields == nil || t.UsageField != nil && status >= 200 && status <= 299) {
			if amount, ok := floatAt(data, field); ok && amount >= 0 && counts {
				a.usage = &amount
			}
		}
		if status < 200 || status > 299 {
			a.outcome, a.err = "error", fmt.Sprintf("provider-%d", status)
		}
		if status >= 500 && (b.uncertainOnServerError || b.open != nil || c.Provider == "anthropic" && t.Path == "/v1/messages") {
			// The provider may have completed the action before reporting a server error.
			a.outcome = "unknown"
		}
		if !b.meshyV2Read && (status == 401 || (installation != nil && status == 402) || (status == http.StatusForbidden && !callForbidden) || status == 432 || status == 433) {
			// Redact over the whole body first, so a key cut at the 500-character mark cannot leave a prefix behind.
			message := strings.ReplaceAll(strings.ToValidUTF8(string(data), "\ufffd"), value, "[key]")
			n := 0
			for i := range message {
				if n == 500 {
					message = message[:i]
					break
				}
				n++
			}
			text := strings.Clone(message)
			a.problem, a.problemStatus = &text, status
		}
		return a
	}
	if !attempted && contract.ForgeHygieneProvider(c.Provider) {
		return refusal(503, "error", "no-usable-key", "no active key could be loaded")
	}
	return refusal(502, "error", "provider-unreachable", "no key reached the provider; last failure: "+lastFailure)
}

// downloadGitHubArtifact makes a fresh request so no API headers reach signed storage.
func (g *gateway) downloadGitHubArtifact(ctx context.Context, locations []string, limit int64, key, rejectedKey string) *answer {
	badRedirect := func() *answer {
		return refusal(502, "error", "provider-redirect", "GitHub did not return an allowed artifact storage URL")
	}
	if len(locations) != 1 {
		return badRedirect()
	}
	location, err := url.Parse(locations[0])
	if err != nil || strings.EqualFold(location.Hostname(), "github.com") || !cidiagnostics.SignedDownloadAllowed(location, "github.com") {
		return badRedirect()
	}
	ctx, cancel := context.WithTimeout(ctx, g.config.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return badRedirect()
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := g.client.Do(req)
	if err != nil {
		return refusal(502, "error", "artifact-storage", "the artifact storage request failed")
	}
	defer resp.Body.Close()
	// The gateway client refuses redirects. Only a complete 200 can supply the archive.
	if resp.StatusCode != http.StatusOK {
		return refusal(502, "error", "artifact-storage", fmt.Sprintf("artifact storage answered HTTP %d", resp.StatusCode))
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	encoding := resp.Header.Get("Content-Encoding")
	if err != nil || (mediaType != "application/zip" && mediaType != "application/octet-stream") ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return refusal(502, "error", "artifact-content-type", "artifact storage did not return ZIP or octet-stream content")
	}
	const maxBytes = providerBytes / 2 // Leave room for base64 and metadata in the JSON reply.
	if limit <= 0 || limit > maxBytes {
		limit = maxBytes
	}
	tooLarge := func() *answer {
		return refusal(413, "error", "artifact-too-large", "the ZIP exceeds the artifact download limit")
	}
	if resp.ContentLength > limit {
		return tooLarge()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(raw)) > limit {
		return tooLarge()
	}
	if err != nil {
		return refusal(502, "error", "artifact-storage", "the artifact storage reply was interrupted")
	}
	if _, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw))); err != nil {
		return refusal(502, "error", "artifact-invalid-zip", "artifact storage did not return a valid ZIP directory")
	}
	if bytes.Contains(raw, []byte(key)) || (rejectedKey != "" && bytes.Contains(raw, []byte(rejectedKey))) {
		return refusal(502, "error", "artifact-credential", "the ZIP contains a connection credential")
	}
	data, _ := json.Marshal(struct {
		ZIP    []byte `json:"zip"`
		Bytes  int    `json:"bytes"`
		SHA256 string `json:"sha256"`
	}{raw, len(raw), fmt.Sprintf("%x", sha256.Sum256(raw))})
	return &answer{status: http.StatusOK, outcome: "ok", body: data}
}

func githubReadRetry(c connection, t tool, response *http.Response) bool {
	status := response.StatusCode
	return (c.Provider == "github" || c.Provider == "github-pins") &&
		t.Method == http.MethodGet && t.Idempotent && t.File == nil &&
		(status == http.StatusInternalServerError || status == http.StatusBadGateway || status == http.StatusGatewayTimeout) &&
		!hasFailoverStatus(c.KeyPolicy, status) && response.Header.Get("Retry-After") == "" &&
		response.Header.Get("X-RateLimit-Remaining") != "0"
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func isInsufficientScope401(resp *http.Response, body []byte) bool {
	if resp != nil {
		if www := strings.ToLower(resp.Header.Get("WWW-Authenticate")); strings.Contains(www, "insufficient_scope") {
			return true
		}
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "insufficient_scope") ||
		strings.Contains(lower, "insufficient scope") ||
		strings.Contains(lower, "requires higher privileges")
}

func (g *gateway) onDisabled(id string, status int, attemptedAt int64) {
	g.disabledLock.Lock()
	defer g.disabledLock.Unlock()
	if g.disabled[id].at > attemptedAt {
		return
	}
	g.disabled[id] = disabledKey{status, attemptedAt}
	var text strings.Builder
	for k, d := range g.disabled {
		fmt.Fprintf(&text, "%s %d %d\n", k, d.status, d.at)
	}
	if err := writeAtomic(filepath.Join(g.config.StateDir, "disabled-keys"), []byte(text.String())); err != nil {
		logf("disabled key %s not persisted: %v", id, err)
	}
	logf("key %s disabled after HTTP %d", id, status)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, ok := body.([]byte)
	if !ok {
		data, _ = json.Marshal(body)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

// writeRaw answers file bytes as they are: no redaction, no textReply (a download's stream).
func writeRaw(w http.ResponseWriter, length int64, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(200)
	http.NewResponseController(w).Flush() // the headers leave now, not with the first file bytes
}

// request is one /v1/call request after its route, token and tool were resolved.
type request struct {
	id, connection, tool string
	run                  *token
	bearer               string
	c                    connection
	p                    provider
	t                    tool
	offered              bool
	fileClient           bool
	meshyV2Read          bool
	usageKey             string
	phase                *contract.CallPhase
	startedMs            int64
	begun                time.Time
}

// resolve reads the call's connection, provider and tool from the current snapshot.
func (g *gateway) resolve(q *request) {
	s := g.snapshot.Load()
	c, known := s.Connections[q.connection]
	q.c, q.p = c, s.Providers[c.Provider]
	if q.run != nil {
		q.run = s.tokens[q.run.Sha256] // nil once revoked
	}
	if q.tool == "issue_get" && c.Provider == "youtrack" && q.run != nil && (!q.fileClient || !contains(q.run.FileDownloads, q.connection)) {
		if legacy, ok := s.Providers["youtrack-legacy-attachments"]; ok {
			q.p = legacy
		}
	}
	q.t, q.offered = q.p.Tools[q.tool]
	if q.meshyV2Read {
		q.offered = q.offered && q.connection == contract.MeshyV2ReadConnection && c.Provider == "meshy" &&
			q.tool == contract.MeshyV2ReadTool && q.t.Method == http.MethodGet && q.t.File == nil &&
			q.run != nil && q.run.AgentHub != nil && *q.run.AgentHub
		if !q.offered {
			return
		}
	}
	if isTelegramMediaGroup(q) {
		q.offered = q.offered && known && contains(c.Tools, "send_photo")
	} else if isTelegramDocument(q) {
		q.offered = q.offered && known && contains(c.Tools, "send_message") && q.run != nil &&
			q.run.SystemActor != nil && *q.run.SystemActor == "coordinator" && q.run.DirectedBy == ""
	} else if isTelegramPhotoEdit(q) || isTelegramCaptionEdit(q) {
		// PilotQ uses a global coordinator token for private delivery.
		q.offered = q.offered && known && contains(c.Tools, "send_photo") && q.run != nil &&
			q.run.SystemActor != nil && *q.run.SystemActor == "coordinator" && q.run.DirectedBy == ""
	} else if isTelegramDownload(q) || isOpenAITranscription(q) {
		q.offered = q.offered && known && q.run != nil && deref(q.run.SystemActor) == "coordinator" &&
			q.t.CoordinatorRequires != nil && contains(c.Tools, *q.t.CoordinatorRequires)
		if q.offered && isTelegramDownload(q) {
			q.offered = q.run.DirectedBy == "" && q.run.ProjectId == ""
		} else if q.offered {
			q.offered = q.run.DirectedBy != ""
		}
	} else if contract.ProjectHTTPSiteOnly(c.Provider, c.Tools) {
		q.offered = q.offered && known && q.tool == contract.ProjectHTTPSiteTool && q.t.CoordinatorRequires != nil &&
			deref(q.t.ServiceActor) == "coordinator" &&
			q.run != nil && q.run.ExperimentId == "" &&
			contract.ProjectHTTPSiteService(q.connection, q.run.ExecutionId, q.run.ProjectId, deref(q.run.SystemActor), q.run.DirectedBy)
	} else if q.t.CoordinatorRequires != nil {
		q.offered = q.offered && known && q.run != nil && q.run.SystemActor != nil && q.t.ServiceActor != nil &&
			*q.run.SystemActor == *q.t.ServiceActor && q.run.ProjectId != "" && q.run.DirectedBy == "" &&
			contains(c.Tools, *q.t.CoordinatorRequires)
	} else {
		q.offered = q.offered && known && contains(c.Tools, q.tool)
	}
	if contract.ForgeHygieneProvider(c.Provider) || contract.ForgeHygieneProvider(q.connection) {
		q.offered = q.offered && q.run != nil && q.run.ExperimentId == "" &&
			contract.ForgeHygieneService(q.connection, c.Provider, q.run.ExecutionId, q.run.ProjectId, deref(q.run.SystemActor), q.run.DirectedBy)
	}
	if (q.tool == "send_photo" || q.tool == "send_media_group") && c.Provider == "telegram" {
		q.offered = q.offered && (isTelegramPhoto(q) || isTelegramMediaGroup(q)) && q.run != nil && q.run.SystemActor != nil &&
			*q.run.SystemActor == "coordinator" && q.run.DirectedBy == ""
	}
}

func (q *request) scopedBugsink() bool {
	return q.connection == bugsinkConnection && q.c.Provider == bugsinkConnection && len(q.run.BugsinkProjects) > 0
}

// admit refuses a call its token, grant, tool, intake or budget does not allow; nil admits it.
func admit(q *request) *answer {
	switch {
	case q.run == nil:
		return refusal(401, "error", "unauthenticated", "a valid run token is required")
	case !contains(q.run.Connections, q.connection) && !q.scopedBugsink():
		return refusal(403, "error", "not-granted", "this run is not granted the connection")
	case contains(q.run.RefusedTools, q.tool):
		return refusal(403, "error", "not-granted", "no run holds this tool: it passes around the human-stop check. Request the merge of your reviewed work with publishing_request_merge")
	case !q.offered:
		return refusal(404, "error", "unknown-tool", "the connection has no such tool")
	case q.c.Intake != "all":
		return refusal(403, "error", "intake-paused", "the connection's intake is paused")
	}
	if scope := blockedScope(q.c, q.run); scope != "" {
		return refusal(403, "error", "budget-reached", "a budget on "+scope+" is reached; ask the owner to raise it")
	}
	return nil
}

// serveJSON answers an admitted call with a JSON body: a JSON tool's provider call, or a download (nil: streamed).
func (g *gateway) serveJSON(w http.ResponseWriter, r *http.Request, q *request, raw []byte, readErr error) *answer {
	t := q.t
	var args map[string]json.RawMessage
	if readErr != nil || json.Unmarshal(raw, &args) != nil || args == nil {
		return refusal(400, "error", "bad-request", "the body must be a JSON object of at most 1 MiB")
	}
	if q.meshyV2Read && len(args) != 0 {
		return refusal(400, "error", "bad-request", "The Meshy balance check accepts no arguments")
	}
	if isTelegramCaptionEdit(q) {
		if _, ok := telegramPhotoCaption(args, true); !ok {
			return refusal(400, "error", "bad-request", "a private chat, message ID and valid photo caption are required")
		}
	}
	if q.c.Provider == contract.ProjectHTTPProvider && q.tool == contract.ProjectHTTPSiteTool {
		return g.callSite(r.Context(), q, args)
	}
	if q.c.Provider == contract.ProjectHTTPProvider {
		return g.callProjectHTTP(r.Context(), q, args)
	}
	if q.p.Transport != nil {
		return g.serveAccess(w, r.Context(), q, args, r.Header.Get("Accept"))
	}
	if q.scopedBugsink() {
		return g.scopedBugsinkCall(r.Context(), q, args)
	}
	if _, supplied := args["skip"]; !supplied && q.c.Provider == "youtrack" && q.tool == "issues_search" {
		args["skip"] = json.RawMessage(`0`)
	}
	if t.UsageOnce != nil {
		var v string
		json.Unmarshal(args[*t.UsageOnce], &v)
		q.usageKey = q.connection + ":" + v
	}
	var path string
	c := q.c
	if q.meshyV2Read {
		t.Path = "/openapi/v2/balance"
	}
	var ciLog *deliveryCILog
	if q.tool == "delivery_job_excerpt" && (c.Provider == "github" || c.Provider == "gitlab") {
		job, ok := deliveryCILogRequest(c.Provider, q.p.BaseUrl, raw)
		if !ok {
			return refusal(400, "error", "bad-request", "a repository, branch, exact head and positive CI job are required")
		}
		ciLog = &job
	}
	var ciArtifact *deliveryCIArtifact
	if q.tool == "delivery_ci_artifact" {
		if q.run == nil || q.run.ProjectId != "fleet" {
			return refusal(403, "error", "project-scope", "CI artifact reads are restricted to the Fleet project")
		}
		artifact, ok := deliveryCIArtifactRequest(c.Provider, q.p.BaseUrl, raw)
		if !ok {
			return refusal(400, "error", "bad-request", "a positive Fleet CI run, attempt, job and supported artifact kind are required")
		}
		ciArtifact = &artifact
	}
	projectCreate := q.tool == "project_create" && (c.Provider == "youtrack" || c.Provider == "youtrack-legacy-attachments")
	handoffResolve := c.Provider == "youtrack" && q.tool == "handoff_resolve"
	outsideWrite := c.Provider == "youtrack" && (q.tool == "outside_comment_add" || q.tool == "outside_issue_create" || q.tool == "outside_issue_update")
	hygieneWrite := contract.ForgeHygieneProvider(c.Provider) && q.tool == contract.HygieneEnable
	gitLabSettingsWrite := c.Provider == "gitlab" && q.tool == "project_settings_update"
	if gitLabSettingsWrite && !gitLabProjectSettingsBodyAllowed(args) {
		return refusal(400, "error", "bad-request", "Supply project_id and one or more supported GitLab project merge settings as JSON booleans")
	}
	meshySubmit := c.Provider == "meshy" && t.Job != nil
	meshyV2Type := ""
	if meshySubmit {
		meshyV2Type = contract.MeshyV2SubmitInput(t.Path, args)
	}
	singleWrite := meshySubmit || hygieneWrite || gitLabSettingsWrite || projectCreate || handoffResolve || outsideWrite ||
		c.Provider == "youtrack" && (q.tool == "handoff_post_comment" || q.tool == "handoff_review_apply") ||
		c.Provider == "healthchecks" && t.Method == http.MethodPost
	if (singleWrite || q.meshyV2Read) && c.KeyPolicy != nil {
		// An inconclusive write needs readback; the compatibility probe stays on its selected key.
		policy := *c.KeyPolicy
		policy.FailoverStatuses = nil
		c.KeyPolicy = &policy
	}
	if projectCreate {
		var err error
		if path, err = youtrackProjectPath(t.Path, args); err != nil {
			return refusal(400, "error", "bad-request", err.Error())
		}
	} else {
		var err error
		if path, err = fillPath(t, args); err != nil {
			a := refusal(400, "error", "bad-request", err.Error())
			if c.Provider == "github" && q.tool == "file_at" {
				// fillPath uses catalogue text and omits the rejected value.
				a.detail = err.Error()
			}
			return a
		}
		if c.Provider == "anthropic" {
			var ok bool
			if path, ok = anthropicPath(t.Path, args); !ok {
				return refusal(400, "error", "bad-request", "Anthropic input is invalid or unsupported; only nonstreaming Messages and model pages are supported")
			}
		}
	}
	if c.Provider == "healthchecks" {
		var invalid *answer
		path, invalid = healthchecksPath(q.tool, path, args)
		if invalid != nil {
			return invalid
		}
	}
	if hygieneWrite && !hygieneBodyAllowed(c.Provider, args) {
		return refusal(400, "error", "bad-request", "Supply only supported repository hygiene settings with value true")
	}
	var sent []byte
	if handoffResolve {
		var issue string
		if len(args) != 1 || json.Unmarshal(args["issue"], &issue) != nil || !youtrackUserID.MatchString(issue) {
			return refusal(400, "error", "bad-request", "an immutable YouTrack issue ID is required")
		}
		type issueRef struct {
			ID string `json:"id"`
		}
		sent, _ = json.Marshal(struct {
			Issues []issueRef `json:"issues"`
			Query  string     `json:"query"`
		}{Issues: []issueRef{{ID: issue}}, Query: "State Done"})
	} else if t.Method != "GET" {
		sent, _ = json.Marshal(args)
	}
	var readRepo string
	if c.Provider == "github" && q.tool == "repo_read_token" {
		readRepo = strings.TrimPrefix(path, "/repos/")
	}
	if t.File != nil && *t.File == contract.GatewayFileModeDownload {
		// An old client would read the file bytes as an invalid JSON reply.
		if !strings.Contains(r.Header.Get("Accept"), "application/octet-stream") {
			return refusal(400, "error", "file-expected", "a download tool answers file bytes; send Accept: application/octet-stream")
		}
		return g.serveDownload(w, r, q, path, sent)
	}
	a := g.call(r.Context(), q.connection, c, q.p, t, path, body{
		data: sent, uncertainOnServerError: singleWrite, meshyV2Read: q.meshyV2Read, omitProviderBody: gitLabSettingsWrite, ciLog: ciLog, ciArtifact: ciArtifact,
		githubArtifact: c.Provider == "github" && q.tool == "artifact_download", readRepo: readRepo,
	})
	if c.Provider == "healthchecks" && a.outcome == "ok" && (q.tool == "checks_list" || q.tool == "usage") {
		return healthchecksListReply(a, q.tool == "usage", c.Limits)
	}
	if q.meshyV2Read {
		if a.outcome == "ok" {
			return meshyV2BalanceEvidence(a)
		}
		// Keep the HTTP status and error code without provider text or data.
		a.body = refusal(a.status, a.outcome, a.err, "The Meshy v2 compatibility read did not produce a receipt").body
		a.detail = ""
		return a
	}
	if a.outcome != "ok" {
		if meshyV2Type != "" {
			a.usage = nil
		}
		return a
	}
	if meshyV2Type != "" && (stringAt(a.body, "type") != meshyV2Type || stringAt(a.body, t.Job.Id) == "") {
		return refusal(502, "unknown", "provider-job-unconfirmed", "Meshy did not confirm the submitted task ID and type")
	}
	if c.Provider == "meshy" && t.Path == "/openapi/v2/tasks/{jobId}" {
		id := stringAt(raw, "jobId")
		if stringAt(a.body, "id") != id {
			return refusal(502, "error", "provider-job-mismatch", "Meshy returned a different task ID")
		}
		expected := map[string]string{
			"job_status": "image-to-3d", "multi_job_status": "multi-image-to-3d",
			"image_job_status": "image-to-image", "rigging_job_status": "rig",
		}
		if stringAt(a.body, "type") != expected[q.tool] {
			return refusal(404, "error", "provider-job-type", "Meshy returned a task of a different type")
		}
	}
	return a
}

// line is the spool record of an answered call.
func (g *gateway) line(q *request, a *answer) contract.CallLine {
	line := contract.CallLine{CallId: q.id, Connection: q.connection, Tool: q.tool, Status: int64(a.status),
		DecisionVersion: new(int64(obs.DecisionVersion)), RetriedAfterStatus: a.retriedAfterStatus, Outcome: contract.CallOutcome(a.outcome), StartedAt: q.startedMs, Ms: time.Since(q.begun).Milliseconds()}
	if q.run != nil {
		line.ExecutionId, line.TokenSha256 = &q.run.ExecutionId, &q.run.Sha256
	}
	if q.meshyV2Read {
		line.MeshyV2Read = new(true)
	}
	// A v2 preflight result must not settle an existing production key Problem.
	if a.key != "" && !q.meshyV2Read {
		line.KeyFingerprint = &a.key
	}
	if a.err != "" {
		line.ErrorCode = &a.err
		line.CallFailureClasses = failureClassesStamp(q.p.Transport, a.err)
	}
	if a.detail != "" {
		line.Detail = &a.detail
	}
	if a.sqlState != "" {
		line.SqlState = &a.sqlState
	}
	if a.tokens != nil {
		line.Tokens, line.Model = a.tokens, &a.model
	}
	if a.usage != nil {
		line.Usage = &contract.CallUsage{Unit: q.t.Unit, Amount: *a.usage}
		if q.usageKey != "" {
			line.UsageKey = &q.usageKey
		}
	}
	if job := q.t.Job; job != nil && a.outcome == "ok" {
		if id := stringAt(a.body, job.Id); id != "" {
			line.UsageKey = ptr(q.connection + ":" + id)
		}
	}
	if (a.disabled != 0 || a.problem != nil) && a.attemptedAt != 0 {
		line.ProviderAttemptAt = &a.attemptedAt
	}
	if a.disabled != 0 {
		line.Disabled = &contract.CallKeyDisabled{Key: a.key, Status: int64(a.disabled)}
	}
	if a.problem != nil {
		line.KeyProblem = &contract.CallKeyProblem{Key: a.key, Status: int64(a.problemStatus), Message: *a.problem}
	}
	return line
}

// finish spools the call's line, then answers it: a call answered to its caller is already durable.
func (g *gateway) finish(w http.ResponseWriter, q *request, a *answer, transfer *contract.CallTransfer) {
	if a.disabled != 0 {
		g.onDisabled(a.key, a.disabled, a.attemptedAt)
	}
	line := g.line(q, a)
	line.Phase, line.Transfer = q.phase, transfer
	g.spool.append(line)
	obs.MarkDecision(w, line.ServiceDecision())
	controller := http.NewResponseController(w)
	controller.SetWriteDeadline(time.Now().Add(g.config.requestTimeout))
	defer controller.SetWriteDeadline(time.Time{})
	replyCall(w, q, a)
}

func failureClassesStamp(transport *contract.GatewayTransport, code string) *int64 {
	if transport != nil && (*transport == contract.GatewayTransportMysql || *transport == contract.GatewayTransportPostgres) && code == "query-refused" {
		return ptr(contract.CallFailureClassesVersion)
	}
	return nil
}

func replyCall(w http.ResponseWriter, q *request, a *answer) {
	w.Header().Set("X-Fleet-Call-Id", q.id)
	if q.connection == "telegram" && q.run != nil && q.run.SystemActor != nil && *q.run.SystemActor == "coordinator" && q.run.DirectedBy == "" && q.run.ProjectId == "" && a.key != "" {
		switch q.tool {
		case "get_me", "set_my_commands", "get_updates":
			w.Header().Set(contract.GatewayTelegramKeyHeader, a.key)
		}
	}
	w.Header().Set("X-Fleet-Outcome", a.outcome)
	if a.err != "" {
		w.Header().Set("X-Fleet-Error", a.err)
		if stamp := failureClassesStamp(q.p.Transport, a.err); stamp != nil {
			w.Header().Set(contract.CallFailureClassesHeader, strconv.FormatInt(*stamp, 10))
		}
	}
	if a.sqlState != "" {
		w.Header().Set(contract.CallSQLStateHeader, a.sqlState)
	}
	if a.retryAfter != "" {
		w.Header().Set("Retry-After", a.retryAfter)
	}
	if q.meshyV2Read && a.outcome == "ok" {
		// Scope equality to the Hub connection. The provider's credential and its
		// stored fingerprint never leave the gateway in this reply.
		writeJSON(w, a.status, struct {
			APIVersion string          `json:"apiVersion"`
			AccountRef string          `json:"accountRef"`
			CallID     string          `json:"callId"`
			Result     json.RawMessage `json:"result"`
		}{"v2", sha(q.run.Sha256 + ":" + q.connection + ":" + a.key), q.id, a.body})
		return
	}
	writeJSON(w, a.status, a.body)
}

// limits are a connection's file limits with their defaults; a byte limit of 0 is no cap.
func limits(c connection) (fileBytes, replyBytes int64, stall, answer time.Duration) {
	stall, answer = defaultStall, defaultAnswer
	if l := c.Limits; l != nil {
		if l.FileBytes != nil {
			fileBytes = *l.FileBytes
		}
		if l.ReplyBytes != nil {
			replyBytes = *l.ReplyBytes
		}
		// More milliseconds than a Duration holds (about 292 years) saturate instead of wrapping negative.
		ms := func(v int64) time.Duration {
			return time.Duration(min(v, int64(math.MaxInt64/time.Millisecond))) * time.Millisecond
		}
		if l.StallMs != nil {
			stall = ms(*l.StallMs)
		}
		if l.AnswerMs != nil {
			answer = ms(*l.AnswerMs)
		}
	}
	return
}

// scanner finds any of its patterns in a stream, also one split across two writes: each write is searched together
// with the last len(longest)-1 bytes before it.
type scanner struct {
	patterns  [][]byte
	keep      int
	tail, buf []byte
	found     bool
}

func newScanner(patterns [][]byte) *scanner {
	s := &scanner{}
	for _, p := range patterns {
		if len(p) > 0 {
			s.patterns = append(s.patterns, p)
			s.keep = max(s.keep, len(p)-1)
		}
	}
	return s
}

func (s *scanner) write(chunk []byte) bool {
	if s.found || len(s.patterns) == 0 {
		return s.found
	}
	// A value split across the join lies within the tail and the chunk's first keep bytes; the rest is in the chunk.
	s.buf = append(append(s.buf[:0], s.tail...), chunk[:min(len(chunk), s.keep)]...)
	for _, p := range s.patterns {
		if bytes.Contains(chunk, p) || bytes.Contains(s.buf, p) {
			s.found = true
			return true
		}
	}
	if len(chunk) >= s.keep {
		s.tail = append(s.tail[:0], chunk[len(chunk)-s.keep:]...)
	} else if s.tail = append(s.tail, chunk...); len(s.tail) > s.keep {
		s.tail = append(s.tail[:0], s.tail[len(s.tail)-s.keep:]...)
	}
	return false
}

var mediaTypeText = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

// bidiControl: a mark that reorders the text around it, so a shown name could hide its real extension.
func bidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

// fileName: a name that stays inside the multipart header's quotes (no ", no \ escape) and names no path.
func fileName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.TrimSpace(name) == "" || len(name) > 255 || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || bidiControl(r) || r == '"' || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// serveUpload: the request body is the file. It is staged under <state>/files while it is counted, hashed and scanned
// for every key value the gateway holds and the caller's token; only a whole, matching, clean file is sent, as one
// multipart part. Every refusal closes the connection, so an unread body is never taken as the next request.
func (g *gateway) serveUpload(w http.ResponseWriter, r *http.Request, q *request) {
	control, staging := http.NewResponseController(w), false
	refuse := func(a *answer, transfer *contract.CallTransfer) {
		if !staging && r.Header.Get("Expect") == "" {
			// A client that sends at once loses the reason to a reset when unread bytes meet the close: a small,
			// short read first, as for JSON refusals. With Expect: 100-continue the body is never sent.
			control.SetReadDeadline(time.Now().Add(refusedPatience))
			io.CopyN(io.Discard, r.Body, refusedBytes)
		}
		w.Header().Set("Connection", "close")
		g.finish(w, q, a, transfer)
	}
	if a := admit(q); a != nil {
		refuse(a, nil)
		return
	}
	g.transfers.Add(1)
	defer g.transfers.Add(-1)
	fileBytes, _, stall, _ := limits(q.c)
	contentType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if strings.TrimSpace(strings.ToLower(contentType)) != "application/octet-stream" {
		refuse(refusal(400, "error", "file-expected", "an upload tool takes the file bytes as application/octet-stream with X-Fleet-Args"), nil)
		return
	}
	if r.ContentLength < 0 || r.ContentLength == 0 && r.Header.Get("Content-Length") == "" {
		refuse(refusal(411, "error", "length-required", "an upload needs Content-Length"), nil)
		return
	}
	if fileBytes > 0 && r.ContentLength > fileBytes {
		refuse(refusal(413, "error", "file-too-large", fmt.Sprintf("the file is larger than the connection's limit of %d bytes", fileBytes)), nil)
		return
	}
	meta, a := parseUploadMetadata(r, q)
	if a != nil {
		refuse(a, nil)
		return
	}

	if !g.reserveUploadSpace(r.ContentLength) {
		refuse(refusal(507, "error", "staging-failed", "insufficient space for this upload"), nil)
		return
	}
	reservation := r.ContentLength
	defer func() {
		if reservation > 0 {
			g.releaseUploadSpace(reservation)
		}
	}()
	part := filepath.Join(g.config.StateDir, "files", q.id+".part")
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		refuse(refusal(507, "error", "staging-failed", "the file could not be staged"), nil)
		return
	}
	defer os.Remove(part)
	defer file.Close()
	// A stop cancels the staging read at once: nothing reached the provider, so the caller may simply retry.
	staging = true
	var drained atomic.Bool
	g.stagingLock.Lock()
	g.staging[q.id] = func() { drained.Store(true); control.SetReadDeadline(time.Now()) }
	if g.draining.Load() {
		drained.Store(true)
	}
	g.stagingLock.Unlock()
	unstage := func() bool {
		g.stagingLock.Lock()
		defer g.stagingLock.Unlock()
		delete(g.staging, q.id)
		return drained.Load() || g.draining.Load()
	}
	draining := refusal(503, "error", "draining", "the gateway is stopping; the file was not sent, try again")
	patterns := g.uploadSecrets(q)
	scan, hash := newScanner(patterns), sha256.New()
	buf := make([]byte, copyBytes)
	var staged int64
	var readErr, writeErr error
	for !drained.Load() {
		control.SetReadDeadline(time.Now().Add(stall))
		if drained.Load() {
			break // a cancel between the check and the deadline: its deadline was overwritten
		}
		n, err := r.Body.Read(buf)
		if n > 0 {
			if _, writeErr = file.Write(buf[:n]); writeErr != nil {
				break
			}
			hash.Write(buf[:n])
			scan.write(buf[:n])
			staged += int64(n)
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	control.SetReadDeadline(time.Time{})
	g.releaseUploadSpace(reservation)
	reservation = 0
	if unstage() {
		refuse(draining, nil)
		return
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	transfer := &contract.CallTransfer{Direction: contract.CallTransferDirectionUpload, Bytes: staged, MediaType: meta.mediaType, Name: meta.name, Sha256: &sum}
	switch {
	case writeErr != nil:
		logf("staging %s: %v", q.id, writeErr)
		refuse(refusal(507, "error", "staging-failed", "the file could not be staged"), nil)
		return
	case errors.Is(readErr, os.ErrDeadlineExceeded):
		refuse(refusal(408, "error", "stalled", fmt.Sprintf("no file bytes arrived for %s; nothing was sent", stall)), nil)
		return
	case readErr != nil || staged != r.ContentLength:
		refuse(refusal(400, "error", "bad-request", "the file ended before Content-Length; nothing was sent"), nil)
		return
	case scan.found || g.uploadHasSecret(q, meta, file, patterns):
		// No transfer record: its name may be the secret.
		refuse(refusal(422, "error", "secret-found", "the file, its name or media type contains a key value or the caller's token; nothing was sent"), nil)
		return
	case sum != meta.sha:
		refuse(refusal(400, "error", "sha-mismatch", "the received bytes do not match X-Fleet-Sha256; nothing was sent"), transfer)
		return
	}
	g.postUpload(w, r, q, meta, file, transfer, nil)
}

type uploadMetadata struct {
	pathArgs              map[string]json.RawMessage
	name, mediaType, sha  string
	photo                 *contract.TelegramPhotoCaption
	photoEdit             bool
	document              bool
	transcribe            bool
	mediaChat, mediaReply int64
}

func isTelegramPhoto(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "send_photo" && q.t.Path == "/sendPhoto"
}

func isTelegramDocument(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "send_document" && q.t.Path == "/sendDocument"
}

func isTelegramPhotoEdit(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "edit_message_media" && q.t.Path == "/editMessageMedia"
}

func isTelegramCaptionEdit(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "edit_message_caption" && q.t.Path == "/editMessageCaption"
}

func telegramPhotoCaption(args map[string]json.RawMessage, edit bool) (contract.TelegramPhotoCaption, bool) {
	var c contract.TelegramPhotoCaption
	if json.Unmarshal(args["chat_id"], &c.ChatID) != nil || c.ChatID <= 0 ||
		json.Unmarshal(args["caption"], &c.Caption) != nil {
		return c, false
	}
	if edit || args["message_id"] != nil {
		if json.Unmarshal(args["message_id"], &c.MessageID) != nil || c.MessageID <= 0 {
			return c, false
		}
	}
	if raw := args["parse_mode"]; raw != nil && (json.Unmarshal(raw, &c.ParseMode) != nil || c.ParseMode != "HTML") {
		return c, false
	}
	if raw := args["reply_markup"]; raw != nil {
		var markup map[string]json.RawMessage
		if json.Unmarshal(raw, &markup) != nil || markup == nil {
			return c, false
		}
		c.ReplyMarkup = raw
	}
	return c, contract.TelegramCaptionLength(c.Caption, c.ParseMode) <= contract.TelegramCaptionLimit &&
		!strings.ContainsFunc(c.Caption, func(r rune) bool { return r != '\n' && unicode.IsControl(r) })
}

func isTelegramDownload(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "download_file" && q.t.Path == "/getFile"
}

func isOpenAITranscription(q *request) bool {
	return q.c.Provider == "openai" && q.tool == "transcribe_audio" && q.t.Path == "/v1/audio/transcriptions"
}

func parseUploadMetadata(r *http.Request, q *request) (uploadMetadata, *answer) {
	var args map[string]json.RawMessage
	encoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(r.Header.Get("X-Fleet-Args"), "="))
	if err != nil || json.Unmarshal(encoded, &args) != nil || args == nil {
		return uploadMetadata{}, refusal(400, "error", "bad-request", "X-Fleet-Args must be base64url JSON")
	}
	var name, mediaType string
	nameErr := json.Unmarshal(args["name"], &name)
	if len(args["mediaType"]) > 0 && json.Unmarshal(args["mediaType"], &mediaType) != nil {
		mediaType = "\n" // not a string: refused below
	}
	delete(args, "name")
	delete(args, "mediaType")
	var photo *contract.TelegramPhotoCaption
	photoEdit := isTelegramPhotoEdit(q)
	document := isTelegramDocument(q)
	var mediaChat, mediaReply int64
	if isTelegramMediaGroup(q) {
		if json.Unmarshal(args["chat_id"], &mediaChat) != nil || mediaChat <= 0 {
			return uploadMetadata{}, refusal(400, "error", "bad-request", "a private chat is required")
		}
		// Older coordinators omit the reply target until both services are updated.
		if args["message_id"] != nil && (json.Unmarshal(args["message_id"], &mediaReply) != nil || mediaReply <= 0) {
			return uploadMetadata{}, refusal(400, "error", "bad-request", "a positive reply message ID is required")
		}
		delete(args, "chat_id")
		delete(args, "message_id")
	}
	if isTelegramPhoto(q) || photoEdit || document {
		caption, ok := telegramPhotoCaption(args, photoEdit)
		if !ok {
			return uploadMetadata{}, refusal(400, "error", "bad-request", "a private chat and valid caption are required")
		}
		photo = &caption
		for _, field := range []string{"chat_id", "message_id", "caption", "parse_mode", "reply_markup"} {
			delete(args, field)
		}
	}
	pathArgs := maps.Clone(args)
	_, pathErr := fillPath(q.t, args)
	// fillPath took the path fields; any other argument has no place in a file call.
	ok := pathErr == nil && len(args) == 0
	mediaType = strings.ToLower(mediaType)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	want := r.Header.Get("X-Fleet-Sha256")
	switch {
	case !ok || !mediaTypeText.MatchString(mediaType) || !isHex(want, 64) || want != strings.ToLower(want):
		return uploadMetadata{}, refusal(400, "error", "bad-request", "X-Fleet-Args takes the path fields, name and mediaType; X-Fleet-Sha256 is the file's lowercase hex SHA-256")
	case nameErr != nil || !fileName(name):
		return uploadMetadata{}, refusal(400, "error", "bad-file-name", "the file name must be 1 to 255 bytes of UTF-8 without control characters, \", \\ or /")
	}

	return uploadMetadata{pathArgs: pathArgs, name: name, mediaType: mediaType, sha: want, photo: photo, photoEdit: photoEdit, document: document, transcribe: isOpenAITranscription(q), mediaChat: mediaChat, mediaReply: mediaReply}, nil
}

func (g *gateway) uploadSecrets(q *request) [][]byte {
	patterns := [][]byte{[]byte(q.bearer)}
	g.values.Range(func(_, v any) bool { patterns = append(patterns, []byte(v.(string))); return true })
	return patterns
}

func (g *gateway) uploadHasSecret(q *request, meta uploadMetadata, file *os.File, scanned [][]byte) bool {
	current := g.uploadSecrets(q)
	fields := meta.name + "\n" + meta.mediaType
	if meta.photo != nil {
		fields += "\n" + meta.photo.Caption + "\n" + string(meta.photo.ReplyMarkup)
	}
	return newScanner(current).write([]byte(fields)) || g.newKeyIn(file, scanned, current)
}

// admitUpload reads the current snapshot and validates a staged file against its current limits and tool.
func (g *gateway) admitUpload(q *request, meta uploadMetadata, size int64) (string, *answer) {
	g.resolve(q)
	q.offered = q.offered && q.t.File != nil && *q.t.File == contract.GatewayFileModeUpload
	if a := admit(q); a != nil {
		return "", a
	}
	fileBytes, _, _, _ := limits(q.c)
	if fileBytes > 0 && size > fileBytes {
		return "", refusal(413, "error", "file-too-large", fmt.Sprintf("the file is larger than the connection's limit of %d bytes", fileBytes))
	}
	args := maps.Clone(meta.pathArgs)
	path, err := fillPath(q.t, args)
	if err != nil || len(args) > 0 || (meta.photo != nil) != (isTelegramPhoto(q) || isTelegramPhotoEdit(q) || isTelegramDocument(q)) || meta.photoEdit != isTelegramPhotoEdit(q) || meta.document != isTelegramDocument(q) || meta.transcribe != isOpenAITranscription(q) || (meta.mediaChat != 0) != isTelegramMediaGroup(q) {
		return "", refusal(400, "error", "bad-request", "the tool changed while the file arrived")
	}
	return path, nil
}

type uploadCommitHooks struct {
	ready  func(*request) (undo func() error, refusal *answer)
	reject func(http.ResponseWriter, *request, *answer, *contract.CallTransfer)
}

func (g *gateway) postUpload(w http.ResponseWriter, r *http.Request, q *request, meta uploadMetadata, file *os.File, transfer *contract.CallTransfer, commit *uploadCommitHooks) (keepStage bool) {
	reject := g.finish
	if commit != nil && commit.reject != nil {
		reject = commit.reject
	}
	again := *q
	path, a := g.admitUpload(&again, meta, transfer.Bytes)
	if a != nil {
		reject(w, q, a, transfer)
		return false
	}
	draining := refusal(503, "error", "draining", "the file was not sent")
	if g.draining.Load() || r.Context().Err() != nil {
		if commit == nil {
			g.finish(w, q, draining, transfer)
		} else {
			replyCall(w, q, draining)
		}
		return true
	}
	if commit != nil {
		undo, a := commit.ready(&again)
		if a != nil {
			reject(w, &again, a, transfer)
			return false
		}
		if g.draining.Load() || r.Context().Err() != nil {
			if err := undo(); err != nil {
				replyCall(w, &again, refusal(507, "unknown", "staging-failed", "the commit record could not be restored"))
				return false
			}
			replyCall(w, &again, draining)
			return true
		}
	}
	// Durable commit writes may have outlasted a token revocation, intake pause or size-cap change.
	if commit != nil {
		current := again
		path, a = g.admitUpload(&current, meta, transfer.Bytes)
		if a != nil {
			reject(w, &again, a, transfer)
			return false
		}
		again = current
	}
	_, _, stall, answerWait := limits(again.c)
	upload, a := providerUploadBody(meta, file, transfer.Bytes, g.uploadSecrets(&again))
	if a == nil {
		upload.stall, upload.answer = stall, answerWait
		a = g.call(r.Context(), q.connection, again.c, again.p, again.t, path, upload)
		if meta.transcribe && a.problem != nil {
			a.problem = ptr("The transcription provider refused the call")
		}
	}
	g.finish(w, &again, a, transfer)
	return false
}

// newKeyIn: a key value loaded while the file was staging is in the staged file.
func (g *gateway) newKeyIn(file *os.File, before, now [][]byte) bool {
	seen, added := map[string]bool{}, [][]byte{}
	for _, p := range before {
		seen[string(p)] = true
	}
	for _, p := range now {
		if !seen[string(p)] {
			added = append(added, p)
		}
	}
	if len(added) == 0 {
		return false
	}
	scan, buf := newScanner(added), make([]byte, copyBytes)
	for offset := int64(0); ; {
		n, err := file.ReadAt(buf, offset)
		if n > 0 && scan.write(buf[:n]) {
			return true
		}
		offset += int64(n)
		if err != nil {
			return false
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type downloadHeaderMeta struct {
	Bytes     int64  `json:"bytes"`
	MediaType string `json:"mediaType"`
	Name      string `json:"name"`
	// WholeBytes: the size of the file on the server when the stream is only its end (files_get tailBytes).
	WholeBytes *int64 `json:"wholeBytes,omitempty"`
}

var keyedFilePath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*$`)

// serveDownload: a JSON lookup with the key names the file (fileFrom fields); the file itself is fetched from the
// provider's relative URL, optionally under the lookup credential, and streamed unchanged. A started spool line is durable before
// the response headers leave, a completed line follows the stream. nil: the call was answered here; else the answer
// of a call refused or failed before any byte was sent.
func (g *gateway) serveDownload(w http.ResponseWriter, r *http.Request, q *request, path string, sent []byte) *answer {
	g.transfers.Add(1)
	defer g.transfers.Add(-1)
	_, replyBytes, stall, answerWait := limits(q.c)
	lookup := g.call(r.Context(), q.connection, q.c, q.p, q.t, path, body{data: sent})
	if lookup.outcome != "ok" || lookup.status < 200 || lookup.status > 299 {
		if deref(q.t.FileFrom.KeyPrefix) != "" {
			lookup.body = refusal(lookup.status, lookup.outcome, lookup.err, "The provider refused the keyed file lookup").body
			if lookup.problem != nil {
				lookup.problem = ptr("The provider refused the keyed file lookup")
			}
		}
		return lookup
	}
	fail := func(status int, outcome, code, reason string) *answer {
		a := refusal(status, outcome, code, reason)
		a.key, a.usage = lookup.key, lookup.usage
		return a
	}
	from := q.t.FileFrom
	rel, name, mediaType := stringAt(lookup.body, from.Url), stringAt(lookup.body, from.Name), stringAt(lookup.body, from.MediaType)
	size, sized := usageAt(lookup.body, from.Bytes)
	sized = sized && size < math.MaxInt64/2 // a size near the int64 limit is not a file
	base, err := url.Parse(q.p.BaseUrl)
	if err != nil {
		return fail(502, "error", "provider-body", "the provider base URL is invalid")
	}
	origin := base.Scheme + "://" + base.Host
	keyed := deref(from.KeyPrefix) != ""
	if keyed {
		// The provider supplies only path segments. Escapes, URL syntax and navigation may not change the keyed endpoint.
		if lookup.fileKey == "" || !keyedFilePath.MatchString(rel) || dotSegment(rel) {
			return fail(502, "error", "provider-body", "the lookup reply has no valid keyed file path")
		}
		rel = *from.KeyPrefix + deref(q.p.KeyPath) + url.PathEscape(lookup.fileKey) + "/" + rel
	}
	target, err := url.Parse(origin + rel)
	// Only a path on the provider's own host: an absolute or protocol-relative URL would send the caller elsewhere.
	if (!sized && !keyed) || !strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "//") || strings.Contains(rel, "\\") || err != nil || target.Host != base.Host {
		return fail(502, "error", "provider-body", "the lookup reply has no relative file URL and size")
	}
	if replyBytes > 0 && size > replyBytes {
		return fail(413, "error", "reply-too-large", fmt.Sprintf("the file is larger than the connection's limit of %d bytes", replyBytes))
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(answerWait, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	fetchCtx := ctx
	if keyed {
		// The call spool measures this transfer. Keep transport errors containing the credential URL out of tracing.
		fetchCtx = obs.Unrecorded(ctx)
	}
	fetch, err := http.NewRequestWithContext(fetchCtx, "GET", target.String(), nil)
	if err != nil {
		return fail(502, "error", "provider-body", "the file URL is invalid")
	}
	// No key header is needed. Identity keeps the bytes and their length as the provider stores them.
	fetch.Header.Set("Accept-Encoding", "identity")
	response, err := g.client.Do(fetch)
	switch {
	case err != nil && stalled.Load():
		return fail(504, "error", "provider-stalled", "the provider did not answer the file request in time")
	case err != nil && r.Context().Err() != nil:
		return fail(499, "error", "caller-cancelled", "the caller cancelled the call")
	case err != nil:
		return fail(502, "error", "provider-unreachable", "the file request got no answer")
	}
	defer response.Body.Close()
	if !timer.Stop() {
		// The answer wait ran out as the headers came: the fetch is cancelled, so no byte of it can be read.
		return fail(504, "error", "provider-stalled", "the provider did not answer the file request in time")
	}
	switch status := response.StatusCode; {
	case status >= 300 && status <= 399:
		return fail(502, "error", "provider-redirect", fmt.Sprintf("the file request answered HTTP %d; the redirect is not followed", status))
	case status < 200 || status > 299:
		return fail(502, "error", fmt.Sprintf("provider-%d", status), fmt.Sprintf("the file request answered HTTP %d", status))
	case sized && response.ContentLength >= 0 && response.ContentLength != size:
		return fail(502, "error", "provider-body", "the file's length differs from the lookup size")
	}
	if !sized {
		size = response.ContentLength
		if size < 0 || size >= math.MaxInt64/2 {
			return fail(502, "error", "provider-body", "the file request answered without a valid length")
		}
		if replyBytes > 0 && size > replyBytes {
			return fail(413, "error", "reply-too-large", "the file is larger than the connection's limit")
		}
	}
	if size == 0 {
		// A 0-byte answer is whole at once: an empty file is checked before any header leaves.
		var one [1]byte
		timer.Reset(stall)
		k, err := response.Body.Read(one[:])
		for k == 0 && err == nil {
			k, err = response.Body.Read(one[:])
		}
		timer.Stop()
		switch {
		case k > 0:
			return fail(502, "error", "provider-body", "the file is longer than the lookup size")
		case err != io.EOF && stalled.Load():
			return fail(504, "error", "provider-stalled", "the provider stopped sending the file")
		case err != io.EOF:
			return fail(502, "error", "provider-body", "the file request was cut off")
		}
	}
	started := g.line(q, &answer{status: 200, outcome: "unknown", err: "download-unfinished", key: lookup.key, usage: lookup.usage})
	started.Phase = ptr(contract.CallPhaseStarted)
	started.Transfer = &contract.CallTransfer{Direction: contract.CallTransferDirectionDownload, Bytes: size, MediaType: mediaType, Name: name}
	if !g.spool.append(started) {
		// No byte leaves before the call is on record.
		return fail(503, "error", "spool-failed", "the call could not be recorded; the file was not sent")
	}
	meta, _ := json.Marshal(downloadHeaderMeta{Bytes: size, MediaType: mediaType, Name: name})
	writeRaw(w, size, map[string]string{"X-Fleet-Call-Id": q.id, "X-Fleet-Outcome": "ok", "X-Fleet-File": base64.RawURLEncoding.EncodeToString(meta)})
	control := http.NewResponseController(w)
	hash, buf := sha256.New(), make([]byte, copyBytes)
	var delivered int64
	code := ""
	defer control.SetWriteDeadline(time.Time{}) // net/http clears it too; the kept-alive connection never inherits it
	for code == "" && delivered < size {
		timer.Reset(stall)
		// One byte past the file's end shows a longer body; the last bytes leave only once the provider body ends with
		// them, since a caller that has Content-Length bytes takes the file as whole.
		n, err := response.Body.Read(buf[:min(int64(len(buf)), size-delivered+1)])
		longer, last := delivered+int64(n) > size, delivered+int64(n) == size
		if last && err == nil {
			var one [1]byte
			for k := 0; k == 0 && err == nil; {
				k, err = response.Body.Read(one[:])
				longer = k > 0
			}
		}
		timer.Stop() // a slow caller is not a stalled provider
		if longer {
			code = "provider-body"
			break
		}
		if last && err != nil && err != io.EOF {
			n = 0
		}
		if n > 0 {
			control.SetWriteDeadline(time.Now().Add(stall))
			written, werr := w.Write(buf[:n])
			hash.Write(buf[:written])
			delivered += int64(written)
			if werr != nil {
				code = "download-cut"
				if errors.Is(werr, os.ErrDeadlineExceeded) {
					code = "client-stalled"
				}
			}
		}
		switch {
		case code != "" || err == nil:
		case err == io.EOF && delivered == size: // whole, even if the stall timer fired just after the last read
		case stalled.Load():
			code = "provider-stalled"
		default:
			code = "download-cut" // a short provider body, or the caller left
		}
	}
	timer.Stop()
	if code == "" {
		control.SetWriteDeadline(time.Now().Add(stall))
		if err := control.Flush(); err != nil {
			code = "download-cut"
			if errors.Is(err, os.ErrDeadlineExceeded) {
				code = "client-stalled"
			}
		}
	}
	// No usage, disabled key or key problem: those rode on the started line and must not count twice.
	done := g.line(q, &answer{status: 200, outcome: "ok", key: lookup.key})
	done.Phase = ptr(contract.CallPhaseCompleted)
	done.Transfer = &contract.CallTransfer{Direction: contract.CallTransferDirectionDownload, Bytes: delivered, MediaType: mediaType, Name: name}
	if code == "" {
		sum := hex.EncodeToString(hash.Sum(nil))
		done.Transfer.Sha256 = &sum
	} else {
		done.Outcome, done.ErrorCode = contract.CallOutcomeError, &code
	}
	g.spool.append(done)
	obs.MarkDecision(w, done.ServiceDecision())
	if code != "" {
		// The caller sees a cut connection, never a short file that ends cleanly.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func hygieneBodyAllowed(provider string, args map[string]json.RawMessage) bool {
	for setting, value := range args {
		if !contract.ForgeHygieneSettingAllowed(provider, setting) || strings.TrimSpace(string(value)) != "true" {
			return false
		}
	}
	return len(args) != 0
}

func gitLabProjectSettingsBodyAllowed(args map[string]json.RawMessage) bool {
	_, hasProject := args["project_id"]
	if !hasProject || len(args) < 2 {
		return false
	}
	for setting, raw := range args {
		if setting == "project_id" {
			continue
		}
		if setting != "allow_merge_on_skipped_pipeline" && !contract.ForgeHygieneSettingAllowed(contract.GitLabHygiene, setting) {
			return false
		}
		if value := string(raw); value != "true" && value != "false" {
			return false
		}
	}
	return true
}

// fillPath puts body fields into {field} in the catalogue path (Meshy task id); a used field leaves the body.
// Query fields are query-escaped. A field before "?" is path-escaped only if it represents a single segment.
// The caller never selects a key: api_key is dropped, and catalogue fields (Tavily include_usage) are added.
func fillPath(t tool, body map[string]json.RawMessage) (string, error) {
	delete(body, "api_key")
	for k, v := range t.Inject {
		body[k] = v
	}
	// The template is read once from the left, so an inserted value is never read as a field, and whether a field is in
	// the query depends on the template's own "?", not on what earlier values contain.
	var out strings.Builder
	rest, query := t.Path, false
	for {
		start := strings.IndexByte(rest, '{')
		if start < 0 {
			out.WriteString(rest)
			return out.String(), nil
		}
		query = query || strings.IndexByte(rest[:start], '?') >= 0
		length := strings.IndexByte(rest[start:], '}')
		if length < 0 {
			return "", errors.New("the tool has an invalid path template")
		}
		field := rest[start+1 : start+length]
		raw, present := body[field]
		if !present {
			return "", pathArgumentError(t, field, "missing")
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			// A whole number (a page offset sent as 50, not "50") is taken as its digits.
			var n json.Number
			if json.Unmarshal(raw, &n) != nil {
				return "", pathArgumentError(t, field, "invalid")
			}
			value = n.String()
		}
		if value == "" {
			return "", pathArgumentError(t, field, "invalid")
		}
		if pattern, ok := t.PathPatterns[field]; ok {
			// Patterns compiled when the snapshot loaded; a "." or ".." path segment never reaches the provider.
			if !regexp.MustCompile(pattern).MatchString(value) || !query && dotSegment(value) {
				return "", pathArgumentError(t, field, "invalid")
			}
		} else if strings.IndexFunc(value, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
		}) >= 0 {
			return "", pathArgumentError(t, field, "invalid")
		}
		delete(body, field)
		if query {
			// A query value (a YouTrack search) is escaped, so it cannot add or end a parameter.
			value = url.QueryEscape(value)
		} else if contains(t.PathSegmentFields, field) {
			value = url.PathEscape(value)
		}
		out.WriteString(rest[:start])
		out.WriteString(value)
		rest = rest[start+length+1:]
	}
}

// pathArgumentError uses the advertised schema for guidance only. Path validation stays in fillPath.
func pathArgumentError(t tool, field, problem string) error {
	reason := fmt.Sprintf("%s path argument %q.", problem, field)
	var schema struct {
		Required   []string
		Properties map[string]struct{ Description string }
	}
	if json.Unmarshal(t.Rest["inputSchema"], &schema) == nil {
		if len(schema.Required) > 0 {
			reason += " Required arguments are " + strings.Join(schema.Required, ", ") + "."
		}
		if guidance := schema.Properties[field].Description; guidance != "" {
			reason += " " + guidance
		}
	}
	return errors.New(reason)
}

var (
	youtrackProjectPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,30}$`)
	youtrackUserID        = regexp.MustCompile(`^[0-9]+-[0-9]+$`)
)

// youtrackProjectPath validates the create request before moving its optional template to the query.
func youtrackProjectPath(path string, args map[string]json.RawMessage) (string, error) {
	var name, shortName string
	if json.Unmarshal(args["name"], &name) != nil || strings.TrimSpace(name) == "" {
		return "", errors.New("name must be a nonblank string")
	}
	if json.Unmarshal(args["shortName"], &shortName) != nil || !youtrackProjectPrefix.MatchString(shortName) {
		return "", errors.New("shortName must start with a letter and contain at most 31 letters, digits or underscores")
	}
	var leader map[string]string
	if json.Unmarshal(args["leader"], &leader) != nil || len(leader) != 1 || !youtrackUserID.MatchString(leader["id"]) {
		return "", errors.New("leader must contain only id, a YouTrack user database ID")
	}
	for field, raw := range args {
		switch field {
		case "name", "shortName", "leader":
		case "description":
			var description *string
			if json.Unmarshal(raw, &description) != nil || description == nil {
				return "", errors.New("description must be a string")
			}
		case "template":
			var template string
			if json.Unmarshal(raw, &template) != nil || (template != "scrum" && template != "kanban") {
				return "", errors.New("template must be scrum or kanban")
			}
			path += "&template=" + url.QueryEscape(template)
		default:
			return "", errors.New("project_create accepts only name, shortName, leader, description and template")
		}
	}
	delete(args, "template")
	return path, nil
}

// Anthropic's fixed native routes need no caller-selected URL or headers.
func anthropicPath(path string, body map[string]json.RawMessage) (string, bool) {
	if path == "/v1/models" {
		query := url.Values{}
		for field, raw := range body {
			switch field {
			case "limit":
				var n int64
				if json.Unmarshal(raw, &n) != nil || n < 1 || n > 1000 {
					return "", false
				}
				query.Set(field, strconv.FormatInt(n, 10))
			case "after_id", "before_id":
				var value string
				if json.Unmarshal(raw, &value) != nil || value == "" {
					return "", false
				}
				query.Set(field, value)
			default:
				return "", false
			}
		}
		if len(query) != 0 {
			path += "?" + query.Encode()
		}
		return path, true
	}
	if path != "/v1/messages" {
		return "", false
	}
	for field, raw := range body {
		switch field {
		case "model", "max_tokens", "messages", "system", "metadata", "stop_sequences", "tools", "tool_choice", "thinking", "output_config", "cache_control", "service_tier":
			// The provider validates native content and model-specific options.
		case "stream":
			if string(raw) != "false" {
				return "", false
			}
		default:
			return "", false
		}
	}
	var model string
	var maxTokens int64
	var messages []json.RawMessage
	if json.Unmarshal(body["model"], &model) != nil || model == "" ||
		json.Unmarshal(body["max_tokens"], &maxTokens) != nil || maxTokens < 1 ||
		json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 {
		return "", false
	}
	return path, true
}

// tokensAt reads a model reply's token split and model by its usageFields: input without cache reads, output with
// reasoning, as an agent run's totals count them. Input, output and model are required; an optional count that is
// absent or null is none.
func tokensAt(data, request []byte, f *contract.GatewayUsageFields) (*contract.CallTokens, string, bool) {
	model := stringAt(data, f.Model)
	if model == "" && f.Agent != nil {
		model = stringAt(data, *f.Agent)
	}
	if model == "" && f.ModelInRequest != nil && *f.ModelInRequest {
		model = stringAt(request, "model")
	}
	input, inOK := usageAt(data, f.Input)
	output, outOK := usageAt(data, f.Output)
	if model == "" || !inOK || !outOK {
		return nil, "", false
	}
	optional := func(field *string) (*int64, bool) {
		if field == nil {
			return nil, true
		}
		if raw, ok := jsonAt(data, *field); !ok || string(raw) == "null" {
			return nil, true
		}
		n, ok := usageAt(data, *field)
		return &n, ok
	}
	cacheRead, ok1 := optional(f.CacheRead)
	cacheWrite, ok2 := optional(f.CacheWrite)
	reasoning, ok3 := optional(f.Reasoning)
	extra, ok4 := optional(f.InputExtra)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, "", false
	}
	if extra != nil {
		var ok bool
		if input, ok = tokenSum(input, *extra); !ok {
			return nil, "", false
		}
	}
	if f.InputHasCacheRead != nil && *f.InputHasCacheRead {
		cached, ok := tokenSum(ptrValue(cacheRead), ptrValue(cacheWrite))
		if !ok || cached > input {
			return nil, "", false
		}
		input -= cached
	}
	if reasoning != nil && (f.OutputHasReasoning == nil || !*f.OutputHasReasoning) {
		var ok bool
		if output, ok = tokenSum(output, *reasoning); !ok {
			return nil, "", false
		}
	}
	return &contract.CallTokens{Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite, Reasoning: reasoning,
		Kinds: tokenKinds(data, f, input, output, ptrValue(cacheRead), ptrValue(reasoning))}, model, true
}

// tokenKinds: the reported tokens by kind, under their price unit. Counts that do not fit their total are left out, so the
// price of that total stays a lower bound.
func tokenKinds(data []byte, f *contract.GatewayUsageFields, input, output, cacheRead, reasoning int64) map[string]int64 {
	in, out, cached := kindsAt(data, f.InputKinds), kindsAt(data, f.OutputKinds), kindsAt(data, f.CacheReadKinds)
	if f.InputHasCacheRead != nil && *f.InputHasCacheRead && cacheRead > 0 {
		if len(cached) == 0 && len(in) == 1 {
			cached = map[string]int64{}
			for kind := range in {
				cached[kind] = cacheRead
			}
		}
		if len(cached) == 0 {
			in = nil
		}
		for kind, n := range cached {
			if in != nil {
				in[kind] -= n
			}
		}
	}
	if len(out) > 0 && (f.OutputHasReasoning == nil || !*f.OutputHasReasoning) {
		out["text"] += reasoning
	}
	kinds := map[string]int64{}
	for _, u := range []struct {
		unit   string
		total  int64
		counts map[string]int64
	}{{"input_tokens", input, in}, {"output_tokens", output, out}, {"cache_read_tokens", cacheRead, cached}} {
		var sum int64
		fits := true
		for _, n := range u.counts {
			fits = fits && n >= 0 && n <= u.total-sum
			sum += n
		}
		for kind, n := range u.counts {
			if fits && n > 0 {
				kinds[kind+"_"+u.unit] = n
			}
		}
	}
	if len(kinds) == 0 {
		return nil
	}
	return kinds
}

// kindsAt reads tokens by kind: [{"modality": "VIDEO", "tokens": 9}] (tokenCount in generateContent) or {"text_tokens": 9}.
func kindsAt(data []byte, field *string) map[string]int64 {
	if field == nil {
		return nil
	}
	raw, _ := jsonAt(data, *field)
	kinds := map[string]int64{}
	var list []struct {
		Modality   string `json:"modality"`
		Tokens     int64  `json:"tokens"`
		TokenCount int64  `json:"tokenCount"`
	}
	if json.Unmarshal(raw, &list) == nil {
		for _, k := range list {
			kinds[strings.ToLower(k.Modality)] += k.Tokens + k.TokenCount
		}
		return kinds
	}
	for _, kind := range []string{"text", "image", "audio", "video"} {
		if n, ok := usageAt(raw, kind+"_tokens"); ok {
			kinds[kind] = n
		}
	}
	return kinds
}

// tokenSum adds non-negative counts; false when the sum does not fit.
func tokenSum(ns ...int64) (int64, bool) {
	var total int64
	for _, n := range ns {
		if n > math.MaxInt64-total {
			return 0, false
		}
		total += n
	}
	return total, true
}

func ptrValue(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func jsonAt(data []byte, field string) (json.RawMessage, bool) {
	raw := json.RawMessage(data)
	for _, f := range strings.Split(field, ".") {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil {
			return nil, false
		}
		var ok bool
		if raw, ok = m[f]; !ok {
			return nil, false
		}
	}
	return raw, true
}

func floatAt(data []byte, field string) (float64, bool) {
	raw, ok := jsonAt(data, field)
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

// usageAt reads a non-negative integer at a dotted field of a JSON reply.
func usageAt(data []byte, field string) (int64, bool) {
	n, ok := floatAt(data, field)
	if !ok || n < 0 || n != float64(int64(n)) {
		return 0, false
	}
	return int64(n), true
}

func dotSegment(value string) bool {
	for _, part := range strings.Split(value, "/") {
		if part == "." || part == ".." {
			return true
		}
	}
	return false
}

// stringAt reads a string at a dotted field of a JSON reply ("" when absent).
func stringAt(data []byte, field string) string {
	raw, ok := jsonAt(data, field)
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
