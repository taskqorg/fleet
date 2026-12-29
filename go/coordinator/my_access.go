package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func projectMembershipSource(p *Person, project string) contract.GrantAccessSource {
	source := audienceSource(p, nil, p.GroupProjects[project])
	source.Direct = fullAccess(p) || slices.Contains(p.DirectProjects, project) || hasAllProjects(p) ||
		isManagedMachinePrincipal(p) && mayAccessProjectID(p, project)
	return source
}

func grantAccessSource(g accessGrant, p *Person) contract.GrantAccessSource {
	if !mayAccessProjectID(p, g.ProjectID) {
		return contract.GrantAccessSource{Groups: []contract.PersonGroupSummary{}}
	}
	source := audienceSource(p, g.People, g.Groups)
	source.Project = len(g.People)+len(g.Groups) == 0 && grantUsesProjectAudience(g)
	return source
}

func accessGrantAudience(q *Request, g accessGrant, via string) (contract.AccessGrantView, error) {
	return accessGrantAudienceOf(q, g, via, nil)
}

// accessGrantAudienceOf: accessGrantAudience that also keeps each effective person it resolved in resolved (when not nil),
// so the owner's access table checks hub serving without resolving anyone again.
func accessGrantAudienceOf(q *Request, g accessGrant, via string, resolved map[string]*Person) (contract.AccessGrantView, error) {
	view := accessGrantView(g, via)
	asked := "access-grant:" + g.ID
	names, err := outsideActs(q, nil, []string{asked}, &g.AskedBy)
	if err != nil {
		return view, err
	}
	view.AskedBy = *personOr(&g.AskedBy, names, asked+" asked")
	source := grantAccessSource(g, q.person)
	view.Source = &source
	if view.Audience, err = groupSummaries(q, g.Groups); err != nil {
		return view, err
	}
	if !fullAccess(q.person) || len(g.People)+len(g.Groups) == 0 {
		return view, nil
	}
	emails := slices.Clone(g.People)
	for _, group := range view.Audience {
		rows, err := q.db().PersonGroupMembers(q.ctx(), group.Id)
		if err != nil {
			return view, err
		}
		for _, row := range rows {
			if !slices.Contains(emails, row.Email) {
				emails = append(emails, row.Email)
			}
		}
	}
	slices.Sort(emails)
	for _, email := range emails {
		if q.peopleSnapshot().person(email) == nil {
			continue
		}
		p, err := resolveAccessTx(q.ctx(), q.tx, email)
		if err != nil {
			return view, err
		}
		source := grantAccessSource(g, p)
		if hasNamedSource(source) {
			view.Effective = append(view.Effective, contract.GrantEffectivePerson{Email: email, Name: p.Name, Source: source})
			if resolved != nil {
				resolved[email] = p
			}
		}
	}
	return view, nil
}

// runSitesServed adds to served the live site grants the runs p directs use, also where outsideAgents is off: what a
// caller in Fleet itself reads, beside what the hub serves.
func runSitesServed(q *Request, p *Person, rows []db.AccessGrantListRow, served map[string]bool) error {
	conns, err := siteTargetConns(q)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if g := accessGrantOf(db.AccessGrantGetRow(row)); g.Kind == "site" && accessGrantLive(g) && mayAccessProjectID(p, g.ProjectID) &&
			len(hubSiteGrants(p, []accessGrant{g}, conns)) == 1 {
			served[g.ID] = true
		}
	}
	return nil
}

func myAccess(q *Request, r *contract.MyAccessRequest) (contract.MyAccessReply, error) {
	return myAccessFor(q, q.person, deref(r.ProjectId), nil)
}

func myAccessFor(q *Request, p *Person, project string, outsideProjects []agentHubProject) (contract.MyAccessReply, error) {
	out := contract.MyAccessReply{Projects: []contract.MyAccessProject{}}
	if p == nil {
		return out, fail(403, "Person required")
	}
	out.Person = contract.GroupPerson{Email: p.Email, Name: p.Name}
	if project != "" {
		if _, err := projectContext(q, project); err != nil {
			return out, err
		}
	}
	heads, err := headTexts(q, "project")
	if err != nil {
		return out, err
	}
	rows, err := q.db().AccessGrantList(q.ctx(), project)
	if err != nil {
		return out, err
	}
	outside := outsideProjects != nil
	offered := map[string][]string{}
	served := map[string]bool{} // the YouTrack and site grants the hub serves (agentHubAllowedProjects)
	if !outside && slices.ContainsFunc(rows, func(row db.AccessGrantListRow) bool { return row.Kind == "youtrack" || row.Kind == "site" }) {
		outsideProjects, err = agentHubAllowedProjects(q, p)
		if err != nil {
			return out, err
		}
		if err := runSitesServed(q, p, rows, served); err != nil {
			return out, err
		}
	}

	for _, project := range outsideProjects {
		offered[project.ID] = project.readable()
		for _, c := range project.Connections {
			offered[project.ID] = append(offered[project.ID], c.Name)
		}
		for _, grant := range project.Servers {
			offered[project.ID] = append(offered[project.ID], grant.Connection)
		}
		for _, grant := range project.Youtrack {
			served[grant.ID] = true
		}
		for _, grant := range project.Sites {
			served[grant.ID] = true
		}
	}
	grants := map[string][]contract.MyAccessGrant{}
	calls, err := accessTableCalls(q, project)
	if err != nil {
		return out, err
	}
	out.Table = []contract.AccessTableRow{}
	for _, row := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(row))
		if g.State != "ready" || g.ExpiresAt != nil && g.ExpiresAt.UnixMilli() <= nowMs() {
			continue
		}
		connection := g.connection()
		if g.Kind == "youtrack" || g.Kind == "site" {
			if !served[g.ID] {
				continue
			}
			connection = new(youtrackConnection)
			if g.Kind == "site" {
				connection = g.Scope.Target
			}
		} else if outside && !slices.Contains(offered[g.ProjectID], deref(connection)) {
			continue
		}
		source := grantAccessSource(g, p)
		if source.Project || hasNamedSource(source) {
			grants[g.ProjectID] = append(grants[g.ProjectID], contract.MyAccessGrant{Id: g.ID, Kind: contract.AccessKind(g.Kind),
				Level: contract.AccessLevel(g.Level), Scope: g.Scope, Source: source, Connection: connection, ExpiresAt: g.expiryMs()})
			out.Table = append(out.Table, accessTableRow(g, p.Email, calls))
		}
	}
	for _, h := range heads {
		_, offeredOutside := offered[h.id]
		if (project != "" && h.id != project) || !mayAccessProjectID(p, h.id) || outside && !offeredOutside {
			continue
		}
		out.Projects = append(out.Projects, contract.MyAccessProject{Id: h.id, Name: firstString(projectSettingsOf(q, h.id).text("name"), h.id),
			Membership: projectMembershipSource(p, h.id), Grants: append([]contract.MyAccessGrant{}, grants[h.id]...)})
	}
	out.Connectors, err = connectorAudiences(q, p, project, false)
	return out, err
}

func connectorAudiences(q *Request, p *Person, project string, manage bool) ([]contract.ConnectorGrantView, error) {
	if p == nil {
		return nil, nil
	}
	// Connection definitions may be held by another person. Project and
	// audience checks below authorize only the grant metadata returned here.
	connections, err := unscoped(q, func() ([]apiConnection, error) { return apiConnectionAll(q) })
	if err != nil {
		return nil, err
	}
	var projectGroups []string
	if manage && project != "" {
		projectGroups, err = q.db().ProjectPersonGroups(q.ctx(), project)
		if err != nil {
			return nil, err
		}
	}
	out := []contract.ConnectorGrantView{}
	for _, c := range connections {
		if isAccessProvider(c.Provider) || c.Provider == contract.ProjectHTTPProvider ||
			!coordinatorOnlyAllowed(c.Name, mintRun{}) || len(c.Access.People)+len(c.Access.groupIDs()) == 0 {
			continue
		}
		if c.ProjectID != nil && (!mayAccessProjectID(p, *c.ProjectID) || project != "" && project != *c.ProjectID) {
			continue
		}
		source := audienceSource(p, c.Access.People, c.Access.groupIDs())
		source.Project = project != "" && mayAccessProjectID(p, project) &&
			(slices.Contains(c.Access.Projects, project) || slices.Contains(c.Access.Projects, "*"))
		if !manage && (c.Intake != "all" || !(hasNamedSource(source) || source.Project)) {
			continue
		}
		assignedToProjectGroup := slices.ContainsFunc(c.Access.groupIDs(), func(id string) bool {
			return slices.Contains(projectGroups, id)
		})
		if manage && project != "" && !assignedToProjectGroup && !hasNamedSource(source) && !source.Project && deref(c.ProjectID) != project {
			continue
		}
		view := contract.ConnectorGrantView{Name: c.Name, Provider: c.Provider, Source: source}
		if manage {
			view.People = c.Access.People
			view.Groups, err = groupSummaries(q, c.Access.groupIDs())
			if err != nil {
				return nil, err
			}
		}
		out = append(out, view)
	}
	return out, nil
}

// accessGrantCallTouch keeps the person's last call on the grant an outside-agent hub call used (access_grant_call):
// the access table's last call. A database or server call names its connection, whose serving grant it used; a call refused
// before it resolved a grant records none.
func accessGrantCallTouch(q *Request, tool string, out hubToolOutcome, person string, at int64, state string) error {
	id := out.grantID
	if id == "" && (tool == "sql_schema" || tool == "sql_query" || tool == "sql_execute" || tool == hubConnectionCall) && out.connection != "" && out.connection != "agent-hub" {
		g, err := accessGrantServing(q, out.connection)
		if err != nil || g == nil {
			return err
		}
		id = g.ID
	}
	if id == "" || out.projectID == nil {
		return nil
	}
	return q.db().AccessGrantCallTouch(q.ctx(), db.AccessGrantCallTouchParams{GrantID: id, Person: person, ProjectID: *out.projectID,
		At: time.UnixMilli(at), Outcome: state, CallID: out.callID})
}

// accessScopeText: a grant's scope in words for the access table: the site target and its operations, the YouTrack
// projects, the paths, or the database and its tables.
func accessScopeText(g accessGrant) string {
	s := g.Scope
	switch g.Kind {
	case "site":
		return deref(s.Target) + ": " + strings.Join(s.Operations, ", ")
	case "youtrack":
		return "YouTrack " + youtrackScopeText(s)
	case "files":
		return strings.Join(s.Paths, ", ")
	case "server":
		return g.ServerID + ": " + strings.Join(s.Services, ", ")
	}
	text := deref(s.Database) + ": " + strings.Join(s.Tables, ", ")
	if len(s.Tables) == 1 && s.Tables[0] == "*" {
		text = deref(s.Database) + ": every table"
		if len(s.Exclude) > 0 {
			text += " except " + strings.Join(s.Exclude, ", ")
		}
	}
	return text
}

// hubServing: what the agent hub needs, besides the person, to serve one project's YouTrack and site grants
// (agentHubAllowedProjects), read once per project for the owner's access table.
type hubServing struct {
	allowed  bool                     // the project lets outside agents in
	conns    map[string]apiConnection // site targets by name
	youtrack map[string]bool          // YouTrack grants bound to an active binding at a level the connection allows
}

func newHubServing(q *Request, project string, grants []accessGrant) (*hubServing, error) {
	h := &hubServing{conns: map[string]apiConnection{}, youtrack: map[string]bool{}}
	heads, err := headTextsOf(q, "project", project)
	if err != nil || len(heads) == 0 {
		return h, err
	}
	h.allowed = outsideAgentsAllowed(rawObject(recOf(recOf(json.RawMessage(heads[0].text))["settings"])))
	var youtrack []accessGrant
	site := false
	for _, g := range grants {
		if g.Kind == "youtrack" {
			youtrack = append(youtrack, g)
		}
		site = site || g.Kind == "site"
	}
	bound, err := hubYoutrackGrants(q, nil, project, youtrack)
	if err != nil {
		return h, err
	}
	for _, g := range bound {
		h.youtrack[g.ID] = true
	}
	if site {
		if h.conns, err = siteTargetConns(q); err != nil {
			return h, err
		}
	}
	return h, nil
}

// serves: whether the live grant g serves p now: a YouTrack grant as agentHubAllowedProjects decides it; a site grant
// also when the project keeps outside agents out, because the runs p directs use it (projectSiteGrants).
func (h *hubServing) serves(g accessGrant, p *Person) bool {
	if p == nil || !mayAccessProjectID(p, g.ProjectID) {
		return false
	}
	if g.Kind == "site" {
		return len(hubSiteGrants(p, []accessGrant{g}, h.conns)) == 1
	}
	return h.allowed && h.youtrack[g.ID] && grantAudienceAllows(g, p)
}

// accessGrantLive: a grant that serves now: ready and not past its expiry.
func accessGrantLive(g accessGrant) bool {
	return g.State == "ready" && (g.ExpiresAt == nil || g.ExpiresAt.After(time.Now()))
}

// accessTableCalls: the last call of each person on each grant of project (every project when empty).
func accessTableCalls(q *Request, project string) (map[[2]string]db.AccessGrantCallsRow, error) {
	rows, err := q.db().AccessGrantCalls(q.ctx(), project)
	out := map[[2]string]db.AccessGrantCallsRow{}
	for _, r := range rows {
		out[[2]string{r.GrantID, r.Person}] = r
	}
	return out, err
}

// accessTableRow: one row of the access table: person, project, kind, level, scope and the person's last call.
func accessTableRow(g accessGrant, person string, calls map[[2]string]db.AccessGrantCallsRow) contract.AccessTableRow {
	row := contract.AccessTableRow{Person: person, ProjectId: g.ProjectID, GrantId: g.ID, Kind: contract.AccessKind(g.Kind),
		Level: contract.AccessLevel(g.Level), Scope: accessScopeText(g), ExpiresAt: g.expiryMs()}
	if c, ok := calls[[2]string{g.ID, person}]; ok {
		row.LastCallAt, row.LastCallOutcome = new(c.At.UnixMilli()), new(c.Outcome)
	}
	return row
}

// accessProjectRoster: the access table's person for a read grant that names nobody: everyone on the project roster.
const accessProjectRoster = "project roster"
