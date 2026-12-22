package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"fleet/contract"
)

const designPinDriftCause = "problem:design-verifier:pin-drift"

// designPinDrift is the Problem text when the designer renderer's pinned release differs from the deployed one
// for more than one release: the pin is neither the deployed release nor the one before it. Empty when the pin
// is current or one release behind (a re-pin is due).
func designPinDrift(pin contract.DesignCaptureProducer, deployed releaseInfo) string {
	if pin.Version == deployed.Version || pin.Version == deployed.Previous {
		return ""
	}
	return fmt.Sprintf("The design verifier is pinned to Fleet %s but %s is deployed (previous %s). Visual PR design approval waits on the pin. "+
		"On pds18 install the deployed release (its install.sh) and run host-capture-admin.py qualify, install and verify, or repin.sh while the VM still serves captures (see deploy/design-verifier/README.md).", pin.Version, deployed.Version, deployed.Previous)
}

// designPinDriftPass syncs the drift Problem from one reading of the installation file. An unreadable, malformed
// or absent installation, or an unknown deployed release, is unknown drift: sync is not called, so an open
// Problem stays open and a closed one stays closed.
func designPinDriftPass(deployed releaseInfo, sync func([]Problem) error) error {
	cfg, err := loadDesignCaptureInstallation()
	if err != nil || cfg.Producer.Version == "" || deployed.Version == "" {
		return nil
	}
	var problems []Problem
	if text := designPinDrift(cfg.Producer, deployed); text != "" {
		problems = []Problem{{Cause: designPinDriftCause, Text: text, RefreshText: true, Severity: contract.ProblemSeverityNormal}}
	}
	return sync(problems)
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-pin-drift", 10*time.Minute, func(ctx context.Context) error {
			return designPinDriftPass(ownRelease(), func(problems []Problem) error {
				return a.store.Write(ctx, nil, []string{"problems:design-pin-drift"}, func(q *Request) error {
					return problemsSync(q, "design-pin-drift", problems)
				})
			})
		})
	})
}

const designRepinBlockedCause = "problem:design-verifier:repin-blocked"

// The re-pin (deploy/design-verifier/repin.sh) counts each run whose bounded broker drain timed out under a running
// job, and removes the record when a re-pin completes. Exit 75 is a success for its timer, so this is the alert.
const designRepinBlockedFile = "/etc/fleet-render-vm/repin-blocked.json"

const (
	designRepinBlockedRuns = 3
	designRepinBlockedFor  = 30 * time.Minute
)

type designRepinBlocked struct {
	Version string `json:"version"`
	Since   int64  `json:"since"`
	Runs    int    `json:"runs"`
}

// designRepinBlockedPass syncs the Problem from one reading of the record: open after designRepinBlockedRuns runs in a
// row or once the first one is older than designRepinBlockedFor, closed when the record is gone. An unreadable or
// malformed record is unknown: sync is not called.
func designRepinBlockedPass(now time.Time, sync func([]Problem) error) error {
	path := os.Getenv("FLEET_DESIGN_REPIN_BLOCKED_FILE")
	if path == "" {
		path = designRepinBlockedFile
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return sync(nil)
	}
	var b designRepinBlocked
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err != nil || d.Decode(&b) != nil || b.Runs < 1 || b.Since <= 0 {
		return nil
	}
	since := time.Unix(b.Since, 0)
	if b.Runs < designRepinBlockedRuns && now.Sub(since) < designRepinBlockedFor {
		return sync(nil)
	}
	return sync([]Problem{{Cause: designRepinBlockedCause, RefreshText: true, Severity: contract.ProblemSeverityNormal,
		Text: fmt.Sprintf("The design verifier re-pin to Fleet %s has found a broker job still running after its drain wait %d runs in a row since %s. "+
			"New captures and probes are refused during each wait. Check fleet-design-vm.service on pds18 (deploy/design-verifier/README.md).",
			b.Version, b.Runs, since.UTC().Format(time.RFC3339))}})
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-repin-blocked", 10*time.Minute, func(ctx context.Context) error {
			return designRepinBlockedPass(time.Now(), func(problems []Problem) error {
				return a.store.Write(ctx, nil, []string{"problems:design-repin-blocked"}, func(q *Request) error {
					return problemsSync(q, "design-repin-blocked", problems)
				})
			})
		})
	})
}
