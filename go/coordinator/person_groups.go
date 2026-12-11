package main

import (
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("person_groups", personGroups)
	op("person_group_change", personGroupChange)
	op("project_person_groups", projectPersonGroups)
	op("project_person_groups_change", projectPersonGroupsChange)
	op("my_access", myAccess)
}

func requireGroupOwner(q *Request) error {
	if q.person == nil || !q.person.Owner {
		return fail(403, "Only the Fleet owner manages person groups")
	}
	return nil
}

func groupIDs(q *Request, ids []string) ([]string, error) {
	out := []string{}
	for _, id := range ids {
		if slices.Contains(out, id) {
			continue
		}
		if _, err := q.db().PersonGroupGet(q.ctx(), id); errors.Is(err, pgx.ErrNoRows) {
			return nil, fail(404, "Unknown person group")
		} else if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func groupReferences(q *Request, group db.PersonGroup) (contract.PersonGroup, error) {
	out := contract.PersonGroup{Id: group.ID, Name: group.Name, Members: []contract.GroupPerson{}, Grants: []contract.PersonGroupUsage{}}
	ctx, d := q.ctx(), q.db()
	members, err := d.PersonGroupMembers(ctx, group.ID)
	if err != nil {
		return out, err
	}
	for _, m := range members {
		out.Members = append(out.Members, contract.GroupPerson{Email: m.Email, Name: m.Name})
	}
	if out.Projects, err = d.PersonGroupProjects(ctx, group.ID); err != nil {
		return out, err
	}
	if out.Connectors, err = d.PersonGroupConnectors(ctx, group.ID); err != nil {
		return out, err
	}
	grants, err := d.PersonGroupResourceGrants(ctx, group.ID)
	if err != nil {
		return out, err
	}
	for _, g := range grants {
		out.Grants = append(out.Grants, contract.PersonGroupUsage{Id: g.ID, ProjectId: g.ProjectID, Kind: g.Kind, Level: g.Level})
	}
	if out.Projects == nil {
		out.Projects = []string{}
	}
	if out.Connectors == nil {
		out.Connectors = []string{}
	}
	return out, nil
}

func personGroups(q *Request, _ *contract.PersonGroupsRequest) (contract.PersonGroupsReply, error) {
	out := contract.PersonGroupsReply{Groups: []contract.PersonGroup{}, People: []contract.GroupPerson{}}
	if err := requireGroupOwner(q); err != nil {
		return out, err
	}
	rows, err := q.db().PersonGroupsList(q.ctx())
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		group, err := groupReferences(q, row)
		if err != nil {
			return out, err
		}
		out.Groups = append(out.Groups, group)
	}
	for _, p := range q.peopleSnapshot().list() {
		if !p.machine() {
			out.People = append(out.People, contract.GroupPerson{Email: p.Email, Name: p.Name})
		}
	}
	return out, nil
}

func personGroupChange(q *Request, r *contract.PersonGroupChangeRequest) (contract.PersonGroupChangeReply, error) {
	var out contract.PersonGroupChangeReply
	if err := requireGroupOwner(q); err != nil {
		return out, err
	}
	ctx, d := q.ctx(), q.db()
	name := strings.TrimSpace(deref(r.Name))
	if r.Action == "create" || r.Action == "rename" {
		if name == "" {
			return out, fail(400, "Enter a group name")
		}
		same, err := d.PersonGroupByName(ctx, name)
		if err == nil {
			if r.Action == "create" && same.Name == name {
				return contract.PersonGroupSummary{Id: same.ID, Name: same.Name}, nil
			}
			if same.ID != deref(r.Group) {
				return out, fail(409, "A group already has this name")
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
	}
	if r.Action == "create" {
		out = contract.PersonGroupSummary{Id: newID(), Name: name}
		if err := d.PersonGroupCreate(ctx, db.PersonGroupCreateParams{ID: out.Id, Name: name}); err != nil {
			return out, err
		}
		return out, audit(q, "person-group:"+out.Id, "name", nil, name, auditExtra{})
	}
	group, err := d.PersonGroupGet(ctx, deref(r.Group))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fail(404, "Unknown person group")
	}
	if err != nil {
		return out, err
	}
	out = contract.PersonGroupSummary{Id: group.ID, Name: group.Name}
	target := "person-group:" + group.ID
	switch r.Action {
	case "rename":
		if group.Name == name {
			return out, nil
		}
		if err := d.PersonGroupRename(ctx, db.PersonGroupRenameParams{ID: group.ID, Name: name}); err != nil {
			return out, err
		}
		out.Name = name
		return out, audit(q, target, "name", group.Name, name, auditExtra{})
	case "delete":
		refs, err := groupReferences(q, group)
		if err != nil {
			return out, err
		}
		if len(refs.Projects)+len(refs.Grants)+len(refs.Connectors) != 0 {
			return out, fail(409, "Remove project, grant and connector assignments before deleting this group")
		}
		if err := d.PersonGroupDelete(ctx, group.ID); err != nil {
			return out, err
		}
		return out, audit(q, target, "deleted", refs, nil, auditExtra{})
	case "addMember", "removeMember":
		return out, changeGroupMember(q, group.ID, strings.ToLower(strings.TrimSpace(deref(r.Email))), r.Action == "addMember")
	default:
		return out, fail(400, "Unknown group action")
	}
}

func changeGroupMember(q *Request, id, email string, add bool) error {
	if !personEmail.MatchString(email) {
		return fail(400, "Choose a person from the Humans roster")
	}
	ctx, d := q.ctx(), q.db()
	var changed int64
	var err error
	if add {
		p := q.peopleSnapshot().person(email)
		if p == nil || p.machine() {
			return fail(400, "Choose a person from the Humans roster")
		}
		if _, err := d.DefPerson(ctx, email); errors.Is(err, pgx.ErrNoRows) {
			return fail(400, "Choose a person from the Humans roster")
		} else if err != nil {
			return err
		}
		changed, err = d.PersonGroupAddMember(ctx, db.PersonGroupAddMemberParams{GroupID: id, Email: email})
	} else {
		changed, err = d.PersonGroupRemoveMember(ctx, db.PersonGroupRemoveMemberParams{GroupID: id, Email: email})
	}
	if err != nil || changed == 0 {
		return err
	}
	if !add {
		if err := revokeGroupRunTokens(q, id, email); err != nil {
			return err
		}
		if _, err := agentConnectionsRevokePerson(q, &contract.AgentConnectionsRevokePersonRequest{Email: email}); err != nil {
			return err
		}
	}
	publish(q)
	return audit(q, "person-group:"+id, "member:"+email, !add, add, auditExtra{})
}

func revokeGroupRunTokens(q *Request, groupID, email string) error {
	ctx, d := q.ctx(), q.db()
	projectIDs, err := d.PersonGroupProjects(ctx, groupID)
	if err != nil {
		return err
	}
	person, err := resolveAccessTx(ctx, q.tx, email)
	if err != nil {
		return err
	}
	projects := slices.DeleteFunc(projectIDs, func(id string) bool { return mayAccessProjectID(person, id) })
	connections, err := d.PersonGroupConnectors(ctx, groupID)
	if err != nil {
		return err
	}
	grants, err := d.PersonGroupResourceGrants(ctx, groupID)
	if err != nil {
		return err
	}
	for _, grant := range grants {
		if grant.Connection != "" {
			connections = append(connections, grant.Connection)
		}
	}
	return d.PersonGroupRevokeRunTokens(ctx, db.PersonGroupRevokeRunTokensParams{
		Email: email, Projects: projects, Connections: connections,
	})
}

func projectPersonGroups(q *Request, r *contract.ProjectPersonGroupsRequest) (contract.ProjectPersonGroupsReply, error) {
	out := contract.ProjectPersonGroupsReply{Groups: []contract.PersonGroupSummary{}}
	if err := requireGroupOwner(q); err != nil {
		return out, err
	}
	if _, err := q.db().DefProjectAccess(q.ctx(), r.ProjectId); errors.Is(err, pgx.ErrNoRows) {
		return out, fail(404, "Unknown project")
	} else if err != nil {
		return out, err
	}
	ids, err := q.db().ProjectPersonGroups(q.ctx(), r.ProjectId)
	if err != nil {
		return out, err
	}
	out.Groups, err = groupSummaries(q, ids)
	return out, err
}

func projectPersonGroupsChange(q *Request, r *contract.ProjectPersonGroupsChangeRequest) (contract.ProjectPersonGroupsChangeReply, error) {
	out, err := projectPersonGroups(q, &contract.ProjectPersonGroupsRequest{ProjectId: r.ProjectId})
	if err != nil {
		return out, err
	}
	add, err := groupIDs(q, r.Add)
	if err != nil {
		return out, err
	}
	if len(add) != 0 {
		retired, err := q.db().DefProjectRetired(q.ctx(), r.ProjectId)
		if err != nil {
			return out, err
		}
		if retired {
			return out, fail(409, "Project is archived")
		}
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return out, err
		}
	}
	project, ctx, d := r.ProjectId, q.ctx(), q.db()
	for _, id := range r.Remove {
		if slices.Contains(add, id) {
			continue
		}
		n, err := d.ProjectPersonGroupRemove(ctx, db.ProjectPersonGroupRemoveParams{ProjectID: project, GroupID: id})
		if err != nil {
			return out, err
		}
		if n != 0 {
			if err := audit(q, "person-group:"+id, "project:"+project, true, false, auditExtra{ProjectID: &project}); err != nil {
				return out, err
			}
		}
	}
	for _, id := range add {
		n, err := d.ProjectPersonGroupAdd(ctx, db.ProjectPersonGroupAddParams{ProjectID: project, GroupID: id})
		if err != nil {
			return out, err
		}
		if n != 0 {
			if err := audit(q, "person-group:"+id, "project:"+project, false, true, auditExtra{ProjectID: &project}); err != nil {
				return out, err
			}
		}
	}
	publish(q)
	return projectPersonGroups(q, &contract.ProjectPersonGroupsRequest{ProjectId: project})
}

func groupSummaries(q *Request, ids []string) ([]contract.PersonGroupSummary, error) {
	out := []contract.PersonGroupSummary{}
	for _, id := range ids {
		group, err := q.db().PersonGroupGet(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, contract.PersonGroupSummary{Id: id, Name: group.Name})
	}
	return out, nil
}

func principalChanges(current, remove, add []string) []string {
	next := slices.DeleteFunc(slices.Clone(current), func(v string) bool { return slices.Contains(remove, v) })
	for _, v := range add {
		if !slices.Contains(next, v) {
			next = append(next, v)
		}
	}
	return next
}

func audienceSource(p *Person, people, groups []string) contract.GrantAccessSource {
	source := contract.GrantAccessSource{Groups: []contract.PersonGroupSummary{}}
	if p == nil {
		return source
	}
	source.Direct = slices.ContainsFunc(people, func(email string) bool { return strings.EqualFold(email, p.Email) })
	for _, group := range p.Groups {
		if slices.Contains(groups, group.Id) {
			source.Groups = append(source.Groups, group)
		}
	}
	return source
}

func hasNamedSource(source contract.GrantAccessSource) bool {
	return source.Direct || len(source.Groups) != 0
}
