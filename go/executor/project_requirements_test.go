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
	// Claude runs on a Linux server that is named for it (docs/designs/fleet-lab.md R3.8), and not under WSL by that name.
	if pl, err := claudePlacement("linux-server", "linux", "7.0.0-generic"); pl != "linux-server" || err != nil {
		t.Errorf("a named Linux server: %q %v", pl, err)
	}
	if _, err := claudePlacement("linux-server", "linux", "6.6.0-microsoft-standard-WSL2"); err == nil {
		t.Error("WSL passes as a Linux server")
	}
	// An unobserved App merge rule is a gap only on the publisher host, the one host that can observe it.
	app := contract.ProjectRepo{Remote: new("https://github.com/" + projectpublisher.Repo + ".git"), DefaultBranch: new("unobserved")}
	if c := forgeReadinessChecks(app, "windows"); len(c) != 0 {
		t.Errorf("other host: %s", enc(c))
	}
	t.Setenv("FLEET_FORGE_REPOSITORIES", "github.com/"+projectpublisher.Repo)
	if c := forgeReadinessChecks(app, projectpublisher.Executor); len(c) != 1 || c[0].Status != contract.CheckStatusUnknown {
		t.Errorf("publisher host: %s", enc(c))
	}
}
