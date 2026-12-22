package main

import (
	"bytes"
	"encoding/json"
	"log"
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
	noErr(t, os.WriteFile(module, []byte("module.exports={chromium:{connectOverCDP:()=>Promise.reject(Error('invented-cdp-refusal'))},errors:{}};\n"), 0o600))
	crash := filepath.Join(dir, "fixture-private-executable.sh")
	// The stderr names the executable, its directory and the home directory; all three must be redacted.
	noErr(t, os.WriteFile(crash, []byte("#!/bin/sh\necho \"invented-sensitive-stderr $0 $(dirname \"$0\") $HOME\" >&2\nexit 3\n"), 0o700))
	profileArg := "for a; do case \"$a\" in --user-data-dir=*) d=\"${a#--user-data-dir=}\";; esac; done\n"
	cdp := filepath.Join(dir, "fixture-cdp.sh")
	noErr(t, os.WriteFile(cdp, []byte("#!/bin/sh\n"+profileArg+"printf '9\\n/devtools/browser/00000000-0000-0000-0000-000000000000' > \"$d/DevToolsActivePort\"\nexec sleep 30\n"), 0o700))
	unreadable := filepath.Join(dir, "fixture-unreadable.sh")
	noErr(t, os.WriteFile(unreadable, []byte("#!/bin/sh\n"+profileArg+"mkdir \"$d/DevToolsActivePort\"\nexec sleep 30\n"), 0o700))
	silent := filepath.Join(dir, "fixture-silent.sh")
	noErr(t, os.WriteFile(silent, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700))
	signal := filepath.Join(dir, "fixture-signal.sh")
	noErr(t, os.WriteFile(signal, []byte("#!/bin/sh\nkill -TERM $$\n"), 0o700))
	denied := filepath.Join(dir, "fixture-denied")
	noErr(t, os.WriteFile(denied, []byte("non-executable fixture"), 0o600))
	origin := "http://127.0.0.1:4173"
	for _, scenario := range []struct{ name, executable, cause string }{
		{"exit", crash, "exit 3"},
		{"signal", signal, "signal SIGTERM"},
		{"spawn-refused", denied, "spawn EACCES"},
		{"cdp-refused", cdp, "CDP connect failed"},
		{"endpoint-unreadable", unreadable, "no DevTools endpoint"},
		{"endpoint-timeout", silent, "no DevTools endpoint before timeout"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			timeout := 1000
			if scenario.name == "endpoint-timeout" {
				timeout = 200 // the silent fixture never answers: the whole timeout is spent
			}
			cfg := M{"module": module, "executable": scenario.executable, "previewOrigins": []string{origin}, "timeoutMs": timeout}
			var logged bytes.Buffer
			log.SetOutput(&logged)
			err := browserProbe(cfg, dir, nil)
			log.SetOutput(os.Stderr)
			if err == nil || err.Error() != "browser-launch-failed: "+scenario.cause {
				t.Fatalf("probe cause = %v, want %q", err, scenario.cause)
			}
			// The probe's stderr tail reaches only the executor log, capped and without private paths.
			if scenario.name == "exit" && (!strings.Contains(logged.String(), "invented-sensitive-stderr [redacted] [redacted] [redacted]") ||
				strings.Contains(logged.String(), dir) || strings.Contains(logged.String(), crash)) {
				t.Fatalf("probe log was not redacted: %q", logged.String())
			}
			// The MCP reply keeps the launch cause through its own paths: a spawn error through the launch fault
			// (describeFailure's browserFault branch), an endpoint timeout through the request and launch bounds racing.
			// Exit and cdp-refused also carry private child output. Signal and endpoint-unreadable reach the reply the
			// way exit does.
			if scenario.name == "signal" || scenario.name == "endpoint-unreadable" {
				if profiles, _ := filepath.Glob(filepath.Join(dir, "fleet-browser-*")); len(profiles) != 0 {
					t.Fatal("browser profile survived a failed launch")
				}
				return
			}
			cmd := browserCommand(cfg, dir, false)
			cmd.Stdin = strings.NewReader(enc(M{"id": 1, "method": "tools/call",
				"params": M{"name": "navigate", "arguments": M{"url": origin + "/"}}}) + "\n")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			output, err := boundedOutput(cmd, 5*time.Second)
			noErr(t, err)
			var reply struct {
				Error struct{ Message string }
			}
			noErr(t, json.Unmarshal(output, &reply))
			if !strings.Contains(reply.Error.Message, "[launch-failed]") ||
				!strings.Contains(reply.Error.Message, "Cause: "+scenario.cause+".") ||
				strings.Contains(reply.Error.Message, dir) ||
				strings.Contains(reply.Error.Message, "invented-sensitive-stderr") ||
				strings.Contains(reply.Error.Message, "invented-cdp-refusal") {
				t.Fatalf("unexpected MCP launch message: %q", reply.Error.Message)
			}
			if scenario.name == "exit" && (!strings.Contains(stderr.String(), "invented-sensitive-stderr [redacted] [redacted] [redacted]") ||
				strings.Contains(stderr.String(), dir) || len(stderr.String()) > 4096) {
				t.Fatalf("adapter log was not redacted and capped: %q", stderr.String())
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
