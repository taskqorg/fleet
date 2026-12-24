package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
	text := "Design capture is pinned to Fleet %s and the deployed release changes: %s. "
	var changed []string
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// The bundled scripts cannot be compared, so such a pin is reported even when no shipped file differs.
		text = "Design capture is pinned to Fleet %s, which records no capture parts. Changed: %s. "
		if changed, err = designCaptureShippedChanges(pinned, deployed); err != nil {
			return "", err
		}
		if len(changed) == 0 {
			changed = []string{"none seen in the shipped files, the bundled scripts cannot be compared"}
		}
	case err != nil:
		return "", err
	default:
		for part, digest := range want {
			if have[part] != digest {
				changed = append(changed, part)
			}
		}
	}
	if len(changed) == 0 {
		return "", nil
	}
	slices.Sort(changed)
	return fmt.Sprintf(text+designPinRepin, pin.Version, strings.Join(changed, ", ")), nil
}

// designCaptureShippedChanges names the parts that differ between two releases, read from the files they ship as
// source. ponytail: only for a pin from before capture-parts.json; delete it once no host can hold one.
func designCaptureShippedChanges(pinned, deployed string) ([]string, error) {
	changed := map[string]bool{}
	// Bundles, per-release files and build tools are not compared.
	skip := regexp.MustCompile(`(\.md|\.cases\.json)$|^(runtime-lock/.*|base\.bundle|base-bundle\.sh|build-inputs\.json|build-pins\.mjs|compare\.go|host-payload\.json|capture-parts\.(json|mjs)|designer\.mjs|renderer-probe\.mjs|host-capture-identity\.mjs)$`)
	designer := regexp.MustCompile(`^(designer-[^/]*|capture-runtime|git)\.mjs$`)
	for _, pair := range [][2]string{{pinned, deployed}, {deployed, pinned}} {
		err := filepath.WalkDir(pair[0], func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			name, err := filepath.Rel(pair[0], path)
			if err != nil || skip.MatchString(name) {
				return err
			}
			a, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			b, err := os.ReadFile(filepath.Join(pair[1], name))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil && bytes.Equal(a, b) {
				return nil
			}
			switch {
			case name == "host-fonts.json":
				changed["fonts"] = true
			case designer.MatchString(name):
				changed["designer scripts"] = true
			default:
				changed["renderer"] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var pins [2]struct {
		Targets map[string]map[string]struct{ Version, SHA256, SHA512 string }
	}
	for i, dir := range []string{pinned, deployed} {
		raw, err := os.ReadFile(filepath.Join(dir, "..", "..", "config", "tool-pins.json"))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &pins[i]); err != nil {
			return nil, err
		}
	}
	for _, tool := range []string{"Chromium", "Playwright", "Node"} {
		key := strings.ToLower(tool)
		if pins[0].Targets["linux-amd64"][key] != pins[1].Targets["linux-amd64"][key] {
			changed[tool] = true
		}
	}
	return slices.Collect(maps.Keys(changed)), nil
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
