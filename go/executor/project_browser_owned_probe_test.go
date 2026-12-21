package main

import (
	"context"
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
	if err := run("#!/bin/sh\necho invented >&2\nexit 5\n"); err == nil || err.Error() != "browser-owned-launch-failed: exit 5" {
		t.Fatalf("exit cause = %v", err)
	}
	if err := run("#!/bin/sh\nkill -TRAP $$\n"); err == nil || !strings.Contains(err.Error(), "trace/BPT trap") && !strings.Contains(err.Error(), "trap") {
		t.Fatalf("signal cause = %v", err)
	}
}
