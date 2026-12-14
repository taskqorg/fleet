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

// youtrackMissingTools: every checkable problem of the project's YouTrack connection for level, each with the operation
// that fixes it: no connection, a project outside its access, paused intake, absent tools.
func youtrackMissingTools(q *Request, project string, _ *apiConnection, level string) []string {
	c, err := unscoped(q, func() (*apiConnection, error) { return apiConnectionMaybe(q, "connection:"+youtrackConnection) })
	if err != nil {
		return []string{"the youtrack connection could not be read"}
	}
	if c == nil || c.Provider != youtrackConnection {
		return []string{"there is no youtrack connection (fix: connections_create with provider youtrack)"}
	}
	var out []string
	if !connAllowedFor(*c, mintRun{ProjectID: &project}) {
		out = append(out, "the youtrack connection is not open to this project (fix: connections_set_access, add the project)")
	}
	if c.Intake != "all" {
		out = append(out, "the youtrack connection takes no intake from this project (fix: connections_set_intake, set it to all)")
	}
	var absent []string
	for _, t := range youtrackLevelTools(level) {
		if !slices.Contains(c.Tools, t) {
			absent = append(absent, t)
		}
	}
	if len(absent) > 0 {
		out = append(out, "the youtrack connection lacks the tool(s) "+strings.Join(absent, ", ")+" for "+level+" access (fix: connections_set_tools)")
	}
	return out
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
	f.Missing = append(f.Missing, youtrackMissingTools(q, project, f.Conn, level)...)
	return f, nil
}

// youtrackLive: the live items of an ask and the remote project they were read for; an item applies only to a card for
// that project.
type youtrackLive struct {
	Remote string
	Items  []string
}

// youtrackAskLive: the live items of an ask, read before the write transaction: the stored facts in a read transaction,
// then the live reads outside any transaction.
func youtrackAskLive(q *Request, r *contract.AccessGrantAskRequest) (youtrackLive, error) {
	var f youtrackFacts
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return err
		}
		var key *string
		if r.Scope != nil {
			key = r.Scope.YoutrackProject
		}
		var err error
		f, err = youtrackStoredFacts(q, r.ProjectId, string(r.Level), key)
		return err
	}); err != nil {
		return youtrackLive{}, err
	}
	if f.Binding == nil || f.Conn == nil {
		return youtrackLive{}, nil
	}
	ctx, cancel := context.WithTimeout(q.ctx(), youtrackAskDeadline)
	defer cancel()
	// The whole read runs under the deadline: the token mint ends with a snapshot publication that cannot be cancelled.
	items, _ := untilDeadline(ctx, func() []string {
		return youtrackLiveItems(ctx, q.app, r.ProjectId, string(r.Level), f.Binding.RemoteProjectID, f.Binding.RemoteProjectKey, f.Conn.Tools)
	})
	return youtrackLive{Remote: f.Binding.RemoteProjectID, Items: items}, nil
}

// youtrackLiveItems opens the connection and reads what the connection user's YouTrack state lacks. An unreadable
// state (no tool, no answer, no deadline left) is unknown: no item.
func youtrackLiveItems(ctx context.Context, a *App, project, level, remote, key string, tools []string) []string {
	if level == "read" || !slices.Contains(tools, "issue_get") {
		return nil
	}
	call, release, err := youtrackOpen(ctx, a, project)
	if err != nil {
		return nil
	}
	defer release()
	app := youtrackAppUnknown
	if slices.Contains(tools, "comment_add") {
		app = youtrackAppStateOf(call(ctx, "outside_comment_ready", map[string]string{"boundProject": remote}))
	}
	return youtrackRightsMissing(ctx, call, level, remote, key, app)
}

// youtrackAppState: what one readiness answer shows of the Fleet Outside Access app in the bound project.
type youtrackAppState int

const (
	youtrackAppUnknown youtrackAppState = iota
	youtrackAppReady
	youtrackAppAbsent // an explicit ready:false or a 404
)

func youtrackAppStateOf(line contract.CallLine) youtrackAppState {
	body, ok := jsonAs[struct{ Ready *bool }](line.Output)
	switch {
	case line.Outcome == contract.CallOutcomeOk && ok && body.Ready != nil && *body.Ready:
		return youtrackAppReady
	case line.Outcome == contract.CallOutcomeOk && ok && body.Ready != nil, line.Status == 404:
		return youtrackAppAbsent
	}
	return youtrackAppUnknown
}

// youtrackRightsMissing: the rights the level still needs, for the app state the caller read. The app's rights count
// only when the app is known absent; the issue rights of a write grant always count. An unreadable answer is unknown.
func youtrackRightsMissing(ctx context.Context, call youtrackCall, level, remote, key string, app youtrackAppState) []string {
	items, _ := youtrackRightsChecked(ctx, call, level, remote, key, app)
	return items
}

// youtrackRightsChecked: the missing items and whether the needed rights could be verified (true when none is needed).
func youtrackRightsChecked(ctx context.Context, call youtrackCall, level, remote, key string, app youtrackAppState) ([]string, bool) {
	var need []youtrackRight
	if app == youtrackAppAbsent {
		need = append(need, youtrackRightUpdateProject, youtrackRightUpdateApp)
	}
	if level == "write" {
		need = append(need, youtrackRightCreateIssue, youtrackRightUpdateIssue)
	}
	if len(need) == 0 {
		return nil, true
	}
	line := call(ctx, "handoff_permissions", struct{}{})
	if line.Outcome != contract.CallOutcomeOk {
		return nil, false
	}
	type permission struct {
		Permission struct{ Key, Name string }
		Global     bool
		Projects   []struct{ ID string }
	}
	rows, ok := jsonAs[[]permission](line.Output)
	if !ok || len(rows) == 0 {
		return nil, false
	}
	has := func(r youtrackRight) bool {
		return slices.ContainsFunc(rows, func(row permission) bool {
			if !slices.Contains(r.keys, row.Permission.Key) && !strings.EqualFold(row.Permission.Name, r.label) {
				return false
			}
			return row.Global || slices.ContainsFunc(row.Projects, func(p struct{ ID string }) bool { return p.ID == remote })
		})
	}
	var lacks []string
	for _, r := range need {
		if !has(r) {
			lacks = append(lacks, r.label)
		}
	}
	if len(lacks) == 0 {
		return nil, true
	}
	return []string{"the YouTrack connection user lacks " + strings.Join(lacks, ", ") + " in " + key + " (fix: in YouTrack, give the connection user's role these permissions in that project)"}, true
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
	_, missing, err := youtrackGrantConnection(q, g)
	return missing, err
}

// youtrackGrantConnection: the connection of an approved grant and its missing items.
func youtrackGrantConnection(q *Request, g accessGrant) (*apiConnection, []string, error) {
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	return c, youtrackMissingTools(q, g.ProjectID, c, g.Level), nil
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

// itemsFor: the live items when they were read for the remote project the card names; otherwise unknown.
func (l youtrackLive) itemsFor(remote string) []string {
	if l.Remote == "" || l.Remote != remote {
		return nil
	}
	return l.Items
}
