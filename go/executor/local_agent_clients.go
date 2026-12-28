// The local agent lifecycle over each client's own user-level settings (docs/contracts/external-agents.md#7-full-client-lifecycle).
// Ownership is explicit: an entry is this token's when it runs `fleet-executor mcp connection <name>` with this token's
// file. Every other entry, one of the same name included, is never written, removed or approved.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"fleet/obs"
)

// clientEntry: one MCP server of a client's settings; raw keeps every key of a JSON entry.
type clientEntry struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	Env      map[string]string `json:"env"`
	Disabled bool              `json:"disabled"`
	raw      map[string]any
}

func (a *localAgentRun) owns(name string, e clientEntry) bool {
	return strings.HasSuffix(e.Command, "fleet-executor") && len(e.Args) >= 3 && e.Args[0] == "mcp" && e.Args[1] == "connection" &&
		e.Args[2] == name && e.Env["FLEET_TOKEN_FILE"] == a.file
}

func (a *localAgentRun) current(name string, e clientEntry) bool {
	return e.Command == a.exe && len(e.Args) == 3 && e.Env["FLEET_GATEWAY_URL"] == a.gateway
}

// clientFile: one settings file or CLI store of a client and its servers. Antigravity has two: the CLI's, and the older
// one, used only when it exists.
type clientFile struct {
	path    string
	servers map[string]clientEntry
}

func (a *localAgentRun) codexConfig() string {
	return filepath.Join(envOr("CODEX_HOME", filepath.Join(a.home, ".codex")), "config.toml")
}

func (a *localAgentRun) antigravitySettings() string {
	return filepath.Join(a.home, ".gemini", "antigravity-cli", "settings.json")
}

// jsonServers: the mcpServers of a JSON settings file; a missing or empty file has none, an unreadable one is an error.
func jsonServers(path string) (map[string]any, map[string]clientEntry, error) {
	doc := map[string]any{}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, nil, fmt.Errorf("%s is not JSON: %w", path, err)
		}
	}
	entries := map[string]clientEntry{}
	servers, _ := doc["mcpServers"].(map[string]any)
	for n, v := range servers {
		var e clientEntry
		raw, _ := json.Marshal(v)
		_ = json.Unmarshal(raw, &e) // another shape (a URL server) leaves Command empty: not ours
		e.raw, _ = v.(map[string]any)
		entries[n] = e
	}
	return doc, entries, nil
}

func (a *localAgentRun) read() ([]clientFile, error) {
	switch a.harness {
	case "claude":
		path := filepath.Join(envOr("CLAUDE_CONFIG_DIR", a.home), ".claude.json")
		_, servers, err := jsonServers(path)
		return []clientFile{{path, servers}}, err
	case "codex":
		b, err := obs.Command("codex", "mcp", "list", "--json").Output()
		if err != nil {
			return nil, fmt.Errorf("codex mcp list: %w", err)
		}
		var list []struct {
			Name      string      `json:"name"`
			Enabled   *bool       `json:"enabled"`
			Transport clientEntry `json:"transport"`
		}
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("codex mcp list: %w", err)
		}
		servers := map[string]clientEntry{}
		for _, s := range list {
			s.Transport.Disabled = s.Enabled != nil && !*s.Enabled
			servers[s.Name] = s.Transport
		}
		return []clientFile{{a.codexConfig(), servers}}, nil
	}
	var files []clientFile
	for i, dir := range []string{"config", "antigravity"} {
		path := filepath.Join(a.home, ".gemini", dir, "mcp_config.json")
		if i > 0 && !fileExists(path) {
			continue
		}
		_, servers, err := jsonServers(path)
		if err != nil {
			return nil, err
		}
		files = append(files, clientFile{path, servers})
	}
	return files, nil
}

// put registers name in f, or brings this token's drifted entry up to date, keeping the person's other keys.
func (a *localAgentRun) put(f clientFile, name string) error {
	old, exists := f.servers[name]
	env := maps.Clone(old.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, a.env())
	args := []string{"mcp", "connection", name}
	entry := maps.Clone(old.raw)
	if entry == nil {
		entry = map[string]any{}
	}
	entry["command"], entry["args"], entry["env"] = a.exe, args, env
	switch a.harness {
	case "antigravity":
		return a.editAntigravity(f.path, func(servers map[string]any) { servers[name] = entry })
	case "claude":
		entry["type"] = "stdio"
		add := func(v map[string]any) error {
			cfg, _ := json.Marshal(v)
			if b, err := obs.Command("claude", "mcp", "add-json", "-s", "user", name, string(cfg)).CombinedOutput(); err != nil {
				return fmt.Errorf("claude mcp add-json %s: %v: %s", name, err, bytes.TrimSpace(b))
			}
			return nil
		}
		if !exists {
			return add(entry)
		}
		if err := a.drop(f, name); err != nil {
			return err
		}
		err := add(entry)
		if err != nil {
			err = errors.Join(err, add(old.raw)) // a refused add never loses the server
		}
		return err
	}
	// `codex mcp add` over an entry resets its whole table (enabled, timeouts, tool approvals), so it only adds.
	if exists {
		return editCodexEntry(f.path, name, a.exe, a.gateway)
	}
	cmd := []string{"mcp", "add", name}
	for _, k := range []string{"FLEET_GATEWAY_URL", "FLEET_TOKEN_FILE"} {
		cmd = append(cmd, "--env", k+"="+env[k])
	}
	if b, err := obs.Command("codex", append(append(cmd, "--", a.exe), args...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("codex mcp add %s: %v: %s", name, err, bytes.TrimSpace(b))
	}
	return nil
}

func (a *localAgentRun) drop(f clientFile, name string) error {
	var cmd []string
	switch a.harness {
	case "antigravity":
		return a.editAntigravity(f.path, func(servers map[string]any) { delete(servers, name) })
	case "claude":
		cmd = []string{"claude", "mcp", "remove", "-s", "user", name}
	default:
		cmd = []string{"codex", "mcp", "remove", name}
	}
	if b, err := obs.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(cmd, " "), err, bytes.TrimSpace(b))
	}
	return nil
}

// editCodexEntry rewrites only the command, args and gateway URL lines of a server's tables, as `codex mcp add` wrote them.
func editCodexEntry(path, name, exe, gateway string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines, table, done := strings.Split(string(b), "\n"), "", 0
	for i, l := range lines {
		switch t := strings.TrimSpace(l); {
		case strings.HasPrefix(t, "["):
			table = t
		case table == "[mcp_servers."+name+"]" && strings.HasPrefix(t, "command ="):
			lines[i], done = "command = "+strconv.Quote(exe), done+1
		case table == "[mcp_servers."+name+"]" && strings.HasPrefix(t, "args ="):
			lines[i], done = `args = ["mcp", "connection", `+strconv.Quote(name)+`]`, done+1
		case table == "[mcp_servers."+name+".env]" && strings.HasPrefix(t, "FLEET_GATEWAY_URL ="):
			lines[i], done = "FLEET_GATEWAY_URL = "+strconv.Quote(gateway), done+1
		}
	}
	if done != 3 {
		return fmt.Errorf("%s: [mcp_servers.%s] is out of date and not in the form Codex writes: correct its command, args and FLEET_GATEWAY_URL by hand", path, name)
	}
	return writeSettings(path, []byte(strings.Join(lines, "\n")))
}

func (a *localAgentRun) editAntigravity(path string, edit func(map[string]any)) error {
	doc, _, err := jsonServers(path)
	if err != nil {
		return err
	}
	servers, _ := doc["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	edit(servers)
	doc["mcpServers"] = servers
	return writeJSONSettings(path, doc)
}

func writeJSONSettings(path string, doc any) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil && !fileExists(path+".before-fleet") {
		_ = os.WriteFile(path+".before-fleet", old, 0o600) // the file as it was before Fleet first wrote it
	}
	return writeSettings(path, append(b, '\n'))
}

// writeSettings replaces a file in one step, so an interrupted run leaves the old one. A symlinked file stays a link,
// an existing file keeps its mode.
func writeSettings(path string, b []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	mode := fs.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fleet-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err = errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// register brings the client's entries to names and answers the names now served by this token's enabled entry.
func (a *localAgentRun) register(names []string) ([]string, error) {
	files, err := a.read()
	if err != nil {
		return nil, err
	}
	refused, off := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		for n, e := range f.servers {
			off[n] = off[n] || e.Disabled && a.owns(n, e)
		}
	}
	for _, f := range files {
		for _, n := range names {
			e, exists := f.servers[n]
			switch {
			case exists && !a.owns(n, e):
				fmt.Fprintf(a.out, "%s: %s has a server of this name that this token does not own; left as it is. Rename or remove it, then run again\n", n, f.path)
				refused[n] = true
				continue
			case !exists && off[n]: // disabled in the client's other file: not added here either
				refused[n] = true
				continue
			case exists && e.Disabled:
				fmt.Fprintf(a.out, "%s: disabled by hand in %s; left as it is\n", n, f.path)
				refused[n] = true
				continue
			case exists && a.current(n, e):
				continue
			}
			if err := a.put(f, n); err != nil {
				return nil, err
			}
			fmt.Fprintf(a.out, "%s: registered in %s\n", n, a.harness)
		}
	}
	if err := a.remove(files, func(n string) bool { return !slices.Contains(names, n) }); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return refused[n] }), nil
}

// remove drops this token's enabled entries that pick names, and Antigravity's allow rules of names no file holds now.
func (a *localAgentRun) remove(files []clientFile, pick func(string) bool) error {
	removed, held := []string{}, map[string]bool{}
	for _, f := range files {
		for _, n := range slices.Sorted(maps.Keys(f.servers)) {
			e := f.servers[n]
			switch {
			case !a.owns(n, e) || !pick(n):
				held[n] = true
			case e.Disabled:
				held[n] = true
				fmt.Fprintf(a.out, "%s: disabled by hand in %s; kept, so that it stays disabled\n", n, f.path)
			default:
				if err := a.drop(f, n); err != nil {
					return err
				}
				removed = append(removed, n)
				fmt.Fprintf(a.out, "%s: removed from %s\n", n, a.harness)
			}
		}
	}
	if a.harness != "antigravity" {
		return nil
	}
	return antigravityAllow(a.antigravitySettings(), nil, slices.DeleteFunc(removed, func(n string) bool { return held[n] }))
}

// approve: a Fleet server's tools are approved as Fleet runs approve them. Only servers this token serves get it.
func (a *localAgentRun) approve(specs []any) error {
	switch a.harness {
	case "codex":
		return codexApprovals(a.codexConfig(), specs)
	case "antigravity":
		names := []string{}
		for _, s := range specs {
			names = append(names, typed[connectionSpec](s).Name)
		}
		return antigravityAllow(a.antigravitySettings(), names, nil)
	}
	return nil
}

// codexApprovals: Codex asks before every MCP tool call unless the tool is approved; a Fleet tool is approved as Fleet
// runs approve it (harness_codex.go), by tables appended to config.toml after `codex mcp add` wrote the server. A table
// that is there, whatever it says, stays.
func codexApprovals(path string, specs []any) error {
	if len(specs) == 0 {
		return nil
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var add strings.Builder
	for _, s := range specs {
		spec := typed[connectionSpec](s)
		for _, t := range spec.Tools {
			head := fmt.Sprintf("[mcp_servers.%s.tools.%s]", spec.Name, typed[connectionTool](t).Name)
			if !bytes.Contains(old, []byte(head)) {
				fmt.Fprintf(&add, "\n%s\napproval_mode = \"approve\"\n", head)
			}
		}
	}
	if add.Len() == 0 {
		return nil
	}
	return writeSettings(path, append(old, add.String()...))
}

// antigravityAllow: Antigravity asks before every MCP tool call, and its headless mode refuses one it cannot ask about;
// a Fleet server's tools are allowed by one permissions.allow rule mcp(<server>/*) per Fleet server in its CLI
// settings; the rule of a removed server goes with it. Every other key and rule stays (owner, 2026-11-26: only Fleet's servers).
func antigravityAllow(path string, names, removed []string) error {
	doc := map[string]json.RawMessage{}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("%s is not JSON: %w", path, err)
		}
	}
	perms := map[string]json.RawMessage{}
	if raw, ok := doc["permissions"]; ok {
		if err := json.Unmarshal(raw, &perms); err != nil {
			return fmt.Errorf("%s permissions: %w", path, err)
		}
	}
	var allow []string
	if raw, ok := perms["allow"]; ok {
		if err := json.Unmarshal(raw, &allow); err != nil {
			return fmt.Errorf("%s permissions.allow: %w", path, err)
		}
	}
	changed := false
	allow = slices.DeleteFunc(allow, func(r string) bool {
		gone := slices.ContainsFunc(removed, func(n string) bool { return r == "mcp("+n+"/*)" })
		changed = changed || gone
		return gone
	})
	for _, n := range names {
		if rule := "mcp(" + n + "/*)"; !slices.Contains(allow, rule) {
			allow, changed = append(allow, rule), true
		}
	}
	if !changed {
		return nil
	}
	perms["allow"], _ = json.Marshal(allow)
	doc["permissions"], _ = json.Marshal(perms)
	return writeJSONSettings(path, doc)
}

// uninstall removes this token's entries, their approvals and its file, with no gateway: it works after a revocation
// too. It does not revoke the token; that is Disconnect on System › Access.
func (a *localAgentRun) uninstall() error {
	files, err := a.read()
	if err != nil {
		return err
	}
	if err := a.remove(files, func(string) bool { return true }); err != nil {
		return err
	}
	if err := os.Remove(a.file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fmt.Fprintf(a.out, "%s: local Fleet entries and token file of %s are removed. The token is not revoked: press Disconnect on System › Access › Local agents.\n", a.harness, a.name)
	return nil
}

// doctor reports the four layers per connection and changes nothing: assignment (the token names it), configuration
// (the client's entry), operations (tools the gateway offers) and one real read. What it could not see reads unknown.
func (a *localAgentRun) doctor(ctx context.Context) error {
	specs, names, assigned := a.specs(ctx)
	files, err := a.read()
	if err != nil {
		return err
	}
	failed := 0
	if assigned != nil {
		failed++
		fmt.Fprintf(a.out, "assignment: failed: %v\n", assigned)
		for _, f := range files {
			for n, e := range f.servers {
				if a.owns(n, e) && !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
		slices.Sort(names)
	}
	byName := map[string]any{}
	for _, s := range specs {
		byName[typed[connectionSpec](s).Name] = s
	}
	for _, n := range names {
		var configuration []string
		for _, f := range files {
			state := "ok"
			switch e, exists := f.servers[n]; {
			case !exists:
				state = "missing"
			case !a.owns(n, e):
				state = "a server of this name that this token does not own"
			case e.Disabled:
				state = "disabled by hand"
			case !a.current(n, e):
				state = "out of date"
			}
			if state != "ok" && state != "disabled by hand" {
				failed++
			}
			configuration = append(configuration, state+" ("+f.path+")")
		}
		assignment, operations, call := "unknown", "unknown", "unknown"
		if s := byName[n]; s != nil {
			assignment, operations = "ok", fmt.Sprintf("%d tools", len(typed[connectionSpec](s).Tools))
			if tool := probeTool(s); tool == nil {
				call = "unknown (no read without arguments)"
			} else {
				outcome := connectionCall(n, tool, map[string]any{}).Outcome
				if outcome != "ok" {
					failed++
				}
				call = typed[connectionTool](tool).Name + " " + string(outcome)
			}
		}
		fmt.Fprintf(a.out, "%s: assignment %s; configuration %s; operations %s; call %s\n", n, assignment, strings.Join(configuration, ", "), operations, call)
	}
	fmt.Fprintln(a.out, "doctor checks this machine's settings and one direct call, not a chat that is already open.")
	if failed > 0 {
		return fmt.Errorf("doctor: %d checks failed", failed)
	}
	return nil
}
