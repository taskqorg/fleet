package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixtures use fake browser files; the real owned launch is covered below with a local process.
func init() {
	ownedLaunchProbe = func(context.Context, string, string) error { return nil }
}

func TestOwnedBrowserLaunchProbe(t *testing.T) {
	dir := t.TempDir()
	run := func(script string) error {
		exe := filepath.Join(dir, "chromium.sh")
		noErr(t, os.WriteFile(exe, []byte(script), 0o700))
		return probeOwnedBrowserLaunch(context.Background(), exe, dir)
	}
	if err := run("#!/bin/sh\nexit 0\n"); err != nil {
		t.Fatalf("passing launch refused: %v", err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	// The stderr names the executable, its directory and the probe home; the log keeps none of them.
	if err := run("#!/bin/sh\necho \"invented $0 $(dirname \"$0\") $HOME\" >&2\nhead -c 9000 /dev/zero | tr '\\0' x >&2\nexit 5\n"); err == nil || err.Error() != "browser-owned-launch-failed: exit 5" {
		t.Fatalf("exit cause = %v", err)
	}
	if text := logged.String(); strings.Contains(text, dir) || !strings.Contains(text, "xxxx") || len(text) > 2048+200 {
		t.Fatalf("owned probe log was not redacted and capped: %d bytes, %q", len(text), text[:min(len(text), 300)])
	}
	logged.Reset()
	if err := run("#!/bin/sh\necho \"invented $0 $(dirname \"$0\") $HOME\" >&2\nexit 5\n"); err == nil {
		t.Fatal("failing launch accepted")
	}
	if text := logged.String(); !strings.Contains(text, "invented [redacted] [redacted] [redacted]") || strings.Contains(text, dir) {
		t.Fatalf("owned probe log was not redacted: %q", text)
	}
	if err := run("#!/bin/sh\nkill -TRAP $$\n"); err == nil || !strings.Contains(err.Error(), "trap") {
		t.Fatalf("signal cause = %v", err)
	}
}

// probeLocalBrowser must run the owned launch probe after the adapter check passes, with the pinned executable,
// and must report its failure; a failed adapter check must not start a second launch.
func TestProbeLocalBrowserRunsOwnedLaunchProbe(t *testing.T) {
	dir := t.TempDir()
	node := func(code string) string {
		path := filepath.Join(dir, "node-"+code)
		noErr(t, os.WriteFile(path, []byte("#!/bin/sh\nexit "+code+"\n"), 0o700))
		return path
	}
	previous := ownedLaunchProbe
	defer func() { ownedLaunchProbe = previous }()
	var calls []string
	var homeExisted bool
	ownedLaunchProbe = func(_ context.Context, executable, home string) error {
		calls = append(calls, executable)
		_, err := os.Stat(home)
		homeExisted = err == nil
		return errors.New("browser-owned-launch-failed: exit 9")
	}
	runtime := localBrowserRuntime{node: node("0"), executable: "/invented/chromium", module: "/invented/module", path: os.Getenv("PATH")}
	if err := probeLocalBrowser(context.Background(), runtime); err == nil || err.Error() != "browser-owned-launch-failed: exit 9" {
		t.Fatalf("owned launch failure was not reported: %v", err)
	}
	if len(calls) != 1 || calls[0] != "/invented/chromium" || !homeExisted {
		t.Fatalf("owned launch probe calls = %v, home existed = %v", calls, homeExisted)
	}
	runtime.node = node("1")
	if err := probeLocalBrowser(context.Background(), runtime); err == nil || len(calls) != 1 {
		t.Fatalf("failed adapter check still ran the owned probe: %v, calls %v", err, calls)
	}
}

// The owned probe copies the adapter's Chromium flags; both must change together.
func TestChromiumOwnedFlagsMatchAdapter(t *testing.T) {
	quoted := make([]string, len(chromiumOwnedFlags))
	for i, flag := range chromiumOwnedFlags {
		quoted[i] = "'" + flag + "'"
	}
	if !strings.Contains(projectBrowserScript, "spawn(executable,["+strings.Join(quoted, ",")+",'--remote-debugging-port=0'") {
		t.Fatal("owned probe flags differ from the adapter's Chromium launch flags")
	}
	if strings.Contains(projectBrowserScript, "--disable-gpu") {
		t.Fatal("--disable-gpu is in the managed launch without a live proof")
	}
}

// Only the browser adapter redacts its owned dependency's stderr; other owned dependencies keep it discarded.
func TestOwnedStderrPassthroughIsBrowserOnly(t *testing.T) {
	if !ownedStderrPassthrough(M{"dependency": "fleet-browser-chromium"}) {
		t.Fatal("browser dependency stderr is not passed to the adapter")
	}
	for _, spec := range []any{M{"dependency": "git"}, M{"dependency": sceneChromium}, M{}, nil} {
		if ownedStderrPassthrough(spec) {
			t.Fatalf("stderr passed through for %v", spec)
		}
	}
}
