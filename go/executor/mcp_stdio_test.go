package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Test children run the real guardian/stdio entrypoints, not a mocked ownership protocol.
func TestMain(m *testing.M) {
	// The fixtures run this binary as a trusted MCP executable, which must not be group/other writable. Under umask 002
	// (a login shell, a runner with UMask=0002) or a build cache with a group-write default ACL, go test leaves it
	// group-writable and every owned-dependency fixture is refused ("MCP executable must be trusted").
	if self, err := os.Executable(); err == nil {
		if st, err := os.Stat(self); err == nil && st.Mode().Perm()&0022 != 0 {
			os.Chmod(self, st.Mode().Perm()&^0022)
		}
	}
	journalSynchronous = "OFF" // the test binary and its worker children: no fsync, see journalSynchronous
	if mcpDependencyInvocation() {
		main()
		os.Exit(0)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp", "mcp-guardian", "qualify-mcp", "code-shell", "shell-guard", "run-worker", "scene-chromium":
			if os.Args[1] == "run-worker" && len(os.Args) > 2 && filepath.Base(os.Args[2]) == "completed-turn" {
				marker := filepath.Join(os.Args[2], "fail-process-scan")
				processes = func() ([]proc, error) {
					if os.Rename(marker, marker+".observed") == nil {
						return nil, errors.New("fixture process snapshot failure")
					}
					return snapshotProcesses()
				}
			}
			if os.Args[1] == "run-worker" {
				// The grace only bounds a wait for an exit that the fixtures never make: shorten it, keep its order.
				workerShutdownGrace = 750 * time.Millisecond
			}
			if os.Args[1] == "run-worker" && len(os.Args) > 2 && filepath.Base(os.Args[2]) == "quota-stop" {
				// TestWorkerReportsAntigravityQuotaStop tests the ACP protocol, not the guard: no bwrap needed on the runner.
				harnessGuard = func(*exec.Cmd) error { return nil }
			}
			main()
			os.Exit(0)
		case "mcp-fixture":
			mcpFixture()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func mcpFixture() {
	tool := os.Args[2]
	scanner := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req M
		json.Unmarshal(scanner.Bytes(), &req)
		if !has(req, "id") {
			continue
		}
		result := M{}
		switch jStr(req, "method") {
		case "initialize":
			result = M{"protocolVersion": "2024-11-05", "capabilities": M{"tools": M{}}, "serverInfo": M{"name": "fixture", "version": "1"}}
		case "tools/list":
			result = M{"tools": []any{M{"name": tool, "inputSchema": M{"type": "object"}}, M{"name": "forbidden", "inputSchema": M{"type": "object"}}}}
		case "tools/call":
			result = M{"content": []any{M{"type": "text", "text": tool + "-observed"}}}
		}
		out.Encode(M{"jsonrpc": "2.0", "id": req["id"], "result": result})
	}
}
func testMCPOwner(t *testing.T) (*mcpOwner, *executor) {
	t.Helper()
	db := journal(t)
	e := &executor{db: db, ex: db}
	db.Exec("INSERT INTO commands(id,body) VALUES('command',?)", enc(M{"id": "command", "executionId": "execution", "sessionId": "session", "kind": "start"}))
	if err := e.launch("execution", "command", "session"); err != nil {
		t.Fatal(err)
	}
	id, err := identity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err = e.ownGroup("execution", os.Getpid(), &live{owned: map[int]string{os.Getpid(): id}}); err != nil {
		t.Fatal(err)
	}
	o, err := newMCPOwner(db, "execution")
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("UPDATE launches SET mcp_dir=? WHERE execution='execution'", o.dir)
	o.readyOnce.Do(func() { close(o.ready) })
	t.Cleanup(func() {
		o.close()
		if err := cleanupMCPGroups(db, "execution"); err != nil {
			t.Error(err)
		}
		removeMCPOwnerDir(o.dir)
	})
	return o, e
}

// R1/R3; risk: named profiles gain host commands/environment or unselected tools/defaults through a generic adapter.
func TestNamedMCPBindingsAndClientMappings(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "accounts.json")
	binding := M{"transport": "stdio", "command": exe(), "args": []any{"mcp-fixture", "navigate", "${executionRoot}"}}
	raw := M{"account": M{"mcpServers": M{"first": binding, "second": M{"transport": "stdio", "command": exe(), "args": []any{"mcp-fixture", "inspect"}}}}}
	if err := os.WriteFile(registry, []byte(enc(raw)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	profile := M{"mcpServers": []any{M{"id": "first", "data": M{"tools": []any{"navigate"}}}, M{"id": "second", "data": M{"tools": []any{"inspect"}}}, M{"id": "design-rules", "data": M{"rule": "retained"}}}}
	for _, name := range []string{"codex", "claude", "antigravity"} {
		servers, err := profileServers(profile, t.TempDir(), name, "account")
		if err != nil || len(servers) != 3 {
			t.Fatal(name, servers, err)
		}
		if name != "antigravity" {
			cmd := exec.Command("not-invoked")
			harness{name: name}.WireMCP(cmd, profile, servers, nil)
			args := strings.Join(cmd.Args, " ")
			if !strings.Contains(args, "navigate") || !strings.Contains(args, "inspect") || !strings.Contains(args, "design-rules") {
				t.Fatal(name, args)
			}
		}
		none, err := profileServers(M{}, t.TempDir(), name, "account")
		if err != nil || len(none) != 0 {
			t.Fatal("unselected MCP appeared", none, err)
		}
	}
	if _, err := namedMCPBinding(registry, "foreign", "first", t.TempDir()); err == nil {
		t.Fatal("foreign account binding accepted")
	}
	binding["transport"] = "https"
	os.WriteFile(registry, []byte(enc(raw)), 0600)
	if _, err := namedMCPBinding(registry, "account", "first", t.TempDir()); err == nil {
		t.Fatal("unsupported transport declared applied")
	}
}

// R1/R3; risk: listing a tool or isError=false hides missing startup capability, logs leak, or a symlink leaves project scope.
func TestMCPFilterMissingToolAndProjectEscape(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "foreign")
	os.WriteFile(target, []byte("private"), 0600)
	if err := os.Symlink(target, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	request := M{"method": "tools/call", "params": M{"name": "read", "arguments": M{"relative_path": "escape"}}}
	if err := mcpAllowed(request, root, []any{"read"}, "project-relative"); err == nil {
		t.Fatal("symlink escaped")
	}
	var output, upstream strings.Builder
	replies := strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"secret-sentinel"}}` + "\n" + `{"id":1,"result":{"tools":[]}}`)
	if err := filterMCP(strings.NewReader(`{"id":1,"method":"tools/list"}`), &output, &upstream, replies, root, []any{"initial_instructions"}, "", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "secret-sentinel") || !strings.Contains(output.String(), "initial_instructions") || !strings.Contains(output.String(), "error") {
		t.Fatal(output.String())
	}
}
