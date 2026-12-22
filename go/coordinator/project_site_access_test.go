package main

import (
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
		{Id: "dev-next", Origin: "https://preview.browser-fixture.test"}, {Id: "next", Origin: "https://browser-fixture.test"}, {Id: "production", Origin: "https://browser-fixture.test"}}}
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
		{"no live check", task(`{}`, "Do the work."), sites, false},
		{"target without declared sites", task(`{"liveCheck":"Verify on dev-next."}`, ""), nil, false},
		{"other capability", task(`{"requiredCapabilities":["node"]}`, ""), sites, false},
		// Existing tasks carry no field: a brief line that names a target and asks for a browser on it decides.
		{"curl health URL", task(`{}`, "Probe https://preview.browser-fixture.test/api/health with curl."), sites, false},
		{"deploy to browser-named origin", task(`{}`, "Deploy to https://preview.browser-fixture.test."), sites, false},
		{"browser word in path", task(`{}`, "Deploy to preview.browser-fixture.test/pages/click."), sites, false},
		{"check word in another URL before target", task(`{}`, "Record https://example.test/check before deploying to dev-next."), sites, false},
		{"explicit browser outside URL", task(`{}`, "Open https://preview.browser-fixture.test/api/health in the browser."), sites, true},
		{"explicit check outside URL", task(`{}`, "Check https://preview.browser-fixture.test/sample."), sites, true},
		{"deploy to target ID with action words", task(`{}`, "Deploy to check-browser; deploy to check-browser again."), &contract.AgentSiteAccess{
			Targets: []contract.AgentSiteTarget{{Id: "check-browser", Origin: "https://preview.browser-fixture.test"}}}, false},
		{"brief verifies a target", task(`{}`, "Verify every item live on dev-next through the agent login."), sites, true},
		{"brief opens a page on a target origin", task(`{}`, "Open https://preview.browser-fixture.test/sample/forms in the browser and check the dialog."), sites, true},
		{"brief checks a plain-word target's origin", task(`{}`, "Check the sitemap at browser-fixture.test."), sites, true},
		{"leave a page open during deploy", task(`{"visualImpact":"nonvisual"}`, "On dev-next, leave a page open before a normal deploy and navigate after it."), sites, true},
		{"signed in on a target", task(`{}`, "Signed in as the agent admin on dev-next, run each surface once."), sites, true},
		{"liveCheck with a target outranks the brief's words", task(`{"liveCheck":"dev-next /api/health answers 200"}`, ""), sites, true},
		// A mention without a browser check: a deploy job, a health probe, a plain step, or a check after the target.
		{"deploy job pushes to the target", task(`{}`, "The deploy job pushes to dev-next after merge."), sites, false},
		{"health probe on the target", task(`{}`, "dev-next /api/health answers 200 after the deploy."), sites, false},
		{"verified health probe on the target", task(`{}`, "Verify that dev-next /api/health answers 200."), sites, false},
		{"target named in a plain step", task(`{}`, "Steps:\n1. On dev-next only, create disposable fixtures."), sites, false},
		{"check in an earlier sentence", task(`{}`, "Owner approval verified in Fleet. Spec first: document the exception for dev-next."), sites, false},
		{"check after the target", task(`{}`, "Deploy to dev-next, then check the logs."), sites, false},
		{"browser exclusion in another sentence", task(`{}`, "Deploy to dev-next. Browser use is forbidden."), sites, false},
		{"unrelated screenshot in another sentence", task(`{}`, "Deploy to dev-next. Take a screenshot of the design board."), sites, false},
		{"explicit browser exclusion beside the target", task(`{}`, "Deploy to dev-next without using a browser."), sites, false},
		{"browser words on another line", task(`{}`, "Deploy to dev-next.\nTake a screenshot of the design board."), sites, false},
		{"plain-word target ids are ordinary words", task(`{}`, "The next step is production readiness of the parser."), sites, false},
		{"another host under the origin's domain", task(`{}`, "Mirror it to staging.browser-fixture.test.example later."), &contract.AgentSiteAccess{
			Targets: []contract.AgentSiteTarget{{Id: "next", Origin: "https://browser-fixture.test"}}}, false},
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
	if _, wait, _ := dispatchChoice([]*candidate{node}); wait != node {
		t.Fatalf("wait = %+v, want the node refusal when no host lacks the browser", wait)
	}
}
