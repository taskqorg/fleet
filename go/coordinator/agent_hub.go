// Agent access hub (slice 1): OAuth 2.1 authorization server (MCP authorization spec: RFC 9728 protected-resource
// metadata, RFC 8414 authorization-server metadata, RFC 7591 dynamic client registration, PKCE S256, opaque tokens
// with refresh rotation and reuse detection). Behind FLEET_AGENT_HUB_ORIGIN (off by default).
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/idna"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	agentHubTokenPrefix        = "agent-conn:"
	agentHubServerInstruction  = "In the main session, call my_access first with a short sessionTitle and, as machine, the id of your Fleet host; Fleet names you by them. Quote only what the task needs; never move data between projects. To add a project, call project_list and follow its guide. Before you create, hold, merge or drop a task, call project_list and follow its taskValueGuide. Use a local connector only where my_access routes says local, and none for a project it does not list"
	agentHubScope              = "fleet:read"
	agentHubAuthCodeTTL        = 5 * time.Minute
	agentHubAccessTokenTTL     = time.Hour
	agentHubRefreshTokenTTL    = 30 * 24 * time.Hour
	agentHubRefreshOverlap     = 2 * time.Minute // a client that lost the answer of a renewal may ask again
	agentHubRatePerMin         = 60
	agentHubRateBurst          = 20
	agentHubRegRatePerMin      = 20
	agentHubMaxDBConcurrent    = 2
	agentHubMaxReplyBytes      = 64 * 1024 // budget used by individual tools and provider reply policies
	agentHubMaxArtifactBytes   = 1 << 20
	agentHubMaxRequestBodySize = 256 * 1024
)

func init() {
	rawRoute("GET /.well-known/oauth-protected-resource", (*App).agentHubProtectedResource)
	rawRoute("GET /.well-known/oauth-protected-resource/mcp", (*App).agentHubProtectedResource)
	rawRoute("GET /.well-known/oauth-authorization-server", (*App).agentHubAuthServerMeta)
	rawRoute("POST /oauth/register", (*App).agentHubRegister)
	rawRoute("GET /oauth/authorize", (*App).agentHubAuthorizeGet)
	rawRoute("POST /oauth/authorize", (*App).agentHubAuthorizePost)
	rawRoute("POST /oauth/token", (*App).agentHubToken)
}

// agentHubState holds in-memory rate limits, DB concurrency counters, MCP sessions the client ended and cached plaintext run tokens.
type agentHubState struct {
	mu         sync.Mutex
	buckets    map[string]*hubRateBucket
	regBucket  *hubRateBucket
	dbInFlight map[string]int
	runTokens  map[string]string
	signatures map[string]signedSession   // live outside sessions by hubFleetCall.session (signature.go)
	ended      map[string]bool            // MCP sessions the client deleted, until the next restart
	listed     map[string]bool            // MCP sessions this process served a tool list, or told that it changed
	files      map[string]hubFile         // download links by the hash of their token (agent_hub_connections.go)
	running    map[string]*hubRunningCall // connection calls in flight (agent_hub_connections.go)
}

type hubRateBucket struct {
	tokens float64
	last   time.Time
}

func newAgentHubState() *agentHubState {
	return &agentHubState{
		buckets:    map[string]*hubRateBucket{},
		dbInFlight: map[string]int{},
		runTokens:  map[string]string{},
		ended:      map[string]bool{},
		files:      map[string]hubFile{},
		running:    map[string]*hubRunningCall{},
	}
}

func (a *App) hub() *agentHubState {
	if a.agentHub == nil {
		a.agentHub = newAgentHubState()
	}
	return a.agentHub
}

func (a *App) hubOrigin() string {
	return strings.TrimRight(a.agentHubOrigin, "/")
}

func (a *App) hubEnabled() bool {
	return a.hubOrigin() != ""
}

func (h *agentHubState) allowRate(key string, ratePerMin, burst int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	var b *hubRateBucket
	if key == "" {
		if h.regBucket == nil {
			h.regBucket = &hubRateBucket{tokens: float64(burst), last: now}
		}
		b = h.regBucket
	} else {
		b = h.buckets[key]
		if b == nil {
			if len(h.buckets) >= 4096 {
				h.buckets = map[string]*hubRateBucket{}
			}
			b = &hubRateBucket{tokens: float64(burst), last: now}
			h.buckets[key] = b
		}
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = min(float64(burst), b.tokens+elapsed*(float64(ratePerMin)/60.0))
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}

func (h *agentHubState) acquireDB(connID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dbInFlight[connID] >= agentHubMaxDBConcurrent {
		return false
	}
	h.dbInFlight[connID]++
	return true
}

func (h *agentHubState) releaseDB(connID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.dbInFlight[connID]; n <= 1 {
		delete(h.dbInFlight, connID)
	} else {
		h.dbInFlight[connID] = n - 1
	}
}

func agentHubSecretPath(connID string) string {
	if secretDir() == "" {
		return ""
	}
	return filepath.Join(secretDir(), "agent-hub", connID)
}

func (h *agentHubState) saveRunToken(connID, token string) error {
	h.mu.Lock()
	h.runTokens[connID] = token
	h.mu.Unlock()
	p := agentHubSecretPath(connID)
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(token), 0o600)
}

func (h *agentHubState) loadRunToken(connID string) (string, error) {
	h.mu.Lock()
	tok := h.runTokens[connID]
	h.mu.Unlock()
	if tok != "" {
		return tok, nil
	}
	p := agentHubSecretPath(connID)
	if p == "" {
		return "", errors.New("agent connection gateway token unavailable")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	tok = strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("agent connection gateway token empty")
	}
	h.mu.Lock()
	h.runTokens[connID] = tok
	h.mu.Unlock()
	return tok, nil
}

func (h *agentHubState) deleteRunToken(connID string) {
	h.mu.Lock()
	delete(h.runTokens, connID)
	delete(h.buckets, connID)
	h.mu.Unlock()
	if p := agentHubSecretPath(connID); p != "" {
		_ = os.Remove(p)
	}
}

// An MCP session id carries its own proof: a nonce and its HMAC with the agent connection, keyed by the coordinator's
// browser secret. A restart, a rollback or another connection's traffic therefore ends no open session. The id grants
// nothing: every call authenticates its bearer token and computes access anew.
func (a *App) signSession(nonce, connID string) string {
	mac := hmac.New(sha256.New, []byte(a.browserSecret))
	mac.Write([]byte("mcp-session\x00" + connID + "\x00" + nonce))
	return nonce + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) createSession(connID string) string {
	return a.signSession("ms_"+randomToken()[:20], connID)
}

func (a *App) validSession(sid, connID string) bool {
	nonce, _, ok := strings.Cut(sid, ".")
	if !ok || !hmac.Equal([]byte(sid), []byte(a.signSession(nonce, connID))) {
		return false
	}
	h := a.hub()
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.ended[sid]
}

// hubListed marks a session's catalog as current.
func (a *App) hubListed(sid string) {
	h := a.hub()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listed == nil {
		h.listed = map[string]bool{}
	}
	// ponytail: capped like ended; a forgotten session gets one extra list_changed.
	if len(h.listed) >= 8192 {
		for old := range h.listed {
			delete(h.listed, old)
			break
		}
	}
	h.listed[sid] = true
}

func (a *App) hubForgetListed(sid string) {
	h := a.hub()
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.listed, sid)
}

// writeHubCallReply: a tools/call reply. The Hub has no server stream, so a session whose catalog this process has not
// served (every open chat after a release, and hub_repair) gets notifications/tools/list_changed on the reply itself,
// as an event stream, when the client accepts one.
func (a *App) writeHubCallReply(w http.ResponseWriter, r *http.Request, sid string, reply hubRPCReply) {
	h := a.hub()
	h.mu.Lock()
	current := h.listed[sid]
	h.mu.Unlock()
	if current || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		writeHubJSON(w, http.StatusOK, reply)
		return
	}
	body, err := json.Marshal(reply)
	if err != nil {
		writeHubJSON(w, http.StatusOK, reply)
		return
	}
	a.hubListed(sid) // once: a client that ignores it is told by hub_doctor
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\nevent: message\ndata: %s\n\n", body)
}

func (a *App) deleteSession(sid, connID string) bool {
	if !a.validSession(sid, connID) {
		return false
	}
	h := a.hub()
	h.mu.Lock()
	defer h.mu.Unlock()
	// ponytail: a deleted id answers again after a restart or past 8192 deletions; it grants nothing without the bearer.
	// Store ended ids in PostgreSQL if a client is seen reusing one.
	if len(h.ended) >= 8192 {
		for old := range h.ended {
			delete(h.ended, old)
			break
		}
	}
	h.ended[sid] = true
	return true
}

// outsideAgentsAllowed implements H1: explicit project setting outsideAgents (boolean), default off for projects
// marked data == "personal", allowed otherwise.
func outsideAgentsAllowed(set rawObject) bool {
	if len(set) == 0 {
		return false
	}
	if v, ok := set["outsideAgents"]; ok && !isNull(v) {
		var allow bool
		if json.Unmarshal(v, &allow) == nil {
			return allow
		}
		return false
	}
	return set.text("data") != "personal"
}

type agentHubProject struct {
	ID              string             `json:"id"`
	Name            string             `json:"name"`
	Databases       []string           `json:"databases"`
	WriteDatabases  []string           `json:"writeDatabases"`
	BugsinkProjects []string           `json:"bugsinkProjects"`
	Youtrack        []hubYoutrackGrant `json:"youtrack,omitempty"`
	Sites           []hubSiteGrant     `json:"sites,omitempty"`
	Connections     []hubConnection    `json:"connections,omitempty"`
	databaseUntil   map[string]*int64  // each database connection's expiry (nil: none)
	Servers         []hubServerGrant   `json:"servers,omitempty"`
}

// readable: every database connection the person may read (read grants and their own write grants).
func (p agentHubProject) readable() []string {
	out := append(append([]string{}, p.Databases...), p.WriteDatabases...)
	sort.Strings(out)
	return out
}

// agentHubAllowedProjects computes the person's currently accessible projects for outside agents at call time
// using the one canonical project access rule (mayAccessProjectID) plus the H1 outsideAgents setting. A database
// grant is offered when it is ready, not past expires_at and names the person (grantAudienceAllows): read grants that
// name nobody keep serving the whole roster; PostgreSQL write grants serve only the people they name.
func agentHubAllowedProjects(q *Request, p *Person) ([]agentHubProject, error) {
	if p == nil {
		return nil, nil
	}
	heads, err := headTexts(q, "project")
	if err != nil {
		return nil, err
	}
	conns, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	dbByProject, writeByProject := map[string][]string{}, map[string][]string{}
	until := map[string]*int64{}
	serverByProject := map[string][]hubServerGrant{}
	for _, c := range conns {
		if c.Intake != "all" || (c.Provider != "project-mysql" && c.Provider != "project-postgres" && c.Provider != serverCommandsProvider) {
			continue
		}
		g, err := accessGrantServing(q, c.Name)
		if err != nil || g == nil || !slices.Contains(c.Access.Projects, g.ProjectID) ||
			!mayAccessProjectID(p, g.ProjectID) || !grantAudienceAllows(*g, p) {
			continue
		}
		if c.Provider == serverCommandsProvider {
			serverByProject[g.ProjectID] = append(serverByProject[g.ProjectID], hubServerGrant{ID: g.ID, Server: g.ServerID, Connection: c.Name, Services: g.Scope.Services, Write: g.Level == "write"})
			continue
		}
		into := dbByProject
		if g.Level == "write" {
			if c.Provider != "project-postgres" {
				continue // sql_execute is PostgreSQL only
			}
			into = writeByProject
		}
		into[g.ProjectID] = append(into[g.ProjectID], c.Name)
		if g.ExpiresAt != nil {
			until[c.Name] = new(g.ExpiresAt.UnixMilli())
		}
	}
	rows, err := q.db().AccessGrantList(q.ctx(), "")
	if err != nil {
		return nil, err
	}
	youtrackByProject, siteByProject := map[string][]accessGrant{}, map[string][]accessGrant{}
	for _, row := range rows {
		if row.Kind != "youtrack" && row.Kind != "site" || row.State != "ready" || row.ExpiresAt != nil && row.ExpiresAt.UnixMilli() <= nowMs() {
			continue
		}
		if !mayAccessProjectID(p, row.ProjectID) {
			continue
		}
		if row.Kind == "site" {
			siteByProject[row.ProjectID] = append(siteByProject[row.ProjectID], accessGrantOf(db.AccessGrantGetRow(row)))
		} else {
			youtrackByProject[row.ProjectID] = append(youtrackByProject[row.ProjectID], accessGrantOf(db.AccessGrantGetRow(row)))
		}
	}
	connByName := map[string]apiConnection{}
	if len(siteByProject) > 0 {
		if connByName, err = siteTargetConns(q); err != nil {
			return nil, err
		}
	}
	out := []agentHubProject{}
	for _, h := range heads {
		if !mayAccessProjectID(p, h.id) {
			continue
		}
		set := rawObject(recOf(recOf(json.RawMessage(h.text))["settings"]))
		if !outsideAgentsAllowed(set) {
			continue
		}
		name := firstString(set.text("name"), h.id)
		dbs := append([]string{}, dbByProject[h.id]...)
		sort.Strings(dbs)
		writes := append([]string{}, writeByProject[h.id]...)
		sort.Strings(writes)
		bugsink := projectBugsinkNames(set)
		youtrack, err := hubYoutrackGrants(q, p, h.id, youtrackByProject[h.id])
		if err != nil {
			return nil, err
		}
		offered, err := hubConnections(q, p, h.id, set, conns)
		if err != nil {
			return nil, err
		}
		out = append(out, agentHubProject{ID: h.id, Name: name, Databases: dbs, WriteDatabases: writes, BugsinkProjects: bugsink, Youtrack: youtrack,
			Sites: hubSiteGrants(p, siteByProject[h.id], connByName), Servers: serverByProject[h.id], Connections: offered, databaseUntil: until})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func projectBugsinkNames(set rawObject) []string {
	raw, ok := set["errors"]
	if !ok || isNull(raw) {
		return []string{}
	}
	var e struct {
		Bugsink []string `json:"bugsink"`
	}
	if json.Unmarshal(raw, &e) != nil || len(e.Bugsink) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(e.Bugsink))
	for _, s := range e.Bugsink {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// agentHubGatewayConnections computes the live gateway connections allowed for an agent_connection's run_token
// inside connSnapshot (same read transaction, no nested pool checkout).
func agentHubGatewayConnections(q *Request, email string, connections []apiConnection) []string {
	if email == "" || q.tx == nil {
		return []string{}
	}
	p, err := resolveAccessTx(q.ctx(), q.tx, email)
	if err != nil || p == nil {
		return []string{}
	}
	projects, err := agentHubAllowedProjects(q, p)
	if err != nil || len(projects) == 0 {
		return []string{}
	}
	allowed := map[string]bool{}
	wantBugsink := false
	for _, proj := range projects {
		for _, dbName := range proj.readable() {
			allowed[dbName] = true
		}
		for _, c := range proj.Connections {
			allowed[c.Name] = true
		}
		for _, g := range proj.Servers {
			allowed[g.Connection] = true
		}
		if len(proj.BugsinkProjects) > 0 {
			wantBugsink = true
		}
	}
	out := []string{}
	for _, c := range connections {
		if c.Intake != "all" {
			continue
		}
		if allowed[c.Name] || (wantBugsink && c.Name == bugsinkConn && c.Provider == bugsinkConn) {
			out = append(out, c.Name)
		}
	}
	sort.Strings(out)
	return out
}

// --- OAuth 2.1 Discovery Metadata ---

type oauthProtectedResourceMeta struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ScopesSupported        []string `json:"scopes_supported"`
}

type oauthAuthServerMeta struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported                   []string `json:"scopes_supported"`
}

func writeHubJSON(w http.ResponseWriter, status int, v any) {
	if reply, ok := v.(hubRPCReply); ok && status == http.StatusOK {
		switch {
		case reply.Error != nil && reply.Error.Code == -32601:
			obs.MarkDecision(w, obs.NewDecision(obs.DecisionRefused, obs.ReasonParameters))
		case reply.Error != nil:
			obs.MarkDecision(w, obs.NewDecision(obs.DecisionError, obs.ReasonUnknown))
		default:
			if result, ok := reply.Result.(hubCallResult); ok && result.decision.Version != 0 {
				obs.MarkDecision(w, result.decision)
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type oauthErrorBody struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeHubJSON(w, status, oauthErrorBody{Error: code, ErrorDescription: desc})
}

func (a *App) agentHubProtectedResource(w http.ResponseWriter, _ *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, nil)
		return
	}
	origin := a.hubOrigin()
	writeHubJSON(w, http.StatusOK, oauthProtectedResourceMeta{
		Resource:               origin + "/mcp",
		AuthorizationServers:   []string{origin},
		BearerMethodsSupported: []string{"header"},
		ScopesSupported:        []string{agentHubScope},
	})
}

func (a *App) agentHubAuthServerMeta(w http.ResponseWriter, _ *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, nil)
		return
	}
	origin := a.hubOrigin()
	writeHubJSON(w, http.StatusOK, oauthAuthServerMeta{
		Issuer:                            origin,
		AuthorizationEndpoint:             origin + "/oauth/authorize",
		TokenEndpoint:                     origin + "/oauth/token",
		RegistrationEndpoint:              origin + "/oauth/register",
		ResponseTypesSupported:            []string{"code"},
		GrantTypesSupported:               []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:     []string{"S256"},
		TokenEndpointAuthMethodsSupported: []string{"none"},
		ScopesSupported:                   []string{agentHubScope},
	})
}

// --- OAuth 2.1 Dynamic Client Registration (RFC 7591) ---

type oauthRegisterRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type oauthRegisterReply struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
}

func validOAuthRedirectURI(raw string) bool {
	if raw == "" || len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" || u.User != nil {
		return false
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, "* \t\r\n;,") {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		if host == "localhost" {
			return true
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return false
}

func (a *App) agentHubRegister(w http.ResponseWriter, r *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, r)
		return
	}
	if !a.hub().allowRate("", agentHubRegRatePerMin, agentHubRegRatePerMin) {
		w.Header().Set("Retry-After", "10")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many registration requests")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, agentHubMaxRequestBodySize))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Could not read body")
		return
	}
	var req oauthRegisterRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Invalid JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 16 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "At least one redirect_uri is required")
		return
	}
	for _, uri := range req.RedirectURIs {
		if !validOAuthRedirectURI(uri) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "Redirect URI must be https or loopback http")
			return
		}
	}
	if req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Only public PKCE clients (token_endpoint_auth_method=none) are supported")
		return
	}
	clientName := strings.TrimSpace(req.ClientName)
	if clientName == "" {
		clientName = "MCP Client"
	}
	if len(clientName) > 120 {
		clientName = clientName[:120]
	}
	clientID := "fc_" + randomToken()[:24]
	if err := a.store.Write(r.Context(), nil, nil, func(q *Request) error {
		return q.db().OAuthClientInsert(q.ctx(), db.OAuthClientInsertParams{
			ClientID:     clientID,
			ClientName:   clientName,
			RedirectUris: req.RedirectURIs,
		})
	}); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not register client")
		return
	}
	writeHubJSON(w, http.StatusCreated, oauthRegisterReply{
		ClientID:                clientID,
		ClientName:              clientName,
		RedirectURIs:            req.RedirectURIs,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none",
		ClientIDIssuedAt:        time.Now().Unix(),
	})
}

// --- OAuth 2.1 Authorization Endpoint (/oauth/authorize, behind Cloudflare Access fleet-people policy) ---

func (a *App) authorizeHubPerson(r *http.Request) (*Person, int, string) {
	supplied := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if a.browserSecret == "" || subtle.ConstantTimeCompare([]byte(supplied), []byte(a.browserSecret)) != 1 {
		return nil, http.StatusUnauthorized, "Unauthorized"
	}
	if err := a.refreshPeople(r.Context()); err != nil {
		return nil, http.StatusInternalServerError, "Could not load people roster"
	}
	email := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Fleet-Person")))
	if email == "" || !strings.Contains(email, "@") {
		return nil, http.StatusUnauthorized, "Sign in with Google through Cloudflare Access"
	}
	p := a.peopleSnapshot().person(email)
	if p == nil {
		return nil, http.StatusForbidden, "Your email is not on the Fleet roster"
	}
	resolved, err := a.resolveAccess(r.Context(), p.Email)
	if err != nil {
		return nil, http.StatusForbidden, "Could not resolve Fleet access"
	}
	return resolved, http.StatusOK, ""
}

type oauthAuthorizeParams struct {
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	State               string
	Resource            string
	Scope               string
}

func (a *App) validateAuthorizeParams(r *http.Request, params oauthAuthorizeParams) (db.OauthClient, string) {
	var empty db.OauthClient
	if params.ClientID == "" || params.RedirectURI == "" {
		return empty, "client_id and redirect_uri are required"
	}
	if params.CodeChallenge == "" || params.CodeChallengeMethod != "S256" {
		return empty, "PKCE S256 code_challenge is required"
	}
	if params.Resource != "" && params.Resource != a.hubOrigin() && params.Resource != a.hubOrigin()+"/mcp" {
		return empty, "Unsupported resource parameter"
	}
	var client db.OauthClient
	err := a.store.Read(r.Context(), nil, func(q *Request) error {
		var err error
		client, err = q.db().OAuthClientGet(q.ctx(), params.ClientID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, "Unknown client_id"
	}
	if err != nil {
		return empty, "Could not look up client"
	}
	if !slices.Contains(client.RedirectUris, params.RedirectURI) {
		return empty, "redirect_uri does not match registered client"
	}
	return client, ""
}

func (a *App) signAuthorizeCSRF(email string, p oauthAuthorizeParams, exp int64) string {
	mac := hmac.New(sha256.New, []byte(a.browserSecret))
	mac.Write([]byte(strings.Join([]string{email, p.ClientID, p.RedirectURI, p.CodeChallenge, p.State, p.Resource, strconv.FormatInt(exp, 10)}, "\x00")))
	return strconv.FormatInt(exp, 10) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) verifyAuthorizeCSRF(token, email string, p oauthAuthorizeParams) bool {
	expStr, sig, ok := strings.Cut(token, ".")
	if !ok || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	want := a.signAuthorizeCSRF(email, p, exp)
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

func (a *App) agentHubAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, r)
		return
	}
	person, status, msg := a.authorizeHubPerson(r)
	if person == nil {
		http.Error(w, msg, status)
		return
	}
	qv := r.URL.Query()
	if qv.Get("response_type") != "code" {
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	}
	params := oauthAuthorizeParams{
		ClientID:            qv.Get("client_id"),
		RedirectURI:         qv.Get("redirect_uri"),
		CodeChallenge:       qv.Get("code_challenge"),
		CodeChallengeMethod: qv.Get("code_challenge_method"),
		State:               qv.Get("state"),
		Resource:            qv.Get("resource"),
		Scope:               qv.Get("scope"),
	}
	client, errMsg := a.validateAuthorizeParams(r, params)
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}
	var projects []agentHubProject
	_ = a.store.Read(r.Context(), nil, func(q *Request) error {
		var err error
		projects, err = agentHubAllowedProjects(q, person)
		return err
	})
	projNames := make([]string, 0, len(projects))
	for _, p := range projects {
		projNames = append(projNames, p.ID)
	}
	externalAgent := contract.Vocabulary.Glossary["externalAgent"]
	connectTitle := "Connect an " + strings.ToLower(externalAgent.Label) + " to Fleet"
	projSummary := "none currently enabled for " + strings.ToLower(externalAgent.Plural)
	if len(projNames) > 0 {
		projSummary = strings.Join(projNames, ", ")
	}
	csrf := a.signAuthorizeCSRF(person.Email, params, time.Now().Add(10*time.Minute).Unix())
	cancelURL := redirectWithQuery(params.RedirectURI, url.Values{"error": {"access_denied"}, "state": {params.State}})
	formAction := "'self'"
	if origin := redirectURIOrigin(params.RedirectURI); origin != "" {
		formAction += " " + origin
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action "+formAction)
	fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s</title>
<style>body{font-family:system-ui,sans-serif;max-width:460px;margin:48px auto;padding:0 16px;color:#111;background:#fafafa}
.card{background:#fff;border:1px solid #ddd;border-radius:10px;padding:24px}h1{font-size:18px;margin:0 0 12px}
p{margin:8px 0;font-size:14px;line-height:1.45;color:#333}label{display:block;margin:16px 0 6px;font-size:13px;font-weight:600}
input[type=text]{width:100%%;box-sizing:border-box;padding:8px 10px;border:1px solid #ccc;border-radius:6px;font-size:14px}
.actions{display:flex;gap:10px;margin-top:20px}button{padding:9px 16px;border-radius:6px;border:0;background:#111;color:#fff;font-size:14px;cursor:pointer}
a.cancel{padding:9px 14px;border-radius:6px;border:1px solid #ccc;color:#333;text-decoration:none;font-size:14px}</style>
</head>
<body><div class="card">
<h1>%s</h1>
<p><strong>Signed in as:</strong> %s (%s)</p>
<p><strong>Client (self-reported):</strong> %s</p>
<p><strong>Access:</strong> Read-only access to your currently granted Fleet projects (%s). Changes to your project grants take effect immediately. No writes.</p>
<form method="POST" action="/oauth/authorize">
<input type="hidden" name="csrf" value="%s">
<input type="hidden" name="response_type" value="code">
<input type="hidden" name="client_id" value="%s">
<input type="hidden" name="redirect_uri" value="%s">
<input type="hidden" name="code_challenge" value="%s">
<input type="hidden" name="code_challenge_method" value="%s">
<input type="hidden" name="state" value="%s">
<input type="hidden" name="resource" value="%s">
<label for="label">%s label</label>
<input id="label" name="label" type="text" maxlength="100" value="%s" required>
<div class="actions">
<button type="submit">Connect</button>
<a class="cancel" href="%s">Cancel</a>
</div>
</form></div></body></html>`,
		html.EscapeString(connectTitle), html.EscapeString(connectTitle),
		html.EscapeString(person.Name), html.EscapeString(person.Email),
		html.EscapeString(client.ClientName), html.EscapeString(projSummary),
		html.EscapeString(csrf), html.EscapeString(params.ClientID), html.EscapeString(params.RedirectURI),
		html.EscapeString(params.CodeChallenge), html.EscapeString(params.CodeChallengeMethod),
		html.EscapeString(params.State), html.EscapeString(params.Resource),
		html.EscapeString(contract.Vocabulary.Glossary["connection"].Label),
		html.EscapeString(client.ClientName), html.EscapeString(cancelURL))
}

func (a *App) agentHubAuthorizePost(w http.ResponseWriter, r *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, r)
		return
	}
	if browserProxyAuth {
		origin := r.Header.Get("Origin")
		if origin != a.hubOrigin() && origin != browserOrigin {
			http.Error(w, "Origin required", http.StatusForbidden)
			return
		}
	}
	person, status, msg := a.authorizeHubPerson(r)
	if person == nil {
		http.Error(w, msg, status)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, agentHubMaxRequestBodySize)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form body", http.StatusBadRequest)
		return
	}
	if r.FormValue("response_type") != "code" {
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	}
	params := oauthAuthorizeParams{
		ClientID:            r.FormValue("client_id"),
		RedirectURI:         r.FormValue("redirect_uri"),
		CodeChallenge:       r.FormValue("code_challenge"),
		CodeChallengeMethod: r.FormValue("code_challenge_method"),
		State:               r.FormValue("state"),
		Resource:            r.FormValue("resource"),
		Scope:               r.FormValue("scope"),
	}
	client, errMsg := a.validateAuthorizeParams(r, params)
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}
	if !a.verifyAuthorizeCSRF(r.FormValue("csrf"), person.Email, params) {
		http.Error(w, "Invalid or expired authorization form; reload and try again", http.StatusForbidden)
		return
	}
	label := strings.TrimSpace(r.FormValue("label"))
	if label == "" {
		label = client.ClientName
	}
	if len(label) > 100 {
		label = label[:100]
	}
	code := "fac_" + randomToken()
	codeHash := sha256hex([]byte(code))
	expiresAt := time.Now().Add(agentHubAuthCodeTTL)
	if err := a.store.Write(r.Context(), nil, nil, func(q *Request) error {
		return q.db().OAuthAuthCodeInsert(q.ctx(), db.OAuthAuthCodeInsertParams{
			CodeSha256:    codeHash,
			ClientID:      client.ClientID,
			PersonEmail:   person.Email,
			RedirectUri:   params.RedirectURI,
			CodeChallenge: params.CodeChallenge,
			Label:         label,
			Resource:      params.Resource,
			ExpiresAt:     expiresAt,
		})
	}); err != nil {
		http.Error(w, "Could not issue authorization code", http.StatusInternalServerError)
		return
	}
	vals := url.Values{"code": {code}}
	if params.State != "" {
		vals.Set("state", params.State)
	}
	target := redirectWithQuery(params.RedirectURI, vals)
	if redirectURIOrigin(params.RedirectURI) == "" {
		// CSP3 form-action cannot express IPv6 literals (e.g. http://[::1]:port); finish the
		// form POST on 'self' and navigate via meta refresh to the exact validated redirect_uri.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
		escaped := html.EscapeString(target)
		fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>Redirecting</title></head><body><p>Redirecting to client… <a href="%s">Continue</a></p></body></html>`, escaped, escaped)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func isNumericHostLabel(label string) bool {
	if label == "" {
		return false
	}
	if strings.HasPrefix(label, "0x") {
		for i := 2; i < len(label); i++ {
			c := label[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

func isLiteralCSPHost(host string) bool {
	if host == "" {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	// WHATWG URL treats a host ending in a numeric label (e.g. 127.1, 0x7f000001) as a
	// shortened IPv4 address whose canonical form differs from the raw CSP host spelling.
	return !isNumericHostLabel(labels[len(labels)-1])
}

func redirectURIOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, "*:") {
		return ""
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return ""
		}
		port = strconv.Itoa(p)
	}
	var cspHost string
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Is4() {
			return ""
		}
		cspHost = addr.String()
	} else {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return ""
		}
		ascii = strings.ToLower(ascii)
		if !isLiteralCSPHost(ascii) {
			return ""
		}
		cspHost = ascii
	}
	if port != "" {
		return scheme + "://" + cspHost + ":" + port
	}
	return scheme + "://" + cspHost
}

func redirectWithQuery(base string, extra url.Values) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for k, vs := range extra {
		for _, v := range vs {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// --- OAuth 2.1 Token Endpoint (/oauth/token) ---

type oauthTokenReply struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func (a *App) agentHubToken(w http.ResponseWriter, r *http.Request) {
	if !a.hubEnabled() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, agentHubMaxRequestBodySize)
	var grantType, code, redirectURI, clientID, codeVerifier, refreshToken string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body struct {
			GrantType    string `json:"grant_type"`
			Code         string `json:"code"`
			RedirectURI  string `json:"redirect_uri"`
			ClientID     string `json:"client_id"`
			CodeVerifier string `json:"code_verifier"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
			return
		}
		grantType, code, redirectURI, clientID, codeVerifier, refreshToken = body.GrantType, body.Code, body.RedirectURI, body.ClientID, body.CodeVerifier, body.RefreshToken
	} else {
		if err := r.ParseForm(); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Invalid form body")
			return
		}
		grantType = r.FormValue("grant_type")
		code = r.FormValue("code")
		redirectURI = r.FormValue("redirect_uri")
		clientID = r.FormValue("client_id")
		codeVerifier = r.FormValue("code_verifier")
		refreshToken = r.FormValue("refresh_token")
	}
	switch grantType {
	case "authorization_code":
		a.agentHubTokenExchange(w, r, code, redirectURI, clientID, codeVerifier)
	case "refresh_token":
		a.agentHubTokenRefresh(w, r, refreshToken, clientID)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "Expected authorization_code or refresh_token")
	}
}

func (a *App) agentHubTokenExchange(w http.ResponseWriter, r *http.Request, code, redirectURI, clientID, codeVerifier string) {
	if code == "" || clientID == "" || redirectURI == "" || codeVerifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, client_id, redirect_uri and code_verifier are required")
		return
	}
	if err := a.refreshPeople(r.Context()); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not load people roster")
		return
	}
	codeHash := sha256hex([]byte(code))
	accessTok := "fat_" + randomToken()
	refreshTok := "frt_" + randomToken()
	runTokPlain := randomToken()
	runTokSha := sha256hex([]byte(runTokPlain))
	connID := "ac_" + randomToken()[:20]
	var oauthErrCode, oauthErrDesc string
	err := a.store.Write(r.Context(), nil, []string{GLOBAL}, func(q *Request) error {
		ac, err := q.db().OAuthAuthCodeConsume(q.ctx(), codeHash)
		if errors.Is(err, pgx.ErrNoRows) {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Authorization code is invalid, expired or already used"
			return nil
		}
		if err != nil {
			return err
		}
		if ac.ClientID != clientID || ac.RedirectUri != redirectURI || !verifyPKCES256(codeVerifier, ac.CodeChallenge) {
			oauthErrCode, oauthErrDesc = "invalid_grant", "PKCE or client verification failed"
			return nil
		}
		person := a.peopleSnapshot().person(ac.PersonEmail)
		if person == nil {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Person is no longer on the Fleet roster"
			return nil
		}
		client, err := q.db().OAuthClientGet(q.ctx(), ac.ClientID)
		if err != nil {
			return err
		}
		// Mint one personal run_token owned by this agent_connection (directed_by = person).
		personalName := agentHubTokenPrefix + connID
		execID := "token:" + personalName
		runTokID := "run-token:" + runTokSha
		rt := runToken{
			ID:          runTokID,
			Sha256:      runTokSha,
			ExecutionID: &execID,
			DirectedBy:  &person.Email,
			Connections: []string{},
			CreatedAt:   jsonBytes(nowMs()),
			Personal:    &personalName,
		}
		if err := runTokenPut(q, rt); err != nil {
			return err
		}
		if err := q.db().AgentConnectionInsert(q.ctx(), db.AgentConnectionInsertParams{
			ID:          connID,
			PersonEmail: person.Email,
			Label:       ac.Label,
			ClientID:    client.ClientID,
			ClientClaim: client.ClientName,
			RunTokenID:  runTokID,
		}); err != nil {
			return err
		}
		now := time.Now()
		accessExp := now.Add(agentHubAccessTokenTTL)
		refreshExp := now.Add(agentHubRefreshTokenTTL)
		if err := q.db().OAuthTokenInsert(q.ctx(), db.OAuthTokenInsertParams{
			ID:                "oat_" + randomToken()[:16],
			Sha256:            sha256hex([]byte(accessTok)),
			Kind:              "access",
			AgentConnectionID: connID,
			ClientID:          client.ClientID,
			PersonEmail:       person.Email,
			ExpiresAt:         accessExp,
		}); err != nil {
			return err
		}
		if err := q.db().OAuthTokenInsert(q.ctx(), db.OAuthTokenInsertParams{
			ID:                "ort_" + randomToken()[:16],
			Sha256:            sha256hex([]byte(refreshTok)),
			Kind:              "refresh",
			AgentConnectionID: connID,
			ClientID:          client.ClientID,
			PersonEmail:       person.Email,
			ExpiresAt:         refreshExp,
		}); err != nil {
			return err
		}
		if err := a.agentHubNotifyOwner(q, person, connID, ac.Label, client.ClientName); err != nil {
			return err
		}
		publish(q)
		return nil
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not complete token exchange")
		return
	}
	if oauthErrCode != "" {
		writeOAuthError(w, http.StatusBadRequest, oauthErrCode, oauthErrDesc)
		return
	}
	_ = a.hub().saveRunToken(connID, runTokPlain)
	writeHubJSON(w, http.StatusOK, oauthTokenReply{
		AccessToken:  accessTok,
		TokenType:    "Bearer",
		ExpiresIn:    int(agentHubAccessTokenTTL.Seconds()),
		RefreshToken: refreshTok,
		Scope:        agentHubScope,
	})
}

func (a *App) agentHubTokenRefresh(w http.ResponseWriter, r *http.Request, refreshTok, clientID string) {
	if refreshTok == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}
	if err := a.refreshPeople(r.Context()); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not load people roster")
		return
	}
	hash := sha256hex([]byte(refreshTok))
	newAccess := "fat_" + randomToken()
	newRefresh := "frt_" + randomToken()
	newRefreshID := "ort_" + randomToken()[:16]
	var oauthErrCode, oauthErrDesc string
	var revokedConnID string
	err := a.store.Write(r.Context(), nil, []string{GLOBAL}, func(q *Request) error {
		row, err := q.db().OAuthTokenByHash(q.ctx(), db.OAuthTokenByHashParams{Sha256: hash, Kind: "refresh"})
		if errors.Is(err, pgx.ErrNoRows) {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Unknown refresh token"
			return nil
		}
		if err != nil {
			return err
		}
		if row.ClientID != clientID {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Client mismatch"
			return nil
		}
		usable := row.ConnRevokedAt == nil && time.Now().Before(row.ExpiresAt) && a.peopleSnapshot().person(row.PersonEmail) != nil
		reissued := false
		if row.ReplacedBy != nil && usable {
			n, err := q.db().OAuthTokenReissue(q.ctx(), db.OAuthTokenReissueParams{ID: row.ID, OverlapSeconds: agentHubRefreshOverlap.Seconds(), ReplacedBy: newRefreshID})
			if err != nil {
				return err
			}
			reissued = n > 0
		}
		// Refresh token reuse detection: if already rotated, revoke the entire connection family.
		if row.ReplacedBy != nil && !reissued {
			if _, err := q.db().AgentConnectionRevoke(q.ctx(), row.AgentConnectionID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := q.db().OAuthTokensRevokeConnection(q.ctx(), row.AgentConnectionID); err != nil {
				return err
			}
			if err := revokeRunTokenByID(q, row.ConnRunTokenID); err != nil {
				return err
			}
			publish(q)
			revokedConnID = row.AgentConnectionID
			oauthErrCode, oauthErrDesc = "invalid_grant", "Refresh token reuse detected; connection revoked"
			return nil
		}
		if !reissued && (row.RevokedAt != nil || row.ConnRevokedAt != nil || time.Now().After(row.ExpiresAt)) {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Refresh token is expired or revoked"
			return nil
		}
		if a.peopleSnapshot().person(row.PersonEmail) == nil {
			oauthErrCode, oauthErrDesc = "invalid_grant", "Person is no longer on the Fleet roster"
			return nil
		}
		if !reissued {
			if err := q.db().OAuthTokenRotate(q.ctx(), db.OAuthTokenRotateParams{ID: row.ID, ReplacedBy: &newRefreshID}); err != nil {
				return err
			}
		} else {
			// Both refresh tokens are replaced already: what is still live are the access tokens issued with them.
			if err := q.db().OAuthTokensRevokeConnection(q.ctx(), row.AgentConnectionID); err != nil {
				return err
			}
			if err := agentHubAuditReissue(q, a.peopleSnapshot().person(row.PersonEmail), row.AgentConnectionID, row.ClientID); err != nil {
				return err
			}
		}
		now := time.Now()
		accessExp := now.Add(agentHubAccessTokenTTL)
		refreshExp := now.Add(agentHubRefreshTokenTTL)
		if err := q.db().OAuthTokenInsert(q.ctx(), db.OAuthTokenInsertParams{
			ID:                "oat_" + randomToken()[:16],
			Sha256:            sha256hex([]byte(newAccess)),
			Kind:              "access",
			AgentConnectionID: row.AgentConnectionID,
			ClientID:          row.ClientID,
			PersonEmail:       row.PersonEmail,
			ExpiresAt:         accessExp,
		}); err != nil {
			return err
		}
		if err := q.db().OAuthTokenInsert(q.ctx(), db.OAuthTokenInsertParams{
			ID:                newRefreshID,
			Sha256:            sha256hex([]byte(newRefresh)),
			Kind:              "refresh",
			AgentConnectionID: row.AgentConnectionID,
			ClientID:          row.ClientID,
			PersonEmail:       row.PersonEmail,
			ExpiresAt:         refreshExp,
		}); err != nil {
			return err
		}
		return nil
	})
	if revokedConnID != "" {
		a.hub().deleteRunToken(revokedConnID)
	}
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not refresh token")
		return
	}
	if oauthErrCode != "" {
		writeOAuthError(w, http.StatusBadRequest, oauthErrCode, oauthErrDesc)
		return
	}
	writeHubJSON(w, http.StatusOK, oauthTokenReply{
		AccessToken:  newAccess,
		TokenType:    "Bearer",
		ExpiresIn:    int(agentHubAccessTokenTTL.Seconds()),
		RefreshToken: newRefresh,
		Scope:        agentHubScope,
	})
}

// agentHubAuditReissue records one accepted repeat of a renewal: the connection, the client and, as the row's own time, when.
func agentHubAuditReissue(q *Request, person *Person, connID, clientID string) error {
	sub := *q
	sub.person = person
	return audit(&sub, "agent-connection:"+connID, "renewed-again", nil, struct {
		ClientID string `json:"clientId"`
	}{clientID}, auditExtra{})
}

func revokeRunTokenByID(q *Request, id string) error {
	t, err := runTokenMaybe(q, id)
	if err != nil || t == nil || t.revoked() {
		return err
	}
	t.RevokedAt = jsonBytes(nowMs())
	return runTokenPut(q, *t)
}

// agentHubNotifyOwner implements H4: new agent connection for a roster person is auto-approved and sends one owner notice.
func (a *App) agentHubNotifyOwner(q *Request, person *Person, connID, label, clientClaim string) error {
	sub := *q
	sub.person = person
	val := struct {
		PersonEmail string `json:"personEmail"`
		Label       string `json:"label"`
		ClientClaim string `json:"clientClaim"`
	}{person.Email, label, clientClaim}
	if err := audit(&sub, "agent-connection:"+connID, "connected", nil, val, auditExtra{}); err != nil {
		return err
	}
	owner := ownerEmail(q)
	if owner == "" {
		return nil
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), owner)
	if errors.Is(err, pgx.ErrNoRows) || err != nil {
		return nil
	}
	text := fmt.Sprintf("%s connected: %s (%s) connected %q (claimed client: %s).", contract.Vocabulary.Glossary["externalAgent"].Label, person.Name, person.Email, label, clientClaim)
	return telegramOutbox(q, db.TelegramOutboxAddParams{
		ID:      "notice:agent-conn:" + connID,
		ChatID:  tp.TelegramUserID,
		Kind:    "text",
		Text:    text,
		Payload: jsonBytes(struct{}{}),
	})
}
