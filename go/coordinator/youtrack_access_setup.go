package main

import (
	"context"
	"embed"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

//go:embed youtrack_outside_app/manifest.json youtrack_outside_app/comments.js
var youtrackOutsideAppFiles embed.FS

const youtrackOutsideApp = "fleet-outside-access"

// youtrackGrantGone: the causes a retry cannot fix: outside agents no longer allowed, or the approved binding gone.
func youtrackGrantGone(q *Request, g accessGrant) error {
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

// youtrackGrantMissing: the stored connection preconditions a retry can fix, one error naming every missing item.
func youtrackGrantMissing(q *Request, g accessGrant) error {
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return err
	}
	if m := youtrackConnectionMissing(c, g.Level); len(m) > 0 {
		return fail(403, strings.Join(m, "; "))
	}
	return nil
}

func verifyYoutrackGrantBinding(q *Request, g accessGrant) error {
	if err := youtrackGrantGone(q, g); err != nil {
		return err
	}
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return err
	}
	return requireHubYoutrackLevel(c, g.Level)
}

func youtrackAccessSetup(a *App, g accessGrant) func(context.Context) any {
	return func(ctx context.Context) any {
		if err := prepareYoutrackCommentApp(ctx, a, g); err != nil {
			return accessOutcome{Op: "provision", Error: err.Error()}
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
