package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

const designPinDriftCause = "problem:design-verifier:pin-drift"

// designPinDrift is the Problem text when the installed design capture needs an operator, empty when it does not.
// A release newer than the pin asks for nothing while every capture part it records equals the pinned release's:
// the host keeps serving the pinned release. pinned is the pinned release's directory, deployed the coordinator's.
// An error is unknown drift.
func designPinDrift(pin contract.DesignCaptureProducer, pinned, deployed string) (string, error) {
	// The host service refuses every job while current names another release than the pin (install.sh without install).
	current, err := filepath.EvalSymlinks(filepath.Join(pinned, "..", "..", "..", "..", "current"))
	if err != nil {
		return "", err
	}
	installed := releaseJSON(current).Version
	if installed == "" {
		return "", errors.New("the installed design capture release has no version")
	}
	if installed != pin.Version {
		return fmt.Sprintf("Design capture is refused: the installed release is %s but the pin names %s. "+designPinRepin, installed, pin.Version), nil
	}
	want, err := designCaptureParts(deployed)
	if err != nil {
		return "", err
	}
	have, err := designCaptureParts(pinned)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("Design capture is pinned to Fleet %s, which records no capture parts, so a change cannot be ruled out. "+designPinRepin, pin.Version), nil
	}
	if err != nil {
		return "", err
	}
	var changed []string
	for part, digest := range want {
		if have[part] != digest {
			changed = append(changed, part)
		}
	}
	if len(changed) == 0 {
		return "", nil
	}
	slices.Sort(changed)
	return fmt.Sprintf("Design capture is pinned to Fleet %s and the deployed release changes: %s. "+designPinRepin,
		pin.Version, strings.Join(changed, ", ")), nil
}

const designPinRepin = "On pds18 install the deployed release (its install-host-renderer.sh and install.sh) and run host-capture-admin.py qualify, install and verify (see deploy/design-verifier/README.md)."

// designCaptureParts reads the capture-parts.json of a release's design-verifier directory (capture-parts.mjs).
func designCaptureParts(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "capture-parts.json"))
	if err != nil {
		return nil, err
	}
	var parts map[string]string
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) == 0 {
		return nil, fmt.Errorf("capture-parts.json of %s is invalid", dir)
	}
	return parts, nil
}

// designPinDriftPass syncs the drift Problem from one reading of the installation file. An unreadable, malformed
// or absent installation, or an unreadable record of the deployed release, is unknown drift: sync is not called, so an
// open Problem stays open and a closed one stays closed.
func designPinDriftPass(deployed string, sync func([]Problem) error) error {
	cfg, err := loadDesignCaptureInstallation()
	if err != nil || cfg.BaseBundle == nil {
		return nil
	}
	// The pinned base bundle lies in the pinned release's design-verifier directory.
	text, err := designPinDrift(cfg.Producer, filepath.Dir(cfg.BaseBundle.Path), deployed)
	if err != nil {
		return nil
	}
	var problems []Problem
	if text != "" {
		problems = []Problem{{Cause: designPinDriftCause, Text: text, RefreshText: true, Severity: contract.ProblemSeverityNormal}}
	}
	return sync(problems)
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-pin-drift", 10*time.Minute, func(ctx context.Context) error {
			return designPinDriftPass(filepath.Join(releaseDir(), "deploy", "design-verifier"), func(problems []Problem) error {
				return a.store.Write(ctx, nil, []string{"problems:design-pin-drift"}, func(q *Request) error {
					return problemsSync(q, "design-pin-drift", problems)
				})
			})
		})
	})
}
