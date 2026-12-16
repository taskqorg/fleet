package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fleet/contract"
)

const designPinDriftCause = "problem:design-verifier:pin-drift"

// designPinDrift is the Problem text when the designer renderer's pinned release differs from the deployed one
// for more than one release: the pin is neither the deployed release nor the one before it. Empty when the pin
// is current, one release behind (a re-pin is due), or unknown. A missing pin is "unconfigured", not drift.
func designPinDrift(pin contract.DesignCaptureProducer, deployed releaseInfo) string {
	if pin.Version == "" || deployed.Version == "" || pin.Version == deployed.Version || pin.Version == deployed.Previous {
		return ""
	}
	return fmt.Sprintf("The design verifier is pinned to Fleet %s but %s is deployed (previous %s). Visual PR design approval waits on the pin. "+
		"Run deploy/design-verifier/repin.sh on pds18 (see deploy/design-verifier/README.md).", pin.Version, deployed.Version, deployed.Previous)
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-pin-drift", 10*time.Minute, func(ctx context.Context) error {
			var problems []Problem
			cfg, err := loadDesignCaptureInstallation()
			if err != nil {
				return nil // An unreadable pin is unknown: it neither opens nor clears the Problem.
			}
			if text := designPinDrift(cfg.Producer, ownRelease()); text != "" {
				problems = []Problem{{Cause: designPinDriftCause, Text: text, RefreshText: true, Severity: contract.ProblemSeverityNormal}}
			}
			return errors.Join(a.store.Write(ctx, nil, []string{"problems:design-pin-drift"}, func(q *Request) error {
				return problemsSync(q, "design-pin-drift", problems)
			}))
		})
	})
}
