package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		{"no pin", "", false},
	} {
		got := designPinDrift(contract.DesignCaptureProducer{Version: tc.pin}, deployed)
		if (got != "") != tc.drift {
			t.Errorf("%s: drift text %q", tc.name, got)
		}
		if tc.drift && !strings.Contains(got, "1.261129.0") {
			t.Errorf("%s: text names no pin: %q", tc.name, got)
		}
	}
	if designPinDrift(contract.DesignCaptureProducer{Version: "1.261129.0"}, releaseInfo{}) != "" {
		t.Error("an unknown deployed release must not raise drift")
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
