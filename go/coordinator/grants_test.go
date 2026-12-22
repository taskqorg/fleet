package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"fleet/harnessrelease"
)

// TestGatewayUsesListed: every catalogue tool name written in a file that reads a provider through the coordinator's
// readers is in gatewayUses for that provider, so the drift check knows every tool the code calls.
func TestGatewayUsesListed(t *testing.T) {
	readers := map[string]string{"githubRead": "github", "githubReadKeyed": "github", "gitlabRead": "gitlab", "telegramCall": "telegram", "pinsGatewayCall": "github-pins"}
	listed := map[string][]string{}
	for _, u := range gatewayUses {
		listed[u.Provider] = append(listed[u.Provider], u.Tools...)
	}
	files, _ := os.ReadDir(".")
	fs := token.NewFileSet()
	for _, f := range files {
		name := f.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "github.go" || name == "grants.go" {
			continue
		}
		file, err := parser.ParseFile(fs, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		providers := map[string]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && readers[id.Name] != "" {
					providers[readers[id.Name]] = true
				}
			}
			return true
		})
		ast.Inspect(file, func(n ast.Node) bool {
			l, ok := n.(*ast.BasicLit)
			if !ok || l.Kind != token.STRING {
				return true
			}
			s, _ := strconv.Unquote(l.Value)
			for p := range providers {
				if _, tool := gatewayProviders[p].Tools[s]; tool && !slices.Contains(listed[p], s) {
					t.Errorf("%s: %s tool %q is not in gatewayUses (grants.go)", fs.Position(l.Pos()), p, s)
				}
			}
			return true
		})
	}
}

// Agents rely on the generated file_at schema to choose arguments the gateway accepts.
func TestGitHubFileAtSchema(t *testing.T) {
	spec := connectionToolSpec("file_at", gatewayProviders["github"].Tools["file_at"])
	var schema struct {
		Properties map[string]struct{ Type, Pattern string }
	}
	if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	patterns := snapshotProviders()["github"].Tools["file_at"].PathPatterns
	for _, field := range []string{"path", "ref"} {
		p := schema.Properties[field]
		if p.Type != "string" || p.Pattern == "" || p.Pattern != patterns[field] {
			t.Fatalf("file_at %s schema = %+v, want string with gateway pattern %q", field, p, patterns[field])
		}
	}
	path := regexp.MustCompile(patterns["path"])
	for _, k := range harnessrelease.Kinds {
		if pinPath := "config/" + k.File; !path.MatchString(pinPath) {
			t.Errorf("file_at rejects %s pin path %q", k.Name, pinPath)
		}
	}
}

// Agents need the gateway's argument rules in the published workflow lookup declaration.
func TestGitHubWorkflowRunsSHASchema(t *testing.T) {
	const name = "workflow_runs_sha"
	tool := snapshotProviders()["github"].Tools[name]
	spec := connectionToolSpec(name, tool)
	var schema struct {
		Required   []string
		Properties map[string]struct {
			Type, Pattern, Description string
			Not                        struct{ Enum []string }
		}
	}
	if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"owner", "repo", "workflow", "event", "sha"} {
		p := schema.Properties[field]
		if !slices.Contains(schema.Required, field) || p.Type != "string" || p.Pattern == "" || p.Pattern != tool.PathPatterns[field] || p.Description == "" {
			t.Errorf("%s must be a required string describing the gateway pattern %q, got %+v", field, tool.PathPatterns[field], p)
		}
	}
	for _, field := range []string{"owner", "repo", "workflow"} {
		if !slices.Equal(schema.Properties[field].Not.Enum, []string{".", ".."}) {
			t.Errorf("%s must exclude dot segments", field)
		}
	}
}

// Agents must see the exact SHA contract before submitting a comparison.
func TestGitHubCompareCommitsSchema(t *testing.T) {
	tool := snapshotProviders()["github"].Tools["compare_commits"]
	spec := connectionToolSpec("compare_commits", tool)
	var schema struct {
		Required   []string
		Properties map[string]struct{ Type, Pattern, Description string }
	}
	if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	const pattern = "^[a-f0-9]{40}$"
	const requirement = "40-character lowercase hexadecimal"
	for _, field := range []string{"base", "head"} {
		p := schema.Properties[field]
		if !slices.Contains(schema.Required, field) || p.Type != "string" || p.Pattern != pattern || p.Pattern != tool.PathPatterns[field] || !strings.Contains(p.Description, requirement) {
			t.Errorf("%s must be required and describe the gateway SHA pattern %q, got %+v", field, tool.PathPatterns[field], p)
		}
	}
	var description string
	if err := json.Unmarshal(spec.Description, &description); err != nil {
		t.Fatal(err)
	}
	for _, guidance := range []string{requirement, "release", "delivery", "commit record", "Fleet gateway", "GitHub", "404"} {
		if !strings.Contains(description, guidance) {
			t.Errorf("comparison description is missing %q", guidance)
		}
	}
}
