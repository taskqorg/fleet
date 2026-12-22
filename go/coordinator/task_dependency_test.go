package main

import (
	"encoding/json"
	"testing"

	"fleet/coordinator/db"
)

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
