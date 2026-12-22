package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a task names the project repository its work is in (task_create, task_update repositoryId); omitted is
// the primary repository; an unknown id is refused with the valid ids; the task read shows the repository; the named
// repository is the start pin that placement, checkout, work branch and merge request follow.
// Risk: the worker searches the primary repository for work that lives in the second one.
func TestTaskRepository(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project = "invented-task-repo"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{
			"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
				{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
			},
			"roles": doc{"worker": "coding-worker"}, "execution": doc{"forge": true}, "integration": doc{"mode": "pr"},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented task repository fixture."}},
	}}, h, &doc{})

	startRepo := func(taskID string) (string, error) {
		var got string
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			got, _, err = taskStartRepo(q, taskID)
			return err
		})
		return got, err
	}

	// Default: no repository named; the read shows the primary one, marked as the default; no start pin.
	var def contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "default repo", "projectId": project}, h, &def)
	if r := def.Repository; r == nil || r.Id != "kvs" || !r.Defaulted || !r.Resolved || deref(r.Slug) != "invented/kvs" {
		t.Fatalf("default repository: %+v", r)
	}
	if got, err := startRepo(def.Id); err != nil || got != "gitlab:gitlab.example.com/invented/kvs" {
		t.Fatalf("default start repo %q %v, want the primary repository's pin", got, err)
	}

	// Named second repository.
	var named contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "named repo", "projectId": project, "repositoryId": "main"}, h, &named)
	if r := named.Repository; r == nil || r.Id != "main" || r.Defaulted || !r.Resolved || deref(r.Slug) != "invented/app" {
		t.Fatalf("named repository: %+v", r)
	}
	pin, err := startRepo(named.Id)
	if err != nil || pin != "gitlab:gitlab.example.com/invented/app" {
		t.Fatalf("named start repo %q %v", pin, err)
	}
	p := &contract.StartPayload{Project: map[string]json.RawMessage{"repos": jsonBytes([]doc{
		{"id": "kvs", "forge": "gitlab", "host": "gitlab.example.com", "remote": "https://gitlab.example.com/invented/kvs.git"},
		{"id": "main", "forge": "gitlab", "host": "gitlab.example.com", "remote": "https://gitlab.example.com/invented/app.git"},
	})}}
	if err := startFreshCheckoutAt(nil, "", p, "", pin); err != nil {
		t.Fatal(err)
	}
	var repos []struct{ ID string }
	_ = json.Unmarshal(p.Project["repos"], &repos)
	if len(repos) != 2 || repos[0].ID != "main" {
		t.Fatalf("start payload repos %+v, want main first", repos)
	}

	// Unknown id: refused with the valid ids, on create and on update; nothing changes.
	for _, c := range []struct {
		op string
		in doc
	}{
		{"task_create", doc{"title": "bad repo", "projectId": project, "repositoryId": "nope"}},
		{"task_update", doc{"taskId": named.Id, "repositoryId": "nope"}},
	} {
		code, body := e.callJSON(t, "POST", "/api/ops/"+c.op, c.in, h)
		text, _ := json.Marshal(body)
		if code != 400 || !strings.Contains(string(text), "kvs, main") {
			t.Fatalf("%s unknown repository: %d %s", c.op, code, text)
		}
	}
	// The repository is checked before any YouTrack binding or issue lookup.
	if code, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"title": "yt", "projectId": project, "repositoryId": "nope", "youtrackIssue": "ABC-1"}, h); code != 400 || !strings.Contains(fmt.Sprint(body), "kvs, main") {
		t.Fatalf("unknown repository with youtrackIssue: %d %v", code, body)
	}
	var after contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": named.Id}, h, &after)
	if after.Repository == nil || after.Repository.Id != "main" {
		t.Fatalf("a refused update changed the repository: %+v", after.Repository)
	}

	// Update selects the second repository; an empty id returns to the default.
	var up contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": def.Id, "repositoryId": "main"}, h, &up)
	if up.Repository == nil || up.Repository.Id != "main" || up.Repository.Defaulted {
		t.Fatalf("updated repository: %+v", up.Repository)
	}
	e.opInto(t, "task_update", doc{"taskId": def.Id, "repositoryId": ""}, h, &up)
	if up.Repository == nil || up.Repository.Id != "kvs" || !up.Repository.Defaulted {
		t.Fatalf("cleared repository: %+v", up.Repository)
	}

	// A named repository the project no longer has is unresolved, never the primary one.
	lifecycleSQL(t, e, `UPDATE task SET repository_id='gone' WHERE id=$1`, named.Id)
	e.opInto(t, "task_get", doc{"taskId": named.Id}, h, &after)
	if r := after.Repository; r == nil || r.Id != "gone" || r.Resolved || r.Defaulted {
		t.Fatalf("stale repository: %+v", r)
	}
	if _, err := startRepo(named.Id); err == nil {
		t.Fatal("a removed repository fell back to the primary one")
	}
}

// Requirement: a task that names a secondary repository never runs in the primary checkout. Risk: an unlabelled
// environment (the primary's) is accepted for the secondary, so the worker searches and publishes in the wrong repo.
func TestCheckoutServesRepo(t *testing.T) {
	kvs, main := "kvs", "main"
	for _, c := range []struct {
		name         string
		co           *string
		pinned, prim string
		want         bool
	}{
		{"labelled match", &main, "main", "kvs", true},
		{"labelled other", &kvs, "main", "kvs", false},
		{"unlabelled, secondary pinned", nil, "main", "kvs", false},
		{"unlabelled, primary pinned", nil, "kvs", "kvs", true},
		{"labelled primary, primary pinned", &kvs, "kvs", "kvs", true},
	} {
		if got := checkoutServesRepo(c.co, c.pinned, c.prim); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// Requirement: an explicit working directory of a task-pinned start is the task's repository checkout itself.
// Risk: a nested checkout of another repository under the task's checkout passes a prefix test.
func TestExplicitDirServesRepo(t *testing.T) {
	main := "main"
	for _, c := range []struct {
		name, dir string
		want      bool
	}{
		{"the checkout", "/src/app", true},
		{"trailing slash", "/src/app/", true},
		{"nested other repository", "/src/app/vendor", false},
		{"sibling", "/src/other", false},
	} {
		if got := explicitDirServesRepo(c.dir, "/src/app", &main, "main", "kvs"); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if explicitDirServesRepo("/src/app", "/src/app", nil, "main", "kvs") {
		t.Error("an unlabelled (primary) checkout served the secondary repository")
	}
}

// Requirement: one function (dispatchRepoPin) pins the repository of every dispatched start: a writer of a default
// task, a writer of a task naming the second repository, and a session whose own pin is set. A writer's start carries
// that one repository with verifyCheckoutOrigin, and the session keeps it (taskWriterRepo) across continuation.
// Risk: a path (continuation, change, forge authorization) resolves another repository than the task's.
func TestDispatchStartPinsTaskRepository(t *testing.T) {
	env := openTestCoordinator(t, false)
	h := env.ownerHeaders()
	const project, host = "invented-pin-repo", "pin-host"
	env.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
				{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
			},
			"environments": []doc{{"hostId": host, "checkoutPath": "/src/kvs", "repo": "kvs"}, {"hostId": host, "checkoutPath": "/src/app", "repo": "main"}},
			"roles":        doc{"worker": "coding-worker"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented pin fixture."}},
	}}, h, &doc{})
	env.registerHost(t, host)
	create := func(extra doc) contract.TaskDetail {
		var d contract.TaskDetail
		in := doc{"title": "pin " + newID(), "projectId": project}
		for k, v := range extra {
			in[k] = v
		}
		env.opInto(t, "task_create", in, h, &d)
		return d
	}
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	q := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
	// firstRepo starts a session (optionally a reviewer of reviewTask, optionally with its own pin) and reads the
	// first repository of its start payload.
	var continued *agentSession // when set, firstRepo starts another turn of this session
	var verified bool           // the last start carried verifyCheckoutOrigin with its one repository
	firstRepo := func(taskID, reviewTask, ownPin string) (string, error) {
		var first string
		err := env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s := continued
			if s != nil {
				fresh, err := sessionByID(q, s.ID) // a turn of a stored session starts from its stored state
				if err != nil {
					return err
				}
				s = &fresh
			} else {
				s = &agentSession{ID: newID(), ProjectID: project, TaskID: taskID, ReviewTaskID: reviewTask, Access: "write", Branch: ptr(true),
					DirectedBy: testOwnerEmail, AgentConfig: profile, StartRepo: ownPin}
				if reviewTask != "" {
					s.ReviewHead, s.TaskID = strings.Repeat("c", 40), ""
				}
				if err := sessionPut(q, s); err != nil {
					return err
				}
			}
			turn, err := agentEnqueue(q, s, "Work.", newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, turn.ID)
			if err != nil {
				return err
			}
			command, err := env.app.startCommand(q, &run, host, nil)
			if err != nil {
				return err
			}
			var payload contract.StartPayload
			if err := json.Unmarshal(command.Payload, &payload); err != nil {
				return err
			}
			var repos []struct{ ID string }
			if err := json.Unmarshal(payload.Project["repos"], &repos); err != nil || len(repos) == 0 {
				return fmt.Errorf("repos %s: %v", payload.Project["repos"], err)
			}
			first = repos[0].ID
			verified = isTrue(payload.VerifyCheckoutOrigin)
			if verified && len(repos) != 1 {
				return fmt.Errorf("a verified start carries %d repositories", len(repos))
			}
			return nil
		})
		return first, err
	}
	def, named := create(nil), create(doc{"repositoryId": "main"})
	for _, c := range []struct {
		name, task, review, pin, want string
		verified                      bool
	}{
		{"default task writer", def.Id, "", "", "kvs", true},
		{"named task writer", named.Id, "", "", "main", true},
		{"own pin wins over the task", named.Id, "", "gitlab:gitlab.example.com/invented/kvs", "kvs", true},
	} {
		got, err := firstRepo(c.task, c.review, c.pin)
		if err != nil || got != c.want || verified != c.verified {
			t.Errorf("%s: first repository %q verified=%v (%v), want %q verified=%v", c.name, got, verified, err, c.want, c.verified)
		}
	}
	// Continuation and change: another turn of a session follows the task's current repository, so a changed selection
	// reaches the continued worker (the executor then refuses a worktree of the old repository).
	moving := create(doc{"repositoryId": "main"})
	continued = &agentSession{ID: newID(), ProjectID: project, TaskID: moving.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}
	if err := env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, func(q *Request) error { return sessionPut(q, continued) }); err != nil {
		t.Fatal(err)
	}
	if got, err := firstRepo(moving.Id, "", ""); err != nil || got != "main" {
		t.Errorf("first turn: %q %v, want main", got, err)
	}
	env.opInto(t, "task_update", doc{"taskId": moving.Id, "repositoryId": "kvs"}, h, &contract.TaskDetail{})
	if got, err := firstRepo(moving.Id, "", ""); err != nil || got != "main" || !verified {
		t.Errorf("continued turn after the change: %q verified=%v %v, want main verified (a session keeps its repository)", got, verified, err)
	}
	var binding taskWriterBinding
	if err := env.app.store.Read(env.ctx, q, func(q *Request) error {
		s, err := sessionByID(q, continued.ID)
		if err == nil {
			err = json.Unmarshal(s.rest[taskWriterRepositoryField], &binding)
		}
		return err
	}); err != nil || binding.ID != "main" || binding.ProjectID != project || binding.Ref != "gitlab:gitlab.example.com/invented/app" {
		t.Errorf("frozen writer binding %+v (%v), want main", binding, err)
	}
	// Forge authorization of the running session still selects its own repository, and the next session follows the change.
	var frozen string
	if err := env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		settings, _, err := forgeProjectSettings(q, agentExecution{SessionID: continued.ID}, project)
		frozen = forgeSelectedRepoSlug(settings, host)
		return err
	}); err != nil || frozen != "invented/app" {
		t.Errorf("forge repository of the running session %q (%v), want invented/app", frozen, err)
	}
	continued = nil
	if got, err := firstRepo(moving.Id, "", ""); err != nil || got != "kvs" {
		t.Errorf("next session after the change: %q %v, want kvs", got, err)
	}
	// A named repository removed from the project refuses the start; it never falls back to the primary one.
	lifecycleSQL(t, env, `UPDATE task SET repository_id='gone' WHERE id=$1`, named.Id)
	if got, err := firstRepo(named.Id, "", ""); err == nil {
		t.Errorf("a removed repository started on %q", got)
	}
}

// Requirement: placement of a task that names the second repository uses only a checkout of that repository: an
// environment without `repo` (the primary's) is refused, and an explicit working directory must be the checkout itself.
// Risk: the worker is placed on the primary checkout and searches and publishes there.
func TestPlacementPinsTaskRepositoryCheckout(t *testing.T) {
	env := openTestCoordinator(t, false)
	h := env.ownerHeaders()
	const project, host = "invented-place-repo", "place-host"
	repos := []doc{
		{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
		{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
	}
	env.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings":     doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "repos": repos},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented placement fixture."}},
	}}, h, &doc{})
	var def, named contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "place default", "projectId": project}, h, &def)
	env.opInto(t, "task_create", doc{"title": "place named", "projectId": project, "repositoryId": "main"}, h, &named)
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	k := &dispatchContext{
		hostIDs: []string{host},
		hosts:   map[string]dispatchHost{host: {ID: host, Holder: ptr(testOwnerEmail)}},
		caps:    map[string][]string{host: {string(contract.CapabilityCheckoutOriginV1)}}, persistedSeen: map[string]float64{host: float64(nowMs())},
		loads: map[string]*hostLoadObservation{host: hostLoadFromContract(testPlacementLoad(), nowMs())},
	}
	// place: the placement verdict of a start for taskID with the given environments and explicit directory.
	place := func(taskID string, envs []doc, dir string) string {
		t.Helper()
		var cause string
		sid := newID()
		if err := env.app.store.Write(env.ctx, q0(env), []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := sessionPut(q, &agentSession{ID: sid, ProjectID: project, TaskID: taskID, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
			run := &dispatchExecution{SessionID: sid, TaskID: ptr(taskID), DirectedBy: ptr(testOwnerEmail),
				Dispatch:        &dispatchSpec{ProjectID: ptr(project), Harness: "codex", Host: ptr(host), Access: ptr("write"), WorkingDirectory: strPtr(dir)},
				ProjectSnapshot: jsonBytes(doc{"settings": doc{"repos": repos, "environments": envs}})}
			cs, err := env.app.rankFixedCandidates(q, run, k)
			if err != nil || len(cs) == 0 {
				return fmt.Errorf("rank: %d candidates, %v", len(cs), err)
			}
			cause = cs[0].Cause
			if cs[0].Skipped != "" && cause == "" {
				cause = cs[0].Skipped
			}
			return errForcedRollback
		}); !errors.Is(err, errForcedRollback) {
			t.Fatal(err)
		}
		return cause
	}
	unlabelled := []doc{{"hostId": host, "checkoutPath": "/src/kvs"}}
	both := []doc{{"hostId": host, "checkoutPath": "/src/kvs", "repo": "kvs"}, {"hostId": host, "checkoutPath": "/src/app", "repo": "main"}}
	refused := string(RefusalHostReviewCheckout)
	for _, c := range []struct {
		name, task, dir string
		envs            []doc
		refused         bool
	}{
		{"default task on the primary checkout", def.Id, "", unlabelled, false},
		{"named task, only the primary's unlabelled checkout", named.Id, "", unlabelled, true},
		{"named task, its labelled checkout", named.Id, "", both, false},
		{"named task, explicit directory is its checkout", named.Id, "/src/app", both, false},
		{"named task, explicit directory is the other checkout", named.Id, "/src/kvs", both, true},
		{"named task, explicit directory nested in its checkout", named.Id, "/src/app/vendor", both, true},
		{"default task, host holds only the second repository's checkout", def.Id, "", []doc{{"hostId": host, "checkoutPath": "/src/app", "repo": "main"}}, true},
		{"default task, explicit directory is the second repository", def.Id, "/src/app", both, true},
	} {
		got := place(c.task, c.envs, c.dir)
		if has := strings.Contains(got, refused) || strings.Contains(got, "checkout") || strings.Contains(got, "no-environment"); has != c.refused {
			t.Errorf("%s: verdict %q, refused=%v want %v", c.name, got, has, c.refused)
		}
	}
	// A pinned writer verifies its checkout origin, so an executor without checkout-origin-v1 is not placed.
	k.caps[host] = []string{}
	if got := place(named.Id, both, ""); !strings.Contains(got, string(contract.CapabilityCheckoutOriginV1)) {
		t.Errorf("named task on an executor without checkout-origin-v1: verdict %q", got)
	}
}

func q0(env *testCoordEnv) *Request {
	return &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
}

// Requirement: the coordinator's forge authorization (record_code_review, publishing) selects the repository the
// session works in. Risk: with the primary's environment listed first, a task naming the second repository checks it
// out but its merge request is rejected as another repository.
func TestForgeSelectionFollowsTaskRepository(t *testing.T) {
	env := openTestCoordinator(t, false)
	h := env.ownerHeaders()
	const project, host = "invented-forge-repo", "forge-host"
	repos := []doc{
		{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com"},
		{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com"},
	}
	envs := []doc{{"hostId": host, "checkoutPath": "/src/kvs", "repo": "kvs"}, {"hostId": host, "checkoutPath": "/src/app", "repo": "main"}}
	env.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings":     doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "repos": repos},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented forge fixture."}},
	}}, h, &doc{})
	for _, c := range []struct{ repo, want string }{{"main", "invented/app"}, {"", "invented/kvs"}} {
		in := doc{"title": "forge " + c.want, "projectId": project}
		if c.repo != "" {
			in["repositoryId"] = c.repo
		}
		var task contract.TaskDetail
		env.opInto(t, "task_create", in, h, &task)
		sid := newID()
		var got string
		if err := env.app.store.Write(env.ctx, q0(env), []string{GLOBAL, DISPATCH}, func(q *Request) error {
			writer := &agentSession{ID: sid, ProjectID: project, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})}
			if err := bindTaskWriter(q, writer); err != nil {
				return err
			}
			if err := sessionPut(q, writer); err != nil {
				return err
			}
			settings, _, err := forgeProjectSettings(q, agentExecution{SessionID: sid,
				ProjectSnapshot: jsonBytes(doc{"settings": doc{"repos": repos, "environments": envs}})}, project)
			got = forgeSelectedRepoSlug(settings, host)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("task naming %q: forge repository %q, want %q", c.repo, got, c.want)
		}
	}
}

// Requirement: an environment that names no repository serves the primary repository, at placement and at start alike.
// Risk: placement accepts the primary's unlabelled checkout and the bound writer's start then refuses it on every
// attempt ("no matching checkout"), so default tasks of a multi-repository project never start.
func TestBoundWriterStartsOnUnlabelledPrimaryCheckout(t *testing.T) {
	env := openTestCoordinator(t, false)
	h := env.ownerHeaders()
	const project, host = "invented-unlabelled-repo", "unlabelled-host"
	env.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com"},
				{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com"},
			},
			"environments": []doc{{"hostId": host, "checkoutPath": "/src/kvs"}},
			"roles":        doc{"worker": "coding-worker"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented unlabelled fixture."}},
	}}, h, &doc{})
	env.registerHost(t, host)
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	for _, c := range []struct {
		name, repo string
		started    bool
	}{{"default task", "", true}, {"task naming the primary", "kvs", true}, {"task naming the secondary", "main", false}} {
		in := doc{"title": "unlabelled " + c.name, "projectId": project}
		if c.repo != "" {
			in["repositoryId"] = c.repo
		}
		var task contract.TaskDetail
		env.opInto(t, "task_create", in, h, &task)
		var verified bool
		err := env.app.store.Write(env.ctx, q0(env), []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s := &agentSession{ID: newID(), ProjectID: project, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile}
			if err := sessionPut(q, s); err != nil {
				return err
			}
			turn, err := agentEnqueue(q, s, "Work.", newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, turn.ID)
			if err != nil {
				return err
			}
			command, err := env.app.startCommand(q, &run, host, nil)
			if err != nil {
				return err
			}
			var payload contract.StartPayload
			if err := json.Unmarshal(command.Payload, &payload); err != nil {
				return err
			}
			verified = isTrue(payload.VerifyCheckoutOrigin)
			return nil
		})
		if started := err == nil && verified; started != c.started {
			t.Errorf("%s: started verified=%v (%v), want %v", c.name, verified, err, c.started)
		}
	}
}

// addTestCheckout adds a checkout of the project's primary repository on host to the project's environments, as a
// writer start that verifies its checkout origin needs one there.
func addTestCheckout(t *testing.T, e *testCoordEnv, project, host, path string) {
	t.Helper()
	var p contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, e.ownerHeaders(), &p)
	var environments []contract.ProjectEnvironment
	if raw := p.Content.Settings.Rest["environments"]; jsonGiven(raw) {
		if err := json.Unmarshal(raw, &environments); err != nil {
			t.Fatal(err)
		}
	}
	environments = append(environments, contract.ProjectEnvironment{HostId: ptr(host), CheckoutPath: ptr(path)})
	p.Content.Settings.Rest["environments"] = jsonBytes(environments)
	e.opInto(t, "project_update", doc{"projectId": project, "requestId": newID(), "baseRevision": p.Revision,
		"content": p.Content}, e.ownerHeaders(), &projectWriteResult{})
}

// A writer start that verifies its checkout origin is placed only on a host with a configured checkout of its
// repository: a host that only reports the project among its roots is refused at placement with the reason, never
// picked and then refused by startCommand (which left the run waiting with no reason).
func TestOriginVerifyingWriterNeedsConfiguredCheckout(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const project, host = "desiign", "roots-only-host"
	var registered contract.HostWriteReply
	e.opInto(t, "hosts_register", doc{"id": host, "holder": testOwnerEmail}, e.ownerHeaders(), &registered)
	if code, _ := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityCheckoutOriginV1), "codex"},
	}, map[string]string{"Authorization": "Bearer " + deref(registered.Secret)}); code != 200 {
		t.Fatalf("poll: %d", code)
	}
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Roots-only writer fixture", "projectId": project}, e.ownerHeaders(), &task)
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "hostId": host,
		"profileId": "codex-researcher", "requestId": "roots-only-writer", "text": "Fixture work"}, e.ownerHeaders(), &started)
	id, _ := jsonText(started.ExecutionId)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var placed, reason, detail string
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''),coalesce(wait_reason,''),coalesce(data->>'waitDetail',''),
		(SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start') FROM execution WHERE id=$1`, id).
		Scan(&placed, &reason, &detail, &commands); err != nil {
		t.Fatal(err)
	}
	if placed != "" || commands != 0 || reason != "placement" || !strings.Contains(detail, host+" has no environment for project "+project) {
		t.Fatalf("roots-only host: placed=%q commands=%d wait=%q detail=%q", placed, commands, reason, detail)
	}
}

// Requirement: placement and startCommand apply one rule to an explicit working directory of a start that verifies
// its checkout origin, the single-repository writer that names no repository included.
// Risk: placement accepts a working directory that is not a configured checkout (a subfolder), and startCommand's
// restrictTaskCheckout then refuses the placed run with 409 on every attempt ("placed then waits").
func TestSingleRepoWriterWorkingDirectoryMatchesStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	const project, host, checkout = "invented-single-repo-dir", "single-repo-dir-host", "/src/single-app"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"id": "app", "remote": "https://gitlab.example.com/invented/single-app.git",
				"forge": "gitlab", "host": "gitlab.example.com"}},
			"environments": []doc{{"hostId": host, "checkoutPath": checkout}},
			"roles":        doc{"worker": "coding-worker"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented single-repository fixture."}},
	}}, h, &doc{})
	var registered contract.HostWriteReply
	e.opInto(t, "hosts_register", doc{"id": host, "holder": testOwnerEmail}, h, &registered)
	if code, _ := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
		Capabilities: []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityCheckoutOriginV1), "codex"},
	}, map[string]string{"Authorization": "Bearer " + deref(registered.Secret)}); code != 200 {
		t.Fatalf("poll: %d", code)
	}
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	for _, c := range []struct {
		name, dir string
		placed    bool
	}{{"subfolder of the checkout", checkout + "/sub", false}, {"the configured checkout", checkout, true}} {
		var task contract.TaskDetail
		e.opInto(t, "task_create", doc{"title": "single-repo dir " + c.name, "projectId": project}, h, &task)
		var id string
		if err := e.app.store.Write(e.ctx, q0(e), []string{GLOBAL, DISPATCH}, func(q *Request) error {
			s := &agentSession{ID: newID(), ProjectID: project, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile, WorkingDirectory: c.dir}
			if err := sessionPut(q, s); err != nil {
				return err
			}
			turn, err := agentEnqueue(q, s, "Work.", newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			id = turn.ID
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var placed, reason, detail string
		var commands int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''),coalesce(wait_reason,''),coalesce(data->>'waitDetail',''),
			(SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start') FROM execution WHERE id=$1`, id).
			Scan(&placed, &reason, &detail, &commands); err != nil {
			t.Fatal(err)
		}
		if c.placed {
			if placed != host || commands != 1 {
				t.Errorf("%s: placed=%q commands=%d wait=%q detail=%q, want a start on %s", c.name, placed, commands, reason, detail, host)
			}
			continue
		}
		if placed != "" || commands != 0 || reason != "placement" || !strings.Contains(detail, "working directory is not a checkout") {
			t.Errorf("%s: placed=%q commands=%d wait=%q detail=%q, want a placement refusal", c.name, placed, commands, reason, detail)
		}
	}
}
