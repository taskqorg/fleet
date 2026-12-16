package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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

// setProjectRoles replaces a project's own roles through project_update, the editor's entry point.
func setProjectRoles(t *testing.T, e *testCoordEnv, id string, roles doc) {
	t.Helper()
	var ctx struct {
		Revision int64 `json:"revision"`
		Content  doc   `json:"content"`
	}
	e.opInto(t, "project_context", doc{"projectId": id}, e.ownerHeaders(), &ctx)
	settings := ctx.Content["settings"].(map[string]any)
	if roles == nil {
		delete(settings, "roles")
	} else {
		settings["roles"] = roles
	}
	e.opInto(t, "project_update", doc{"projectId": id, "requestId": newID(), "baseRevision": ctx.Revision, "content": ctx.Content},
		e.ownerHeaders(), &projectWriteResult{})
}

// lifecycleSweep runs the task lifecycle decision for one task, as the lifecycle sweep does.
func lifecycleSweep(t *testing.T, e *testCoordEnv, task string) string {
	t.Helper()
	var disposition string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		disposition, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return disposition
}

// taskStateOf: the task's state, wait reason and the recovery Problems naming it.
func taskStateOf(t *testing.T, e *testCoordEnv, task string) (state, wait string, problems int) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(wait_reason,''),
		(SELECT count(*) FROM problem p WHERE p.cause LIKE '%'||t.id||'%' OR p.work=coalesce(t.code,t.id))
		FROM task t WHERE t.id=$1`, task).Scan(&state, &wait, &problems); err != nil {
		t.Fatal(err)
	}
	return
}

// T-FLT-1125 amendment 07:35 (the dead end), through the real entry points. A waiting task that never ran, whose
// project has no worker: one lifecycle sweep puts it back in the queue (never in progress, never in recovery, no
// Problem); once the role is fixed, one dispatch pass starts it on the default worker. The same holds for a task that
// already reached 'awaiting recovery' (T-TGH-2's live state) or 'awaiting result' with zero runs, and a dispatch pass alone starts a task
// still waiting on 'no worker role' once the role exists.
func TestNeverRunTaskStartsOnePassAfterRoleFix(t *testing.T) {
	e := openTestCoordinator(t, false)
	for i, wait := range []string{noWorkerRole, awaitingRecovery, awaitingResult} {
		project := fmt.Sprintf("late-role-%d", i)
		roleProject(t, e, project, doc{"worker": "none"})
		task := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by) VALUES($1,'Waits for its worker',$2,'waiting',$3,$4)`,
			task, project, wait, testOwnerEmail)
		disposition := lifecycleSweep(t, e, task)
		if state, reason, problems := taskStateOf(t, e, task); state != "queued" || problems != 0 {
			t.Fatalf("%s: one sweep left the never-run task %s/%q with %d Problems (%s); want queued, none", wait, state, reason, problems, disposition)
		}
		if err := e.app.dispatchPass(e.ctx, true); err != nil { // still no worker: it waits, nothing starts
			t.Fatal(err)
		}
		if n, _, reason := taskSessions(t, e, task); n != 0 || reason != noWorkerRole {
			t.Fatalf("%s: blocked worker: sessions=%d wait=%q", wait, n, reason)
		}
		lifecycleSweep(t, e, task)
		if state, reason, problems := taskStateOf(t, e, task); state == "in_progress" || reason == awaitingRecovery || problems != 0 {
			t.Fatalf("%s: a later sweep sent the never-run task to %s/%q with %d Problems", wait, state, reason, problems)
		}
		setProjectRoles(t, e, project, nil) // the block is removed: the default worker plays the role
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatal(err)
		}
		if n, profile, reason := taskSessions(t, e, task); n != 1 || profile != "coding-worker" || reason != "" {
			t.Fatalf("%s: after the fix: sessions=%d profile=%q wait=%q; want one coding-worker session", wait, n, profile, reason)
		}
	}
	// No sweep in between: a task still waiting on 'no worker role' starts in the first dispatch pass after the fix.
	roleProject(t, e, "late-role-pass", nil)
	task := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by) VALUES($1,'Waited for a role','late-role-pass','waiting',$2,$3)`,
		task, noWorkerRole, testOwnerEmail)
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if n, profile, _ := taskSessions(t, e, task); n != 1 || profile != "coding-worker" {
		t.Fatalf("waiting on no worker role: sessions=%d profile=%q after one pass", n, profile)
	}
}

// T-FLT-1125: only a task that never ran leaves 'awaiting recovery' or 'awaiting result' for the queue. A task with a failed run and no
// recovery row (the run linked directly, only through the task's session, or a helper run with no primary run) and a
// task whose running execution is linked only as its delivery verification run all ran: neither settling nor the lifecycle sweep puts them back in the queue.
func TestRanTaskNeverRequeuedAsNeverRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name  string
		setup func(task, session, run string)
	}{
		{"failed run linked by its session only", func(task, session, run string) {
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)`, session, task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at,ended_at)
				VALUES($1,'agent_run','failed','confirmed',$2,$3,now()-interval '1 hour',now())`, run, session, testOwnerEmail)
		}},
		{"failed run without session", func(task, _, run string) {
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,directed_by,started_at,ended_at)
				VALUES($1,'agent_run','failed','confirmed',$2,$3,now()-interval '1 hour',now())`, run, task, testOwnerEmail)
		}},
		{"failed helper run linked directly, no primary run", func(task, _, run string) {
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,directed_by,started_at,ended_at)
				VALUES($1,'child_agent','failed','confirmed',$2,$3,now()-interval '1 hour',now())`, run, task, testOwnerEmail)
		}},
		{"running run linked by delivery only", func(task, _, run string) {
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,directed_by,started_at)
				VALUES($1,'agent_run','running','confirmed',$2,now()-interval '1 minute')`, run, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,execution_id,deadline)
				VALUES('verify:'||$1::text,$1,$2,now()+interval '1 hour')`, task, run)
		}},
	} {
		for _, wait := range []string{awaitingRecovery, awaitingResult} {
			t.Run(tc.name+"/"+wait, func(t *testing.T) {
				task, session, run := newID(), newID(), newID()
				lifecycleSQL(t, e, `INSERT INTO task(id,title,state,wait_reason,directed_by) VALUES($1,'Ran once','waiting',$2,$3)`,
					task, wait, testOwnerEmail)
				tc.setup(task, session, run)
				// Settling, as every run end and lifecycle step does, before any recovery row exists.
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					_, err := settleTask(q, task, "")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if state, reason, _ := taskStateOf(t, e, task); state != "waiting" || reason == "" {
					t.Fatalf("settling a task that ran moved it to %s/%q; want it waiting on its recovery or result", state, reason)
				}
				disposition := lifecycleSweep(t, e, task)
				if state, reason, _ := taskStateOf(t, e, task); state != "waiting" || reason == "" {
					t.Fatalf("the sweep moved a task that ran to %s/%q (%s); want it waiting, never queued", state, reason, disposition)
				}
			})
		}
	}
}

// T-FLT-1125 replan item 2: every creation path refuses a task needing a blocked role: the worker block, the designer
// block for Fleet's visual and unknown tasks, and a bot's run creating a task (a created link, which autostart runs).
func TestBlockedRoleRefusedOnEveryCreatePath(t *testing.T) {
	e := openTestCoordinator(t, false)
	if code, _ := e.callJSON(t, "POST", "/api/ops/project_context", doc{"projectId": "fleet"}, e.ownerHeaders()); code != 200 {
		roleProject(t, e, "fleet", nil)
	}
	setProjectRoles(t, e, "fleet", doc{"designer": "none"})
	for _, impact := range []string{"visual", "unknown"} {
		code, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "fleet", "title": "Visual " + impact,
			"completionRequirements": doc{"visualImpact": impact}}, e.ownerHeaders())
		if msg, _ := body["message"].(string); code != 400 || !strings.Contains(msg, "blocks the designer role") {
			t.Fatalf("%s task with a blocked designer = %d %v", impact, code, body)
		}
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "fleet", "title": "Nonvisual",
		"completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders()); code != 200 {
		t.Fatalf("nonvisual task with a blocked designer = %d %v", code, body)
	}
	const project, bot, session, run = "bot-blocked", "bot-blocked-duty", "bot-blocked-session", "bot-blocked-run"
	roleProject(t, e, project, doc{"worker": "none"})
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, session, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id) VALUES ($1,$2,'agent_run','running',$3,$4)`,
		run, project, session, bot)
	// The bot's own run creates the task: it is linked as created (not managed), so autostart would run it.
	for _, args := range []doc{{"title": "Own task"}} {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		_, err := e.app.runOp(q, "task_create", jsonBytes(args), nil)
		if err == nil || !strings.Contains(err.Error(), "blocks the worker role") {
			t.Fatalf("bot-created task %v in a blocked project: %v", args, err)
		}
	}
}

// T-FLT-1125 replan item 4: the migration removes a role equal to the default, and a site grant issued for that role
// keeps matching in Setup and readiness (effective roles), and the PM check reads the inherited pm.
func TestMigrationKeepsSiteGrantMatching(t *testing.T) {
	e := openTestCoordinator(t, false)
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	dir := filepath.Join(root, "project-browser")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	target := siteTestTarget()
	e.opInto(t, "project_create", doc{"id": "site-test", "requestId": "site-migrate", "content": siteTestBundle(doc{"mode": "web", "targets": []doc{target}})},
		e.ownerHeaders(), &projectWriteResult{})
	grant := doc{"target": target, "profiles": doc{"worker": "coding-worker"}, "generation": "invented-test-generation-for-site-access",
		"siteReadOnly": true, "accessFile": "site.env", "headers": doc{"X-Site-Test-Token": "SITE_TOKEN"}}
	for name, value := range map[string][]byte{"site-test.production.grant.json": jsonBytes(grant), "site.env": []byte("SITE_TOKEN=invented-site-secret\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string) {
		t.Helper()
		var readiness contract.ProjectReadinessReply
		e.opInto(t, "project_readiness", doc{"projectId": "site-test", "mode": "status"}, e.ownerHeaders(), &readiness)
		// The project page's Setup reads the authored settings: it resolves the roles itself (projectSetupFor).
		var page struct {
			Setup      contract.ProjectSetup      `json:"setup"`
			SiteAccess contract.ProjectSiteAccess `json:"siteAccess"`
		}
		e.opInto(t, "project_context", doc{"projectId": "site-test"}, e.ownerHeaders(), &page)
		for name, view := range map[string]struct {
			setup  contract.ProjectSetup
			access contract.ProjectSiteAccess
		}{"readiness": {*readiness.Setup, *readiness.SiteAccess}, "Setup": {page.Setup, page.SiteAccess}} {
			if len(view.access.Targets) != 1 || view.access.Targets[0].ReasonCode == "grant_does_not_match" {
				t.Fatalf("%s, %s: site target = %+v", when, name, view.access.Targets)
			}
			for _, c := range view.setup.Checks {
				if c.Kind == contract.ProjectSetupCheckKindPm && c.ReasonCode == "pm_not_configured" {
					t.Fatalf("%s, %s: the PM check ignores the inherited pm role", when, name)
				}
			}
		}
	}
	check("before migration")
	lifecycleSQL(t, e, `DELETE FROM system_setting WHERE key=$1`, rolesMigratedKey)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, migrateDefaultRoles); err != nil {
		t.Fatal(err)
	}
	var own struct {
		Content struct {
			Settings struct {
				Roles map[string]string `json:"roles"`
			} `json:"settings"`
		} `json:"content"`
	}
	e.opInto(t, "project_context", doc{"projectId": "site-test"}, e.ownerHeaders(), &own)
	if len(own.Content.Settings.Roles) != 0 {
		t.Fatalf("migration kept roles equal to the default: %v", own.Content.Settings.Roles)
	}
	check("after migration")
}

// T-FLT-1125 replan "one resolver": readers outside dispatch see the effective roles too: agent_effective lists the
// default-mapped role, and Talk to PM, presets and session_start accept the default profiles.
func TestEffectiveRolesInAgentEffective(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "eff", nil)
	var out contract.AgentEffectiveReply
	e.opInto(t, "agent_effective", doc{"projectId": "eff", "id": "coding-worker"}, e.ownerHeaders(), &out)
	if len(out.Layers) == 0 || !slices.Contains(out.Layers[0].Fields, "role:worker") {
		t.Fatalf("agent_effective role layer = %+v; want role:worker from the default", out.Layers)
	}
}

// T-FLT-1125 replan item 7: a profile-only worker start, read-only included, is recorded as the worker role on its
// session, so it keeps its checkout requirement after the worker role changes in the system default and the project,
// although the unstarted run then reads the current project (start_project.go, T-FLT-1132).
func TestWorkerStartFixedAtQueue(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const host = "fixed-host"
	e.opInto(t, "project_create", doc{"id": "fixed", "requestId": "fixed", "content": doc{
		"settings": doc{"id": "fixed", "name": "fixed", "contextFiles": []string{"rules.md"},
			"repos": []doc{{"id": "main", "remote": "https://github.com/taskqorg/invented.git", "forge": "github", "defaultBranch": "main"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
	token := e.registerHost(t, host)
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{"fixed"},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
	}, map[string]string{"Authorization": "Bearer " + token}); code != 200 {
		t.Fatalf("poll: %d %v", code, reply)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('fixed-account','fixed-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "invented", "readiness": "ready"}}}))
	var runs []string
	for _, access := range []string{"write", "read"} {
		var started contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": "fixed", "profileId": "coding-worker", "access": access,
			"requestId": "fixed-" + access, "text": "Do the task."}, e.ownerHeaders(), &started)
		run, _ := jsonText(started.ExecutionId)
		runs = append(runs, run)
	}
	// Both starts, read-only included, are recorded as worker starts on their sessions.
	for _, run := range runs {
		var role string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(s.payload->>'role','') FROM session s JOIN execution x ON x.session_id=s.id WHERE x.id=$1`, run).Scan(&role); err != nil || role != "worker" {
			t.Fatalf("run %s session role %q (%v); want worker", run, role, err)
		}
	}
	// The worker role changes after queueing, in the system default and in the project.
	lifecycleSQL(t, e, `UPDATE system_setting SET value=jsonb_set(value,'{worker}','"claude-worker"') WHERE key=$1`, defaultRolesKey)
	setProjectRoles(t, e, "fixed", doc{"worker": "antigravity-worker"})
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		var placed string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&placed); err != nil {
			t.Fatal(err)
		}
		if placed == host {
			t.Fatalf("run %s placed on a host with no checkout after the worker role changed", run)
		}
	}
}
