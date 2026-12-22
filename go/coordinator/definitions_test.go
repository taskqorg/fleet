package main

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
