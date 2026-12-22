package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// installFixture is a stand-in home with the trusted install paths of a host: a release, the `current` link, the unit
// files, the executor env and the update state.
func installFixture(t *testing.T) (home, work string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, work = filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{"releases/v1", ".config/fleet", ".config/systemd/user", "Library/LaunchAgents",
		filepath.Join(strings.TrimPrefix(dataDirIn(home), home+"/"), "update"), "../work"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"releases/v1/fleet-executor", ".config/fleet/executor.env", ".config/systemd/user/fleet-executor.service",
		"Library/LaunchAgents/com.ufobe.fleet-executor.plist"} {
		if runtime.GOOS != "darwin" && strings.HasPrefix(f, "Library") {
			continue
		}
		if err := os.WriteFile(filepath.Join(home, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Symlink("v1", filepath.Join(home, "releases", "current"))
	t.Setenv("FLEET_USER_HOME", home)
	t.Setenv("FLEET_DATA_DIR", "")
	installGuard = nil // set once in a process
	t.Cleanup(func() { installGuard = nil })
	return home, work
}
