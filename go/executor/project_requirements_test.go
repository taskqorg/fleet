package main

import (
	"path/filepath"
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// A host is ready without what the project's profiles or its own choice leave out, else it gets no work (no Claude on
// PDS18, 2026-11-26).
func TestReadinessHarnessNotOffered(t *testing.T) {
	e := &executor{host: "pds"}
	accounts := write(t, filepath.Join(t.TempDir(), "accounts.json"), `{"codex-1":{"harness":"codex","readiness":"ready"},"claude-1":{"harness":"claude","readiness":"ready"}}`)
	roles := M{"roles": M{"worker": "codex", "reviewer": "claude", "designer": "antigravity"}}
	tools := func(profile string) M {
		return M{"roles": M{"pm": "codex"}, "profileIds": M{"pm": "pm"}, "execution": M{"profiles": []any{profile}, "tools": []any{"invented-tool"}, "forge": true}}
	}
	for _, c := range []struct {
		name, placement string
		project         M
		ready           bool
	}{
		{"Claude and Antigravity left off", "", roles, true},
		{"Claude placed for another platform", "windows-wsl", roles, false},
		{"tools of a profile that does not run here", "", tools("coding-worker"), true},
		{"tools of a profile that runs here", "", tools("pm"), false},
	} {
		t.Setenv("FLEET_CLAUDE_PLACEMENT", c.placement)
		if r := e.readiness(M{"projectId": "fixture", "project": c.project}, accounts); r.Ok != c.ready {
			t.Errorf("%s: %s", c.name, enc(r))
		}
	}
	// An unobserved App merge rule is a gap only on the publisher host, the one host that can observe it.
	app := contract.ProjectRepo{Remote: new("https://github.com/" + projectpublisher.Repo + ".git"), DefaultBranch: new("unobserved")}
	if c := forgeReadinessChecksContext(t.Context(), "fleet", app, "windows"); len(c) != 0 {
		t.Errorf("other host: %s", enc(c))
	}
	t.Setenv("FLEET_FORGE_REPOSITORIES", "github.com/"+projectpublisher.Repo)
	if c := forgeReadinessChecksContext(t.Context(), "fleet", app, projectpublisher.Executor); len(c) != 2 || c[0].Check != "forge-merge" || c[0].Status != contract.CheckStatusUnknown ||
		c[1].Check != contract.CheckForgeHygiene || c[1].Status != contract.CheckStatusUnknown {
		t.Errorf("publisher host: %s", enc(c))
	}
}
