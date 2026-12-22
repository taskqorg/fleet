package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
