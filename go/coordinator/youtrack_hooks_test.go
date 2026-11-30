package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
)

const ytTestEdgeSecret = "invented-edge-access-secret-0123456789"

// ytHooksProvider: the fake YouTrack's apps: one installed package, its project attachments and their settings.
type ytHooksProvider struct {
	*ytTestProvider
	version      string            // installed fleet-handoff version; empty when not installed
	attachments  map[string]string // project -> attachment id
	settings     map[string]string // the last written project settings
	imports      int
	failSettings bool
}

func (f *ytHooksProvider) open(_ context.Context, _ *App, _ string) (youtrackCall, func(), error) {
	return f.call, func() {}, nil
}

func (f *ytHooksProvider) call(ctx context.Context, tool string, args any) contract.CallLine {
	ok := func(v any) contract.CallLine {
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(v)}
	}
	switch tool {
	case "handoff_app":
		if f.version == "" {
			return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 404, ErrorCode: strPtr("http-404")}
		}
		return ok(map[string]string{"id": "150-1", "name": youtrackAppName, "version": f.version})
	case "handoff_project_apps":
		rows := []map[string]any{{"id": "151-9", "app": youtrackRef{ID: "150-7"}}}
		if id := f.attachments[args.(map[string]string)["project"]]; id != "" {
			rows = append(rows, map[string]any{"id": id, "app": youtrackRef{ID: "150-1"}})
		}
		return ok(rows)
	case "handoff_app_attach":
		f.attachments[args.(youtrackAttachArgs).Project] = "151-1"
		return ok(youtrackRef{ID: "151-1"})
	case "handoff_app_settings":
		m := args.(youtrackSettingsArgs)
		if f.failSettings || m.Configuration != "151-1" || !m.Enabled {
			return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 400, ErrorCode: strPtr("http-400")}
		}
		f.settings = map[string]string{}
		if json.Unmarshal([]byte(m.ProjectSettings), &f.settings) != nil {
			return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 400}
		}
		return ok(map[string]any{"id": "151-1", "enabled": true, "isActive": true, "missingRequiredSettings": false})
	}
	return f.ytTestProvider.call(ctx, tool, args)
}

func TestYoutrackHooksConnectPostgres(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	provider := &ytHooksProvider{ytTestProvider: &ytTestProvider{issues: map[string]youtrackIssue{}, events: map[string][]youtrackActivity{}},
		attachments: map[string]string{}}
	oldOpen, oldImport := youtrackOpen, youtrackImport
	youtrackOpen = provider.open
	youtrackImport = func(_ context.Context, _ *App, _ string, pkg []byte) contract.CallLine {
		archive, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
		if err != nil || len(archive.File) != 3 || archive.File[0].Name != "manifest.json" {
			t.Errorf("app package: %v", err)
		}
		provider.imports++
		provider.version = youtrackAppVersion
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(youtrackRef{ID: "150-1"})}
	}
	t.Cleanup(func() { youtrackOpen, youtrackImport = oldOpen, oldImport })
	secrets := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", secrets)
	if err := os.MkdirAll(filepath.Join(secrets, "apps"), 0o700); err != nil {
		t.Fatal(err)
	}

	var created json.RawMessage
	e.opInto(t, "project_create", map[string]any{"requestId": "create-yt-hooks", "id": "yt-hooks",
		"content": map[string]any{"settings": map[string]any{"id": "yt-hooks", "name": "yt-hooks", "contextFiles": []string{"rules.md"}}, "contextFiles": []any{map[string]any{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &created)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack", Intake: "all",
			Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{"yt-hooks"}}})
	}); err != nil {
		t.Fatal(err)
	}
	provider.issues[ytTestFirst] = ytTestIssue(ytTestFirst, ytTestProject, ytTestReviewer, nowMs())
	bindingID := newID()
	var bound contract.YoutrackProjectConnectReply
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: bindingID, ProjectId: "yt-hooks",
		YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestFirst}, ReviewerUserId: strPtr(ytTestReviewer), ReviewerPerson: testOwnerEmail,
		WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true}, e.ownerHeaders(), &bound)

	verifier := func() string {
		t.Helper()
		b, err := e.app.youtrackBinding(e.ctx, bindingID)
		if err != nil {
			t.Fatal(err)
		}
		return b.TokenSha256
	}
	hooks := func(base int64) (int, string) {
		t.Helper()
		return e.post(t, "/api/ops/youtrack_hooks_connect", jsonBytes(contract.YoutrackHooksConnectRequest{BindingId: bindingID, BaseRevision: base}), e.ownerHeaders())
	}

	// The public site needs the edge pair; nothing is written to YouTrack or the binding without it.
	if status, body := hooks(bound.Revision); status != 409 || provider.imports != 0 || verifier() != sha256hex([]byte(ytTestSecret)) {
		t.Fatalf("no edge access %d: %s", status, body)
	}
	if err := os.WriteFile(filepath.Join(secrets, "apps", "edge.env"), []byte("CF_ACCESS_CLIENT_ID=invented.access\nCF_ACCESS_CLIENT_SECRET="+ytTestEdgeSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A refused settings write leaves the verifier alone.
	provider.failSettings = true
	if status, body := hooks(bound.Revision); status != 503 || verifier() != sha256hex([]byte(ytTestSecret)) {
		t.Fatalf("refused settings %d: %s", status, body)
	}
	provider.failSettings = false

	status, body := hooks(bound.Revision)
	var first contract.YoutrackHooksConnectReply
	if status != 200 || json.Unmarshal([]byte(body), &first) != nil {
		t.Fatalf("cutover %d: %s", status, body)
	}
	bearer := provider.settings["bearer"]
	if first.Revision != bound.Revision+1 || first.Installed || !first.Active || first.AppId != "150-1" || provider.imports != 1 ||
		provider.settings["webhookUrl"] != "https://fleet.ufobe.com"+youtrackHook+bindingID || first.WebhookUrl != provider.settings["webhookUrl"] ||
		provider.settings["accessClientId"] != "invented.access" || provider.settings["accessClientSecret"] != ytTestEdgeSecret ||
		len(bearer) < 32 || verifier() != sha256hex([]byte(bearer)) || len(first.Verify) == 0 {
		t.Fatalf("cutover result %+v, settings keys %d, imports %d", first, len(provider.settings), provider.imports)
	}
	if rotated, err := e.app.youtrackBinding(e.ctx, bindingID); err != nil || !bound.AgentHandoff || !rotated.AgentHandoff {
		t.Fatalf("the verifier rotation reset agent handoff: %+v, %v", rotated, err)
	}
	if strings.Contains(body, bearer) || strings.Contains(body, ytTestEdgeSecret) {
		t.Fatal("the reply carries a secret")
	}

	// The workflow's request: the token in its own header, the readable issue key, the time the rule ran.
	signal := jsonBytes(map[string]any{"issueId": provider.issues[ytTestFirst].Key, "signal": "assignment", "revision": nowMs()})
	if status, body := e.post(t, youtrackHook+bindingID, signal, map[string]string{youtrackHookToken: bearer}); status != 202 {
		t.Fatalf("workflow signal %d: %s", status, body)
	}
	if status, _ := e.post(t, youtrackHook+bindingID, signal, map[string]string{youtrackHookToken: ytTestSecret}); status != 401 {
		t.Fatalf("discarded bearer answered %d", status)
	}

	// A stale revision names the current one; the current one repeats safely and rotates the bearer.
	if status, body := hooks(bound.Revision); status != 409 || !strings.Contains(body, "revision 2") {
		t.Fatalf("stale revision %d: %s", status, body)
	}
	status, body = hooks(first.Revision)
	var second contract.YoutrackHooksConnectReply
	if status != 200 || json.Unmarshal([]byte(body), &second) != nil || second.Installed || second.Attached || provider.imports != 1 ||
		second.Revision != first.Revision+1 || provider.settings["bearer"] == bearer || verifier() != sha256hex([]byte(provider.settings["bearer"])) {
		t.Fatalf("repeat %d: %s", status, body)
	}

	// One YouTrack project's app settings hold one webhook: a second connected binding on it stops the cutover.
	provider.issues[ytTestMissed] = ytTestIssue(ytTestMissed, ytTestProject, ytTestReviewer, nowMs())
	var sibling contract.YoutrackProjectConnectReply
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: newID(), ProjectId: "yt-hooks",
		YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestMissed}, ReviewerUserId: strPtr(ytTestReviewer), ReviewerPerson: testOwnerEmail,
		WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true}, e.ownerHeaders(), &sibling)
	if status, body := hooks(second.Revision); status != 409 || !strings.Contains(body, "Another connected binding") || provider.settings["bearer"] == "" ||
		verifier() != sha256hex([]byte(provider.settings["bearer"])) {
		t.Fatalf("shared YouTrack project %d: %s", status, body)
	}
}
