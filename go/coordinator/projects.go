// Trusted agent profiles and project definitions (docs/configuration.md): read from config files,
// validated; the project operations and the projects MCP server POST /api/project-tools.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fleet/contract"

	"fleet/coordinator/db"
	"fleet/errtrack"
	"fleet/harnessrelease"
	"fleet/mcpserve"
	"fleet/projectpublisher"
)

func repoRoot() string {
	if exe, err := os.Executable(); err == nil {
		if r := filepath.Join(filepath.Dir(exe), "../.."); dirExists(filepath.Join(r, "config")) {
			return r
		}
	}
	return "."
}

func dirExists(p string) bool { _, err := os.Stat(p); return err == nil }

func envDir(k, rel string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return filepath.Join(repoRoot(), rel)
}

func profilesDir() string { return envDir("FLEET_PROFILES_DIRECTORY", "config/agents") }
func configDir() string   { return envDir("FLEET_PROJECT_CONFIG_DIRECTORY", "config") }

// canonical: JSON with object keys sorted by byte order (encoding/json sorts map keys; a struct keeps its field order),
// without HTML escaping; an absent open object or list is {} or [].
func canonical(v any) string {
	if o, ok := v.(rawObject); ok { // an open object as its decoded value, as the map it replaced encoded
		if o == nil {
			return "{}"
		}
		v = norm(o)
	}
	if rv := reflect.ValueOf(v); rv.IsValid() && (rv.Kind() == reflect.Map || rv.Kind() == reflect.Slice) && rv.IsNil() && rv.Type().Elem().Kind() == reflect.Interface {
		if rv.Kind() == reflect.Map {
			return "{}"
		}
		return "[]"
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)

// replacedProfiles: a deleted worker profile and the one that took over its work. Open conversations and project
// settings still name the old one (fleet-definition-editors.md, Replaced profiles).
var replacedProfiles = map[string]string{"claude-worker": "coding-worker", "antigravity-worker": "coding-worker"}

// readTrustedProfile: an agent profile, the head of its definition in the store (fleet-definition-editors.md, Resolve).
func readTrustedProfile(q *Request, id string) (rawObject, error) {
	if !idPattern.MatchString(id) {
		return nil, fail(400, "Unknown trusted profile")
	}
	id = firstString(replacedProfiles[id], id)
	raw, ok, err := headText(q, "agent", id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fail(400, "Unknown trusted profile")
	}
	p, err := openObject(raw)
	if err != nil {
		return nil, fail(400, "Invalid profile")
	}
	// One validator with the executor (contracts/profile.schema.json), so a profile listed here is never refused on a host.
	if _, err := contract.ParseProfile(raw); err != nil {
		return nil, fail(400, "Invalid profile: "+err.Error())
	}
	if own, ok := p.str("id"); !ok || own != id {
		return nil, fail(400, "Invalid profile: id differs from its definition")
	}
	return p, nil
}

// listProfiles: every live agent definition that is a valid profile, in one read.
func listProfiles(q *Request) ([]rawObject, error) {
	out := []rawObject{}
	heads, err := headTexts(q, "agent")
	for _, h := range heads {
		if p, perr := openObject(h.text); perr == nil && p.text("id") == h.id && p.has("id") {
			if _, err := contract.ParseProfile(h.text); err == nil {
				out = append(out, p)
			}
		}
	}
	return out, err
}

// Project settings (docs/configuration.md): defaults for absent keys, unknown keys reported.
var settingsDefaults = func() map[string]json.RawMessage {
	var d map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"contextSources": [], "repos": [], "environments": [], "roles": {},
	"worktree": {"envMode": "worktree", "baseRef": null, "startFromOrigin": true, "branchPrefix": "fleet", "linkPaths": [], "sharedDirectories": []},
	"scripts": {"setup": null, "teardown": null, "check": null}, "setupStart": "wait",
	"execution": {"tools": [], "forge": false, "profiles": [], "environment": null},
	"integration": {"fplanSummary": "auto", "mode": "pr", "mergeMethod": "squash", "autoMerge": true, "autoAccept": null, "ciRerun": null, "staleBaseDays": 7, "branchUpdateMethod": "rebase",
		"visualAcceptance": "agent", "visualConditions": "Matches the approved design. Deviations go to the owner."},
	"cleanup": {"keepWhen": ["uncommitted", "unpushed", "teardown-failed"]}, "identity": null, "subscriptions": [], "placement": {},
	"errors": {"bugsink": [], "ignore": []},
	"presets": [], "data": "internal", "outsideAgents": null, "outsideConnections": [], "risks": {}, "approvals": {}, "taskRunBudget": 15}`), &d); err != nil {
		panic(err)
	}
	// errors.bugsink: the Bugsink projects (names) holding this project's errors (docs/designs/fleet-error-tracking.md);
	// errors.ignore: title substrings of Bugsink issues that open no needs-you problem (the issue stays in Bugsink).
	// presets: what a new conversation does (presets.go); empty: the system presets.
	// data: the project's data class, public, internal or personal (docs/designs/fleet-project-access.md#personal-data).
	// outsideConnections: the API connections and files grants the project offers to outside agents (agent_hub_connections.go).
	// risks, approvals: the approval card's risk per action and approvers per action (approvals.go).
	// taskRunBudget: the agent runs at which a task asks for a look (default 15, 0 off; task_run_budget.go).
	return d
}()

var settingsOrder = []string{"agentSiteAccess", "serviceReleases", "contextSources", "repos", "environments", "roles", "worktree", "scripts", "setupStart", "integration", "delivery", "cleanup", "identity", "subscriptions", "placement", "execution", "errors", "presets", "data", "outsideAgents", "outsideConnections", "risks", "approvals", "taskRunBudget"}
var itemKeys = map[string][]string{"repos": {"id", "remote", "forge", "host", "defaultBranch", "connection", "path"}, "environments": {"hostId", "checkoutPath", "repo", "nativeBun"}, "identity": {"name", "email"}}
var settingEnums = map[string][]string{"worktree.envMode": {"worktree", "local"}, "setupStart": {"wait", "background"}, "integration.mode": {"pr", "direct"}, "integration.mergeMethod": {"squash", "merge", "rebase"}, "integration.branchUpdateMethod": {"rebase", "merge"}, "integration.visualAcceptance": {"agent", "person"}, "repos.forge": {"github", "gitlab"}, "data": {"public", "internal", "personal"}}

// jsType: a JSON value's type as a setting's default and value compare (lists are objects).
func jsType(v json.RawMessage) string {
	switch jsonKind(v) {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n', 0:
		return "null"
	case '{', '[':
		return "object"
	}
	return "number"
}

// projectDeclaresFleetRepo reports whether any entry in repos targets the Fleet repository (which forbids merge commits).
func projectDeclaresFleetRepo(raw json.RawMessage) bool {
	var repos []projectRepo
	if len(raw) == 0 || json.Unmarshal(raw, &repos) != nil {
		return false
	}
	for _, r := range repos {
		if ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host); ok && projectpublisher.Own(ref) {
			return true
		}
	}
	return false
}

// domainPattern: a bare host name such as revilio.com, without scheme, port or path.
var domainPattern = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

// projectHeadText: the optional description (one short line) and domain that the project head shows after its name;
// absent, null or empty means none. Checked on write only (project_create, project_update), so a stored head written
// before the check still reads.
func projectHeadText(in map[string]json.RawMessage) error {
	if placement, ok := in["placement"]; ok {
		if err := checkProjectPlacement(placement); err != nil {
			return err
		}
	}
	for _, k := range []string{"description", "domain"} {
		v, present := in[k]
		if !present || isNull(v) {
			continue
		}
		s, ok := jsonString(v)
		if !ok {
			return fail(400, "Invalid project setting "+k+": expected text")
		}
		oneLine := !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' })
		switch {
		case k == "description" && (!oneLine || s != strings.TrimSpace(s) || utf8.RuneCountInString(s) > 160):
			return fail(400, "Invalid project setting description: one line, at most 160 characters, no surrounding spaces")
		case k == "domain" && s != "" && (len(s) > 253 || !domainPattern.MatchString(s)):
			return fail(400, "Invalid project setting domain: a host name such as example.com")
		}
	}
	return identityCheck("project", in)
}

// identityCheck: the optional identity colour and pattern a project or bot names (OR-72, contracts/vocabulary.json
// identity); absent, null or empty means automatic: the colour from the code, a solid bar.
func identityCheck(what string, in map[string]json.RawMessage) error {
	for k, allowed := range map[string][]string{"color": contract.Vocabulary.Identity.Colors, "pattern": contract.Vocabulary.Identity.Patterns} {
		v, present := in[k]
		if !present || isNull(v) {
			continue
		}
		s, ok := jsonString(v)
		if !ok || (s != "" && !slices.Contains(allowed, s)) {
			return fail(400, "Invalid "+what+" setting "+k+": one of "+strings.Join(allowed, ", "))
		}
	}
	return nil
}

// projectSettings: a project definition's settings checked value by value (open JSON, walked by kind) over their
// defaults, and the unknown keys.
// p is the settings object (decoded or raw JSON).
func projectSettings(p any) (rawObject, []string, error) {
	unknown := []string{}
	bad := func(k string) error {
		if k == "execution.profiles" || k == "errors.bugsink" || k == "errors.ignore" || k == "data" || k == "outsideAgents" || k == "outsideConnections" || k == "risks" || k == "approvals" || k == "taskRunBudget" || strings.HasPrefix(k, "integration.visual") {
			return fail(400, "Invalid project setting "+k)
		}
		return fail(500, "Invalid project setting "+k)
	}
	isObj := func(v json.RawMessage) bool { return jsonKind(v) == '{' }
	isArr := func(v json.RawMessage) bool { return jsonKind(v) == '[' }
	check := func(k string, v, d json.RawMessage) error {
		if k == "outsideAgents" && !isNull(v) && jsType(v) != "boolean" {
			return bad(k)
		}
		if e, ok := settingEnums[k]; ok {
			if s, isText := jsonString(v); !isText || !slices.Contains(e, s) {
				return bad(k)
			}
		}
		if (!isNull(d) && !isNull(v) && jsType(d) != jsType(v)) || isArr(d) != isArr(v) {
			return bad(k)
		}
		return nil
	}
	in := recOf(p)
	top := append([]string{"id", "name", "description", "domain", "color", "pattern", "capability", "recommendedMethod", "contextFiles", "artifact_locations", "artifact_rules"}, settingsOrder...)
	for k := range in {
		if !slices.Contains(top, k) {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	out := pipelineRule{}
	for _, k := range settingsOrder {
		d := settingsDefaults[k]
		v, present := in[k]
		if !present {
			if k == "agentSiteAccess" || k == "delivery" || k == "serviceReleases" {
				continue
			}
			out[k] = d
			continue
		}
		switch {
		case k == "serviceReleases":
			if _, err := projectServiceReleases(v); err != nil {
				return nil, nil, err
			}
			out[k] = v
		case k == "delivery":
			if _, err := parseGitLabDeployment(v); err != nil {
				return nil, nil, err
			}
			out[k] = v
		case k == "agentSiteAccess":
			if _, err := parseAgentSiteAccess(rawText(in["id"]), v, siteAccessRoles(recOf(in["roles"]))); err != nil {
				return nil, nil, err
			}
			out[k] = v
		case k == "contextSources":
			if _, err := contract.ContextSources(rawAny(v)); err != nil {
				return nil, nil, fail(400, "Invalid contextSources: "+err.Error())
			}
			out[k] = v
		case k == "presets":
			if _, err := parsePresets(rawAny(v)); err != nil {
				return nil, nil, err
			}
			out[k] = v
		case k == "risks": // {action: free|reversible|radical}
			o := pipelineRuleOf(v)
			if o == nil {
				return nil, nil, bad(k)
			}
			for _, x := range o {
				if s, _ := jsonString(x); s != "free" && s != "reversible" && s != "radical" {
					return nil, nil, bad(k)
				}
			}
			out[k] = v
		case k == "approvals": // {action: [person e-mail]}
			o := pipelineRuleOf(v)
			if o == nil {
				return nil, nil, bad(k)
			}
			for _, x := range o {
				if !isArr(x) {
					return nil, nil, bad(k)
				}
				for _, e := range jsonList(x) {
					if s, ok := jsonString(e); !ok || !strings.Contains(s, "@") {
						return nil, nil, bad(k)
					}
				}
			}
			out[k] = v
		case k == "placement":
			if err := checkProjectPlacement(v); err != nil {
				return nil, nil, err
			}
			out[k] = v
		case k == "subscriptions", k == "outsideConnections":
			ok := isArr(v)
			for _, x := range jsonList(v) {
				if _, s := jsonString(x); !s {
					ok = false
				}
			}
			if !ok {
				return nil, nil, bad(k)
			}
			out[k] = v
		case k == "roles":
			o := pipelineRuleOf(v)
			ok := o != nil
			for _, x := range o {
				if _, s := jsonString(x); !s {
					ok = false
				}
			}
			if !ok {
				return nil, nil, bad(k)
			}
			out[k] = v
		case isArr(d):
			if !isArr(v) {
				return nil, nil, bad(k)
			}
			items := []json.RawMessage{}
			for i, it := range jsonList(v) {
				o := pipelineRuleOf(it)
				if o == nil {
					return nil, nil, bad(k)
				}
				for x, y := range o {
					if !slices.Contains(itemKeys[k], x) {
						unknown = append(unknown, k+"["+itoa(i)+"]."+x)
					} else if _, s := jsonString(y); !s {
						return nil, nil, bad(k + "[" + itoa(i) + "]." + x)
					}
				}
				text := func(key string) string { t, _ := jsonString(o[key]); return t }
				if k == "repos" {
					if text("remote") == "" {
						return nil, nil, bad(k + ".remote")
					}
					if err := check("repos.forge", jsonBytes(firstString(text("forge"), "github")), nil); err != nil {
						return nil, nil, err
					}
					r := pipelineRule{"forge": jsonBytes("github"), "defaultBranch": jsonBytes("main")}
					for x, y := range o {
						r[x] = y
					}
					items = append(items, jsonBytes(r))
					continue
				}
				if text("hostId") == "" || text("checkoutPath") == "" {
					return nil, nil, bad(k)
				}
				if o["nativeBun"] != nil && (rawText(in["id"]) != harnessrelease.NativeBunProject ||
					text("hostId") != harnessrelease.NativeBunHost || text("nativeBun") != harnessrelease.NativeBunVersion) {
					return nil, nil, bad(k + ".nativeBun")
				}
				items = append(items, it)
			}
			out[k] = jsonBytes(items)
		case k == "identity":
			o := pipelineRuleOf(v)
			if o == nil {
				return nil, nil, bad(k)
			}
			for x := range o {
				if !slices.Contains(itemKeys["identity"], x) {
					unknown = append(unknown, "identity."+x)
				}
			}
			out[k] = v
		case isObj(d):
			o := pipelineRuleOf(v)
			if o == nil {
				return nil, nil, bad(k)
			}
			defaults := pipelineRuleOf(d)
			r := pipelineRule{}
			for x, y := range defaults {
				r[x] = y
			}
			for x, y := range o {
				dv, known := defaults[x]
				if !known {
					unknown = append(unknown, k+"."+x)
					continue
				}
				if err := check(k+"."+x, y, dv); err != nil {
					return nil, nil, err
				}
				if k == "execution" && x == "profiles" {
					seen := map[string]bool{}
					for _, value := range jsonList(y) {
						id, ok := jsonString(value)
						if !ok || strings.TrimSpace(id) == "" || seen[id] {
							return nil, nil, bad("execution.profiles")
						}
						seen[id] = true
					}
				}
				if k == "errors" && x == "ignore" {
					for _, value := range jsonList(y) {
						if s, ok := jsonString(value); !ok || strings.TrimSpace(s) == "" || len(s) > 200 {
							return nil, nil, bad("errors.ignore")
						}
					}
				}
				if k == "errors" && x == "bugsink" {
					for _, name := range jsonList(y) {
						if n, _ := jsonString(name); !bugsinkProjectName.MatchString(n) {
							return nil, nil, bad("errors.bugsink")
						}
					}
				}
				if k == "execution" && x == "tools" {
					for _, tool := range jsonList(y) {
						if t, _ := jsonString(tool); !slices.Contains([]string{"node", "pnpm", "browser", "podman"}, t) {
							return nil, nil, bad("execution.tools")
						}
					}
				}
				if k == "execution" && x == "environment" && !isNull(y) {
					if err := checkDevEnvironment(y, o["tools"]); err != nil {
						return nil, nil, err
					}
				}
				if k == "integration" && x == "ciRerun" && !isNull(y) {
					if policy, err := decodeValid[contract.PublishingCIRerunPolicy](y, true); err != nil || !contract.ValidCIRerunPolicy(policy) {
						return nil, nil, fail(400, "Invalid integration.ciRerun policy")
					}
				}
				if k == "integration" && x == "autoAccept" && !isNull(y) && jsType(y) != "boolean" {
					return nil, nil, bad("integration.autoAccept")
				}
				if k == "integration" && x == "staleBaseDays" {
					var days int64
					if err := json.Unmarshal(y, &days); err != nil || days < 0 || days > 3650 {
						return nil, nil, bad("integration.staleBaseDays")
					}
				}
				if k == "integration" && x == "visualConditions" {
					if s, ok := jsonString(y); !ok || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 2000 {
						return nil, nil, bad("integration.visualConditions")
					}
				}
				if k == "integration" && x == "fplanSummary" {
					switch rawText(y) {
					case "always", "auto", "off":
					default:
						return nil, nil, bad("integration.fplanSummary")
					}
				}
				if k == "integration" && x == "branchUpdateMethod" {
					if m, _ := jsonString(y); m == "merge" && projectDeclaresFleetRepo(in["repos"]) {
						return nil, nil, fail(400, "Invalid project setting integration.branchUpdateMethod: taskqorg/fleet requires rebase")
					}
				}
				r[x] = y
			}
			out[k] = jsonBytes(r)
		default:
			if k == "taskRunBudget" {
				n, ok := parseTaskRunBudget(v)
				if !ok {
					return nil, nil, bad(k)
				}
				out[k] = jsonBytes(n)
				continue
			}
			if err := check(k, v, d); err != nil {
				return nil, nil, err
			}
			out[k] = v
		}
	}
	loc, has := in["artifact_locations"]
	if has {
		ok := isArr(loc)
		xs := jsonList(loc)
		seen := map[string]bool{}
		for _, x := range xs {
			s, _ := jsonString(x)
			if s == "" || seen[s] {
				ok = false
			}
			seen[s] = true
		}
		if !ok || len(xs) == 0 {
			return nil, nil, bad("artifact_locations")
		}
	}
	out["artifact_locations"] = orNull(loc)
	rules, has := in["artifact_rules"]
	if has {
		ok := isArr(rules)
		for _, x := range jsonList(rules) {
			if !isObj(x) {
				ok = false
			}
		}
		if !ok {
			return nil, nil, bad("artifact_rules")
		}
	} else {
		rules = json.RawMessage("[]")
	}
	out["artifact_rules"] = rules
	settings, err := openObject(jsonBytes(out))
	return settings, unknown, err
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func shippedProjectIDs() []string {
	root := filepath.Join(configDir(), "projects")
	es, _ := os.ReadDir(root)
	ids := []string{}
	for _, e := range es {
		if _, err := os.Stat(filepath.Join(root, e.Name(), "project.json")); err == nil {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids
}

func readJSON(path string) (rawObject, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return openObject(raw)
}

// projectContext: the definition with its settings, unknown keys and context files.
func shippedProjectContext(id string) (rawObject, error) {
	if !slices.Contains(shippedProjectIDs(), id) {
		return nil, fail(404, "Unknown project")
	}
	root := filepath.Join(configDir(), "projects", id)
	p, err := readJSON(filepath.Join(root, "project.json"))
	if err != nil {
		return nil, fail(500, "Invalid project definition")
	}
	head := agentView[struct {
		ID           json.RawMessage `json:"id"`
		ContextFiles json.RawMessage `json:"contextFiles"`
	}](p)
	files := jsonList(head.ContextFiles)
	if own, _ := jsonString(head.ID); own != id || jsonKind(head.ContextFiles) != '[' {
		return nil, fail(500, "Invalid project definition")
	}
	settings, unknown, err := projectSettings(p)
	if err != nil {
		return nil, err
	}
	realRoot, _ := filepath.EvalSymlinks(root)
	ctx := []projectContextFile{} // seedProjectDefinitions (project_access.go) reads the context
	for _, f := range files {
		name, ok := jsonString(f)
		if !ok || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
			return nil, fail(500, "Invalid project context path")
		}
		path, err := filepath.EvalSymlinks(filepath.Join(root, name))
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(path, realRoot+string(filepath.Separator)) {
			return nil, fail(500, "Project context escapes repository")
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		h := sha256.Sum256([]byte(js(string(text))))
		ctx = append(ctx, projectContextFile{Path: name, Text: string(text), Sha256: hex.EncodeToString(h[:])}) // projectContextFile: project_definitions.go
	}
	p["settings"], p["unknownKeys"], p["context"] = jsonBytes(settings), jsonBytes(unknown), openJSON(ctx)
	return p, nil
}

// projectSettingsView: the settings of a project context.
type projectSettingsView struct {
	Settings rawObject `json:"settings"`
}

// projectSettingsOf: the project's settings with effective roles (role_defaults.go); nil when unknown.
func projectSettingsOf(q *Request, id string) rawObject {
	s, _ := projectSettingsByID(q, id)
	return s
}

// catalogue: a project's catalogue with each method's assessment; with a capability only its methods, compared, and the
// method a run would take (mark asks for the one that carries it).
func catalogue(q *Request, id string, capability *string, mark string) (rawObject, error) {
	c, err := catalogueBase(q, id)
	if err != nil {
		return nil, err
	}
	ev, err := enrichCatalogue(q, c, capability)
	if err != nil {
		return nil, err
	}
	if capability != nil {
		if err := scopeCatalogue(c, *capability); err != nil {
			return nil, err
		}
	}
	entry, source, err := chooseMethod(c, "", deref(capability), mark)
	if err != nil && mark != "" {
		return nil, err
	}
	if capability == nil {
		return c, nil
	}
	if err == nil && agentView[labMethod](entry).Pipeline != "" { // a task-bound method has no run
		c["wouldRun"] = jsonBytes(contract.MethodChoice{MethodId: catalogueEntryID(entry), Reason: methodReason(source)})
	}
	return c, compareCatalogue(q, c, ev)
}

func catalogueBase(q *Request, id string) (rawObject, error) {
	return catalogueBaseWithRecommendations(q, id, nil)
}

func catalogueRecommendations(q *Request, ids []string) (map[string][]db.ProjectCatalogueRecommendationsRow, error) {
	byProject := make(map[string][]db.ProjectCatalogueRecommendationsRow, len(ids))
	if len(ids) == 0 {
		return byProject, nil
	}
	rows, err := q.db().ProjectCatalogueRecommendations(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		byProject[row.ProjectID] = append(byProject[row.ProjectID], row)
	}
	return byProject, nil
}

// A non-nil prefetched map already covers the project, including an empty result.
func catalogueBaseWithRecommendations(q *Request, id string, prefetched map[string][]db.ProjectCatalogueRecommendationsRow) (rawObject, error) {
	p, err := projectContext(q, id)
	if err != nil {
		return nil, err
	}
	c, err := catalogueHead(q)
	if err != nil {
		return nil, err
	}
	if prefetched == nil {
		prefetched, err = catalogueRecommendations(q, []string{id})
		if err != nil {
			return nil, err
		}
	}
	own := agentView[struct {
		RecommendedMethod json.RawMessage `json:"recommendedMethod"`
	}](p).RecommendedMethod
	baseCapability, _ := jsonString(c["capability"])
	rows := prefetched[id]
	selected := make(map[string]string, len(rows))
	legacy := ""
	for _, row := range rows {
		if row.Capability != "" {
			selected[row.Capability] = row.MethodID
		} else {
			legacy = row.MethodID
		}
	}

	configured, _ := jsonString(own)
	var configuredEntries []json.RawMessage
	methods := []any{}
	for _, x := range agentView[labCatalogueView](c).Methods {
		if sc, _ := jsonString(pipelineRuleOf(x)["scope"]); sc == "shared" || sc == id {
			methods = append(methods, decodeNumbers(string(x))) // a catalogue number keeps its text
			if configured != "" && catalogueEntryID(x) == configured {
				configuredEntries = append(configuredEntries, x)
			}
		}
	}
	// The old store has one row. A visible runnable method without a purpose
	// remains the unscoped choice, while scoped callers only see matching methods.
	var legacyCapability string
	var legacyUnscoped json.RawMessage
	if legacy != "" {
		var matches []json.RawMessage
		for _, raw := range agentView[labCatalogueView](c).Methods {
			var m labMethod
			if json.Unmarshal(raw, &m) == nil && m.ID == legacy && (m.Scope == "shared" || m.Scope == id) {
				matches = append(matches, raw)
			}
		}
		if len(matches) == 1 {
			m := agentView[labMethod](matches[0])
			if strings.TrimSpace(m.Capability) == "" {
				if strings.TrimSpace(m.Pipeline) != "" {
					legacyUnscoped = matches[0]
				}
			} else if _, exists := selected[m.Capability]; !exists {
				selected[m.Capability] = legacy
				legacyCapability = m.Capability
			}
		}
	}
	// The head's record (read for this call) becomes the project's catalogue: its capability and shared default stay.
	for k := range c {
		if k != "capability" && k != "sharedDefault" {
			delete(c, k)
		}
	}
	c["capability"], c["sharedDefault"] = orNull(c["capability"]), orNull(c["sharedDefault"])
	c["selectedByCapability"], c["configuredMethod"] = jsonBytes(selected), orNull(own)
	c["projectId"], c["methods"] = jsonBytes(id), jsonBytes(methods)
	r, err := resolveCatalogue(c, baseCapability)
	if err != nil {
		return nil, err
	}
	// Older unscoped calls preferred a saved recommendation, then the
	// project's configured method, regardless of the catalogue's capability.
	if r.source != "project-selected" {
		switch {
		case legacyUnscoped != nil:
			r.entry, r.method, r.source = legacyUnscoped, legacy, "project-selected"
		case legacyCapability != "":
			r, err = resolveCatalogue(c, legacyCapability)
			if err != nil {
				return nil, err
			}
		case len(configuredEntries) == 1:
			entry := agentView[labMethod](configuredEntries[0])
			if strings.TrimSpace(entry.Pipeline) != "" {
				r.entry, r.method, r.source = configuredEntries[0], entry.ID, "project"
			}
		}
	}
	r.apply(c)
	return c, nil
}

// projectOps: the operations of the projects MCP server (/api/project-tools) and of a native agent's project operations
// (host_receipts.go); each is registered with op first and listed here with addProjectOps.
var projectOps = map[string]registeredOp{}

// addProjectOps lists registered operations in projectOps; a long one carries its own handler (it opens its own
// transaction).
func addProjectOps(names ...string) {
	for _, n := range names {
		r, ok := operations[n]
		if !ok {
			panic("addProjectOps " + n + ": not registered")
		}
		if h, long := longOperations[n]; long {
			r.h = h
		}
		projectOps[n] = r
	}
}

func init() {
	op("project_detail", projectDetail)
	opGates["project_detail"] = resourceGate
	op("project_resources", projectPreparedResources)
	opGates["project_resources"] = resourceGate
	op("project_resource_items", projectPreparedItems)
	opGates["project_resource_items"] = resourceGate
	op("profiles_list", func(q *Request, _ *contract.ProfilesListRequest) (contract.ProfilesListReply, error) {
		ps, err := listProfiles(q)
		out := contract.ProfilesListReply{Profiles: recsOf(ps)}
		if err != nil {
			return out, err
		}
		out.ProfileEfforts = map[string][]string{}
		for _, raw := range ps {
			profile := agentView[agentProfile](raw)
			if validateSessionEffort(q, profile, reasoningEfforts[0]) == nil {
				out.ProfileEfforts[profile.ID] = reasoningEfforts
			}
		}
		return out, nil
	})
	op("project_list", func(q *Request, _ *contract.ProjectListRequest) (contract.ProjectListReply, error) {
		out := []rawObject{}
		ids, err := projectIDs(q)
		if err != nil {
			return contract.ProjectListReply{}, err
		}
		codes, err := q.db().ProjectsCurrentCodes(q.ctx())
		if err != nil {
			return contract.ProjectListReply{}, err
		}
		currentCode := map[string]string{}
		for _, row := range codes {
			currentCode[row.ProjectID] = row.Code
		}
		colours, err := q.db().IdentityColours(q.ctx(), "project")
		if err != nil {
			return contract.ProjectListReply{}, err
		}
		autoColour := map[string]string{}
		for _, row := range colours {
			autoColour[row.ID] = row.Colour
		}
		for _, id := range ids {
			if q.person != nil && !mayAccessProjectID(q.person, id) {
				continue
			}
			p, err := projectContext(q, id)
			if err != nil {
				return contract.ProjectListReply{}, err
			}
			if code := currentCode[id]; code != "" {
				p["code"] = jsonBytes(code)
			}
			if c := autoColour[id]; c != "" { // the stored automatic colour; settings color overrides it (OR-72)
				p["autoColor"] = jsonBytes(c)
			}
			out = append(out, p)
		}
		return contract.ProjectListReply{Projects: recsOf(out)}, nil
	})
	op("project_context", func(q *Request, r *contract.ProjectContextRequest) (contract.ProjectContextReply, error) {
		p, err := projectContext(q, r.ProjectId)
		if err != nil {
			return contract.ProjectContextReply{}, err
		}
		if err := attachProjectSetup(q, r.ProjectId, p); err != nil {
			return contract.ProjectContextReply{}, err
		}
		source, err := recordedProjectSource(q, r.ProjectId, p)
		if err != nil {
			return contract.ProjectContextReply{}, err
		}
		policy, err := optionalRetentionPolicy(q, r.ProjectId, recOf(p["settings"]))
		if err != nil {
			return contract.ProjectContextReply{}, err
		}
		res, err := optionalContextResources(q, r.ProjectId)
		if err != nil {
			return contract.ProjectContextReply{}, err
		}
		// Preserve the documented legacy top-level settings, using their exact
		// spelling. Open settings remain available in the authored bundle.
		fields := projectReplyFields(p, "agentSiteAccess", "artifact_locations", "artifact_rules", "capability", "cleanup",
			"color", "contextFiles", "contextSources", "description", "domain", "environments", "execution",
			"identity", "integration", "pattern", "recommendedMethod", "repos", "roles", "scripts",
			"setupStart", "subscriptions", "worktree")
		reply, err := replyAs[contract.ProjectContextReply](fields, nil)
		services, serviceErr := projectServiceReleases(recOf(p["settings"])["serviceReleases"])
		if serviceErr != nil {
			return contract.ProjectContextReply{}, serviceErr
		}
		reply.ServiceReleases = declaredServiceReleaseStatuses(r.ProjectId, services)
		canEdit := mayEditProject(q)
		reply.CanEdit, reply.RetentionPolicy, reply.RepositorySource, reply.Resources = &canEdit, policy, source, res
		return reply, err
	})
	op("catalogue", func(q *Request, r *contract.CatalogueRequest) (contract.CatalogueReply, error) {
		c, err := catalogue(q, r.ProjectId, r.Capability, string(valueOr(r.Mark)))
		return replyAs[contract.CatalogueReply](c, err)
	})
	op("recommendation_set", func(q *Request, r *contract.RecommendationSetRequest) (contract.RecommendationSetReply, error) {
		if _, scoped := r.Rest["capability"]; scoped {
			return contract.RecommendationSetReply{}, fail(400, "Use recommendation_set_scoped for a capability")
		}
		if err := validateRecommendationMethod(q, r.ProjectId, r.MethodId, nil); err != nil {
			return contract.RecommendationSetReply{}, err
		}
		rec := contract.RecommendationSetReply{Id: "recommendation:" + r.ProjectId, ProjectId: r.ProjectId, MethodId: r.MethodId, SelectedAt: nowMs(), Actor: actor(q, "operator")}
		if err := q.db().ProjectRecommendationSet(q.ctx(), db.ProjectRecommendationSetParams{ID: rec.Id, ProjectID: r.ProjectId, MethodID: r.MethodId, Actor: rec.Actor}); err != nil {
			return contract.RecommendationSetReply{}, err
		}
		return rec, nil
	})
	op("recommendation_set_scoped", func(q *Request, r *contract.RecommendationSetScopedRequest) (contract.RecommendationSetReply, error) {
		if strings.TrimSpace(r.Capability) == "" {
			return contract.RecommendationSetReply{}, fail(400, "capability must be nonempty")
		}
		if err := validateRecommendationMethod(q, r.ProjectId, r.MethodId, &r.Capability); err != nil {
			return contract.RecommendationSetReply{}, err
		}
		rec := contract.RecommendationSetReply{Id: "recommendation:" + r.ProjectId + ":" + r.Capability, ProjectId: r.ProjectId, MethodId: r.MethodId, SelectedAt: nowMs(), Actor: actor(q, "operator")}
		return saveCapabilityRecommendation(q, rec, r.Capability)
	})
	op("recommendation_changes", recommendationChanges)
	op("question_ask", signedQuestion(func(q *Request, r *contract.QuestionAskRequest) (contract.QuestionAskReply, error) {
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return contract.QuestionAskReply{}, err
		}
		if strings.TrimSpace(r.Text) == "" {
			return contract.QuestionAskReply{}, refuseEmptyQuestion(q, "question_ask", "", r.ProjectId, "")
		}
		if r.RequestId == "" || len([]rune(r.Text)) > 2000 {
			return contract.QuestionAskReply{}, fail(400, "Expected question text and requestId")
		}
		options, err := questionOptions(r.Options)
		if err != nil {
			return contract.QuestionAskReply{}, err
		}
		if r.OwnerAction != nil && (r.Choice != nil || r.Options != nil || r.Blocker != nil || r.AddressedTo != nil || isTrue(r.TaskLaunch)) {
			return contract.QuestionAskReply{}, fail(400, "Omit choice, options, blocker, addressedTo and taskLaunch for an owner action")
		}
		if r.Choice != nil && r.Options != nil {
			return contract.QuestionAskReply{}, fail(400, "Use options or choice.options")
		}
		if r.Choice != nil && deref(r.AddressedTo) == "" {
			r.AddressedTo = nil
		}
		if r.ResumePlacement != nil && (deref(r.Blocker) != "technical" || isTrue(r.TaskLaunch)) {
			return contract.QuestionAskReply{}, fail(400, "Resume placement requires a technical blocker")
		}
		if r.DesignRepair != nil && (deref(r.Blocker) != "technical" || r.ResumePlacement != nil ||
			r.Choice != nil || len(r.Options) != 0 || isTrue(r.TaskLaunch) || len(r.DesignRepair.ArtifactIds) == 0) {
			return contract.QuestionAskReply{}, fail(400, "A design repair requires a technical blocker and retained artifact IDs")
		}
		if r.Wait != nil {
			if r.Blocker == nil {
				return contract.QuestionAskReply{}, fail(400, "Wait facts require a blocker")
			}
			if err := checkWaitFacts(r.Wait); err != nil {
				return contract.QuestionAskReply{}, err
			}
		}
		taskLaunch := isTrue(r.TaskLaunch)
		fplanRound := isTrue(r.FplanRound)
		if (r.FplanAgreement != nil) != fplanRound {
			return contract.QuestionAskReply{}, fail(400, "An agreement round requires its complete proposed agreement")
		}
		if fplanRound && r.FplanAgreement.RoundId != "" {
			return contract.QuestionAskReply{}, fail(400, "Leave roundId empty when proposing the agreement")
		}
		if fplanRound && (r.TaskId == nil || r.OwnerAction != nil || r.Blocker != nil || taskLaunch) {
			return contract.QuestionAskReply{}, fail(400, "Use the fplan anchor taskId for an agreement round")
		}
		if taskLaunch && (r.Choice != nil || deref(r.Blocker) == "product") {
			return contract.QuestionAskReply{}, fail(400, "A task launch question cannot also be a product decision")
		}
		eid, fromExecution := strings.CutPrefix(q.agent, "execution:")
		taskID := r.TaskId
		var link db.TaskExecutionLinkRow
		if r.Blocker != nil || r.OwnerAction != nil {
			unbound := "A blocker requires a task-bound execution. Continue in the task's worker execution or report the blocker through the authorized task or project handoff. Changing taskId cannot bind this execution."
			mismatch := "The blocker taskId must match the asking execution's task. Omit taskId to use the asking execution's task."
			if r.OwnerAction != nil {
				unbound = "An owner action requires a task-bound execution"
				mismatch = "The owner action taskId must match the asking execution's task. Omit taskId to use the asking execution's task."
			}
			if r.Choice != nil || r.AddressedTo != nil {
				return contract.QuestionAskReply{}, fail(400, "Omit choice and addressedTo for a blocker")
			}
			if !fromExecution {
				return contract.QuestionAskReply{}, fail(400, unbound)
			}
			link, err = q.db().TaskExecutionLink(q.ctx(), eid)
			if err != nil {
				return contract.QuestionAskReply{}, err
			}
			if deref(link.TaskID) == "" || deref(link.SessionID) == "" {
				return contract.QuestionAskReply{}, fail(400, unbound)
			}
			if taskID != nil && *taskID != *link.TaskID {
				return contract.QuestionAskReply{}, fail(400, mismatch)
			}
			taskID = link.TaskID
		}
		if r.DesignRepair != nil && r.DesignRepair.QuestionId != nil {
			row, err := q.db().TaskQuestion(q.ctx(), *r.DesignRepair.QuestionId)
			if err != nil {
				return contract.QuestionAskReply{}, err
			}
			if deref(row.ProjectID) != r.ProjectId || deref(row.TaskID) != deref(taskID) ||
				jsonPathString(row.Data, "designRepair.designer") == "" {
				return contract.QuestionAskReply{}, errNotFound
			}
			ids := make([]any, 0, len(r.DesignRepair.ArtifactIds))
			for _, id := range r.DesignRepair.ArtifactIds {
				ids = append(ids, id)
			}
			if _, err := answerQuestion(q, row.ID, r.Text, q.agent, ids); err != nil {
				return contract.QuestionAskReply{}, err
			}
			answered, err := q.db().TaskQuestion(q.ctx(), row.ID)
			return projectQuestionOf(answered), err
		}
		replay := func(row db.Question) (contract.QuestionAskReply, error) {
			d := projectQuestionOf(row)
			var data struct {
				productChoiceData
				Blocker           string                       `json:"blocker"`
				TaskLaunch        bool                         `json:"taskLaunch"`
				OwnerActionReason string                       `json:"ownerActionReason"`
				ResumePlacement   contract.TaskResumePlacement `json:"resumePlacement"`
				DesignRepair      *designRepair                `json:"designRepair"`
				Wait              *contract.WaitFacts          `json:"wait"`
			}
			_ = json.Unmarshal(row.Data, &data)
			originalText := d.Text
			if d.OwnerAction != nil {
				originalText = data.OwnerActionReason
			}
			if (data.DesignRepair != nil) != (r.DesignRepair != nil) {
				return contract.QuestionAskReply{}, fail(409, "Question identity conflict")
			}
			if data.DesignRepair != nil {
				if !slices.Equal(data.DesignRepair.Previous, r.DesignRepair.ArtifactIds) {
					return contract.QuestionAskReply{}, fail(409, "Question identity conflict")
				}
				originalText = strings.TrimSuffix(originalText, data.DesignRepair.fallback())
			}
			if originalText != r.Text || !reflect.DeepEqual(data.Wait, r.Wait) || !reflect.DeepEqual(d.FplanAgreement, r.FplanAgreement) || !reflect.DeepEqual(d.OwnerAction, r.OwnerAction) || !reflect.DeepEqual(data.Choice, r.Choice) ||
				data.Blocker != deref(r.Blocker) || data.TaskLaunch != taskLaunch || data.ResumePlacement != valueOr(r.ResumePlacement) ||
				r.Choice == nil && r.OwnerAction == nil && !slices.Equal(d.Options, r.Options) ||
				r.AddressedTo != nil && strings.HasPrefix(row.Class, "owner_") && strings.ToLower(*r.AddressedTo) != deref(row.AddressedTo) ||
				taskID != nil && *taskID != deref(row.TaskID) {
				return contract.QuestionAskReply{}, fail(409, "Question identity conflict")
			}
			d.Hint = samePicturesHint(data.SamePicturesAs, productChoiceHint(r))
			return d, nil
		}
		found, err := q.db().ProjectsDecisionByRequest(q.ctx(), db.ProjectsDecisionByRequestParams{ProjectID: r.ProjectId, RequestID: r.RequestId})
		if err != nil {
			return contract.QuestionAskReply{}, err
		}
		if len(found) > 0 {
			return replay(found[0])
		}
		v := contract.QuestionAskReply{Hint: productChoiceHint(r), Id: newID(), ProjectId: r.ProjectId, RequestId: r.RequestId, Text: r.Text, State: "waiting", CreatedAt: nowMs(), Actor: actor(q, "operator")}
		if r.ResumePlacement != nil {
			if err := retainEnvironmentBlocker(q, eid, deref(taskID), r.ProjectId, string(*r.ResumePlacement), r.Text); err != nil {
				return v, err
			}
		}
		at := time.UnixMilli(v.CreatedAt).UTC()
		ask := questionAsk{ID: v.Id, Kind: "operator_decision", Text: r.Text, ProjectID: r.ProjectId, AskedBy: &v.Actor, RequestID: &v.RequestId, AskedAt: &at, Options: options, TaskLaunch: taskLaunch}
		if r.Blocker != nil || r.OwnerAction != nil {
			ask.TaskID, ask.SessionID, ask.ExecutionID, ask.AskedBy = *taskID, link.SessionID, &eid, &q.agent
		} else if fromExecution {
			ex, err := getExecution(q, eid)
			if err != nil {
				return contract.QuestionAskReply{}, err
			}
			s, err := sessionByID(q, ex.SessionID)
			if err != nil {
				return contract.QuestionAskReply{}, err
			}
			ask.TaskID, ask.SessionID, ask.ExecutionID, ask.AskedBy = firstString(s.TaskID, ex.TaskID), &s.ID, &ex.ID, &q.agent
		}
		// PM and Hub rounds may be created from a conversation outside the anchor.
		var amendmentVersion int32
		if fplanRound {
			amendmentVersion, err = prepareFplanRound(q, r)
			if err != nil {
				return v, err
			}
			ask.TaskID = *taskID
		}
		var holder string
		if r.OwnerAction != nil {
			holder, err = configureOwnerQuestionAction(q, *r.OwnerAction, &ask)
		} else if r.Blocker != nil {
			holder, err = configureTaskBlocker(q, *r.Blocker, &ask)
		} else {
			choiceArgs := r
			if fplanRound && r.Choice == nil {
				args := *r
				args.TaskId = nil // the agreement anchor was checked above
				choiceArgs = &args
			}
			holder, err = configureProductChoice(q, choiceArgs, &ask, amendmentVersion > 0)
		}
		if err != nil {
			return v, err
		}
		if r.ResumePlacement != nil {
			data := recOf(ask.Data)
			data["resumePlacement"] = jsonBytes(*r.ResumePlacement)
			ask.Data = jsonBytes(data)
		}
		if r.Wait != nil {
			data := recOf(ask.Data)
			data["wait"] = jsonBytes(r.Wait)
			ask.Data = jsonBytes(data)
		}
		if fplanRound {
			data := recOf(ask.Data)
			data["fplanAgreement"] = jsonBytes(r.FplanAgreement)
			if amendmentVersion > 0 {
				data[fplanAmendmentVersion] = jsonBytes(amendmentVersion)
			}
			ask.Data = jsonBytes(data)
		}
		v.Hint = samePicturesHint(jsonPathString(ask.Data, "samePicturesAs"), v.Hint)
		var existing db.Question
		if amendmentVersion == 0 {
			existing, err = reusableTaskDecision(q, ask, false)
			if err != nil {
				return v, err
			}
		}
		if taskLaunch {
			if err := checkTaskLaunchQuestion(q, ask.TaskID, ask.ProjectID); err != nil {
				return v, err
			}
		}
		if existing.ID != "" {
			if existing.Kind == db.QuestionKindOperatorDecision && deref(existing.RequestID) == r.RequestId && deref(existing.ProjectID) == r.ProjectId {
				return replay(existing)
			}
			if r.Wait != nil && existing.State == db.QuestionStateOpen { // the question stays as asked
				if err := stateTaskWait(q, eid, r.RequestId, existing.ID, r.Wait); err != nil {
					return v, err
				}
			}
			v = projectQuestionOf(existing)
			v.Reused, v.Code = ptr(true), existing.Code
			return v, nil
		}
		var repair designRepair
		if r.DesignRepair != nil {
			repair, err = planDesignRepair(q, &ask, r.DesignRepair.ArtifactIds)
			if err != nil {
				return v, err
			}
			if repair.Designer != "" {
				err = withSavepoint(q, func(sub *Request) error { return sendDesignRepair(sub, ask, repair) })
				if err != nil {
					var refusal *HTTPError
					if !errors.As(err, &refusal) || refusal.Code >= 500 {
						return v, err
					}
					repair.Designer = ""
					repair.Reason = "The original designer's conversation refused the ordinary repair message."
				}
			}
			data := recOf(ask.Data)
			data["designRepair"] = jsonBytes(repair)
			ask.Data = jsonBytes(data)
			ask.Text += repair.fallback()
		}
		if _, err = askQuestionAs(q, ask); err != nil {
			return v, err
		}
		v.Text, v.Options, v.OwnerAction = ask.Text, tgChoices(ask.Options), r.OwnerAction
		if holder != "" && ask.AddressedTo == nil {
			if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: holder, ID: ask.ID}); err != nil {
				return v, err
			}
		}
		row, err := q.db().TaskQuestion(q.ctx(), ask.ID)
		if err != nil {
			return v, err
		}
		v.Code, v.Choice, v.AddressedTo, v.Class, v.FplanAgreement = row.Code, r.Choice, row.AddressedTo, strPtr(row.Class), r.FplanAgreement
		return v, nil
	}))
	op("question_answer", func(q *Request, r *contract.QuestionAnswerRequest) (contract.QuestionAnswerReply, error) {
		rec, err := submitQuestionAnswer(q, r.QuestionId, r.Answer, questionSubmission{r.QuestionVersion, r.ReworkNote, r.ArtifactIds})
		if err != nil {
			return nil, err
		}
		record := recOf(rec)
		id := rawText(record["id"])
		rows, err := q.db().ProjectsQuestionByID(q.ctx(), id)
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			v := projectQuestionOf(rows[0])
			err := signQuestions(q, &v)
			return recOf(v), err
		}
		if x, err := findQuestion(q, "", id); x != nil || err != nil {
			return replyAs[contract.QuestionAnswerReply](x, err)
		}
		return contract.QuestionAnswerReply{"id": record["id"], "state": record["state"], "answer": record["answer"]}, nil
	})
	op("question_history", func(q *Request, r *contract.QuestionHistoryRequest) (contract.QuestionHistoryReply, error) {
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return contract.QuestionHistoryReply{}, err
		}
		qs, err := q.db().ProjectsQuestionHistory(q.ctx(), r.ProjectId)
		if err != nil {
			return contract.QuestionHistoryReply{}, err
		}
		out := contract.QuestionHistoryReply{Questions: make([]contract.ProjectQuestion, len(qs))}
		signed := make([]*contract.ProjectQuestion, len(qs))
		for i, x := range qs {
			out.Questions[i] = projectQuestionOf(x)
			signed[i] = &out.Questions[i]
		}
		return out, signQuestions(q, signed...)
	})
	op("pipeline_get", func(q *Request, r *contract.PipelineGetRequest) (contract.PipelineGetReply, error) {
		args := recOf(q.body)
		if (args["runId"] == nil) == (args["requestId"] == nil) {
			return contract.PipelineGetReply{}, fail(400, "Expected exactly one of runId or requestId")
		}
		id, err := pipelineReadID(q, r)
		if err != nil {
			return contract.PipelineGetReply{}, err
		}
		run, err := pipelineRun(q, id)
		if err != nil {
			return contract.PipelineGetReply{}, err
		}
		if q.caller != nil {
			// An app reads only the runs it started.
			var by pipelineRequester
			lenientDecode(run["requestedBy"], &by)
			if by.Kind != "app" || by.App != q.caller.ID {
				return contract.PipelineGetReply{}, fail(404, "Unknown run")
			}
		}
		if p := deref(r.ProjectId); p != "" {
			if own, _ := jsonString(run["projectId"]); own != p {
				return contract.PipelineGetReply{}, fail(403, "Pipeline belongs to another project")
			}
		}
		reply, err := asT[contract.PipelineGetReply](run)
		if err != nil {
			return contract.PipelineGetReply{}, err
		}
		reply.Outcome, err = pipelineOutcome(q, reply.Id, string(reply.State), deref(reply.SelectionSource), reply.CanonicalResult)
		return reply, err
	})
	op("pipeline_history", pipelineHistory)
	addProjectOps("project_detail", "project_resources", "project_resource_items", "project_list", "project_context", "catalogue",
		"recommendation_set", "recommendation_set_scoped", "question_ask", "question_answer", "question_history", "pipeline_get", "pipeline_history",
		"pipeline_run", "direct_search", "connections_key_request", "access_grants", "access_grant_ask",
		"project_apps", "project_app_ask", "project_app_key_take", "apps_edge_status", "apps_edge_setup")
	longRoute("POST /api/project-tools", func(q *Request) (any, error) { return q.app.mcp(q, "fleet-projects", projectOps) })
}

func pipelineHistory(q *Request, r *contract.PipelineHistoryRequest) (contract.PipelineHistoryReply, error) {
	var afterSeq int64
	if r.Cursor != nil {
		var err error
		afterSeq, err = strconv.ParseInt(*r.Cursor, 10, 64)
		if err != nil || afterSeq <= 0 || strconv.FormatInt(afterSeq, 10) != *r.Cursor {
			return contract.PipelineHistoryReply{}, fail(400, "Invalid pipeline history cursor")
		}
	}
	limit := int64(25)
	if r.Limit != nil {
		limit = *r.Limit
	}
	if limit < 1 || limit > 100 {
		return contract.PipelineHistoryReply{}, fail(400, "Pipeline history limit must be between 1 and 100")
	}
	if _, err := projectContext(q, r.ProjectId); err != nil {
		return contract.PipelineHistoryReply{}, err
	}
	rows, err := q.db().ProjectsPipelineRunPage(q.ctx(), db.ProjectsPipelineRunPageParams{
		ProjectID: r.ProjectId, AfterSeq: afterSeq, PageSize: int32(limit + 1),
	})
	if err != nil {
		return contract.PipelineHistoryReply{}, err
	}

	out := contract.PipelineHistoryReply{Runs: []contract.PipelineRunReply{}}
	remaining := maxPipelineReplyBytes
	for _, row := range rows {
		if int64(len(out.Runs)) == limit {
			break
		}
		run, err := replyAs[contract.PipelineRunReply](pipelineRun(q, row.ID))
		if err != nil {
			return contract.PipelineHistoryReply{}, err
		}
		run, size, err := boundPipelineReply(run)
		if err != nil {
			return contract.PipelineHistoryReply{}, err
		}
		// Count each item's MCP envelope. The reserved frame space also covers
		// the page wrapper and cursor.
		if size > remaining {
			break
		}
		remaining -= size
		out.Runs = append(out.Runs, run)
		afterSeq = row.Seq
	}
	if len(out.Runs) < len(rows) {
		out.NextCursor = ptr(strconv.FormatInt(afterSeq, 10))
	}
	return out, nil
}

// pipelineReadID resolves the recovery selector in the operation's read snapshot.
func pipelineReadID(q *Request, r *contract.PipelineGetRequest) (string, error) {
	if r.RequestId == nil {
		id := deref(r.RunId)
		if id == "" || len(id) > 200 {
			return "", fail(400, "Expected runId")
		}
		return id, nil
	}
	project, request := deref(r.ProjectId), *r.RequestId
	if project == "" || strings.TrimSpace(project) != project || request == "" || len(request) > 200 || strings.ContainsRune(project+request, 0) {
		return "", fail(400, "Expected exact projectId and requestId")
	}
	if q.person == nil || q.person.Email == "" || q.caller != nil && q.caller.ID == "" {
		return "", fail(403, "Person required for pipeline_get")
	}
	ids, err := q.db().PipelineRunIDsForRecovery(q.ctx(), db.PipelineRunIDsForRecoveryParams{
		ProjectID: project, RequestID: request, RequestedBy: jsonBytes(requester(q)),
	})
	if err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", fail(404, "Unknown pipeline run")
	case 1:
		return ids[0], nil
	default:
		return "", fail(409, "Ambiguous pipeline request")
	}
}

// pipelineRun: a pipeline run as its readers get it (planRead).
func pipelineRun(q *Request, id string) (recordRest, error) {
	run, err := getRun(q, id)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fail(404, "Unknown pipeline run")
	}
	return run.planRead(q)
}

// mcp: an MCP tools server (mcpserve) over an operation table: tools/list publishes its advertised operations, tools/call
// runs one through runOp.
func (a *App) mcp(q *Request, server string, ops map[string]registeredOp) (any, error) {
	names := []string{}
	for n := range ops {
		if resourceOperationAdvertised(n) {
			names = append(names, n)
		}
	}
	out, err := mcpserve.Server{Name: server, Tools: names, Call: func(name string, args json.RawMessage) (any, error) {
		if isResourceRead(name) && !resourceReadsEnabled {
			return nil, fail(503, "Prepared project reads disabled")
		}
		if _, ok := ops[name]; !ok {
			return nil, fail(400, "Unknown tool")
		}
		if err := refuseUnknownFields(name, args); err != nil {
			return nil, err
		}
		return a.runOp(q, name, args, nil)
	}}.Handle(q.body)
	if errors.Is(err, mcpserve.ErrUnknownMethod) {
		return nil, fail(400, "Unknown tool")
	}
	return out, err
}

// artifactLocations: a project's artifact_locations; the default list when it names none.
func artifactLocations(a *App, projectID *string) []string {
	q := backgroundRequest(context.Background(), a, nil)
	if projectID != nil {
		if l := jsonStrings(projectSettingsOf(q, *projectID)["artifact_locations"]); len(l) > 0 {
			return l
		}
	}
	return defaultLocations
}

// Small project and agent lookups shared across domains.

// agentReady: agent.ready(command) in the poll's ready filter (a steer of a finished execution waits forever).
func agentReady(q *Request, kind, executionID string) (bool, error) {
	if kind != "steer" {
		return true, nil
	}
	e, err := getExecution(q, executionID)
	return err == nil && !e.terminal(), err
}

// Retention observations can fail independently of the saved definition.
func optionalRetentionPolicy(q *Request, projectID string, settings rawObject) ([]contract.ProjectRetentionObservation, error) {
	if len(rulesFromSettings(settings)) == 0 {
		return nil, nil
	}
	if err := exec(q, "SAVEPOINT project_context_retention"); err != nil {
		return nil, err
	}
	policy, err := projectRetentionPolicy(q, projectID, settings)
	if err != nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT project_context_retention"); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		errtrack.Capture(err, map[string]string{"op": "project_context", "block": "retention"})
		policy = nil
	}
	return policy, exec(q, "RELEASE SAVEPOINT project_context_retention")
}

// The legacy resource summary is optional. Isolate its history query so that a
// resource failure leaves the configuration and readiness snapshot readable.
func optionalContextResources(q *Request, projectID string) (*contract.ResourceSummary, error) {
	if err := exec(q, "SAVEPOINT project_context_resources"); err != nil {
		return nil, err
	}
	res, err := projectResources(q, projectID)
	if err != nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT project_context_resources"); rollbackErr != nil {
			return nil, errors.Join(err, rollbackErr)
		}
		errtrack.Capture(err, map[string]string{"op": "project_context", "block": "resources"})
		return nil, exec(q, "RELEASE SAVEPOINT project_context_resources")
	}
	return &res, exec(q, "RELEASE SAVEPOINT project_context_resources")
}

// projectSettingsByID: project_context(projectId).settings with effective roles (role_defaults.go); error when unknown.
func projectSettingsByID(q *Request, id string) (rawObject, error) {
	p, err := projectContext(q, id)
	if err != nil {
		return nil, err
	}
	return withResolvedRoles(q, agentView[projectSettingsView](p).Settings), nil
}

// gitNetworkOf: whether the session's agent may use the network for git (its profile, else a project role with repos).
func gitNetworkOf(q *Request, s any) bool {
	sv := agentView[struct {
		AgentConfig     json.RawMessage `json:"agentConfig"`
		ProjectID       json.RawMessage `json:"projectId"`
		Role            json.RawMessage `json:"role"`
		ProjectSettings json.RawMessage `json:"projectSettings"`
	}](s)
	if v, ok := jsonBool(pipelineRuleOf(sv.AgentConfig)["gitNetwork"]); ok {
		return v
	}
	p, _ := jsonString(sv.ProjectID)
	role, _ := jsonString(sv.Role)
	if p == "" || (role != "pm" && role != "reviewer" && role != "worker") {
		return false
	}
	if st := pipelineRuleOf(sv.ProjectSettings); st != nil {
		return len(jsonList(st["repos"])) > 0
	}
	st, err := projectSettingsByID(q, p)
	return err == nil && len(jsonList(st["repos"])) > 0
}

// catalogueHead: the catalogue definition's head (one definition, config/catalogue.json as its seed).
func catalogueHead(q *Request) (rawObject, error) {
	raw, ok, err := headText(q, "catalogue", "catalogue")
	if err != nil || !ok {
		if err == nil {
			err = fail(404, "No catalogue")
		}
		return nil, err
	}
	// Numbers keep their text (json.Number); keys sorted at every level, as openObject.
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var c rawObject
	if dec.Decode(&v) != nil || json.Unmarshal(jsonBytes(v), &c) != nil || c == nil {
		return nil, fail(500, "Invalid catalogue definition")
	}
	return c, nil
}

// projectQuestionOf: a project question (queries/projects.sql) as the contract writes it: open is waiting; the answer,
// its time and its author only once answered.
func projectQuestionOf(x db.Question) contract.ProjectQuestion {
	ms := func(t time.Time) int64 { return int64(math.Round(float64(t.UnixMicro()) / 1000)) }
	v := contract.ProjectQuestion{Id: x.ID, Class: strPtr(x.Class), ProjectId: deref(x.ProjectID), RequestId: deref(x.RequestID), Text: x.Text, State: string(x.State),
		CreatedAt: ms(x.AskedAt), Actor: deref(x.AskedBy), AddressedTo: x.AddressedTo, Options: tgChoices(x.Options), OwnerAction: ownerActionOf(x.Options)}
	var data productChoiceData
	if json.Unmarshal(x.Data, &data) == nil && data.Choice != nil {
		v.Code, v.Choice = x.Code, data.Choice
	}
	if agreement, ok := jsonAs[contract.FplanAgreement](recOf(x.Data)["fplanAgreement"]); ok {
		v.FplanAgreement, v.Code = &agreement, x.Code
	}
	if x.AddressedTo != nil || jsonPathString(x.Data, "blocker") != "" {
		v.Code = x.Code
	}
	if x.State == db.QuestionStateOpen {
		v.State = "waiting"
		v.QuestionVersion = ptr(questionVersion(x.ID, x.UpdatedAt))
	}
	if x.State == db.QuestionStateAnswered {
		v.Answer, v.AnsweredBy = x.Answer, x.AnsweredBy
		if x.AnsweredAt != nil {
			v.AnsweredAt = ptr(ms(*x.AnsweredAt))
		}
	}
	return v
}

// Startup exposure is independent of processor scheduling; source capture has no flag.
var resourceReadsEnabled = os.Getenv("FLEET_RESOURCE_READS") == "on"

func isResourceRead(name string) bool {
	return name == "project_detail" || name == "project_resources" || name == "project_resource_items"
}
func resourceOperationAdvertised(name string) bool {
	return !isResourceRead(name) || resourceReadsEnabled
}

// resourceGate: the prepared project reads' gate, before the body is decoded (opGates): reads off 503, no projectId 400,
// an unknown or retired project 404. The grant is the declared project:projectId rule.
func resourceGate(q *Request) error {
	if !resourceReadsEnabled {
		return fail(503, "Prepared project reads disabled")
	}
	id := jsonPathString(q.body, "projectId")
	if strings.TrimSpace(id) == "" {
		return fail(400, "Expected projectId")
	}
	exists, err := q.db().ProjectsLiveDefinition(q.ctx(), id)
	if err != nil {
		return err
	}
	if !exists {
		return fail(404, "Unknown project")
	}
	return nil
}

// An editor may inspect the recorded repository snapshot for the same project head and write fence.
func recordedProjectSource(q *Request, id string, context rawObject) (*string, error) {
	if !mayEditProject(q) || rawText(context["sourceState"]) != string(contract.DefinitionStateRepositoryChanged) {
		return nil, nil
	}
	return q.db().DefRepoContent(q.ctx(), db.DefRepoContentParams{Kind: "project", ID: id})
}

func projectReplyFields(context rawObject, legacySettings ...string) rawObject {
	fields := rawObject{}
	for _, key := range append([]string{"id", "name", "content", "settings", "unknownKeys", "context", "revision",
		"contentSha", "repoSha", "sourceState", "initialAccess", "siteAccess", "setup", "defaultRoles"}, legacySettings...) {
		if value, ok := context[key]; ok {
			fields[key] = value
		}
	}
	return fields
}

func projectDetail(q *Request, r *contract.ProjectDetailRequest) (contract.ProjectDetailReply, error) {
	p, err := projectContext(q, r.ProjectId)
	if err != nil {
		return contract.ProjectDetailReply{}, err
	}
	if err := attachProjectSetup(q, r.ProjectId, p); err != nil {
		return contract.ProjectDetailReply{}, err
	}
	source, err := recordedProjectSource(q, r.ProjectId, p)
	if err != nil {
		return contract.ProjectDetailReply{}, err
	}
	reply, err := asT[contract.ProjectDetailReply](projectReplyFields(p))
	reply.RepositorySource = source
	return reply, err
}
func projectPreparedResources(q *Request, r *contract.ProjectResourcesRequest) (contract.ProjectResourcesReply, error) {
	s, err := resourceReadPrepared(q, r.ProjectId)
	if err != nil {
		return nil, err
	}
	progress := resourcePublicProgress(s)
	if !s.Ready {
		resourceTraceResponse(q, r.ProjectId, "", "preparing")
		return jsonBytes(contract.ResourcePreparingReply{Kind: "preparing", Version: json.RawMessage("null"), ProjectId: r.ProjectId, Progress: progress}), nil
	}
	version := s.Epoch + ":" + s.Revision
	if r.KnownVersion != nil && *r.KnownVersion == version {
		resourceTraceResponse(q, r.ProjectId, version, "unchanged")
		return jsonBytes(contract.ResourceUnchangedReply{Kind: "unchanged", ProjectId: r.ProjectId, Version: version, Progress: progress}), nil
	}
	resourceTraceResponse(q, r.ProjectId, version, "ready")
	return jsonBytes(contract.ResourceReadyReply{Kind: "ready", ProjectId: r.ProjectId, Version: version, Header: s.Header, Progress: progress}), nil
}
func projectPreparedItems(q *Request, r *contract.ProjectResourceItemsRequest) (contract.ProjectResourceItemsReply, error) {
	if err := hostKeys(q.body, reflect.TypeOf(*r)); err != nil {
		return nil, err
	}
	return resourceReadItems(q, r)
}

// recommendationChanges: the recommendations projects selected in the last days (default 7, at most 90), newest first,
// with the method's name and the Lab experiment it came from as the catalogue head names them (Library idle, J3).
func validateRecommendationMethod(q *Request, projectID, methodID string, capability *string) error {
	c, err := catalogueBase(q, projectID)
	if err != nil {
		return err
	}
	var method *labMethod
	for _, raw := range agentView[labCatalogueView](c).Methods {
		var entry labMethod
		if json.Unmarshal(raw, &entry) != nil || entry.ID != methodID || (capability != nil && entry.Capability != *capability) {
			continue
		}
		if method != nil {
			return fail(400, "Method unavailable or ambiguous")
		}
		method = &entry
	}
	if method == nil {
		return fail(400, "Method unavailable or ambiguous")
	}
	if strings.TrimSpace(method.Capability) == "" && strings.TrimSpace(method.Pipeline) == "" {
		return fail(400, "Method must declare a capability or a runnable pipeline")
	}
	return nil
}

func recommendationChanges(q *Request, r *contract.RecommendationChangesRequest) (contract.RecommendationChangesReply, error) {
	days := int64(7)
	if r.Days != nil {
		days = *r.Days
	}
	if days < 1 || days > 90 {
		return contract.RecommendationChangesReply{}, fail(400, "days must be 1 to 90")
	}
	rows, err := q.db().RecommendationChanges(q.ctx(), int32(days))
	if err != nil {
		return contract.RecommendationChangesReply{}, err
	}
	methods := map[string][]labMethod{}
	if len(rows) > 0 {
		c, err := catalogueHead(q)
		if err != nil {
			return contract.RecommendationChangesReply{}, err
		}
		for _, m := range agentView[struct {
			Methods []labMethod `json:"methods"`
		}](c).Methods {
			methods[m.ID] = append(methods[m.ID], m)
		}
	}
	out := contract.RecommendationChangesReply{Changes: []contract.RecommendationChange{}}
	for _, x := range rows {
		if q.person != nil && !mayAccessProjectID(q.person, x.ProjectID) {
			continue
		}
		c := contract.RecommendationChange{ProjectId: x.ProjectID, MethodId: x.MethodID, SelectedAt: x.SelectedAtMs, Actor: x.Actor}
		var matched *labMethod
		for _, m := range methods[x.MethodID] {
			if m.Scope != "shared" && m.Scope != x.ProjectID {
				continue
			}
			capability := m.Capability
			if strings.TrimSpace(capability) == "" {
				capability = ""
			}
			if x.Scoped && capability != x.Capability {
				continue
			}
			if matched != nil {
				matched = nil
				break
			}
			matched = &m
		}
		if matched != nil {
			c.MethodName = &matched.Name
			if matched.SourceExperiment != "" {
				c.SourceExperiment = &matched.SourceExperiment
			}
		}
		out.Changes = append(out.Changes, c)
	}
	return out, nil
}
