// Package harnessrelease defines the release-managed components shared by fleet-update and fleet-executor
// (docs/designs/fleet-host-updates.md): agent CLIs in config/harness-pins.json and host tools in config/tool-pins.json.
// Each component is a pinned payload per target, cached by digest under its kind's directory of the releases root.
package harnessrelease

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type Asset struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256,omitempty"`
	SHA512  string `json:"sha512,omitempty"`
	Entry   string `json:"entry,omitempty"` // empty for a standalone binary
	kind    string // the cache directory of the component's kind, set by Kind.Read
}

// Kind is one kind of release-managed component: its pin file, cache directory and component names.
type Kind struct {
	Name    string // kind prefix of a component name (for example cli/codex)
	File    string // under the release's config/
	Dir     string // under the releases root
	Names   []string
	Origins map[string]string // per component, the vendor's official download prefix; every pin's URL starts with it
	// Env: components the executor names in an environment variable instead of putting them on PATH (the project
	// browser's Playwright module and Chromium).
	Env map[string]string
}

var (
	CLIs = Kind{Name: "cli", File: "harness-pins.json", Dir: "harnesses", Names: []string{"codex", "claude", "antigravity"},
		Origins: map[string]string{
			"codex":       "https://github.com/openai/codex/releases/download/",
			"claude":      "https://downloads.claude.ai/claude-code-releases/",
			"antigravity": "https://storage.googleapis.com/antigravity-public/antigravity-cli/",
		}}
	// Tools: node before playwright, whose --version needs node on PATH (fleet-update prepares them in this order).
	Tools = Kind{Name: "tool", File: "tool-pins.json", Dir: "tools",
		Names: []string{"node", "pnpm", "gh", "glab", "jq", "rg", "python", "playwright", "chromium"},
		Origins: map[string]string{
			"node":       "https://nodejs.org/dist/",
			"pnpm":       "https://github.com/pnpm/pnpm/releases/download/",
			"gh":         "https://github.com/cli/cli/releases/download/",
			"glab":       "https://gitlab.com/gitlab-org/cli/-/releases/",
			"jq":         "https://github.com/jqlang/jq/releases/download/",
			"rg":         "https://github.com/BurntSushi/ripgrep/releases/download/",
			"python":     "https://github.com/astral-sh/python-build-standalone/releases/download/",
			"playwright": "https://registry.npmjs.org/playwright-core/-/",
			"chromium":   "https://storage.googleapis.com/chrome-for-testing-public/",
		},
		Env: map[string]string{"playwright": "FLEET_PLAYWRIGHT_MODULE", "chromium": "FLEET_BROWSER_EXECUTABLE"}}
	Kinds = []Kind{CLIs, Tools}
)

const (
	NativeBunProject = "cs"
	NativeBunHost    = "pds18-native"
	NativeBunVersion = "1.3.13"
	nativeBunOrigin  = "https://github.com/oven-sh/bun/releases/download/"
)

// ProjectTools can be staged on demand. It is deliberately outside Kinds, which the updater installs for every host.
var ProjectTools = Kind{Name: "project-tool", Dir: "tools", Names: []string{"bun"}, Origins: map[string]string{"bun": nativeBunOrigin}}

func NativeBunAsset() Asset {
	return Asset{
		Version: NativeBunVersion,
		URL:     nativeBunOrigin + "bun-v" + NativeBunVersion + "/bun-linux-x64.zip",
		SHA256:  "79c0771fa8b92c33aae41e15a0e0d307ea99d0e2f00317c71c6c53237a78e25a",
		Entry:   "bun-linux-x64/bun",
	}
}

// KindNamed resolves the kind used by the on-demand installer.
func KindNamed(name string) (Kind, bool) {
	if name == ProjectTools.Name {
		return ProjectTools, true
	}
	for _, k := range Kinds {
		if k.Name == name {
			return k, true
		}
	}
	return Kind{}, false
}

// Candidate validates one proposed asset of component name (a pin under qualification, fleet-host-updates.md step
// 4): the same checks as a shipped pin, and its URL must come from the component's vendor.
func (k Kind) Candidate(name string, a Asset) (Asset, error) {
	if err := k.checked(name, a); err != nil {
		return Asset{}, err
	}
	a.kind = k.Dir
	return a, nil
}

func (k Kind) checked(name string, a Asset) error {
	origin, ok := k.Origins[name]
	if !ok {
		return fmt.Errorf("unknown %s %s", k.Name, name)
	}
	if err := a.validate(); err != nil {
		return err
	}
	if !strings.HasPrefix(a.URL, origin) {
		return fmt.Errorf("%s/%s URL is not from %s", k.Name, name, origin)
	}
	return nil
}

func (a Asset) Digest() string {
	if a.SHA256 != "" {
		return a.SHA256
	}
	return a.SHA512
}

func (a Asset) Dir(name string) string {
	return filepath.Join(cmp.Or(a.kind, CLIs.Dir), name, a.Digest())
}

func (a Asset) Executable(name string) string {
	entry := a.Entry
	if entry == "" {
		entry = name
	}
	return filepath.Join(a.Dir(name), entry)
}

// Pinned answers the kind's pin file of a release as written, enabled or not, without the checks Read makes: what the
// coordinator shows (Changes), not what a host installs. No file: not enabled, no versions.
func (k Kind) Pinned(release string) (enabled bool, versions map[string]map[string]string, err error) {
	data, err := os.ReadFile(filepath.Join(release, "config", k.File))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return k.PinnedIn(data)
}

// PinnedIn reads a pin file's contents (a proposal's, read from its head): enabled and the version per target and
// component.
func (k Kind) PinnedIn(data []byte) (enabled bool, versions map[string]map[string]string, err error) {
	var manifest struct {
		Enabled bool                        `json:"enabled"`
		Targets map[string]map[string]Asset `json:"targets"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false, nil, err
	}
	versions = map[string]map[string]string{}
	for target, assets := range manifest.Targets {
		versions[target] = map[string]string{}
		for name, a := range assets {
			versions[target][name] = a.Version
		}
	}
	return manifest.Enabled, versions, nil
}

// Read returns the managed agent CLIs for target, or nil when this release leaves them to the host.
func Read(release, target string) (map[string]Asset, error) { return CLIs.Read(release, target) }

// Read returns the kind's assets for target, or nil when this release leaves the kind to the host (no file, or
// enabled false). Every component of the kind must be pinned for the target.
func (k Kind) Read(release, target string) (map[string]Asset, error) {
	data, err := os.ReadFile(filepath.Join(release, "config", k.File))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Enabled bool                        `json:"enabled"`
		Targets map[string]map[string]Asset `json:"targets"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, err
	}
	if !manifest.Enabled {
		return nil, nil
	}
	assets := manifest.Targets[target]
	for _, name := range k.Names {
		if err := k.checked(name, assets[name]); err != nil {
			return nil, fmt.Errorf("%s %s: %w", target, name, err)
		}
	}
	if len(assets) != len(k.Names) {
		return nil, fmt.Errorf("%s: unexpected managed %s", target, k.Name)
	}
	for name, a := range assets {
		a.kind = k.Dir
		assets[name] = a
	}
	return assets, nil
}

func (a Asset) validate() error {
	u, err := url.Parse(a.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return errors.New("invalid download URL")
	}
	digest, err := hex.DecodeString(a.Digest())
	if err != nil || (a.SHA256 != "" && (len(digest) != 32 || a.SHA512 != "")) || (a.SHA256 == "" && len(digest) != 64) {
		return errors.New("invalid payload digest")
	}
	if !stableVersion(a.Version) || (a.Entry != "" && (!filepath.IsLocal(a.Entry) || filepath.Clean(a.Entry) != a.Entry || a.Entry == ".")) {
		return errors.New("invalid version or executable path")
	}
	return nil
}

// stableVersion: x.y.z, or w.x.y.z for Chromium.
func stableVersion(v string) bool {
	if _, ok := versionParts(v); ok {
		return true
	}
	fields := strings.Split(v, ".")
	if len(fields) != 4 {
		return false
	}
	for _, f := range fields {
		if n, err := strconv.Atoi(f); err != nil || n < 0 || strconv.Itoa(n) != f {
			return false
		}
	}
	return true
}

func versionParts(v string) ([3]int, bool) {
	var out [3]int
	fields := strings.Split(v, ".")
	if len(fields) != len(out) {
		return out, false
	}
	for i, field := range fields {
		var err error
		out[i], err = strconv.Atoi(field)
		if err != nil || out[i] < 0 {
			return out, false
		}
	}
	return out, true
}

// ClaudeBestUsesOpus reports whether the CLI maps best to Opus regardless of Fable availability.
func ClaudeBestUsesOpus(version string) bool {
	got, known := versionParts(version)
	return known && slices.Compare(got[:], []int{2, 1, 321}) >= 0
}

// ModelError uses only known incompatibilities. Unknown combinations still reach the provider.
func ModelError(name, version, model string) error {
	if name != "codex" || model != "gpt-6.2-sol" {
		return nil
	}
	got, known := versionParts(version)
	bad := [3]int{0, 162, 0}
	if !known {
		return nil
	}
	for i, limit := range bad {
		switch cmp.Compare(got[i], limit) {
		case 1:
			return nil
		case -1:
			return fmt.Errorf("Codex %s cannot run %s", version, model)
		}
	}
	return fmt.Errorf("Codex %s cannot run %s", version, model)
}
