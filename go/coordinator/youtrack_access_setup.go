package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"fleet/contract"
)

//go:embed youtrack_outside_app/manifest.json youtrack_outside_app/comments.js
var youtrackOutsideAppFiles embed.FS

const youtrackOutsideApp = "fleet-outside-access"

func youtrackAccessSetup(a *App, g accessGrant, tools []string, work string) func(context.Context) any {
	return func(ctx context.Context) any {
		if g.Level == "read" {
			if err := checkYoutrackRead(ctx, a, g); err != nil {
				return accessOutcome{Op: work, Error: err.Error()}
			}
			return accessOutcome{Op: work, Steps: []string{"The bound YouTrack project can be searched"}}
		}
		if err := prepareYoutrackCommentApp(ctx, a, g); err != nil {
			return accessOutcome{Op: work, Error: err.Error()}
		}
		return accessOutcome{Op: work, Steps: []string{"The project-scoped YouTrack comment endpoint is ready"}}
	}
}

// checkYoutrackRead: a read grant is active only when the connection really reads the bound project.
func checkYoutrackRead(ctx context.Context, a *App, g accessGrant) error {
	call, release, err := youtrackOpen(ctx, a, g.ProjectID)
	if err != nil {
		return err
	}
	defer release()
	line := call(ctx, "outside_issues_search", hubYoutrackProviderArgs{Query: "project: {" + deref(g.Scope.YoutrackProject) + "}", Skip: new(0)})
	if line.Outcome != contract.CallOutcomeOk {
		return fail(503, "YouTrack could not search the bound project (status "+strconv.FormatInt(line.Status, 10)+", "+firstString(deref(line.ErrorCode), "no code")+")")
	}
	// The same shape the hub's search accepts: a collection, whose rows of the bound project are the ones that count.
	var rows []json.RawMessage
	if json.Unmarshal(line.Output, &rows) != nil || rows == nil {
		return fail(503, "YouTrack returned no issue collection for the bound project")
	}
	matching := 0
	for _, row := range rows {
		if m, ok := jsonAs[struct {
			Project youtrackRef `json:"project"`
		}](row); ok && m.Project.ID == g.YoutrackProjectID {
			matching++
		}
	}
	if len(rows) > 0 && matching == 0 {
		return fail(503, "YouTrack's search shows no issue of the bound project")
	}
	return nil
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
	// A right that disappeared since the ask keeps the grant waiting; the readiness that decides whether to set up
	// also decides which rights are verified, and nothing is changed before they are.
	items, known := youtrackRightsChecked(ctx, call, g.Level, g.YoutrackProjectID, deref(g.Scope.YoutrackProject), youtrackAppStateOf(line))
	if len(items) > 0 {
		return errors.New(strings.Join(items, "; "))
	}
	if !known {
		return errors.New("the connection user's YouTrack rights cannot be read yet, so the grant stays waiting")
	}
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
