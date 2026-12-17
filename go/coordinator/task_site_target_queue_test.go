package main

import (
	"net/http"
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
	admin["id"], admin["scope"], admin["roles"] = "agents-admin", "operator", []string{"worker", "pm"}
	other["id"], other["scope"], other["origin"] = "agents-other", "operator", "https://other.example"
	cs := siteTestBundle(doc{"mode": "web", "targets": []doc{admin, other}})
	cs["settings"].(doc)["id"], cs["settings"].(doc)["roles"] = "cs", doc{"worker": "coding-worker", "pm": "pm"}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	var detail contract.ProjectDetailReply
	e.opInto(t, "project_detail", doc{"projectId": "cs"}, owner, &detail)
	e.opInto(t, "project_update", doc{"projectId": "cs", "requestId": "site-cs", "baseRevision": detail.Revision, "content": cs}, owner, &projectWriteResult{})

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

	// A task update binds later runs only: the queued run keeps its binding.
	setTarget("agents-other")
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
}
