package main

import (
	"cmp"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// Not pinned here: the four key-less builders inline in publishing.go, publishing_blockers.go, publishing_ci.go and
// delivery_recovery.go (prefix + "/" + session ID, no workspace key), which sit inside large handlers; the slice that
// moves them onto the owner (decision D3) adds their tests.
//
// Characterization of the managed branch name <prefix>/<session>[-sha256(workspaceKey)] and of its branch prefix.
// These tests pin today's bytes, including the known divergences (key-less builders, prefix defaults), so that moving
// the builders and the parse onto one owner can prove it changes nothing. A divergence fix updates its row here in the
// same pull request as the fix.

const (
	goldenSession = "0f6c5a52-0d6b-4b8e-9b51-6a2f2a0c1e01"
	goldenKeyHash = "8254c329a92850f6d539dd376f4816ee2764517da5e0235514af433164480d7a" // sha256("k")
)

type managedBranchCase struct {
	prefix string
	key    *string
	want   string // publicationExecutionBranch, the keyed (canonical) form
}

func managedBranchCases() []managedBranchCase {
	var out []managedBranchCase
	for _, prefix := range []string{"", "fleet", "custom"} {
		for _, key := range []*string{nil, ptr(""), ptr("k")} {
			want := prefix + "/" + goldenSession
			if deref(key) != "" {
				want += "-" + goldenKeyHash
			}
			out = append(out, managedBranchCase{prefix, key, want})
		}
	}
	return out
}

func keyLabel(key *string) string {
	if key == nil {
		return "nil"
	}
	return "'" + *key + "'"
}

func TestManagedBranchGolden(t *testing.T) {
	for _, c := range managedBranchCases() {
		name := c.prefix + "/" + keyLabel(c.key)
		e := agentExecution{SessionID: goldenSession, Dispatch: &agentDispatch{WorkspaceKey: c.key}}
		if got := publicationExecutionBranch(c.prefix, e); got != c.want {
			t.Errorf("%s: publicationExecutionBranch = %q, want %q", name, got, c.want)
		}
		// The executor's builder: contract.SessionBranch over contract.WorkspaceSession, prefix from the project context.
		project := contract.ProjectContext{Worktree: &contract.ProjectWorktree{BranchPrefix: ptr(c.prefix)}}
		if got := contract.SessionBranch(project, contract.WorkspaceSession(goldenSession, deref(c.key))); got != c.want {
			t.Errorf("%s: contract.SessionBranch = %q, want %q", name, got, c.want)
		}
		// The pack workspace compare (publishing_app.go queueAppPack, existingAppPackRelay) uses the empty prefix.
		if got := publicationExecutionBranch("", e); got != strings.TrimPrefix(c.want, c.prefix) {
			t.Errorf("%s: pack workspace = %q", name, got)
		}
	}
	// No execution dispatch is the same as no key.
	if got := publicationExecutionBranch("fleet", agentExecution{SessionID: goldenSession}); got != "fleet/"+goldenSession {
		t.Errorf("no dispatch: %q", got)
	}
	// Prefix defaults (divergence F2): the contract builder defaults a missing prefix to "fleet" but keeps an empty one
	// (rows above); forgeProjectSettings, reading the execution snapshot, turns an empty or missing prefix into "fleet".
	if got := contract.SessionBranch(contract.ProjectContext{}, goldenSession); got != "fleet/"+goldenSession {
		t.Errorf("contract default prefix: %q", got)
	}
	for in, want := range map[string]string{`{}`: "fleet", `{"worktree":{}}`: "fleet", `{"worktree":{"branchPrefix":""}}`: "fleet",
		`{"worktree":{"branchPrefix":"custom"}}`: "custom"} {
		e := agentExecution{ProjectSnapshot: jsonBytes(projectSnapshot{Settings: json.RawMessage(in)})}
		if _, got, err := forgeProjectSettings(nil, e, "fleet"); err != nil || got != want {
			t.Errorf("forgeProjectSettings(%s) prefix = %q, %v; want %q", in, got, err, want)
		}
	}
}

// The parse back (appBranchExecution: cut the prefix, drop a 65-character "-<sha256>" suffix, then match an execution
// of that session whose canonical name is the branch) round-trips every golden name, and refuses names outside it.
func TestManagedBranchParseRoundTrip(t *testing.T) {
	env := openTestCoordinator(t, false)
	// The live settings reader turns an empty project prefix into "fleet" (divergence F2).
	for id, prefix := range map[string]string{"empty-prefix": "", "custom-prefix": "custom"} {
		var project projectWriteResult
		env.opInto(t, "project_create", doc{"requestId": "managed-branch-" + id, "id": id, "content": doc{
			"settings":     doc{"id": id, "name": id, "contextFiles": []string{"rules.md"}, "worktree": doc{"branchPrefix": prefix}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented prefix fixture."}}}}, env.ownerHeaders(), &project)
		if err := env.app.store.Read(env.ctx, nil, func(q *Request) error {
			s, got, err := loadPublishingSettings(q, id)
			if s.Worktree == nil || s.Worktree.BranchPrefix != prefix {
				t.Errorf("%s: stored prefix %+v, want %q", id, s.Worktree, prefix)
			}
			if want := cmp.Or(prefix, "fleet"); err != nil || got != want {
				t.Errorf("loadPublishingSettings(%s) prefix = %q, %v; want %q", id, got, err, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]string{} // key label -> execution ID
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := sessionPut(q, &agentSession{ID: goldenSession, ProjectID: "fleet", Access: "write", Branch: ptr(true),
			HostID: "invented-host", DirectedBy: testOwnerEmail}); err != nil {
			return err
		}
		// A session ID that itself ends in "-" and 63 characters: the parse keeps it, since only 64 are a key hash.
		odd := goldenSession + "-" + goldenKeyHash[:63]
		ids["odd"] = newID()
		if err := sessionPut(q, &agentSession{ID: odd, ProjectID: "fleet", Access: "write", Branch: ptr(true),
			HostID: "invented-host", DirectedBy: testOwnerEmail}); err != nil {
			return err
		}
		if err := executionWrite(q, &agentExecution{ID: ids["odd"], SessionID: odd, ProjectID: "fleet", HostID: ptr("invented-host"),
			State: "succeeded", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail,
			Dispatch: &agentDispatch{ProjectID: ptr("fleet")}}); err != nil {
			return err
		}
		for i, key := range []*string{nil, ptr(""), ptr("k")} {
			id := newID()
			ids[keyLabel(key)] = id
			if err := executionWrite(q, &agentExecution{ID: id, SessionID: goldenSession, ProjectID: "fleet", HostID: ptr("invented-host"),
				State: "succeeded", CreatedAt: time.Now().UnixMilli() + int64(i), DirectedBy: testOwnerEmail,
				Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: key}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.app.store.Read(env.ctx, nil, func(q *Request) error {
		for _, c := range managedBranchCases() {
			e, err := appBranchExecution(q, c.prefix, c.want)
			if err != nil {
				t.Errorf("%q: %v", c.want, err)
				continue
			}
			// nil and "" give the same name, so either execution is its owner.
			if deref(c.key) == "k" && e.ID != ids["'k'"] || deref(c.key) != "k" && e.ID != ids["nil"] && e.ID != ids["''"] {
				t.Errorf("%q resolved to %q", c.want, e.ID)
			}
			if publicationExecutionBranch(c.prefix, e) != c.want {
				t.Errorf("%q: round trip gave %q", c.want, publicationExecutionBranch(c.prefix, e))
			}
		}
		for _, bad := range []string{"other/" + goldenSession, "fleet/", "fleet/a/b"} {
			if _, err := appBranchExecution(q, "fleet", bad); err == nil || !strings.Contains(err.Error(), "requires a managed branch") {
				t.Errorf("%q: %v", bad, err)
			}
		}
		// The magic length: a 63-character suffix stays in the session ID and resolves to that session's execution.
		if e, err := appBranchExecution(q, "fleet", "fleet/"+goldenSession+"-"+goldenKeyHash[:63]); err != nil || e.ID != ids["odd"] {
			t.Errorf("63-character suffix resolved to %q, %v; want %q", e.ID, err, ids["odd"])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// appBranchFixture: the Fleet project with the repository publisher, one task and a running writer execution on
// projectpublisher.Executor whose dispatch carries workspace key key (as TestFleetAppPublishingStartAuthority).
func appBranchFixture(t *testing.T, env *testCoordEnv, key string) (task, session, source string) {
	t.Helper()
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "managed-branch-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution":   doc{"forge": true, "profiles": []string{"coding-worker"}},
			"repos":       []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"integration": doc{"mode": "pr", "autoMerge": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing fixture."}},
	}}, env.ownerHeaders(), &project)
	var detail contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Invented managed branch fixture", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &detail)
	session, source, now := newID(), newID(), time.Now()
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
			LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{projectpublisher.Capability}})}); err != nil {
			return err
		}
		profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
		if err := sessionPut(q, &agentSession{ID: session, ProjectID: "fleet", TaskID: detail.Id, Access: "write", Branch: ptr(true), HostID: host,
			DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: source, SessionID: session, ProjectID: "fleet", TaskID: detail.Id, HostID: ptr(host),
			State: "running", CreatedAt: now.UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile,
			Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key)}})
	}); err != nil {
		t.Fatal(err)
	}
	return detail.Id, session, source
}

// publishing_app.go appPublishingScope: an operator host job names a branch; only the source's canonical keyed name
// binds it (the compare against publicationExecutionBranch), and existingAppPackRelay skips a relay of the same
// session in another workspace (the compare against the pack workspace).
func TestFleetAppPublishingBranchRefusals(t *testing.T) {
	env := openTestCoordinator(t, false)
	const key, host = "invented-branch-workspace", projectpublisher.Executor
	task, session, source := appBranchFixture(t, env, key)
	keyed, keyless := "fleet/"+contract.WorkspaceSession(session, key), "fleet/"+session
	scope := func(branch string, sourceID *string) (appPublishingGrant, error) {
		var g appPublishingGrant
		err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			id := newID()
			if err := insertPublishingCommand(q, host, id, contract.PublishingCommandPayload{Action: "mark_ready", ProjectId: "fleet",
				Repo: projectpublisher.Repo, Provider: "github", Host: projectpublisher.Host, BaseBranch: "main", Branch: &branch,
				Number: ptr(int64(42)), MergeMethod: "squash", SourceExecutionId: sourceID}); err != nil {
				return err
			}
			c, err := commandGet(q, id)
			if err != nil {
				return err
			}
			c.Status = "accepted"
			if err := commandPut(q, &c); err != nil {
				return err
			}
			g, err = appPublishingScope(q, &contract.PublishingAppRequest{Action: "mark_ready", HostId: host, CommandId: id, ExecutionId: c.ExecutionID})
			return err
		})
		return g, err
	}
	if g, err := scope(keyed, nil); err != nil || g.op.Branch != keyed || g.source != source {
		t.Fatalf("canonical branch did not bind its source: %+v, %v", g.op, err)
	}
	for _, c := range []struct {
		branch string
		source *string
		want   string
	}{
		{keyless, nil, "does not match the managed branch"},     // parsed back, but no execution owns the key-less name
		{keyless, &source, "does not match the managed branch"}, // named source, other name
		{"custom/" + session, nil, "requires a managed branch"}, // outside the project prefix
	} {
		if _, err := scope(c.branch, c.source); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s (source %v): %v, want %q", c.branch, c.source != nil, err, c.want)
		}
	}

	// existingAppPackRelay: a matching relay of the same session in another workspace is not this request's relay.
	other := newID()
	g := appPublishingGrant{source: source, request: "invented-pack-request", packTask: task, packSession: session,
		packWorkspace: "/" + contract.WorkspaceSession(session, key),
		op:            projectpublisher.Operation{Action: "publish_draft", Branch: keyed, Base: "main", Head: strings.Repeat("a", 40), Title: "fixture", MergeMethod: "squash"}}
	relay := func(q *Request, exec string) error {
		return insertPublishingCommand(q, host, appPackCommandID(exec, g.request), contract.PublishingCommandPayload{
			Action: g.op.Action, ProjectId: "fleet", RequestId: g.request, Provider: "github", Host: projectpublisher.Host,
			Repo: projectpublisher.Repo, BaseBranch: "main", Branch: &g.op.Branch, ExpectedHeadSha: &g.op.Head,
			Title: &g.op.Title, Body: &g.op.Body, PackArtifactId: ptr("invented-pack"), SourceExecutionId: &exec})
	}
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := executionWrite(q, &agentExecution{ID: other, SessionID: session, ProjectID: "fleet", TaskID: task, HostID: ptr("invented-remote"),
			State: "succeeded", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail,
			Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key + "-other")}}); err != nil {
			return err
		}
		if err := relay(q, other); err != nil {
			return err
		}
		if id, err := existingAppPackRelay(q, g, "invented-missing-relay"); id != "" || err != nil {
			t.Errorf("relay of another workspace was reused: %q, %v", id, err)
		}
		if err := relay(q, source); err != nil {
			return err
		}
		if id, err := existingAppPackRelay(q, g, "invented-missing-relay"); id != appPackCommandID(source, g.request) || err != nil {
			t.Errorf("relay of the owning workspace was not found: %q, %v", id, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
