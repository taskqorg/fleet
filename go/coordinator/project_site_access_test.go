package main

import (
	"strings"
	"testing"

	"fleet/contract"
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
