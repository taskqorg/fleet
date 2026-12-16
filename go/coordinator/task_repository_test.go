package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
			got, err = taskStartRepo(q, taskID)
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
// task, a writer of a task naming the second repository, a reviewer of that task, and a session whose own pin is set.
// Risk: a path (continuation, reviewer, closed change) resolves another repository than the task's.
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
			"roles": doc{"worker": "coding-worker"}},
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
			return nil
		})
		return first, err
	}
	def, named := create(nil), create(doc{"repositoryId": "main"})
	for _, c := range []struct{ name, task, review, pin, want string }{
		{"default task writer", def.Id, "", "", "kvs"},
		{"named task writer", named.Id, "", "", "main"},
		{"reviewer of a named task", "", named.Id, "", "main"},
		{"reviewer of a default task", "", def.Id, "", "kvs"},
		{"own pin wins over the task", named.Id, "", "gitlab:gitlab.example.com/invented/kvs", "kvs"},
	} {
		got, err := firstRepo(c.task, c.review, c.pin)
		if err != nil || got != c.want {
			t.Errorf("%s: first repository %q (%v), want %q", c.name, got, err, c.want)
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
	if got, err := firstRepo(moving.Id, "", ""); err != nil || got != "main" {
		t.Errorf("continued turn after the change: %q %v, want main (a session keeps its repository)", got, err)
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
		caps:    map[string][]string{host: {}}, persistedSeen: map[string]float64{host: float64(nowMs())},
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
		if has := strings.Contains(got, refused) || strings.Contains(got, "checkout"); has != c.refused {
			t.Errorf("%s: verdict %q, refused=%v want %v", c.name, got, has, c.refused)
		}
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
			if err := sessionPut(q, &agentSession{ID: sid, ProjectID: project, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})}); err != nil {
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

// Requirement: a reviewer of a published head works in the repository the head was published to; admission (preflight)
// places it on a host that checks out only that repository. Risk: the reviewer follows the task's current selection.
func TestReviewerSessionPinsPublishedRepository(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host, projectID = "pin-review-host", "pin-review-head"
	hostHeaders := map[string]string{"Authorization": "Bearer " + env.registerHost(t, host)}
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "review-head-project", "id": projectID, "content": doc{
		"settings": doc{"id": projectID, "name": "Review head", "contextFiles": []string{"rules.md"},
			"roles": doc{"reviewer": codexReviewProfile},
			"repos": []doc{
				{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com"},
				{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com"},
			}, "environments": []doc{{"hostId": host, "checkoutPath": "/src/app", "repo": "main"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, env.ownerHeaders(), &project)
	if code, body := env.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
		Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, env, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-account','review-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{{"hostId": host, "binding": "review-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
		"take":     doc{"projects": []string{projectID}},
	}))
	reading := newID()
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded','review-account',$2,'{}')`, reading, host)
	lifecycleSQL(t, env, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES ($1,$2,false,'limit_reading',1,now(),$3)`,
		newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Review an invented head", "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
	q := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) error {
		return env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, fn)
	}
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	writer, source, other, otherRun := newID(), newID(), newID(), newID()
	head := strings.Repeat("c", 40)
	if err := write(func(q *Request) error {
		for _, s := range [][2]string{{writer, source}, {other, otherRun}} {
			if err := sessionPut(q, &agentSession{ID: s[0], ProjectID: projectID, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
			if err := executionWrite(q, &agentExecution{ID: s[1], SessionID: s[0], ProjectID: projectID, TaskID: task.Id, State: "running",
				CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := func(requestID, branch, sha string) (contract.SessionStartReply, error) {
		var reply contract.SessionStartReply
		err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: &requestID, Role: ptr("reviewer"),
				CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &sha, ReviewBranch: &branch}
			q.body = jsonBytes(r)
			var err error
			reply, err = sessionStart(q, &r)
			return err
		})
		return reply, err
	}
	refused := func(name string, code int, says, branch, sha string) {
		t.Helper()
		var httpErr *HTTPError
		if _, err := start(newID(), branch, sha); !errors.As(err, &httpErr) || httpErr.Code != code || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: got %v, want %d %q", name, err, code, says)
		}
	}
	refused("a head that was never pushed", 409, "was not pushed with publish_draft", "fleet/"+writer, head)
	if err := write(func(q *Request) error {
		for _, s := range []string{writer, other} {
			if err := audit(q, "publishing:invented/review-head", "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(projectID), Branch: "fleet/" + s, HeadSha: head, Number: 7, State: "OPEN", Provider: "gitlab", Host: "gitlab.example.com", Repo: "invented/app",
			}, auditExtra{ProjectID: ptr(projectID)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused("a head of another agent's branch", 403, "not the calling agent's own branch", "fleet/"+other, head)
	refused("a short head", 400, "reviewHeadSha", "fleet/"+writer, "c0ffee")

	reply, err := start("own-head", "fleet/"+writer, head)
	if err != nil {
		t.Fatalf("reviewer for the writer's own pushed head refused: %v", err)
	}
	var pin string
	if err := write(func(q *Request) error {
		s, err := sessionByID(q, reply.SessionId)
		pin = s.StartRepo
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pin != "gitlab:gitlab.example.com/invented/app" {
		t.Fatalf("reviewer pin %q, want the repository the head was published to", pin)
	}
}
