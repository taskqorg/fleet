// Project access connections (docs/designs/fleet-project-access.md#how-agents-use-a-grant, option A): a ready grant
// is served by fleet-gateway through its own API connection, open to its project's runs. The gateway snapshot
// carries the route and credential file names. Profiles grant the run's project connections as project-access.
package main

import (
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// accessGrantAll: the profile connection name that stands for the run's project's access connections.
const accessGrantAll = "project-access"

func accessProvider(kind string) string { return "project-" + kind }

func isAccessProvider(p string) bool {
	return p == "project-mysql" || p == "project-postgres" || p == "project-files" || p == serverCommandsProvider
}

// The coordinator connection operations accept names up to 63 bytes. Preserve the kind and suffix when shortening
// a long server name.
const accessConnectionNameLimit = 63

func accessConnBase(project string) string {
	base := strings.TrimPrefix(accessOSUser(project), "fleet-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "p" + base
	}
	return base
}

// accessServerSegment: the server's part of a connection name.
func accessServerSegment(id string) string {
	return strings.Trim(accessNameStrip.ReplaceAllString(strings.ToLower(id), "-"), "-")
}

// accessConnName finds a name that is neither held by a live grant nor assigned to an existing connection.
func accessConnName(q *Request, g accessGrant) (string, error) {
	base := accessConnBase(g.ProjectID)
	server := accessServerSegment(g.ServerID)
	serverBase := base + "-" + server
	kind := "-" + g.Kind
	level := kind + "-" + g.Level
	for n := 0; ; n++ {
		prefix, suffix := serverBase, level
		switch n {
		case 0:
			prefix, suffix = base, kind
		case 1:
			suffix = kind
		case 2:
		default:
			suffix += "-" + strconv.Itoa(n-1)
		}
		prefix = prefix[:min(len(prefix), accessConnectionNameLimit-len(suffix))]
		name := strings.TrimRight(prefix, "-") + suffix
		holders, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
		if err != nil {
			return "", err
		}
		if len(holders) != 0 {
			continue
		}
		other, err := apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return "", err
		}
		if other == nil {
			return name, nil
		}
	}
}

// accessConnectionUp opens the grant's connection to its project's runs. During repair, an already open and
// unshared connection needs no write.
func accessConnectionUp(q *Request, g accessGrant, repair bool) error {
	name := deref(g.connection())
	if connName.MatchString(name) {
		holders, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
		if err != nil {
			return err
		}
		// Normal settlement can keep a stored name only when the grant holds it alone. Repair can keep a
		// shared name on its current route because it also separates the other holders in this transaction.
		if len(holders) != 0 && holders[0].ID == g.ID && (repair || len(holders) == 1) {
			old, err := apiConnectionMaybe(q, "connection:"+name)
			if err != nil {
				return err
			}
			switch {
			case old != nil && (old.Provider != accessProvider(g.Kind) || !slices.Equal(old.Access.Projects, []string{g.ProjectID})):
				// A different provider or project owns the stored name.
			case repair && len(holders) == 1 && old != nil && old.Intake == "all" &&
				slices.Equal(slices.Sorted(slices.Values(old.Tools)), accessConnectionTools(g)):
				return nil
			default:
				return accessConnectionPut(q, g, name, old)
			}
		}
	}

	name, err := accessConnName(q, g)
	if err != nil {
		return err
	}
	if err := accessConnectionNamePut(q, g.ID, name); err != nil {
		return err
	}
	return accessConnectionPut(q, g, name, nil)
}

func accessConnectionNamePut(q *Request, grant, name string) error {
	return q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: grant, Field: "connection", Value: jsonBytes(name)})
}

func accessConnectionTools(g accessGrant) []string {
	tools := toolNames(accessProvider(g.Kind))
	if g.Level != "write" { // sql_execute serves write grants only
		tools = slices.DeleteFunc(tools, func(t string) bool { return t == "sql_execute" })
	}
	if g.Kind == "server" {
		tools = slices.DeleteFunc(tools, func(t string) bool {
			return t == "server_host" && !serverWholeHost(g.Scope) || serverChange(t) && g.Level != "write"
		})
	}
	return tools
}

func accessConnectionPut(q *Request, g accessGrant, name string, old *apiConnection) error {
	c := apiConnection{ID: "connection:" + name, Name: name, Provider: accessProvider(g.Kind), Holder: ownerEmail(q),
		Access: connAccess{Projects: []string{g.ProjectID}}.stored(), Intake: "all", Tools: accessConnectionTools(g),
		Comment: "Project access grant " + g.ID + " on " + g.ServerID, billingMark: billingFrom(contract.BillingPerUse), CreatedAt: jsonBytes(nowMs())}
	if old != nil {
		c.CreatedAt, c.Limits, c.KeyPolicy, c.billingMark = old.CreatedAt, old.Limits, old.KeyPolicy, old.billingMark
	}
	if err := apiConnectionPut(q, c); err != nil {
		return err
	}
	publish(q)
	return nil
}

// accessConnectionDown pauses grant g's connection (revoked); the gateway refuses its calls at once. A connection
// another grant still holds stays open.
func accessConnectionDown(q *Request, g accessGrant) error {
	name := deref(g.connection())
	if name == "" {
		return nil
	}
	holders, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
	if err != nil {
		return err
	}
	for _, h := range holders {
		if h.ID != g.ID && h.State != "revoking" {
			publish(q) // The same name may now serve a different grant.
			return nil
		}
	}
	c, err := apiConnectionMaybe(q, "connection:"+name)
	if err != nil || c == nil || c.Provider != accessProvider(g.Kind) {
		return err
	}
	c.Intake = "paused"
	if err := apiConnectionPut(q, *c); err != nil {
		return err
	}
	publish(q)
	return nil
}

// accessConnectionsRepair opens ready grants' connections and clears duplicate reservations from other live grants.
// The grant selected by the existing serving lookup keeps its legacy name when possible. No server recipe runs.
func accessConnectionsRepair(q *Request) error {
	rows, err := q.db().AccessGrantsForConnectionRepair(q.ctx())
	if err != nil {
		return err
	}
	for _, r := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(r))
		if g.State == "ready" {
			if err := accessConnectionUp(q, g, true); err != nil {
				return err
			}
			continue
		}
		holders, err := q.db().AccessGrantsNamingConnection(q.ctx(), deref(g.connection()))
		if err != nil {
			return err
		}
		if len(holders) > 1 && holders[0].ID != g.ID {
			if err := accessConnectionNamePut(q, g.ID, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// connection: the connection a grant serves, once it was ready.
func (g accessGrant) connection() *string {
	var p struct {
		Connection string `json:"connection"`
	}
	lenientDecode(g.Payload, &p)
	if p.Connection == "" {
		return nil
	}
	return &p.Connection
}

// accessGatewayAccess returns the ready grant's route, credential file names and scope.
func accessGatewayAccess(q *Request, g *accessGrant) (*contract.GatewayAccess, error) {
	if g == nil {
		return nil, nil
	}
	hops, _, err := accessHops(q, g.ServerID)
	if err != nil {
		return nil, err
	}
	a := &contract.GatewayAccess{Grant: g.ID, Level: contract.GatewayAccessLevel(g.Level), User: accessOSUser(g.ProjectID),
		Key: accessKeyName(g.ProjectID, g.ServerID) + "/id_ed25519", Hops: []contract.GatewayHop{}, Paths: g.Scope.Paths, ExpiresAt: g.expiryMs()}
	for _, h := range hops {
		a.Hops = append(a.Hops, contract.GatewayHop{Address: h.hostPort(), HostKey: h.HostKey})
	}
	if g.Kind == "server" {
		a.User, a.Key = serverCommandsUser, serverCommandsKey(g.ServerID)+"/id_ed25519"
		a.Project, a.Server, a.Services = &g.ProjectID, &g.ServerID, g.Scope.Services
	}
	if g.Kind == "mysql" || g.Kind == "postgres" {
		a.DbUser, a.Password, a.Database, a.Tables = new(accessDBUser(g.ProjectID, g.ID)), new(accessPasswordName(*g)), g.Scope.Database, g.Scope.Tables
	}
	if g.Kind == "postgres" && g.Level == "write" {
		a.ActorSettings, a.DenyFunctions = g.Scope.ActorSettings, g.Scope.DenyFunctions
	}
	return a, nil
}

// accessGrantServing: the ready grant that serves connection name, or nil. A grant past its expires_at serves nothing
// (the hub stops offering it and the gateway refuses its calls).
func accessGrantServing(q *Request, name string) (*accessGrant, error) {
	r, err := q.db().AccessGrantByConnection(q.ctx(), name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g := accessGrantOf(db.AccessGrantGetRow(r))
	if g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
		return nil, nil
	}
	return &g, nil
}

// grantAudienceAllows assumes project access has already been checked.
func grantAudienceAllows(g accessGrant, p *Person) bool {
	if len(g.People)+len(g.Groups) == 0 {
		return grantUsesProjectAudience(g)
	}
	return hasNamedSource(audienceSource(p, g.People, g.Groups))
}

// grantRestricted: only the people and groups the grant names may use it. A write grant that names nobody (any more)
// is restricted too: it serves nobody.
func grantRestricted(g accessGrant) bool {
	return len(g.People)+len(g.Groups) != 0 || !grantUsesProjectAudience(g)
}

func grantUsesProjectAudience(g accessGrant) bool {
	return g.Kind != "youtrack" && g.Kind != "site" && (g.Level == "read" || g.Kind == "files")
}

// accessSQLWrite: c serves a database write grant. Those reach only the outside agent hub's tokens of the grant's
// people: accessExpand leaves them out of a Fleet run's connections, and the gateway snapshot (connSnapshot) drops
// them from every token that is not a hub token, a personal connection token included.
func accessSQLWrite(q *Request, c apiConnection) bool {
	if c.Provider != "project-mysql" && c.Provider != "project-postgres" {
		return false
	}
	g, err := accessGrantServing(q, c.Name)
	return err == nil && g != nil && g.Level == "write"
}

// runConnections: an agent run's requested connections: its profile's, plus project-access. Every agent run of a
// project gets its project's access connections whatever the session's profile snapshot lists, since a session keeps
// the profile it started with and an owner-approved grant must still reach it (DAM pilot, 2026-11-26).
func runConnections(profile []string) []string {
	if slices.Contains(profile, accessGrantAll) {
		return profile
	}
	return append(append([]string{}, profile...), accessGrantAll)
}

func bugsinkProjectSettings(q *Request, project string) (rawObject, error) {
	head, ok, err := headText(q, "project", project)
	if err != nil || !ok {
		return nil, err
	}
	return withResolvedRoles(q, projectHeadSettings(project, head)), nil
}

// Resolve an explicit profile against the project's worker role when no role was assigned.
func workerBugsinkScopes(q *Request, run mintRun) (bool, []string, error) {
	if deref(run.ProjectID) == "" || run.SessionRole != "worker" && (run.SessionRole != "" || run.SessionProfile == "") {
		return false, nil, nil
	}
	settings, err := bugsinkProjectSettings(q, *run.ProjectID)
	if err != nil {
		return false, nil, err
	}
	if workerStart(run.SessionRole, run.SessionProfile, settings) {
		return true, projectBugsinkNames(settings), nil
	}
	return false, nil, nil
}

// accessExpand replaces project-access with the run project's access connections, and expands the provider alias
// "gitlab" to every active GitLab connection allowed for the run when any match.
func accessExpand(q *Request, run mintRun, requested []string) ([]string, error) {
	hasAccess := slices.Contains(requested, accessGrantAll)
	hasGitlab := slices.Contains(requested, "gitlab")
	if !hasAccess && !hasGitlab {
		return requested, nil
	}
	all, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	var accessNames, gitlabNames []string
	if hasAccess && run.ProjectID != nil && *run.ProjectID != "" {
		for _, c := range all {
			if c.Intake == "all" && (isAccessProvider(c.Provider) || c.Provider == contract.ProjectHTTPProvider) && runConnectionAllowed(q, c, run) && !accessSQLWrite(q, c) {
				accessNames = append(accessNames, c.Name)
			}
		}
	}
	if hasGitlab {
		for _, c := range all {
			if c.Provider == "gitlab" && c.Intake == "all" && (connAllowedForPerson(q, c, run) || accessTokenAllowed(q, c, run)) && coordinatorOnlyAllowed(c.Name, run) {
				gitlabNames = append(gitlabNames, c.Name)
			}
		}
		sort.Strings(gitlabNames)
	}
	out := make([]string, 0, len(requested)+len(accessNames)+len(gitlabNames))
	for _, r := range requested {
		switch {
		case r == accessGrantAll:
			out = append(out, accessNames...)
		case r == "gitlab" && len(gitlabNames) > 0:
			out = append(out, gitlabNames...)
		default:
			out = append(out, r)
		}
	}
	return out, nil
}

// accessTokenAllowed: a personal connection token may name a project access connection when the person minting it
// sees every project the connection is open to (the owner's and site-agents' own sessions read a project's database).
func accessTokenAllowed(q *Request, c apiConnection, run mintRun) bool {
	if run.Personal == nil || q.person == nil || !isAccessProvider(c.Provider) || len(c.Access.Projects) == 0 {
		return false
	}
	for _, p := range c.Access.Projects {
		if p == "*" {
			return false
		}
		if !mayAccessProjectID(q.person, p) {
			return false
		}
	}
	return true
}
