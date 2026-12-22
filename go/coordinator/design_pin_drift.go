package main

import (
	"context"
	"fmt"
	"time"

	"fleet/contract"
)

const designPinDriftCause = "problem:design-verifier:pin-drift"

// designPinDrift is the Problem text when the design capture renderer's pinned release differs from the deployed one
// for more than one release: the pin is neither the deployed release nor the one before it. Empty when the pin
// is current or one release behind.
func designPinDrift(pin contract.DesignCaptureProducer, deployed releaseInfo) string {
	if pin.Version == deployed.Version || pin.Version == deployed.Previous {
		return ""
	}
	return fmt.Sprintf("Design capture is pinned to Fleet %s but %s is deployed (previous %s). The pin must name a release that still matches the coordinator. "+
		"On pds18 install the deployed release (its install.sh) and run host-capture-admin.py qualify, install and verify (see deploy/design-verifier/README.md).", pin.Version, deployed.Version, deployed.Previous)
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
