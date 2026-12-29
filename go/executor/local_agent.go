// Local agents (docs/designs/fleet-connections.md#13-local-agents): `fleet-executor local-agent <harness> <token>`
// connects a person's own Claude Code, Codex or Antigravity on this machine to the connections their token names. It
// saves a new token from standard input, reads the token's specs from the gateway, registers one
// `fleet-executor mcp connection <name>` server per connection in the harness's own settings, removes its servers of
// connections the token no longer names, and makes one read call per connection so the report shows it working.
// `doctor`, `repair` and `uninstall` work on the same entries (local_agent_clients.go). Only entries this token owns
// are written or removed; an entry the person disabled is left as it is.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"fleet/contract"
)

const tokenSpecsPath = "/v1/call/-/connections"

var localAgentToken = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// fetchSpecs: the bearer's connection specs, from the gateway.
func fetchSpecs(ctx context.Context, t contract.GatewayTarget) ([]any, error) {
	if t.URL == "" || t.Token == "" {
		return nil, errors.New("FLEET_GATEWAY_URL and a token (FLEET_TOKEN_FILE or FLEET_RUN_TOKEN) are required")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(t.URL, "/")+tokenSpecsPath, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t.Token)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range t.Header {
		req.Header.Set(k, v)
	}
	resp, err := httpClient(30 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("gateway answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Connections []any `json:"connections"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out.Connections, nil
}

// specOf: connection name's spec among the bearer's.
func specOf(ctx context.Context, name string) (any, error) {
	specs, err := fetchSpecs(ctx, gatewayTarget())
	if err != nil {
		return nil, err
	}
	for _, s := range specs {
		if typed[connectionSpec](s).Name == name {
			return s, nil
		}
	}
	return nil, fmt.Errorf("the token does not name connection %s", name)
}

func localAgentCLI(args []string) error {
	verb := "configure"
	if len(args) == 3 {
		verb, args = args[0], args[1:]
	}
	if len(args) != 2 || !slices.Contains([]string{"configure", "doctor", "repair", "uninstall"}, verb) ||
		!slices.Contains([]string{"claude", "codex", "antigravity"}, args[0]) || !localAgentToken.MatchString(args[1]) {
		return errors.New("usage: local-agent [configure|doctor|repair|uninstall] <claude|codex|antigravity> <token name> [< token]")
	}
	// The token's file follows from its name, so another client's name stops here: uninstall would remove that client's file.
	if !strings.HasSuffix(args[1], "-"+args[0]) {
		return fmt.Errorf("token %s is not a token of %s: its name must end in -%s; nothing was changed", args[1], args[0], args[0])
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	a, err := newLocalAgent(args[0], home, args[1], os.Stdout)
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch verb {
	case "doctor":
		return a.doctor(ctx)
	case "uninstall":
		return a.uninstall()
	case "repair":
		if err := a.configure(ctx, os.Stdin); err != nil {
			return err
		}
		return a.doctor(ctx)
	}
	return a.configure(ctx, os.Stdin)
}

// localAgentRun: one harness's settings on this machine, for one personal token.
type localAgentRun struct {
	harness, home, name, file, gateway, exe string
	out                                     io.Writer
}

func newLocalAgent(harness, home, name string, out io.Writer) (*localAgentRun, error) {
	a := &localAgentRun{harness: harness, home: home, name: name, out: out,
		file: filepath.Join(home, ".config", "fleet", "tokens", name), gateway: os.Getenv("FLEET_GATEWAY_URL")}
	if a.gateway == "" {
		a.gateway = "https://fleet.ufobe.com"
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// The release link, not the versioned file it points at, so a later release serves the same settings.
	if link := filepath.Join(home, "releases", "current", "fleet-executor"); fileExists(link) {
		exe = link
	}
	a.exe = exe
	return a, nil
}

func (a *localAgentRun) env() map[string]string {
	return map[string]string{"FLEET_GATEWAY_URL": a.gateway, "FLEET_TOKEN_FILE": a.file}
}

// specs: the connections the token in its file names now, from the gateway.
func (a *localAgentRun) specs(ctx context.Context) ([]any, []string, error) {
	if !fileExists(a.file) {
		return nil, nil, fmt.Errorf("%s is missing: on System › Access › Local agents press Disconnect, connect again and run the new command", a.file)
	}
	os.Setenv("FLEET_GATEWAY_URL", a.gateway)
	os.Setenv("FLEET_TOKEN_FILE", a.file)
	specs, err := fetchSpecs(ctx, gatewayTarget())
	if err != nil {
		return nil, nil, err
	}
	names := []string{}
	for _, s := range specs {
		names = append(names, typed[connectionSpec](s).Name)
	}
	sort.Strings(names)
	return specs, names, nil
}

// configure: install, update and reinstall are this one run; a second run changes nothing that is already right.
func (a *localAgentRun) configure(ctx context.Context, stdin io.Reader) error {
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice == 0 || stdin != os.Stdin {
		value, _ := bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
		if value = strings.TrimSpace(value); value != "" {
			if err := writeSettings(a.file, []byte(value+"\n")); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "token saved: %s\n", a.file)
		}
	}
	specs, names, err := a.specs(ctx)
	if err != nil {
		return err
	}
	ours, err := a.register(names)
	if err != nil {
		return err
	}
	var registered []any
	for _, s := range specs {
		if slices.Contains(ours, typed[connectionSpec](s).Name) {
			registered = append(registered, s)
		}
	}
	if err := a.approve(registered); err != nil {
		return err
	}
	// One read per connection: a tool without required arguments that only reads.
	for _, s := range registered {
		spec := typed[connectionSpec](s)
		tool := probeTool(s)
		if tool == nil {
			fmt.Fprintf(a.out, "%s: no read without arguments; its first real call shows in the report\n", spec.Name)
			continue
		}
		line := connectionCall(spec.Name, tool, map[string]any{})
		fmt.Fprintf(a.out, "%s %s: %s\n", spec.Name, typed[connectionTool](tool).Name, line.Outcome)
	}
	fmt.Fprintf(a.out, "%s on this machine now has %d of %d Fleet connections: %s. A new session lists them.\n", a.harness, len(ours), len(names), strings.Join(ours, ", "))
	return nil
}

// probeTool: a connection's idempotent tool whose input schema requires nothing, preferring one named like a listing.
func probeTool(spec any) any {
	var best any
	for _, t := range typed[struct {
		Tools []jsonValue `json:"tools"`
	}](spec).Tools {
		ts := typed[struct {
			Name        string `json:"name"`
			Idempotent  bool   `json:"idempotent"`
			File        any    `json:"file"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"inputSchema"`
		}](t.V)
		if !ts.Idempotent || ts.File != nil || len(ts.InputSchema.Required) > 0 {
			continue
		}
		if best == nil || ts.Name == "projects" || ts.Name == "sql_schema" || ts.Name == "list_models" {
			best = t.V
		}
	}
	return best
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
