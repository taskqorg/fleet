package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-1167 through the real queue path: every run a task's session queues is bound to the task's target when it
// is queued (start, continuation, restored session, recovery), a queued run keeps its binding across a task update,
// and a replayed session_start returns its session after the task's target changed.
func TestTaskSiteTargetQueuePath(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	admin, other := siteTestTarget(), siteTestTarget()
	admin["id"], admin["scope"] = "agents-admin", "operator"
	other["id"], other["scope"], other["origin"] = "agents-other", "operator", "https://other.example"
	other["roles"] = []string{"worker", "pm"}
	capture := siteTestTarget()
	capture["id"], capture["scope"], capture["origin"] = contract.CyprusCaptureTargetID, "operator", contract.CyprusCaptureOrigin
	site := doc{"mode": "web", "defaultTargetId": "agents-admin", "targets": []doc{admin, other, capture}}
	cs := siteTestBundle(site)
	root := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", root)
	grantDir := filepath.Join(root, "project-browser")
	if err := os.Mkdir(grantDir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(grantDir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("cs.agents-admin.grant.json", string(jsonBytes(doc{"target": admin, "profiles": doc{"worker": "coding-worker"},
		"generation": "invented-task-queue-grant-generation", "accessFile": "admin.env", "headers": doc{"X-Test-Site": "SITE_TOKEN"}})))
	write("admin.env", "SITE_TOKEN=invented-original-token\n")
	cs["settings"].(doc)["id"], cs["settings"].(doc)["roles"] = "cs", doc{"worker": "coding-worker", "pm": "pm"}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	saveProject := func(requestID string) {
		t.Helper()
		var detail contract.ProjectDetailReply
		e.opInto(t, "project_detail", doc{"projectId": "cs"}, owner, &detail)
		e.opInto(t, "project_update", doc{"projectId": "cs", "requestId": requestID, "baseRevision": detail.Revision, "content": cs}, owner, &projectWriteResult{})
	}
	saveProject("site-cs")

	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "cs", "title": "Live data change", "requestId": "live", "held": true,
		"siteTargetId": "agents-admin"}, owner, &task)
	e.opInto(t, "task_release", doc{"taskId": task.Id}, owner, &contract.TaskDetail{})
	setTarget := func(id string) {
		t.Helper()
		e.opInto(t, "task_update", doc{"taskId": task.Id, "siteTargetId": id}, owner, &contract.TaskDetail{})
	}
	runs := func(where string, arg string) map[string]string {
		t.Helper()
		rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT id, coalesce(data->>'siteTargetId','')||'/'||coalesce(data->>'siteTargetFromTask','')
			FROM execution WHERE `+where, arg)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var id, v string
			if err := rows.Scan(&id, &v); err != nil {
				t.Fatal(err)
			}
			out[id] = v
		}
		return out
	}
	newRun := func(before map[string]string, where, arg string) string {
		t.Helper()
		var got []string
		for id, v := range runs(where, arg) {
			if _, ok := before[id]; !ok {
				got = append(got, v)
			}
		}
		if len(got) != 1 {
			t.Fatalf("new runs %v", got)
		}
		return got[0]
	}
	finish := func(sid string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', data=data||'{"state":"succeeded"}' WHERE session_id=$1`, sid)
	}
	const bySession, byTask = "session_id=$1", "task_id=$1"
	hostAuth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "site-host")}
	runID := func(sessionID string) string {
		t.Helper()
		for id := range runs(bySession, sessionID) {
			return id
		}
		t.Fatal("session has no queued run")
		return ""
	}
	markRunning := func(id string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET state='running', host_id='site-host',
			data=data||'{"state":"running","hostId":"site-host"}' WHERE id=$1`, id)
	}
	browserGrant := func(id string, generation *string) contract.BrowserAccessReply {
		t.Helper()
		var reply contract.BrowserAccessReply
		code, body := e.callJSON(t, "POST", contract.RouteBrowserAccess.Path, contract.BrowserAccessRequest{
			Managed: ptr(true), ProjectId: "cs", ExecutionId: &id, Generation: generation,
		}, hostAuth)
		if code != http.StatusOK || lenientDecode(jsonBytes(body), &reply) != nil {
			t.Fatalf("browser access HTTP %d", code)
		}
		return reply
	}

	// First start.
	var start contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": "cs", "taskId": task.Id, "role": "worker", "access": "write", "branch": true,
		"requestId": "s1", "text": "Change the invented record."}, owner, &start)
	sid := start.SessionId
	first := runs(bySession, sid)
	if len(first) != 1 {
		t.Fatalf("start runs %v", first)
	}
	for _, v := range first {
		if v != "agents-admin/true" {
			t.Errorf("start binding %q", v)
		}
	}
	// A replayable explicit start naming the task's target.
	explicit := doc{"projectId": "cs", "taskId": task.Id, "role": "worker", "access": "write", "branch": true,
		"siteTargetId": "agents-admin", "requestId": "s2", "text": "Invented."}
	var replay contract.SessionStartReply
	e.opInto(t, "session_start", explicit, owner, &replay)

	// The browser fence observes the same binding after a settings-only revision and a task update.
	activeID := runID(sid)
	markRunning(activeID)
	originalGrant := browserGrant(activeID, nil)
	if deref(originalGrant.TargetId) != "agents-admin" || originalGrant.Generation == nil {
		t.Fatal("active task run has no agents-admin grant")
	}
	cs["settings"].(doc)["name"] = "Site test renamed"
	saveProject("site-cs-settings")
	setTarget("agents-other")
	if kept := browserGrant(activeID, originalGrant.Generation); deref(kept.Generation) != deref(originalGrant.Generation) {
		t.Fatal("task update or settings revision revoked the active binding")
	}
	for id, v := range runs(bySession, sid) {
		if v != first[id] {
			t.Errorf("queued run %s rebound to %q", id, v)
		}
	}
	// Replay returns the existing session; a new start naming another target than the task's is refused.
	var again contract.SessionStartReply
	e.opInto(t, "session_start", explicit, owner, &again)
	if again.SessionId != replay.SessionId {
		t.Errorf("replay returned %s, want %s", again.SessionId, replay.SessionId)
	}
	explicit["requestId"] = "s3"
	if status, body := e.callJSON(t, "POST", "/api/ops/session_start", explicit, owner); status != http.StatusConflict {
		t.Errorf("conflicting explicit target: %d %v", status, body)
	}

	// F6: compare the declared task target even when it is ineligible for the new session's role.
	setTarget("agents-admin")
	for _, role := range []string{"worker", "pm"} {
		body := doc{"projectId": "cs", "taskId": task.Id, "role": role, "access": "write", "branch": true,
			"requestId": "other-" + role, "siteTargetId": "agents-other", "text": "Invented."}
		if status, reply := e.callJSON(t, "POST", "/api/ops/session_start", body, owner); status != http.StatusConflict ||
			!strings.Contains(fmt.Sprint(reply), "agents-admin") {
			t.Errorf("%s explicit target conflict: %d %v", role, status, reply)
		}
	}
	setTarget("agents-other")

	// Continuation of the same session takes the task's current target.
	finish(sid)
	before := runs(bySession, sid)
	e.opInto(t, "message_send", doc{"sessionId": sid, "text": "Continue.", "requestId": "c1"}, owner, &struct{}{})
	if v := newRun(before, bySession, sid); v != "agents-other/true" {
		t.Errorf("continuation binding %q", v)
	}

	// A restored session follows a change made while it was archived.
	finish(sid)
	e.opInto(t, "session_archive", doc{"sessionId": sid}, owner, &struct{}{})
	setTarget("agents-admin")
	e.opInto(t, "session_unarchive", doc{"sessionId": sid, "reason": "continue the live change"}, owner, &struct{}{})
	before = runs(bySession, sid)
	e.opInto(t, "message_send", doc{"sessionId": sid, "text": "Continue.", "requestId": "c2"}, owner, &struct{}{})
	if v := newRun(before, bySession, sid); v != "agents-admin/true" {
		t.Errorf("restored session binding %q", v)
	}

	// Recovery: a retried failed task starts a run bound to the task's target.
	setTarget("agents-other")
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed', data=data||'{"state":"failed"}' WHERE task_id=$1`, task.Id)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "fail"}, owner, &contract.TaskDetail{})
	before = runs(byTask, task.Id)
	e.opInto(t, "task_retry", doc{"taskId": task.Id, "reason": "retry the live change", "requestId": "r1"}, owner, &contract.TaskDetail{})
	if v := newRun(before, byTask, task.Id); v != "agents-other/true" {
		t.Errorf("recovery binding %q", v)
	}

	// F1/F2: a default selected on queue survives dispatch adopting a newer project revision.
	var unboundTask contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "cs", "title": "Default site", "held": true}, owner, &unboundTask)
	e.opInto(t, "task_release", doc{"taskId": unboundTask.Id}, owner, &contract.TaskDetail{})
	queue := func(requestID, access, requested string) string {
		t.Helper()
		var start contract.SessionStartReply
		body := doc{"projectId": "cs", "taskId": unboundTask.Id, "role": "worker", "access": access, "branch": false,
			"requestId": requestID, "text": "Invented."}
		if access == "write" {
			body["branch"] = true
		}
		if requested != "" {
			body["siteTargetId"] = requested
		}
		e.opInto(t, "session_start", body, owner, &start)
		return runID(start.SessionId)
	}
	defaultID := queue("default", "write", "")
	site["defaultTargetId"] = "agents-other"
	saveProject("site-cs-default")
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		run, err := executionGetAs[dispatchExecution](q, defaultID)
		if err != nil {
			return err
		}
		return adoptCurrentProject(q, &run)
	}); err != nil {
		t.Fatal(err)
	}
	markRunning(defaultID)
	grant := browserGrant(defaultID, nil)
	if deref(grant.TargetId) != "agents-admin" || grant.Generation == nil {
		t.Fatal("dispatch did not keep the queued default grant")
	}
	for _, tc := range []struct {
		credential, reason string
	}{{"SITE_TOKEN=invented-rotated-token\n", "grant_changed"}, {"", "credential_unavailable"}} {
		if tc.credential == "" {
			if err := os.Remove(filepath.Join(grantDir, "admin.env")); err != nil {
				t.Fatal(err)
			}
		} else {
			write("admin.env", tc.credential)
		}
		if replacement := browserGrant(defaultID, grant.Generation); replacement.Generation != nil {
			t.Fatalf("default run retained its grant after %s", tc.reason)
		}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			work := runHealth{Work: contract.RunWork{State: "observed"},
				Start: &contract.WorktreeObservation{Phase: "start"}, Last: &contract.WorktreeObservation{Phase: "exit"}}
			ended := rawObject{"id": jsonBytes(defaultID), "state": jsonBytes("succeeded"), "runHealth": jsonBytes(work)}
			if err := qualifyRunWork(q, ended, unboundTask.Id); err != nil {
				return err
			}
			if ended.text("state") != "failed" || ended.text("error") != siteAccessBlockedText(tc.reason) ||
				isTrue(readRunHealth(ended["runHealth"]).Work.NothingDelivered) {
				t.Errorf("default run closed as %q (%q), want blocked for %s", ended.text("state"), ended.text("error"), tc.reason)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// F3/F7: only the session that explicitly named the capture target selects it.
	site["targets"], site["defaultTargetId"] = []doc{capture}, capture["id"]
	saveProject("site-only-capture")
	implicit, explicitCapture := queue("implicit-capture", "read", ""), queue("explicit-capture", "read", contract.CyprusCaptureTargetID)
	for _, check := range []struct{ id, want string }{{implicit, ""}, {explicitCapture, contract.CyprusCaptureTargetID}} {
		markRunning(check.id)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			run, err := getExecution(q, check.id)
			if err != nil {
				return err
			}
			settings, err := projectSettingsByID(q, "cs")
			if err != nil {
				return err
			}
			target, _, reason := siteTargetForRun(q, "cs", agentView[siteAccessProject](settings), run)
			got := ""
			if target != nil {
				got = target.Id
			}
			if got != check.want {
				t.Errorf("queued capture selection %q, want %q (%s)", got, check.want, reason)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		prior, err := getExecution(q, explicitCapture)
		if err != nil {
			return err
		}
		task, err := taskLoad(q, unboundTask.Id)
		if err != nil {
			return err
		}
		check, err := admitFreshDeliveryCheck(q, task, &prior, "fresh-check", "Read invented evidence.")
		if err == nil && (check == nil || check.SiteTargetID != "" || check.SiteBinding == nil || check.SiteBinding.Target != nil) {
			t.Error("fresh verification did not queue without the capture target")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

}
