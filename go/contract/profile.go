package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// ExecutorMCPServers are the MCP server names the executor gives a launch itself; a granted connection may not take one.
var ExecutorMCPServers = []string{"fleet", "code", "design-rules", "project-browser", "project-env", "project-forge", "project-publishing"}

const FleetDesignerProfileID = "codex-designer"

// IsACPHarness reports whether the harness uses the Agent Client Protocol.
func IsACPHarness(harness string) bool { return harness == "antigravity" || harness == "acp" }

func IsFleetDesigner(project, profile string) bool {
	return project == "fleet" && profile == FleetDesignerProfileID
}

// FleetDesignerAgentTool reports whether the Fleet preview grant allows a call through the host agent-tools route.
func FleetDesignerAgentTool(name string) bool {
	switch name {
	case "design_capture", "design_offer", "design_review_get", "design_unsealed_get", "execution_status", "project_context", "question_ask", "questions_withdraw", "worker_done":
		return true
	}
	return false
}

// ParseProfile decodes an agent profile (contracts/profile.schema.json) and checks the rules the schema subset cannot
// say. It is the one validator: the coordinator runs it on config/agents/*.json, the executor before any spawn, so a
// profile the coordinator dispatches is never refused on the host.
func ParseProfile(raw []byte) (Profile, error) {
	var p Profile
	if err := strict(raw, &p); err != nil {
		return p, fmt.Errorf("invalid profile: %w", err)
	}
	var top map[string]json.RawMessage
	json.Unmarshal(raw, &top)
	for _, k := range []string{"id", "instructions", "mcpServers"} {
		if _, ok := top[k]; !ok {
			return p, fmt.Errorf("invalid profile: %s is missing", k)
		}
	}
	if p.ModelClass == nil {
		if _, ok := top["model"]; !ok && p.ModelLine == nil {
			return p, errors.New("invalid profile: model is missing")
		}
	} else if _, ok := top["model"]; ok || top["effort"] != nil {
		return p, errors.New("model and effort belong to the model class")
	}
	checked := p
	if p.ModelLine != nil {
		line, ok := ModelLines[*p.ModelLine]
		if !ok || p.ModelClass != nil || p.Harness == nil && line.Harness != ProfileHarnessCodex || p.Harness != nil && *p.Harness != line.Harness {
			return p, errors.New("invalid profile: modelLine is for a line's harness, without a model class")
		}
		if p.Model == nil {
			checked.Model = &line.Seed // the save writes it (lineSeeded)
		}
	}
	return p, checked.check()
}

// ProfileLineKeys are the profile keys only the coordinator reads; a start payload leaves them out, so a host on an
// earlier release still accepts the profile.
var ProfileLineKeys = []string{"modelLine", "previousModel", "modelUnchecked"}

// ModelLineInfo: a model line a profile can follow. Match holds the version numbers as its groups; a line without
// numbers cannot order its models. Seed is the model a profile saved without one starts from.
type ModelLineInfo struct {
	Name    string
	Harness ProfileHarness
	Match   *regexp.Regexp
	Seed    string
}

// ModelLines: the lines Fleet follows.
var ModelLines = map[ModelLine]ModelLineInfo{
	ModelLineClaudeOpus:         {"Claude Opus", ProfileHarnessClaude, regexp.MustCompile(`^claude-opus-(\d{1,2})(?:-(\d{1,2}))?$`), "claude-opus-5-6"},
	ModelLineCodexSol:           {"Codex Sol", ProfileHarnessCodex, regexp.MustCompile(`^gpt-(\d+)(?:\.(\d+))?-sol$`), "gpt-6.2-sol"},
	ModelLineGeminiOrchestrator: {"Gemini Orchestrator", ProfileHarnessAntigravity, regexp.MustCompile(`^gemini-pro-orchestrator-[a-z]+$`), "gemini-pro-orchestrator-neon"},
}

// MarshalJSON preserves an explicit empty native tool grant across typed API round trips.
func (p Profile) MarshalJSON() ([]byte, error) {
	type plain Profile
	var tools *[]ClaudeTool
	if p.Tools != nil {
		tools = &p.Tools
	}
	return json.Marshal(struct {
		plain
		Tools *[]ClaudeTool `json:"tools,omitempty"`
	}{plain(p), tools})
}

// ParseAntigravitySettings decodes and checks a start command's Antigravity settings with the profile rules.
func ParseAntigravitySettings(raw []byte) (AntigravitySettings, error) {
	var s AntigravitySettings
	if err := strict(raw, &s); err != nil {
		return s, fmt.Errorf("unmapped Antigravity setting: %w", err)
	}
	return s, s.Check()
}

// strict decodes raw into v and refuses what encoding/json lets through: a key that is not exactly a field name
// (encoding/json matches names case-insensitively, so "mcpservers" would be checked while a reader of the raw map uses
// "mcpServers"), and null on anything but an optional string.
func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	return exact(raw, reflect.TypeOf(v).Elem())
}

func exact(raw json.RawMessage, t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Map:
		if t.Elem().Kind() == reflect.Struct {
			var entries map[string]json.RawMessage
			json.Unmarshal(raw, &entries)
			for _, value := range entries {
				if string(value) == "null" {
					return errors.New("profile setting must not be null")
				}
				if err := exact(value, t.Elem()); err != nil {
					return err
				}
			}
		}
	case reflect.Slice:
		var items []json.RawMessage
		json.Unmarshal(raw, &items)
		for _, item := range items {
			if err := exact(item, t.Elem()); err != nil {
				return err
			}
		}
	case reflect.Struct:
		var fields map[string]json.RawMessage
		json.Unmarshal(raw, &fields)
		for k, value := range fields {
			f, ok := fieldByTag(t, k)
			if !ok {
				return fmt.Errorf("unknown field %q", k)
			}
			if string(value) == "null" {
				if f.Type != reflect.TypeOf((*string)(nil)) {
					return fmt.Errorf("%s must not be null", k)
				}
				continue
			}
			if err := exact(value, f.Type); err != nil {
				return err
			}
		}
	}
	return nil
}

func fieldByTag(t reflect.Type, name string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); tag == name {
			return t.Field(i), true
		}
	}
	return reflect.StructField{}, false
}

var grantID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)

func badArg(s string) bool { return s == "" || s[0] == '-' }

func (p Profile) check() error {
	if badArg(p.Id) || len(p.Id) > 80 || len(p.Instructions) > 16384 {
		return errors.New("unsupported agent profile: id or instructions")
	}
	if p.CodeMode != nil && !p.CodeMode.Valid() {
		return errors.New("codeMode must be add or only")
	}
	// fleetTools defaults to true in the executor; without it (the fleet server) and without a connection, code mode
	// has nothing to bridge.
	if p.CodeMode != nil && p.FleetTools != nil && !*p.FleetTools && len(p.Connections) == 0 {
		return errors.New("codeMode needs Fleet tools or a connection")
	}
	seenServers := map[string]bool{}
	for _, server := range p.McpServers {
		if seenServers[server.Id] {
			return errors.New("duplicate MCP grant")
		}
		seenServers[server.Id] = true
		if server.Id != "design-rules" {
			if !grantID.MatchString(server.Id) || slices.Contains(ExecutorMCPServers, server.Id) || server.Id == "connection" || len(server.Data) != 1 {
				return errors.New("MCP grant needs a unique named connection and explicit tools only")
			}
			var tools []string
			if json.Unmarshal(server.Data["tools"], &tools) != nil || len(tools) == 0 {
				return errors.New("MCP grant requires explicit tool names")
			}
			seen := map[string]bool{}
			for _, name := range tools {
				if name == "" || seen[name] || strings.IndexFunc(name, func(r rune) bool {
					return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
				}) >= 0 {
					return errors.New("invalid or duplicate MCP tool name")
				}
				seen[name] = true
			}
			continue
		}

		var data bytes.Buffer
		e := json.NewEncoder(&data)
		e.SetEscapeHTML(false)
		if server.Id != "design-rules" || server.Data == nil || e.Encode(server.Data) != nil || data.Len()-1 > 16384 {
			return errors.New("unsupported MCP grant")
		}
	}
	for _, l := range []struct {
		ids  []string
		max  int
		what string
	}{{p.DelegationProfiles, 8, "delegation grant"}, {p.Skills, 32, "profile skills"}, {p.Connections, 32, "profile connections"}, {p.Tags, 16, "profile tags"}} {
		if len(l.ids) > l.max {
			return errors.New("invalid " + l.what)
		}
		for i, id := range l.ids {
			if !grantID.MatchString(id) || slices.Contains(l.ids[:i], id) {
				return errors.New("invalid " + l.what)
			}
		}
	}
	if p.Purpose != nil && len(*p.Purpose) > 240 {
		return errors.New("invalid profile purpose")
	}
	if p.Category != nil && (*p.Category == "" || len(*p.Category) > 60) {
		return errors.New("invalid profile category")
	}
	if p.Icon != nil && (*p.Icon == "" || len(*p.Icon) > 40) {
		return errors.New("invalid profile icon")
	}
	if p.Monogram != nil && (*p.Monogram == "" || len([]rune(*p.Monogram)) > 4) {
		return errors.New("invalid profile monogram")
	}
	if p.VariantOf != nil && *p.VariantOf == "" {
		return errors.New("invalid profile variantOf")
	}
	if p.Experiment != nil && *p.Experiment == "" {
		return errors.New("invalid profile experiment")
	}
	if p.ModelClass != nil {
		if !grantID.MatchString(*p.ModelClass) ||
			(p.Required != nil && *p.Required) != (p.Harness != nil) ||
			p.Harness != nil && !p.Harness.Valid() {
			return errors.New("modelClass requires a class id; a harness filter requires harness and required: true")
		}
		for harness, settings := range p.HarnessSettings {
			h := ProfileHarness(harness)
			if !h.Valid() || h == ProfileHarnessClaude ||
				h == ProfileHarnessCodex && (settings.Mode != nil || settings.IncludeDefaultCustomizations != nil) {
				return fmt.Errorf("unsupported harnessSettings for %s", harness)
			}
			if err := settings.Check(); err != nil {
				return err
			}
		}
		if p.HarnessCandidate != nil {
			return errors.New("harnessCandidate requires a fixed profile")
		}
		return nil
	}
	if p.Required != nil || p.HarnessSettings != nil {
		return errors.New("required and harnessSettings need a modelClass")
	}
	return p.checkFixed()
}

func (p Profile) checkFixed() error {
	if p.Model == nil || badArg(*p.Model) {
		return errors.New("unsupported agent profile: model")
	}
	role := ""
	if p.InstructionRole != nil {
		role = *p.InstructionRole
	}
	harness := ProfileHarnessCodex
	if p.Harness != nil {
		harness = *p.Harness
	}
	switch harness {
	case ProfileHarnessCodex:
		if p.Effort == nil || badArg(*p.Effort) || role != "" && role != "developer" || len(p.Tools) != 0 || p.Settings != nil && (p.Settings.Mode != nil || p.Settings.IncludeDefaultCustomizations != nil) {
			return errors.New("unsupported Codex profile: effort, instruction role, tools or settings other than sandbox")
		}
		if p.Tools != nil && p.ImageGeneration != nil && *p.ImageGeneration {
			return errors.New("Codex with an empty tools grant cannot enable image generation")
		}
	case ProfileHarnessClaude:
		if p.ImageGeneration != nil {
			return errors.New("imageGeneration is Codex only")
		}
		if p.Effort != nil || role != "system" || p.Settings != nil {
			return errors.New("unsupported Claude profile: effort, instruction role, tools or settings")
		}
		for _, t := range p.Tools {
			if !slices.Contains([]ClaudeTool{ClaudeToolRead, ClaudeToolEdit, ClaudeToolWrite, ClaudeToolBash, ClaudeToolGlob, ClaudeToolGrep, ClaudeToolTask, ClaudeToolTaskStop}, t) {
				return errors.New("unsupported Claude tool grant")
			}
		}
	case ProfileHarnessAntigravity, ProfileHarnessAcp:
		if p.ImageGeneration != nil {
			return errors.New("imageGeneration is Codex only")
		}
		if p.Effort != nil || role != "user" || p.Tools != nil {
			return errors.New("unsupported Antigravity profile: effort, instruction role or tools")
		}
		return p.Settings.Check()
	default:
		return errors.New("unknown harness")
	}
	return nil
}

// Check accepts only the Antigravity settings Fleet maps to native flags; nil is no settings.
func (s *AntigravitySettings) Check() error {
	if s == nil {
		return nil
	}
	if s.IncludeDefaultCustomizations != nil && *s.IncludeDefaultCustomizations || s.Mode != nil && *s.Mode != AntigravityModePlan && *s.Mode != AntigravityModeAcceptEdits {
		return errors.New("unmapped Antigravity setting")
	}
	return nil
}

// ProfileForCandidate resolves a class profile using the same native requirements as a fixed profile.
func (p Profile) ProfileForCandidate(c ModelClassCandidate) (Profile, error) {
	if p.Harness != nil && *p.Harness != c.Harness {
		return Profile{}, errors.New("profile requires " + string(*p.Harness))
	}
	if settings, ok := p.HarnessSettings[string(c.Harness)]; ok {
		p.Settings = &settings
	}
	p.ModelClass, p.Required, p.HarnessSettings = nil, nil, nil
	p.Harness, p.Model, p.Effort = &c.Harness, &c.Model, c.Effort
	if p.InstructionRole == nil {
		switch c.Harness {
		case ProfileHarnessClaude:
			role := "system"
			p.InstructionRole = &role
		case ProfileHarnessAcp, ProfileHarnessAntigravity:
			role := "user"
			p.InstructionRole = &role
		}
	}
	return p, p.checkFixed()
}

// ParseModelClass checks stored classes before they can supply native arguments.
func ParseModelClass(raw []byte) (ModelClassDefinition, error) {
	var class ModelClassDefinition
	if err := strict(raw, &class); err != nil {
		return class, err
	}
	if !grantID.MatchString(class.Id) || len(class.Candidates) == 0 {
		return class, errors.New("model class needs an id and at least one candidate")
	}
	for _, c := range class.Candidates {
		if _, err := (Profile{}).ProfileForCandidate(c); err != nil {
			return class, fmt.Errorf("%s/%s: %w", c.Harness, c.Model, err)
		}
	}
	return class, nil
}
