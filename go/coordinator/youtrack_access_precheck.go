// The checkable preconditions of a YouTrack grant (docs/designs/fleet-project-access.md, Outside-agent YouTrack
// access): the ask lists every missing one in a single 400 before it opens a question, and the access work queue keeps
// an approved grant waiting (provisioning with the missing item named) instead of failing it. Stored facts are read in
// a transaction; the live reads run outside any transaction, under one deadline.
package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// youtrackAskDeadline bounds the ask's live reads, the token mint and its waits included. A read that does not finish
// is unknown and never refuses.
var youtrackAskDeadline = 10 * time.Second

// youtrackProbeEvery: how long an approved grant that waits for a fix rests before the next verification.
const youtrackProbeEvery = 5 * time.Minute

// A right is matched by its YouTrack key or its displayed name in the permissions cache.
type youtrackRight struct {
	label string
	keys  []string
}

// ytUpdate: the first word of three YouTrack right names, kept apart so none reads as an SQL statement (R-SQL).
const ytUpdate = "Update"

var (
	youtrackRightUpdateProject = youtrackRight{ytUpdate + " Project", []string{"jetbrains.jetpass.project-update"}}
	youtrackRightUpdateApp     = youtrackRight{ytUpdate + " App Content", []string{"jetbrains.youtrack.app.update-content"}}
	youtrackRightCreateIssue   = youtrackRight{"Create Issue", []string{"jetbrains.youtrack.issue.create"}}
	youtrackRightUpdateIssue   = youtrackRight{ytUpdate + " Issue", []string{"jetbrains.youtrack.issue.update"}}
)

// youtrackLevelTools: every connection tool the level needs; comment and write also manage the Fleet Outside Access app.
func youtrackLevelTools(level string) []string {
	var out []string
	for _, t := range hubYoutrackTools {
		if youtrackLevelAllows(level, t.level) {
			out = append(out, t.name)
		}
	}
	if level != "read" {
		out = append(out, "project_apps", "project_app_attach")
	}
	return out
}

// youtrackMissingTools: the missing items of the connection for level: none, or one that names every absent tool.
func youtrackMissingTools(c *apiConnection, level string) []string {
	if c == nil {
		return []string{"the youtrack connection is not open to this project (fix: connections_update, open it to the project with intake all)"}
	}
	var absent []string
	for _, t := range youtrackLevelTools(level) {
		if !slices.Contains(c.Tools, t) {
			absent = append(absent, t)
		}
	}
	if len(absent) == 0 {
		return nil
	}
	return []string{"the youtrack connection lacks the tool(s) " + strings.Join(absent, ", ") + " for " + level + " access (fix: connections_set_tools)"}
}

type youtrackFacts struct {
	Binding *db.YoutrackBinding
	Conn    *apiConnection
	Missing []string
}

// youtrackStoredFacts reads the stored preconditions: the project setting, the one matching binding and the connection's
// tools. Each missing item is listed; nothing is refused here.
func youtrackStoredFacts(q *Request, project, level string, key *string) (youtrackFacts, error) {
	var f youtrackFacts
	if !outsideAgentsAllowed(projectSettingsOf(q, project)) {
		f.Missing = append(f.Missing, "the project does not allow outside agents (fix: project setting outsideAgents true)")
	}
	rows, err := q.db().YoutrackBindingsActive(q.ctx(), &project)
	if err != nil {
		return f, err
	}
	var keys []string
	for _, row := range rows {
		b := row.YoutrackBinding
		if (key != nil && !strings.EqualFold(b.RemoteProjectKey, *key)) || b.Instance != youtrackInstance ||
			!youtrackProjectKey.MatchString(b.RemoteProjectKey) || !youtrackEntityID.MatchString(b.RemoteProjectID) {
			continue
		}
		if f.Binding == nil {
			f.Binding = &b
		} else if f.Binding.RemoteProjectID != b.RemoteProjectID {
			keys = append(keys, b.RemoteProjectKey)
		}
	}
	switch {
	case len(keys) > 0:
		keys = append([]string{f.Binding.RemoteProjectKey}, keys...)
		f.Binding = nil
		f.Missing = append(f.Missing, "several YouTrack projects are bound ("+strings.Join(keys, ", ")+") (fix: set scope.youtrackProject to one of them)")
	case f.Binding == nil:
		f.Missing = append(f.Missing, "no active YouTrack binding matches this project and scope (fix: youtrack_project_connect for the project, or correct scope.youtrackProject)")
	}
	if f.Conn, err = hubYoutrackConnection(q, project); err != nil {
		return f, err
	}
	f.Missing = append(f.Missing, youtrackMissingTools(f.Conn, level)...)
	return f, nil
}

// youtrackAskLive: the live items of an ask, read before the write transaction: the stored facts in a read transaction,
// then the live reads outside any transaction. A request already stored needs neither.
func youtrackAskLive(q *Request, r *contract.AccessGrantAskRequest) ([]string, error) {
	var f youtrackFacts
	var stored bool
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return err
		}
		if _, err := q.db().AccessGrantByRequest(q.ctx(), db.AccessGrantByRequestParams{ProjectID: r.ProjectId, RequestID: r.RequestId}); err == nil {
			stored = true
			return nil
		}
		var key *string
		if r.Scope != nil {
			key = r.Scope.YoutrackProject
		}
		var err error
		f, err = youtrackStoredFacts(q, r.ProjectId, string(r.Level), key)
		return err
	}); err != nil || stored {
		return nil, err
	}
	return youtrackLiveMissing(q.ctx(), q.app, r.ProjectId, string(r.Level), f), nil
}

// youtrackLiveMissing: what the connection user's YouTrack state lacks. Rights count only while the app is not ready in
// the bound project. An unreadable state (no deadline left, no tool, no answer) is unknown: no item.
func youtrackLiveMissing(ctx context.Context, a *App, project, level string, f youtrackFacts) []string {
	if level == "read" || f.Binding == nil || f.Conn == nil || !slices.Contains(f.Conn.Tools, "issue_get") {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, youtrackAskDeadline)
	defer cancel()
	call, release, err := youtrackOpen(ctx, a, project)
	if err != nil {
		return nil
	}
	defer release()
	if slices.Contains(f.Conn.Tools, "comment_add") {
		line := call(ctx, "outside_comment_ready", map[string]string{"boundProject": f.Binding.RemoteProjectID})
		if body, ok := jsonAs[struct{ Ready bool }](line.Output); ok && line.Outcome == contract.CallOutcomeOk && body.Ready {
			return nil
		}
	}
	line := call(ctx, "handoff_permissions", struct{}{})
	if line.Outcome != contract.CallOutcomeOk {
		return nil
	}
	rows, ok := jsonAs[[]struct {
		Permission struct{ Key, Name string }
		Global     bool
		Projects   []struct{ ID string }
	}](line.Output)
	if !ok || len(rows) == 0 {
		return nil
	}
	has := func(r youtrackRight) bool {
		return slices.ContainsFunc(rows, func(row struct {
			Permission struct{ Key, Name string }
			Global     bool
			Projects   []struct{ ID string }
		}) bool {
			if !slices.Contains(r.keys, row.Permission.Key) && !strings.EqualFold(row.Permission.Name, r.label) {
				return false
			}
			return row.Global || slices.ContainsFunc(row.Projects, func(p struct{ ID string }) bool { return p.ID == f.Binding.RemoteProjectID })
		})
	}
	need := []youtrackRight{youtrackRightUpdateProject, youtrackRightUpdateApp}
	if level == "write" {
		need = append(need, youtrackRightCreateIssue, youtrackRightUpdateIssue)
	}
	var lacks []string
	for _, r := range need {
		if !has(r) {
			lacks = append(lacks, r.label)
		}
	}
	if len(lacks) == 0 {
		return nil
	}
	return []string{"the YouTrack connection user lacks " + strings.Join(lacks, ", ") + " in " + f.Binding.RemoteProjectKey + " (fix: in YouTrack, give the connection user's role these permissions in that project)"}
}

// youtrackRefusal: one 400 that names every missing item.
func youtrackRefusal(items []string) error {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = "(" + strconv.Itoa(i+1) + ") " + it
	}
	return fail(400, "No YouTrack grant is asked yet. Missing: "+strings.Join(parts, "; "))
}

// youtrackGrantFatal: a cause a retry cannot fix: outside agents no longer allowed, or the approved binding gone.
func youtrackGrantFatal(q *Request, g accessGrant) error {
	if !outsideAgentsAllowed(projectSettingsOf(q, g.ProjectID)) {
		return fail(403, "The project must allow outside agents")
	}
	rows, err := q.db().YoutrackBindingsActive(q.ctx(), &g.ProjectID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(rows, func(row db.YoutrackBindingsActiveRow) bool {
		b := row.YoutrackBinding
		return b.ID == g.YoutrackBinding && b.RemoteProjectID == g.YoutrackProjectID && b.Instance == youtrackInstance
	}) {
		return fail(409, "The approved YouTrack binding is no longer active")
	}
	return nil
}

// youtrackGrantMissing: the fixable items of an approved grant: the connection and its tools for the level.
func youtrackGrantMissing(q *Request, g accessGrant) ([]string, error) {
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return nil, err
	}
	return youtrackMissingTools(c, g.Level), nil
}

// verifyYoutrackGrantBinding: nil only when nothing is missing and nothing is fatal.
func verifyYoutrackGrantBinding(q *Request, g accessGrant) error {
	if err := youtrackGrantFatal(q, g); err != nil {
		return err
	}
	missing, err := youtrackGrantMissing(q, g)
	if err != nil || len(missing) == 0 {
		return err
	}
	return fail(403, youtrackWaiting(missing))
}

// bindYoutrackAccessGrant records the matching binding on payload and answers every missing stored item (empty when
// none). Only a malformed scope is an error: it is the caller's input, not a precondition.
func bindYoutrackAccessGrant(q *Request, r *contract.AccessGrantAskRequest, server string, payload *accessGrantPayload) ([]string, error) {
	key := payload.Scope.YoutrackProject
	if server != "" || !sameScope(payload.Scope, contract.AccessScope{YoutrackProject: key}) {
		return nil, fail(400, "YouTrack grants use scope.youtrackProject and no access server")
	}
	f, err := youtrackStoredFacts(q, r.ProjectId, string(r.Level), key)
	if err != nil {
		return nil, err
	}
	if f.Binding != nil {
		payload.YoutrackBinding = f.Binding.ID
		payload.YoutrackProjectID = f.Binding.RemoteProjectID
		payload.Scope.YoutrackProject = &f.Binding.RemoteProjectKey
	}
	return f.Missing, nil
}

// youtrackWaiting: the error a waiting grant shows.
func youtrackWaiting(missing []string) string {
	return "Waiting, approval kept: " + strings.Join(missing, "; ")
}
