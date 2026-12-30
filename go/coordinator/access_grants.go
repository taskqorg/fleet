// Project resource access (docs/designs/fleet-project-access.md): access servers, grants, their approval card and the
// operations people and agents share. The provisioner's work is the access-work queue (access_work.go); its SSH side
// is access_ssh.go; grant states are access_states.go.
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"fleet/contract"
	"fleet/coordinator/db"
)

const accessGrantPeopleOp = "access_grant_people"

func init() {
	op("access_server_add", accessServerAdd)
	op("access_server_check", accessServerCheck)
	op("access_grants", accessGrants)
	op("access_grant_ask", signedGrant(accessGrantAsk))
	op("access_grant_check", signedGrant(accessGrantCheck))
	op("access_grant_revoke", signedGrant(accessGrantRevoke))
	op(accessGrantPeopleOp, signedGrant(accessGrantPeople))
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
	Scope             contract.AccessScope        `json:"scope"`
	Reason            string                      `json:"reason"`
	People            []string                    `json:"people,omitempty"`
	Groups            []string                    `json:"groups,omitempty"`
	Probe             *contract.AccessCheckResult `json:"probe,omitempty"`
	Error             string                      `json:"error,omitempty"`
	YoutrackBinding   string                      `json:"youtrackBinding,omitempty"`
	YoutrackProjectID string                      `json:"youtrackProjectId,omitempty"`
	// YoutrackProjects: the projects of scope.youtrackProjects with their immutable IDs, resolved once after approval.
	YoutrackProjects []youtrackGrantProject `json:"youtrackProjects,omitempty"`
	// SiteKey marks the grant of a declared browser target: the hash of the settings the owner approved. It names no
	// people and no operations, so site_call never serves it.
	SiteKey string `json:"siteKey,omitempty"`
	// GivenTables: the tables of a PostgreSQL grant on "*" as Fleet gave them; a named list is its own record.
	GivenTables *accessGivenTables `json:"givenTables,omitempty"`
	// Moved: the address the server had, while the grant has not been given on the new one.
	Moved string `json:"moved,omitempty"`
}

// accessGivenTables: recorded when the rights are given, or by the first check of a grant that had no list.
type accessGivenTables struct {
	At     int64    `json:"at"`
	Tables []string `json:"tables"`
}

// accessServerPayload: access_server.payload.
type accessServerPayload struct {
	Checked             *contract.AccessCheckResult `json:"checked,omitempty"`
	LastObservedVersion string                      `json:"lastObservedVersion,omitempty"`
	FormerAddress       string                      `json:"formerAddress,omitempty"`
}

// accessGrant: one grant row as the code reads it.
type accessGrant struct {
	db.AccessGrantGetRow
	accessGrantPayload
}

// expiryMs: when the grant ends, Unix ms; nil without an expiry.
func (g accessGrant) expiryMs() *int64 {
	if g.ExpiresAt == nil {
		return nil
	}
	return new(g.ExpiresAt.UnixMilli())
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
// access), =name (read only), %name:col:...:!col (by column: UPDATE on the plain columns, no SELECT on the ! ones).
func accessPGTables(scope contract.AccessScope) string {
	if len(scope.Tables) == 1 && scope.Tables[0] == "*" {
		out := "*"
		for _, t := range scope.Exclude {
			out += ",-" + t
		}
		for _, t := range scope.ReadOnly {
			out += ",=" + t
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

// accessPGRules: the deny-list rules of a postgres scope in words, for the card and access_grants.
func accessPGRules(s contract.AccessScope) []string {
	var out []string
	if len(s.ReadOnly) > 0 {
		out = append(out, "read only (SELECT) on "+strings.Join(s.ReadOnly, ", "))
	}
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
	if g.SiteKey != "" {
		return []string{g.Reason, "Runs of this project open the site while this grant is ready. Revoke it to stop them: new passes stop at once, a pass already handed out ends within 24 hours."}
	}
	if g.Kind == "site" {
		return siteRecipe(g)
	}
	if g.Kind == "server" {
		return serverRecipe(g)
	}
	if g.Kind == "youtrack" {
		steps := []string{"YouTrack " + youtrackScopeText(g.Scope)}
		if len(g.Scope.YoutrackProjects) > 0 {
			steps = append(steps, "Only issues of these YouTrack projects; Fleet refuses every other one")
		} else if g.Level != "read" {
			steps = append(steps, "Fleet verifies the project-scoped comment app and attaches it if needed")
		}
		if len(g.People) > 0 {
			steps = append(steps, "People: "+strings.Join(g.People, ", "))
		}
		return steps
	}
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
			out = append(out, "Writes: sql_execute through Fleet Hub only, one INSERT, UPDATE, DELETE or SELECT per call, committed; DDL, roles, settings and COPY refused; every statement recorded with the person")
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
	if g.Level == "read" {
		probe += ", writing is refused"
	} else if g.Kind == "postgres" {
		probe += ", an empty write works, read-only tables and hidden columns are refused"
	}
	return append(out, probe, "Credentials stay on PDS18 (fleet secrets); only fingerprints are stored")
}

// signedGrant: an operation whose reply is one grant, which names who asked for it by signature.
func signedGrant[R any](f func(*Request, *R) (contract.AccessGrantView, error)) func(*Request, *R) (contract.AccessGrantView, error) {
	return func(q *Request, r *R) (contract.AccessGrantView, error) {
		view, err := f(q, r)
		if err == nil {
			err = signGrants(q, map[string]*string{view.Id: &view.AskedBy})
		}
		return view, err
	}
}

// signGrants puts the signature of who asked in place of each stored name, by the grant's id: one read for all of them.
func signGrants(q *Request, askedBy map[string]*string) error {
	var subjects []string
	for id := range askedBy {
		subjects = append(subjects, "access-grant:"+id)
	}
	names, err := outsideActs(q, nil, subjects, slices.Collect(maps.Values(askedBy))...)
	for id, by := range askedBy {
		*by = *personOr(by, names, "access-grant:"+id+" asked")
	}
	return err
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
	if g.Kind == "youtrack" {
		v.User = ""
		if g.State == "ready" {
			v.Connection = new(youtrackConnection)
		}
	} else if g.SiteKey != "" {
		v.User = ""
	} else if g.Kind == "site" {
		v.User, v.Connection = "", g.Scope.Target
	} else if g.Kind == "server" {
		v.User, v.Connection = serverCommandsUser, g.connection()
	} else {
		v.Connection = g.connection()
	}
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
	v := contract.AccessServerView{Id: s.ID, Address: s.Address, Via: s.Via, HostKey: s.HostKey, Checked: s.Checked, FormerAddress: optStr(s.FormerAddress)}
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
	if !accessServerID.MatchString(r.Id) || !accessAddress.MatchString(r.Address) || (r.Via != nil && (*r.Via == r.Id || !accessServerID.MatchString(*r.Via))) {
		return no, fail(400, "Expected id (a lowercase name), address (host or host:port) and an optional via (another server id)")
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
	if old == nil && valueOr(r.Moved) {
		return no, fail(404, "Unknown access server "+r.Id)
	}
	if old != nil && !valueOr(r.Moved) && (old.Address != r.Address || deref(old.Via) != deref(r.Via)) {
		return no, fail(409, "Server "+r.Id+" exists with address "+old.Address+": pass moved: true when it has moved")
	}
	signer, err := accessKey("provisioner")
	if err != nil {
		return no, err
	}
	body, _ := accessPublic(signer)
	ctx, cancel := context.WithTimeout(q.ctx(), accessCallBudget)
	defer cancel()
	learned, err := accessLearnKey(ctx, r.Id, r.Address, via, signer)
	if err != nil {
		return no, fail(409, err.Error())
	}
	var out contract.AccessServerView
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		cur, err := accessServerGet(q, r.Id)
		if err != nil {
			return err
		}
		to := accessSpot{Address: r.Address, Via: deref(r.Via), HostKey: learned}
		switch {
		case cur != nil && valueOr(r.Moved) && cur.spot() != to:
			err = accessMoveTo(q, cur, to)
		case cur != nil && deref(cur.HostKey) != learned:
			return fail(409, fmt.Sprintf("Server %s presents host key %s, pinned %s: pass moved: true when it has moved", r.Id, accessKeyFingerprint(learned), accessKeyFingerprint(deref(cur.HostKey))))
		case cur == nil:
			if err := q.db().AccessServerInsert(q.ctx(), db.AccessServerInsertParams{ID: r.Id, Address: r.Address, Via: r.Via, HostKey: &learned}); err != nil {
				return err
			}
			err = audit(q, "access-server:"+r.Id, "hostKey", nil, accessKeyFingerprint(learned), auditExtra{Note: r.Address})
		}
		if err != nil {
			return err
		}
		if cur, err = accessServerGet(q, r.Id); err != nil {
			return err
		}
		out = cur.view()
		if cur.needsEnroll() {
			out.Enroll = new(accessEnrollCommand(body))
		}
		return nil
	})
	return out, err
}

// accessLearnKey: the host key presented at address. Behind jump server via, signer's key is first allowed to reach the
// address there, beside what it reaches already, so nothing is taken from live access before an approval.
func accessLearnKey(ctx context.Context, id, address string, via *accessServer, signer ssh.Signer) (string, error) {
	hops := []accessHop{{ID: id, Address: address}}
	if via != nil {
		c, err := accessDial(ctx, []accessHop{via.hop()}, "root", signer, nil)
		if err != nil {
			return "", err
		}
		run := func(args []string, stdin string) (string, error) { return accessRun(c, args, stdin) }
		body, _ := accessPublic(signer)
		// The script is brought up to date first: an older jump-allow replaces the address instead of adding it.
		check, err := accessCheckProvision(fleetProvisionScript, run)
		if n, _ := strconv.Atoi(check.observedVersion); err == nil && n < fleetProvisionFirstSelfUpdate {
			err = errors.New("its fleet-provision cannot update itself: run its enroll command again")
		}
		if err == nil {
			_, err = run([]string{"jump-allow", "provisioner@" + id, body, accessHostPort(address)}, "")
		}
		c.Close()
		if err != nil {
			return "", fmt.Errorf("On %s: %w", via.ID, err)
		}
		hops = []accessHop{via.hop(), hops[0]}
	}
	var learned string
	if _, err := accessDial(ctx, hops, "root", signer, &learned); !errors.Is(err, errHostKeyLearned) {
		if err == nil {
			err = errors.New("no host key presented")
		}
		return "", fmt.Errorf("Could not learn the host key of %s: %w", id, err)
	}
	return learned, nil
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
		if now, _, err := accessHops(q, r.Id); err != nil || !slices.Equal(now, hops) {
			return cmp.Or(err, fail(409, "Server "+r.Id+" moved while it was checked: check it again")) // never enroll on another way's answer
		}
		if err := q.db().AccessServerChecked(q.ctx(), db.AccessServerCheckedParams{
			ID: r.Id, Checked: jsonBytes(res), ObservedVersion: observedVersion, Ok: res.Ok,
		}); err != nil {
			return err
		}
		if res.Ok {
			if err := accessRegive(q, r.Id); err != nil {
				return err
			}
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

// accessOwnerRead: who reads connection details (the design's "Who reads connection details"): a full-access caller
// in Fleet itself. An outside agent connection never does, whoever its person is.
func accessOwnerRead(q *Request) bool {
	return fullAccess(q.person) && q.hubProject == "" && q.hubFleet == nil
}

// accessGrantUsable: g is one the non-owner caller may use: in its audience, not revoked, not expired, and offered by
// the caller's transport (an outside agent connection has the files grants the project's outsideConnections names).
func accessGrantUsable(q *Request, g accessGrant) bool {
	if g.State == "revoked" || g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
		return false
	}
	if g.Kind == "files" && (q.hubProject != "" || q.hubFleet != nil) {
		if whole, err := grantCoversProject(q, g); err != nil || !whole ||
			!slices.Contains(outsideConnections(projectSettingsOf(q, g.ProjectID)), deref(g.connection())) {
			return false
		}
	}
	source := grantAccessSource(g, q.person)
	return source.Project || hasNamedSource(source)
}

// accessGrantShort: g as everyone but accessOwnerRead reads it: kind, level, scope, state, expiry, connection and
// whether the last probe passed.
func accessGrantShort(g accessGrant, source contract.GrantAccessSource) contract.AccessGrantRead {
	v := contract.AccessGrantRead{Id: g.ID, ProjectId: g.ProjectID, Server: g.ServerID, Kind: contract.AccessKind(g.Kind), Level: contract.AccessLevel(g.Level),
		State: contract.AccessGrantState(g.State), RequestId: g.RequestID, Scope: g.Scope, CreatedAt: g.CreatedAt.UnixMilli(), Source: &source, Redacted: new(true)}
	if g.Kind == "youtrack" {
		if g.State == "ready" {
			v.Connection = new(youtrackConnection)
		}
	} else if g.Kind == "site" {
		v.Connection = g.Scope.Target
	} else {
		v.Connection = g.connection()
	}
	v.ExpiresAt = g.expiryMs()
	if g.Probe != nil {
		v.Probe = &contract.AccessCheckResult{At: g.Probe.At, Ok: g.Probe.Ok}
	}
	return v
}

// accessAsRead: the full view v in the access_grants reply type (same JSON, fields optional there).
func accessAsRead[R any](v any) (r R, err error) {
	return r, json.Unmarshal(jsonBytes(v), &r)
}

func accessGrants(q *Request, r *contract.AccessGrantsRequest) (contract.AccessGrantsReply, error) {
	out := contract.AccessGrantsReply{Servers: []contract.AccessServerRead{}, Grants: []contract.AccessGrantRead{}}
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
	for _, s := range servers {
		via[s.ID] = deref(s.Via)
	}
	rows, err := q.db().AccessGrantList(q.ctx(), project)
	if err != nil {
		return out, err
	}
	// Everyone but accessOwnerRead reads only the grants they may use and only those grants' servers.
	owner := accessOwnerRead(q)
	used := map[string]bool{}
	served := map[string]bool{} // the YouTrack and site grants the hub still serves this caller (as my_access reads them)
	if !owner && slices.ContainsFunc(rows, func(row db.AccessGrantListRow) bool { return row.Kind == "youtrack" || row.Kind == "site" }) {
		allowed, err := agentHubAllowedProjects(q, q.person)
		if err != nil {
			return out, err
		}
		if q.hubProject == "" && q.hubFleet == nil {
			if err := runSitesServed(q, q.person, rows, served); err != nil {
				return out, err
			}
		}
		for _, project := range allowed {
			for _, grant := range project.Youtrack {
				served[grant.ID] = true
			}
			for _, grant := range project.Sites {
				served[grant.ID] = true
			}
		}
	}
	calls, err := accessTableCalls(q, project)
	if err != nil {
		return out, err
	}
	out.Table = []contract.AccessTableRow{}
	serving := map[string]*hubServing{} // by project, read once
	var projectGrants map[string][]accessGrant
	askedBy := map[string]*string{}
	for _, r := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(r))
		var view contract.AccessGrantRead
		if owner {
			resolved := map[string]*Person{}
			full, err := accessGrantAudienceOf(q, g, via[g.ServerID], resolved)
			if err == nil {
				view, err = accessAsRead[contract.AccessGrantRead](full)
			}
			if err != nil {
				return out, err
			}
			if view.AskedBy != nil {
				askedBy[g.ID] = view.AskedBy
			}
			if accessGrantLive(g) {
				for _, person := range full.Effective {
					// A YouTrack or site grant's row shows effective access: only people the hub serves it to now
					// (target usable, project access kept, a write grant not served to a viewer), as my_access reads it.
					if g.Kind == "youtrack" || g.Kind == "site" {
						h := serving[g.ProjectID]
						if h == nil {
							if projectGrants == nil {
								projectGrants = map[string][]accessGrant{}
								for _, row := range rows {
									projectGrants[row.ProjectID] = append(projectGrants[row.ProjectID], accessGrantOf(db.AccessGrantGetRow(row)))
								}
							}
							if h, err = newHubServing(q, g.ProjectID, projectGrants[g.ProjectID]); err != nil {
								return out, err
							}
							serving[g.ProjectID] = h
						}
						if !h.serves(g, resolved[person.Email]) {
							continue
						}
					}
					out.Table = append(out.Table, accessTableRow(g, person.Email, calls))
				}
				if len(g.People)+len(g.Groups) == 0 && grantUsesProjectAudience(g) {
					out.Table = append(out.Table, accessTableRow(g, accessProjectRoster, calls))
				}
			}
		} else if accessGrantUsable(q, g) && (g.Kind != "youtrack" && g.Kind != "site" || g.State != "ready" || served[g.ID]) {
			view = accessGrantShort(g, grantAccessSource(g, q.person))
			if accessGrantLive(g) {
				out.Table = append(out.Table, accessTableRow(g, q.person.Email, calls))
			}
		} else {
			continue
		}
		out.Grants = append(out.Grants, view)
		used[g.ServerID] = true
	}
	if err := signGrants(q, askedBy); err != nil {
		return out, err
	}
	enroll := ""
	for _, s := range servers {
		if !owner && !used[s.ID] {
			continue
		}
		v := accessServer{AccessServerGetRow: db.AccessServerGetRow(s)}
		_ = json.Unmarshal(s.Payload, &v.accessServerPayload)
		if !owner {
			sv := contract.AccessServerRead{Id: s.ID, Redacted: new(true)}
			if v.EnrolledAt != nil {
				sv.EnrolledAt = new(v.EnrolledAt.UnixMilli())
			}
			if v.Checked != nil {
				sv.Checked = &contract.AccessCheckResult{At: v.Checked.At, Ok: v.Checked.Ok}
			}
			out.Servers = append(out.Servers, sv)
			continue
		}
		sv, err := accessAsRead[contract.AccessServerRead](v.view())
		if err != nil {
			return out, err
		}
		// A server that needs enrollment shows its public provisioning command to Fleet administrators.
		// The read only loads the provisioner key (access_server_add makes it); without it the read answers without the command.
		if v.needsEnroll() {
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
	}
	out.Connectors, err = connectorAudiences(q, q.person, project, owner)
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
		if s.Database == nil || !accessPGName.MatchString(*s.Database) || len(s.Tables) == 0 || len(s.Tables) > 200 || len(s.Paths) > 0 ||
			len(s.Exclude)+len(s.ReadOnly)+len(s.Columns) > 199 {
			return fail(400, "A postgres scope names database and tables (lowercase table names, or [\"*\"] with optional exclude, readOnly and columns lists)")
		}
		all := len(s.Tables) == 1 && s.Tables[0] == "*"
		if (len(s.Exclude) > 0 || len(s.ReadOnly) > 0 || len(s.Columns) > 0) && !all {
			return fail(400, "exclude, readOnly and columns go with tables [\"*\"] only")
		}
		seen := map[string]bool{}
		named := func(t string) error {
			if !accessPGName.MatchString(t) {
				return fail(400, "Bad table name "+t)
			}
			if seen[t] {
				return fail(400, "Table "+t+" is named twice in exclude, readOnly or columns")
			}
			seen[t] = true
			return nil
		}
		for _, t := range append(append([]string{}, s.Exclude...), s.ReadOnly...) {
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
	case "server":
		return serverScopeCheck(s)
	default:
		return fail(400, "Unknown kind "+kind)
	}
	return nil
}

// accessPGOnly: the scope uses a field only postgres grants take.
func accessPGOnly(s *contract.AccessScope) bool {
	return len(s.ReadOnly) > 0 || len(s.Columns) > 0 || len(s.ActorSettings) > 0 || len(s.DenyFunctions) > 0
}

// accessLevelCheck: rules that only make sense for one level. A read grant has no UPDATE columns, read-only list or
// write settings.
func accessLevelCheck(level string, s contract.AccessScope) error {
	if level == "write" {
		return nil
	}
	if len(s.ReadOnly) > 0 || len(s.ActorSettings) > 0 || len(s.DenyFunctions) > 0 {
		return fail(400, "readOnly, actorSettings and denyFunctions belong to a write grant")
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

// sameExpiry: a re-ask names the expiry the grant has (an approval covers exactly what it named).
func sameExpiry(have *time.Time, asked *int64) bool {
	if have == nil || asked == nil {
		return have == nil && asked == nil
	}
	return have.UnixMilli() == *asked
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
	if len(r.With) > 20 || valueOr(r.Later) && len(r.With) > 0 {
		return no, fail(400, "The with list names at most 20 lines and never goes with later")
	}
	serverID := deref(r.Server)
	payload := accessGrantPayload{Reason: reason}
	if r.Scope != nil {
		payload.Scope = *r.Scope
	}
	if r.Kind != "server" && len(payload.Scope.Services) > 0 {
		return no, fail(400, "services belong to a server grant")
	}
	if r.Kind == "youtrack" {
		if err := bindYoutrackAccessGrant(q, r.ProjectId, serverID, string(r.Level), &payload); err != nil {
			return no, err
		}
	} else if r.Kind == "site" {
		if err := siteScopeCheck(q, r.ProjectId, serverID, string(r.Level), &payload.Scope); err != nil {
			return no, err
		}
	} else {
		if r.Scope == nil || serverID == "" || r.Level == "comment" || payload.Scope.YoutrackProject != nil || payload.Scope.YoutrackProjects != nil || payload.Scope.Target != nil || len(payload.Scope.Operations) > 0 {
			return no, fail(400, "Expected a server, resource scope and read or write level")
		}
		if r.Kind == "server" && r.Level == "write" && serverWholeHost(payload.Scope) {
			return no, fail(400, "A server write grant names its services")
		}
		if err := accessScopeCheck(string(r.Kind), &payload.Scope); err != nil {
			return no, err
		}
		if err := accessLevelCheck(string(r.Level), payload.Scope); err != nil {
			return no, err
		}
	}
	people, err := accessPeopleCheck(q, r.ProjectId, r.People)
	if err != nil {
		return no, err
	}
	groups, err := groupIDs(q, r.Groups)
	if err != nil {
		return no, err
	}
	if r.Kind == "youtrack" && len(people)+len(groups) == 0 {
		return no, fail(400, "Name people or groups for the YouTrack grant")
	}
	if r.Kind == "site" && len(people)+len(groups) == 0 {
		return no, fail(400, "Name people or groups for the site grant")
	}
	if r.Kind == "server" && r.Level == "write" && len(people)+len(groups) == 0 {
		return no, fail(400, "Name the people or groups who may restart and release these services")
	}
	payload.People, payload.Groups = people, groups
	via := ""
	if serverID != "" {
		_, server, err := accessHops(q, serverID)
		if err != nil {
			return no, err
		}
		via = deref(server.Via)
		if r.Kind == "server" && via != "" {
			return no, fail(400, "Server commands reach a server directly; "+serverID+" is behind "+via)
		}
	}
	prev, err := q.db().AccessGrantByRequest(q.ctx(), db.AccessGrantByRequestParams{ProjectID: r.ProjectId, RequestID: r.RequestId})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return no, err
	}
	if err == nil {
		g := accessGrantOf(db.AccessGrantGetRow(prev))
		if q.hubFleet != nil && g.AskedBy != actor(q, "operator") { // an outside agent reads and changes only its person's asks
			return no, fail(409, "Request "+r.RequestId+" is taken: use a new requestId")
		}
		if g.ServerID == serverID && g.Kind == string(r.Kind) && g.Level == string(r.Level) && sameScope(g.Scope, payload.Scope) && g.YoutrackBinding == payload.YoutrackBinding && g.YoutrackProjectID == payload.YoutrackProjectID && sameExpiry(g.ExpiresAt, r.ExpiresAt) {
			if g.State != "asked" || g.QuestionID != nil || valueOr(r.Later) {
				return accessGrantView(g, via), nil
			}
			return accessSendWith(q, r, g, via)
		}
		if g.State != "asked" || g.ServerID != serverID || g.Kind != string(r.Kind) || g.Level != string(r.Level) || !sameExpiry(g.ExpiresAt, r.ExpiresAt) {
			return no, fail(409, "Request "+r.RequestId+" already names grant "+g.ID+" ("+g.State+"): use a new requestId")
		}
		payload.People, payload.Groups = g.People, g.Groups // audience changes through access_grant_people
		g.accessGrantPayload = payload
		if g.QuestionID == nil {
			if err := q.db().AccessGrantSetQuestion(q.ctx(), db.AccessGrantSetQuestionParams{ID: g.ID, Payload: jsonBytes(payload)}); err != nil {
				return no, err
			}
			if valueOr(r.Later) {
				return accessGrantView(g, via), nil
			}
			return accessSendWith(q, r, g, via)
		}
		// A changed scope withdraws the old card and asks again: an approval covers exactly what it named.
		if err := accessOwnCard(q, g); err != nil {
			return no, err
		}
		if err := questionsWithdrawKeep(q, *g.QuestionID); err != nil {
			return no, err
		}
		qid, err := accessSendCard(q, []accessGrant{g})
		if err != nil {
			return no, err
		}
		g.QuestionID = &qid
		return accessGrantView(g, via), nil
	}
	if r.ExpiresAt != nil && *r.ExpiresAt <= nowMs() {
		return no, fail(400, "expiresAt must be in the future")
	}
	g := accessGrant{AccessGrantGetRow: db.AccessGrantGetRow{ID: "grant:" + newID(), ProjectID: r.ProjectId, ServerID: serverID, Kind: string(r.Kind), Level: string(r.Level),
		State: "asked", RequestID: r.RequestId, AskedBy: actor(q, "operator"), CreatedAt: time.Now()}, accessGrantPayload: payload}
	if r.ExpiresAt != nil {
		g.ExpiresAt = new(time.UnixMilli(*r.ExpiresAt))
	}
	if err := accessGrantInsert(q, db.AccessGrantInsertParams{ID: g.ID, ProjectID: g.ProjectID, ServerID: g.ServerID, Kind: g.Kind, Level: g.Level,
		RequestID: g.RequestID, AskedBy: g.AskedBy, Payload: jsonBytes(payload), ExpiresAt: g.ExpiresAt}); err != nil {
		return no, err
	}
	if valueOr(r.Later) {
		return accessGrantView(g, via), nil
	}
	return accessSendWith(q, r, g, via)
}

// accessSendWith asks the card of line g together with the held lines the request names.
func accessSendWith(q *Request, r *contract.AccessGrantAskRequest, g accessGrant, via string) (contract.AccessGrantAskReply, error) {
	var no contract.AccessGrantAskReply
	var lines []accessGrant
	seen := map[string]bool{g.RequestID: true}
	for _, id := range r.With {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := q.db().AccessGrantByRequest(q.ctx(), db.AccessGrantByRequestParams{ProjectID: g.ProjectID, RequestID: id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return no, err
		}
		held := accessGrantOf(db.AccessGrantGetRow(row))
		if err != nil || held.State != "asked" || held.QuestionID != nil || held.AskedBy != actor(q, "operator") {
			return no, fail(409, "The with list names "+id+", which is not a line you stored with later and have not sent")
		}
		lines = append(lines, held)
	}
	qid, err := accessSendCard(q, append(lines, g))
	if err != nil {
		return no, err
	}
	g.QuestionID = &qid
	return accessGrantView(g, via), nil
}

// accessSendCard asks one card for the lines and records it on each of them.
func accessSendCard(q *Request, lines []accessGrant) (string, error) {
	qid, err := accessAskCard(q, lines)
	if err != nil {
		return "", err
	}
	for _, g := range lines {
		if err := q.db().AccessGrantSetQuestion(q.ctx(), db.AccessGrantSetQuestionParams{ID: g.ID, QuestionID: &qid, Payload: jsonBytes(g.accessGrantPayload)}); err != nil {
			return "", err
		}
	}
	return qid, nil
}

// accessCardData: data.access of a card. Grants lists the lines in their numbered order, when there are several.
type accessCardData struct {
	Grant  string   `json:"grant"`
	Grants []string `json:"grants,omitempty"`
}

func accessCardOf(data []byte) accessCardData {
	var d struct {
		Access accessCardData `json:"access"`
	}
	_ = json.Unmarshal(data, &d)
	return d.Access
}

var accessStrike = regexp.MustCompile(`(?i)^\s*approve\s+except\s+(\d+(?:(?:\s*,\s*|\s+and\s+|\s+)\d+)*)\s*\.?\s*$`)

// accessStruck: the line numbers an answer strikes out of a card of n lines; false when it is not such an answer.
func accessStruck(answer string, n int) (map[int]bool, bool) {
	m := accessStrike.FindStringSubmatch(answer)
	if m == nil {
		return nil, false
	}
	struck := map[int]bool{}
	for _, f := range strings.FieldsFunc(m[1], func(c rune) bool { return c < '0' || c > '9' }) {
		i, err := strconv.Atoi(f)
		if err != nil || i < 1 || i > n {
			return nil, false
		}
		struck[i] = true
	}
	return struck, true
}

// accessAnswerCheck: a card of several lines takes only an answer that says what happens to each.
func accessAnswerCheck(data []byte, answer string) error {
	n := len(accessCardOf(data).Grants)
	if n == 0 || answer == approvalYes || answer == approvalNo {
		return nil
	}
	if _, ok := accessStruck(answer, n); !ok {
		return fail(400, "Answer Approve, Not now, or Approve except <line numbers from 1 to "+strconv.Itoa(n)+">")
	}
	return nil
}

// questionsWithdrawKeep withdraws a card without ending its grant (the grant asks again at once).
func questionsWithdrawKeep(q *Request, id string) error {
	_, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: jsonBytes(struct {
		Reason string `json:"reason"`
	}{"scope changed"})})
	return err
}

// accessOwnCard refuses to change an asked line's card when other lines share it: an operation on one grant never ends
// or reissues theirs. Only the card's own answer, or its withdrawal as a whole, does.
func accessOwnCard(q *Request, g accessGrant) error {
	card, err := q.db().TaskQuestion(q.ctx(), *g.QuestionID)
	if err != nil {
		return err
	}
	if len(accessCardOf(card.Data).Grants) > 0 {
		return fail(409, "Grant "+g.ID+" waits on a card with other lines: answer that card and strike this line out. A changed line is asked with a new requestId")
	}
	return nil
}

// accessLine: what one grant gives and where.
func accessLine(g accessGrant, data string) (what, where string) {
	what = fmt.Sprintf("%s access to %s on %s for project %s (%s data): %s", g.Level, g.Kind, g.ServerID, g.ProjectID, data, g.Reason)
	where = g.ServerID
	if g.Kind == "youtrack" {
		where = youtrackScopeText(g.Scope)
		what = fmt.Sprintf("%s YouTrack access to %s for project %s (%s data): %s", g.Level, where, g.ProjectID, data, g.Reason)
	}
	if g.Kind == "site" {
		where = deref(g.Scope.Target)
		what = fmt.Sprintf("%s site access to %s for project %s (%s data): %s", g.Level, where, g.ProjectID, data, g.Reason)
	}
	return what, where
}

// accessLineDetail: the exact recipe of one line, its expiry and groups.
func accessLineDetail(q *Request, g accessGrant) (string, error) {
	via := ""
	if g.ServerID != "" && g.Kind != "youtrack" && g.Kind != "site" {
		s, err := accessServerGet(q, g.ServerID)
		if err != nil {
			return "", err
		}
		if s != nil {
			via = deref(s.Via)
		}
	}
	text := strings.Join(accessRecipe(g, via), "\n")
	if g.ExpiresAt != nil && g.Kind != "site" { // a site recipe names its expiry
		text += "\nExpires: " + g.ExpiresAt.UTC().Format(time.RFC3339)
	}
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
	return text, nil
}

// accessAskCard: the owner's approval card for the lines of one project (action access, owner only): the exact recipes,
// the project's data class and the reasons. An agent's card also shows in its conversation.
func accessAskCard(q *Request, lines []accessGrant) (string, error) {
	g := lines[len(lines)-1]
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
	what, where := accessLine(g, data)
	card := accessCardData{Grant: g.ID}
	detail := ""
	if len(lines) == 1 {
		d, err := accessLineDetail(q, g)
		if err != nil {
			return "", err
		}
		detail = d
	} else {
		card.Grant = lines[0].ID
		what = fmt.Sprintf("%d access lines for project %s (%s data)", len(lines), g.ProjectID, data)
		var places []string
		detail = fmt.Sprintf("Approve gives every line. To strike lines out, type their numbers, for example: Approve except %d", len(lines))
		for i, line := range lines {
			card.Grants = append(card.Grants, line.ID)
			lineWhat, place := accessLine(line, data)
			if !slices.Contains(places, place) {
				places = append(places, place)
			}
			d, err := accessLineDetail(q, line)
			if err != nil {
				return "", err
			}
			detail += fmt.Sprintf("\n\nLine %d: %s\n%s", i+1, lineWhat, d)
		}
		where = strings.Join(places, ", ")
	}
	scope := approvalScope{RequestID: card.Grant, Action: "access", Risk: "radical", What: what, Where: where}
	return accessSendQuestion(q, scope, detail, g.ProjectID, g.AskedBy, "access:"+g.ID, struct {
		Approval approvalScope  `json:"approval"`
		Access   accessCardData `json:"access"`
	}{Approval: scope, Access: card})
}

// accessSendQuestion sends one owner-only approval card; an agent's card also shows in its conversation.
func accessSendQuestion(q *Request, scope approvalScope, detail, project, askedBy, requestID string, data any) (string, error) {
	text := approvalText(scope, approverNames(approvers(q, project, "access"))) + "\n\n" + detail
	ask := questionAsk{Kind: "operator_decision", Text: text, ProjectID: project, AskedBy: new(askedBy), RequestID: new(requestID),
		Options: jsonBytes([]string{approvalYes, approvalNo}), Data: jsonBytes(data)}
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

// accessQuestionEnded: questionTransition's hook. Approve on an access card provisions its grants (but the struck lines
// are declined), Not now declines them, a withdrawal (but a scope change, which asks again) withdraws them.
func accessQuestionEnded(q *Request, questionID string, ev questionEvent) error {
	if ev.To != "answered" && ev.To != "withdrawn" {
		return nil
	}
	if ev.To == "withdrawn" && strings.Contains(string(ev.Withdrawal), "scope changed") {
		return nil
	}
	ids, err := q.db().AccessGrantsByQuestion(q.ctx(), &questionID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return accessMoveEnded(q, questionID, ev)
	}
	struck := map[int]bool{}
	approved := deref(ev.Answer) == approvalYes
	order := map[string]int{}
	if len(ids) > 1 {
		row, err := q.db().TaskQuestion(q.ctx(), questionID)
		if err != nil {
			return err
		}
		lines := accessCardOf(row.Data).Grants
		for i, id := range lines {
			order[id] = i + 1
		}
		if s, ok := accessStruck(deref(ev.Answer), len(lines)); ok {
			struck, approved = s, true
		}
	}
	for _, id := range ids {
		if err := accessLineEnded(q, id, ev, approved && !struck[order[id]]); err != nil {
			return err
		}
	}
	return nil
}

func accessLineEnded(q *Request, id string, ev questionEvent, approved bool) error {
	grant, err := q.db().AccessGrantLockState(q.ctx(), id)
	if err != nil || grant.State != "asked" {
		return err
	}
	switch {
	case ev.To == "answered" && approved:
		if grant.Kind == "site" {
			return accessGrantTransition(q, id, "ready") // nothing to provision: the credential is the target connection's
		}
		if grant.Kind == "youtrack" {
			g, _, err := accessGrantGet(q, id)
			if err != nil {
				return err
			}
			// Approval is never rolled back: a missing precondition leaves the grant waiting (provisioning) with its error.
			if g.Level == "read" && verifyYoutrackGrantBinding(q, g) == nil {
				return accessGrantTransition(q, id, "ready")
			}
		}
		return accessQueue(q, id, "provisioning", "provision")
	case ev.To == "answered":
		return accessGrantTransition(q, id, "declined")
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
	if g.Kind == "youtrack" || g.Kind == "site" {
		return g, "", nil
	}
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
	if q.hubFleet != nil { // an outside agent tests a grant it may use; it gives no right
		if !accessGrantUsable(q, g) {
			return contract.AccessGrantCheckReply{}, fail(404, "Unknown grant")
		}
		if g.State != "ready" || valueOr(r.Provision) {
			return contract.AccessGrantCheckReply{}, fail(403, "An "+strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Label)+" only tests a ready grant; a person gives its rights again in Fleet")
		}
	}
	if g.Kind == "youtrack" && g.State == "ready" {
		return accessGrantView(g, via), verifyYoutrackGrantBinding(q, g)
	}
	if g.SiteKey != "" {
		return accessGrantView(g, via), nil // the hosts check the site by themselves
	}
	if g.Kind == "site" {
		if g.State != "ready" {
			return accessGrantView(g, via), fail(409, "Grant "+g.ID+" is "+g.State+": only a ready grant is checked")
		}
		_, err := siteTarget(q, g.ProjectID, deref(g.Scope.Target))
		return accessGrantView(g, via), err
	}
	switch g.State {
	case "ready":
		// provision gives the rights again (tables added since); the grant stays ready and serves meanwhile.
		op := "probe"
		if valueOr(r.Provision) {
			op = "provision"
		}
		err = accessQueue(q, g.ID, "", op)
	case "failed":
		err = accessQueue(q, g.ID, "provisioning", "provision")
		g.State = "provisioning"
	case "provisioning":
		if g.Kind != "youtrack" {
			return accessGrantView(g, via), fail(409, "Grant "+g.ID+" is provisioning: only a ready or failed grant is checked")
		}
		err = accessQueue(q, g.ID, "", "provision") // waiting on a fixable cause: try now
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
	if (g.Kind == "youtrack" || g.Kind == "site") && (g.State == "provisioning" || g.State == "ready" || g.State == "failed") {
		if err := accessGrantTransition(q, g.ID, "revoking"); err != nil {
			return accessGrantView(g, via), err
		}
		if err := accessGrantTransition(q, g.ID, "revoked"); err != nil {
			return accessGrantView(g, via), err
		}
		g.State = "revoked"
		err = q.db().AccessWorkDelete(q.ctx(), db.AccessWorkDeleteParams{GrantID: g.ID, Op: "provision"})
		return accessGrantView(g, via), err
	}
	switch g.State {
	case "asked":
		if g.QuestionID != nil {
			if err := accessOwnCard(q, g); err != nil {
				return accessGrantView(g, via), err
			}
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

func grantAudienceHubOwner(p *Person) bool {
	return p != nil && p.Owner && !p.machine() && !isManagedMachinePrincipal(p)
}

func grantAudienceHubCall(q *Request) bool {
	return q.hubFleet != nil && q.hubFleet.auth != nil && q.hubFleet.auth.connID != "" && q.hubFleet.auth.run == "" &&
		q.hubProject != "" && q.botHome == "" && personRequests(q) && grantAudienceHubOwner(q.person) &&
		grantAudienceHubOwner(q.peopleSnapshot().person(q.person.Email))
}

func checkHubGrantPeople(q *Request, r *contract.AccessGrantPeopleRequest) error {
	if len(r.AddGroups)+len(r.RemoveGroups) != 0 {
		return closed("change group assignments")
	}
	for _, list := range [][]string{r.Add, r.Remove} {
		for _, login := range list {
			email := strings.ToLower(strings.TrimSpace(login))
			if email == "" {
				continue
			}
			p := q.peopleSnapshot().person(email)
			if p == nil || p.Owner || p.Email == q.person.Email || !p.machine() {
				return closed("change anyone's access except an existing service identity's direct assignment")
			}
		}
	}
	return nil
}

// accessGrantPeople adds and removes people on a resource grant (owner): only the listed people's outside agents see
// and use a write grant; a read grant with nobody listed serves everyone on the project roster. Each change is an audit
// row on the grant (its project's history) and republishes the gateway snapshot, so the hub and the gateway follow at
// once.
func accessGrantPeople(q *Request, r *contract.AccessGrantPeopleRequest) (contract.AccessGrantPeopleReply, error) {
	g, via, err := accessGrantGet(q, r.Grant)
	if err != nil {
		return contract.AccessGrantPeopleReply{}, err
	}
	hub := q.hubFleet != nil
	if hub && g.ProjectID != q.hubProject {
		return contract.AccessGrantPeopleReply{}, fail(404, "Unknown grant")
	}
	view := accessGrantView(g, via)
	switch g.State {
	case "declined", "withdrawn", "revoking", "revoked":
		return view, fail(409, "Grant "+g.ID+" is "+g.State)
	}
	var add []string
	if hub {
		if err := checkHubGrantPeople(q, r); err != nil {
			return view, err
		}
		add, err = unscoped(q, func() ([]string, error) {
			return accessPeopleCheck(q, g.ProjectID, r.Add)
		})
	} else {
		add, err = accessPeopleCheck(q, g.ProjectID, r.Add)
	}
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
	if len(people)+len(groups) == 0 && len(g.People)+len(g.Groups) != 0 && grantUsesProjectAudience(g) {
		return view, fail(409, "Removing the last assignment would open the grant to the whole project roster; revoke the grant instead")
	}
	if hub && len(g.People)+len(g.Groups) == 0 && len(people) > 0 && grantUsesProjectAudience(g) {
		return view, fail(409, "An explicit assignment would replace the whole-project audience")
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
	if hub {
		// The owner's Hub can read back the requested assignments. The full audience stays in the owner view.
		view := accessGrantView(g, via)
		view.People = slices.DeleteFunc(slices.Clone(people), func(email string) bool {
			return !slices.Contains(add, email) && !slices.Contains(remove, email)
		})
		return view, nil
	}
	return accessGrantAudience(q, g, via)
}
