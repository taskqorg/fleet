package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/harnessrelease"
	"fleet/obs"
)

type harnessRelease struct {
	root   string
	assets map[string]harnessrelease.Asset
	err    error
}

const pythonYAMLCommand = "fleet-python-yaml"

var releaseHarnesses = sync.OnceValue(func() harnessRelease {
	exe, err := os.Executable()
	if err != nil {
		return harnessRelease{err: err}
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return harnessRelease{err: err}
	}
	dir := filepath.Dir(exe)
	assets, err := harnessrelease.Read(dir, runtime.GOOS+"-"+runtime.GOARCH)
	return harnessRelease{root: filepath.Dir(dir), assets: assets, err: err}
})

func managedExecutable(name, fallback, model string) (path string, managed bool, err error) {
	release := releaseHarnesses()
	if release.err != nil {
		return "", false, fmt.Errorf("managed CLI manifest: %w", release.err)
	}
	a, ok := release.assets[name]
	if !ok {
		return fallback, false, nil
	}
	if err := harnessrelease.ModelError(name, a.Version, model); err != nil {
		return "", true, err
	}
	exe := filepath.Join(release.root, a.Executable(name))
	if !isFile(exe) {
		return "", true, fmt.Errorf("release-managed %s %s executable missing", name, a.Version)
	}
	return exe, true, nil
}

// useManagedTools puts the release's pinned host tools (config/tool-pins.json, docs/designs/fleet-host-updates.md)
// first on this process's PATH, once at start. Every child inherits it: native runs, readiness, the tool:<name>
// capability (exec.LookPath) and forge calls all find the same binary. The project browser's Playwright module and
// Chromium (harnessrelease.Tools.Env) replace FLEET_PLAYWRIGHT_MODULE and FLEET_BROWSER_EXECUTABLE instead. A release
// without tool pins keeps the host's.
func useManagedTools() error {
	release := releaseHarnesses()
	if release.err != nil {
		return nil // the CLI manifest error is reported where a CLI is used (managedExecutable)
	}
	dirs, env, err := managedToolDirs(release.root)
	if err != nil {
		return err
	}
	for k, v := range env {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return os.Setenv("PATH", strings.Join(append(dirs, os.Getenv("PATH")), string(os.PathListSeparator)))
}

// managedToolDirs: the directory of each pinned PATH tool's executable under the releases root, and the variables of
// the others. A missing one (fleet-update skipped it) is left out, so the rest still apply. Playwright's pinned executable is its cli.js; the module the browser script loads is index.js beside it.
func managedToolDirs(root string) ([]string, map[string]string, error) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return nil, nil, err
	}
	assets, err := harnessrelease.Tools.Read(filepath.Dir(exe), runtime.GOOS+"-"+runtime.GOARCH)
	if err != nil {
		return nil, nil, fmt.Errorf("managed tool manifest: %w", err)
	}
	dirs, env, err := managedTools(root, assets)
	if python, ok := assets["python"]; ok && isFile(filepath.Join(root, python.Executable("python"))) {
		dir := filepath.Join(filepath.Dir(exe), "deploy", "python-yaml")
		bin := filepath.Join(dir, "bin")
		if isFile(filepath.Join(bin, pythonYAMLCommand)) && isFile(filepath.Join(dir, "lib", "yaml", "__init__.py")) {
			dirs = append(dirs, bin)
		}
	}
	return dirs, env, err
}

func managedTools(root string, assets map[string]harnessrelease.Asset) ([]string, map[string]string, error) {
	var dirs []string
	env := map[string]string{}
	for _, name := range harnessrelease.Tools.Names {
		a, ok := assets[name]
		if !ok {
			continue
		}
		path := filepath.Join(root, a.Executable(name))
		if name == "playwright" {
			path = filepath.Join(filepath.Dir(path), "index.js")
		}
		if !isFile(path) {
			// fleet-update skipped this tool (it failed to install or run here): the host's own copy, if any, stays
			// in use, and toolVersions shows the pinned tool missing.
			log.Printf("release-managed tool %s %s executable missing: left off PATH", name, a.Version)
			continue
		}
		if key, ok := harnessrelease.Tools.Env[name]; ok {
			env[key] = path
		} else if d := filepath.Dir(path); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	return dirs, env, nil
}

// runExecutable: the CLI a run launches. A host qualification run (docs/designs/fleet-host-updates.md, step 4) names a
// proposed pin in its profile (harnessCandidate: {name, asset}); fleet-update of this release stages it into the
// candidate cache with the same checks as a shipped pin, vendor origin included, and the run uses it. Every other run
// uses its release's pin.
func runExecutable(name, fallback string, p any) (string, bool, error) {
	model := launchOf(p).Model
	cand := jAt(p, "harnessCandidate")
	if cand == nil {
		cand = jAt(p, "agentConfig", "harnessCandidate")
	}
	if cand == nil {
		return managedExecutable(name, fallback, model)
	}
	c := typed[harnessCandidate](cand)
	if c.Name != name {
		return "", true, fmt.Errorf("harness candidate is for %s, not %s", c.Name, name)
	}
	if err := harnessrelease.ModelError(name, c.Asset.Version, model); err != nil {
		return "", true, err
	}
	path, err := stagePinnedAsset(context.Background(), harnessrelease.CLIs, name, filepath.Join(envOr("FLEET_DATA_DIR", defaultDataDir()), "candidates"), c.Asset)
	return path, true, err
}

func stagePinnedAsset(ctx context.Context, kind harnessrelease.Kind, name, cache string, asset harnessrelease.Asset) (string, error) {
	release := releaseHarnesses()
	if release.err != nil {
		return "", release.err
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := obs.CommandContext(ctx, filepath.Join(filepath.Dir(exe), "fleet-update"), "stage-candidate", kind.Name, name, cache, enc(asset))
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			label := kind.Name
			if label == harnessrelease.CLIs.Name {
				label = "harness candidate"
			}
			return "", fmt.Errorf("%s %s %s: %s", label, name, asset.Version, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// harnessCandidate: a proposed CLI pin a qualification run uses.
type harnessCandidate struct {
	Name  string               `json:"name"`
	Asset harnessrelease.Asset `json:"asset"`
}

var cliSemver = regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?\b`)

type cliObservation struct {
	info     os.FileInfo
	version  *string
	at       time.Time // the last answered probe
	checked  time.Time // the last finished stat (and probe)
	checking time.Time // a check is running since then (zero: none)
}

var (
	cliObservationsMu sync.Mutex
	cliObservations   = map[string]*cliObservation{}
)

// Probe the release paths as the executor user when a file changes. A failed probe is retried on later polls.
func managedVersions() []contract.HarnessVersion {
	release := releaseHarnesses()
	if len(release.assets) == 0 {
		return nil
	}
	cliObservationsMu.Lock()
	defer cliObservationsMu.Unlock()
	var versions []contract.HarnessVersion
	for _, name := range []string{"codex", "claude", "antigravity"} {
		a := release.assets[name]
		path := filepath.Join(release.root, a.Executable(name))
		versions = append(versions, contract.HarnessVersion{Harness: name, Expected: a.Version, Observed: observeCLIVersion(path)})
	}
	return versions
}

// toolSemver: a tool's version in its --version output ("v26.13.1", "gh version 2.105.0 (2026-11-01)", "jq-1.8.2",
// Chromium's four parts).
var toolSemver = regexp.MustCompile(`[0-9]+\.[0-9]+\.[0-9]+(?:\.[0-9]+)?`)

// releaseTools: this release's host tool pins (config/tool-pins.json), nil while they are off.
var releaseTools = sync.OnceValue(func() map[string]harnessrelease.Asset {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return nil
	}
	assets, _ := harnessrelease.Tools.Read(filepath.Dir(exe), runtime.GOOS+"-"+runtime.GOARCH)
	return assets
})

// toolVersions: each host tool's version (docs/designs/fleet-host-updates.md, Host tools). With tool pins on, the pin and
// the release-managed executable's version; off, the version of the tool on the executor's PATH, with no expected one.
// Probed like the CLIs: once per changed file, in the background, as the executor user.
func toolVersions() []contract.ToolVersion {
	assets := releaseTools()
	root := releaseHarnesses().root
	cliObservationsMu.Lock()
	defer cliObservationsMu.Unlock()
	out := []contract.ToolVersion{}
	for _, name := range harnessrelease.Tools.Names {
		v := contract.ToolVersion{Tool: name}
		if a, ok := assets[name]; ok && root != "" {
			v.Expected = &a.Version
			v.Observed = observeVersion(filepath.Join(root, a.Executable(name)), toolSemver, os.Getenv("PATH"))
		} else if path, err := exec.LookPath(name); err == nil {
			v.Observed = observeVersion(path, toolSemver, os.Getenv("PATH"))
		}
		out = append(out, v)
	}
	return out
}

func observeCLIVersion(path string) *string { return observeVersion(path, cliSemver, "") }

const (
	versionRecheck = 5 * time.Second
	versionStale   = 2 * time.Minute // a check running this long reports the version as unknown
)

// observeVersion: the cached version of the executable at path (caller holds cliObservationsMu). The file check and
// the probe run off the caller (the poll), one at a time per path; a file that changed is probed again. pathEnv is the
// probe's PATH (a tool such as pnpm may need node beside it); a CLI runs with an empty environment.
func observeVersion(path string, re *regexp.Regexp, pathEnv string) *string {
	o := cliObservations[path]
	if o == nil {
		o = &cliObservation{}
		cliObservations[path] = o
	}
	if o.checking.IsZero() && time.Since(o.checked) >= versionRecheck {
		o.checking = time.Now()
		errtrack.Go("harness.version", func() { checkVersion(path, o, re, pathEnv) })
	}
	if !o.checking.IsZero() && time.Since(o.checking) > versionStale {
		return nil
	}
	return o.version
}

// checkVersion: stat path and probe it again when the file changed (or its last probe failed 30 s ago).
func checkVersion(path string, o *cliObservation, re *regexp.Regexp, pathEnv string) {
	stop := slowProbe("version of " + path)
	defer stop()
	info, err := os.Stat(path)
	usable := err == nil && info.Mode().IsRegular() && unix.Access(path, unix.X_OK) == nil
	cliObservationsMu.Lock()
	old := o.info
	same := usable && old != nil && os.SameFile(info, old) && info.Size() == old.Size() && info.Mode() == old.Mode() &&
		info.ModTime().Equal(old.ModTime()) && (o.version != nil || time.Since(o.at) < 30*time.Second)
	if !usable {
		o.info, o.version = nil, nil
	}
	if !usable || same {
		o.checked, o.checking = time.Now(), time.Time{}
		cliObservationsMu.Unlock()
		return
	}
	o.info, o.version, o.at = info, nil, time.Now()
	cliObservationsMu.Unlock()
	probeVersion(path, o, re, pathEnv)
	cliObservationsMu.Lock()
	o.checked, o.checking = time.Now(), time.Time{}
	cliObservationsMu.Unlock()
}

func probeVersion(path string, sample *cliObservation, re *regexp.Regexp, pathEnv string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := obs.CommandContext(ctx, path, "--version")
	cmd.Env = []string{}
	if pathEnv != "" { // a tool shim (corepack, mise, asdf) finds its cache and config under HOME
		cmd.Env = []string{"PATH=" + pathEnv}
		for _, k := range []string{"HOME", "USER"} {
			if v := os.Getenv(k); v != "" {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
	}
	cmd.WaitDelay = time.Second
	o, err := cmd.Output()
	var observed *string
	if err == nil {
		if v := re.FindString(string(o)); v != "" {
			observed = &v
		}
	}
	cliObservationsMu.Lock()
	defer cliObservationsMu.Unlock()
	if cliObservations[path] == sample {
		sample.at = time.Now()
		sample.version = observed
	}
}
