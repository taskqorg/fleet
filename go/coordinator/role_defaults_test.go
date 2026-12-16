package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
)

func roleProject(t *testing.T, e *testCoordEnv, id string, roles doc) {
	t.Helper()
	settings := doc{"id": id, "name": id, "contextFiles": []string{"rules.md"}}
	if roles != nil {
		settings["roles"] = roles
	}
	e.opInto(t, "project_create", doc{"id": id, "requestId": id, "content": doc{
		"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Roles fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
}

func taskSessions(t *testing.T, e *testCoordEnv, task string) (sessions int, profile, wait string) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM session WHERE task_id=$1),
		coalesce((SELECT payload->'agentConfig'->>'id' FROM session WHERE task_id=$1 LIMIT 1),''),
		(SELECT coalesce(wait_reason,'') FROM task WHERE id=$1)`, task).Scan(&sessions, &profile, &wait); err != nil {
		t.Fatal(err)
	}
	return
}

// T-FLT-1125: a worker task in a project with no roles starts on the system default worker; a task that waited on
// 'no worker role' starts on the next dispatch pass and never ends in recovery with zero runs.
func TestDefaultWorkerStartsTaskWithoutProjectRoles(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "norole", nil)
	task := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by) VALUES($1,'Waits for a role','norole','queued',$2,$3)`,
		task, noWorkerRole, testOwnerEmail)
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	if n, profile, wait := taskSessions(t, e, task); n != 1 || profile != "coding-worker" || wait != "" {
		t.Fatalf("sessions=%d profile=%q wait=%q; want one coding-worker session and no wait", n, profile, wait)
	}
}

// T-FLT-1125 (amendment 07:35): a task that never ran and sits in waiting goes back to the queue instead of recovery.
func TestNeverRunTaskIsRequeuedNotRecovered(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "norole2", nil)
	task := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by) VALUES($1,'Never ran','norole2','waiting',$2,$3)`,
		task, noWorkerRole, testOwnerEmail)
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	if s, profile, _ := taskSessions(t, e, task); s != 1 || profile != "coding-worker" {
		t.Fatalf("sessions=%d profile=%q after requeue", s, profile)
	}
}

// T-FLT-1125: a blocked role is refused at creation with the reason; the block is the project's own, others inherit.
func TestBlockedWorkerRoleRefusesTaskCreate(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "blocked", doc{"worker": "none"})
	code, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "blocked", "title": "Cannot run"}, e.ownerHeaders())
	if msg, _ := body["message"].(string); code != 400 || !strings.Contains(msg, "blocks the worker role") {
		t.Fatalf("task_create in a blocked project = %d %v", code, body)
	}
	roleProject(t, e, "inherits", nil)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "inherits", "title": "Runs"}, e.ownerHeaders()); code != 200 {
		t.Fatalf("task_create in an inheriting project = %d %v", code, body)
	}
}

// T-FLT-1125: the one resolver: override per role, inherit the rest, default-mapped profiles pass the agent check.
func TestRoleResolverOverridesAndInherits(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "mixed", doc{"worker": "claude-worker", "reviewer": "none"})
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		s := projectSettingsOf(q, "mixed")
		roles := presetSettingsOf(s).Roles
		if roles["worker"] != "claude-worker" || roles["pm"] != "pm" || roles["designer"] != "codex-designer" || roles["reviewer"] != "" {
			t.Fatalf("resolved roles = %v", roles)
		}
		if !roleBlocked(s, "reviewer") || roleBlocked(s, "worker") {
			t.Fatalf("blocked roles = %s", s["blockedRoles"])
		}
		if !profileInRoles(s, "pm") || !profileInRoles(s, "claude-worker") || profileInRoles(s, "coding-worker") {
			t.Fatal("profileInRoles ignores the default or the override")
		}
		role, id, _, unavailable := resolvePreset(q, preset{Role: "pm", Profile: "x"}, s)
		if role != "pm" || id != "pm" || unavailable != "" {
			t.Fatalf("preset = %q %q %q", role, id, unavailable)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1125 item 6: roles equal to the default are removed; real differences stay.
func TestMigrationKeepsRealRoleOverrides(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "desiign-like", doc{"worker": "claude-worker", "pm": "pm", "reviewer": "claude-reviewer", "designer": "codex-designer"})
	lifecycleSQL(t, e, `DELETE FROM system_setting WHERE key=$1`, rolesMigratedKey)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, migrateDefaultRoles); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT r.content::text FROM definition d JOIN definition_revision r ON r.kind=d.kind AND r.id=d.id AND r.revision=d.head
		WHERE d.kind='project' AND d.id='desiign-like'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Settings struct {
			Roles map[string]string `json:"roles"`
		} `json:"settings"`
	}
	if err := json.Unmarshal([]byte(content), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Settings.Roles) != 2 || got.Settings.Roles["worker"] != "claude-worker" || got.Settings.Roles["reviewer"] != "claude-reviewer" {
		t.Fatalf("roles after migration = %v", got.Settings.Roles)
	}
}

// T-FLT-1125 (amendment 07:40): a replacement dependency resolves like task_create's dependsOn, across projects.
func TestReplaceDependencyAcrossProjects(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "other-proj", nil)
	depTask(t, e, "xp-old", "Old blocker", "")
	depTask(t, e, "xp-dependent", "Dependent", "")
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by) VALUES('xp-new','other-proj','New blocker elsewhere','queued',$1)`, testOwnerEmail)
	if code, body := depSet(t, e, "xp-dependent", "xp-old", "add"); code != 200 {
		t.Fatalf("link = %d %v", code, body)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": "xp-dependent", "waiveDependencyId": "xp-old", "replaceDependencyId": "xp-new"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || d.Dependencies[0].Id != "xp-new" {
		t.Fatalf("dependencies = %+v; want only xp-new", d.Dependencies)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": "xp-dependent", "waiveDependencyId": "xp-new", "replaceDependencyId": "xp-missing"}, e.ownerHeaders()); code != 404 {
		t.Fatalf("missing replacement = %d; want 404", code)
	}
}

// T-FLT-1125 (amendment 07:50): a worker is not placed on a host with no checkout of a project that has repositories.
func TestWorkerSkipsHostWithoutCheckout(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const host = "no-checkout-host"
	roleProject2 := func(id string, repos bool) {
		settings := doc{"id": id, "name": id, "contextFiles": []string{"rules.md"}}
		if repos {
			settings["repos"] = []doc{{"id": "main", "remote": "https://github.com/taskqorg/invented.git", "forge": "github", "defaultBranch": "main"}}
		}
		e.opInto(t, "project_create", doc{"id": id, "requestId": id, "content": doc{
			"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}},
		}}, e.ownerHeaders(), &projectWriteResult{})
	}
	roleProject2("with-repos", true)
	roleProject2("no-repos", false)
	token := e.registerHost(t, host)
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{"with-repos", "no-repos"},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
	}, map[string]string{"Authorization": "Bearer " + token}); code != 200 {
		t.Fatalf("poll: %d %v", code, reply)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('worker-account','worker-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "invented", "readiness": "ready"}}}))
	for _, tc := range []struct {
		project string
		want    bool
		role    any
		access  string
	}{{"with-repos", false, "worker", "write"}, {"no-repos", true, "worker", "write"}, {"with-repos", false, nil, "write"}, {"with-repos", false, "worker", "read"}} {
		project, want := tc.project, tc.want
		var started contract.SessionStartReply
		body := doc{"projectId": project, "profileId": "coding-worker", "access": tc.access, "requestId": fmt.Sprint("w-", project, tc.role, tc.access), "text": "Do the task."}
		if tc.role != nil {
			body["role"] = tc.role
		}
		e.opInto(t, "session_start", body, e.ownerHeaders(), &started)
		run, _ := jsonText(started.ExecutionId)
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		var placed string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&placed); err != nil {
			t.Fatal(err)
		}
		if (placed == host) != want {
			t.Fatalf("%s: worker placed on %q; placed=%v, want %v", project, placed, placed == host, want)
		}
	}
}

// T-FLT-1125 review: a blocked role is also refused by presets and by visual task creation; a worker started by profile
// id (or read-only) still needs a checkout.
func TestBlockedRolesAndWorkerByProfile(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "blk-preset", doc{"worker": "none"})
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		_, id, _, unavailable := resolvePreset(q, preset{Role: "worker", Profile: "coding-worker"}, projectSettingsOf(q, "blk-preset"))
		if id != "" || !strings.Contains(unavailable, "blocks the worker role") {
			t.Fatalf("blocked worker preset = %q %q", id, unavailable)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := siteAccessRoles(rawObject{"worker": jsonBytes("claude-worker")}); rawText(got["worker"]) != "claude-worker" || rawText(got["pm"]) == "" {
		t.Fatalf("site access roles = %v", got)
	}
	// A site target naming a role whose profile equals the default still validates once the duplicate is dropped.
	if _, changed, err := dropDefaultRoles("site-test", jsonBytes(siteTestBundle(doc{"mode": "web", "targets": []doc{siteTestTarget()}})),
		map[string]string{"worker": "coding-worker"}); err != nil || !changed {
		t.Fatalf("drop default roles: changed=%v err=%v", changed, err)
	}
}
