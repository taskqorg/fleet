// Project access connections (docs/designs/fleet-project-access.md#how-agents-use-a-grant, option A): a ready grant
// is served by fleet-gateway as an API connection of provider project-mysql or project-files, named <project>-mysql or
// <project>-files, open to its project's runs. The gateway gets the grant's way and credential file names in the
// snapshot (accessGatewayAccess), never a value. A profile grants every such connection of the run's project with the
// one name project-access.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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

// accessConnName: a connection name no other grant holds: <project>-<kind>, then <project>-<server>-<kind>, then with
// the level, then with a number. A grant holds its name from provisioning until it is revoked.
func accessConnName(q *Request, g accessGrant) (string, error) {
	base := strings.TrimPrefix(accessOSUser(g.ProjectID), "fleet-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "p" + base
	}
	server := strings.Trim(accessNameStrip.ReplaceAllString(g.ServerID, "-"), "-")
	names := []string{base + "-" + g.Kind, base + "-" + server + "-" + g.Kind, base + "-" + server + "-" + g.Kind + "-" + g.Level}
	for i := 2; i <= 99; i++ {
		names = append(names, fmt.Sprintf("%s-%s-%s-%s-%d", base, server, g.Kind, g.Level, i))
	}
	for _, name := range names {
		holders, err := accessConnHolders(q, name, g.ID)
		if err != nil {
			return "", err
		}
		other, err := apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return "", err
		}
		if len(holders) == 0 && (other == nil || other.Provider == accessProvider(g.Kind)) { // never a connection of another kind
			return name, nil
		}
	}
	return "", fail(409, "No free connection name for grant "+g.ID)
}

// accessConnHolders: the grants other than self that hold connection name (not ended), oldest first.
func accessConnHolders(q *Request, name, self string) ([]db.AccessGrantsNamingConnectionRow, error) {
	rows, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
	return slices.DeleteFunc(rows, func(r db.AccessGrantsNamingConnectionRow) bool { return r.ID == self }), err
}

// accessConnectionUp opens grant g's connection to its project's runs (on ready). A stored name another, older grant
// still holds (two grants once shared a name) is replaced by a free one.
func accessConnectionUp(q *Request, g accessGrant) error {
	name := deref(g.connection())
	var old *apiConnection
	if name != "" {
		rows, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
		if err != nil {
			return err
		}
		old, err = apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return err
		}
		if (len(rows) > 0 && rows[0].ID != g.ID) || (old != nil && old.Provider != accessProvider(g.Kind)) {
			name = ""
		}
	}
	if name == "" {
		var err error
		if name, err = accessConnName(q, g); err != nil {
			return err
		}
		if err := q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: "connection", Value: jsonBytes(name)}); err != nil {
			return err
		}
		old, err = apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return err
		}
	}
	c := apiConnection{ID: "connection:" + name, Name: name, Provider: accessProvider(g.Kind), Holder: ownerEmail(q),
		Access: connAccess{Projects: []string{g.ProjectID}}.stored(), Intake: "all", Tools: accessConnectionTools(g),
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

func accessConnectionTools(g accessGrant) []string {
	tools := toolNames(accessProvider(g.Kind))
	if g.Level != "write" {
		tools = slices.DeleteFunc(tools, func(t string) bool { return t == "sql_execute" })
	}
	return tools
}

// accessConnectionDown pauses grant g's connection (revoked); the gateway refuses its calls at once. A connection
// another grant still holds stays open.
func accessConnectionDown(q *Request, g accessGrant) error {
	name := deref(g.connection())
	if name == "" {
		return nil
	}
	holders, err := accessConnHolders(q, name, g.ID)
	if err != nil {
		return err
	}
	for _, h := range holders {
		if h.State != "revoking" {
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

func init() {
	onStart(func(ctx context.Context, a *App) {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, accessConnectionsRepair); err != nil {
			log.Printf("repair access connections: %v", err)
		}
	})
}

// accessConnectionsRepair gives every ready grant its own open connection: a grant whose name an older grant also
// holds gets a free one, and a connection paused or missing under a ready grant opens again (a revoke once paused a
// name two grants shared). It changes connections only; no recipe runs on a server.
func accessConnectionsRepair(q *Request) error {
	rows, err := q.db().AccessGrantsReady(q.ctx())
	if err != nil {
		return err
	}
	for _, r := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(r))
		name := deref(g.connection())
		if name != "" {
			holders, err := q.db().AccessGrantsNamingConnection(q.ctx(), name)
			if err != nil {
				return err
			}
			c, err := apiConnectionMaybe(q, "connection:"+name)
			if err != nil {
				return err
			}
			if len(holders) > 0 && holders[0].ID == g.ID && c != nil && c.Intake == "all" && c.Provider == accessProvider(g.Kind) &&
				slices.Equal(slices.Sorted(slices.Values(c.Tools)), accessConnectionTools(g)) {
				continue
			}
		}
		if err := accessConnectionUp(q, g); err != nil {
			return err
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

// grantAudienceAllows assumes project access has already been checked.
func grantAudienceAllows(g accessGrant, p *Person) bool {
	if len(g.People)+len(g.Groups) == 0 {
		return g.Level == "read" || g.Kind == "files"
	}
	return hasNamedSource(audienceSource(p, g.People, g.Groups))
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
