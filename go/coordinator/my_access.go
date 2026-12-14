package main

import (
	"slices"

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
	view := accessGrantView(g, via)
	source := grantAccessSource(g, q.person)
	view.Source = &source
	var err error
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
		}
	}
	return view, nil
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
	youtrack := map[string]bool{}
	if !outside && slices.ContainsFunc(rows, func(row db.AccessGrantListRow) bool { return row.Kind == "youtrack" }) {
		outsideProjects, err = agentHubAllowedProjects(q, p)
		if err != nil {
			return out, err
		}
	}

	for _, project := range outsideProjects {
		offered[project.ID] = project.readable()
		for _, grant := range project.Youtrack {
			youtrack[grant.ID] = true
		}
	}
	grants := map[string][]contract.MyAccessGrant{}
	for _, row := range rows {
		g := accessGrantOf(db.AccessGrantGetRow(row))
		if g.State != "ready" || g.ExpiresAt != nil && g.ExpiresAt.UnixMilli() <= nowMs() {
			continue
		}
		connection := g.connection()
		if g.Kind == "youtrack" {
			if !youtrack[g.ID] {
				continue
			}
			connection = new(youtrackConnection)
		} else if outside && !slices.Contains(offered[g.ProjectID], deref(connection)) {
			continue
		}
		source := grantAccessSource(g, p)
		if source.Project || hasNamedSource(source) {
			grants[g.ProjectID] = append(grants[g.ProjectID], contract.MyAccessGrant{Id: g.ID, Kind: contract.AccessKind(g.Kind),
				Level: contract.AccessLevel(g.Level), Scope: g.Scope, Source: source, Connection: connection})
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
