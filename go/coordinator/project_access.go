package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

// resolveAccess never mutates the file projection or borrows the owner's identity.
func (a *App) resolveAccess(ctx context.Context, email string) (*Person, error) {
	s := a.store
	s.authMu.Lock()
	generation := s.authGeneration
	if s.authWrites == 0 {
		if cached := s.authPeople[email]; cached != nil {
			out := copyPerson(cached)
			s.authMu.Unlock()
			return out, nil
		}
	}
	s.authMu.Unlock()
	var out *Person
	err := s.Read(ctx, nil, func(q *Request) error { var err error; out, err = resolveAccessTx(ctx, q.tx, email); return err })
	if err == nil {
		s.authMu.Lock()
		if s.authWrites == 0 && s.authGeneration == generation {
			if len(s.authPeople) >= 1024 {
				s.authPeople = nil
			}
			if s.authPeople == nil {
				s.authPeople = map[string]*Person{}
			}
			s.authPeople[email] = copyPerson(out)
		}
		s.authMu.Unlock()
	}
	return out, err
}
func resolveAccessTx(ctx context.Context, tx pgx.Tx, email string) (*Person, error) {
	return resolveAccessQuery(ctx, tx, email, false)
}

func resolveAccessShareTx(ctx context.Context, tx pgx.Tx, email string) (*Person, error) {
	return resolveAccessQuery(ctx, tx, email, true)
}

// personGrant: one grant of a Person (main.go).
type personGrant = struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

func resolveAccessQuery(ctx context.Context, tx pgx.Tx, email string, share bool) (*Person, error) {
	p, err := resolveRosterAccess(ctx, tx, email, share)
	if err != nil {
		return p, err
	}
	d := db.New(tx)
	if !serviceGrantName.MatchString(email) {
		return resolveProjectOnlyScope(ctx, d, p)
	}
	grant, err := d.ServiceGrantManagedPerson(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return resolveProjectOnlyScope(ctx, d, p)
	}
	if err != nil {
		return nil, err
	}
	if !serviceGrantAdmits(grant, time.Now()) || p.Owner || !slices.Equal(p.Roles, []string{grant.Role}) {
		return nil, fail(403, "The machine grant is inactive or unverified")
	}
	p.AccessCommonName = deref(grant.ClientID)
	p.Grants = machineProjectGrants(grant)
	p.MachineProjects = grant.ProjectIds
	if grant.AllProjects {
		ids, err := d.ServiceGrantProjectIDs(ctx)
		if err != nil {
			return nil, err
		}
		p.MachineProjects = append([]string{}, ids...)
	}
	return p, nil
}

func resolveProjectOnlyScope(ctx context.Context, d *db.Queries, p *Person) (*Person, error) {
	if hasAllProjects(p) && !fullAccess(p) && !hasRole(p, "architect") && !isViewer(p) {
		ids, err := d.ServiceGrantProjectIDs(ctx)
		if err != nil {
			return nil, err
		}
		p.ProjectScope = append([]string{}, ids...)
	}
	return p, nil
}

func resolveRosterAccess(ctx context.Context, tx pgx.Tx, email string, share bool) (*Person, error) {

	d := db.New(tx)
	out := Person{Grants: []personGrant{}}
	err := func() error {
		var grants []db.DefGrantsRow
		if share {
			p, err := d.DefPersonShare(ctx, email)
			if err != nil {
				return err
			}
			out.Email, out.Name, out.Roles, out.Owner, out.AccessVersion = p.Email, p.Name, p.Roles, p.Owner, p.LoadedAt
			gs, err := d.DefGrantsShare(ctx, email)
			if err != nil {
				return err
			}
			for _, g := range gs {
				grants = append(grants, db.DefGrantsRow(g))
			}
		} else {
			p, err := d.DefPerson(ctx, email)
			if err != nil {
				return err
			}
			out.Email, out.Name, out.Roles, out.Owner, out.AccessVersion = p.Email, p.Name, p.Roles, p.Owner, p.LoadedAt
			if grants, err = d.DefGrants(ctx, email); err != nil {
				return err
			}
		}
		membershipVersion, err := d.DefMembershipVersion(ctx, &email)
		if err != nil {
			return err
		}
		out.AccessVersion += "/" + membershipVersion
		seen := map[personGrant]bool{}
		addGrant := func(kind, id string) {
			if g := (personGrant{Kind: kind, ID: id}); !seen[g] {
				seen[g] = true
				out.Grants = append(out.Grants, g)
			}
		}
		for _, g := range grants {
			addGrant(g.ObjectKind, g.ObjectID)
		}
		projects, err := d.DefInitialMemberships(ctx, &email)
		if err != nil {
			return err
		}
		for _, id := range projects {
			addGrant("project", id)
		}
		for _, g := range out.Grants {
			if g.Kind == "project" {
				out.DirectProjects = append(out.DirectProjects, g.ID)
			}
		}
		groups, err := d.PersonGroupsForEmail(ctx, email)
		if err != nil {
			return err
		}
		for _, group := range groups {
			out.Groups = append(out.Groups, contract.PersonGroupSummary{Id: group.ID, Name: group.Name})
			for _, project := range group.Projects {
				if out.GroupProjects == nil {
					out.GroupProjects = map[string][]string{}
				}
				out.GroupProjects[project] = append(out.GroupProjects[project], group.ID)
				addGrant("project", project)
			}
		}
		return nil
	}()
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(403, "Unknown person")
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func seedProjectDefinitions() ([]definitionFile, map[string]error) {
	files := []definitionFile{}
	broken := map[string]error{}
	for _, id := range shippedProjectIDs() {
		p, err := shippedProjectContext(id)
		if err != nil {
			broken["project/"+id] = err
			continue
		}
		settings := maps.Clone(p) // the open project settings as shippedProjectContext (projects.go) reads them
		delete(settings, "settings")
		delete(settings, "unknownKeys")
		delete(settings, "context")
		type contextFile struct {
			Path any `json:"path"`
			Text any `json:"text"`
		}
		texts := []contextFile{} // the context as shippedProjectContext wrote it (projectContextFile)
		json.Unmarshal(p["context"], &texts)
		text, err := canonicalText(jsonBytes(struct {
			Settings     rawObject     `json:"settings"`
			ContextFiles []contextFile `json:"contextFiles"`
		}{settings, texts}))
		if err != nil {
			broken["project/"+id] = err
			continue
		}
		files = append(files, definitionFile{"project", id, "config/projects/" + id + "/project.json", []byte(text)})
	}
	return files, broken
}

func isManagedMachinePrincipal(p *Person) bool {
	return p != nil && p.MachineProjects != nil
}

func refreshRequestAccess(q *Request) error {
	if q.person == nil {
		return nil
	}
	if q.tx != nil && q.accessTx == q.tx {
		return nil
	}
	var p *Person
	var err error
	if q.tx != nil {
		p, err = resolveAccessTx(q.ctx(), q.tx, q.person.Email)
	} else {
		p, err = q.app.resolveAccess(q.ctx(), q.person.Email)
	}
	if err != nil {
		return err
	}
	if q.caller != nil {
		p = q.caller.narrow(p)
	}
	q.hubFleetOwn = q.hubFleetOwn && fullAccess(p) // before the person is narrowed to the project
	if project := q.hubProject; project != "" {
		if !mayAccessProjectID(p, project) {
			return fail(403, "Project "+project+" is not accessible to your outside agent")
		}
		if q.hubFleet == nil {
			q.hubReader, p = p, scopedPerson(p, project)
		} else {
			context, err := projectContext(q, project)
			if err != nil {
				return err
			}
			if !outsideAgentsAllowed(recOf(context["settings"])) {
				return fail(403, "Project "+project+" is not accessible to your outside agent")
			}
		}
	}
	if project := q.agentRunProject; project != "" && isManagedMachinePrincipal(p) {
		if !hasRole(p, "operator") || !mayAccessProjectID(p, project) {
			return fail(403, "The machine grant no longer admits this run project")
		}
		p.Grants = []personGrant{{"project", project}}
		p.MachineProjects = []string{project}
	}
	q.person = p
	if q.tx != nil {
		sc := requestDatabaseScope(q)
		ids, person := "*", ""
		if sc != nil {
			ids, person = sc.ProjectIDs, sc.Person
		}
		if q.hubRows { // the person is checked above; rows they hold, direct or are asked outside the project stay out
			person = ""
		}
		if q.hubFleetOwn {
			ids += "," // the empty id: rows without a project (fleet_visible)
		}
		ctx := q.ctx()
		var scopeRefresh *obs.Span
		if ctx.Value(dbPoolOperationKey{}) == "spend_summary" && obs.From(ctx) != nil {
			_, scopeRefresh = obs.Start(ctx, "spend_summary.rls-refresh", obs.KindInternal)
		}
		err = q.db().DefSetScope(ctx, db.DefSetScopeParams{Ids: ids, Person: person})
		scopeRefresh.End(err)
		if err == nil && q.hubProject != "" && q.hubFleet == nil && !outsideAgentsAllowed(projectSettingsOf(q, q.hubProject)) {
			return fail(403, "Project "+q.hubProject+" is not accessible to your outside agent")
		}
		if err == nil {
			q.accessTx = q.tx
		}
	}
	return err
}

// projectAgentArguments: an agent's project operation arguments (an open object that goes on to the operation) bound
// to its session's project or focus (focusProjectOf, agent.go; a prepared read skips the settings check).
func projectAgentArguments(q *Request, args rawObject, executionID string, preparedRead bool) (rawObject, error) {
	e, err := getExecution(q, executionID)
	if err != nil {
		return nil, err
	}
	session, err := sessionByID(q, e.SessionID)
	if err != nil {
		return nil, err
	}
	if given, _ := args.val("projectId").(string); q.botReads && given != "" {
		if !mayAccessProjectID(q.person, given) {
			return nil, fail(404, "Unknown project")
		}
		return args, nil
	}
	if session.Focus != nil {
		given, _ := args.val("projectId").(string)
		project, err := focusProjectOf(q, session.Focus, given, !preparedRead)
		if err != nil {
			return nil, err
		}
		args["projectId"] = jsonBytes(project)
		return args, nil
	}
	project := session.ProjectID
	if preparedRead && project == "" {
		return nil, fail(400, "Expected projectId")
	}
	if !args.has("projectId") {
		args["projectId"] = jsonBytes(project)
	}
	if project == "" || args.val("projectId") != project || !mayAccessProjectID(q.person, project) {
		return nil, fail(403, "Project outside the session focus")
	}
	return args, nil
}
