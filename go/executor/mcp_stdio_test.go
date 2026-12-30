package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	gitProtocols += ":file"    // the fixtures' remotes are folders
	journalSynchronous = "OFF" // the test binary and its worker children: no fsync, see journalSynchronous
	if mcpDependencyInvocation() || goToolexecInvocation() || heavyGoInvocation() {
		main()
		os.Exit(0)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp", "connection", "mcp-guardian", "code-shell", "shell-guard", "run-worker", "scene-chromium",
			"worker-scope-probe", "heavy-command-run", "heavy-local", "heavy-browser":
			if os.Args[1] == "mcp" {
				ownerCheckInterval = 20 * time.Millisecond
			}
			if os.Args[1] == "run-worker" {
				// The grace only bounds a wait for an exit that the fixtures never make: shorten it, keep its order.
				workerShutdownGrace = 750 * time.Millisecond
			}
			main()
			os.Exit(0)
		case "git-apart": // <checkout> <journal>: the first step of a push in a publishing server
			_, done, err := forgeContext{Workdir: os.Args[2], Journal: os.Args[3]}.gitApart()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			done()
			os.Exit(0)
		case "mcp-fixture":
			mcpFixture()
			os.Exit(0)
		case "mcp-orphan-parent":
			mcpOrphanParent(false)
			os.Exit(0)
		case "mcp-orphan-parent-nowait":
			mcpOrphanParent(true)
			os.Exit(0)
		}
	}
	data, err := os.MkdirTemp("", "fleet-test-data-") // never the data folder of an executor on this host
	if err != nil {
		panic(err)
	}
	os.Setenv("FLEET_DATA_DIR", data)
	code := m.Run()
	os.RemoveAll(data)
	os.Exit(code)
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

// mcpOrphanParent starts a child command inheriting stdin (still open in the test) and fd 3 (a sentinel pipe whose
// close proves the child exited even if PID 1 does not reap zombies), waits for one line on the child's stdout
// (confirming exitWithOwner recorded this parent's PID), prints the child's PID, and exits so the child is reparented
// while its stdin pipe remains open.
func mcpOrphanParent(noWait bool) {
	cmd := exec.Command(os.Args[2], os.Args[3:]...)
	cmd.Stdin = os.Stdin
	cmd.ExtraFiles = []*os.File{os.NewFile(3, "sentinel")}
	out, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if !noWait {
		_, _ = bufio.NewReader(out).ReadString('\n')
	} else {
		// Wait for a ready signal on fd 4 (closed by the test once the child reached the gateway) before exiting.
		_, _ = bufio.NewReader(os.NewFile(4, "gate")).ReadString('\n')
	}
	fmt.Println(cmd.Process.Pid)
}
