package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

func fleetBrowserCaptureGrant(t *testing.T, e *testCoordEnv) {
	const project, host = contract.ProductionBrowserProject, "fleet-browser-host"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `UPDATE host SET holder=$2 WHERE host_id=$1`, host, testOwnerEmail)
	settings := doc{"id": project, "name": "Fleet browser fixture", "contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker"},
		"execution": doc{"tools": []string{"browser"}}, "environments": []doc{{"hostId": host, "checkoutPath": "/invented/checkout"}}}
	content := doc{"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}
	var created struct{ Revision int }
	e.opInto(t, "project_create", doc{"id": project, "requestId": "fleet-browser-capture", "content": content}, e.ownerHeaders(), &created)
	// The release moves the policy of the code into the setting: once, for this project only, as a save would store it.
	policy := &contract.AgentSiteScreenshotSettings{TargetId: "web", Capture: true, Storage: "task", Read: "full-access"}
	settings["agentSiteAccess"] = contract.AgentSiteAccess{Mode: contract.AgentSiteAccessModeWeb, Screenshots: policy}
	migration, err := migrationFS.ReadFile("migrations/20261229T0524Z_fleet_site_screenshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, move, _ := strings.Cut(string(migration), "SELECT migration_save_changes('definition');")
	insert, head, _ := strings.Cut(move, ";\n")
	for range 2 {
		lifecycleSQL(t, e, insert)
		lifecycleSQL(t, e, head)
	}
	want, err := canonicalText(jsonBytes(content))
	if err != nil {
		t.Fatal(err)
	}
	var moved string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(concat_ws(' ', d.id, d.head, r.content_sha), ',') FROM definition d
		JOIN definition_revision r ON r.kind=d.kind AND r.id=d.id AND r.revision=d.head WHERE r.message LIKE 'Screenshot policy%'`).Scan(&moved); err != nil ||
		moved != fmt.Sprintf("%s %d %s", project, created.Revision+1, sha256Text(want)) {
		t.Fatalf("the moved policy: %q (%v)", moved, err)
	}
	created.Revision++
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	dir := filepath.Join(root, "project-browser")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, "site-agents.json")
	install := func(secret string) {
		t.Helper()
		if err := os.WriteFile(token, jsonBytes(doc{"clientId": "invented-fleet-id", "clientSecret": secret}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	install("invented-active-key")
	const other = "fleet-browser-other"
	e.opInto(t, "project_create", doc{"id": other, "requestId": other, "content": doc{"contextFiles": content["contextFiles"], "settings": doc{
		"id": other, "name": "Site without a target", "contextFiles": []string{"rules.md"}, "agentSiteAccess": doc{"mode": "web"}}}}, e.ownerHeaders(), &struct{}{})
	for id, missing := range map[string]bool{project: false, other: true} {
		code, ready := e.callJSON(t, "POST", "/api/ops/project_readiness", doc{"projectId": id, "mode": "status"}, e.ownerHeaders())
		if code != 200 || strings.Contains(string(jsonBytes(ready)), "Declare the site target") != missing {
			t.Fatalf("%s: only the built-in site needs no declared target: %d %s", id, code, jsonBytes(ready))
		}
	}
	var task struct{ ID string }
	e.opInto(t, "task_create", doc{"title": "Invented Fleet Live verification", "projectId": project,
		"completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	start := func(id, target, taskID string) (int, string) {
		t.Helper()
		body := doc{"projectId": project, "requestId": id, "role": "worker", "access": "read", "branch": false, "text": "Invented verification turn"}
		if target != "" {
			body["siteTargetId"] = target
		}
		if taskID != "" {
			body["taskId"] = taskID
		}
		status, out := e.callJSON(t, "POST", "/api/ops/session_start", body, e.ownerHeaders())
		run, _ := out["executionId"].(string)
		if status == 200 {
			if run == "" {
				t.Fatal("managed session did not queue a run")
			}
			// Stand in for placement. The session, task and frozen binding must all come from session_start.
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, run, host)
		}
		return status, run
	}
	if code, _ := start("unlinked", "web", ""); code != 403 {
		t.Fatalf("expected a taskless Fleet capture to be denied, got %d", code)
	}
	ask := func(run, target string, generation *string) contract.BrowserAccessReply {
		t.Helper()
		code, raw := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, contract.BrowserAccessRequest{
			ProjectId: project, Managed: new(true), ExecutionId: optStr(run), TargetId: optStr(target), Generation: generation,
		}, headers)
		if code != 200 {
			t.Fatalf("browser access returned %d", code)
		}
		return agentView[contract.BrowserAccessReply](raw)
	}
	code, implicitRun := start("implicit", "", task.ID)
	if code != 200 || isTrue(ask(implicitRun, "", nil).Capture) {
		t.Fatal("an implicit Fleet session must keep the legacy browser")
	}
	status, run := start("explicit", "web", task.ID)
	if status != 200 {
		t.Fatalf("explicit Fleet verification start returned %d", status)
	}
	if reply := ask(run, "", nil); !isTrue(reply.Managed) || reply.Production != nil {
		t.Fatal("a host without the capture-capable adapter received a verification grant")
	}
	capability := string(contract.CapabilityFleetProductionCaptureV1)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,payload) VALUES ($1,jsonb_build_object('capabilities',jsonb_build_array($2::text,$3::text)))
		ON CONFLICT(id) DO UPDATE SET payload=excluded.payload`, host, capability, string(contract.CapabilityProjectScreenshotPolicyV1))
	grant := ask(run, "web", nil)
	if !isTrue(grant.Capture) || grant.Production == nil || grant.Generation == nil ||
		grant.Production.Origin != contract.ProductionBrowserOrigin ||
		deref(grant.Production.ReadinessProbe.ExpectedIdentity) != contract.ProductionBrowserIdentity {
		t.Fatal("the authorized run did not receive the exact managed site-agents capture binding")
	}
	reserve := func(executionID string) (int, doc) {
		t.Helper()
		return e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, contract.ArtifactReserveRequest{
			ExecutionId: executionID, HostId: host, Name: "invented.png",
			MediaType: contract.SiteScreenshotMediaType, Sha256: sha256Text("invented"), Size: 8,
		}, headers)
	}
	if code, reply := reserve(implicitRun); code != http.StatusForbidden {
		t.Fatalf("the ordinary run reserved a protected screenshot: %d %v", code, reply)
	}
	if code, reply := reserve(run); code != http.StatusOK &&
		(code != http.StatusConflict || reply["message"] != "No reachable store in the project locations") {
		t.Fatalf("the explicit run failed before storage selection: %d %v", code, reply)
	}
	// Acceptance refuses a required file of a run that worked before it. A later look at the finished task keeps its files.
	for started, want := range map[string]int{"now()-interval '1 hour'": http.StatusConflict, "now()+interval '1 hour'": http.StatusOK} {
		lifecycleSQL(t, e, "UPDATE task SET accepted_at=now() WHERE id=$1", task.ID)
		lifecycleSQL(t, e, "UPDATE execution SET started_at="+started+" WHERE id=$1", run)
		if code, reply := e.callJSON(t, "POST", contract.RouteArtifactsDeclare.Path, contract.ArtifactDeclareRequest{ExecutionId: run, HostId: host, Name: "invented.png"}, headers); code != want {
			t.Errorf("a required file of a run from %s: %d %v, want %d", started, code, reply, want)
		}
		if code, reply := reserve(run); want == http.StatusOK && code != http.StatusOK && reply["message"] != "No reachable store in the project locations" {
			t.Errorf("saving a required file of a later run: %d %v", code, reply)
		}
		lifecycleSQL(t, e, "UPDATE task SET accepted_at=NULL WHERE id=$1", task.ID)
		lifecycleSQL(t, e, "UPDATE execution SET started_at=NULL, data=data-'requiredArtifacts' WHERE id=$1", run)
	}
	config := (siteAccessProject{}).sessionSiteAccess(project, "web", "worker")
	declared := config.Targets[0]
	if by, _, err := siteAccessOffer(project, declared); err != nil || by != "fleet" {
		t.Fatalf("ordinary declared Fleet web approval cannot use site-agents: %v", err)
	}
	unrelated := declared
	unrelated.Origin = "https://elsewhere.invalid"
	if _, missing := siteAccessToken(root, project, unrelated); missing == "" {
		t.Fatal("altered origin received the site-agents credential")
	}
	// The link alone cannot take the caller as far as the store, even for a large artifact.
	link := e.app.hubFileLink(e.ctx, &hubAuthContext{person: &Person{Email: testOwnerEmail, Owner: true}, connID: "invented-connection"},
		project, &Artifact{ID: "invented-image", ProjectID: ptr(project), MediaType: contract.SiteScreenshotMediaType})
	req := httptest.NewRequest(http.MethodGet, link.URL, nil)
	response := httptest.NewRecorder()
	e.app.agentHubFile(response, req, req.URL.Query().Get("file"))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("sensitive file link without an outside bearer returned %d", response.Code)
	}
	pngID := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
		VALUES($1,$2,'prod','h',1,$3,'marked.png',$4,$5,'stored')`, pngID, project, contract.SiteScreenshotMediaType, run, task.ID)
	// An agent lists a task's files by the task's code. A task of another project is refused, never listed as empty.
	listed, foreign := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,state)
		VALUES($1,$2,'prod','h',1,'text/plain','listed.txt',$3,$4,'stored')`, listed, project, run, task.ID)
	lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,$2,'Invented','queued',$3)", foreign, other, testOwnerEmail)
	var taskCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", task.ID).Scan(&taskCode); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]int{taskCode: http.StatusOK, task.ID: http.StatusOK, foreign: http.StatusBadRequest} {
		code, reply := e.callJSON(t, "POST", contract.RouteArtifactsList.Path, contract.HostArtifactListRequest{ExecutionId: run, HostId: host,
			Filter: &contract.HostArtifactListFilter{TaskId: &ref}}, headers)
		if code != want || want == http.StatusOK && !strings.Contains(string(jsonBytes(reply)), listed) {
			t.Errorf("files of task %s: %d %v, want %d", ref, code, reply, want)
		}
	}
	for _, person := range []*Person{
		{Email: "member@trial.test", Grants: []personGrant{{Kind: "project", ID: project}}},
		{Email: testOwnerEmail, Owner: true},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/results/"+pngID, nil)
		request.SetPathValue("id", pngID)
		err := e.app.store.Read(e.ctx, &Request{app: e.app, r: request, person: person}, func(q *Request) error {
			_, err := resultBytes(q)
			return err
		})
		code, _, _ := errorAnswer(err)
		if !person.Owner && code != 404 || person.Owner && code != 503 {
			t.Fatalf("ordinary result authorization owner=%v returned %d (owner reaches missing-copy check): %v", person.Owner, code, err)
		}
	}
	if other := ask(run, "other", nil); other.Production != nil || isTrue(other.Capture) {
		t.Fatal("the grant crossed targets")
	}
	if check := ask(run, "web", grant.Generation); !isTrue(check.Capture) || check.Production != nil {
		t.Fatal("current capture generation did not revalidate without credentials")
	}
	install("invented-rotated-key")
	if check := ask(run, "web", grant.Generation); check.Generation != nil || isTrue(check.Capture) {
		t.Fatal("credential rotation left the old capture grant active")
	}

	saveSettings := func(requestID string) {
		t.Helper()
		e.opInto(t, "project_update", doc{"projectId": project, "requestId": requestID,
			"baseRevision": created.Revision, "content": content}, e.ownerHeaders(), &created)
	}
	// The setting rules the captures of the built-in site, and everything else stays as without a declaration.
	// An agent on the machine login with full access is not a person, and only a person decides what may be captured.
	roster, err := os.ReadFile(e.app.peopleFile)
	if err == nil {
		err = os.WriteFile(e.app.peopleFile, append(bytes.TrimSuffix(bytes.TrimSpace(roster), []byte("]")),
			`,{"email":"site-agents","name":"Agents","roles":["operator","architect"],"grants":[{"kind":"*"}],"accessCommonName":"invented.access"}]`...), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	policy.Storage = "project"
	if code, reply := e.callJSON(t, "POST", "/api/ops/project_update", doc{"projectId": project, "requestId": "fleet-browser-machine-policy",
		"baseRevision": created.Revision, "content": content}, map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": "invented.access"}); code != 403 ||
		!strings.Contains(js(reply), "acting in person") {
		t.Fatalf("the machine login changed the screenshot policy: %d %v", code, reply)
	}
	for _, on := range []bool{false, true} {
		if policy.Capture, policy.Storage = on, "off"; on {
			policy.Storage = "task"
		}
		saveSettings("fleet-browser-builtin-policy-" + strconv.FormatBool(on))
		status, run = start("builtin-policy-"+strconv.FormatBool(on), "web", task.ID)
		if reply := ask(run, "web", nil); status != 200 || reply.Production == nil || isTrue(reply.Capture) != on {
			t.Fatalf("the setting did not rule the captures of the built-in site: %d, want capture %v", status, on)
		}
		if code, reply := reserve(run); (code == http.StatusForbidden) == on {
			t.Fatalf("storage with capture %v: %d %v", on, code, reply)
		}
	}
	if _, run := start("builtin-policy-implicit", "", task.ID); isTrue(ask(run, "", nil).Managed) {
		t.Fatal("the screenshot setting took the built-in browser from a run that names no target")
	}

	config.Screenshots = policy // a target declared as web replaces the built-in one and takes over its policy
	config.DefaultTargetId = ptr(declared.Id)
	config.Targets[0].ExplicitSessionOnly = new(true)
	config.Targets = append(config.Targets, contract.AgentSiteTarget{
		Id: "session-only", Origin: unrelated.Origin, ExplicitSessionOnly: new(true),
		Scope: contract.AgentSiteAccessScopeVerifyReadOnly, AuthKind: contract.AgentSiteAuthKindNone,
		Roles: declared.Roles, Probe: contract.AgentSiteProbe{Path: "/", Method: contract.AgentSiteProbeMethodGET, ExpectedStatus: 200},
	})
	settings["agentSiteAccess"] = config
	saveSettings("fleet-browser-declared")
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data)
		VALUES ('fleet-browser-web','problem:invented:fleet-browser-web','direct','fleet','Invented','{}')`)
	var approval struct{ QuestionId string }
	e.opInto(t, "problem_escalate", doc{"id": "fleet-browser-web", "kind": "authority", "text": "Invented reason",
		"siteAccessTargets": []string{"fleet/web", "fleet/session-only"}}, e.ownerHeaders(), &approval)
	e.opInto(t, "question_answer", doc{"questionId": approval.QuestionId, "answer": approveSiteAccess}, e.ownerHeaders(), &doc{})
	if code, _ := start("declared-unlinked", "web", ""); code != 403 {
		t.Fatalf("declared Fleet verification accepted an unlinked session: %d", code)
	}
	for _, target := range []string{"web", "session-only"} {
		if code, _ := e.callJSON(t, "POST", "/api/ops/task_create", doc{"title": "Invented task with session-only site",
			"projectId": project, "completionRequirements": doc{"visualImpact": "nonvisual", "siteTargetId": target}}, e.ownerHeaders()); code != 409 {
			t.Fatalf("%s accepted a task default: %d", target, code)
		}
	}
	if code, _ := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, contract.BrowserAccessRequest{
		ProjectId: project, Managed: new(true), TargetId: ptr("web"), Pass: new(true),
	}, headers); code != 403 {
		t.Fatalf("declared Fleet verification accepted a standalone site pass: %d", code)
	}
	status, run = start("declared-explicit", "web", task.ID)
	if status != 200 {
		t.Fatalf("explicit declared Fleet verification start returned %d", status)
	}
	grant = ask(run, "web", nil)
	if !isTrue(grant.Capture) || grant.Production == nil || grant.Generation == nil {
		t.Fatal("approved declared target did not issue the managed capture grant")
	}
	otherStatus, otherRun := start("unrelated-site-before-policy", "session-only", task.ID)
	otherGrant := ask(otherRun, "session-only", nil)
	if otherStatus != 200 || otherGrant.Production == nil || otherGrant.Generation == nil || isTrue(otherGrant.Capture) {
		t.Fatal("the unrelated target did not receive its ordinary access")
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET payload = jsonb_set(payload, '{capabilities}', (payload->'capabilities') - $2::text) WHERE id=$1`,
		host, string(contract.CapabilityProjectScreenshotPolicyV1))
	oldStatus, oldRun := start("configured-policy-old-host", "web", task.ID)
	if reply := ask(oldRun, "web", nil); oldStatus != 200 || reply.Production != nil || isTrue(reply.Capture) {
		t.Fatal("an older host enforced the settings without advertising the policy capability")
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET payload = jsonb_set(payload, '{capabilities}', payload->'capabilities'||jsonb_build_array($2::text)) WHERE id=$1`,
		host, string(contract.CapabilityProjectScreenshotPolicyV1))
	config.Screenshots = &contract.AgentSiteScreenshotSettings{TargetId: "web", Storage: "off", Read: "off"}
	saveSettings("fleet-browser-disable-capture-and-retention")
	if reply := ask(otherRun, "session-only", otherGrant.Generation); deref(reply.Generation) != *otherGrant.Generation || isTrue(reply.Capture) {
		t.Fatal("changing screenshots for web revoked the other target's generation")
	}
	if reply := ask(run, "web", grant.Generation); isTrue(reply.Capture) || reply.Generation != nil {
		t.Fatal("changing the project policy did not revoke the previous capture binding")
	}
	if code, reply := reserve(run); code != http.StatusForbidden {
		t.Fatalf("disabled retention admitted a new reservation: %d %v", code, reply)
	}
	trustedRead := fleetScreenshotReadContext(e.ctx, true)
	if _, _, err := artifactRead(trustedRead, e.app, pngID, nil); !errors.Is(err, errNotFound) {
		t.Fatalf("the retained original remained readable while reading was disabled: %v", err)
	}
	status, run = start("runtime-capture-disabled", "web", task.ID)
	if reply := ask(run, "web", nil); status != 200 || reply.Production == nil || reply.Capture == nil || *reply.Capture {
		t.Fatal("disabling capture should retain the ordinary delegated site verification")
	}
	config.Screenshots.Capture, config.Screenshots.Storage, config.Screenshots.Read = true, "task", "full-access"
	saveSettings("fleet-browser-restore-capture-and-retention")
	if _, _, err := artifactRead(trustedRead, e.app, pngID, nil); errors.Is(err, errNotFound) {
		t.Fatal("restoring read access did not restore access to the same original")
	}
	status, run = start("runtime-capture-enabled", "web", task.ID)
	if reply := ask(run, "web", nil); status != 200 || !isTrue(reply.Capture) || reply.Production == nil {
		t.Fatal("the existing exact site grant did not pick up the owner's settings change")
	}
	config.Targets[0].Origin = unrelated.Origin
	saveSettings("fleet-browser-new-origin")
	status, run = start("runtime-unapproved-origin", "web", task.ID)
	if reply := ask(run, "web", nil); status != 200 || isTrue(reply.Capture) || reply.Production != nil {
		t.Fatal("changing the origin carried over the original capture grant")
	}
	config.Targets[0].Origin = declared.Origin
	saveSettings("fleet-browser-restore-origin")
	status, run = start("declared-implicit", "", task.ID)
	if status != 200 {
		t.Fatalf("ordinary Fleet session start returned %d", status)
	}
	if reply := ask(run, "", nil); !isTrue(reply.Managed) || reply.Production != nil {
		t.Fatal("the declared default handed site-agents to an implicit session")
	}
	// A run queued before implicit selection was fenced may already hold this binding.
	lifecycleSQL(t, e, `UPDATE execution SET data = data || $2::jsonb WHERE id=$1`, run, jsonBytes(doc{
		"siteTargetId": declared.Id, "siteBinding": runSiteBinding{Target: &declared, Generation: *grant.Generation},
	}))
	if reply := ask(run, "web", nil); reply.Production != nil || reply.Generation != nil {
		t.Fatal("an older implicit binding bypassed the run authority check")
	}
}

// sitePassKeepsTheKey: a host gets a site's session and never its key, the key reaches the declared origin only, and a
// session is signed in to again before it ends and as soon as its grant changes.
func sitePassKeepsTheKey(t *testing.T, e *testCoordEnv) {
	const project, host, key = "site-pass-project", "site-pass-host", "invented-site-key"
	strangers := 0
	stranger := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { strangers++ }))
	defer stranger.Close()
	var signIns []string // the key of each sign-in
	life, redirect := [2]time.Duration{0, 24 * time.Hour}, false
	openProbe, rootSignIn, rootStatus := false, false, 0
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirect {
			http.Redirect(w, r, stranger.URL+"/login", http.StatusFound)
			return
		}
		if openProbe && r.URL.Path != "/" { // Access lets the readiness page through and signs nobody in
			w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if rootSignIn {
			http.Redirect(w, r, "https://invented.cloudflareaccess.com/login", http.StatusFound)
			return
		}
		if rootStatus != 0 {
			w.WriteHeader(rootStatus)
			return
		}
		signIns = append(signIns, r.Header.Get("CF-Access-Client-Secret"))
		now := time.Now()
		claims := jsonBytes(doc{"iat": now.Add(life[0]).Unix(), "exp": now.Add(life[1]).Unix(), "n": len(signIns)})
		http.SetCookie(w, &http.Cookie{Name: siteSessionCookie, Value: "invented." + base64.RawURLEncoding.EncodeToString(claims) + ".session", Path: "/", HttpOnly: true, Secure: true})
		if openProbe {
			w.WriteHeader(http.StatusNotFound)
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer site.Close()
	client := *site.Client()
	client.CheckRedirect = siteSignInClient.CheckRedirect
	shipped := siteSignInClient
	siteSignInClient = &client
	defer func() { siteSignInClient = shipped }()

	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `UPDATE host SET holder=$2 WHERE host_id=$1`, host, testOwnerEmail)
	target := func(id, kind string) doc {
		out := doc{"id": id, "origin": site.URL, "scope": "operator", "roles": []string{"worker"}, "authKind": kind,
			"probe": doc{"path": "/api/health", "method": "GET", "expectedStatus": 200}}
		if kind != "none" {
			out["expectedIdentity"] = "ok"
			out["probe"].(doc)["identityField"] = "status"
		}
		return out
	}
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": "Site fixture", "contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker"},
			"agentSiteAccess": doc{"mode": "web", "targets": []doc{target("dev", "cloudflare_access"), target("open", "none"), target("header", "verification_header")}},
			"execution":       doc{"tools": []string{"browser"}},
			"environments":    []doc{{"hostId": host, "checkoutPath": "/invented/checkout"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &doc{})
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	install := func(value string) {
		t.Helper()
		dir := filepath.Join(root, "project-browser")
		grant := func(id, kind string, names doc) []byte {
			return jsonBytes(doc{"target": target(id, kind), "profiles": doc{"worker": "coding-worker"}, "generation": strings.Repeat("g", 32), "accessFile": "site.env", "headers": names})
		}
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "site.env"), []byte("ID=invented-id\nKEY="+value+"\n"), 0o600),
			os.WriteFile(filepath.Join(dir, project+".dev.grant.json"), grant("dev", "cloudflare_access", doc{"CF-Access-Client-Id": "ID", "CF-Access-Client-Secret": "KEY"}), 0o600),
			os.WriteFile(filepath.Join(dir, project+".header.grant.json"), grant("header", "verification_header", doc{"X-Invented": "KEY"}), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	install(key)
	// A grant that ends soon is a finding 30 days before, also while no host has checked the site.
	headerGrant, siteCause := filepath.Join(root, "project-browser", project+".header.grant.json"), "problem:agent-site-access:"+project+":header"
	var dated doc
	if raw, err := os.ReadFile(headerGrant); err != nil || json.Unmarshal(raw, &dated) != nil {
		t.Fatalf("the grant file: %v", err)
	}
	for _, days := range []int{60, 20} {
		end, found, want := time.Now().AddDate(0, 0, days), "", ""
		dated["expiresAt"] = end.UnixMilli()
		if days < 30 {
			want = "Agent Site Access for " + site.URL + " ends on " + end.UTC().Format(time.DateOnly) + ". The owner renews"
		}
		if err := errors.Join(os.WriteFile(headerGrant, jsonBytes(dated), 0o600), e.app.reconcileProjectSiteProblems(e.ctx)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(string_agg(text,' '),'') FROM problem WHERE cause=$1 AND closed_at IS NULL", siteCause).Scan(&found); err != nil || !strings.Contains(found, want) || (want == "") != (found == "") {
			t.Errorf("a grant that ends in %d days: %q (%v), want %q", days, found, err, want)
		}
	}
	lifecycleSQL(t, e, "DELETE FROM problem WHERE cause=$1", siteCause)
	install(key)
	ask := func(id string, more doc) (int, contract.BrowserAccessReply, string) {
		t.Helper()
		body := doc{"managed": true, "projectId": project, "targetId": id}
		for k, v := range more {
			body[k] = v
		}
		code, raw := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, body, headers)
		text := string(jsonBytes(raw))
		if strings.Contains(text, "invented-site-key") || strings.Contains(text, "invented-id") {
			t.Errorf("target %s %v: the answer carries the site's key", id, more)
		}
		return code, agentView[contract.BrowserAccessReply](raw), rawText(jsonBytes(raw["message"]))
	}
	pass := func(more doc) string {
		t.Helper()
		body := doc{"pass": true}
		for k, v := range more {
			body[k] = v
		}
		code, reply, message := ask("dev", body)
		if code != 200 || reply.Pass == nil || reply.Pass.Origin != site.URL || reply.Production != nil {
			t.Fatalf("pass: %d %s", code, message)
		}
		if left := reply.Pass.ValidUntil - nowMs(); life[1] == 24*time.Hour && left < (12*time.Hour-time.Minute).Milliseconds() {
			t.Errorf("a pass with %d ms left", left)
		}
		return reply.Pass.Cookie
	}

	// A trace of the call tells its database work from each outside sign-in request, all under the route's server span,
	// which obs.Handler installs as in main.go.
	plain := e.server
	e.server = httptest.NewServer(obs.Handler(plain.Config.Handler, spanName))
	defer func() { e.server.Close(); e.server = plain }()
	var mu sync.Mutex
	var spans []obs.Span
	obs.SetSink(func(s *obs.Span) {
		if strings.HasPrefix(s.Name, "site_access.") || s.Name == "POST "+contract.RouteBrowserAccess.Path {
			mu.Lock()
			defer mu.Unlock()
			spans = append(spans, *s)
		}
	})
	defer obs.SetSink(nil)
	var outside, signIn time.Duration // of the last traced call: what the latency rule leaves out, and its sign-in spans
	traced := func(call string, want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		var parts []string
		if n := len(spans); n > 0 {
			route := spans[n-1] // it ends last
			ns, _ := strconv.ParseInt(route.Attrs["fleet.outside_wait_ns"], 10, 64)
			outside, signIn = time.Duration(ns), 0
			for _, s := range spans[:n-1] {
				if s.TraceID == route.TraceID && s.ParentSpanID == route.SpanID {
					parts = append(parts, strings.TrimPrefix(s.Name, "site_access."))
					if strings.HasPrefix(s.Name, "site_access.sign_in") {
						signIn += time.Duration(s.DurationNs)
					}
				}
			}
		}
		if !slices.Equal(parts, want) {
			t.Errorf("child spans of %s: %v, want %v", call, parts, want)
		}
		spans = nil
	}

	// The executor's own check learns the outcome only.
	for _, id := range []string{"dev", "header"} {
		if code, reply, message := ask(id, nil); code != 200 || deref(reply.ReasonCode) != "verified" || reply.Production != nil {
			t.Errorf("check of %s: %d %v %s", id, code, deref(reply.ReasonCode), message)
		}
	}
	leftOut := func(call string) {
		t.Helper()
		if signIn <= 0 || outside < signIn {
			t.Errorf("%s leaves %v out of the latency rule, its sign-in took %v", call, outside, signIn)
		}
	}
	spans = nil
	ask("dev", nil)
	traced("the executor's check", "database", "sign_in")
	leftOut("the executor's check")
	signIns, spans = nil, nil
	first := pass(nil)
	traced("a new pass", "database", "sign_in", "database")
	leftOut("a new pass")
	pass(nil)
	traced("a kept pass", "database", "database")
	if pass(nil) != first || pass(doc{"renew": true}) != first || len(signIns) != 1 {
		t.Errorf("a new pass was not kept: %d sign-ins", len(signIns))
	}
	for token, want := range map[string]string{first: "issued", "invented.other.session": "other", "": "absent"} {
		if got := e.app.sitePasses.known(token); got != want {
			t.Errorf("a request's Access token reads %q, want %q", got, want)
		}
	}
	var recorded string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(value::text || payload::text, ' ') FROM audit_log WHERE target=$1 AND field='pass'`,
		"site:"+project+"/dev").Scan(&recorded); err != nil || !strings.Contains(recorded, host) || strings.Contains(recorded, first) {
		t.Errorf("the record of a pass: %s, err %v", recorded, err)
	}
	install("invented-site-key-2")
	second := pass(nil)
	if second == first || !slices.Equal(signIns, []string{key, "invented-site-key-2"}) {
		t.Errorf("a changed credential kept the old pass: %d sign-ins", len(signIns))
	}
	// More than half of its life is over: still valid, renewed anyway.
	life = [2]time.Duration{-13 * time.Hour, 11 * time.Hour}
	install("invented-site-key-3")
	old := pass(nil)
	life = [2]time.Duration{0, 24 * time.Hour}
	if pass(nil) == old {
		t.Error("a pass in the second half of its life was handed out")
	}

	// The readiness page is open: the protected root gives the session, its status aside.
	openProbe = true
	install("invented-site-key-open")
	signIns = nil
	if pass(nil) == "" || !slices.Equal(signIns, []string{"invented-site-key-open"}) {
		t.Errorf("an open readiness page: %d sign-ins at the root", len(signIns))
	}
	// The check of an Access target needs that sign-in too; a header target has none to prove.
	checks := func(id, want string) {
		t.Helper()
		if code, reply, message := ask(id, nil); code != 200 || deref(reply.ReasonCode) != want {
			t.Errorf("check of %s with an open readiness page: %d %q %s, want %s", id, code, deref(reply.ReasonCode), message, want)
		}
	}
	spans = nil
	checks("dev", "verified")
	traced("a check with an open readiness page", "database", "sign_in", "sign_in_root")
	rootStatus = http.StatusForbidden
	checks("dev", "auth_rejected")
	checks("header", "verified")
	// A busy or failing root says nothing about the credential: the host keeps its pass and asks later.
	install("invented-site-key-busy")
	for _, rootStatus = range []int{http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable} {
		checks("dev", "unexpected_status")
		if code, _, message := ask("dev", doc{"pass": true}); code != 503 {
			t.Errorf("a root that answers %d: %d %s", rootStatus, code, message)
		}
	}
	rootStatus, rootSignIn = 0, true
	checks("dev", "auth_rejected")
	install("invented-site-key-refused")
	if code, _, message := ask("dev", doc{"pass": true}); code != 409 || !strings.Contains(message, "refused the credential") {
		t.Errorf("a root that asks to sign in: %d %s", code, message)
	}
	openProbe, rootSignIn = false, false

	redirect = true
	install("invented-site-key-4")
	if code, _, message := ask("dev", doc{"pass": true}); code != 503 || !strings.Contains(message, "did not answer its check as declared") {
		t.Errorf("a redirecting site: %d %s", code, message)
	}
	if strangers != 0 {
		t.Error("the sign-in followed a redirect to another host")
	}
	redirect = false
	if err := os.Remove(filepath.Join(root, "project-browser", project+".dev.grant.json")); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"dev":    "the owner has not installed a grant for this site. Next: ",
		"open":   "needs no sign-in. Next: open it without a pass.",
		"header": "gives no session",
		"absent": "it declares dev, open, header. Next: use one of these.",
	} {
		if code, _, message := ask(id, doc{"pass": true}); code < 400 || code >= 500 || !strings.HasPrefix(message, "No pass for project "+project+", target "+id+": ") || !strings.Contains(message, want) {
			t.Errorf("refusal for %s: %d %s", id, code, message)
		}
	}
	// One approval by the owner, asked from another project's Problem, opens targets without a grant file. A file stays as
	// it is, each site has a token of its own, and a revoked grant is asked for again.
	token := func(file, id, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "project-browser", file), jsonBytes(doc{"clientId": id, "clientSecret": value}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data) VALUES ('site-problem','problem:invented:site','direct','fleet','Invented','{}')`)
	request := func(targets ...string) (int, string, string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/problem_escalate", doc{"id": "site-problem", "kind": "authority", "text": "Invented reason",
			"siteAccessTargets": targets}, e.ownerHeaders())
		return code, rawText(jsonBytes(reply["questionId"])), rawText(jsonBytes(reply["message"]))
	}
	approve := func(question string) (int, string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": question, "answer": approveSiteAccess}, e.ownerHeaders())
		return code, rawText(jsonBytes(reply["message"]))
	}
	dev, open, own := project+"/dev", project+"/open", project+".dev.access.json"
	token(own, "invented-id", "invented-site-key-5")
	if code, _, message := request(dev); code != 409 || !strings.Contains(message, "site-agents.json") {
		t.Errorf("without the account that opens Fleet: %d %s", code, message)
	}
	if err := os.Remove(filepath.Join(root, "project-browser", own)); err != nil {
		t.Fatal(err)
	}
	token("site-agents.json", "fleet-account", "invented-fleet-key")
	if code, _, message := request(dev, open); code != 409 || !strings.Contains(message, own) {
		t.Errorf("a site without its own token: %d %s", code, message)
	}
	token(own, "fleet-account", "invented-fleet-key")
	if code, _, message := request(dev); code != 409 || !strings.Contains(message, "opens Fleet") {
		t.Errorf("a site with the token of Fleet itself: %d %s", code, message)
	}
	token(own, "invented-id", "invented-site-key-5")
	// Another target uses the token: from a token file, then from a grant file the owner installed, expired or not.
	other := filepath.Join(root, "project-browser", "other-project.web")
	token("other-project.web.access.json", "invented-id", "invented-site-key-5")
	shared := func(name string) {
		t.Helper()
		if code, _, message := request(dev); code != 409 || !strings.Contains(message, "already opens other-project/web") {
			t.Errorf("a token shared through a %s file: %d %s", name, code, message)
		}
		if err := os.Remove(other + "." + name + ".json"); err != nil {
			t.Fatal(err)
		}
	}
	shared("access")
	otherGrant := jsonBytes(doc{"target": target("web", "cloudflare_access"), "accessFile": "site.env", "expiresAt": 1,
		"headers": doc{"CF-Access-Client-Id": "ID", "CF-Access-Client-Secret": "KEY"}})
	if err := os.WriteFile(other+".grant.json", otherGrant, 0o600); err != nil {
		t.Fatal(err)
	}
	shared("grant")
	otherBinding := jsonBytes(doc{"origin": "https://other.example.test", "accessFile": "site.env",
		"headers":        doc{"CF-Access-Client-Id": "ID", "CF-Access-Client-Secret": "KEY"},
		"readinessProbe": doc{"path": "/me", "method": "GET", "status": 200, "identityField": "login", "expectedIdentity": "agent"}})
	if err := os.WriteFile(other+".binding.json", otherBinding, 0o600); err != nil {
		t.Fatal(err)
	}
	shared("binding")
	code, question, message := request(dev, open, project+"/header")
	if code != 200 {
		t.Fatalf("one question for the sites of another project: %d %s", code, message)
	}
	var text string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question WHERE id=$1`, question).Scan(&text); err != nil ||
		!strings.Contains(text, "may act there") || !strings.Contains(text, "invented-id") || !strings.Contains(text, project+"/header exists") {
		t.Errorf("the question: %v %s", err, text)
	}
	// The second target cannot be opened any more: nothing is, and the owner can answer again.
	header, err := os.ReadFile(filepath.Join(root, "project-browser", project+".header.grant.json"))
	blocker := filepath.Join(root, "project-browser", project+".open.grant.json")
	if err := errors.Join(err, os.WriteFile(blocker, []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if code, message := approve(question); code != 409 {
		t.Errorf("an approval of a changed target: %d %s", code, message)
	}
	if code, _, message := ask("dev", doc{"pass": true}); code != 409 {
		t.Errorf("a refused approval opened a site: %d %s", code, message)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if code, message := approve(question); code != 200 {
		t.Fatalf("the owner's approval: %d %s", code, message)
	}
	signIns = nil
	pass(nil)
	token(own, "invented-id", "invented-site-key-6")
	pass(nil)
	if !slices.Equal(signIns, []string{"invented-site-key-5", "invented-site-key-6"}) {
		t.Errorf("an approved grant signed in %d times", len(signIns))
	}
	if code, reply, message := ask("open", nil); code != 200 || reply.Generation == nil {
		t.Errorf("an approved open site: %d %s", code, message)
	}
	if now, err := os.ReadFile(filepath.Join(root, "project-browser", project+".header.grant.json")); err != nil || string(now) != string(header) {
		t.Errorf("an approval changed the owner's grant file: %v", err)
	}
	if code, again, message := request(dev); code != 200 || again != question {
		t.Errorf("a granted site was asked for again: %d %s", code, message)
	}
	var grant string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM access_grant WHERE project_id=$1 AND state='ready' AND payload->'scope'->>'target'='dev'`, project).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if code, reply := e.callJSON(t, "POST", "/api/ops/access_grant_revoke", doc{"grant": grant}, e.ownerHeaders()); code != 200 {
		t.Fatalf("revoke: %d %v", code, reply)
	}
	if code, _, message := ask("dev", doc{"pass": true}); code != 409 {
		t.Errorf("a revoked grant still opens the site: %d %s", code, message)
	}
	code, again, message := request(dev)
	if code != 200 || again == question {
		t.Errorf("a revoked site asked for again: %d %s", code, message)
	}
	// An approval beside the owner's own file leaves the target to that file. When the file goes, it is asked for again.
	devFile := filepath.Join(root, "project-browser", project+".dev.grant.json")
	if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": again, "answer": declineOwnerAction}, e.ownerHeaders()); code != 200 {
		t.Fatalf("decline: %d %v", code, reply)
	}
	install("invented-site-key-7")
	code, beside, message := request(dev)
	if code != 200 {
		t.Fatalf("asked beside the owner's file: %d %s", code, message)
	}
	if code, message := approve(beside); code != 200 {
		t.Fatalf("approved beside the owner's file: %d %s", code, message)
	}
	if code, same, message := request(dev); code != 200 || same != beside {
		t.Errorf("asked again while the owner's file is in force: %d %s", code, message)
	}
	if err := os.Remove(devFile); err != nil {
		t.Fatal(err)
	}
	if code, fresh, message := request(dev); code != 200 || fresh == beside {
		t.Errorf("asked again without the owner's file: %d %s", code, message)
	}

	headers = map[string]string{"Authorization": "Bearer " + e.registerHost(t, "site-pass-guest")}
	lifecycleSQL(t, e, `UPDATE host SET holder='agents@trial.test' WHERE host_id='site-pass-guest'`)
	if code, _, message := ask("dev", doc{"pass": true}); code != 403 || !strings.Contains(message, "not held by the Fleet owner") {
		t.Errorf("a host of another person: %d %s", code, message)
	}
}

// slowClient takes a download no faster than one write per delay.
type slowClient struct {
	*httptest.ResponseRecorder
	delay time.Duration
}

func (s slowClient) Write(b []byte) (int, error) {
	time.Sleep(s.delay)
	return s.ResponseRecorder.Write(b)
}

// mcpGetLatency: what the latency rule reads from GET /mcp. The 405 of the absent stream is a refusal, so it is neither
// sample nor baseline; a file download counts without the time its client took the bytes, and names its phases.
func mcpGetLatency(t *testing.T, e *testCoordEnv) {
	const project, store, artifact, conn = "mcp-get-latency", "mcp-get-store", "mcp-get-artifact", "mcp-get-connection"
	const delay = 50 * time.Millisecond
	var created struct{ Revision int }
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings":     doc{"id": project, "name": "MCP GET fixture", "contextFiles": []string{}, "roles": doc{"worker": "coding-worker"}},
		"contextFiles": []doc{}}}, e.ownerHeaders(), &created)
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("invented")) }))
	defer objects.Close()
	secrets, origin := storeSecretsDir, e.app.agentHubOrigin
	storeSecretsDir, e.app.agentHubOrigin = t.TempDir(), "https://fleet.test"
	defer func() { storeSecretsDir, e.app.agentHubOrigin = secrets, origin }()
	if err := os.WriteFile(storeKeyFile(store), jsonBytes(storeKey{AccessKeyID: "invented", SecretAccessKey: "invented"}), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,'invented-host','b',$2,'reachable')`, store, objects.URL)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
		VALUES($1,$2,'prod','h',8,'text/plain','reply.txt','stored')`, artifact, project)
	lifecycleSQL(t, e, `INSERT INTO artifact_copy(artifact_id,store_id,project_id,state) VALUES($1,$2,$3,'verified')`, artifact, store, project)
	lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES('mcp-get-client','invented','{}')`)
	lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id)
		VALUES($1,$2,'invented','mcp-get-client','invented','')`, conn, testOwnerEmail)
	link := e.app.hubFileLink(e.ctx, &hubAuthContext{person: &Person{Email: testOwnerEmail, Owner: true}, connID: conn},
		project, &Artifact{ID: artifact, ProjectID: ptr(project), MediaType: "text/plain", Size: 8})

	var mu sync.Mutex
	var spans []obs.Span
	obs.SetSink(func(s *obs.Span) { mu.Lock(); defer mu.Unlock(); spans = append(spans, *s) })
	defer obs.SetSink(nil)
	handler := obs.Handler(e.server.Config.Handler, spanName)
	get := func(target string) (*httptest.ResponseRecorder, obs.Span, []string) {
		t.Helper()
		mu.Lock()
		spans = nil
		mu.Unlock()
		response := httptest.NewRecorder()
		handler.ServeHTTP(slowClient{response, delay}, httptest.NewRequest(http.MethodGet, target, nil))
		mu.Lock()
		defer mu.Unlock()
		var route obs.Span
		var parts []string
		for _, s := range spans {
			if s.Name == hubGetRoute {
				route = s
			} else if strings.HasPrefix(s.Name, "result.") {
				parts = append(parts, s.Name)
			}
		}
		return response, route, parts
	}

	response, route, _ := get("https://fleet.test/mcp")
	if response.Code != http.StatusMethodNotAllowed || route.Outcome != obs.Refused {
		t.Errorf("GET /mcp without a file: %d, outcome %q", response.Code, route.Outcome)
	}
	response, route, parts := get(link.URL)
	waited, _ := strconv.ParseInt(route.Attrs["fleet.outside_wait_ns"], 10, 64)
	if response.Code != http.StatusOK || response.Body.String() != "invented" || route.Outcome != obs.OK {
		t.Fatalf("download: %d %q, outcome %q", response.Code, response.Body.String(), route.Outcome)
	}
	if time.Duration(waited) < delay || uint64(waited) > route.DurationNs || !slices.Contains(parts, "result.transfer") {
		t.Errorf("download of %d ns: %d ns left out of latency, phases %v", route.DurationNs, waited, parts)
	}
}
