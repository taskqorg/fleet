package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"fleet/contract"
)

// Requirement: T-FLT-1105, fleet-definition-editors.md "One home per kind": projects live in the store, so the
// repository ships no project copies (config/projects/* removed). Risk: a release seeds or re-records a live project
// from a stale repository copy, or the Projects list compares a project with one.
func TestRepositoryShipsNoProjectSeeds(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "config", "projects")); !os.IsNotExist(err) {
		t.Fatalf("config/projects is still in the repository (err %v)", err)
	}
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(root, "config", "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	files, broken := shippedDefinitions()
	for _, f := range files {
		if f.kind == "project" {
			t.Errorf("the release ships project %s (%s)", f.id, f.path)
		}
	}
	for k := range broken {
		if len(k) > 8 && k[:8] == "project/" {
			t.Errorf("the release reads project %s", k)
		}
	}
}

// Requirement: T-FLT-1105 acceptance 2: fresh-database bootstrap and tests still work from test fixtures. Risk: removing
// the repository copies leaves the test coordinators (Go tests, tests/harness.ts, the trial smoke) without the projects
// their cases name.
func TestFixtureProjectsSeedAFreshDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "projects"), os.DirFS(filepath.Join("..", "..", "tests", "fixtures", "projects"))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", dir)
	files, broken := seedProjectDefinitions()
	if len(broken) != 0 {
		t.Fatalf("broken fixture projects: %v", broken)
	}
	ids := []string{}
	for _, f := range files {
		ids = append(ids, f.id)
	}
	for _, want := range []string{"cs", "desiign", "hello-world", "hello-world-alt", "specq"} {
		if !slices.Contains(ids, want) {
			t.Errorf("fixture project %s is not seeded: %v", want, ids)
		}
	}

	// A fresh coordinator on the test configuration lists them.
	e := openTestCoordinator(t, false)
	var list contract.ProjectListReply
	e.opInto(t, "project_list", map[string]any{}, e.ownerHeaders(), &list)
	listed := []string{}
	for _, p := range list.Projects {
		listed = append(listed, rawText(p["id"]))
	}
	for _, want := range []string{"cs", "desiign", "specq"} {
		if !slices.Contains(listed, want) {
			t.Errorf("fresh database lacks project %s: %v", want, listed)
		}
	}
}

// Requirement: T-FLT-1105 acceptance 3: no running installation changes; existing projects stay as they are in the
// store when a release without project copies starts. Risk: the start after the removal retires, deletes or rewrites
// a live project (cs, specq, desiign on PDS18).
func TestReleaseWithoutProjectSeedsKeepsStoredProjects(t *testing.T) {
	e := openTestCoordinator(t, false)
	type row struct {
		id, head, repo, retired, deleted, content string
	}
	read := func() map[string]row {
		t.Helper()
		rs, err := e.ownerStore.pool.Query(e.ctx, `SELECT d.id, d.head::text, coalesce(d.repo_sha,''), coalesce(d.retired_at::text,''),
			coalesce(d.deleted_at::text,''), r.content_sha FROM definition d
			JOIN definition_revision r ON r.kind=d.kind AND r.id=d.id AND r.revision=d.head WHERE d.kind='project'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		out := map[string]row{}
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.id, &r.head, &r.repo, &r.retired, &r.deleted, &r.content); err != nil {
				t.Fatal(err)
			}
			out[r.id] = r
		}
		return out
	}
	before := read()
	for _, id := range []string{"cs", "desiign", "specq"} {
		if _, ok := before[id]; !ok {
			t.Fatalf("project %s missing before the release: %v", id, before)
		}
	}

	// The release as built from this repository: its config directory, no fixtures.
	root := filepath.Join("..", "..")
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	files, broken := shippedDefinitions()
	for _, f := range files {
		if f.kind == "project" {
			t.Fatalf("the release ships project %s", f.id)
		}
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return reconcileDefinitions(q, files, broken, "t-flt-1105")
	}); err != nil {
		t.Fatal(err)
	}
	after := read()
	for id, b := range before {
		if after[id] != b {
			t.Errorf("project %s changed: %+v -> %+v", id, b, after[id])
		}
	}
	var list contract.ProjectListReply
	e.opInto(t, "project_list", map[string]any{}, e.ownerHeaders(), &list)
	listed := []string{}
	for _, p := range list.Projects {
		listed = append(listed, rawText(p["id"]))
	}
	for _, id := range []string{"cs", "desiign", "specq"} {
		if !slices.Contains(listed, id) {
			t.Errorf("project %s left the list: %v", id, listed)
		}
	}
}
