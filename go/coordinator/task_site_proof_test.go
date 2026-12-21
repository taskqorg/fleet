package main

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestSiteSessionProven(t *testing.T) {
	id := "agent-admin@dev-next.invalid"
	run, other := "ex1", "ex2"
	target := contract.AgentSiteTarget{Id: "dev-next", Origin: "https://dev-next.example.test", ExpectedIdentity: &id,
		Probe: contract.AgentSiteProbe{Path: "/api/me"}}
	requested := map[string][]string{"dev-next": {"/admin/orders"}}
	obs := func(mut func(*contract.BrowserTargetObservation)) []contract.BrowserTargetObservation {
		o := contract.BrowserTargetObservation{ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run,
			Generation: "g", ReasonCode: "verified", VerifiedPaths: []string{"/api/me", "/admin/orders"}}
		if mut != nil {
			mut(&o)
		}
		return []contract.BrowserTargetObservation{o}
	}
	paths := func(p ...string) func(*contract.BrowserTargetObservation) {
		return func(o *contract.BrowserTargetObservation) { o.VerifiedPaths = p }
	}
	gen := func(g string) func(contract.AgentSiteTarget) string {
		return func(contract.AgentSiteTarget) string { return g }
	}
	noIdentity := contract.AgentSiteTarget{Id: "dev-next"}
	targets := []contract.AgentSiteTarget{target}
	for _, tc := range []struct {
		name      string
		obs       []contract.BrowserTargetObservation
		targets   []contract.AgentSiteTarget
		current   func(contract.AgentSiteTarget) string
		requested map[string][]string
		want      bool
	}{
		{"requested page loaded on the run's resolved target", obs(nil), targets, gen("g"), requested, true},
		{"requested page with a trailing slash", obs(paths("/admin/orders/")), targets, gen("g"), requested, true},
		{"launch probe only, the browser was never used", obs(paths()), targets, gen("g"), requested, false},
		{"whoami call alone", obs(paths("/api/me")), targets, gen("g"), requested, false},
		{"unrelated page only", obs(paths("/api/me", "/settings")), targets, gen("g"), requested, false},
		// The browser reports no path for a 404 or 500 document, so the requested page stays unloaded.
		{"requested page answered 404", obs(paths("/api/me")), targets, gen("g"), requested, false},
		{"one of two requested pages", obs(nil), targets, gen("g"), map[string][]string{"dev-next": {"/admin/orders", "/admin/users"}}, false},
		{"task names no page", obs(nil), targets, gen("g"), nil, false},
		{"no observation", nil, targets, gen("g"), requested, false},
		{"target without expected identity", obs(nil), []contract.AgentSiteTarget{noIdentity}, gen("g"), requested, false},
		{"grant or identity changed since the run", obs(nil), targets, gen("g2"), requested, false},
		{"grant gone", obs(nil), targets, gen(""), requested, false},
		{"identity mismatch", obs(func(o *contract.BrowserTargetObservation) { o.ReasonCode = "identity_mismatch" }), targets, gen("g"), requested, false},
		{"requested page on another target", obs(nil), targets, gen("g"), map[string][]string{"prod": {"/admin/orders"}}, false},
		{"another run", obs(func(o *contract.BrowserTargetObservation) { o.ExecutionId = &other }), targets, gen("g"), requested, false},
		{"no generation", obs(func(o *contract.BrowserTargetObservation) { o.Generation = "" }), targets, gen(""), requested, false},
		{"another project", obs(func(o *contract.BrowserTargetObservation) { o.ProjectId = "dam" }), targets, gen("g"), requested, false},
	} {
		if got := siteSessionProven(tc.obs, "cs", run, tc.targets, tc.current, tc.requested); got != tc.want {
			t.Errorf("%s: proven = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestTaskRequestedSurfaces(t *testing.T) {
	sites := &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{
		{Id: "dev-next", Origin: "https://dev-next.example.test"},
		{Id: "prod", Origin: "https://www.example.test"},
	}}
	task := func(brief, liveCheck string) db.Task {
		req := json.RawMessage(`{}`)
		if liveCheck != "" {
			req, _ = json.Marshal(map[string]any{"liveCheck": liveCheck})
		}
		return db.Task{ExpectedOutcome: &brief, CompletionRequirements: req}
	}
	for _, tc := range []struct {
		name, brief, liveCheck string
		want                   map[string][]string
	}{
		{"full URL on the target", "Check https://dev-next.example.test/admin/orders?x=1 in Chromium.", "", map[string][]string{"dev-next": {"/admin/orders"}}},
		{"schemeless URL", "Open dev-next.example.test/admin/users/ and verify the table.", "", map[string][]string{"dev-next": {"/admin/users"}}},
		{"relative path in a sentence naming the target", "On dev-next, check the `/admin/orders` page in the browser.", "", map[string][]string{"dev-next": {"/admin/orders"}}},
		{"live check names the page", "Ship the fix.", "dev-next /billing", map[string][]string{"dev-next": {"/billing"}}},
		{"no page named", "Check dev-next in Chromium.", "", map[string][]string{}},
		{"relative path without a target", "Edit /go/coordinator/tasks.go. Check dev-next in Chromium.", "", map[string][]string{}},
		{"relative path naming two targets is ambiguous", "Compare /pricing on dev-next and www.example.test.", "", map[string][]string{}},
		{"URL on another origin", "Check https://elsewhere.test/admin on dev-next.", "", map[string][]string{}},
	} {
		got := taskRequestedSurfaces(task(tc.brief, tc.liveCheck), sites)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: requested = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSiteVerifySkillLoadsInWorkerProfiles(t *testing.T) {
	t.Setenv("FLEET_PROFILES_DIRECTORY", "../../config/agents")
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", "../../config")
	for _, name := range []string{"coding-worker", "claude-worker"} {
		raw, err := os.ReadFile("../../config/agents/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		skills, err := profileSkills(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, s := range skills {
			if s.ID == "site-verify" && s.Text != "" {
				texts = append(texts, s.Text)
			}
		}
		if len(texts) != 1 {
			t.Fatalf("%s: site-verify loaded %d times", name, len(texts))
		}
		if !slices.ContainsFunc(texts, func(x string) bool { return len(x) > 100 }) {
			t.Errorf("%s: site-verify text empty", name)
		}
	}
}

// Requirement: a run's verified pages outlive the host's evidence age (acceptance can come after a PR merge and
// deploy), only the host running the execution can record them, and a report with fewer pages never shrinks them.
func TestRetainSiteProof(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, sql := range []string{
		`INSERT INTO execution (id, kind, state, project_id, host_id, data, observation, config_ref)
		 VALUES ('sp-run', 'agent_run'::execution_kind, 'succeeded'::execution_state, 'cs', 'sp-host', '{}', 'confirmed', '{}')`,
	} {
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	run := "sp-run"
	obs := func(paths ...string) []contract.BrowserTargetObservation {
		return []contract.BrowserTargetObservation{{ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run, Generation: "g",
			ReasonCode: "verified", StartedAt: 1, CheckedAt: 1, VerifiedPaths: paths}}
	}
	retained := func() []string {
		var got []contract.BrowserTargetObservation
		inTx(t, e, func(q *Request) error {
			var err error
			got, err = retainedSiteProof(q, run)
			return err
		})
		if len(got) != 1 {
			return nil
		}
		return got[0].VerifiedPaths
	}
	inTx(t, e, func(q *Request) error { return retainSiteProof(q, "other-host", obs("/admin/orders")) })
	if got := retained(); got != nil {
		t.Fatalf("another host recorded %v", got)
	}
	inTx(t, e, func(q *Request) error { return retainSiteProof(q, "sp-host", obs("/api/me", "/admin/orders")) })
	inTx(t, e, func(q *Request) error { return retainSiteProof(q, "sp-host", obs("/api/me")) })
	if got := retained(); !slices.Equal(got, []string{"/api/me", "/admin/orders"}) {
		t.Fatalf("retained = %v", got)
	}
	// A re-probe of the same run starts a new host list: the union is kept.
	inTx(t, e, func(q *Request) error { return retainSiteProof(q, "sp-host", obs("/billing")) })
	if got := retained(); !slices.Equal(got, []string{"/api/me", "/admin/orders", "/billing"}) {
		t.Fatalf("retained after re-probe = %v", got)
	}
}

func TestTaskNeedsSiteCheck(t *testing.T) {
	sites := &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{{Id: "dev-next", Origin: "https://dev-next.example.test"}}}
	browser := json.RawMessage(`{"requiredCapabilities":["browser"]}`)
	task := func(brief string) db.Task { return db.Task{ExpectedOutcome: &brief, CompletionRequirements: browser} }
	if taskNeedsSiteCheck(task("Check the local preview of the settings page."), sites) {
		t.Error("a browser task naming no site target is a site check")
	}
	if taskNeedsSiteCheck(task("Check /admin on dev-next."), nil) {
		t.Error("a project without site targets has a site check")
	}
	if !taskNeedsSiteCheck(task("Check /admin on dev-next."), sites) {
		t.Error("a browser task naming the target is not a site check")
	}
}
