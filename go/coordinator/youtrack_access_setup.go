package main

import (
	"context"
	"embed"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

//go:embed youtrack_outside_app/manifest.json youtrack_outside_app/comments.js
var youtrackOutsideAppFiles embed.FS

const youtrackOutsideApp = "fleet-outside-access"

// verifyYoutrackGrantBinding: the binding and the connection, both. A broken binding cannot be fixed by retry; the
// connection's tools can (youtrackConnectionReady), so an approved grant waits on them.
func verifyYoutrackGrantBinding(q *Request, g accessGrant) error {
	if err := verifyYoutrackBinding(q, g); err != nil {
		return err
	}
	return youtrackConnectionReady(q, g)
}

func verifyYoutrackBinding(q *Request, g accessGrant) error {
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

func youtrackConnectionReady(q *Request, g accessGrant) error {
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return err
	}
	if err := requireHubYoutrackLevel(c, g.Level); err != nil {
		return err
	}
	if g.Level != "read" {
		for _, tool := range []string{"project_apps", "project_app_attach"} {
			if !slices.Contains(c.Tools, tool) {
				return fail(403, "YouTrack connection needs "+tool+" for "+g.Level+" access")
			}
		}
	}
	return nil
}

func youtrackAccessSetup(a *App, g accessGrant) func(context.Context) any {
	return func(ctx context.Context) any {
		if g.Level == "read" {
			return accessOutcome{Op: "provision", Steps: []string{"The project's YouTrack connection serves the read tools"}}
		}
		if err := prepareYoutrackCommentApp(ctx, a, g); err != nil {
			return accessOutcome{Op: "provision", Error: err.Error(), Wait: true}
		}
		return accessOutcome{Op: "provision", Steps: []string{"The project-scoped YouTrack comment endpoint is ready"}}
	}
}

func prepareYoutrackCommentApp(ctx context.Context, a *App, g accessGrant) error {
	call, release, err := youtrackOpen(ctx, a, g.ProjectID)
	if err != nil {
		return err
	}
	defer release()

	target := map[string]string{"boundProject": g.YoutrackProjectID}
	check := func() contract.CallLine {
		return call(ctx, "outside_comment_ready", target)
	}
	ready := func(line contract.CallLine) bool {
		body, ok := jsonAs[struct{ Ready bool }](line.Output)
		return line.Outcome == contract.CallOutcomeOk && ok && body.Ready
	}
	setupError := func(step string, line contract.CallLine) error {
		return youtrackAppError(step, line, "Check the grant again to verify app setup before retrying")
	}
	line := check()
	if ready(line) {
		return nil
	}
	if line.Status != 404 {
		return setupError("check the bound project's Fleet Outside Access app", line)
	}

	app, installed, err := readYoutrackApp(ctx, call, "outside_app")
	if err != nil {
		return err
	}
	if !installed {
		pkg, err := zipYoutrackApp(youtrackOutsideAppFiles, "youtrack_outside_app", "manifest.json", "comments.js")
		if err != nil {
			return err
		}
		line := uploadYoutrackApp(ctx, a, g.ProjectID, youtrackOutsideApp, pkg)
		if line.Outcome != contract.CallOutcomeOk {
			return setupError("install Fleet Outside Access", line)
		}
		app, installed, err = readYoutrackApp(ctx, call, "outside_app")
		if err != nil {
			return err
		}
		if !installed {
			return fail(503, "YouTrack does not show Fleet Outside Access after installation")
		}
	}
	attachment, err := youtrackHooksAttachment(ctx, call, g.YoutrackProjectID, app.ID)
	if err != nil {
		return err
	}
	if attachment == "" {
		line := call(ctx, "handoff_app_attach", youtrackAttachArgs{Project: g.YoutrackProjectID, App: youtrackRef{ID: app.ID}})
		if line.Outcome != contract.CallOutcomeOk {
			return setupError("attach Fleet Outside Access to the bound project", line)
		}
		attachment, err = youtrackHooksAttachment(ctx, call, g.YoutrackProjectID, app.ID)
		if err != nil {
			return err
		}
		if attachment == "" {
			return fail(503, "YouTrack does not show Fleet Outside Access attached to the bound project")
		}
	}
	line = call(ctx, "handoff_app_settings", youtrackSettingsArgs{
		Project: g.YoutrackProjectID, Configuration: attachment, Enabled: true, ProjectSettings: "{}",
	})
	if line.Outcome != contract.CallOutcomeOk {
		return setupError("enable Fleet Outside Access in the bound project", line)
	}
	line = check()
	if !ready(line) {
		return setupError("verify the bound project's Fleet Outside Access app", line)
	}
	return nil
}

// youtrackAskMissing: everything the grant's approval would wait on, found before the owner is asked. The connection's
// tools come first (a missing tool makes the live reads below impossible); then, for a comment or write grant whose
// app is not ready, the connection user's rights to install it. An unreadable live state is unknown, never a refusal.
// youtrackAskOpen: youtrackOpen on a cached token only (errors when none is live), for a request holding GLOBAL.
var youtrackAskOpen = func(_ context.Context, _ *App, project string) (youtrackCall, func(), error) {
	if gatewayURL() == "" {
		return nil, nil, fail(503, "YouTrack gateway is unavailable")
	}
	token, release, ok := readTokenCached(youtrackConnection, project, youtrackActor)
	if !ok {
		return nil, nil, fail(503, "No warm YouTrack token")
	}
	return func(ctx context.Context, tool string, args any) contract.CallLine {
		return gatewayCall(ctx, token, youtrackConnection, tool, args, gatewayProviders[youtrackConnection].Tools[tool].Idempotent)
	}, release, nil
}

func youtrackAskMissing(q *Request, project, remote string, c *apiConnection, level string) []string {
	if c == nil {
		return []string{"the YouTrack connection is unavailable to this Fleet project (connections_set_tools, access.projects)"}
	}
	var missing []string
	has := func(tool string) bool { return slices.Contains(c.Tools, tool) }
	for _, tool := range hubYoutrackTools {
		if youtrackLevelAllows(level, tool.level) && !has(tool.name) {
			missing = append(missing, "connection tool "+tool.name+" (fix: connections_set_tools)")
		}
	}
	if level == "read" {
		return missing
	}
	for _, tool := range []string{"project_apps", "project_app_attach"} {
		if !has(tool) {
			missing = append(missing, "connection tool "+tool+" to install the comment app (fix: connections_set_tools)")
		}
	}
	if len(missing) > 0 {
		return missing
	}
	if remote == "" {
		return missing
	}
	// A cold token mint writes under the GLOBAL lock this request holds, so the live reads use a cached token only;
	// without one the live state is unknown, never a refusal.
	ctx, cancel := context.WithTimeout(q.ctx(), 3*time.Second)
	defer cancel()
	call, release, err := youtrackAskOpen(ctx, q.app, project)
	if err != nil {
		return missing
	}
	defer release()
	if line := call(ctx, "outside_comment_ready", map[string]string{"boundProject": remote}); line.Status != 404 { // ready, or not readable now
		return missing
	}
	if line := call(ctx, "handoff_project_update", map[string]string{"project": remote}); line.Status == 403 {
		missing = append(missing, "the connection user needs Update Project and Update App Content in the bound YouTrack project (fix: YouTrack role of the connection user)")
	}
	return missing
}
