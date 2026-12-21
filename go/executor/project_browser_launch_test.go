package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A known startup failure stays actionable without exposing child output or
// executable paths. The test replaces the browser with a local process.
func TestProjectBrowserLaunchFailureDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX child process")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("FLEET_MCP_OWNER", "")
	t.Setenv("FLEET_MCP_GENERATION", "")
	module := filepath.Join(dir, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte("module.exports={chromium:{},errors:{}};\n"), 0o600))
	crash := filepath.Join(dir, "fixture-private-executable.sh")
	noErr(t, os.WriteFile(crash, []byte("#!/bin/sh\necho 'invented-sensitive-stderr' >&2\nexit 3\n"), 0o700))
	signal := filepath.Join(dir, "fixture-signal.sh")
	noErr(t, os.WriteFile(signal, []byte("#!/bin/sh\nkill -TERM $$\n"), 0o700))
	denied := filepath.Join(dir, "fixture-denied")
	noErr(t, os.WriteFile(denied, []byte("non-executable fixture"), 0o600))
	origin := "http://127.0.0.1:4173"
	for _, scenario := range []struct{ name, executable, cause string }{
		{"exit", crash, "exit 3"},
		{"signal", signal, "signal SIGTERM"},
		{"spawn-refused", denied, "spawn EACCES"},
		{"spawn-missing", filepath.Join(dir, "fixture-missing"), "spawn ENOENT"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			cfg := M{"module": module, "executable": scenario.executable, "previewOrigins": []string{origin}, "timeoutMs": 1000}
			if err := browserProbe(cfg, dir, nil); err == nil || err.Error() != "browser-launch-failed: "+scenario.cause {
				t.Fatalf("probe cause = %v, want %q", err, scenario.cause)
			}
			cmd := browserCommand(cfg, dir, false)
			cmd.Stdin = strings.NewReader(enc(M{"id": 1, "method": "tools/call",
				"params": M{"name": "navigate", "arguments": M{"url": origin + "/"}}}) + "\n")
			output, err := boundedOutput(cmd, 5*time.Second)
			noErr(t, err)
			var reply struct {
				Error struct{ Message string }
			}
			noErr(t, json.Unmarshal(output, &reply))
			if !strings.Contains(reply.Error.Message, "[launch-failed]") ||
				!strings.Contains(reply.Error.Message, "Cause: "+scenario.cause+".") ||
				strings.Contains(reply.Error.Message, dir) ||
				(scenario.name == "exit") != strings.Contains(reply.Error.Message, "Chromium stderr (last 64 KiB, redacted): invented-sensitive-stderr") {
				t.Fatalf("unexpected MCP launch message: %q", reply.Error.Message)
			}
			profiles, err := filepath.Glob(filepath.Join(dir, "fleet-browser-*"))
			noErr(t, err)
			if len(profiles) != 0 {
				t.Fatal("browser profile survived a failed launch")
			}
		})
	}
	t.Run("extra output is refused", func(t *testing.T) {
		noisyModule := filepath.Join(dir, "noisy-fixture.cjs")
		noErr(t, os.WriteFile(noisyModule, []byte("process.stdout.write('invented-extra-line\\n'); module.exports={chromium:{},errors:{}};\n"), 0o600))
		cfg := M{"module": noisyModule, "executable": crash, "previewOrigins": []string{origin}, "timeoutMs": 1000}
		if err := browserProbe(cfg, dir, nil); err == nil || err.Error() != "browser-check-failed" {
			t.Fatalf("probe returned more than the generic error for extra output: %v", err)
		}
	})
}
