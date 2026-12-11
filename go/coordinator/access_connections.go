// Project access connections (docs/designs/fleet-project-access.md#how-agents-use-a-grant, option A): a ready grant
// is served by fleet-gateway as an API connection of provider project-mysql or project-files, named <project>-mysql or
// <project>-files, open to its project's runs. The gateway gets the grant's way and credential file names in the
// snapshot (accessGatewayAccess), never a value. A profile grants every such connection of the run's project with the
// one name project-access.
package main

import (
	"errors"
	"slices"
	"sort"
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
	return p == "project-mysql" || p == "project-postgres" || p == "project-files"
}

// accessConnName: <project>-<kind>; when another live grant already serves that name, <project>-<server>-<kind>.
func accessConnName(q *Request, g accessGrant) (string, error) {
	base := strings.TrimPrefix(accessOSUser(g.ProjectID), "fleet-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "p" + base
	}
	name := base + "-" + g.Kind
	r, err := q.db().AccessGrantByConnection(q.ctx(), name)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && r.ID == g.ID {
		return name, nil
	}
	if err != nil {
		return "", err
	}
	server := strings.Trim(accessNameStrip.ReplaceAllString(g.ServerID, "-"), "-")
	return base + "-" + server + "-" + g.Kind, nil
}

// accessConnectionUp opens grant g's connection to its project's runs (on ready).
func accessConnectionUp(q *Request, g accessGrant) error {
	name := deref(g.connection())
	if name == "" {
		var err error
		if name, err = accessConnName(q, g); err != nil {
			return err
		}
		if err := q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: "connection", Value: jsonBytes(name)}); err != nil {
			return err
		}
	}
	old, err := apiConnectionMaybe(q, "connection:"+name)
	if err != nil {
		return err
	}
	tools := toolNames(accessProvider(g.Kind))
	if g.Level != "write" { // sql_execute serves write grants only
		tools = slices.DeleteFunc(tools, func(t string) bool { return t == "sql_execute" })
	}
	c := apiConnection{ID: "connection:" + name, Name: name, Provider: accessProvider(g.Kind), Holder: ownerEmail(q),
		Access: connAccess{Projects: []string{g.ProjectID}}.stored(), Intake: "all", Tools: tools,
		Comment: "Project access grant " + g.ID + " on " + g.ServerID, CreatedAt: jsonBytes(nowMs())}
	if old != nil {
		c.CreatedAt, c.Limits, c.KeyPolicy = old.CreatedAt, old.Limits, old.KeyPolicy
	}
	if err := apiConnectionPut(q, c); err != nil {
		return err
	}
	publish(q)
	return nil
}

// accessConnectionDown pauses grant g's connection (revoked); the gateway refuses its calls at once.
func accessConnectionDown(q *Request, g accessGrant) error {
	name := deref(g.connection())
	if name == "" {
		return nil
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

// accessGatewayAccess: what the gateway needs to serve connection name: the ready grant's way, user, credential file
// names and scope; nil when no ready grant serves it (the gateway then refuses its calls).
func accessGatewayAccess(q *Request, name string) (*contract.GatewayAccess, error) {
	g, err := accessGrantServing(q, name)
	if g == nil || err != nil {
		return nil, err
	}
	hops, _, err := accessHops(q, g.ServerID)
	if err != nil {
		return nil, err
	}
	a := &contract.GatewayAccess{Grant: g.ID, Level: contract.GatewayAccessLevel(g.Level), User: accessOSUser(g.ProjectID),
		Key: accessKeyName(g.ProjectID, g.ServerID) + "/id_ed25519", Hops: []contract.GatewayHop{}, Paths: g.Scope.Paths}
	for _, h := range hops {
		a.Hops = append(a.Hops, contract.GatewayHop{Address: h.hostPort(), HostKey: h.HostKey})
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

// accessPersonListed: email may use database grant g through the outside agent hub. A grant that names people serves
// only them; a read grant that names nobody serves everyone on the project roster (the rule before people existed);
// a write grant that names nobody serves nobody.
func accessPersonListed(g accessGrant, email string) bool {
	if len(g.People) == 0 {
		return g.Level == "read"
	}
	return slices.ContainsFunc(g.People, func(e string) bool { return strings.EqualFold(e, email) })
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
	return projectHeadSettings(project, head), nil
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
	if run.SessionRole == "worker" || presetSettingsOf(settings).Roles["worker"] == run.SessionProfile {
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
			if c.Intake == "all" && (isAccessProvider(c.Provider) || c.Provider == contract.ProjectHTTPProvider) && connAllowedFor(c, run) && !accessSQLWrite(q, c) {
				accessNames = append(accessNames, c.Name)
			}
		}
	}
	if hasGitlab {
		for _, c := range all {
			if c.Provider == "gitlab" && c.Intake == "all" && (connAllowedFor(c, run) || accessTokenAllowed(q, c, run)) && coordinatorOnlyAllowed(c.Name, run) {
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
