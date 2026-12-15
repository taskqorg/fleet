package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: fleet-definition-editors.md "Content is stored canonical" and "every shipped definition file is canonical".
// Risk: the first export reformats whole files, or a contentSha changes without a content change.
func TestShippedDefinitionsAreCanonical(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(root, "config", "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	files, broken := shippedDefinitions()
	for k, e := range broken {
		if e != nil {
			t.Errorf("%s: %v", k, e)
		}
	}
	if len(files) == 0 {
		t.Fatalf("broken %v, files %d", broken, len(files))
	}
	for _, f := range files {
		text, err := canonicalText(f.raw)
		if err != nil || text != string(f.raw) {
			t.Errorf("%s is not canonical (rewrite it with keys sorted, two-space indent, trailing newline)", f.path)
		}
	}
	if gitBlobSha([]byte("hello\n")) != "ce013625030ba8dba906f756967f9e9ca394464a" { // git hash-object
		t.Fatal("git blob sha differs from git hash-object")
	}
}

// Requirement: the state decision list (Reconcile at start, State). Risk: a definition edited in the store shows as synced,
// or a release that changed a file shows as ahead.
func TestDefinitionState(t *testing.T) {
	s := func(v string) *string { return &v }
	cases := []struct {
		shipped              bool
		repo, repoCSha, base *string
		head                 string
		want                 contract.DefinitionState
	}{
		{false, nil, nil, nil, "h", contract.DefinitionStateStoreOnly},
		{true, nil, nil, s("b1"), "h", contract.DefinitionStateRepositoryDeleted},
		{true, s("b1"), s("h"), s("b0"), "h", contract.DefinitionStateSynced},
		{true, s("b2"), s("c2"), s("b1"), "h", contract.DefinitionStateRepositoryChanged},
		{true, s("b1"), s("c1"), s("b1"), "h", contract.DefinitionStateAhead},
	}
	for _, c := range cases {
		if got := definitionState(c.shipped, c.repo, c.repoCSha, c.head, c.base); got != c.want {
			t.Errorf("%+v: got %s, want %s", c, got, c.want)
		}
	}
}

// Requirement: T-FLT-34 — coding and reviewer profiles resolve the shipped code-review skill from config/skills/code-review/SKILL.md.
// Risk: missing skill files or broken profile references fail agent turn preparation at runtime.
func TestCodingProfilesResolveCodeReviewSkill(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(root, "config", "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	for _, id := range []string{"coding-worker", "claude-worker", "claude-reviewer"} {
		files, _ := shippedDefinitions()
		var raw []byte
		for _, f := range files {
			if f.kind == "agent" && f.id == id {
				raw = f.raw
				break
			}
		}
		if len(raw) == 0 {
			t.Fatalf("missing shipped agent profile %s", id)
		}
		skills, err := profileSkills(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("profileSkills(%s) failed: %v", id, err)
		}
		found := false
		for _, sk := range skills {
			if sk.ID == "code-review" && sk.Text != "" {
				found = true
			}
		}
		if !found {
			t.Fatalf("profile %s did not resolve non-empty code-review skill", id)
		}
	}
}

// Requirement: fleet-pm-agent.md §9 "Agreement round": pm, coding-worker and claude-worker resolve the shipped fplan skill,
// and code-review carries the specq review rule for accepted items.
// Risk: a planning profile loses the round, or reviewers stop treating accepted items as binding.
func TestPlanningProfilesResolveFplanSkill(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(root, "config", "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	files, _ := shippedDefinitions()
	resolved := func(id, skill string) string {
		for _, f := range files {
			if f.kind == "agent" && f.id == id {
				skills, err := profileSkills(json.RawMessage(f.raw))
				if err != nil {
					t.Fatalf("profileSkills(%s) failed: %v", id, err)
				}
				for _, sk := range skills {
					if sk.ID == skill {
						return sk.Text
					}
				}
				return ""
			}
		}
		t.Fatalf("missing shipped agent profile %s", id)
		return ""
	}
	for _, id := range []string{"pm", "coding-worker", "claude-worker"} {
		if text := resolved(id, "fplan"); !regexp.MustCompile(`task-planning\.md#agreement-round-fplan`).MatchString(text) {
			t.Errorf("profile %s did not resolve the fplan skill pointing to the specq rule", id)
		}
	}
	// The round is stored on the task and linked, and the gate is the fplan hold reason.
	for _, want := range []string{`holdReason: "fplan"`, `task_hold {reason: "fplan"}`, "artifact_save", "question_ask", "link to that stored round"} {
		if text := resolved("pm", "fplan"); !strings.Contains(text, want) {
			t.Errorf("pm fplan skill lacks %q", want)
		}
	}
	for _, id := range []string{"claude-reviewer", "coding-worker"} {
		if text := resolved(id, "code-review"); !regexp.MustCompile(`review\.md#review`).MatchString(text) {
			t.Errorf("profile %s code-review skill does not carry the specq review rule", id)
		}
	}
}

// Requirement: fleet-pm-agent.md §9 "Product skills": pm and coding-worker resolve the shipped fstart, fpropose, fmarket and flaunch skills.
// Risk: a planning or coding profile loses a product skill, or flaunch loses the Apache-2.0 notice link or the access review.
func TestProductProfilesResolveProductSkills(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(root, "config", "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join(root, "config"))
	files, _ := shippedDefinitions()
	want := map[string]string{
		"fstart":   `fpropose.*fmarket.*flaunch`,
		"fpropose": `task-planning\.md#experiment-tasks`,
		"fmarket":  `(?s)Competitors.*Market segments.*Beachhead.*Value proposition.*Value curve`,
		"flaunch":  `repository-security\.md#review`,
	}
	for _, id := range []string{"pm", "coding-worker"} {
		got := map[string]string{}
		for _, f := range files {
			if f.kind == "agent" && f.id == id {
				skills, err := profileSkills(json.RawMessage(f.raw))
				if err != nil {
					t.Fatalf("profileSkills(%s) failed: %v", id, err)
				}
				for _, sk := range skills {
					got[sk.ID] = sk.Text
				}
			}
		}
		for skill, pattern := range want {
			if !regexp.MustCompile(`(?s)` + pattern).MatchString(got[skill]) {
				t.Errorf("profile %s did not resolve skill %s with %q", id, skill, pattern)
			}
		}
	}
}

// Requirement: AGENTS.md "Shared rules are binding at specq commit <sha>": every specq pin in the repository names that one commit.
// Risk: CI lints against one specq revision while agents and skills read another.
func TestSpecqPinsAgree(t *testing.T) {
	root := filepath.Join("..", "..")
	agents, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("binding at specq commit `([0-9a-f]{40})`").FindSubmatch(agents)
	if m == nil {
		t.Fatal("AGENTS.md names no specq pin")
	}
	pin := string(m[1])
	link := regexp.MustCompile(`taskqorg/specq/blob/([0-9a-f]{40})/`)
	paths := []string{"AGENTS.md", "docs/configuration.md", "docs/designs/fleet-pm-agent.md"}
	skills, _ := filepath.Glob(filepath.Join(root, "config", "skills", "*", "SKILL.md"))
	for _, s := range skills {
		rel, _ := filepath.Rel(root, s)
		paths = append(paths, rel)
	}
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range link.FindAllSubmatch(b, -1) {
			if string(got[1]) != pin {
				t.Errorf("%s pins specq %s, AGENTS.md pins %s", p, got[1], pin)
			}
		}
	}
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	ref := regexp.MustCompile(`repository: taskqorg/specq\s+ref: ([0-9a-f]{40})`).FindSubmatch(ci)
	if ref == nil || string(ref[1]) != pin {
		t.Errorf("ci.yml specq checkout ref %q, AGENTS.md pins %s", ref, pin)
	}
}

// Requirement (fleet-definition-editors.md, One home per kind): a project has no repository state, an agent in the same
// situation (store head differs from the seed) is still ahead. Risk: a false "Local changes ahead" on the Projects list.
func TestStoreHomedKindsHaveNoRepositoryState(t *testing.T) {
	sha, base := "c2", "b1"
	for kind, want := range map[string]contract.DefinitionState{"project": contract.DefinitionStateSynced, "agent": contract.DefinitionStateAhead} {
		r := definitionRow{Kind: kind, EverShipped: true, RepoSha: &base, RepoContentSha: &sha, ContentSha: "h", RepoBase: &base}
		if got := r.state(); got != want {
			t.Fatalf("%s: state %q, want %q", kind, got, want)
		}
	}
}
