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

var youtrackCommentSetupLock keyedLock

// A failed readiness read has no mutation to reconcile and may be retried.
type youtrackCommentProbeError struct{ error }

// youtrackGrantGone: the causes a retry cannot fix: outside agents no longer allowed, or the approved binding gone.
func youtrackGrantGone(q *Request, g accessGrant) error {
	if !outsideAgentsAllowed(projectSettingsOf(q, g.ProjectID)) {
		return fail(403, "The project must allow outside agents")
	}
	if len(g.Scope.YoutrackProjects) > 0 {
		return nil // the grant names its projects itself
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
	m, err := youtrackConnectionMissing(q, g.ProjectID, g.Level, len(g.Scope.YoutrackProjects) == 0)
	if err != nil {
		return err
	}
	if len(m) > 0 {
		return fail(403, strings.Join(m, "; "))
	}
	return nil
}

func verifyYoutrackGrantBinding(q *Request, g accessGrant) error {
	if err := youtrackGrantGone(q, g); err != nil {
		return err
	}
	if len(g.YoutrackProjects) != len(g.Scope.YoutrackProjects) {
		return fail(409, "The named YouTrack projects are not resolved yet")
	}
	c, err := hubYoutrackConnection(q, g.ProjectID)
	if err != nil {
		return err
	}
	return requireHubYoutrackLevel(c, g.Level)
}

func youtrackAccessSetup(a *App, g accessGrant) func(context.Context) any {
	return func(ctx context.Context) any {
		if len(g.Scope.YoutrackProjects) > 0 {
			projects, err := resolveYoutrackProjects(ctx, a, g)
			if err != nil {
				return accessOutcome{Op: "provision", Error: err.Error()}
			}
			return accessOutcome{Op: "provision", Projects: projects, Steps: []string{"The named YouTrack projects are resolved"}}
		}
		if err := prepareYoutrackCommentApp(ctx, a, g); err != nil {
			return accessOutcome{Op: "provision", Error: err.Error()}
		}
		return accessOutcome{Op: "provision", Steps: []string{"The project-scoped YouTrack comment endpoint is ready"}}
	}
}

// resolveYoutrackProjects reads the immutable ID of every project the grant names. One unknown key resolves none.
func resolveYoutrackProjects(ctx context.Context, a *App, g accessGrant) ([]youtrackGrantProject, error) {
	call, release, err := youtrackOpen(ctx, a, g.ProjectID)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := youtrackRead[[]struct {
		ID  string `json:"id"`
		Key string `json:"shortName"`
	}](ctx, call, "projects", struct{}{})
	if err != nil {
		return nil, err
	}
	var out []youtrackGrantProject
	var unknown []string
	for _, key := range g.Scope.YoutrackProjects {
		found := false
		for _, row := range rows {
			if strings.EqualFold(row.Key, key) && youtrackProjectKey.MatchString(row.Key) && youtrackEntityID.MatchString(row.ID) {
				out, found = append(out, youtrackGrantProject{ID: row.ID, Key: row.Key}), true
				break
			}
		}
		if !found {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		return nil, fail(404, "The YouTrack connection sees no project "+strings.Join(unknown, ", "))
	}
	return out, nil
}

func prepareYoutrackCommentApp(ctx context.Context, a *App, g accessGrant) error {
	call, release, err := youtrackOpen(ctx, a, g.ProjectID)
	if err != nil {
		return err
	}
	defer release()

	return prepareYoutrackCommentEndpoint(ctx, a, call, g.ProjectID, g.YoutrackProjectID, true)
}

func prepareYoutrackCommentEndpoint(ctx context.Context, a *App, call youtrackCall, projectID, remoteProjectID string, repairAttached bool) error {
	target := map[string]string{"boundProject": remoteProjectID}
	var lastRead contract.CallLine
	read := func(ctx context.Context, tool string, args any) contract.CallLine {
		lastRead = call(ctx, tool, args)
		return lastRead
	}
	check := func() contract.CallLine {
		return read(ctx, "outside_comment_ready", target)
	}
	ready := func(line contract.CallLine) bool {
		body, ok := jsonAs[struct{ Ready bool }](line.Output)
		return line.Outcome == contract.CallOutcomeOk && ok && body.Ready
	}
	setupError := func(step string, line contract.CallLine) error {
		return youtrackAppError(step, line, "Check the grant again to verify app setup before retrying")
	}
	probeError := func(err error) error {
		if lastRead.Status == 429 || lastRead.Status >= 500 || deref(lastRead.ErrorCode) == "unreachable" {
			return &youtrackCommentProbeError{err}
		}
		return err
	}
	line := check()
	if ready(line) {
		return nil
	}
	if line.Status != 404 {
		return probeError(setupError("check the bound project's Fleet Outside Access app", line))
	}

	// Import is instance-wide. A second project may reuse the app imported by the first.
	unlock, err := youtrackCommentSetupLock.lockCtx(ctx, youtrackOutsideApp)
	if err != nil {
		return err
	}
	defer unlock()
	line = check()
	if ready(line) {
		return nil
	}
	if line.Status != 404 {
		return probeError(setupError("check the bound project's Fleet Outside Access app", line))
	}
	app, installed, err := readYoutrackApp(ctx, read, "outside_app")
	if err != nil {
		return probeError(err)
	}
	if !installed {
		pkg, err := zipYoutrackApp(youtrackOutsideAppFiles, "youtrack_outside_app", "manifest.json", "comments.js")
		if err != nil {
			return err
		}
		line := uploadYoutrackApp(ctx, a, projectID, youtrackOutsideApp, pkg)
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
	attachment, err := youtrackHooksAttachment(ctx, read, remoteProjectID, app.ID)
	if err != nil {
		return probeError(err)
	}
	if attachment != "" && !repairAttached {
		return fail(409, "Check whether Fleet Outside Access is enabled in the bound YouTrack project")
	}
	if attachment == "" {
		line := call(ctx, "handoff_app_attach", youtrackAttachArgs{Project: remoteProjectID, App: youtrackRef{ID: app.ID}})
		if line.Outcome != contract.CallOutcomeOk {
			return setupError("attach Fleet Outside Access to the bound project", line)
		}
		attachment, err = youtrackHooksAttachment(ctx, call, remoteProjectID, app.ID)
		if err != nil {
			return err
		}
		if attachment == "" {
			return fail(503, "YouTrack does not show Fleet Outside Access attached to the bound project")
		}
	}
	line = call(ctx, "handoff_app_settings", youtrackSettingsArgs{
		Project: remoteProjectID, Configuration: attachment, Enabled: true, ProjectSettings: "{}",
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
