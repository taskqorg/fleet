package main

// Site passes (docs/designs/fleet-project-access.md#site-passes): the coordinator signs in to a declared site with the
// credential it alone holds and hands an owner-held host only the site's own session cookie. That cookie opens one host
// and ends by itself; the credential never leaves the coordinator.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/obs"
)

const (
	siteSessionCookie = "CF_Authorization"
	// sitePassRenewGap: a pass this young is the answer to a renewal too, so a site that refuses every pass is not
	// signed in to on each try.
	sitePassRenewGap = time.Minute
)

// siteSignInClient never follows a redirect: the credential goes to the declared origin only.
var siteSignInClient = obs.Client("site", &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})

// sitePasses holds the last pass of each target in memory; after a restart the next request signs in again.
type sitePasses struct {
	mu      sync.Mutex
	targets map[string]*sitePassSlot
	issued  map[string]string // the one-way hash of each target's last pass (known)
}

type sitePassSlot struct {
	mu         sync.Mutex // one sign-in per target at a time
	generation string
	signedIn   time.Time
	pass       contract.SitePass
}

func (c *sitePasses) slot(key string) *sitePassSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.targets == nil {
		c.targets = map[string]*sitePassSlot{}
	}
	if c.targets[key] == nil {
		c.targets[key] = &sitePassSlot{}
	}
	return c.targets[key]
}

// known tells whether a request's Access token is a pass this process issued: "issued", "other" or "absent". It takes no
// slot lock: a sign-in to Fleet's own site holds one while its request arrives here.
func (c *sitePasses) known(token string) string {
	if token == "" {
		return "absent"
	}
	hash := sha256hex([]byte(token))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, issued := range c.issued {
		if issued == hash {
			return "issued"
		}
	}
	return "other"
}

func (c *sitePasses) remember(key, cookie string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.issued == nil {
		c.issued = map[string]string{}
	}
	c.issued[key] = sha256hex([]byte(cookie))
}

func (c *sitePasses) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.targets, key)
}

// issue: the target's pass under grant, signed in anew when there is none, the grant or its credential changed, half of
// its life is over, or the caller saw the site refuse it (renew). reason is empty with a pass.
func (c *sitePasses) issue(ctx context.Context, client *http.Client, key string, grant siteGrantStatus, renew bool) (pass contract.SitePass, reason string) {
	s := c.slot(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.generation != grant.generation {
		s.generation, s.pass, s.signedIn = grant.generation, contract.SitePass{}, time.Time{}
	}
	if now.UnixMilli() < s.pass.RenewAfter && (!renew || now.Sub(s.signedIn) < sitePassRenewGap) {
		return s.pass, ""
	}
	cookie, reason := siteSession(ctx, client, grant.production)
	if reason != "verified" {
		return pass, reason
	}
	issued, until, ok := sessionLife(cookie)
	if !ok || until <= now.UnixMilli() {
		return pass, "no_session"
	}
	pass = contract.SitePass{Origin: grant.production.Origin, Cookie: cookie, IssuedAt: issued, RenewAfter: issued + (until-issued)/2, ValidUntil: until}
	if grant.expiresAt != nil {
		pass.ValidUntil = min(until, *grant.expiresAt)
		pass.RenewAfter = min(pass.RenewAfter, pass.ValidUntil)
	}
	s.pass, s.signedIn = pass, now
	c.remember(key, cookie)
	return pass, ""
}

// siteDatabase runs one database part of a browser access request under its own span, so a trace tells it from the
// outside sign-in (site_access.sign_in, site_access.sign_in_root). A refusal in Fleet's own words is no span error.
func siteDatabase(ctx context.Context, work func() error) error {
	_, span := obs.Start(ctx, "site_access.database", obs.KindInternal)
	err := work()
	if refusal := (*HTTPError)(nil); errors.As(err, &refusal) {
		span.End(nil)
	} else {
		span.End(err)
	}
	return err
}

// siteRequest sends one sign-in request and records its answer on span.
func siteRequest(client *http.Client, req *http.Request, span *obs.Span) (*http.Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		span.Fail(obs.Classify(err))
		return nil, err
	}
	span.Set("http.response.status_code", strconv.Itoa(resp.StatusCode))
	return resp, nil
}

// checkSite is the coordinator's own check of an authenticated target. An Access target is verified only with a session:
// an open readiness page answers anyone, so it alone proves no sign-in.
func checkSite(ctx context.Context, client *http.Client, kind contract.AgentSiteAuthKind, site *contract.BrowserProductionAccess) string {
	if kind != contract.AgentSiteAuthKindCloudflareAccess {
		_, reason := siteSignIn(ctx, client, site)
		return reason
	}
	cookie, reason := siteSession(ctx, client, site)
	// The item is access, not health: a session means the sign-in was accepted, whatever page stands behind it.
	if cookie != "" && reason == "unexpected_status" {
		return "verified"
	}
	if reason == "verified" && cookie == "" {
		return "auth_rejected"
	}
	return reason
}

// siteSession signs in to an Access site: with its readiness request, else at its root.
func siteSession(ctx context.Context, client *http.Client, site *contract.BrowserProductionAccess) (cookie, reason string) {
	cookie, reason = siteSignIn(ctx, client, site)
	if reason == "verified" && cookie == "" {
		return siteRootSession(ctx, client, site)
	}
	return cookie, reason
}

// siteSignIn makes the target's readiness request with its credential and checks the identity it answers. cookie is the
// host-only Access session the site set, empty when it set none.
func siteSignIn(ctx context.Context, client *http.Client, site *contract.BrowserProductionAccess) (cookie, reason string) {
	ctx, span := obs.Start(ctx, "site_access.sign_in", obs.KindClient)
	defer span.End(nil) // the answer's body is part of the sign-in
	probe := site.ReadinessProbe
	var body io.Reader
	if probe.Method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, probe.Method, site.Origin+probe.Path, body)
	if err != nil {
		return "", "probe_failed"
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", site.Origin)
	}
	for _, h := range site.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := siteRequest(client, req, span)
	if err != nil {
		return "", "probe_failed"
	}
	defer resp.Body.Close()
	switch {
	case toSignIn(resp):
		return "", "auth_rejected"
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		if session := sessionCookie(resp); session != "" {
			return session, "unexpected_status" // signed in, and the application behind refused the page
		}
		return "", "auth_rejected"
	case probe.Status != nil && resp.StatusCode != int(*probe.Status), probe.Status == nil && resp.StatusCode != http.StatusOK:
		return sessionCookie(resp), "unexpected_status"
	}
	if probe.IdentityField != nil {
		var answer map[string]any
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", "probe_failed"
		}
		if json.Unmarshal(raw, &answer) != nil || answer[*probe.IdentityField] != any(deref(probe.ExpectedIdentity)) {
			return "", "identity_mismatch"
		}
	}
	return sessionCookie(resp), "verified"
}

// siteRootSession takes the session from the site's root when the verified readiness page is open to everyone: Access
// lets such a page through and signs nobody in there. The answer's status counts only without a
// session: a busy or failing root (429, 5xx) proves nothing about the credential.
func siteRootSession(ctx context.Context, client *http.Client, site *contract.BrowserProductionAccess) (cookie, reason string) {
	ctx, span := obs.Start(ctx, "site_access.sign_in_root", obs.KindClient)
	defer span.End(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, site.Origin+"/", nil)
	if err != nil {
		return "", "probe_failed"
	}
	for _, h := range site.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := siteRequest(client, req, span)
	if err != nil {
		return "", "probe_failed"
	}
	defer resp.Body.Close()
	if toSignIn(resp) {
		return "", "auth_rejected"
	}
	cookie = sessionCookie(resp)
	if cookie == "" && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) {
		return "", "unexpected_status"
	}
	return cookie, "verified"
}

// toSignIn: Access sends the request to its sign-in page.
func toSignIn(resp *http.Response) bool {
	to, err := url.Parse(resp.Header.Get("Location"))
	return err == nil && strings.HasSuffix(to.Hostname(), ".cloudflareaccess.com")
}

// sessionCookie: the Access session resp sets for its own host only, or empty.
func sessionCookie(resp *http.Response) (value string) {
	for _, set := range resp.Cookies() {
		if set.Name == siteSessionCookie && set.Domain == "" && set.Valid() == nil {
			value = set.Value
		}
	}
	return value
}

// sessionLife reads when an Access session began and ends from its token, in Unix milliseconds.
func sessionLife(token string) (issued, until int64, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return 0, 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iat int64 `json:"iat"`
		Exp int64 `json:"exp"`
	}
	if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Iat <= 0 || claims.Exp <= claims.Iat {
		return 0, 0, false
	}
	return claims.Iat * 1000, claims.Exp * 1000, true
}

// sitePass answers a host's request for a pass and records it, never its value.
func sitePass(q *Request, r *contract.BrowserAccessRequest) (contract.BrowserAccessReply, error) {
	out := contract.BrowserAccessReply{Managed: ptr(true)}
	id := deref(r.TargetId)
	key := r.ProjectId + "/" + id
	refuse := func(code int, cause, next string) error {
		q.app.sitePasses.drop(key)
		return fail(code, fmt.Sprintf("No pass for project %s, target %s: %s. Next: %s.", r.ProjectId, id, cause, next))
	}
	var grant siteGrantStatus
	err := siteDatabase(q.ctx(), func() error {
		return q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
			grant, err = sitePassGrant(q, r.ProjectId, id, refuse)
			return err
		})
	})
	if err != nil {
		return out, err
	}
	from := time.Now()
	pass, reason := q.app.sitePasses.issue(q.ctx(), siteSignInClient, key, grant, isTrue(r.Renew))
	outsideWait(q, from)
	if reason != "" {
		cause, next, passing := sitePassFailure(reason, grant.production.Origin)
		if passing { // the site may be back in a moment: a host may go on with a pass that is still valid
			return out, fail(http.StatusServiceUnavailable, fmt.Sprintf("No new pass for project %s, target %s: %s. Next: %s.", r.ProjectId, id, cause, next))
		}
		return out, refuse(http.StatusConflict, cause, next)
	}
	out.TargetId, out.Generation, out.Pass = &id, &grant.generation, &pass
	return out, siteDatabase(q.ctx(), func() error {
		return q.app.store.Write(q.ctx(), q, nil, func(q *Request) error {
			return audit(q, "site:"+key, "pass", nil, map[string]any{"hostId": q.hostID(), "origin": pass.Origin, "validUntil": pass.ValidUntil},
				auditExtra{Until: &pass.ValidUntil, Holder: q.host.Holder, ProjectID: &r.ProjectId})
		})
	})
}

// outsideWait records on the request span that the time since from went to an outside site's sign-in, the request's own or
// another one it waited for. That is not Fleet's slowness: the latency rule subtracts it (obs/schema.sql latency_ns).
func outsideWait(q *Request, from time.Time) {
	setHTTPSpanAttr(q.ctx(), "fleet.outside_wait_ns", strconv.FormatInt(time.Since(from).Nanoseconds(), 10))
}

// sitePassGrant: the target's approved credential, or the refusal in plain words.
func sitePassGrant(q *Request, projectID, id string, refuse func(code int, cause, next string) error) (none siteGrantStatus, _ error) {
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		var missing *HTTPError
		if errors.As(err, &missing) && missing.Code == http.StatusNotFound {
			return none, refuse(404, "Fleet has no such project", "check the project ID with projects_view")
		}
		return none, err
	}
	p := agentView[siteAccessProject](settings)
	if !managedSiteHolder(q, q.host.Holder) {
		return none, refuse(403, "host "+q.hostID()+" is not held by the Fleet owner", "ask for it on an owner-held host, or open the site with project-browser in a Fleet run")
	}
	if !p.hostEligible(q.hostID()) {
		return none, refuse(403, "the project gives its sites to its own hosts only, and "+q.hostID()+" is not one (or the project does not use the browser tool)",
			"add the host to the project's environments and browser to execution.tools")
	}
	if projectID == contract.ProductionBrowserProject && ambientSiteAccess(projectID, p.Config) == nil && id == contract.ProductionBrowserTarget && !legacySiteRetired(secretDir(), projectID) {
		grant := fleetSiteGrant()
		if grant.reason != "" {
			return none, refuse(409, "Fleet's own site credential is missing or damaged on the coordinator", "the owner installs project-browser/site-agents.json again")
		}
		return grant, nil
	}
	target := p.target(id)
	if target == nil {
		declared := []string{}
		if p.Config != nil {
			for _, t := range p.Config.Targets {
				declared = append(declared, t.Id)
			}
		}
		if len(declared) == 0 {
			return none, refuse(404, "the project declares no site", "add the site to the project's agentSiteAccess setting")
		}
		return none, refuse(404, "the project declares no such site; it declares "+strings.Join(declared, ", "), "use one of these")
	}
	if fleetCaptureSite(projectID, *target) {
		return none, refuse(403, "Fleet web verification does not issue standalone site passes",
			"open it with project-browser in an authorized task-linked verification session")
	}
	switch target.AuthKind {
	case contract.AgentSiteAuthKindNone:
		return none, refuse(409, target.Origin+" needs no sign-in", "open it without a pass")
	case contract.AgentSiteAuthKindVerificationHeader:
		return none, refuse(409, target.Origin+" is opened by a secret header on every request and gives no session, so there is nothing short-lived to hand out",
			"open it with project-browser in a Fleet run, or call its operations with site_call")
	}
	grant := siteAccessGrantOf(q, projectID, *target, p.Roles, nowMs())
	if grant.reason != "" {
		return none, refuse(409, siteGrantCause(grant.reason), "the owner repairs the grant; run project_readiness for the project, its Problem names the file")
	}
	return grant, nil
}

func siteGrantCause(reason string) string {
	switch reason {
	case "grant_missing":
		return "the owner has not installed a grant for this site"
	case "grant_does_not_match":
		return "the installed grant is for other settings of this site or its roles"
	case "credential_expired":
		return "the site's credential has expired"
	case "credential_unavailable":
		return "the site's credential file is missing on the coordinator"
	}
	return "the installed grant is damaged"
}

// sitePassFailure explains a sign-in without a pass. passing: the site itself did not answer as it should, which may
// end without anyone's help.
func sitePassFailure(reason, origin string) (cause, next string, passing bool) {
	switch reason {
	case "auth_rejected":
		return origin + " refused the credential", "the owner checks the site's Cloudflare Access policy and service token", false
	case "identity_mismatch":
		return origin + " answered with another identity than the project declares", "correct the target's expectedIdentity or probe in the project settings", false
	case "no_session":
		return origin + " accepted the credential and set no usable session cookie", "the owner checks that Cloudflare Access protects this host", false
	case "unexpected_status":
		return origin + " did not answer its check as declared", "check that the site is up, then ask again", true
	}
	return origin + " did not answer", "check that the site is up, then ask again", true
}

// fleetSiteGrant: Fleet's own site while project fleet declares no agentSiteAccess.
func fleetSiteGrant() siteGrantStatus {
	access, err := readProductionBrowserAccess(secretDir())
	if err != nil {
		return siteGrantStatus{reason: "credential_unavailable"}
	}
	return siteGrantStatus{generation: sha256Text(access.ClientId + "\x00" + access.ClientSecret),
		production: &contract.BrowserProductionAccess{Origin: contract.ProductionBrowserOrigin,
			Headers:        []contract.BrowserSecretHeader{{Name: "CF-Access-Client-Id", Value: access.ClientId}, {Name: "CF-Access-Client-Secret", Value: access.ClientSecret}},
			ReadinessProbe: fleetSiteProbe()}}
}

func fleetSiteProbe() contract.BrowserProductionProbe {
	return contract.BrowserProductionProbe{Path: "/api/ops/me", Method: http.MethodPost, Status: ptr(int64(http.StatusOK)),
		IdentityField: ptr("email"), ExpectedIdentity: ptr(contract.ProductionBrowserIdentity)}
}
