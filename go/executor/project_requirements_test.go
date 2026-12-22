package main

import (
	"path/filepath"
	"testing"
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
}
