package main

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"
	"time"

	"fleet/contract"
)

func depTask(t *testing.T, e *testCoordEnv, id, title, outcome string) string {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by) VALUES($1,'desiign',$2,$3,'queued',$4)`,
		id, title, outcome, testOwnerEmail)
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &d)
	return deref(d.Code)
}

func depSet(t *testing.T, e *testCoordEnv, task, on, action string) (int, map[string]any) {
	t.Helper()
	return e.callJSON(t, "POST", "/api/ops/task_dependency_set", doc{"taskId": task, "dependsOn": on, "action": action}, e.ownerHeaders())
}

// T-FLT-1106: a blocks link is added to and removed from a live task by one op, by id or code.
func TestTaskDependencySetAddRemove(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTask(t, e, "dep-add-a", "Predecessor", "")
	depTask(t, e, "dep-add-b", "Dependent", "")
	if code, body := depSet(t, e, "dep-add-b", a, "add"); code != 200 {
		t.Fatalf("add by code = %d %v", code, body)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-add-b"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || d.Dependencies[0].Id != "dep-add-a" || d.Dependencies[0].Ready == nil || *d.Dependencies[0].Ready {
		t.Fatalf("dependencies = %+v; want one unready link to dep-add-a", d.Dependencies)
	}
	if code, body := depSet(t, e, "dep-add-b", "dep-add-a", "add"); code != 200 { // repeating is safe
		t.Fatalf("repeat add = %d %v", code, body)
	}
	if code, body := depSet(t, e, "dep-add-b", "T-NOPE-9", "add"); code != 404 {
		t.Fatalf("unknown prerequisite = %d %v; want 404", code, body)
	}
	if code, body := depSet(t, e, "dep-add-b", "dep-add-a", "remove"); code != 200 {
		t.Fatalf("remove = %d %v", code, body)
	}
	if code, body := depSet(t, e, "dep-add-b", "dep-add-a", "remove"); code != 409 {
		t.Fatalf("remove of a missing link = %d %v; want 409", code, body)
	}
	if code, _ := depSet(t, e, "dep-add-b", "dep-add-a", "toggle"); code != 400 {
		t.Fatalf("bad action = %d; want 400", code)
	}
}

// T-FLT-1106: every way to add a blocks link refuses a cycle with 409 and the path.
func TestTaskDependencyCycle(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTask(t, e, "dep-cyc-a", "A", "")
	b := depTask(t, e, "dep-cyc-b", "B", "")
	c := depTask(t, e, "dep-cyc-c", "C", "")
	if code, body := depSet(t, e, "dep-cyc-b", "dep-cyc-a", "add"); code != 200 {
		t.Fatalf("b after a = %d %v", code, body)
	}
	if code, body := depSet(t, e, "dep-cyc-c", "dep-cyc-b", "add"); code != 200 {
		t.Fatalf("c after b = %d %v", code, body)
	}
	for _, tc := range []struct{ name, task, on, want string }{
		{"self", "dep-cyc-a", "dep-cyc-a", a + " depends on " + a + "."},
		{"direct", "dep-cyc-a", "dep-cyc-b", a + " depends on " + b + ". " + b + " depends on " + a + "."},
		{"transitive", "dep-cyc-a", "dep-cyc-c", a + " depends on " + c + ". " + c + " depends on " + b + ". " + b + " depends on " + a + "."},
	} {
		code, body := depSet(t, e, tc.task, tc.on, "add")
		if msg, _ := body["message"].(string); code != 409 || msg != "This link creates a cycle. "+tc.want {
			t.Fatalf("%s: %d %q; want 409 %q", tc.name, code, msg, "This link creates a cycle. "+tc.want)
		}
	}
	// A replacement is a link too: a real link is waived and replaced by one that closes a cycle; nothing changes.
	d := depTask(t, e, "dep-cyc-d", "D", "")
	if code, body := depSet(t, e, "dep-cyc-a", "dep-cyc-d", "add"); code != 200 {
		t.Fatalf("a after d = %d %v", code, body)
	}
	code, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": "dep-cyc-a", "waiveDependencyId": "dep-cyc-d", "replaceDependencyId": "dep-cyc-c"}, e.ownerHeaders())
	want := "This link creates a cycle. " + a + " depends on " + c + ". " + c + " depends on " + b + ". " + b + " depends on " + a + "."
	if msg, _ := body["message"].(string); code != 409 || msg != want {
		t.Fatalf("replace into a cycle = %d %q; want 409 %q", code, msg, want)
	}
	var kept contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-cyc-a"}, e.ownerHeaders(), &kept)
	if len(kept.Dependencies) != 1 || deref(kept.Dependencies[0].Code) != d {
		t.Fatalf("a refused replace changed the links: %+v", kept.Dependencies)
	}
	// Create with an inverse link names the proposed task in the path: a -> new -> c -> b -> a.
	code, body = e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "desiign", "title": "New", "held": true, "blocksTaskId": "dep-cyc-a", "dependsOn": []string{"dep-cyc-c"}}, e.ownerHeaders())
	msg, _ := body["message"].(string)
	pattern := regexp.MustCompile("^This link creates a cycle\\. " + a + " depends on (T-[A-Z0-9]+-[0-9]+)\\. (T-[A-Z0-9]+-[0-9]+) depends on " + c + "\\. " + c + " depends on " + b + "\\. " + b + " depends on " + a + "\\.$")
	if m := pattern.FindStringSubmatch(msg); code != 409 || m == nil || m[1] != m[2] || m[1] == a || m[1] == b || m[1] == c {
		t.Fatalf("create into a cycle = %d %q; want 409 with the path a -> new -> c -> b -> a", code, msg)
	}
}

// T-FLT-1106: a predecessor unblocks only when accepted, not when merely delivered.
func TestTaskDependencyReadyIsAccepted(t *testing.T) {
	e := openTestCoordinator(t, false)
	depTask(t, e, "dep-rdy-a", "Predecessor", "")
	depTask(t, e, "dep-rdy-b", "Dependent", "")
	if code, body := depSet(t, e, "dep-rdy-b", "dep-rdy-a", "add"); code != 200 {
		t.Fatalf("add = %d %v", code, body)
	}
	ready := func() bool {
		var r bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT NOT EXISTS (SELECT 1 FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id
			WHERE d.task_id='dep-rdy-b' AND d.kind='blocks' AND NOT task_result_ready(b.id))`).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='delivered' WHERE id='dep-rdy-a'`)
	if ready() {
		t.Fatal("a delivered, unaccepted predecessor unblocked its dependent")
	}
	// Completed with a delivery proof but no acceptance (a delivery closed with a gap): still blocking.
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES('dep-rdy-a','desiign','{"delivered":true}','k')`)
	lifecycleSQL(t, e, `UPDATE task SET state='completed',wait_reason=NULL WHERE id='dep-rdy-a'`)
	if ready() {
		t.Fatal("a completed but never accepted delivery unblocked its dependent")
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-rdy-b"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || d.Dependencies[0].Ready == nil || *d.Dependencies[0].Ready {
		t.Fatalf("dependencies = %+v; want the unaccepted delivery shown as not ready", d.Dependencies)
	}
	lifecycleSQL(t, e, `UPDATE task SET accepted_at=now(),accepted_by='owner' WHERE id='dep-rdy-a'`)
	if !ready() {
		t.Fatal("an accepted predecessor did not unblock its dependent")
	}
	e.opInto(t, "task_get", doc{"taskId": "dep-rdy-b"}, e.ownerHeaders(), &d)
	if d.Dependencies[0].Accepted == nil || !*d.Dependencies[0].Accepted || !*d.Dependencies[0].Ready {
		t.Fatalf("dependencies = %+v; want accepted and ready", d.Dependencies)
	}
	// Completed with nothing to accept (no delivery proof): ready, so report-only work still releases its dependents.
	lifecycleSQL(t, e, `UPDATE task SET accepted_at=NULL,accepted_by=NULL WHERE id='dep-rdy-a'`)
	lifecycleSQL(t, e, `DELETE FROM task_delivery_result WHERE task_id='dep-rdy-a'`)
	if !ready() {
		t.Fatal("a completed task with no delivery proof blocked its dependent")
	}
	var plain contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-rdy-b"}, e.ownerHeaders(), &plain)
	if p := plain.Dependencies[0]; p.Accepted == nil || *p.Accepted || p.Ready == nil || !*p.Ready {
		t.Fatalf("dependencies = %+v; want ready but not labelled accepted", plain.Dependencies)
	}
}

// T-FLT-1106: a task text naming another task as a predecessor gets a suggestion, never a link.
func TestTaskDependencySuggestion(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTask(t, e, "dep-sug-a", "Seed readers", "")
	depTask(t, e, "dep-sug-b", "Remove seeds", "Do it after "+a+" lists the readers. Unrelated mention of T-ZZZ-9 after T-ZZZ-9.")
	c := depTask(t, e, "dep-sug-c", "Other readers", "")
	depTask(t, e, "dep-sug-d", "Emphasis", "Blocked by _"+c+"_ for now.")
	depTask(t, e, "dep-sug-e", "Attached", "Blocked by "+c+"-suffix and after "+c+"é.")
	var em, at contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-sug-d"}, e.ownerHeaders(), &em)
	e.opInto(t, "task_get", doc{"taskId": "dep-sug-e"}, e.ownerHeaders(), &at)
	if len(em.DependencySuggestions) != 1 || em.DependencySuggestions[0].Code != c || len(at.DependencySuggestions) != 0 {
		t.Fatalf("emphasis suggestions = %+v, attached suggestions = %+v; want %s and none", em.DependencySuggestions, at.DependencySuggestions, c)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-sug-b"}, e.ownerHeaders(), &d)
	if len(d.DependencySuggestions) != 1 || d.DependencySuggestions[0].Code != a || len(d.Dependencies) != 0 {
		t.Fatalf("suggestions = %+v, dependencies = %+v; want one suggestion for %s and no link", d.DependencySuggestions, d.Dependencies, a)
	}
	if code, body := depSet(t, e, "dep-sug-b", a, "add"); code != 200 {
		t.Fatalf("link = %d %v", code, body)
	}
	var linked contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-sug-b"}, e.ownerHeaders(), &linked)
	if len(linked.DependencySuggestions) != 0 {
		t.Fatalf("a linked task is still suggested: %+v", linked.DependencySuggestions)
	}
}

// T-FLT-1106: a repeat add changes nothing; add over revision_of blocks.
func TestTaskDependencyEdgeCases(t *testing.T) {
	e := openTestCoordinator(t, false)
	depTask(t, e, "dep-edge-a", "A", "")
	depTask(t, e, "dep-edge-b", "B", "")
	lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES('dep-edge-b','dep-edge-a','revision_of','desiign')`)
	if code, body := depSet(t, e, "dep-edge-b", "dep-edge-a", "add"); code != 200 {
		t.Fatalf("add over revision_of = %d %v", code, body)
	}
	var kind string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT kind FROM task_dependency WHERE task_id='dep-edge-b'`).Scan(&kind); err != nil || kind != "blocks" {
		t.Fatalf("kind = %q, %v; want blocks", kind, err)
	}
	// A repeat add leaves audit and decisions alone.
	var before, after int
	count := `SELECT count(*) FROM audit_log WHERE target='task:dep-edge-b' AND field='dependency'`
	if err := e.ownerStore.pool.QueryRow(e.ctx, count).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 1 {
		t.Fatalf("the first add wrote %d audit rows; want exactly 1", before)
	}
	if code, body := depSet(t, e, "dep-edge-b", "dep-edge-a", "add"); code != 200 {
		t.Fatalf("repeat add = %d %v", code, body)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, count).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("a repeated add wrote %d audit rows", after-before)
	}
	// A predecessor the reader cannot read keeps the card open and shows as a placeholder.
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{`SELECT set_config('fleet.deleted','on',true)`, `UPDATE task SET tombstoned_at=now() WHERE id='dep-edge-a'`} {
		if _, err := tx.Exec(e.ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "dep-edge-b"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || d.Dependencies[0].Id != "dep-edge-a" || d.Dependencies[0].Title != nil || d.Dependencies[0].Ready == nil || *d.Dependencies[0].Ready {
		t.Fatalf("dependencies = %+v; want the link kept as an unreadable, unready placeholder", d.Dependencies)
	}
}

func TestDependencyHintPattern(t *testing.T) {
	for text, want := range map[string]string{
		"after T-FLT-42 lands": "T-FLT-42", "Depends on `T-FLT-42`.": "T-FLT-42", "blocked by: **T-FLT-42**": "T-FLT-42",
		"split from (T-FLT-42)": "T-FLT-42", "after T-FLT-42suffix": "", "after T-FLT-42-suffix": "", "after T-FLT-42é": "",
		"depends on _T-FLT-42_": "T-FLT-42", "blocked by __T-FLT-42__": "T-FLT-42", "after T-FLT-42": "T-FLT-42", "after T-FLT-42, then": "T-FLT-42", "after T-FLT-42!": "", "after:T-FLT-42": "", "after :T-FLT-42": "", "blocked by: :T-FLT-42": "", "split from: (T-FLT-42)": "T-FLT-42", "after:(T-FLT-42)": "T-FLT-42", "depends on:_T-FLT-42_": "T-FLT-42",
		"split from:[T-FLT-42]": "T-FLT-42", "blocked by : T-FLT-42": "T-FLT-42", "after:: T-FLT-42": "T-FLT-42", "after(T-FLT-42)": "T-FLT-42",
	} {
		m := dependencyHint.FindStringSubmatch(text)
		if got := ""; (m == nil) != (want == "") || (m != nil && m[1] != want) {
			_ = got
			t.Errorf("%q: got %v, want %q", text, m, want)
		}
	}
}

// depTaskIn is depTask in another project.
func depTaskIn(t *testing.T, e *testCoordEnv, project, id, title string) string {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by) VALUES($1,$2,$3,'','queued',$4)`, id, project, title, testOwnerEmail)
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &d)
	return deref(d.Code)
}

// depOperator adds an operator who may read and write only the given project and answers its request headers.
func depOperator(t *testing.T, e *testCoordEnv, alias, project string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(e.app.peopleFile)
	if err != nil {
		t.Fatal(err)
	}
	var roster []json.RawMessage
	if err := json.Unmarshal(raw, &roster); err != nil {
		t.Fatal(err)
	}
	roster = append(roster, json.RawMessage(`{"email":"`+alias+`@trial.test","roles":["operator"],"accessCommonName":"`+alias+`","grants":[{"kind":"project","id":"`+project+`"}]}`))
	if err := os.WriteFile(e.app.peopleFile, jsonBytes(roster), 0600); err != nil {
		t.Fatal(err)
	}
	h := e.ownerHeaders()
	h["X-Fleet-Person"] = alias
	return h
}

// T-FLT-1153: a blocks link across projects is added, replaced, shown and released like a same-project one.
func TestTaskDependencyAcrossProjects(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTaskIn(t, e, "lbg-site", "xp-a", "Site copy")
	b := depTaskIn(t, e, "lbg-site", "xp-b", "Site layout")
	depTask(t, e, "xp-dep", "Dependent", "")
	if code, body := depSet(t, e, "xp-dep", a, "add"); code != 200 {
		t.Fatalf("add across projects = %d %v", code, body)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "xp-dep"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || deref(d.Dependencies[0].Code) != a || deref(d.Dependencies[0].ProjectId) != "lbg-site" ||
		deref(d.Dependencies[0].Title) != "Site copy" || deref(d.Dependencies[0].State) != "queued" || d.Dependencies[0].Ready == nil || *d.Dependencies[0].Ready {
		t.Fatalf("dependencies = %+v; want the unready cross-project link with code, project, title and state", d.Dependencies)
	}
	// Replace by code, then the old link is gone.
	code, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": "xp-dep", "waiveDependencyId": a, "replaceDependencyId": b}, e.ownerHeaders())
	if code != 200 {
		t.Fatalf("replace across projects = %d %v", code, body)
	}
	e.opInto(t, "task_get", doc{"taskId": "xp-dep"}, e.ownerHeaders(), &d)
	if len(d.Dependencies) != 1 || deref(d.Dependencies[0].Code) != b {
		t.Fatalf("dependencies = %+v; want only %s", d.Dependencies, b)
	}
	// The link blocks start and is released by acceptance of the other project's task.
	open := func() bool {
		var o bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM task_dependency d JOIN task p ON p.id=d.depends_on_task_id
			WHERE d.task_id='xp-dep' AND d.kind='blocks' AND NOT task_result_ready(p.id))`).Scan(&o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	if !open() {
		t.Fatal("an open cross-project predecessor did not block")
	}
	// Start from no pending wake, then complete the predecessor through the lifecycle: its completion must wake the dependent.
	lifecycleSQL(t, e, `DELETE FROM task_wake WHERE task_id='xp-dep' OR id IN ('blocker:xp-b','task:xp-dep')`)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := taskTransition(q, "xp-b", "accepted", "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if open() {
		t.Fatal("a completed cross-project predecessor still blocks")
	}
	var revision int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT revision FROM task_wake WHERE id='blocker:xp-b'`).Scan(&revision); err != nil {
		t.Fatalf("completing the predecessor scheduled no blocker wake: %v", err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return applyTaskWake(q, time.Now().Add(time.Second), &kitClaim{Key: "blocker:xp-b", Guard: []any{revision}})
	}); err != nil {
		t.Fatal(err)
	}
	var disposition string
	var woken bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT disposition FROM task_wake WHERE id='blocker:xp-b'),''),
		EXISTS (SELECT 1 FROM task_wake WHERE task_id='xp-dep' AND kind='task' AND disposition IS NULL)`).Scan(&disposition, &woken); err != nil {
		t.Fatal(err)
	}
	if disposition != "dependents scheduled" || !woken {
		t.Fatalf("blocker wake = %q, dependent woken %v; want the cross-project dependent woken by the predecessor's completion", disposition, woken)
	}
	if code, body := depSet(t, e, "xp-dep", b, "remove"); code != 200 {
		t.Fatalf("remove across projects = %d %v", code, body)
	}
}

// T-FLT-1153: a caller who cannot read the other project is refused; a link to a task the caller cannot read shows its code only.
func TestTaskDependencyAcrossProjectsReadAccess(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTaskIn(t, e, "lbg-site", "xr-a", "Secret site copy")
	depTaskIn(t, e, "desiign", "xr-dep", "Dependent")
	op := depOperator(t, e, "dep-op", "desiign")
	for _, on := range []string{a, "xr-a"} {
		code, body := e.callJSON(t, "POST", "/api/ops/task_dependency_set", doc{"taskId": "xr-dep", "dependsOn": on, "action": "add"}, op)
		if msg, _ := body["message"].(string); code != 403 || msg == "" {
			t.Fatalf("add %s without read access = %d %v; want 403 with a message", on, code, body)
		}
	}
	// Creating a task that depends on it is refused the same way; the owner may.
	create := doc{"projectId": "desiign", "title": "Dependent at creation", "dependsOn": []string{"xr-a"}}
	if code, body := e.callJSON(t, "POST", "/api/ops/task_create", create, op); code != 403 {
		t.Fatalf("create depending on an unreadable project = %d %v; want 403", code, body)
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/task_create", create, e.ownerHeaders()); code != 200 {
		t.Fatalf("owner create across projects = %d %v", code, body)
	}
	old := depTaskIn(t, e, "desiign", "xr-old", "Old")
	if code, body := depSet(t, e, "xr-dep", old, "add"); code != 200 {
		t.Fatalf("same-project add = %d %v", code, body)
	}
	code, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": "xr-dep", "waiveDependencyId": old, "replaceDependencyId": a}, op)
	if code != 403 {
		t.Fatalf("replace without read access = %d %v; want 403", code, body)
	}
	var d contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": "xr-dep"}, op, &d)
	if len(d.Dependencies) != 1 || deref(d.Dependencies[0].Code) != old {
		t.Fatalf("a refused link changed the links: %+v", d.Dependencies)
	}
	if d.Dependencies[0].ProjectId == nil || deref(d.Dependencies[0].ProjectId) != "desiign" {
		t.Fatalf("a same-project row omits its project: %+v", d.Dependencies[0])
	}
	if code, body := depSet(t, e, "xr-dep", old, "remove"); code != 200 {
		t.Fatalf("remove old = %d %v", code, body)
	}
	// The owner links it; the limited operator sees the code only.
	if code, body := depSet(t, e, "xr-dep", a, "add"); code != 200 {
		t.Fatalf("owner add = %d %v", code, body)
	}
	d = contract.TaskDetail{}
	e.opInto(t, "task_get", doc{"taskId": "xr-dep"}, op, &d)
	if len(d.Dependencies) != 1 {
		t.Fatalf("dependencies = %+v; want one", d.Dependencies)
	}
	if x := d.Dependencies[0]; deref(x.Code) != a || x.Title != nil || x.State != nil || x.ProjectId != nil || x.ProjectName != nil || x.WaitReason != nil {
		t.Fatalf("unreadable predecessor = %+v %s %s; want the code only", x, deref(x.Title), deref(x.State))
	}
	// A predecessor of no project is just as unreadable to a project-only operator.
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by) VALUES('xr-global',NULL,'Global secret','','queued',$1)`, testOwnerEmail)
	if code, body := depSet(t, e, "xr-dep", "xr-global", "add"); code != 200 {
		t.Fatalf("owner add of a projectless task = %d %v", code, body)
	}
	d = contract.TaskDetail{}
	e.opInto(t, "task_get", doc{"taskId": "xr-dep"}, op, &d)
	for _, x := range d.Dependencies {
		if x.Id == "xr-global" {
			t.Fatalf("projectless predecessor = %+v; want no row for a project-only operator", x)
		}
	}
	if code, body := depSet(t, e, "xr-dep", "xr-global", "remove"); code != 200 {
		t.Fatalf("remove projectless = %d %v", code, body)
	}
	// The dependent's editor may remove it without reading the other project.
	if code, body := e.callJSON(t, "POST", "/api/ops/task_dependency_set", doc{"taskId": "xr-dep", "dependsOn": a, "action": "remove"}, op); code != 200 {
		t.Fatalf("remove by the dependent's editor = %d %v", code, body)
	}
}

// T-FLT-1153: no cycle is possible across projects.
func TestTaskDependencyAcrossProjectsCycle(t *testing.T) {
	e := openTestCoordinator(t, false)
	a := depTaskIn(t, e, "lbg-site", "xc-a", "A")
	b := depTaskIn(t, e, "desiign", "xc-b", "B")
	if code, body := depSet(t, e, "xc-b", a, "add"); code != 200 {
		t.Fatalf("b after a = %d %v", code, body)
	}
	want := "This link creates a cycle. " + a + " depends on " + b + ". " + b + " depends on " + a + "."
	if code, body := depSet(t, e, "xc-a", b, "add"); code != 409 || body["message"] != want {
		t.Fatalf("cross-project cycle = %d %v; want 409 %q", code, body, want)
	}
}
