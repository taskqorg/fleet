package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestDesignPinDriftOnlyBeyondOneRelease(t *testing.T) {
	deployed := releaseInfo{Version: "1.261216.0", Previous: "1.261215.0"}
	for _, tc := range []struct {
		name, pin string
		drift     bool
	}{
		{"current", "1.261216.0", false},
		{"one release behind", "1.261215.0", false},
		{"two releases behind", "1.261129.0", true},
	} {
		got := designPinDrift(contract.DesignCaptureProducer{Version: tc.pin}, deployed)
		if (got != "") != tc.drift {
			t.Errorf("%s: drift text %q", tc.name, got)
		}
		if tc.drift && !strings.Contains(got, "1.261129.0") {
			t.Errorf("%s: text names no pin: %q", tc.name, got)
		}
	}
}

func TestDesignCaptureInstallationReadsFileWithoutRestart(t *testing.T) {
	write := func(path, launch string) {
		t.Helper()
		cfg := designCaptureInstallation{Host: contract.DesignCaptureHost, BaseArtifact: "base",
			Producer: contract.DesignCaptureProducer{Commit: strings.Repeat("4", 40), Version: "1.261216.0", Target: "linux-amd64"},
			Runtime: contract.DesignCaptureRuntime{Node: "n", Chromium: "c", Playwright: "p",
				ImageSHA256: strings.Repeat("1", 64), FontSHA256: strings.Repeat("2", 64), LockSHA256: strings.Repeat("3", 64)},
			LaunchSHA256: launch}
		if err := os.WriteFile(path, jsonBytes(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(t.TempDir(), "capture-installation.json")
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file)
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION", "")
	if _, err := loadDesignCaptureInstallation(); err == nil {
		t.Fatal("no file and no environment must be unconfigured")
	}
	write(file, strings.Repeat("5", 64))
	cfg, err := loadDesignCaptureInstallation()
	if err != nil || cfg.LaunchSHA256 != strings.Repeat("5", 64) {
		t.Fatalf("file not read: %+v %v", cfg, err)
	}
	write(file, strings.Repeat("6", 64)) // a re-pin rewrites the file; the next read sees it
	if cfg, err = loadDesignCaptureInstallation(); err != nil || cfg.LaunchSHA256 != strings.Repeat("6", 64) {
		t.Fatalf("re-pin not seen without restart: %+v %v", cfg, err)
	}
	if err := os.WriteFile(file, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDesignCaptureInstallation(); err == nil {
		t.Fatal("a corrupt file must not fall back to a stale pin")
	}
}

// An unreadable, malformed or absent installation file, or an unknown deployed release, is unknown drift: the pass
// never syncs, so an open Problem is never closed by it. A readable current pin closes it.
func TestDesignPinDriftUnknownNeverClosesTheProblem(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "capture-installation.json")
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file)
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION", "")
	deployed := releaseInfo{Version: "1.261216.0", Previous: "1.261215.0"}
	pass := func(release releaseInfo) (synced bool, problems []Problem) {
		t.Helper()
		if err := designPinDriftPass(release, func(p []Problem) error { synced, problems = true, p; return nil }); err != nil {
			t.Fatal(err)
		}
		return
	}
	pinned := func(version string) []byte {
		return jsonBytes(designCaptureInstallation{Host: contract.DesignCaptureHost, BaseArtifact: "base",
			Producer: contract.DesignCaptureProducer{Commit: strings.Repeat("4", 40), Version: version, Target: "linux-amd64"},
			Runtime: contract.DesignCaptureRuntime{Node: "n", Chromium: "c", Playwright: "p",
				ImageSHA256: strings.Repeat("1", 64), FontSHA256: strings.Repeat("2", 64), LockSHA256: strings.Repeat("3", 64)},
			LaunchSHA256: strings.Repeat("5", 64)})
	}
	write := func(b []byte, mode os.FileMode) {
		t.Helper()
		os.Remove(file)
		if err := os.WriteFile(file, b, mode); err != nil {
			t.Fatal(err)
		}
	}
	// A valid environment pin is never a fallback for a present but bad file: it would close the Problem.
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION", string(pinned("1.261216.0")))
	write(pinned("1.261129.0"), 0o644)
	if synced, p := pass(deployed); !synced || len(p) != 1 || p[0].Cause != designPinDriftCause {
		t.Fatalf("drift beyond one release did not open the Problem: %v %+v", synced, p)
	}
	if synced, _ := pass(releaseInfo{}); synced {
		t.Fatal("an unknown deployed release synced the Problem")
	}
	write([]byte("{broken"), 0o644)
	if synced, _ := pass(deployed); synced {
		t.Fatal("a malformed installation file synced the Problem")
	}
	write([]byte(`{"host":"pds18-native"}`), 0o644)
	if synced, _ := pass(deployed); synced {
		t.Fatal("an incomplete installation file synced the Problem")
	}
	if os.Getuid() != 0 {
		write(pinned("1.261216.0"), 0o000)
		if synced, _ := pass(deployed); synced {
			t.Fatal("an unreadable installation file synced the Problem")
		}
	}
	if err := os.Mkdir(file+".d", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file+".d")
	if synced, _ := pass(deployed); synced {
		t.Fatal("an installation path that cannot be read as a file synced the Problem")
	}
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file)
	write(pinned("1.261216.0"), 0o644)
	if synced, p := pass(deployed); !synced || len(p) != 0 {
		t.Fatalf("a current pin did not close the Problem: %v %+v", synced, p)
	}
}

// Exit 75 is a success for the timer; the re-pin's record of timed-out drains is what raises the Problem.
func TestDesignRepinBlockedRaisesAProblem(t *testing.T) {
	file := filepath.Join(t.TempDir(), "repin-blocked.json")
	t.Setenv("FLEET_DESIGN_REPIN_BLOCKED_FILE", file)
	now := time.Unix(1_800_000_000, 0)
	pass := func() (synced bool, problems []Problem) {
		t.Helper()
		if err := designRepinBlockedPass(now, func(p []Problem) error { synced, problems = true, p; return nil }); err != nil {
			t.Fatal(err)
		}
		return
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if synced, p := pass(); !synced || len(p) != 0 {
		t.Fatalf("no record must close the Problem: %v %+v", synced, p)
	}
	write(`{"version":"1.261217.0","since":1799999700,"runs":1}`)
	if synced, p := pass(); !synced || len(p) != 0 {
		t.Fatalf("one short wait opened the Problem: %+v", p)
	}
	write(`{"version":"1.261217.0","since":1799999700,"runs":3}`)
	if _, p := pass(); len(p) != 1 || p[0].Cause != designRepinBlockedCause || !strings.Contains(p[0].Text, "3 runs") {
		t.Fatalf("three timed-out drains in a row did not open the Problem: %+v", p)
	}
	write(`{"version":"1.261217.0","since":1799990000,"runs":1}`)
	if _, p := pass(); len(p) != 1 {
		t.Fatalf("a drain blocked for over 30 minutes did not open the Problem: %+v", p)
	}
	write(`{broken`)
	if synced, _ := pass(); synced {
		t.Fatal("a malformed record synced the Problem")
	}
}
