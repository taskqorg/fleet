package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Requirement: every profile, pipeline, model class, catalogue and skill of a release loads. Risk: a broken file is
// skipped or refused after the release, and every run of that role fails.
func TestShippedDefinitionsLoad(t *testing.T) {
	config := filepath.Join("..", "..", "config")
	t.Setenv("FLEET_PROFILES_DIRECTORY", filepath.Join(config, "agents"))
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", config)
	files, broken := shippedDefinitions()
	for name, err := range broken { // a broken profile is skipped without an error
		if name != "agent/design-rules-data" { // profile data that design-rules reads, no profile
			t.Errorf("%s does not load: %v", name, err)
		}
	}
	byID := map[string]definitionFile{}
	for _, f := range files {
		byID[f.kind+"/"+f.id] = f
	}
	if _, ok := byID["catalogue/catalogue"]; !ok || len(files) < 10 {
		t.Fatalf("%d definitions loaded, catalogue %v", len(files), ok)
	}
	// Every capability has one default, a mark points at one method, and a named method is never replaced by another.
	shipped := string(byID["catalogue/catalogue"].raw)
	for from, to := range map[string]string{
		`"id": "image-quick",`:         `"id": "image-quick", "marks": ["fast", "fast"],`,
		`"replacedBy": "image-quick",`: ``,
		`"id": "meshy-prop",`:          `"id": "meshy-prop", "replacedBy": "meshy-prop",`,
		`"status": "deprecated"`:       `"status": "recommended"`,
		`"status": "recommended"`:      `"status": "experimental"`,
	} {
		if validDefinition("catalogue", "catalogue", []byte(strings.Replace(shipped, from, to, 1))) == nil {
			t.Errorf("a catalogue with %s in place of %s is accepted", to, from)
		}
	}
	if gone := droppedMethod(shipped, strings.Replace(shipped, `"id": "image-detailed",`, `"id": "image-fine",`, 1)); gone != "image-detailed" || droppedMethod(shipped, shipped) != "" {
		t.Errorf("a renamed method is dropped as %q", gone)
	}
	for _, raw := range agentView[labCatalogueView](json.RawMessage(shipped)).Methods {
		if m := agentView[labMethod](raw); m.Pipeline != "" && byID["pipeline/"+strings.TrimSuffix(m.Pipeline, ".json")].raw == nil {
			t.Errorf("method %s names the pipeline %q, which is not shipped", m.ID, m.Pipeline)
		}
	}
	marked := rawObject{}
	if err := json.Unmarshal([]byte(strings.Replace(shipped, `"id": "image-detailed",`, `"id": "image-detailed", "marks": ["realistic"],`, 1)), &marked); err != nil {
		t.Fatal(err)
	}
	if err := scopeCatalogue(marked, "image-generation"); err != nil {
		t.Fatal(err)
	}
	for _, x := range [][4]string{{"", "", "image-quick", "shared"}, {"", "realistic", "image-detailed", "mark:realistic"}, {"image-brief", "", "image-brief", "explicit"}, {"", "cheap", "", ""}, {"no-such", "", "", ""}} {
		if entry, source, err := chooseMethod(marked, x[0], "image-generation", x[1]); catalogueEntryID(entry) != x[2] || source != x[3] || (err != nil) != (x[2] == "") {
			t.Errorf("method %q, mark %q: %s by %q, %v", x[0], x[1], catalogueEntryID(entry), source, err)
		}
	}
	for name, f := range byID {
		switch f.kind {
		case "agent":
			if _, err := profileSkills(json.RawMessage(f.raw)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		case "pipeline":
			d, err := validatePipelineDef(f.raw)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			for _, s := range d.Steps {
				if _, ok := byID["agent/"+s.Profile]; s.Kind == "agent" && !ok {
					t.Errorf("%s: step %s names the profile %q, which is not shipped", name, s.ID, s.Profile)
				}
			}
		}
	}
	// Discovery advertises one way to read fdesign. Resolution supplies the
	// portable material in every scope and the Fleet workflow only in Fleet.
	library, err := skillsListOf(nil, []definitionRow{})
	if err != nil {
		t.Fatal(err)
	}
	entries := 0
	for _, skill := range library.Skills {
		if strings.HasPrefix(skill.Id, "fdesign") {
			entries++
			if skill.Id != "fdesign" || skill.Name != "fdesign" {
				t.Errorf("unexpected fdesign registration: %s (%s)", skill.Id, skill.Name)
			}
		}
	}
	if entries != 1 {
		t.Fatalf("fdesign has %d Library entries", entries)
	}
	discovery := 0
	for _, tool := range hubToolCatalog([]agentHubProject{{ID: "fleet"}, {ID: "invented-project"}}, &Person{}) {
		if strings.Contains(string(tool.InputSchema), `"fdesign":`) {
			discovery++
			if tool.Name != "project_context" {
				t.Errorf("fdesign is advertised through %s", tool.Name)
			}
		}
	}
	if discovery != 1 {
		t.Fatalf("fdesign has %d Hub discovery entries", discovery)
	}
	for _, project := range []string{"", "fleet", "invented-project"} {
		bundle, err := resolvedFdesign(project)
		if err != nil {
			t.Fatal(err)
		}
		if bundle.ProjectID != project || bundle.Revision == "" || bundle.Release == "" ||
			bundle.SHA256 != sha256Text(bundle.Text) || strings.Count(bundle.Text, "\n# fdesign\n") != 1 ||
			!strings.Contains(bundle.Text, "fdesign revision") || !strings.Contains(bundle.Text, "Fork the retained design") ||
			!strings.Contains(bundle.Text, "## Before showing a comparison") ||
			strings.Contains(bundle.Text, "# Fleet fdesign workflow") != (project == "fleet") {
			t.Errorf("incomplete or out-of-scope fdesign bundle for project %q", project)
		}
	}
	// The shipped designer delegates the workflow to the shared entry. Its
	// profile must not bring back a separate decision path.
	designer := agentView[struct {
		Instructions string `json:"instructions"`
	}](json.RawMessage(byID["agent/codex-designer"].raw))
	if !strings.Contains(designer.Instructions, "fdesign") || strings.Contains(designer.Instructions, "question_ask") {
		t.Error("codex-designer must use the shared fdesign entry for design decisions")
	}
	designerSkills, err := profileSkills(json.RawMessage(byID["agent/codex-designer"].raw))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(designerSkills, func(skill pipelineSkill) bool { return skill.ID == "modern-web-guidance" }) {
		t.Error("codex-designer must load modern-web-guidance")
	}
	// Use the loader that supplies worker and reviewer execution payloads. These roles share
	// the handoff instructions through their existing skill, including on saved profiles.
	for profile, skill := range map[string]string{
		"codex-designer":  "design-first-ui",
		"coding-worker":   "design-first-ui",
		"claude-reviewer": "design-first-ui",
		"codex-reviewer":  "design-first-ui",
	} {
		skills, err := profileSkills(json.RawMessage(byID["agent/"+profile].raw))
		if err != nil {
			t.Errorf("%s: %v", profile, err)
			continue
		}
		found := false
		for _, loaded := range skills {
			if loaded.ID == skill && strings.Contains(loaded.Text, "#reproduce-a-selected-design") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s does not load the selected-design handoff through %s", profile, skill)
		}
	}
	// A sandbox-write gap is a refused write, not quoted prose, a warning, a refused namespace or socket, or a test's nested sandbox.
	// A package is missing on the host only when the worktree's own dependencies are installed.
	raw, err := os.ReadFile(filepath.Join(config, "agent-gaps.json"))
	if err != nil {
		t.Fatal(err)
	}
	gaps, err := parseGapRules(raw)
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		"touch: /x: Operation not permitted":                                                        "sandbox-write",
		"fails with `Read-only file system` and (`EROFS`)\nEROFS: open '/x'":                        "sandbox-write",
		"(`operation not permitted`) and on WSL (`Read-only file system`)":                          "",
		"WARN  Issue while reading \"/u/.npmrc\". EPERM: operation not permitted, open '/u/.npmrc'": "",
		"unshare: unshare failed: Operation not permitted":                                          "",
		"cannot clone: Operation not permitted":                                                     "",
		"run_test.go:1: exit status 71 sandbox-exec: sandbox_apply: Operation not permitted":        "",
		"_socket.socket.__init__(self)\n ~~^\nPermissionError: [Errno 1] Operation not permitted":   "sandbox-network",
		"sandbox-exec: sandbox_apply: Operation not permitted":                                      "sandbox-write",
		"open('/x')\nPermissionError: [Errno 1] Operation not permitted: '/x'":                      "sandbox-write",
		"newuidmap: write to uid_map failed: Operation not permitted":                               "",
		"Cannot find package 'esbuild' imported from /w/a.mjs":                                      "missing-module:esbuild",

		"Cannot find package 'esbuild' imported from /w/a.mjs\n WARN   Local package.json exists, but node_modules missing, did you mean to install?\n": "",
	} {
		if class, _, _ := gaps.classify(gapFailure{Source: "agent", Tool: "Bash", Text: text}); class != want {
			t.Errorf("%q is the gap %q, want %q", text, class, want)
		}
	}
	// A failed call shows its reason, not the frame around it.
	for output, want := range map[string]string{
		`"tool call failed for x\n\nCaused by:\n    Mcp error: rebase first"`: "Mcp error: rebase first",
		`{"content":[{"type":"text","text":"not yours"}]}`:                    "not yours",
		`{"exit":1}`: "",
	} {
		if got := toolErrorLine([]byte(output)); got != want {
			t.Errorf("error line of %s: %q, want %q", output, got, want)
		}
	}
	// Only an edit that can change a class makes the agent-gaps pass classify again.
	for edited, again := range map[string]bool{
		strings.Replace(string(raw), `"noFinding": ["42", `, `"noFinding": [`, 1):                 false,
		strings.Replace(string(raw), `"class": "sandbox-write"`, `"class": "sandbox-network"`, 1): true,
	} {
		rules, err := parseGapRules([]byte(edited))
		if err != nil || edited == string(raw) || (rules.digest != gaps.digest) != again {
			t.Errorf("an edit classifies again: %v, want %v (%v)", !again, again, err)
		}
	}
	// One task-value text reaches the three roles: the pm and fleet-ops payloads, and the hub for outside agents.
	guides, err := hubGuides()
	if err != nil {
		t.Fatal(err)
	}
	value, _ := guides["taskValueGuide"].(string)
	if !strings.Contains(agentHubServerInstruction, "taskValueGuide") {
		t.Error("the hub instruction does not send outside agents to taskValueGuide")
	}
	for _, choice := range []string{"Continue", "Change approach", "Merge", "Postpone", "Stop", "Discuss"} {
		if !strings.Contains(value, "| "+choice+" |") {
			t.Errorf("task-value lacks the choice %q", choice)
		}
	}
	for _, kind := range []string{"Time", "Event", "Dependency", "Decision"} {
		if !strings.Contains(value, "\n| "+kind) {
			t.Errorf("task-value lacks the wait kind %q", kind)
		}
	}
	for _, profile := range []string{"pm", "fleet-ops"} {
		skills, err := profileSkills(json.RawMessage(byID["agent/"+profile].raw))
		if err != nil {
			t.Errorf("%s: %v", profile, err)
			continue
		}
		loaded, referred := false, false
		for _, s := range skills {
			loaded = loaded || s.ID == "task-value" && s.Text == value
			referred = referred || s.ID != "task-value" && strings.Contains(s.Text, "../task-value/SKILL.md")
		}
		if !loaded || !referred {
			t.Errorf("%s: task-value loaded %v, referred to by its duty skill %v", profile, loaded, referred)
		}
	}
	presets, _, err := presetsOf(nil, "")
	if err != nil || len(presets) == 0 {
		t.Fatalf("system presets: %v", err)
	}
	for _, p := range presets {
		if _, ok := byID["agent/"+p.Profile]; !ok {
			t.Errorf("preset %s names the profile %q, which is not shipped", p.ID, p.Profile)
		}
	}
}
