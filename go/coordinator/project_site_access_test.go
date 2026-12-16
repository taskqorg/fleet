package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func siteTestTarget() doc {
	return doc{
		"id": "production", "origin": "https://site.example", "roles": []string{"worker"},
		"scope": "verify_read_only", "authKind": "verification_header", "expectedIdentity": "test-verifier",
		"probe": doc{"path": "/api/verify", "method": "GET", "expectedStatus": 200, "identityField": "principal"},
	}
}

func siteTestBundle(site any) doc {
	settings := doc{"id": "site-test", "name": "Site test", "roles": doc{"worker": "coding-worker"},
		"contextFiles": []string{}, "environments": []doc{{"hostId": "site-host", "checkoutPath": "/invented/site"},
			{"hostId": "site-other", "checkoutPath": "/invented/site"}}, "execution": doc{"tools": []string{"browser"}}}
	if site != nil {
		settings["agentSiteAccess"] = site
	}
	return doc{"settings": settings, "contextFiles": []doc{}}
}

func TestAgentSiteAccessValidation(t *testing.T) {
	valid := func() doc { return doc{"mode": "web", "targets": []doc{siteTestTarget()}} }
	for _, tc := range []struct {
		name   string
		change func(site, target, probe doc)
	}{
		{"unknown mode", func(s, _, _ doc) { s["mode"] = "maybe" }},
		{"non-web with target", func(s, _, _ doc) { s["mode"] = "not_a_web_app" }},
		{"unknown default", func(s, _, _ doc) { s["defaultTargetId"] = "other" }},
		{"secret on target", func(_, t, _ doc) { t["headers"] = doc{"key": "invented-secret"} }},
		{"access file on probe", func(_, _, p doc) { p["accessFile"] = "/invented/private" }},
		{"unknown role", func(_, t, _ doc) { t["roles"] = []string{"admin"} }},
		{"duplicate role", func(_, t, _ doc) { t["roles"] = []string{"worker", "worker"} }},
		{"scope", func(_, t, _ doc) { t["scope"] = "write" }},
		{"auth kind", func(_, t, _ doc) { t["authKind"] = "cookie" }},
		{"http", func(_, t, _ doc) { t["origin"] = "http://site.example" }},
		{"userinfo", func(_, t, _ doc) { t["origin"] = "https://example@site.example" }},
		{"origin with slash", func(_, t, _ doc) { t["origin"] = "https://site.example/" }},
		{"default port", func(_, t, _ doc) { t["origin"] = "https://site.example:443" }},
		{"host rewrite", func(_, t, _ doc) { t["origin"] = "https://127.1" }},
		{"cross-origin probe", func(_, _, p doc) { p["path"] = "//other.example/check" }},
		{"path rewrite", func(_, _, p doc) { p["path"] = "/a/%2e%2e/verify" }},
		{"unsafe method", func(_, _, p doc) { p["method"] = "PATCH" }},
		{"missing status", func(_, _, p doc) { delete(p, "expectedStatus") }},
		{"invalid status", func(_, _, p doc) { p["expectedStatus"] = 999 }},
		{"null target list", func(s, _, _ doc) { s["targets"] = nil }},
		{"missing identity", func(_, t, _ doc) { delete(t, "expectedIdentity") }},
		{"missing identity field", func(_, _, p doc) { delete(p, "identityField") }},
		{"HEAD identity", func(_, _, p doc) { p["method"] = "HEAD" }},
		{"duplicate id", func(s, t, _ doc) { s["targets"] = []doc{t, siteTestTarget()} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := valid()
			target := site["targets"].([]doc)[0]
			tc.change(site, target, target["probe"].(doc))
			if _, err := projectBundle("site-test", siteTestBundle(site)); err == nil {
				t.Fatal("invalid setting accepted")
			}
		})
	}

	public := siteTestTarget()
	public["origin"], public["authKind"] = "https://site.example:8443", "none"
	delete(public, "expectedIdentity")
	public["probe"] = doc{"path": "/health", "method": "HEAD", "expectedStatus": 204}
	for _, site := range []any{nil, valid(), doc{"mode": "web", "targets": []doc{}},
		doc{"mode": "not_a_web_app"}, doc{"mode": "web", "targets": []doc{public}}} {
		bundle, err := projectBundle("site-test", siteTestBundle(site))
		if err != nil {
			t.Fatal(err)
		}
		normalized, unknown, err := projectSettings(recOf(bundle["settings"]))
		if err != nil || len(unknown) != 0 || (site == nil) != (normalized["agentSiteAccess"] == nil) {
			t.Fatalf("optional setting was not normalized: %v, %v", unknown, err)
		}
	}
}

func TestAgentSiteAccessRoleAndScope(t *testing.T) {
	roles := rawObject{"worker": jsonBytes("coding-worker"), "pm": jsonBytes("pm")}
	reader := siteTestTarget()
	operator := siteTestTarget()
	operator["id"], operator["scope"] = "operations", "operator"
	config, err := parseAgentSiteAccess(jsonBytes(doc{"mode": "web", "targets": []doc{reader, operator}}), roles)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		access, preferred, requested, role, profile string
		wantTarget, wantReason                      string
	}{
		{"read", "", "", "worker", "coding-worker", "production", ""},
		{"read", "operations", "", "worker", "coding-worker", "production", ""},
		{"read", "", "operations", "worker", "coding-worker", "", "scope_not_eligible"},
		{"write", "", "", "worker", "coding-worker", "", "target_selection_required"},
		{"write", "operations", "", "worker", "coding-worker", "operations", ""},
		{"write", "operations", "production", "worker", "coding-worker", "production", ""},
		{"write", "operations", "", "worker", "pm", "", "role_not_eligible"},
		{"write", "operations", "", "pm", "pm", "", "role_or_scope_not_eligible"},
	} {
		config.DefaultTargetId = optStr(tc.preferred)
		target, reason := selectSiteTarget(config, roles, "site-test", tc.role, tc.profile, tc.access, tc.requested)
		gotTarget := ""
		if target != nil {
			gotTarget = target.Id
		}
		if gotTarget != tc.wantTarget || reason != tc.wantReason {
			t.Errorf("%+v: target %q, reason %q", tc, gotTarget, reason)
		}
	}
	grant := siteAccessGrant{Target: config.Targets[0], Profiles: map[string]string{"worker": "coding-worker"}}
	if siteGrantMatches(grant, config.Targets[0], roles) {
		t.Fatal("read-only scope accepted without an approved site-enforced policy")
	}
	grant.SiteReadOnly = true
	expansion := config.Targets[0]
	expansion.Roles = []string{"worker", "pm"}
	if !siteGrantMatches(grant, config.Targets[0], roles) || siteGrantMatches(grant, expansion, roles) {
		t.Fatal("grant failed to distinguish original scope from role expansion")
	}
}

func TestAgentSiteAccessSelectsSameOriginReadOnlyTargetsByID(t *testing.T) {
	roles := rawObject{"worker": jsonBytes("coding-worker")}
	public := siteTestTarget()
	public["id"], public["authKind"], public["expectedIdentity"] = "public", "cloudflare_access", "anonymous"
	public["probe"].(doc)["path"] = "/api/health"
	signedIn := siteTestTarget()
	signedIn["probe"].(doc)["path"] = "/api/auth/whoami"
	config, err := parseAgentSiteAccess(jsonBytes(doc{"mode": "web", "targets": []doc{public, signedIn}}), roles)
	if err != nil {
		t.Fatal(err)
	}
	if target, reason := selectSiteTarget(config, roles, "site-test", "worker", "coding-worker", "read", ""); target != nil || reason != "target_selection_required" {
		t.Fatalf("without selection got %v, %q", target, reason)
	}
	config.DefaultTargetId = optStr("public")
	for _, tc := range []struct{ requested, wantID, wantIdentity string }{
		{"", "public", "anonymous"},
		{"production", "production", "test-verifier"},
	} {
		target, reason := selectSiteTarget(config, roles, "site-test", "worker", "coding-worker", "read", tc.requested)
		if target == nil || reason != "" || target.Id != tc.wantID || deref(target.ExpectedIdentity) != tc.wantIdentity {
			t.Errorf("selection %q got %v, %q", tc.requested, target, reason)
		}
	}
}

func TestAgentSiteAccessReadiness(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	const (
		projectID = "site-test"
		targetID  = "production"
		hostID    = "site-host"
		otherID   = "site-other"
	)
	headers := func(host string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	}
	host, other, outside := headers(hostID), headers(otherID), headers("site-outside")
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	dir := filepath.Join(root, "project-browser")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, value []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := siteTestTarget()
	bundle := siteTestBundle(doc{"mode": "web", "targets": []doc{target}})
	target["accessFile"] = "/invented/private"
	create := doc{"id": projectID, "requestId": "site-create", "content": bundle}
	if status, _ := e.callJSON(t, "POST", "/api/ops/project_create", create, owner); status != http.StatusBadRequest {
		t.Fatalf("write accepted private material: %d", status)
	}
	delete(target, "accessFile")
	var version projectWriteResult
	e.opInto(t, "project_create", create, owner, &version)

	status := func(want contract.ProjectSetupCheckState, reason string) contract.ProjectReadinessReply {
		t.Helper()
		var out contract.ProjectReadinessReply
		e.opInto(t, "project_readiness", doc{"projectId": projectID, "mode": "status"}, owner, &out)
		if len(out.Hosts) != 0 || out.Setup == nil || out.SiteAccess == nil || len(out.SiteAccess.Targets) != 1 {
			t.Fatalf("invalid status: %+v", out)
		}
		got := out.SiteAccess.Targets[0]
		if got.State != want || got.ReasonCode != reason {
			t.Fatalf("target state %q/%q, want %q/%q", got.State, got.ReasonCode, want, reason)
		}
		return out
	}
	status(contract.ProjectSetupCheckStateMissing, "grant_missing")

	assertProblem := func(want int) {
		t.Helper()
		if err := e.app.reconcileProjectSiteProblems(e.ctx); err != nil {
			t.Fatal(err)
		}
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			open, err := q.db().ProblemsOpenOfSource(q.ctx(), projectSiteProblemSource)
			if len(open) != want {
				t.Errorf("open site access issues = %d, want %d", len(open), want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	assertProblem(1)
	assertProblem(1)

	private := doc{"target": target, "profiles": doc{"worker": "coding-worker"},
		"generation": "invented-test-generation-for-site-access", "siteReadOnly": true,
		"accessFile": "site.env", "headers": doc{"X-Site-Test-Token": "SITE_TOKEN"}}
	write("site-test.production.grant.json", jsonBytes(private))
	write("site.env", []byte("SITE_TOKEN=invented-site-secret\n"))
	status(contract.ProjectSetupCheckStateUnknown, "target_unverified")
	assertProblem(1)

	request := contract.BrowserAccessRequest{Managed: ptr(true), ProjectId: projectID, TargetId: ptr(targetID)}
	readGrant := func(headers map[string]string, request contract.BrowserAccessRequest) contract.BrowserAccessReply {
		t.Helper()
		code, response := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, request, headers)
		if code != http.StatusOK {
			t.Fatalf("browser access: HTTP %d", code)
		}
		return agentView[contract.BrowserAccessReply](response)
	}
	if denied := readGrant(outside, request); denied.Production != nil || denied.Generation != nil {
		t.Fatal("ungranted host received managed authority")
	}
	if legacy := readGrant(host, contract.BrowserAccessRequest{ProjectId: projectID}); legacy.Production != nil || legacy.ClientSecret != "" {
		t.Fatal("managed project fell back to legacy authority")
	}
	grant := readGrant(host, request)
	if grant.Production == nil || grant.Generation == nil || grant.IssuedAt == nil {
		t.Fatal("managed host did not receive the approved grant")
	}
	probe := contract.BrowserTargetObservation{ProjectId: projectID, TargetId: targetID, Generation: *grant.Generation,
		StartedAt: *grant.IssuedAt, CheckedAt: *grant.IssuedAt, ReasonCode: "verified"}
	poll := func(name string, headers map[string]string, active []string, checks ...contract.BrowserTargetObservation) {
		t.Helper()
		code, _ := e.callJSON(t, "POST", "/api/hosts/poll", contract.PollRequest{
			HostId: name, Platform: contract.PlatformLinux, BrowserTargets: checks, ActiveExecutions: active,
			Capabilities: []string{string(contract.CapabilityAgentSiteAccessV1)}}, headers)
		if code != http.StatusOK {
			t.Fatalf("poll: HTTP %d", code)
		}
	}
	poll("site-outside", outside, nil, probe)
	status(contract.ProjectSetupCheckStateUnknown, "target_unverified")
	poll(hostID, host, nil, probe)
	ready := status(contract.ProjectSetupCheckStateReady, "verified")
	assertProblem(0)
	// The project inherits the default pm role (T-FLT-1125), whose binding this fixture never verifies: the site check is
	// ready and nothing else but that PM binding holds Setup back.
	for _, c := range ready.Setup.Checks {
		if c.Kind == contract.ProjectSetupCheckKindAgentSiteAccess && c.State != contract.ProjectSetupCheckStateReady ||
			c.Kind != contract.ProjectSetupCheckKindPm && c.State != contract.ProjectSetupCheckStateReady && c.State != contract.ProjectSetupCheckStateNotApplicable {
			t.Fatalf("verified site did not flow to setup: %+v", ready.Setup)
		}
	}
	if deref(ready.SiteAccess.Targets[0].ObservedIdentity) != "test-verifier" {
		t.Fatalf("verified site did not flow to setup: %+v", ready.Setup)
	}

	update := func(requestID string) {
		t.Helper()
		var next projectWriteResult
		e.opInto(t, "project_update", doc{"projectId": projectID, "requestId": requestID, "baseRevision": version.Revision, "content": bundle}, owner, &next)
		version = next
	}
	bundle["settings"].(doc)["description"] = "Edited without changing the grant."
	update("site-description")
	status(contract.ProjectSetupCheckStateReady, "verified")
	var context contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": projectID}, owner, &context)
	if context.AgentSiteAccess == nil || context.Settings.AgentSiteAccess == nil || context.Content.Settings.AgentSiteAccess == nil ||
		context.Revision != version.Revision || context.Setup == nil || context.Setup.State != ready.Setup.State {
		t.Fatal("project_context omitted authored intent, readback, or setup")
	}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	var detail contract.ProjectDetailReply
	e.opInto(t, "project_detail", doc{"projectId": projectID}, owner, &detail)
	var view contract.ProjectViewReply
	e.opInto(t, "project_view", doc{"projectId": projectID}, owner, &view)
	var overview contract.ProjectsViewReply
	e.opInto(t, "projects_view", doc{}, owner, &overview)
	for _, x := range []*contract.ProjectSetup{detail.Setup, view.Setup, context.Setup} {
		if x == nil || x.State != ready.Setup.State {
			t.Fatal("readers disagree on setup state")
		}
	}
	if detail.Settings.AgentSiteAccess == nil || overview.Setup[projectID] != ready.Setup.State {
		t.Fatal("configuration or catalogue summary missing")
	}
	for _, v := range []any{context, detail, view, overview, ready} {
		if strings.Contains(string(jsonBytes(v)), "invented-site-secret") || strings.Contains(string(jsonBytes(v)), "site.env") ||
			strings.Contains(string(jsonBytes(v)), *grant.Generation) {
			t.Fatal("private grant material reached a public projection")
		}
	}

	runID, sessionID := newID(), newID()
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := sessionPut(q, &agentSession{ID: sessionID, ProjectID: projectID, Role: "worker", DirectedBy: testOwnerEmail, Access: "read"}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: runID, SessionID: sessionID, ProjectID: projectID, DirectedBy: testOwnerEmail,
			HostID: ptr(otherID), State: "running", CreatedAt: nowMs(), Dispatch: &agentDispatch{Access: ptr("read")},
			AgentConfig:     jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"}),
			ProjectSnapshot: jsonBytes(projectSnapshot{Settings: jsonBytes(context.Settings)})})
	})
	if err != nil {
		t.Fatal(err)
	}
	caller := func(want contract.ProjectSiteAccessAvailability) {
		t.Helper()
		err := e.app.store.Read(e.ctx, &Request{app: e.app, agent: "execution:" + runID}, func(q *Request) error {
			_, access := readProjectSetup(q, projectID, recOf(context.Settings))
			if access.ForCaller == nil || access.ForCaller.Availability != want {
				t.Errorf("caller readiness = %+v, want %q", access.ForCaller, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	poll(otherID, other, []string{runID})
	caller(contract.ProjectSiteAccessAvailabilityUnknown)
	runRequest := request
	runRequest.ExecutionId, runRequest.TargetId = &runID, nil
	if invalidRun := readGrant(host, runRequest); invalidRun.Generation != nil {
		t.Fatal("another host received a run's grant")
	}
	runGrant := readGrant(other, runRequest)
	if runGrant.Generation == nil || runGrant.IssuedAt == nil || runGrant.Production == nil {
		t.Fatal("selected run received no grant")
	}
	probe.ExecutionId, probe.StartedAt, probe.CheckedAt = &runID, *runGrant.IssuedAt, *runGrant.IssuedAt
	poll(otherID, other, []string{runID}, probe)
	caller(contract.ProjectSiteAccessAvailabilityAvailable)
	runRequest.TargetId, runRequest.Generation = ptr(targetID), runGrant.Generation
	if fence := readGrant(other, runRequest); fence.Generation == nil || fence.Production != nil {
		t.Fatal("generation validation returned no confirmation or included a credential")
	}

	write("site.env", []byte("SITE_TOKEN=invented-site-rotated\n"))
	if fence := readGrant(other, runRequest); fence.Generation != nil {
		t.Fatal("rotation kept the previous run lease")
	}
	status(contract.ProjectSetupCheckStateUnknown, "target_unverified")
	caller(contract.ProjectSiteAccessAvailabilityUnknown)
	oldProof := probe
	fresh := readGrant(host, request)
	probe.ExecutionId, probe.Generation, probe.StartedAt, probe.CheckedAt = nil, *fresh.Generation, *fresh.IssuedAt, *fresh.IssuedAt
	poll(hostID, host, nil, oldProof, probe)
	status(contract.ProjectSetupCheckStateReady, "verified")

	private["expiresAt"] = time.Now().Add(-time.Minute).UnixMilli()
	write("site-test.production.grant.json", jsonBytes(private))
	status(contract.ProjectSetupCheckStateBlocked, "credential_expired")
	assertProblem(1)
	bundle["settings"].(doc)["agentSiteAccess"] = doc{"mode": "not_a_web_app"}
	update("site-non-web")
	var noSite contract.ProjectReadinessReply
	e.opInto(t, "project_readiness", doc{"projectId": projectID, "mode": "status"}, owner, &noSite)
	if noSite.Setup == nil || len(noSite.SiteAccess.Targets) != 0 {
		t.Fatalf("non-web project generated a site finding: %+v", noSite)
	}
	for _, c := range noSite.Setup.Checks { // only the inherited pm role's unverified binding may remain (T-FLT-1125)
		if c.Kind != contract.ProjectSetupCheckKindPm && c.State != contract.ProjectSetupCheckStateNotApplicable {
			t.Fatalf("non-web project generated a site finding: %+v", noSite.Setup)
		}
	}
	assertProblem(0)
	var queued contract.ProjectReadinessReply
	e.opInto(t, "project_readiness", doc{"projectId": projectID}, owner, &queued)
	if len(queued.Hosts) != 2 || queued.Hosts[0].ExecutionId == nil || queued.Hosts[1].ExecutionId == nil {
		t.Fatal("default readiness no longer queues one check per host")
	}
}

func TestProblemSiteAccessApprovalIncludesInstallationAndReusesQuestion(t *testing.T) {
	previousOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = previousOrigin })
	e := openTestCoordinator(t, false)
	const project, bot, run, session = "site-test", "invented-site-duty", "invented-site-run", "invented-site-session"
	legacy := siteTestTarget()
	next := siteTestTarget()
	next["id"], next["origin"] = "next", "https://next.site.example"
	extra := siteTestTarget()
	extra["id"], extra["origin"] = "extra", "https://extra.site.example"
	var version projectWriteResult
	e.opInto(t, "project_create", doc{"id": project, "requestId": "invented-site-approval-project",
		"content": siteTestBundle(doc{"mode": "web", "targets": []doc{legacy, next, extra}})}, e.ownerHeaders(), &version)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, session, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id)
		VALUES ($1,$2,'agent_run','running',$3,$4)`, run, project, session, bot)
	for _, id := range []string{"invented-comparison", "invented-same-grant"} {
		lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, owner_bot_id)
			VALUES ($1,$1,'test','test',$2,'Browser comparison denied',$3)`, id, project, bot)
	}
	task, taskSession, taskRun := newID(), newID(), newID()
	lifecycleTask(t, e, task, taskSession, taskRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE problem SET work=(SELECT code FROM task WHERE id=$1) WHERE id='invented-comparison'`, task)
	asBot := func(operation string, args doc) (any, error) {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		return e.app.runOp(q, operation, jsonBytes(args), nil)
	}
	escalate := func(args doc) contract.ProblemEscalateReply {
		t.Helper()
		reply, err := asBot("problem_escalate", args)
		if err != nil {
			t.Fatal(err)
		}
		return reply.(contract.ProblemEscalateReply)
	}
	ask := doc{"id": "invented-comparison", "kind": "authority", "text": "Compare the old and next sites.",
		"siteAccessTargets": []string{"production", "next"}}
	first := escalate(ask)
	var list contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"questionId": first.QuestionId}, e.ownerHeaders(), &list)
	if len(list.Questions) != 1 {
		t.Fatalf("wanted one approval, got %+v", list)
	}
	card := list.Questions[0]
	for _, fragment := range []string{
		"Approval records consent only, without installing a grant", "PDS18", "$FLEET_SECRET_DIR/project-browser",
		"site-test.production.grant.json", "site-test.next.grant.json", "0600", "verify_read_only",
		"\"worker\":\"coding-worker\"", "generation", "siteReadOnly", "accessFile", "headers", "project_readiness",
	} {
		if !strings.Contains(card.Text, fragment) {
			t.Errorf("approval omits %q: %s", fragment, card.Text)
		}
	}
	if deref(card.AddressedTo) != testOwnerEmail {
		t.Fatalf("approval addressed to %q", deref(card.AddressedTo))
	}
	if deref(card.TaskId) != task {
		t.Fatalf("approval task = %q, want %q", deref(card.TaskId), task)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		row, data, _, err := telegramPrivateDecision(q, first.QuestionId, false)
		if err != nil {
			return err
		}
		kind := telegramDecisionKind(row, data)
		spec, err := telegramDecisionSpec(q, row, data, kind, "en", nil, "qp:", true)
		if err == nil && (kind != "act" || len(spec.Options) != 0 || !strings.Contains(spec.Summary, "without installing a grant") ||
			!strings.Contains(spec.FleetURL, "/home?question="+first.QuestionId)) {
			t.Errorf("Telegram should open the original question without approval buttons: %+v", spec)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertReuse := func(args doc) {
		t.Helper()
		if result := escalate(args); !isTrue(result.Reused) || result.QuestionId != first.QuestionId {
			t.Fatalf("request produced a second question: %+v", result)
		}
	}
	assertReuse(ask)
	answer := doc{"questionId": first.QuestionId, "answer": approveSiteAccess}
	if _, err := asBot("questions_answer", answer); err == nil {
		t.Fatal("delegated owner authority approved the grant")
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer",
		doc{"questionId": first.QuestionId, "answer": "Acknowledged"}, e.ownerHeaders()); status != http.StatusBadRequest {
		t.Fatalf("accepted an answer outside the offered choices: %d", status)
	}
	var answered contract.QuestionRow
	e.opInto(t, "questions_answer", answer, e.ownerHeaders(), &answered)
	var readiness contract.ProjectReadinessReply
	e.opInto(t, "project_readiness", doc{"projectId": project, "mode": "status"}, e.ownerHeaders(), &readiness)
	if readiness.SiteAccess == nil || len(readiness.SiteAccess.Targets) != 3 {
		t.Fatalf("missing target readiness: %+v", readiness)
	}
	for _, target := range readiness.SiteAccess.Targets {
		if target.ReasonCode != "grant_missing" {
			t.Errorf("approval unexpectedly changed readiness for %s: %s", target.TargetId, target.ReasonCode)
		}
	}
	assertReuse(doc{"id": "invented-comparison", "kind": "only-you", "text": "Install the approved grants."})
	assertReuse(doc{"id": "invented-same-grant", "kind": "authority", "text": "Use next again.", "siteAccessTargets": []string{"next"}})

	if _, err := asBot("problem_escalate", doc{"id": "invented-same-grant", "kind": "authority", "text": "Include extra.",
		"siteAccessTargets": []string{"next", "extra"}}); err == nil || !strings.Contains(err.Error(), "newly requested targets") {
		t.Fatalf("overlap should require narrowing the new request, got %v", err)
	}
	var count int
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE project_id=$1 AND kind='operator_decision'`, project).Scan(&count)
	if err != nil || count != 1 {
		t.Fatalf("questions after approval and follow-up = %d, err %v", count, err)
	}
}

func TestAgentSiteAccessIgnoresLateEvidence(t *testing.T) {
	now := time.Now().UnixMilli()
	target := agentView[contract.AgentSiteTarget](siteTestTarget())
	grant := siteGrantStatus{generation: strings.Repeat("a", 64)}
	base := contract.BrowserTargetObservation{ProjectId: "site-test", TargetId: target.Id, Generation: grant.generation,
		StartedAt: now - 3000, CheckedAt: now - 1000, ReasonCode: "verified"}
	newer := base
	newer.StartedAt, newer.CheckedAt, newer.ReasonCode = now-2000, now-1500, "identity_mismatch"
	host := projectSetupHost{id: "x", browser: []contract.BrowserTargetObservation{newer, base}}
	got := projectSiteTarget("site-test", target, grant, []projectSetupHost{host}, now)
	if got.State != contract.ProjectSetupCheckStateBlocked || got.ObservedIdentity != nil || got.ReasonCode != "identity_mismatch" {
		t.Fatalf("older success masked newer failure: %+v", got)
	}
	got = projectSiteTarget("site-test", target, grant, []projectSetupHost{host}, now+contract.SiteAccessEvidenceAge.Milliseconds())
	if got.State != contract.ProjectSetupCheckStateUnknown {
		t.Fatalf("expired evidence was treated as current: %+v", got)
	}
}

func TestAgentSiteAccessCaptureTargetIsReadEligible(t *testing.T) {
	roles := rawObject{"worker": jsonBytes("coding-worker"), "pm": jsonBytes("pm")}
	dev, admin, prod, verify := siteTestTarget(), siteTestTarget(), siteTestTarget(), siteTestTarget()
	dev["id"], dev["scope"], dev["origin"] = "dev-next", "operator", contract.CyprusCaptureOrigin
	admin["id"], admin["scope"], admin["origin"] = "dev-admin", "operator", contract.CyprusCaptureOrigin
	prod["id"], prod["scope"], prod["origin"] = "production", "operator", "https://cyprus.bz"
	verify["id"], verify["roles"] = "verify", []string{"pm"}
	config, err := parseAgentSiteAccess(jsonBytes(doc{"mode": "web", "targets": []doc{dev, admin, prod, verify}}), roles)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ project, role, profile, requested, wantID, wantReason string }{
		{"cs", "worker", "coding-worker", "dev-next", "dev-next", ""},
		{"cs", "worker", "coding-worker", "dev-admin", "", "scope_not_eligible"},
		{"cs", "worker", "coding-worker", "production", "", "scope_not_eligible"},
		{"cs", "worker", "coding-worker", "dev-nex", "", "target_not_declared"},
		{"cs", "worker", "coding-worker", "verify", "", "role_not_bound_to_target"},
		{"cs", "pm", "pm", "dev-next", "", "role_not_bound_to_target"},
		{"cs", "worker", "coding-worker", "", "", "role_or_scope_not_eligible"},
		{"other", "worker", "coding-worker", "dev-next", "", "scope_not_eligible"},
	} {
		target, reason := selectSiteTarget(config, roles, tc.project, tc.role, tc.profile, "read", tc.requested)
		got := ""
		if target != nil {
			got = target.Id
		}
		if got != tc.wantID || reason != tc.wantReason {
			t.Errorf("%+v: got %q, %q", tc, got, reason)
		}
	}
	if target, reason := selectSiteTarget(config, roles, "cs", "worker", "pm", "read", "dev-next"); target != nil || reason != "role_not_bound_to_target" {
		t.Errorf("role mapped to another profile: got %v, %q", target, reason)
	}
	if target, reason := selectSiteTarget(config, roles, "cs", "worker", "coding-worker", "write", "dev-admin"); target == nil || reason != "" || target.Id != "dev-admin" {
		t.Errorf("write access to dev-admin: got %v, %q", target, reason)
	}
	// An omitted id never selects dev-next for a read-only session, even as a verify_read_only default or sole target.
	sole := siteTestTarget()
	sole["id"], sole["origin"] = "dev-next", contract.CyprusCaptureOrigin
	soleConfig, err := parseAgentSiteAccess(jsonBytes(doc{"mode": "web", "defaultTargetId": "dev-next", "targets": []doc{sole}}), roles)
	if err != nil {
		t.Fatal(err)
	}
	for _, access := range []string{"read", "write"} {
		if target, reason := selectSiteTarget(soleConfig, roles, "cs", "worker", "coding-worker", access, ""); target != nil || reason != "role_or_scope_not_eligible" {
			t.Errorf("omitted id, %s access, dev-next default: got %v, %q", access, target, reason)
		}
	}
	if target, reason := selectSiteTarget(config, roles, "cs", "worker", "coding-worker", "write", ""); target != nil || reason != "target_selection_required" {
		t.Errorf("omitted id, write access, dev-next among several: got %v, %q", target, reason)
	}
	if target, reason := selectSiteTarget(soleConfig, roles, "cs", "worker", "coding-worker", "read", "dev-next"); target == nil || reason != "" {
		t.Errorf("explicit id, verify_read_only dev-next: got %v, %q", target, reason)
	}
	for name, zero := range map[string]*contract.AgentSiteAccess{
		"nil": nil, "web": {Mode: contract.AgentSiteAccessModeWeb}, "not_a_web_app": {Mode: contract.AgentSiteAccessModeNotAWebApp},
	} {
		if target, reason := selectSiteTarget(zero, roles, "cs", "worker", "coding-worker", "read", "dev-next"); target != nil || reason != "target_not_declared" {
			t.Errorf("zero targets (%s), explicit id: got %v, %q", name, target, reason)
		}
	}
	if target, reason := selectSiteTarget(&contract.AgentSiteAccess{Mode: contract.AgentSiteAccessModeWeb}, roles, "cs", "worker", "coding-worker", "read", ""); target != nil || reason != "target_missing" {
		t.Errorf("zero targets, omitted id: got %v, %q", target, reason)
	}
	for reason, want := range map[string]string{
		"target_not_declared": "no site target with this id", "role_not_bound_to_target": "does not list the session role",
		"scope_not_eligible": "verify_read_only",
	} {
		if text := siteTargetReasonText(reason); !strings.Contains(text, want) {
			t.Errorf("%s explained as %q", reason, text)
		}
	}
}

// session_start answers the ordered 409 cause with its explanation for an explicit siteTargetId.
func TestSessionStartExplainsRefusedSiteTarget(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	dev, admin, prod, verify := siteTestTarget(), siteTestTarget(), siteTestTarget(), siteTestTarget()
	dev["id"], dev["scope"], dev["origin"] = "dev-next", "operator", contract.CyprusCaptureOrigin
	admin["id"], admin["scope"], admin["origin"] = "dev-admin", "operator", contract.CyprusCaptureOrigin
	prod["id"], prod["scope"], prod["origin"] = "production", "operator", "https://cyprus.bz"
	verify["id"], verify["roles"] = "verify", []string{"pm"}
	cs := siteTestBundle(doc{"mode": "web", "targets": []doc{dev, admin, prod, verify}})
	cs["settings"].(doc)["id"], cs["settings"].(doc)["roles"] = "cs", doc{"worker": "coding-worker", "pm": "pm"}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	var detail contract.ProjectDetailReply
	e.opInto(t, "project_detail", doc{"projectId": "cs"}, owner, &detail)
	e.opInto(t, "project_update", doc{"projectId": "cs", "requestId": "site-cs", "baseRevision": detail.Revision, "content": cs}, owner, &projectWriteResult{})
	empty := siteTestBundle(nil)
	empty["settings"].(doc)["id"] = "site-empty"
	e.opInto(t, "project_create", doc{"id": "site-empty", "requestId": "site-empty", "content": empty}, owner, &projectWriteResult{})
	for _, tc := range []struct {
		project, role, target string
		status                int
		cause, text           string
	}{
		{"cs", "worker", "dev-next", http.StatusOK, "", ""},
		{"cs", "worker", "dev-admin", http.StatusConflict, "scope_not_eligible", "read-only sessions select only verify_read_only targets"},
		{"cs", "worker", "production", http.StatusConflict, "scope_not_eligible", "read-only sessions select only verify_read_only targets"},
		{"cs", "worker", "dev-nex", http.StatusConflict, "target_not_declared", "no site target with this id"},
		{"cs", "worker", "verify", http.StatusConflict, "role_not_bound_to_target", "does not list the session role"},
		{"cs", "unmapped", "dev-next", http.StatusConflict, "role_not_bound_to_target", "does not list the session role"},
		{"cs", "unmapped", "dev-nex", http.StatusConflict, "target_not_declared", "no site target with this id"},
		{"site-empty", "worker", "dev-next", http.StatusConflict, "target_not_declared", "no site target with this id"},
	} {
		status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": tc.project, "role": tc.role,
			"siteTargetId": tc.target, "access": "read", "branch": false, "requestId": "site-" + tc.project + "-" + tc.role + "-" + tc.target,
			"text": "Capture the invented page."}, owner)
		text := fmt.Sprint(body)
		if status != tc.status || !strings.Contains(text, tc.cause) || !strings.Contains(text, tc.text) {
			t.Errorf("%+v: got %d %s", tc, status, text)
		}
	}
	// Checkout checks keep their precedence over the site target refusal.
	for _, target := range []string{"dev-nex", "verify"} {
		status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": "cs", "role": "worker",
			"siteTargetId": target, "access": "write", "branch": false, "requestId": "site-write-" + target, "text": "Invented."}, owner)
		if text := fmt.Sprint(body); status != http.StatusBadRequest || !strings.Contains(text, "Write access needs a branch") {
			t.Errorf("write without branch, target %q: got %d %s", target, status, text)
		}
	}
}

// A dev-next capture session is placed only where the browser tool exists; every other
// site-access session keeps the advisory exemption (T-FLT-1120).
func TestBrowserToolAdvisoryExcludesCaptureSession(t *testing.T) {
	for _, tc := range []struct {
		name                string
		design, access      bool
		project, siteTarget string
		advisory            bool
	}{
		{"default site session", false, true, "cs", "", true},
		{"other target", false, true, "cs", "dev-admin", true},
		{"capture session", false, true, "cs", "dev-next", false},
		{"other project same id", false, true, "dam", "dev-next", true},
		{"no site access", false, false, "cs", "dev-next", false},
		{"design", true, true, "cs", "", false},
	} {
		if got := browserToolAdvisory(tc.design, tc.access, tc.project, tc.siteTarget); got != tc.advisory {
			t.Errorf("%s: advisory = %v, want %v", tc.name, got, tc.advisory)
		}
	}
}

// The capture requirement holds even when execution.tools omits browser or execution.profiles
// excludes the profile, so it cannot ride on the configured tool list.
func TestCaptureSessionTargetIndependentOfSettings(t *testing.T) {
	for _, tc := range []struct {
		project, target string
		want            bool
	}{{"cs", "dev-next", true}, {"cs", "", false}, {"cs", "dev-admin", false}, {"dam", "dev-next", false}} {
		if got := captureSessionTarget(tc.project, tc.target); got != tc.want {
			t.Errorf("%s/%s = %v", tc.project, tc.target, got)
		}
	}
}

// A task whose session needs the browser is never placed on a host or profile that lacks it (T-FLT-1124):
// pds18-native/codex advertised the tool but the project grants it to other profiles only.
func TestBrowserPlacementMissing(t *testing.T) {
	exec := func(profiles ...string) browserExecution {
		return &struct {
			Profiles []string `json:"profiles"`
			Forge    bool     `json:"forge"`
			Tools    []string `json:"tools"`
		}{Profiles: profiles, Tools: []string{"browser"}}
	}
	noBrowser := &struct {
		Profiles []string `json:"profiles"`
		Forge    bool     `json:"forge"`
		Tools    []string `json:"tools"`
	}{Tools: []string{"forge"}}
	for _, tc := range []struct {
		name, project, target string
		x                     browserExecution
		profile               string
		hostBrowser, missing  bool
	}{
		{"capture, granted profile, host has tool", "cs", "dev-next", exec("claude-worker"), "claude-worker", true, false},
		{"capture, codex outside profiles", "cs", "dev-next", exec("claude-worker"), "coding-worker-codex", true, true},
		{"capture, host without tool", "cs", "dev-next", exec(), "claude-worker", false, true},
		{"capture, no execution settings", "cs", "dev-next", nil, "claude-worker", true, true},
		{"capture, execution without browser", "cs", "dev-next", noBrowser, "claude-worker", true, true},
		{"other target, profile outside", "cs", "dev-admin", exec("claude-worker"), "codex", true, true},
		{"other target, host without tool", "cs", "dev-admin", exec(), "codex", false, true},
		{"no site target", "cs", "", exec("claude-worker"), "codex", true, false},
	} {
		if got := browserPlacementMissing(tc.target != "", tc.x, tc.profile, tc.hostBrowser); got != tc.missing {
			t.Errorf("%s: missing = %v, want %v", tc.name, got, tc.missing)
		}
	}
}

// T-FLT-1130: a task needs the browser when its live check names a declared site target or it declares the capability.
func TestTaskBrowserNeed(t *testing.T) {
	sites := &contract.AgentSiteAccess{Mode: contract.AgentSiteAccessModeWeb, Targets: []contract.AgentSiteTarget{
		{Id: "dev-next", Origin: "https://dev.cyprus.bz"}, {Id: "next", Origin: "https://cyprus.bz"}, {Id: "production", Origin: "https://cyprus.bz"}}}
	task := func(requirements string, outcome string) db.Task {
		return db.Task{CompletionRequirements: []byte(requirements), ExpectedOutcome: &outcome}
	}
	for _, tc := range []struct {
		name  string
		task  db.Task
		sites *contract.AgentSiteAccess
		want  bool
	}{
		{"liveCheck names a target", task(`{"liveCheck":"Verify on dev-next."}`, ""), sites, true},
		{"landing line names a target", task(`{}`, "Landing: wait - live check: open dev-next and read the page"), sites, true},
		{"explicit only", task(`{"requiredCapabilities":["browser"]}`, ""), nil, true},
		{"liveCheck without a target", task(`{"liveCheck":"Verify in the release notes."}`, ""), sites, false},
		{"target only as a substring", task(`{"liveCheck":"Verify on dev-next-two."}`, ""), sites, false},
		{"reference only", task(`{}`, "Previous incident on dev-next.\nVerify the parser locally."), sites, false},
		{"no live check", task(`{}`, "Do the work."), sites, false},
		{"target without declared sites", task(`{"liveCheck":"Verify on dev-next."}`, ""), nil, false},
		{"other capability", task(`{"requiredCapabilities":["node"]}`, ""), sites, false},
		// Existing tasks carry no field: a brief line that names a target and asks for a browser on it decides.
		{"brief verifies a target", task(`{}`, "Verify every item live on dev-next through the agent login."), sites, true},
		{"brief opens a page on a target origin", task(`{}`, "Open https://dev.cyprus.bz/admin/users in the browser and check the dialog."), sites, true},
		{"brief checks a plain-word target's origin", task(`{}`, "Check the sitemap at cyprus.bz."), sites, true},
		{"T-CBZ-185 style: leave a page open", task(`{"visualImpact":"nonvisual"}`, "On dev-next, leave a page open before a normal deploy and navigate after it."), sites, true},
		{"signed in on a target", task(`{}`, "Signed in as the agent admin on dev-next, run each surface once."), sites, true},
		{"liveCheck with a target outranks the brief's words", task(`{"liveCheck":"dev-next /api/health answers 200"}`, ""), sites, true},
		// A mention without a browser check: a deploy job, a health probe, a plain step, or a check after the target.
		{"deploy job pushes to the target", task(`{}`, "The deploy job pushes to dev-next after merge."), sites, false},
		{"health probe on the target", task(`{}`, "dev-next /api/health answers 200 after the deploy."), sites, false},
		{"verified health probe on the target", task(`{}`, "Verify that dev-next /api/health answers 200."), sites, false},
		{"target named in a plain step", task(`{}`, "Steps:\n1. On dev-next only, create disposable fixtures."), sites, false},
		{"check in an earlier sentence", task(`{}`, "Owner approval verified in Fleet. Spec first: document the exception for dev-next."), sites, false},
		{"check after the target", task(`{}`, "Deploy to dev-next, then check the logs."), sites, false},
		{"browser words on another line", task(`{}`, "Deploy to dev-next.\nTake a screenshot of the design board."), sites, false},
		{"plain-word target ids are ordinary words", task(`{}`, "The next step is production readiness of the parser."), sites, false},
		{"another host under the origin's domain", task(`{}`, "Mirror it to staging.cyprus.bz.example later."), &contract.AgentSiteAccess{
			Targets: []contract.AgentSiteTarget{{Id: "next", Origin: "https://cyprus.bz"}}}, false},
		{"checklist item", task(`{}`, "- [ ] Verify on dev-next"), sites, true},
		{"later mention follows the verb", task(`{}`, "On dev-next, verify the result on dev-next."), sites, true},
		{"underscored verb", task(`{}`, "+ [ ] _Verify_ on dev-next."), sites, true},
		{"underscored target", task(`{"liveCheck":"Verify on _dev-next_."}`, ""), sites, true},
		{"single-label origin in a liveCheck", task(`{"liveCheck":"Open https://preview/admin"}`, ""), &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{{Id: "preview", Origin: "https://preview"}}}, true},
		{"single-label word is not a target", task(`{}`, "Verify the preview renders."), &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{{Id: "preview", Origin: "https://preview"}}}, false},
		{"ipv6 origin in a liveCheck", task(`{"liveCheck":"Open https://[2001:db8::1]/ now"}`, ""), &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{{Id: "lab", Origin: "https://[2001:db8::1]"}}}, true},
		{"bold verb", task(`{}`, "- **Open** dev-next and read the page"), sites, true},
		{"brief names no target", task(`{}`, "Refactor the venue importer and add unit tests."), sites, false},
	} {
		if got := taskBrowserNeed(tc.task, tc.sites); got != tc.want {
			t.Errorf("%s: need = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// T-FLT-1130: when no host can start the run, a missing browser names the wait ahead of another missing tool on a
// higher-ranked host.
func TestDispatchChoiceBrowserOutranksOtherTool(t *testing.T) {
	node := &candidate{Host: "preferred", Cause: "host:preferred:tool:node", Skipped: "coding tool unavailable: node on preferred"}
	browser := &candidate{Host: "other", Cause: "host:other:tool:browser", Skipped: "coding tool unavailable: browser on other"}
	node.browserNeeded, browser.browserNeeded = true, true
	if _, wait, _ := dispatchChoice([]*candidate{node, browser}); wait != browser {
		t.Fatalf("wait = %+v, want the browser refusal", wait)
	}
	node.browserNeeded, browser.browserNeeded = false, false
	if _, wait, _ := dispatchChoice([]*candidate{node, browser}); wait != node {
		t.Fatalf("wait = %+v, want the first refusal when the run does not need the browser", wait)
	}
	excluded := &candidate{Host: "excluded", Cause: "placement:only:host", Skipped: "Project placement excludes excluded", browserNeeded: true}
	browser.browserNeeded = true
	if _, wait, _ := dispatchChoice([]*candidate{excluded, browser}); wait != browser {
		t.Fatalf("wait = %+v, want the browser refusal ahead of an excluded host", wait)
	}
	browser.browserNeeded = false
	if _, wait, _ := dispatchChoice([]*candidate{node}); wait != node {
		t.Fatalf("wait = %+v, want the node refusal when no host lacks the browser", wait)
	}
}

// F3 (T-FLT-1142): a run that requires the browser is placed on a host with the site-access capability. When that
// host polls without the capability before the first handout, the start is not handed out with the browser stripped.
func TestBrowserRunNotHandedOutStrippedOfBrowser(t *testing.T) {
	f := newHostFaultFixture(t, "browser-host")
	changeProject(t, f.e, fleetReviewProject, "browser-handout", func(s map[string]any) {
		s["agentSiteAccess"] = doc{"mode": "web", "targets": []doc{siteTestTarget()}}
		s["execution"] = doc{"tools": []string{"browser"}}
	})
	full := []string{string(contract.CapabilityStartAccessV1), "codex", contract.ToolCapability("browser"), string(contract.CapabilityAgentSiteAccessV1)}
	pollWith := func(caps []string) []byte {
		code, body := f.e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: "browser-host", Platform: contract.PlatformLinux, Capabilities: caps,
			Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
		}, f.headers["browser-host"])
		if code != 200 {
			t.Fatalf("poll: %d %v", code, body)
		}
		return jsonBytes(body)
	}
	pollWith(full)
	var task contract.TaskDetail
	f.e.opInto(t, "task_create", doc{"title": "Browser handout fixture", "projectId": fleetReviewProject,
		"completionRequirements": doc{"visualImpact": "nonvisual", "requiredCapabilities": []string{"browser"}}}, f.e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "taskId": task.Id, "profileId": "codex-researcher",
		"requestId": "browser-handout", "text": "Invented browser run."}, f.e.ownerHeaders(), &started)
	run, _ := jsonText(started.ExecutionId)
	f.dispatch()
	if f.hostOf(run) != "browser-host" {
		t.Skipf("fixture did not place the browser run (host %q)", f.hostOf(run))
	}
	pollWith(full[:3]) // the capability is gone
	var handed bool
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT handed_out FROM command WHERE execution_id=$1 AND kind='start' ORDER BY seq DESC LIMIT 1`, run).Scan(&handed); err != nil || handed {
		t.Fatalf("start handed out without the site-access capability: %v (%v)", handed, err)
	}
	pollWith([]string{full[0], full[1], full[3]}) // the browser tool is gone, site access remains
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT handed_out FROM command WHERE execution_id=$1 AND kind='start' ORDER BY seq DESC LIMIT 1`, run).Scan(&handed); err != nil || handed {
		t.Fatalf("start handed out without the browser tool: %v (%v)", handed, err)
	}
	pollWith(full)
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT handed_out FROM command WHERE execution_id=$1 AND kind='start' ORDER BY seq DESC LIMIT 1`, run).Scan(&handed); err != nil || !handed {
		t.Fatalf("start not handed out once the capability is back: %v (%v)", handed, err)
	}
}
