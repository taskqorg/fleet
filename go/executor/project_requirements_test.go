package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Requirement: frozen profile applicability; risk: excluded PM receives forge/preflight requirements or empty changes legacy behavior.
func TestProjectRequirements(t *testing.T) {
	for _, ids := range [][]any{nil, {}, {"coding-worker"}} {
		p := M{"execution": M{"profiles": ids, "tools": []any{"pnpm"}, "forge": true}}
		for _, profile := range []string{"pm", "coding-worker"} {
			got := projectRequirements(proj(p), profile)
			want := len(ids) == 0 || profile == "coding-worker"
			if (got != nil) != want {
				t.Fatalf("profiles=%v profile=%s applicability=%v", ids, profile, got)
			}
		}
	}
}

// Requirement: readiness follows effective profiles; risk: PM-only readiness on PDS falsely requires coding tools/forge.
func TestReadinessProfileRequirements(t *testing.T) {
	e := &executor{host: "pds"}
	for _, ids := range [][]any{nil, {}, {"coding-worker"}, {"pm"}} {
		p := M{"roles": M{"pm": "codex"}, "profileIds": M{"pm": "pm"}, "execution": M{"profiles": ids, "tools": []any{"pnpm"}, "forge": true}}
		r := e.readiness(M{"projectId": "fixture", "project": p}, "")
		coding := false
		for _, c := range r.Checks {
			if c.Check == "forge" || c.Check == "coding-tools" {
				coding = true
			}
		}
		want := len(ids) == 0 || jStr(ids[0]) == "pm"
		if coding != want {
			t.Fatalf("profiles=%v checks=%s", ids, enc(r))
		}
	}
}

// Requirement: a harness a host leaves off on purpose is not offered, not a failure (owner, 2026-11-26: no Claude on
// PDS18). Risk: every readiness check of a project with a Claude role fails on PDS18 with claude-placement-unset, and a
// bot opens a "Host pds18-native · readiness" conversation for it.
func TestReadinessHarnessNotOffered(t *testing.T) {
	e := &executor{host: "pds"}
	t.Setenv("FLEET_CLAUDE_PLACEMENT", "")
	reg := filepath.Join(t.TempDir(), "accounts.json")
	if err := os.WriteFile(reg, []byte(`{"codex-1":{"harness":"codex","readiness":"ready"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := M{"roles": M{"worker": "codex", "reviewer": "claude", "designer": "antigravity"}}
	r := e.readiness(M{"projectId": "fixture", "project": p}, reg)
	got := map[string]string{}
	for _, c := range r.Checks {
		got[c.Check] = string(c.Status) + " " + str0(c.Reason)
	}
	if !r.Ok || got["harness:claude"] != "ok not-offered" || got["harness:antigravity"] != "ok not-offered" || got["account"] != "ok " {
		t.Fatalf("not offered harnesses: %s", enc(r))
	}
	if _, ok := got["claude-placement"]; ok {
		t.Fatalf("a harness not offered gets no checks of its own: %s", enc(r))
	}
	// A placement set but wrong for the platform stays a failure: the host meant to offer Claude.
	t.Setenv("FLEET_CLAUDE_PLACEMENT", "windows-wsl")
	reg2 := filepath.Join(t.TempDir(), "accounts.json")
	os.WriteFile(reg2, []byte(`{"codex-1":{"harness":"codex","readiness":"ready"},"claude-1":{"harness":"claude","readiness":"ready"}}`), 0o600)
	if r := e.readiness(M{"projectId": "fixture", "project": p}, reg2); r.Ok {
		t.Fatalf("misplaced Claude passes: %s", enc(r))
	}
}

func TestReadinessPreparationDefectClasses(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name      string
		forgeList string
		project   M
		wantCheck string
		wantStat  string
		wantReas  string
	}{
		{
			name:      "F1 secondary repo remote checked despite primary binding",
			forgeList: "taskqorg/a,taskqorg/b",
			project: M{
				"environments": []any{M{"hostId": "h1", "checkoutPath": dir, "repo": "a"}},
				"repos": []any{
					M{"id": "a", "remote": "https://github.com/taskqorg/a.git", "forge": "github", "connection": "missing-a"},
					M{"id": "b", "remote": "https://github.com/taskqorg/b.git", "forge": "github", "connection": "missing-b"},
				},
			},
			wantCheck: "remote:b",
			wantStat:  "failed",
			wantReas:  "connections-unconfigured",
		},
		{
			name:      "F2 default execution.forge false still checks FLEET_FORGE_REPOSITORIES missing",
			forgeList: "",
			project: M{
				"repos": []any{M{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}},
			},
			wantCheck: "forge-repo:taskqorg/demo",
			wantStat:  "failed",
			wantReas:  "forge-repository-not-granted",
		},
		{
			name:      "F2 default execution.forge false passes forge-repo when granted",
			forgeList: "taskqorg/demo",
			project: M{
				"repos": []any{M{"id": "main", "remote": "https://github.com/taskqorg/demo.git", "forge": "github"}},
			},
			wantCheck: "forge-repo:taskqorg/demo",
			wantStat:  "ok",
			wantReas:  "",
		},
		{
			name:      "F3 failed instruction-sources does not skip forge-repo and remote",
			forgeList: "",
			project: M{
				"repos": []any{M{"id": "main", "remote": "https://github.com/taskqorg/private.git", "forge": "github", "connection": "priv"}},
				"contextSources": []any{M{
					"repo": "main", "revision": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"core": []any{M{"path": "README.md", "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
				}},
			},
			wantCheck: "forge-repo:taskqorg/private",
			wantStat:  "failed",
			wantReas:  "forge-repository-not-granted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLEET_FORGE_REPOSITORIES", tc.forgeList)
			t.Setenv("FLEET_CONNECTIONS_DIR", "")
			offlineLsRemote(t)
			e := &executor{host: "h1"}
			r := e.readiness(M{"projectId": "fixture", "project": tc.project}, "")
			found := false
			for _, c := range r.Checks {
				if c.Check+":"+c.Target == tc.wantCheck {
					found = true
					if string(c.Status) != tc.wantStat || str0(c.Reason) != tc.wantReas {
						t.Fatalf("check %s got status=%s reason=%q, want %s/%q", tc.wantCheck, c.Status, str0(c.Reason), tc.wantStat, tc.wantReas)
					}
				}
			}
			if !found {
				t.Fatalf("missing check %s in %s", tc.wantCheck, enc(r))
			}
		})
	}
}

// offlineLsRemote puts a git first on PATH that refuses ls-remote, as an unreachable remote does, and runs every other
// git command unchanged: a readiness check in a test never reaches the network.
func offlineLsRemote(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a; do [ \"$a\" = ls-remote ] && { echo 'fatal: unable to access: Could not resolve host' >&2; exit 128; }; done\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
