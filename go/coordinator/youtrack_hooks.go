// The webhook half of the YouTrack project handoff (docs/designs/fleet-connections.md §8, Handoff hooks):
// youtrack_hooks_connect installs Fleet's fleet-handoff app (youtrack_app/) in YouTrack, attaches it to the bound
// project, writes a fresh bearer into the app's secret setting and rotates the binding verifier. The bearer and the
// edge access secret go from this process to YouTrack through the gateway only: no reply, error, audit row or log
// line carries them.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"embed"
	"errors"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

//go:embed youtrack_app/manifest.json youtrack_app/settings.json youtrack_app/handoff.js youtrack_app/entity-extensions.json youtrack_app/review.js youtrack_app/review-tag-removed.js
var youtrackAppFiles embed.FS

// youtrackAppVersion: the version of the embedded package; a different installed version is replaced.
var youtrackAppVersion = func() string {
	raw, _ := youtrackAppFiles.ReadFile("youtrack_app/manifest.json")
	manifest, _ := jsonAs[struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}](raw)
	if manifest.Name != youtrackAppName || manifest.Version == "" {
		panic("youtrack_app/manifest.json must name " + youtrackAppName + " and a version")
	}
	return manifest.Version
}()

const youtrackAppName = "fleet-handoff" // the catalogue's handoff_app path names it too

func init() { op("youtrack_hooks_connect", youtrackHooksConnect) }

// youtrackAppPackage: the app as the ZIP YouTrack imports, manifest.json at its root; the same bytes on every build.
func youtrackAppPackage() ([]byte, error) {
	return zipYoutrackApp(youtrackAppFiles, "youtrack_app", "manifest.json", "settings.json", "handoff.js", "entity-extensions.json", "review.js", "review-tag-removed.js")
}

func zipYoutrackApp(files embed.FS, dir string, names ...string) ([]byte, error) {
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, name := range names {
		raw, err := files.ReadFile(dir + "/" + name)
		if err != nil {
			return nil, err
		}
		f, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(raw); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// youtrackImport uploads the app package as the one multipart part of the gateway's upload tool.
var youtrackImport = func(ctx context.Context, a *App, project string, pkg []byte) contract.CallLine {
	return uploadYoutrackApp(ctx, a, project, youtrackAppName, pkg)
}

func uploadYoutrackApp(ctx context.Context, a *App, project, name string, pkg []byte) contract.CallLine {
	token, release, err := readTokenForActor(ctx, a, youtrackConnection, project, youtrackActor)
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: strPtr("connection-unavailable")}
	}
	defer release()
	line := contract.GatewayUpload(ctx, gatewayTarget(token, false), youtrackConnection, "handoff_app_import", nil,
		contract.Upload{File: bytes.NewReader(pkg), Size: int64(len(pkg)), Name: name + ".zip", MediaType: "application/zip", Sha256: sha256hex(pkg)})
	grantRefused(youtrackConnection, "handoff_app_import", line)
	return line
}

// youtrackHooksError: a failed step as the caller may read it. Provider text is never included: the settings call
// carries secrets, and a reply could echo them.
func youtrackHooksError(step string, line contract.CallLine) error {
	return youtrackAppError(step, line, "Run youtrack_hooks_connect again; it repeats every step safely")
}

func youtrackAppError(step string, line contract.CallLine, retry string) error {
	switch {
	case deref(line.ErrorCode) == "unknown-tool":
		return fail(403, "YouTrack connection needs project_apps and project_app_attach (connections_set_tools)")
	case line.Status == 403:
		return fail(403, "YouTrack refused to "+step+": the connection user needs Update Project, Update App Content and Create Comment in the bound project")
	case line.Outcome == contract.CallOutcomeUnknown:
		return fail(503, "YouTrack may or may not have applied: "+step+". "+retry)
	}
	return fail(503, "YouTrack could not "+step+" (status "+strconv.FormatInt(line.Status, 10)+", "+firstString(deref(line.ErrorCode), "no code")+")")
}

// The bodies of handoff_app_attach and handoff_app_settings; project and configuration are path fields.
type youtrackAttachArgs struct {
	Project string      `json:"project"`
	App     youtrackRef `json:"app"`
}

type youtrackSettingsArgs struct {
	Project         string `json:"project"`
	Configuration   string `json:"configuration"`
	Enabled         bool   `json:"enabled"`
	ProjectSettings string `json:"projectSettings"` // a JSON object as a string; holds the bearer and the edge secret
}

type youtrackApp struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

func youtrackHooksApp(ctx context.Context, call youtrackCall) (youtrackApp, bool, error) {
	return readYoutrackApp(ctx, call, "handoff_app")
}

func readYoutrackApp(ctx context.Context, call youtrackCall, tool string) (youtrackApp, bool, error) {
	line := call(ctx, tool, struct{}{})
	if line.Outcome != contract.CallOutcomeOk {
		if line.Status == 404 && deref(line.ErrorCode) == "http-404" {
			return youtrackApp{}, false, nil
		}
		return youtrackApp{}, false, youtrackHooksError("read the app", line)
	}
	app, ok := jsonAs[youtrackApp](line.Output)
	if !ok || !youtrackEntityID.MatchString(app.ID) {
		return youtrackApp{}, false, fail(503, "Invalid YouTrack app response")
	}
	return app, true, nil
}

// youtrackHooksAttachment: the id of the app's attachment to the project; empty when it is not attached.
func youtrackHooksAttachment(ctx context.Context, call youtrackCall, project, app string) (string, error) {
	line := call(ctx, "handoff_project_apps", map[string]string{"project": project})
	if line.Outcome != contract.CallOutcomeOk {
		return "", youtrackHooksError("list the project's apps", line)
	}
	rows, ok := jsonAs[[]struct {
		ID  string      `json:"id"`
		App youtrackRef `json:"app"`
	}](line.Output)
	if !ok {
		return "", fail(503, "Invalid YouTrack project apps response")
	}
	for _, row := range rows {
		if row.App.ID == app && youtrackEntityID.MatchString(row.ID) {
			return row.ID, nil
		}
	}
	return "", nil
}

// youtrackHooksLive: the binding at the caller's revision; a 409 names the current one.
func youtrackHooksLive(q *Request, r *contract.YoutrackHooksConnectRequest) (db.YoutrackBinding, error) {
	b, err := q.db().YoutrackBindingGet(q.ctx(), r.BindingId)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, errNotFound
	}
	if err != nil {
		return b, err
	}
	if b.Disconnected {
		return b, fail(409, "Binding is disconnected. Reconnect it with youtrack_project_connect first")
	}
	if int64(b.Revision) != r.BaseRevision {
		return b, fail(409, "Binding is at revision "+strconv.Itoa(int(b.Revision))+". Use it as baseRevision")
	}
	// The app's settings are one set per YouTrack project: one webhook URL and one bearer.
	shared, err := q.db().YoutrackBindingsForSelector(q.ctx(), db.YoutrackBindingsForSelectorParams{Instance: b.Instance, RemoteProjectID: b.RemoteProjectID})
	if err != nil {
		return b, err
	}
	for _, row := range shared {
		if row.ID == b.ID {
			continue
		}
		other, err := q.db().YoutrackBindingGet(q.ctx(), row.ID)
		if err != nil {
			return b, err
		}
		if !other.Disconnected {
			return b, fail(409, "Another connected binding uses this YouTrack project, and the app sends one project's signals to one binding")
		}
	}
	return b, youtrackGrant(q, b.ProjectID, len(b.IssueIds) == 0)
}

func youtrackHooksConnect(q *Request, r *contract.YoutrackHooksConnectRequest) (contract.YoutrackHooksConnectReply, error) {
	out := contract.YoutrackHooksConnectReply{BindingId: r.BindingId, AppVersion: youtrackAppVersion, Verify: []string{}}
	if !botIDPattern.MatchString(r.BindingId) || r.BaseRevision < 1 {
		return out, fail(400, "Expected a binding ID and its positive revision")
	}
	var b db.YoutrackBinding
	if err := q.app.store.Read(q.ctx(), q, func(s *Request) (err error) {
		b, err = youtrackHooksLive(s, r)
		return err
	}); err != nil {
		return out, err
	}
	out.WebhookUrl = siteOrigin() + youtrackHook + b.ID
	settings := map[string]string{"webhookUrl": out.WebhookUrl}
	if id, secret, ok := appsEdgeCredentials(); ok {
		settings["accessClientId"], settings["accessClientSecret"] = id, secret
	} else if strings.HasPrefix(out.WebhookUrl, "https://") {
		return out, fail(409, "The site's edge has no machine access yet. Run apps_edge_setup first")
	}
	ctx := q.ctx()
	call, release, err := youtrackBoundOpen(ctx, q.app, b)
	if err != nil {
		return out, err
	}
	defer release()

	app, found, err := youtrackHooksApp(ctx, call)
	if err != nil {
		return out, err
	}
	if !found || app.Version != youtrackAppVersion {
		pkg, err := youtrackAppPackage()
		if err != nil {
			return out, err
		}
		if line := youtrackImport(ctx, q.app, b.ProjectID, pkg); line.Outcome != contract.CallOutcomeOk {
			return out, youtrackHooksError("install the fleet-handoff app", line)
		}
		if app, found, err = youtrackHooksApp(ctx, call); err != nil {
			return out, err
		}
		if !found || app.Version != youtrackAppVersion {
			return out, fail(503, "YouTrack does not show the installed fleet-handoff app")
		}
		out.Installed = true
	}
	out.AppId = app.ID

	attachment, err := youtrackHooksAttachment(ctx, call, b.RemoteProjectID, app.ID)
	if err != nil {
		return out, err
	}
	if attachment == "" {
		line := call(ctx, "handoff_app_attach", youtrackAttachArgs{Project: b.RemoteProjectID, App: youtrackRef{ID: app.ID}})
		if line.Outcome != contract.CallOutcomeOk {
			return out, youtrackHooksError("attach the app to the project", line)
		}
		if attachment, err = youtrackHooksAttachment(ctx, call, b.RemoteProjectID, app.ID); err != nil {
			return out, err
		}
		if attachment == "" {
			return out, fail(503, "YouTrack does not show the app attached to the project")
		}
		out.Attached = true
	}

	// The whole settings object every time: stored secrets cannot be read back to merge with.
	bearer := randomToken()
	settings["bearer"] = bearer
	line := call(ctx, "handoff_app_settings", youtrackSettingsArgs{Project: b.RemoteProjectID, Configuration: attachment,
		Enabled: true, ProjectSettings: string(jsonBytes(settings))})
	if line.Outcome != contract.CallOutcomeOk {
		return out, youtrackHooksError("write the app's project settings", line)
	}
	state, _ := jsonAs[struct {
		IsActive bool `json:"isActive"`
		Missing  bool `json:"missingRequiredSettings"`
	}](line.Output)
	out.Active = state.IsActive && !state.Missing

	// YouTrack holds the new bearer from here; the old verifier answers until this commit. A failure leaves signals
	// refused (401) and the one-minute reconciliation working; the next run writes a new bearer and converges.
	err = q.app.store.Write(ctx, q, []string{GLOBAL, "project:" + b.ProjectID, "bot:" + b.BotID}, func(q *Request) error {
		if err := authorizeOp(q, "youtrack_hooks_connect"); err != nil {
			return err
		}
		saved, err := youtrackHooksLive(q, r)
		if err != nil {
			return err
		}
		next, err := q.db().YoutrackBindingConfigure(q.ctx(), db.YoutrackBindingConfigureParams{ID: saved.ID, Revision: saved.Revision,
			TokenSha256: sha256hex([]byte(bearer)), ReviewerUserID: saved.ReviewerUserID, ReviewerPerson: saved.ReviewerPerson,
			RemoteProjectKey: saved.RemoteProjectKey, IssueIds: saved.IssueIds, StartedMs: saved.StartedMs, CursorMs: saved.CursorMs,
			AgentHandoff: saved.AgentHandoff})
		if err != nil {
			return err
		}
		if err := q.db().YoutrackInboxCarry(q.ctx(), db.YoutrackInboxCarryParams{BindingID: saved.ID, PreviousRevision: saved.Revision,
			NextRevision: next, IssueIds: saved.IssueIds}); err != nil {
			return err
		}
		out.Revision = int64(next)
		return audit(q, "trigger:"+saved.ID, "youtrackBindingRevision", saved.Revision, next, auditExtra{ProjectID: &saved.ProjectID})
	})
	if refused := (*HTTPError)(nil); errors.As(err, &refused) {
		late := *refused
		late.Msg += ". YouTrack already holds a new bearer: signals answer 401 until a later youtrack_hooks_connect succeeds"
		return out, &late
	}
	if err != nil {
		return out, err
	}
	out.Verify = []string{
		"app_status {app: \"" + youtrackAppName + "\"}: the project's usage is active, not broken, with no required setting missing.",
		"Assign an issue of " + b.RemoteProjectKey + " to the connection user, or comment on a handed-off one as the reviewer: the bound trigger's run history shows the wake within seconds, not at the next minute.",
		"app_logs {app: \"" + app.ID + "\"}: no 'Fleet handoff webhook answered' warning after that change.",
	}
	return out, nil
}
