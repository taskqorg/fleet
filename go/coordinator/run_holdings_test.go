package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: a run receives only the push rights, connections, production sites and checkouts of its role and its
// director. Risk: a reviewer, designer, read-only or other person's run pushes, uses a connection or opens a production
// site it was not given, or works in the wrong repository.
func TestWhatARunMayHold(t *testing.T) {
	t.Run("push rights", func(t *testing.T) {
		step := ptr("run:step:0")
		for _, c := range []struct {
			name string
			run  dispatchExecution
			want bool
		}{
			{"coding run", dispatchExecution{AgentConfig: jsonBytes(doc{"id": "coding-worker"})}, true},
			{"designer", dispatchExecution{AgentConfig: jsonBytes(doc{"id": designProfileID}), Dispatch: &dispatchSpec{ProjectID: ptr("fleet")}}, false},
			{"read-only", dispatchExecution{Dispatch: &dispatchSpec{Access: ptr("read")}}, false},
			{"Lab trial", dispatchExecution{ExperimentID: ptr("e")}, false},
			{"pipeline step", dispatchExecution{PipelineStepID: step}, false},
			{"publishing pipeline step", dispatchExecution{PipelineStepID: step, StepPublishes: true}, true},
			{"publishing step in Lab", dispatchExecution{PipelineStepID: step, StepPublishes: true, ExperimentID: ptr("e")}, false},
		} {
			if got := publishes(&c.run); got != c.want {
				t.Errorf("%s: publishes %v, want %v", c.name, got, c.want)
			}
		}
		publishing := rawObject{"publishing": jsonBytes(true)}
		if !stepPublishes(&pipelineDefStep{}, publishing) || stepPublishes(&pipelineDefStep{Role: "reviewer"}, publishing) || stepPublishes(&pipelineDefStep{}, rawObject{}) {
			t.Error("a step publishes by its own word or its profile's, and a reviewer step never")
		}
		project := map[string]json.RawMessage{"execution": json.RawMessage(`{"forge":true,"tools":["node"]}`)}
		withoutForge(project)
		if got := string(project["execution"]); !strings.Contains(got, `"forge":false`) || !strings.Contains(got, `"tools":["node"]`) {
			t.Errorf("settings of a run that does not publish: %s", got)
		}
	})

	t.Run("reviewer and designer checkouts", func(t *testing.T) {
		const host = "own-host"
		start := func() *contract.StartPayload {
			return &contract.StartPayload{Harness: ptr("codex"), Project: rawObject{
				"repos": jsonBytes([]doc{
					{"id": "other", "remote": "https://github.com/taskqorg/other.git"},
					{"id": "docs", "remote": "https://github.com/taskqorg/specq.git", "connection": "invented-docs-connection", "defaultBranch": "master"},
					{"id": "main", "remote": "https://github.com/taskqorg/fleet.git", "connection": "invented-connection"},
				}),
				"environments": jsonBytes([]doc{
					{"hostId": host, "repo": "docs", "checkoutPath": "/invented/docs"},
					{"hostId": host, "repo": "main", "checkoutPath": "/invented/main"},
					{"hostId": host, "repo": "other", "checkoutPath": "/invented/other"},
					{"hostId": "other-host", "repo": "docs", "checkoutPath": "/elsewhere/docs"},
				}),
				"contextSources": jsonBytes([]contract.ContextSource{{Repo: "docs", Revision: strings.Repeat("a", 40),
					Core: []contract.ContextSourceFile{{Path: "rules.md", Sha256: strings.Repeat("b", 64)}}}}),
				"execution": jsonBytes(doc{"forge": true}),
			}}
		}
		read := func(p *contract.StartPayload) (project contract.ProjectContext) {
			if err := json.Unmarshal(jsonBytes(p.Project), &project); err != nil {
				t.Fatal(err)
			}
			return project
		}
		paths := func(es []contract.ProjectEnvironment) string {
			var out []string
			for _, e := range es {
				out = append(out, deref(e.CheckoutPath))
			}
			return strings.Join(out, " ")
		}

		review := start()
		if err := restrictReviewCheckout(nil, "", host, review, "github:github.com/taskqorg/fleet"); err != nil {
			t.Fatal(err)
		}
		p, b := read(review), review.ContextSourceBindings
		if len(p.Repos) != 1 || deref(p.Repos[0].Id) != "main" || paths(p.Environments) != "/invented/main" {
			t.Errorf("a reviewer received other checkouts: %+v", p)
		}
		if b == nil || len(b.Repos) != 1 || deref(b.Repos[0].Id) != "docs" || b.Repos[0].Connection != nil || paths(b.Environments) != "/invented/docs" {
			t.Errorf("a reviewer's instruction sources: %+v", b)
		}

		// A fresh writer starts from the default branch of its own repository, which is not always main.
		for _, c := range []struct{ repo, branch, want string }{
			{"github:github.com/taskqorg/specq", "main", "origin/master"},
			{"github:github.com/taskqorg/fleet", "main", "origin/main"},
			{"", "main", "origin/main"},
			{"github:github.com/taskqorg/specq", "fleet/earlier", "origin/fleet/earlier"},
		} {
			fresh := start()
			if err := startFreshCheckoutAt(nil, "", fresh, c.branch, c.repo); err != nil {
				t.Fatal(err)
			}
			if wt := read(fresh).Worktree; wt == nil || deref(wt.BaseRef) != c.want || !isTrue(wt.StartFromOrigin) {
				t.Errorf("a fresh writer of %q from %s: worktree %s, want %s", c.repo, c.branch, jsonBytes(wt), c.want)
			}
		}

		design, profile := start(), rawObject{"settings": jsonBytes(doc{"sandbox": false})}
		design.WorkingDirectory = ptr("/invented/override")
		if err := restrictFleetDesignStart(design, profile, host); err != nil {
			t.Fatal(err)
		}
		p = read(design)
		if design.WorkingDirectory != nil || design.Branch == nil || *design.Branch || isTrue(design.GitNetwork) || isTrue(p.Execution.Forge) ||
			string(profile["settings"]) != `{"sandbox":true}` || paths(p.Environments) != "/invented/main /invented/docs" {
			t.Errorf("a designer's start: %s, profile %s", jsonBytes(design), jsonBytes(profile))
		}
		for _, r := range p.Repos {
			if r.Connection != nil {
				t.Errorf("a designer received the connection of %s", deref(r.Id))
			}
		}
	})

	t.Run("forge hygiene approval", func(t *testing.T) {
		q := &Request{person: &Person{Owner: true, Email: "owner@example.invalid"}, agent: "execution:invented"}
		err := opGates[forgeHygieneOp](q)
		if status, _, _ := errorAnswer(err); err == nil || status != 403 || contract.Operations[forgeHygieneOp].Auth != "owner" {
			t.Fatalf("managed owner-directed run passed forge hygiene authority: %v", err)
		}
		ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.ufobe.com", Slug: "invented/subgroup/repository"}
		reply := []byte(`{"id":54,"path_with_namespace":"invented/subgroup/repository","remove_source_branch_after_merge":false,"only_allow_merge_if_pipeline_succeeds":true}`)
		req := &contract.ProjectForgeHygieneApplyRequest{ProjectId: "invented", RepoId: "main", Reason: "Enable cleanup",
			Settings: []contract.ForgeHygieneSetting{contract.ForgeHygieneSettingRemoveSourceBranchAfterMerge, contract.ForgeHygieneSettingOnlyAllowMergeIfPipelineSucceeds}}
		id, before, err := decodeHygieneSettings(reply, ref, req.Settings)
		if err != nil || id != 54 || before[string(req.Settings[0])] || !before[string(req.Settings[1])] {
			t.Fatalf("forge settings: repo %d, values %v, error %v", id, before, err)
		}
		preview := hygienePreviewToken(q.person.Email, req, ref, id, before)
		if otherID := hygienePreviewToken(q.person.Email, req, ref, id+1, before); preview == otherID {
			t.Fatal("preview survived a repository replacement")
		}
		after := map[string]bool{string(req.Settings[0]): true, string(req.Settings[1]): true}
		if changed := hygienePreviewToken(q.person.Email, req, ref, id, after); preview == changed {
			t.Fatal("preview survived a settings change")
		}
		if _, _, err := decodeHygieneSettings(reply, ref, []contract.ForgeHygieneSetting{contract.ForgeHygieneSettingDeleteBranchOnMerge}); err == nil {
			t.Fatal("missing forge settings were treated as false")
		}
		for _, provider := range []string{contract.GitHubHygiene, contract.GitLabHygiene} {
			for _, name := range []string{provider, "invented-alias"} {
				conn := apiConnection{Name: name, Provider: provider, Access: connAccess{Projects: []string{"*"}}}
				run := mintRun{ExecutionID: ptr("invented-worker"), ProjectID: ptr("invented"), DirectedBy: &q.person.Email}
				if runConnectionAllowed(q, conn, run) {
					t.Fatalf("worker received %s via %s", provider, name)
				}
			}
		}
	})

	t.Run("connections", func(t *testing.T) {
		pins := func(change func(*mintRun)) mintRun {
			r := mintRun{ExecutionID: ptr(pinsWriteConn + "-read:1"), ProjectID: ptr("fleet"), Step: true, SystemActor: ptr("coordinator")}
			change(&r)
			return r
		}
		for name, c := range map[string]struct {
			run  mintRun
			want bool
		}{
			"coordinator":              {pins(func(*mintRun) {}), true},
			"agent run":                {mintRun{ExecutionID: ptr("e"), ProjectID: ptr("fleet"), DirectedBy: ptr("owner@trial.test")}, false},
			"another read token":       {pins(func(r *mintRun) { r.ExecutionID = ptr("github-read:1") }), false},
			"pipeline step":            {pins(func(r *mintRun) { r.PipelineRunID = ptr("r") }), false},
			"run directed by a person": {pins(func(r *mintRun) { r.DirectedBy = ptr("owner@trial.test") }), false},
		} {
			if got := coordinatorOnlyAllowed(pinsWriteConn, c.run); got != c.want {
				t.Errorf("repository write connection, %s: %v, want %v", name, got, c.want)
			}
		}

		// A borrowed subscription brings its holder's own connections; a list of people names the director.
		const holder, director = "holder@trial.test", "director@trial.test"
		borrowed := mintRun{DirectedBy: ptr(director), ProjectID: ptr("app"), SubscriptionHolder: ptr(holder)}
		own := mintRun{DirectedBy: ptr(director), ProjectID: ptr("app")}
		for _, c := range []struct {
			name string
			conn apiConnection
			run  mintRun
			want bool
		}{
			{"the serving holder's", apiConnection{Holder: holder}, borrowed, true},
			{"another person's", apiConnection{Holder: holder}, own, false},
			{"the director's", apiConnection{Holder: director}, own, true},
			{"listed for the holder only", apiConnection{Holder: holder, Access: connAccess{People: []string{holder}}}, borrowed, false},
			{"listed for the director", apiConnection{Holder: holder, Access: connAccess{People: []string{director}}}, borrowed, true},
			{"of another project", apiConnection{Holder: director, Access: connAccess{Projects: []string{"other"}}}, own, false},
		} {
			if got := connAllowedFor(c.conn, c.run); got != c.want {
				t.Errorf("connection %s: %v, want %v", c.name, got, c.want)
			}
		}

		agents := &Person{Email: "site-agents", Grants: []personGrant{{Kind: "*"}}}
		member := &Person{Email: "member@trial.test"}
		q := &Request{peopleView: &peopleSnapshot{byEmail: map[string]*Person{agents.Email: agents, member.Email: member}}}
		for who, want := range map[string]bool{"owner@trial.test": true, agents.Email: true, member.Email: false, "gone@trial.test": false} {
			if got := secretFilesHolder(q, who, "owner@trial.test"); got != want {
				t.Errorf("secret files of %s: %v, want %v", who, got, want)
			}
		}
	})

	t.Run("outside agent connections", func(t *testing.T) {
		// An agent keeps the YouTrack reviewer and the person that a person named: they decide whose rights the tasks get.
		bound := db.YoutrackBinding{ID: "b", ReviewerUserID: "1-1", ReviewerPerson: "owner@example.invalid"}
		for _, c := range []struct {
			name, agent string
			saved, next db.YoutrackBinding
			refused     bool
		}{
			{"an agent reconnects", "execution:invented", bound, bound, false},
			{"an agent connects first", "execution:invented", db.YoutrackBinding{}, bound, true},
			{"an agent names another person", "execution:invented", bound, db.YoutrackBinding{ID: "b", ReviewerUserID: "1-1", ReviewerPerson: "other@example.invalid"}, true},
			{"an agent names another reviewer", "execution:invented", bound, db.YoutrackBinding{ID: "b", ReviewerUserID: "1-2", ReviewerPerson: bound.ReviewerPerson}, true},
			{"an agent turns the handoff on", "execution:invented", bound, db.YoutrackBinding{ID: "b", ReviewerUserID: "1-1", ReviewerPerson: bound.ReviewerPerson, AgentHandoff: true}, true},
			{"a person connects first", "", db.YoutrackBinding{}, bound, false},
		} {
			if err := agentMayConnectYoutrack(&Request{agent: c.agent}, c.saved, c.next); (err != nil) != c.refused {
				t.Errorf("%s: %v, refused should be %v", c.name, err, c.refused)
			}
		}
		person := &Person{Email: "director@trial.test"}
		conns := []apiConnection{
			{Name: "search", Provider: "tavily", Intake: "all", Tools: []string{"web_search"}, Access: connAccess{Projects: []string{"app"}}},
			{Name: "elsewhere", Provider: "openai", Intake: "all", Tools: []string{"list_models"}, Access: connAccess{Projects: []string{"other"}}},
			{Name: "paused", Provider: "tavily", Intake: "none", Tools: []string{"web_search"}, Access: connAccess{Projects: []string{"app"}}},
			{Name: "tracker", Provider: youtrackConnection, Intake: "all", Tools: []string{"issue_get"}, Access: connAccess{Projects: []string{"app"}}},
			{Name: telegramConn, Provider: telegramConn, Intake: "all", Tools: []string{"get_me"}, Access: connAccess{Projects: []string{"app"}}},
		}
		all := rawObject{"outsideConnections": jsonBytes([]string{"search", "elsewhere", "paused", "tracker", telegramConn})}
		for _, c := range []struct {
			name     string
			p        *Person
			settings rawObject
			want     string
		}{
			{"none by default", person, rawObject{}, ""},
			{"named and open to the project", person, all, "search"},
			{"a viewer", &Person{Email: person.Email, Roles: []string{"viewer"}}, all, ""},
		} {
			got, err := hubConnections(&Request{}, c.p, "app", c.settings, conns)
			names := []string{}
			for _, g := range got {
				names = append(names, g.Name)
			}
			if err != nil || strings.Join(names, ",") != c.want {
				t.Errorf("%s: %v, %v, want %q", c.name, names, err, c.want)
			}
		}
	})

	t.Run("production sites", func(t *testing.T) {
		target := func(id, scope, origin string, roles ...string) doc {
			return doc{"id": id, "origin": origin, "roles": roles, "scope": scope, "authKind": "verification_header", "expectedIdentity": "verifier",
				"probe": doc{"path": "/api/verify", "method": "GET", "expectedStatus": 200, "identityField": "principal"}}
		}
		const site = "https://site.example"
		roles := rawObject{"worker": jsonBytes("coding-worker"), "pm": jsonBytes("pm")}
		parse := func(targets ...doc) (*contract.AgentSiteAccess, error) {
			return parseAgentSiteAccess("cs", jsonBytes(doc{"mode": "web", "targets": targets}), roles)
		}
		explicit := target("explicit", "verify_read_only", site, "worker")
		explicit["explicitSessionOnly"] = true
		config, err := parse(target("read", "verify_read_only", site, "worker"), target("operator", "operator", site, "worker"),
			target("pm-only", "verify_read_only", site, "pm"), explicit)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ project, role, profile, access, requested, want string }{
			{"cs", "worker", "coding-worker", "read", "", "read"},
			{"cs", "worker", "coding-worker", "read", "operator", ""},
			{"cs", "worker", "coding-worker", "write", "operator", "operator"},
			{"cs", "worker", "coding-worker", "write", "", ""}, // several targets: the run names one
			{"cs", "worker", "coding-worker", "read", "pm-only", ""},
			{"cs", "worker", "pm", "write", "operator", ""}, // the role is mapped to another profile
			{"other", "worker", "coding-worker", "read", "", "read"},
			{"other", "worker", "coding-worker", "read", "explicit", "explicit"},
			{"other", "pm", "pm", "read", "explicit", ""},
		} {
			got := ""
			if s, _ := selectSiteTarget(config, roles, c.project, c.role, c.profile, c.access, c.requested); s != nil {
				got = s.Id
			}
			if got != c.want {
				t.Errorf("%+v: got target %q", c, got)
			}
		}
		project := siteAccessProject{Roles: roles}
		for _, c := range []struct {
			project, target, role, profile string
			want                           bool
		}{
			{"fleet", "web", "worker", "coding-worker", true},
			{"fleet", "", "worker", "coding-worker", false},
			{"fleet", "elsewhere", "worker", "coding-worker", false},
			{"other", "web", "worker", "coding-worker", false},
			{"fleet", "web", "worker", "pm", false},
		} {
			config := project.sessionSiteAccess(c.project, c.target, c.role)
			got, _ := selectSiteTarget(config, roles, c.project, c.role, c.profile, "read", c.target)
			if (got != nil) != c.want {
				t.Errorf("built-in Fleet web selection: %+v returned %v", c, got)
			}
		}
		worker := &Person{Email: "worker@example.invalid", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: "fleet"}}}
		owner := &Person{Email: "owner@example.invalid", Owner: true}
		valid := recOf(jsonBytes(doc{"projectId": "fleet", "siteTargetId": "web", "role": "worker", "taskId": "invented-task",
			"requestId": "capture", "text": "Read Fleet Live", "access": "read", "branch": false}))
		if !hubFleetVerificationAllowed(owner, valid) || hubFleetVerificationAllowed(worker, valid) {
			t.Fatal("outside start must follow the authority of the site-agents principal")
		}
		for key, value := range map[string]any{
			"projectId": "other", "siteTargetId": "other", "taskId": "", "role": "reviewer",
			"access": "write", "branch": true, "hostId": "arbitrary",
		} {
			body := recOf(jsonBytes(valid))
			body[key] = jsonBytes(value)
			if hubFleetVerificationAllowed(owner, body) {
				t.Errorf("outside agent can change %s to %v", key, value)
			}
		}
		for _, id := range []string{"fleet", "cs"} {
			if got := screenshotPolicy(id, nil); got != (contract.SiteScreenshotPolicy{}) {
				t.Errorf("%s captures without a setting: %+v", id, got)
			}
		}
		builtin := jsonBytes(doc{"mode": "web", "screenshots": doc{"targetId": "web", "capture": true, "storage": "task", "read": "full-access"}})
		own, err := parseAgentSiteAccess("fleet", builtin, roles)
		if err != nil {
			t.Fatalf("Fleet's own site takes no screenshot setting: %v", err)
		}
		own.Screenshots.Read = "project"
		if got := screenshotPolicy("fleet", own); got != (contract.SiteScreenshotPolicy{Capture: true, Target: "web", Origin: contract.ProductionBrowserOrigin, Storage: "task", Read: "full-access"}) {
			t.Errorf("the setting of Fleet's own site gives %+v", got)
		}
		if _, err := parseAgentSiteAccess("cs", builtin, roles); err == nil {
			t.Error("another project set screenshots of a site that it does not declare")
		}
		grant := siteAccessGrant{Target: config.Targets[0], Profiles: map[string]string{"worker": "coding-worker"}}
		if siteGrantMatches(grant, config.Targets[0], roles) {
			t.Error("a read-only target passed without the site's own read-only policy")
		}
		grant.SiteReadOnly = true
		wider := config.Targets[0]
		wider.Roles = []string{"worker", "pm"}
		if !siteGrantMatches(grant, config.Targets[0], roles) || siteGrantMatches(grant, wider, roles) {
			t.Error("a grant follows its own target and roles only")
		}
		secret := target("read", "verify_read_only", site, "worker")
		secret["headers"] = doc{"key": "invented-secret"}
		for name, bad := range map[string]doc{"http": target("read", "verify_read_only", "http://site.example", "worker"),
			"unknown scope": target("read", "write", site, "worker"), "secret in the settings": secret} {
			if _, err := parse(bad); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	})

	t.Run("site operations", func(t *testing.T) {
		const director = "director@trial.test"
		conns := map[string]apiConnection{"app-site": {Name: "app-site", Provider: contract.ProjectHTTPProvider, HTTP: &contract.ProjectHTTPConfig{},
			Access: connAccess{Projects: []string{"app"}}}}
		grant := func(level string, people ...string) accessGrant {
			g := accessGrant{accessGrantPayload: accessGrantPayload{People: people,
				Scope: contract.AccessScope{Target: ptr("app-site"), Operations: []string{"postUpdate"}}}}
			g.Kind, g.Level, g.ProjectID = "site", level, "app"
			return g
		}
		named, viewer := &Person{Email: director}, &Person{Email: director, Roles: []string{"viewer"}}
		for _, c := range []struct {
			name  string
			p     *Person
			grant accessGrant
			want  int
		}{
			{"its director's grant", named, grant("write", director), 1},
			{"another person's grant", named, grant("write", "other@trial.test"), 0},
			{"a grant that names nobody", named, grant("read"), 0},
			{"a viewer's write grant", viewer, grant("write", director), 0},
		} {
			if got := hubSiteGrants(c.p, []accessGrant{c.grant}, conns); len(got) != c.want {
				t.Errorf("%s: %d grants, want %d", c.name, len(got), c.want)
			}
		}
		if got := readOnlySites(hubSiteGrants(named, []accessGrant{grant("write", director)}, conns)); got[0].Level != "read" {
			t.Error("a read-only run kept a write grant")
		}
	})

	t.Run("repository of the task", func(t *testing.T) {
		for _, c := range []struct {
			name, dir string
			label     *string // the environment's repository; nil is the primary's
			pinned    string
			want      bool
		}{
			{"its checkout", "/src/app/", ptr("second"), "second", true},
			{"another repository's checkout", "/src/app", ptr("primary"), "second", false},
			{"an unlabelled checkout for a second repository", "/src/app", nil, "second", false},
			{"an unlabelled checkout for the primary repository", "/src/app", nil, "primary", true},
			{"a repository nested in the checkout", "/src/app/vendor", ptr("second"), "second", false},
		} {
			if got := explicitDirServesRepo(c.dir, "/src/app", c.label, c.pinned, "primary"); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	})
}
