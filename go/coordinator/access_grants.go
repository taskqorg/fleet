// Project resource access (docs/designs/fleet-project-access.md): access servers, grants, their approval card and the
// operations people and agents share. The provisioner's work is the access-work queue (access_work.go); its SSH side
// is access_ssh.go; grant states are access_states.go.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("access_server_add", accessServerAdd)
	op("access_server_check", accessServerCheck)
	op("access_grants", accessGrants)
	op("access_grant_ask", accessGrantAsk)
	op("access_grant_check", accessGrantCheck)
	op("access_grant_revoke", accessGrantRevoke)
	op("access_grant_people", accessGrantPeople)
}

var (
	accessServerID   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	accessAddress    = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}(:[0-9]{1,5})?$`)
	accessDBName     = regexp.MustCompile(`^[A-Za-z0-9_$]{1,64}$`)
	accessPath       = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]{1,255}$`)
	accessPGName     = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	accessNameStrip  = regexp.MustCompile(`[^a-z0-9]+`)
	accessSetting    = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}\.[a-z_][a-z0-9_]{0,62}$`)
	accessCallBudget = 3 * time.Minute
)

// accessGrantPayload: access_grant.payload.
type accessGrantPayload struct {
	Scope  contract.AccessScope        `json:"scope"`
	Reason string                      `json:"reason"`
	People []string                    `json:"people,omitempty"`
	Groups []string                    `json:"groups,omitempty"`
	Probe  *contract.AccessCheckResult `json:"probe,omitempty"`
	Error  string                      `json:"error,omitempty"`
}

// accessServerPayload: access_server.payload.
type accessServerPayload struct {
	Checked             *contract.AccessCheckResult `json:"checked,omitempty"`
	LastObservedVersion string                      `json:"lastObservedVersion,omitempty"`
}

// accessGrant: one grant row as the code reads it.
type accessGrant struct {
	db.AccessGrantGetRow
	accessGrantPayload
}

func accessGrantOf(r db.AccessGrantGetRow) accessGrant {
	g := accessGrant{AccessGrantGetRow: r}
	_ = json.Unmarshal(r.Payload, &g.accessGrantPayload)
	return g
}

// accessOSUser: the OS user of a project on its servers (shared by its grants there).
func accessOSUser(project string) string {
	s := strings.Trim(accessNameStrip.ReplaceAllString(strings.ToLower(project), "-"), "-")
	if len(s) > 24 {
		s = strings.TrimRight(s[:24], "-")
	}
	return "fleet-" + s
}

// accessDBUser: the database user of one grant: the project's name and a short hash of the grant.
func accessDBUser(project, grantID string) string {
	s := strings.Trim(accessNameStrip.ReplaceAllString(strings.ToLower(project), "_"), "_")
	if len(s) > 14 {
		s = strings.TrimRight(s[:14], "_")
	}
	sum := sha256.Sum256([]byte(grantID))
	return "fleet_" + s + "_" + hex.EncodeToString(sum[:3])
}

// accessGroupRole: the group role of a project database and level that mirrors the application role
// (docs/designs/fleet-project-access.md#mirror-of-the-application-role): fleet_<project>_<database>_<level>, or with a
// short hash of project and database when that is longer than fleet-provision's 32 characters. "" for a grant that
// names no application role.
func accessGroupRole(g accessGrant) string {
	if g.Kind != "postgres" || deref(g.Scope.AppRole) == "" {
		return ""
	}
	return accessGroupName(g.ProjectID, deref(g.Scope.Database), g.Level)
}

func accessGroupName(project, database, level string) string {
	slug := func(v string) string {
		return strings.Trim(accessNameStrip.ReplaceAllString(strings.ToLower(v), "_"), "_")
	}
	p, d := slug(project), slug(database)
	if name := "fleet_" + p + "_" + d + "_" + level; p != "" && d != "" && len(name) <= 32 {
		return name
	}
	if len(p) > 14 {
		p = strings.TrimRight(p[:14], "_")
	}
	sum := sha256.Sum256([]byte(project + "/" + database))
	return "fleet_" + p + "_" + hex.EncodeToString(sum[:3]) + "_" + level[:1]
}

func accessKeyName(project, server string) string { return project + "@" + server }

// accessJumpLabel: the name of a project's key on a jump server (fleet-provision's label pattern).
func accessJumpLabel(project, server string) string {
	return strings.TrimPrefix(accessOSUser(project), "fleet-") + "@" + server
}

func accessPasswordName(g accessGrant) string {
	return accessKeyName(g.ProjectID, g.ServerID) + "/" + accessDBUser(g.ProjectID, g.ID) + ".pw"
}

// accessPathItems: a files grant's paths as fleet-provision takes them (ro:/path or rw:/path).
func accessPathItems(level string, scope contract.AccessScope) []string {
	mode := "ro"
	if level == "write" {
		mode = "rw"
	}
	out := make([]string, 0, len(scope.Paths))
	for _, p := range scope.Paths {
		out = append(out, mode+":"+p)
	}
	return out
}

// accessPGTables: a postgres scope's tables as fleet-provision takes them: names, or * followed by rules: -name (no
// access), %name:col:...:!col (by column: UPDATE on the plain columns, no SELECT on the ! ones). A stored readOnly list
// (removed 2026-12-12) is ignored.
func accessPGTables(scope contract.AccessScope) string {
	if len(scope.Tables) == 1 && scope.Tables[0] == "*" {
		out := "*"
		for _, t := range scope.Exclude {
			out += ",-" + t
		}
		for _, c := range scope.Columns {
			out += ",%" + c.Table
			for _, col := range c.Update {
				out += ":" + col
			}
			for _, col := range c.Hide {
				out += ":!" + col
			}
		}
		return out
	}
	return strings.Join(scope.Tables, ",")
}

// accessPGRules: the deny-list rules of a postgres scope without an application role in words, for the card and
// access_grants.
func accessPGRules(s contract.AccessScope) []string {
	var out []string
	for _, c := range s.Columns {
		line := c.Table + ": no INSERT or DELETE"
		if len(c.Update) > 0 {
			line += "; UPDATE only (" + strings.Join(c.Update, ", ") + ")"
		}
		if len(c.Hide) > 0 {
			line += "; SELECT on every column but " + strings.Join(c.Hide, ", ")
		}
		out = append(out, line)
	}
	return out
}

// accessRecipe: what the provisioner runs for g, as the card and access_grants show it.
func accessRecipe(g accessGrant, via string) []string {
	user := accessOSUser(g.ProjectID)
	var out []string
	if via != "" {
		out = append(out, fmt.Sprintf("On %s: user fleet-jump may forward %s's key to %s only", via, user, g.ServerID))
	}
	switch g.Kind {
	case "files":
		mode := "read-only"
		if g.Level == "write" {
			mode = "read-write"
		}
		out = append(out, fmt.Sprintf("On %s: OS user %s, SFTP only, chrooted to /srv/fleet/%s; %s bind mounts of %s", g.ServerID, user, user, mode, strings.Join(g.Scope.Paths, ", ")))
	case "mysql":
		privs := "SELECT"
		if g.Level == "write" {
			privs = "SELECT, INSERT, UPDATE, DELETE"
		}
		on := make([]string, 0, len(g.Scope.Tables))
		for _, t := range g.Scope.Tables {
			on = append(on, deref(g.Scope.Database)+"."+t)
		}
		out = append(out,
			fmt.Sprintf("On %s: OS user %s, no shell, may forward only to 127.0.0.1:3306", g.ServerID, user),
			fmt.Sprintf("MySQL: CREATE USER %s@127.0.0.1; GRANT %s ON %s; nothing else", accessDBUser(g.ProjectID, g.ID), privs, strings.Join(on, ", ")))
	case "postgres":
		if group := accessGroupRole(g); group != "" {
			out = append(out, accessMirrorRecipe(g, user, group)...)
			break
		}
		privs, ro := "SELECT", ", read-only by default"
		if g.Level == "write" {
			privs, ro = "SELECT, INSERT, UPDATE, DELETE", ""
		}
		on := deref(g.Scope.Database) + ".public." + strings.Join(g.Scope.Tables, ", ")
		if strings.HasPrefix(accessPGTables(g.Scope), "*") {
			on = "every table of " + deref(g.Scope.Database) + ".public that exists at provisioning"
			if len(g.Scope.Exclude) > 0 {
				on += " except " + strings.Join(g.Scope.Exclude, ", ")
			}
		}
		out = append(out,
			fmt.Sprintf("On %s: OS user %s, no shell, may forward only to 127.0.0.1:5432", g.ServerID, user),
			fmt.Sprintf("PostgreSQL: role %s (login from 127.0.0.1 to %s only, reads whole tables past row policies%s, statement timeout); GRANT %s ON %s; nothing else",
				accessDBUser(g.ProjectID, g.ID), deref(g.Scope.Database), ro, privs, on))
		for _, r := range accessPGRules(g.Scope) {
			out = append(out, "PostgreSQL: "+r)
		}
		if g.Level == "write" {
			out = append(out, "Writes: sql_execute through the outside agent hub only, one INSERT, UPDATE, DELETE or SELECT per call, committed; DDL, roles, settings and COPY refused; every statement recorded with the person")
			if len(g.Scope.ActorSettings) > 0 {
				out = append(out, "Each write sets fleet.actor and "+strings.Join(g.Scope.ActorSettings, ", ")+" to the person's email")
			}
		}
	}
	if g.Kind == "mysql" || g.Kind == "postgres" {
		switch {
		case len(g.People)+len(g.Groups) > 0:
			if len(g.People) > 0 {
				out = append(out, "People: "+strings.Join(g.People, ", "))
			}
		case g.Level == "write":
			out = append(out, "People: nobody yet (the owner adds people with access_grant_people)")
		}
	}
	probe := "Probe: reading works"
	if group := accessGroupRole(g); group != "" {
		probe = "Probe: mirrors " + deref(g.Scope.AppRole) + " again and reports drift, reading works"
		if g.Level == "write" {
			probe += ", when a suitable row is available, one row of a table with triggers is updated in a rolled-back transaction"
		} else {
			probe += ", writing is refused"
		}
		probe += ", Closed tables and hidden columns are refused"
	} else if g.Level == "read" {
		probe += ", writing is refused"
	} else if g.Kind == "postgres" {
		probe += ", an empty write works, read-only tables and hidden columns are refused"
	}
	return append(out, probe, "Credentials stay on PDS18 (fleet secrets); only fingerprints are stored")
}

// accessMirrorRecipe: the card lines of a grant that mirrors the application role: the level in words, the Closed set,
// that migrations follow, then the roles.
func accessMirrorRecipe(g accessGrant, user, group string) []string {
	app, database := deref(g.Scope.AppRole), deref(g.Scope.Database)
	level, copied := "Read", "SELECT"
	if g.Level == "write" {
		level, copied = "Read and change", "SELECT, INSERT, UPDATE, DELETE, sequences and EXECUTE on functions"
	}
	out := []string{
		fmt.Sprintf("%s: what the application role %s may do with data in %s.public, minus Closed", level, app, database),
	}
	var closed []string
	if len(g.Scope.Exclude) > 0 {
		closed = append(closed, strings.Join(g.Scope.Exclude, ", "))
	}
	for _, c := range g.Scope.Columns {
		for _, col := range c.Hide {
			closed = append(closed, c.Table+"."+col)
		}
	}
	if len(closed) > 0 {
		out = append(out, "Closed (sign-in secrets): "+strings.Join(closed, ", ")+", and the views that read them")
	} else {
		out = append(out, "Closed: nothing")
	}
	out = append(out, "New tables and functions from migrations follow the application role automatically (except Closed)")
	for _, c := range g.Scope.Columns {
		if len(c.Update) > 0 && g.Level == "write" {
			out = append(out, c.Table+": UPDATE only ("+strings.Join(c.Update, ", ")+")")
		}
	}
	out = append(out,
		fmt.Sprintf("On %s: OS user %s, no shell, may forward only to 127.0.0.1:5432", g.ServerID, user),
		fmt.Sprintf("PostgreSQL details: group role %s holds a copy of %s's privileges in %s.public (%s; never TRUNCATE or DDL) and is a member of no role; login role %s (login from 127.0.0.1 to %s only, reads whole tables past row policies, statement timeout) is a member of %s only, never of %s or the owner",
			group, app, database, copied, accessDBUser(g.ProjectID, g.ID), database, group, app))
	if g.Level == "write" {
		out = append(out, "Writes: sql_execute through the outside agent hub only, one INSERT, UPDATE, DELETE or SELECT per call, committed; DDL, roles, settings and COPY refused; every statement recorded with the person; a refusal outside Closed mirrors again and retries once, then is reported to the owner as a Problem")
		if len(g.Scope.ActorSettings) > 0 {
			out = append(out, "Each write sets fleet.actor and "+strings.Join(g.Scope.ActorSettings, ", ")+" to the person's email")
		}
	}
	return out
}

func accessGrantView(g accessGrant, via string) contract.AccessGrantView {
	v := contract.AccessGrantView{Id: g.ID, ProjectId: g.ProjectID, Server: g.ServerID, Kind: contract.AccessKind(g.Kind), Level: contract.AccessLevel(g.Level),
		State: contract.AccessGrantState(g.State), RequestId: g.RequestID, AskedBy: g.AskedBy, QuestionId: g.QuestionID, Credential: g.Credential,
		Scope: g.Scope, Reason: g.Reason, Recipe: accessRecipe(g, via), User: accessOSUser(g.ProjectID), Probe: g.Probe, CreatedAt: g.CreatedAt.UnixMilli(),
		People: g.People, Groups: g.Groups}
	if g.ExpiresAt != nil {
		v.ExpiresAt = new(g.ExpiresAt.UnixMilli())
	}
	if g.Error != "" {
		v.Error = new(g.Error)
	}
	v.Connection = g.connection()
	return v
}

type accessServer struct {
	db.AccessServerGetRow
	accessServerPayload
}

func accessServerGet(q *Request, id string) (*accessServer, error) {
	r, err := q.db().AccessServerGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := &accessServer{AccessServerGetRow: r}
	_ = json.Unmarshal(r.Payload, &s.accessServerPayload)
	return s, nil
}

func (s *accessServer) hop() accessHop {
	return accessHop{ID: s.ID, Address: s.Address, HostKey: deref(s.HostKey)}
}

func (s *accessServer) view() contract.AccessServerView {
	v := contract.AccessServerView{Id: s.ID, Address: s.Address, Via: s.Via, HostKey: s.HostKey, Checked: s.Checked}
	if s.EnrolledAt != nil {
		v.EnrolledAt = new(s.EnrolledAt.UnixMilli())
	}
	return v
}

// accessHops: the way to server id: its jump server first when it names one.
func accessHops(q *Request, id string) ([]accessHop, *accessServer, error) {
	s, err := accessServerGet(q, id)
	if err != nil || s == nil {
		if err == nil {
			err = fail(404, "Unknown access server "+id)
		}
		return nil, nil, err
	}
	hops := []accessHop{s.hop()}
	if s.Via != nil {
		v, err := accessServerGet(q, *s.Via)
		if err != nil || v == nil {
			if err == nil {
				err = fail(409, "Jump server "+*s.Via+" is gone")
			}
			return nil, nil, err
		}
		hops = []accessHop{v.hop(), s.hop()}
	}
	return hops, s, nil
}

func accessHostPort(address string) string {
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	return net.JoinHostPort(address, "22")
}

// accessServerAdd: records a server and pins its host key; a server behind a jump server is allowed there first.
func accessServerAdd(q *Request, r *contract.AccessServerAddRequest) (contract.AccessServerAddReply, error) {
	var no contract.AccessServerAddReply
	if !accessServerID.MatchString(r.Id) || !accessAddress.MatchString(r.Address) || (r.Via != nil && !accessServerID.MatchString(*r.Via)) {
		return no, fail(400, "Expected id (a lowercase name), address (host or host:port) and an optional via (a server id)")
	}
	var old, via *accessServer
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
		if old, err = accessServerGet(q, r.Id); err == nil && r.Via != nil {
			via, err = accessServerGet(q, *r.Via)
		}
		return
	}); err != nil {
		return no, err
	}
	if r.Via != nil && (via == nil || via.EnrolledAt == nil) {
		return no, fail(409, "Jump server "+*r.Via+" is not enrolled: add it, run its enroll command, then access_server_check")
	}
	if old != nil && (old.Address != r.Address || deref(old.Via) != deref(r.Via)) {
		return no, fail(409, "Server "+r.Id+" exists with address "+old.Address)
	}
	signer, err := accessKey("provisioner")
	if err != nil {
		return no, err
	}
	body, _ := accessPublic(signer)
	ctx, cancel := context.WithTimeout(q.ctx(), accessCallBudget)
	defer cancel()
	target := accessHop{ID: r.Id, Address: r.Address}
	hops := []accessHop{target}
	if via != nil {
		c, err := accessDial(ctx, []accessHop{via.hop()}, "root", signer, nil)
		if err != nil {
			return no, fail(409, err.Error())
		}
		_, err = accessRun(c, []string{"jump-allow", "provisioner@" + r.Id, body, accessHostPort(r.Address)}, "")
		c.Close()
		if err != nil {
			return no, fail(409, "On "+via.ID+": "+err.Error())
		}
		hops = []accessHop{via.hop(), target}
	}
	var learned string
	if _, err := accessDial(ctx, hops, "root", signer, &learned); !errors.Is(err, errHostKeyLearned) {
		if err == nil {
			err = errors.New("no host key presented")
		}
		return no, fail(409, "Could not learn the host key of "+r.Id+": "+err.Error())
	}
	var out contract.AccessServerView
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		cur, err := accessServerGet(q, r.Id)
		if err != nil {
			return err
		}
		if cur != nil && deref(cur.HostKey) != learned {
			return fail(409, fmt.Sprintf("Server %s presents host key %s, pinned %s: remove the server before trusting a new key", r.Id, accessKeyFingerprint(learned), accessKeyFingerprint(deref(cur.HostKey))))
		}
		if cur == nil {
			if err := q.db().AccessServerInsert(q.ctx(), db.AccessServerInsertParams{ID: r.Id, Address: r.Address, Via: r.Via, HostKey: &learned}); err != nil {
				return err
			}
			if err := audit(q, "access-server:"+r.Id, "hostKey", nil, accessKeyFingerprint(learned), auditExtra{Note: r.Address}); err != nil {
				return err
			}
			if cur, err = accessServerGet(q, r.Id); err != nil {
				return err
			}
		}
		out = cur.view()
		if cur.needsEnroll() {
			out.Enroll = new(accessEnrollCommand(body))
		}
		return nil
	})
	return out, err
}

// accessServerCheck reconciles the installed script and records the SSH observations.
func accessServerCheck(q *Request, r *contract.AccessServerCheckRequest) (contract.AccessServerCheckReply, error) {
	var no contract.AccessServerCheckReply
	var hops []accessHop
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) { hops, _, err = accessHops(q, r.Id); return }); err != nil {
		return no, err
	}
	res := contract.AccessCheckResult{At: nowMs()}
	signer, err := accessKey("provisioner")
	if err != nil {
		return no, err
	}
	ctx, cancel := context.WithTimeout(q.ctx(), accessCallBudget)
	defer cancel()
	var observedVersion string
	if c, err := accessDial(ctx, hops, "root", signer, nil); err != nil {
		res.Error = new(err.Error())
	} else {
		check, err := accessCheckProvision(fleetProvisionScript, func(args []string, stdin string) (string, error) {
			return accessRun(c, args, stdin)
		})
		observedVersion = check.observedVersion
		res.Ok, res.Steps = err == nil, check.steps
		if err != nil {
			res.Error = new(err.Error())
		}
		if check.versionKnown {
			res.Version = &observedVersion
		}
		if observedVersion != "" {
			for _, recipe := range []string{"mysql-databases", "pg-databases"} {
				out, err := accessRun(c, []string{recipe}, "")
				if err != nil {
					continue // an older fleet-provision has no pg-databases
				}
				for _, line := range strings.Split(out, "\n") {
					line = strings.TrimSpace(line)
					if name, ok := strings.CutPrefix(line, "database "); ok {
						res.Databases = append(res.Databases, name)
					} else if name, ok := strings.CutPrefix(line, "pgdatabase "); ok {
						res.Databases = append(res.Databases, "postgres:"+name)
					}
				}
			}
		}
		c.Close() // before the write: no root login stays open behind a lock
	}
	var out contract.AccessServerView
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().AccessServerChecked(q.ctx(), db.AccessServerCheckedParams{
			ID: r.Id, Checked: jsonBytes(res), ObservedVersion: observedVersion, Ok: res.Ok,
		}); err != nil {
			return err
		}
		s, err := accessServerGet(q, r.Id)
		if err == nil && s != nil {
			out = s.view()
		}
		return err
	})
	return out, err
}

// needsEnroll covers first enrollment and one-time legacy bootstrap, even after a failed check.
func (s *accessServer) needsEnroll() bool {
	version := s.LastObservedVersion
	if s.Checked != nil && s.Checked.Version != nil {
		version = *s.Checked.Version
	}
	if installed, err := strconv.Atoi(version); err == nil && installed > 0 {
		return installed < fleetProvisionFirstSelfUpdate
	}
	return s.EnrolledAt == nil
}

func accessGrants(q *Request, r *contract.AccessGrantsRequest) (contract.AccessGrantsReply, error) {
	out := contract.AccessGrantsReply{Servers: []contract.AccessServerView{}, Grants: []contract.AccessGrantView{}}
	project := deref(r.ProjectId)
	if project != "" {
		if _, err := projectContext(q, project); err != nil {
			return out, err
		}
	}
	servers, err := q.db().AccessServerList(q.ctx())
	if err != nil {
		return out, err
	}
	via := map[string]string{}
	enroll := ""
	for _, s := range servers {
		v := accessServer{AccessServerGetRow: db.AccessServerGetRow(s)}
		_ = json.Unmarshal(s.Payload, &v.accessServerPayload)
		sv := v.view()
		// A server that needs enrollment shows its public provisioning command to Fleet administrators.
		// The read only loads the provisioner key (access_server_add makes it); without it the read answers without the command.
		if v.needsEnroll() && fullAccess(q.person) {
			if enroll == "" {
				if signer, err := accessKeyLoad("provisioner"); err == nil {
					body, _ := accessPublic(signer)
					enroll = accessEnrollCommand(body)
				}
			}
			if enroll != "" {
				sv.Enroll = new(enroll)
			}
		}
		out.Servers = append(out.Servers, sv)
		via[s.ID] = deref(s.Via)
	}
	rows, err := q.db().AccessGrantList(q.ctx(), project)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(r))
		view, err := accessGrantAudience(q, g, via[g.ServerID])
		if err != nil {
			return out, err
		}
		out.Grants = append(out.Grants, view)
	}
	out.Connectors, err = connectorAudiences(q, q.person, project, fullAccess(q.person))
	return out, err
}

// accessScopeCheck: a scope the recipes can apply: mysql names a database and tables (or *), files absolute paths.
func accessScopeCheck(kind string, s *contract.AccessScope) error {
	switch kind {
	case "mysql":
		if s.Database == nil || !accessDBName.MatchString(*s.Database) || len(s.Tables) == 0 || len(s.Tables) > 200 || len(s.Paths) > 0 || len(s.Exclude) > 0 || accessPGOnly(s) {
			return fail(400, "A mysql scope names database and tables (table names, or [\"*\"] for every table)")
		}
		for _, t := range s.Tables {
			if t == "*" && len(s.Tables) == 1 {
				continue
			}
			if !accessDBName.MatchString(t) {
				return fail(400, "Bad table name "+t)
			}
		}
	case "postgres":
		if s.ReadOnly != nil {
			return fail(400, accessReadOnlyRemoved)
		}
		if s.Database == nil || !accessPGName.MatchString(*s.Database) || len(s.Tables) == 0 || len(s.Tables) > 200 || len(s.Paths) > 0 ||
			len(s.Exclude)+len(s.Columns) > 199 {
			return fail(400, "A postgres scope names database and tables (lowercase table names, or [\"*\"] with an optional appRole and exclude and columns lists)")
		}
		all := len(s.Tables) == 1 && s.Tables[0] == "*"
		if (len(s.Exclude) > 0 || len(s.Columns) > 0 || s.AppRole != nil) && !all {
			return fail(400, "appRole, exclude and columns go with tables [\"*\"] only")
		}
		if s.AppRole != nil {
			app := *s.AppRole
			if !accessPGName.MatchString(app) || strings.HasPrefix(app, "fleet_") || strings.HasPrefix(app, "pg_") || app == "postgres" || app == "public" {
				return fail(400, "appRole names the application's own database role (lowercase, not postgres, public, pg_* or fleet_*)")
			}
		}
		seen := map[string]bool{}
		named := func(t string) error {
			if !accessPGName.MatchString(t) {
				return fail(400, "Bad table name "+t)
			}
			if seen[t] {
				return fail(400, "Table "+t+" is named twice in exclude or columns")
			}
			seen[t] = true
			return nil
		}
		for _, t := range s.Exclude {
			if err := named(t); err != nil {
				return err
			}
		}
		for _, c := range s.Columns {
			if err := named(c.Table); err != nil {
				return err
			}
			if len(c.Update)+len(c.Hide) == 0 || len(c.Update)+len(c.Hide) > 100 {
				return fail(400, "A columns rule for "+c.Table+" names update or hide columns (at most 100)")
			}
			cols := map[string]bool{}
			for _, col := range append(append([]string{}, c.Update...), c.Hide...) {
				if !accessPGName.MatchString(col) || cols[col] {
					return fail(400, "Bad or repeated column "+col+" of "+c.Table)
				}
				cols[col] = true
			}
		}
		for _, n := range s.ActorSettings {
			if !accessSetting.MatchString(n) {
				return fail(400, "Bad actor setting "+n+" (expected a custom setting such as app.actor_email)")
			}
		}
		for _, f := range s.DenyFunctions {
			if !accessPGName.MatchString(f) {
				return fail(400, "Bad function name "+f)
			}
		}
		for _, t := range s.Tables {
			if !all && !accessPGName.MatchString(t) {
				return fail(400, "Bad table name "+t)
			}
		}
	case "files":
		if len(s.Paths) == 0 || len(s.Paths) > 50 || s.Database != nil || len(s.Tables) > 0 || len(s.Exclude) > 0 || accessPGOnly(s) {
			return fail(400, "A files scope names absolute paths")
		}
		for _, p := range s.Paths {
			if !accessPath.MatchString(p) || strings.Contains(p, "..") || slices.Contains(strings.Split(p, "/")[1:], ".") || strings.HasSuffix(p, "/") {
				return fail(400, "Bad path "+p)
			}
		}
	default:
		return fail(400, "Unknown kind "+kind)
	}
	return nil
}

// accessPGOnly: the scope uses a field only postgres grants take.
func accessPGOnly(s *contract.AccessScope) bool {
	return len(s.ReadOnly) > 0 || len(s.Columns) > 0 || len(s.ActorSettings) > 0 || len(s.DenyFunctions) > 0 || s.AppRole != nil
}

// accessLevelCheck: rules that only make sense for one level. A read grant has no UPDATE columns or write settings.
func accessLevelCheck(level string, s contract.AccessScope) error {
	if level == "write" {
		return nil
	}
	if len(s.ActorSettings) > 0 || len(s.DenyFunctions) > 0 {
		return fail(400, "actorSettings and denyFunctions belong to a write grant")
	}
	for _, c := range s.Columns {
		if len(c.Update) > 0 {
			return fail(400, "A read grant updates no column ("+c.Table+")")
		}
	}
	return nil
}

func sameScope(a, b contract.AccessScope) bool {
	return string(jsonBytes(a)) == string(jsonBytes(b))
}

// accessPeopleCheck: roster emails, lowercased, without repeats, each a person who may access the project.
func accessPeopleCheck(q *Request, project string, people []string) ([]string, error) {
	out := []string{}
	for _, e := range people {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || slices.Contains(out, e) {
			continue
		}
		p, err := resolveAccessTx(q.ctx(), q.tx, e)
		if err != nil || p == nil {
			return nil, fail(400, e+" is not a person on the Fleet roster")
		}
		if !mayAccessProjectID(p, project) {
			return nil, fail(400, e+" has no access to project "+project+" on the roster")
		}
		out = append(out, e)
	}
	if len(out) > 50 {
		return nil, fail(400, "At most 50 people on a grant")
	}
	return out, nil
}

const accessReadOnlyRemoved = "readOnly was removed (owner decision 2026-12-12): triggers write audit tables, so a read-only table broke every update of its source; leave such tables writable, put sign-in secrets in exclude, and name appRole to mirror the application role"

// accessGrantAsk creates a grant asked with its approval card, or reads it again by requestId.
func accessGrantAsk(q *Request, r *contract.AccessGrantAskRequest) (contract.AccessGrantAskReply, error) {
	var no contract.AccessGrantAskReply
	reason := strings.TrimSpace(r.Reason)
	if r.RequestId == "" || len(r.RequestId) > 200 || reason == "" || len([]rune(reason)) > 1000 {
		return no, fail(400, "Expected requestId and a reason of at most 1000 characters")
	}
	if _, err := projectContext(q, r.ProjectId); err != nil {
		return no, err
	}
	// The typed scope cannot distinguish an explicitly null field from an omitted one.
	if r.Kind == "postgres" && r.Scope.ReadOnly == nil {
		var sent struct {
			Scope struct {
				ReadOnly json.RawMessage `json:"readOnly"`
			} `json:"scope"`
		}
		if json.Unmarshal(q.body, &sent) == nil && sent.Scope.ReadOnly != nil {
			return no, fail(400, accessReadOnlyRemoved)
		}
	}
	if err := accessScopeCheck(string(r.Kind), &r.Scope); err != nil {
		return no, err
	}
	if err := accessLevelCheck(string(r.Level), r.Scope); err != nil {
		return no, err
	}
	people, err := accessPeopleCheck(q, r.ProjectId, r.People)
	if err != nil {
		return no, err
	}
	groups, err := groupIDs(q, r.Groups)
	if err != nil {
		return no, err
	}
	_, server, err := accessHops(q, r.Server)
	if err != nil {
		return no, err
	}
	via := deref(server.Via)
	prev, err := q.db().AccessGrantByRequest(q.ctx(), db.AccessGrantByRequestParams{ProjectID: r.ProjectId, RequestID: r.RequestId})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return no, err
	}
	self := ""
	if err == nil {
		self = prev.ID
	}
	if err := accessGroupConflict(q, r.ProjectId, r.Server, self, string(r.Kind), string(r.Level), r.Scope); err != nil {
		return no, err
	}
	payload := accessGrantPayload{Scope: r.Scope, Reason: reason, People: people, Groups: groups}
	if err == nil {
		g := accessGrantOf(db.AccessGrantGetRow(prev))
		if g.ServerID == r.Server && g.Kind == string(r.Kind) && g.Level == string(r.Level) && sameScope(g.Scope, r.Scope) {
			return accessGrantView(g, via), nil
		}
		if g.State != "asked" || g.ServerID != r.Server || g.Kind != string(r.Kind) || g.Level != string(r.Level) {
			return no, fail(409, "Request "+r.RequestId+" already names grant "+g.ID+" ("+g.State+"): use a new requestId")
		}
		// A changed scope withdraws the old card and asks again: an approval covers exactly what it named.
		if g.QuestionID != nil {
			if err := questionsWithdrawKeep(q, *g.QuestionID); err != nil {
				return no, err
			}
		}
		payload.People, payload.Groups = g.People, g.Groups // audience changes through access_grant_people
		g.accessGrantPayload = payload
		qid, err := accessAskCard(q, g, via)
		if err != nil {
			return no, err
		}
		if err := q.db().AccessGrantSetQuestion(q.ctx(), db.AccessGrantSetQuestionParams{ID: g.ID, QuestionID: &qid, Payload: jsonBytes(payload)}); err != nil {
			return no, err
		}
		g.QuestionID = &qid
		return accessGrantView(g, via), nil
	}
	g := accessGrant{AccessGrantGetRow: db.AccessGrantGetRow{ID: "grant:" + newID(), ProjectID: r.ProjectId, ServerID: r.Server, Kind: string(r.Kind), Level: string(r.Level),
		State: "asked", RequestID: r.RequestId, AskedBy: actor(q, "operator"), CreatedAt: time.Now()}, accessGrantPayload: payload}
	if err := accessGrantInsert(q, db.AccessGrantInsertParams{ID: g.ID, ProjectID: g.ProjectID, ServerID: g.ServerID, Kind: g.Kind, Level: g.Level,
		RequestID: g.RequestID, AskedBy: g.AskedBy, Payload: jsonBytes(payload)}); err != nil {
		return no, err
	}
	qid, err := accessAskCard(q, g, via)
	if err != nil {
		return no, err
	}
	if err := q.db().AccessGrantSetQuestion(q.ctx(), db.AccessGrantSetQuestionParams{ID: g.ID, QuestionID: &qid, Payload: jsonBytes(payload)}); err != nil {
		return no, err
	}
	g.QuestionID = &qid
	return accessGrantView(g, via), nil
}

// accessGroupConflict: grants that share a group role (one per project database and level) must mirror the same
// application role minus the same Closed set; a scope that differs from a live grant's is refused.
func accessGroupConflict(q *Request, project, server, self, kind, level string, s contract.AccessScope) error {
	if kind != "postgres" || s.AppRole == nil {
		return nil
	}
	live, err := q.db().AccessGrantLiveForUser(q.ctx(), db.AccessGrantLiveForUserParams{ProjectID: project, ServerID: server, ID: self})
	if err != nil {
		return err
	}
	group := accessGroupName(project, deref(s.Database), level)
	for _, o := range live {
		var pl accessGrantPayload
		lenientDecode(o.Payload, &pl)
		if o.Kind != "postgres" || o.Level != level || pl.Scope.AppRole == nil || deref(pl.Scope.Database) != deref(s.Database) {
			continue
		}
		if string(accessMirrorInputs(pl.Scope)) != string(accessMirrorInputs(s)) {
			return fail(409, "Grant "+o.ID+" already sets group role "+group+" for application role "+deref(pl.Scope.AppRole)+" and its Closed set; ask with the same appRole, exclude and columns, or revoke that grant first")
		}
	}
	return nil
}

// accessMirrorInputs: what decides a group role's privileges, in a form two scopes compare by.
func accessMirrorInputs(s contract.AccessScope) []byte {
	exclude := slices.Sorted(slices.Values(s.Exclude))
	columns := make([]contract.AccessColumnRule, 0, len(s.Columns))
	for _, c := range s.Columns {
		columns = append(columns, contract.AccessColumnRule{Table: c.Table, Update: slices.Sorted(slices.Values(c.Update)), Hide: slices.Sorted(slices.Values(c.Hide))})
	}
	slices.SortFunc(columns, func(a, b contract.AccessColumnRule) int { return strings.Compare(a.Table, b.Table) })
	return jsonBytes(struct {
		AppRole string                      `json:"appRole"`
		Exclude []string                    `json:"exclude"`
		Columns []contract.AccessColumnRule `json:"columns"`
	}{deref(s.AppRole), exclude, columns})
}

// questionsWithdrawKeep withdraws a card without ending its grant (the grant asks again at once).
func questionsWithdrawKeep(q *Request, id string) error {
	_, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: jsonBytes(struct {
		Reason string `json:"reason"`
	}{"scope changed"})})
	return err
}

// accessAskCard: the owner's approval card for g (action access, owner only): the exact recipe, the project's data
// class and the reason. An agent's card also shows in its conversation.
func accessAskCard(q *Request, g accessGrant, via string) (string, error) {
	data := "internal"
	if raw := projectSettingsOf(q, g.ProjectID); raw != nil {
		var s struct {
			Data string `json:"data"`
		}
		lenientDecode(jsonBytes(raw), &s)
		if s.Data != "" {
			data = s.Data
		}
	}
	what := fmt.Sprintf("%s access to %s on %s for project %s (%s data): %s", g.Level, g.Kind, g.ServerID, g.ProjectID, data, g.Reason)
	scope := approvalScope{RequestID: g.ID, Action: "access", Risk: "radical", What: what, Where: g.ServerID}
	text := approvalText(scope, approverNames(approvers(q, g.ProjectID, "access"))) + "\n\n" + strings.Join(accessRecipe(g, via), "\n")
	if len(g.Groups) != 0 {
		groups, err := groupSummaries(q, g.Groups)
		if err != nil {
			return "", err
		}
		names := make([]string, 0, len(groups))
		for _, group := range groups {
			names = append(names, group.Name)
		}
		text += "\nGroups: " + strings.Join(names, ", ")
	}
	ask := questionAsk{Kind: "operator_decision", Text: text, ProjectID: g.ProjectID, AskedBy: new(g.AskedBy), RequestID: new("access:" + g.ID),
		Options: jsonBytes([]string{approvalYes, approvalNo}), Data: jsonBytes(struct {
			Approval approvalScope `json:"approval"`
			Access   struct {
				Grant string `json:"grant"`
			} `json:"access"`
		}{Approval: scope, Access: struct {
			Grant string `json:"grant"`
		}{g.ID}})}
	if eid, ok := strings.CutPrefix(q.agent, "execution:"); ok {
		sid, err := q.db().ConnExecutionSession(q.ctx(), eid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		ask.Kind, ask.ExecutionID = "agent_question", &eid
		if err == nil && sid != nil && *sid != "" {
			ask.SessionID = sid
		}
	}
	return askQuestionAs(q, ask)
}

// accessQuestionEnded: questionTransition's hook. Approve on an access card provisions its grant, Not now declines it,
// a withdrawal (but a scope change, which asks again) withdraws it.
func accessQuestionEnded(q *Request, questionID string, ev questionEvent) error {
	if ev.To != "answered" && ev.To != "withdrawn" {
		return nil
	}
	id, err := q.db().AccessGrantByQuestion(q.ctx(), &questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	grant, err := q.db().AccessGrantLockState(q.ctx(), id)
	if err != nil || grant.State != "asked" {
		return err
	}
	switch {
	case ev.To == "answered" && deref(ev.Answer) == approvalYes:
		r, err := q.db().AccessGrantGet(q.ctx(), id)
		if err != nil {
			return err
		}
		g := accessGrantOf(r)
		if g.Scope.AppRole != nil {
			if err := acquireTxLocks(q.ctx(), q.tx, "project:"+g.ProjectID); err != nil {
				return err
			}
		}
		if err := accessGroupConflict(q, g.ProjectID, g.ServerID, g.ID, g.Kind, g.Level, g.Scope); err != nil {
			return err
		}
		return accessQueue(q, id, "provisioning", "provision")
	case ev.To == "answered":
		return accessGrantTransition(q, id, "declined")
	case strings.Contains(string(ev.Withdrawal), "scope changed"):
		return nil
	default:
		return accessGrantTransition(q, id, "withdrawn")
	}
}

// accessQueue moves grant id to state (when given) and queues the provisioner's work op for it.
func accessQueue(q *Request, id, state, work string) error {
	if state != "" {
		if err := accessGrantTransition(q, id, state); err != nil {
			return err
		}
	}
	if err := q.db().AccessWorkPut(q.ctx(), db.AccessWorkPutParams{GrantID: id, Op: work}); err != nil {
		return err
	}
	if err := kitSchedule(q, "access-work", id, time.Now()); err != nil {
		return err
	}
	return kitNotify(q, "access-work")
}

func accessGrantGet(q *Request, id string) (accessGrant, string, error) {
	r, err := q.db().AccessGrantGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accessGrant{}, "", fail(404, "Unknown grant")
	}
	if err != nil {
		return accessGrant{}, "", err
	}
	g := accessGrantOf(r)
	s, err := accessServerGet(q, g.ServerID)
	if err != nil || s == nil {
		return g, "", err
	}
	return g, deref(s.Via), nil
}

// accessGrantCheck: a ready grant is probed again; a failed one is provisioned again.
func accessGrantCheck(q *Request, r *contract.AccessGrantCheckRequest) (contract.AccessGrantCheckReply, error) {
	g, via, err := accessGrantGet(q, r.Grant)
	if err != nil {
		return contract.AccessGrantCheckReply{}, err
	}
	switch g.State {
	case "ready":
		if g.Kind == "postgres" && strings.HasPrefix(accessPGTables(g.Scope), "*") {
			// Every table "that exists at provisioning": provisioning again reaches the tables added since. The grant
			// stays ready meanwhile, so its connection keeps serving; the outcome moves it to ready or failed.
			err = accessQueue(q, g.ID, "", "provision")
			break
		}
		err = accessQueue(q, g.ID, "", "probe")
	case "failed":
		err = accessQueue(q, g.ID, "provisioning", "provision")
		g.State = "provisioning"
	default:
		err = fail(409, "Grant "+g.ID+" is "+g.State+": only a ready or failed grant is checked")
	}
	return accessGrantView(g, via), err
}

// accessGrantRevoke: an asked grant is withdrawn with its card; a provisioned one is revoked on the server.
func accessGrantRevoke(q *Request, r *contract.AccessGrantRevokeRequest) (contract.AccessGrantRevokeReply, error) {
	g, via, err := accessGrantGet(q, r.Grant)
	if err != nil {
		return contract.AccessGrantRevokeReply{}, err
	}
	switch g.State {
	case "asked":
		if g.QuestionID != nil {
			err = questionsWithdraw(q, []string{*g.QuestionID})
		}
		if err == nil {
			err = accessGrantTransition(q, g.ID, "withdrawn")
		}
		g.State = "withdrawn"
	case "provisioning", "ready", "failed":
		err = accessQueue(q, g.ID, "revoking", "revoke")
		g.State = "revoking"
	case "revoking": // a revoke that failed runs again
		err = accessQueue(q, g.ID, "", "revoke")
	default:
		err = fail(409, "Grant "+g.ID+" is "+g.State)
	}
	return accessGrantView(g, via), err
}

// accessGrantPeople adds and removes people on a database grant (owner): only the listed people's outside agents see
// and use a write grant; a read grant with nobody listed serves everyone on the project roster. Each change is an audit
// row on the grant (its project's history) and republishes the gateway snapshot, so the hub and the gateway follow at
// once.
func accessGrantPeople(q *Request, r *contract.AccessGrantPeopleRequest) (contract.AccessGrantPeopleReply, error) {
	g, via, err := accessGrantGet(q, r.Grant)
	if err != nil {
		return contract.AccessGrantPeopleReply{}, err
	}
	view := accessGrantView(g, via)
	switch g.State {
	case "declined", "withdrawn", "revoking", "revoked":
		return view, fail(409, "Grant "+g.ID+" is "+g.State)
	}
	add, err := accessPeopleCheck(q, g.ProjectID, r.Add)
	if err != nil {
		return view, err
	}
	addGroups, err := groupIDs(q, r.AddGroups)
	if err != nil {
		return view, err
	}
	if len(add)+len(addGroups)+len(r.Remove)+len(r.RemoveGroups) == 0 {
		return view, fail(400, "Choose people or groups to add or remove")
	}
	remove := make([]string, 0, len(r.Remove))
	for _, email := range r.Remove {
		remove = append(remove, strings.ToLower(strings.TrimSpace(email)))
	}
	people := principalChanges(g.People, remove, add)
	groups := principalChanges(g.Groups, r.RemoveGroups, addGroups)
	if len(people) > 50 {
		return view, fail(400, "At most 50 people on a grant")
	}
	if len(people)+len(groups) == 0 && len(g.People)+len(g.Groups) != 0 && (g.Level == "read" || g.Kind == "files") {
		return view, fail(409, "Removing the last assignment would open the grant to the whole project roster; revoke the grant instead")
	}
	for _, change := range []struct {
		field      string
		prev, next []string
	}{{"people", g.People, people}, {"groups", g.Groups, groups}} {
		if slices.Equal(change.prev, change.next) {
			continue
		}
		next := append([]string{}, change.next...)
		if err := q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: change.field, Value: jsonBytes(next)}); err != nil {
			return view, err
		}
		if err := audit(q, "access-grant:"+g.ID, change.field, append([]string{}, change.prev...), next, auditExtra{ProjectID: &g.ProjectID}); err != nil {
			return view, err
		}
		publish(q)
	}
	g.People, g.Groups = people, groups
	return accessGrantAudience(q, g, via)
}
