package main

import (
	"os"
	"path/filepath"
	"testing"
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
