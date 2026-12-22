package main

import (
	"encoding/json"
	"regexp"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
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

// The cycle path (TaskDependencyCyclePath, a recursive query across projects) and task_result_ready are SQL: every way
// to add a blocks link refuses a cycle with 409 and the path (T-FLT-1106, T-FLT-1153), and a predecessor unblocks only
// when accepted or when it has nothing to accept.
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

	// Across projects the path is found the same way.
	xa := depTaskIn(t, e, "lbg-site", "xc-a", "A")
	xb := depTaskIn(t, e, "desiign", "xc-b", "B")
	if code, body := depSet(t, e, "xc-b", xa, "add"); code != 200 {
		t.Fatalf("b after a across projects = %d %v", code, body)
	}
	want = "This link creates a cycle. " + xa + " depends on " + xb + ". " + xb + " depends on " + xa + "."
	if code, body := depSet(t, e, "xc-a", xb, "add"); code != 409 || body["message"] != want {
		t.Fatalf("cross-project cycle = %d %v; want 409 %q", code, body, want)
	}

	// task_result_ready: delivered or completed with an unaccepted delivery proof still blocks; accepted, or
	// completed with nothing to accept, releases the dependent.
	ready := func() bool {
		var r bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT NOT EXISTS (SELECT 1 FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id
			WHERE d.task_id='xc-b' AND d.kind='blocks' AND NOT task_result_ready(b.id))`).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, step := range []struct {
		name, sql string
		ready     bool
	}{
		{"delivered", `UPDATE task SET state='waiting',wait_reason='delivered' WHERE id='xc-a'`, false},
		{"proof without acceptance", `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES('xc-a','lbg-site','{"delivered":true}','k')`, false},
		{"completed unaccepted", `UPDATE task SET state='completed',wait_reason=NULL WHERE id='xc-a'`, false},
		{"accepted", `UPDATE task SET accepted_at=now(),accepted_by='owner' WHERE id='xc-a'`, true},
		{"unaccepted again", `UPDATE task SET accepted_at=NULL,accepted_by=NULL WHERE id='xc-a'`, false},
		{"nothing to accept", `DELETE FROM task_delivery_result WHERE task_id='xc-a'`, true},
	} {
		lifecycleSQL(t, e, step.sql)
		if got := ready(); got != step.ready {
			t.Fatalf("%s: ready = %v, want %v", step.name, got, step.ready)
		}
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

// dependencyView: a predecessor of a project the caller cannot read shows its code only, never its title, state or
// project; a predecessor with no project is not shown to an operator without full access.
func TestDependencyView(t *testing.T) {
	var operator Person
	if err := json.Unmarshal([]byte(`{"email":"op@trial.test","roles":["operator"],"grants":[{"kind":"project","id":"desiign"}]}`), &operator); err != nil {
		t.Fatal(err)
	}
	own, other := strPtr("desiign"), strPtr("lbg-site")
	row := func(project *string) db.TaskDependenciesRow {
		return db.TaskDependenciesRow{ID: "dep", Kind: "blocks", Code: strPtr("T-LBG-1"), ProjectID: project, Title: "Secret title", State: "queued", WaitReason: strPtr("secret wait")}
	}
	for _, tc := range []struct {
		name      string
		person    *Person
		project   *string
		shown     bool
		withTitle bool
	}{
		{"unreadable project shows the code only", &operator, other, true, false},
		{"no project is hidden from an operator", &operator, nil, false, false},
		{"no project is shown to the owner", &Person{Owner: true}, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ok := dependencyView(&Request{person: tc.person}, row(tc.project), own)
			if ok != tc.shown {
				t.Fatalf("shown = %v, want %v", ok, tc.shown)
			}
			if !ok {
				return
			}
			if deref(d.Code) != "T-LBG-1" || (d.Title != nil) != tc.withTitle || (d.State != nil) != tc.withTitle || (d.WaitReason != nil) != tc.withTitle || d.ProjectId != nil || d.ProjectName != nil {
				t.Fatalf("view = %+v", d)
			}
		})
	}
}
