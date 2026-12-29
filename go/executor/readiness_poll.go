package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

const (
	readinessRecheck  = 10 * time.Minute
	webBuildFillPause = 24 * time.Hour  // at most one download per lockfile within it
	webBuildFillWait  = 5 * time.Minute // the longest download

	readinessCheckWorktreeWrite = "worktree-write"
	readinessCheckForgeLogin    = "forge-login"
	readinessCheckClaudeLogin   = "claude-login"
	readinessCheckWebBuild      = "web-build"

	readinessCauseWorktreeReadOnly  = "worktree-root-readonly"
	readinessCauseForgeMissing      = "forge-credentials-missing"
	readinessCauseClaudeLogin       = "claude-login-absent"
	readinessCauseCheckoutMissing   = "checkout-missing"
	readinessCausePnpmUnavailable   = "pnpm-unavailable-in-sandbox"
	readinessCausePnpmStoreEmpty    = "pnpm-store-empty"
	readinessCausePnpmStoreMismatch = "pnpm-store-incomplete"
)

var errCheckoutMissing = errors.New("checkout directory does not exist")

// webBuildProject: the project whose placement reads the web-build entry (taskNeedsWebBuild in go/coordinator). Only its
// store is filled by the check.
const webBuildProject = "fleet"

type worktreeProbeKey struct {
	project, checkout, harness, account string
}

type worktreeProbeSlot struct {
	sig            string
	epoch          uint64
	busy           bool
	checked        time.Time
	measuringSince time.Time
	state          contract.ReadinessProbeState
	detail         string
}

// browserGrantSlot: whether the host grants the project its browser, and since when it says so.
type browserGrantSlot struct {
	granted bool
	since   int64
}

type webBuildProbeKey struct {
	project, checkout, harness string
}

type hostReadinessCache struct {
	mu            sync.Mutex
	targets       []contract.HostReadinessTarget
	slots         map[worktreeProbeKey]*worktreeProbeSlot
	webBuildSlots map[webBuildProbeKey]*worktreeProbeSlot
	webBuildFill  sync.Mutex                  // one store check at a time where a failed one downloads
	browser       map[string]browserGrantSlot // project -> its grant as last read
	probeFn       func(sessions, checkoutPath string) error
}

func (c *hostReadinessCache) setTargets(targets []contract.HostReadinessTarget) {
	cp := slices.Clone(targets)
	if cp == nil {
		cp = []contract.HostReadinessTarget{}
	}
	c.mu.Lock()
	c.targets = cp
	c.mu.Unlock()
}

func (c *hostReadinessCache) getTargets() []contract.HostReadinessTarget {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.targets)
}

func probeDirWritable(dir string) error {
	if dir == "" {
		return errors.New("worktree root is unset")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.New("worktree root is read-only")
	}
	f, err := os.CreateTemp(dir, ".fleet-write-probe-*")
	if err != nil {
		return errors.New("worktree root is read-only")
	}
	name := f.Name()
	_, werr := f.WriteString("ok\n")
	cerr := f.Close()
	rerr := os.Remove(name)
	if werr != nil || cerr != nil || rerr != nil {
		return errors.New("worktree root is read-only")
	}
	return nil
}

func probeWorktreeRootWritable(sessions, checkoutPath string) error {
	if err := probeDirWritable(sessions); err != nil {
		return err
	}
	if checkoutPath != "" {
		// Only a confirmed absence: any other stat error says nothing about the directory.
		if info, err := os.Stat(checkoutPath); errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return errCheckoutMissing
		}
		gitDir := filepath.Join(checkoutPath, ".git")
		if info, err := os.Stat(gitDir); err == nil && info.IsDir() {
			wtDir := filepath.Join(gitDir, "worktrees")
			if winfo, werr := os.Stat(wtDir); werr == nil && winfo.IsDir() {
				if err := probeDirWritable(wtDir); err != nil {
					return err
				}
			} else if err := probeDirWritable(gitDir); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *hostReadinessCache) observeWorktreeWrite(key worktreeProbeKey, sig, sessions, checkoutPath string, now time.Time) contract.HostReadinessEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slots == nil {
		c.slots = map[worktreeProbeKey]*worktreeProbeSlot{}
	}
	slot := c.slots[key]
	if slot == nil {
		slot = &worktreeProbeSlot{}
		c.slots[key] = slot
	}
	if slot.sig != sig {
		slot.sig = sig
		slot.epoch++
		slot.state = ""
		slot.detail = ""
		slot.checked = time.Time{}
		slot.measuringSince = time.Time{}
	}
	if slot.state == "" && slot.measuringSince.IsZero() {
		slot.measuringSince = now
	}
	probe := c.probeFn
	if probe == nil {
		probe = probeWorktreeRootWritable
	}
	if !slot.busy && (slot.state == "" || now.Sub(slot.checked) >= readinessRecheck) {
		slot.busy = true
		epoch := slot.epoch
		errtrack.Go("readiness.worktree-write", func() {
			err := probe(sessions, checkoutPath)
			c.mu.Lock()
			defer c.mu.Unlock()
			slot.busy = false
			if slot.epoch != epoch {
				return
			}
			slot.checked = time.Now()
			slot.measuringSince = time.Time{}
			if err != nil {
				slot.state = contract.ReadinessProbeStateFailed
				slot.detail = "worktree root is read-only"
				if errors.Is(err, errCheckoutMissing) {
					slot.detail = errCheckoutMissing.Error()
				}
			} else {
				slot.state = contract.ReadinessProbeStatePassed
				slot.detail = ""
			}
		})
	}
	entry := contract.HostReadinessEntry{
		Check: readinessCheckWorktreeWrite,
		State: slot.state,
	}
	if key.project != "" {
		p := key.project
		entry.Project = &p
	}
	if key.checkout != "" {
		t := key.checkout
		entry.Target = &t
	}
	if key.harness != "" {
		h := key.harness
		entry.Harness = &h
	}
	if key.account != "" {
		a := key.account
		entry.Account = &a
	}
	if slot.state == "" {
		entry.State = contract.ReadinessProbeStateNotMeasured
		since := slot.measuringSince.UnixMilli()
		entry.Since = &since
		return entry
	}
	checkedAt := slot.checked.UnixMilli()
	entry.CheckedAt = &checkedAt
	if slot.state == contract.ReadinessProbeStateFailed {
		cause := readinessCauseWorktreeReadOnly
		if slot.detail == errCheckoutMissing.Error() {
			cause = readinessCauseCheckoutMissing
		}
		entry.Cause = &cause
		if slot.detail != "" {
			d := slot.detail
			entry.Detail = &d
		}
	}
	return entry
}

func harnessVersionString(versions []contract.HarnessVersion, harness string) string {
	for _, v := range versions {
		if v.Harness == harness && v.Observed != nil {
			return *v.Observed
		}
	}
	return ""
}

// observeReadiness computes the periodic and dependency-driven measured readiness entries
// for this host, keyed by (project, harness, account, check).
func (e *executor) observeReadiness(versions []contract.HarnessVersion) []contract.HostReadinessEntry {
	now := time.Now()
	targets := e.readinessCache.getTargets()
	registry, _ := readRegistry()
	out := e.readinessCache.observeAll(now, e.sessions, versions, registry, targets)
	return append(out, e.readinessCache.observeWebBuildEntries(now, e.sessions, e.root, runtime.GOOS, os.Getenv("PATH"), executorUserHome(), registry, targets)...)
}

func executorUserHome() string {
	if h := os.Getenv("FLEET_USER_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func projectCacheDirPath(root, project string) string {
	if root == "" || project == "" {
		return ""
	}
	c, err := canon(root)
	if err != nil {
		c = filepath.Clean(root)
	}
	sum := sha256.Sum256([]byte(project))
	return filepath.Join(c, "go-cache", hex.EncodeToString(sum[:]))
}

// sandboxPnpmPath returns the first executable pnpm on pathEnv reachable inside harness's sandbox.
// On Linux/WSL, Antigravity's terminal sandbox replaces $HOME with a minimal tmpfs and does not
// mount ~/releases/tools or ~/.local/share/fleet/tools, so pnpm under $HOME (outside ~/.local/go)
// is invisible to the agent.
func sandboxPnpmPath(harness, goos, pathEnv, home string) string {
	var canonHome, canonGoDir string
	if goos == "linux" && harness == "antigravity" && home != "" {
		canonHome = canonPath(home)
		canonGoDir = filepath.Join(canonHome, ".local", "go")
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, "pnpm")
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Mode().Perm()&0o111 == 0 {
			continue
		}
		if canonHome != "" {
			cp := canonPath(p)
			if under(cp, canonHome) && !under(cp, canonGoDir) {
				continue
			}
		}
		return p
	}
	return ""
}

func dirNonEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return err == nil && len(names) > 0
}

func pnpmStoreHasEntries(versionDir string) bool {
	for _, sub := range []string{"files", "index"} {
		if !dirNonEmpty(filepath.Join(versionDir, sub)) {
			return false
		}
	}
	return true
}

func pnpmStorePopulated(dir string) bool {
	if dir == "" {
		return false
	}
	if pnpmStoreHasEntries(dir) {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, ent := range entries {
		if ent.IsDir() && strings.HasPrefix(ent.Name(), "v") && pnpmStoreHasEntries(filepath.Join(dir, ent.Name())) {
			return true
		}
	}
	return false
}

func webBuildStoreDirs(dataDir, project, harness, goos, home string) []string {
	var dirs []string
	add := func(dir string) {
		if dir != "" && pnpmStorePopulated(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if cache := projectCacheDirPath(dataDir, project); cache != "" {
		add(filepath.Join(cache, "pnpm-store"))
	}
	if home == "" || (goos == "linux" && harness == "antigravity") {
		return dirs
	}
	add(filepath.Join(home, ".local", "share", "pnpm", "store"))
	if goos == "darwin" {
		add(filepath.Join(home, "Library", "pnpm", "store"))
	}
	return dirs
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// webBuildFile reads a dependency file as a new run gets it: from the checkout's origin/main, which runs start from. The
// checkout's own branch may be weeks older. A checkout without that ref gives its own file.
func webBuildFile(checkout, name string) ([]byte, error) {
	if _, err := boundedOutput(hardenedGit("-C", checkout, "rev-parse", "--verify", "--quiet", "origin/main^{commit}").Cmd, probeWait); err != nil {
		return os.ReadFile(filepath.Join(checkout, name))
	}
	return boundedOutput(hardenedGit("-C", checkout, "show", "origin/main:"+name).Cmd, probeWait)
}

// verifyPnpmStore runs pnpm install --offline --frozen-lockfile --ignore-scripts in a temporary directory holding
// package.json, pnpm-lock.yaml and optional pnpm-workspace.yaml of webBuildFile, to verify that at least one reachable
// offline store satisfies the lockfile. When none does, fill (nil: no download) may fill one from there.
func verifyPnpmStore(checkout, pnpmPath string, storeDirs []string, fill func(dir string) error) error {
	tmp, err := os.MkdirTemp("", "fleet-web-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, name := range []string{"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml"} {
		b, err := webBuildFile(checkout, name)
		if err == nil {
			err = os.WriteFile(filepath.Join(tmp, name), b, 0o600)
		}
		if err != nil && name != "pnpm-workspace.yaml" {
			return err
		}
	}
	lastErr := errors.New("no offline pnpm store available")
	for _, store := range storeDirs {
		ctx, cancel := context.WithTimeout(context.Background(), probeWait)
		c := cleanCmdContext(ctx, pnpmPath, "install", "--offline", "--frozen-lockfile", "--ignore-scripts", "--store-dir", store)
		c.Dir = tmp
		err := toolProbe(ctx, c.Cmd)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	if fill == nil {
		return lastErr
	}
	if err := os.RemoveAll(filepath.Join(tmp, "node_modules")); err != nil {
		return err
	}
	return fill(tmp)
}

// fillProjectPnpmStore downloads the packages of dir's lockfile into the project's own pnpm store. It does less than a
// run's own pnpm install --frozen-lockfile: no package script, no .pnpmfile.cjs and no other pnpm version runs. The
// stamp <root>/web-build-fill/<lockfile digest> allows one try per webBuildFillPause, also over executor restarts, and
// keeps the outcome, which is the error of the checks until the next try.
func fillProjectPnpmStore(root, project, pnpmPath, dir string) error {
	lock, err := fileSHA256(filepath.Join(dir, "pnpm-lock.yaml"))
	if err != nil {
		return err
	}
	stamp := filepath.Join(root, "web-build-fill", lock)
	if st, err := os.Stat(stamp); err == nil && time.Since(st.ModTime()) < webBuildFillPause {
		outcome, err := os.ReadFile(stamp)
		if err != nil {
			return err
		}
		return errors.New(string(outcome))
	}
	cache, err := projectCacheRoot(root, project)
	if err != nil {
		return err
	}
	store := filepath.Join(cache, "pnpm-store")
	if err := os.Mkdir(store, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if !realDirectory(store) {
		return errors.New("the project's pnpm store is not a directory")
	}
	if err := os.MkdirAll(filepath.Dir(stamp), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(stamp, []byte("the last download did not end"), 0o600); err != nil {
		return err
	}
	var out bytes.Buffer
	c := cleanCmd(pnpmPath, "install", "--frozen-lockfile", "--ignore-scripts", "--ignore-pnpmfile",
		"--config.manage-package-manager-versions=false", "--store-dir", store)
	c.Dir, c.Stdout, c.Stderr = dir, &out, &out
	failed := boundedRunContext(context.Background(), c.Cmd, webBuildFillWait)
	outcome := "the last download ended well, but the store does not satisfy the lockfile"
	if failed != nil {
		said := strings.Join(strings.Fields(contract.RedactSecrets(out.String())), " ")
		if len(said) > toolErrorMax {
			said = strings.ToValidUTF8(said[len(said)-toolErrorMax:], "")
		}
		outcome = strings.TrimSpace("the last download failed: " + failed.Error() + " " + said)
		failed = errors.New(outcome)
	}
	return errors.Join(failed, os.WriteFile(stamp, []byte(outcome), 0o600))
}

// readyWebBuildWorkspaces returns exact workspace target keys ("workspace:<session>" or
// "workspace:<session>/<workspaceDir>") under sessions whose worktree already has
// node_modules/.pnpm/lock.yaml matching lockHash, so a returning continuation for that exact
// workspace can run app:build even when the host's offline pnpm store is empty or incomplete.
func readyWebBuildWorkspaces(sessions, lockHash string) []string {
	if sessions == "" || lockHash == "" {
		return nil
	}
	matchesLock := func(worktree string) bool {
		wtLock, err := fileSHA256(filepath.Join(worktree, "pnpm-lock.yaml"))
		if err != nil || wtLock != lockHash {
			return false
		}
		installedLock, err := fileSHA256(filepath.Join(worktree, "node_modules", ".pnpm", "lock.yaml"))
		return err == nil && installedLock == wtLock
	}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return nil
	}
	var targets []string
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		sid := ent.Name()
		sdir := filepath.Join(sessions, sid)
		if matchesLock(filepath.Join(sdir, "worktree")) {
			targets = append(targets, "workspace:"+sid)
		}
		wsEntries, err := os.ReadDir(filepath.Join(sdir, "workspaces"))
		if err != nil {
			continue
		}
		for _, ws := range wsEntries {
			if !ws.IsDir() {
				continue
			}
			if matchesLock(filepath.Join(sdir, "workspaces", ws.Name(), "worktree")) {
				targets = append(targets, "workspace:"+sid+"/"+ws.Name())
			}
		}
	}
	sort.Strings(targets)
	return targets
}

// observeWebBuildEntries reports per-(project, checkout, harness) offline pnpm web-build readiness
// for pnpm projects bound to this host: whether pnpm is reachable inside the harness sandbox and
// a reachable offline pnpm store satisfies pnpm-lock.yaml of the checkout's origin/main (webBuildFile).
func (c *hostReadinessCache) observeWebBuildEntries(
	now time.Time,
	sessions, dataDir, goos, pathEnv, home string,
	registry map[string]registryEntry,
	targets []contract.HostReadinessTarget,
) []contract.HostReadinessEntry {
	harnesses := []string{"antigravity", "claude", "codex"}
	for _, b := range registry {
		if b.Harness != "" && !slices.Contains(harnesses, b.Harness) {
			harnesses = append(harnesses, b.Harness)
		}
	}
	sort.Strings(harnesses)

	seen := map[string]bool{}
	activeKeys := map[webBuildProbeKey]bool{}
	ts := now.UnixMilli()
	var out []contract.HostReadinessEntry
	for _, t := range targets {
		checkout := ""
		if t.CheckoutPath != nil {
			checkout = *t.CheckoutPath
		}
		if t.Project == "" || checkout == "" {
			continue
		}
		key := t.Project + "|" + checkout
		if seen[key] {
			continue
		}
		seen[key] = true
		if !isFile(filepath.Join(checkout, "pnpm-lock.yaml")) {
			continue
		}
		lock, err := webBuildFile(checkout, "pnpm-lock.yaml")
		if err != nil {
			continue
		}
		lockHash := sha(lock)
		for _, h := range harnesses {
			proj, target, harness := t.Project, checkout, h
			pk := webBuildProbeKey{project: t.Project, checkout: checkout, harness: h}
			activeKeys[pk] = true
			pnpmPath := sandboxPnpmPath(h, goos, pathEnv, home)
			if pnpmPath == "" {
				cause := readinessCausePnpmUnavailable
				detail := "pnpm unavailable in " + h + " sandbox"
				out = append(out, contract.HostReadinessEntry{
					Project: &proj, Target: &target, Harness: &harness,
					Check: readinessCheckWebBuild, State: contract.ReadinessProbeStateFailed,
					Cause: &cause, Detail: &detail, CheckedAt: &ts,
				})
				continue
			}
			storeDirs := webBuildStoreDirs(dataDir, t.Project, h, goos, home)
			var entry contract.HostReadinessEntry
			if len(storeDirs) == 0 && t.Project != webBuildProject {
				cause := readinessCausePnpmStoreEmpty
				detail := "offline pnpm store empty for " + t.Project
				entry = contract.HostReadinessEntry{
					Project: &proj, Target: &target, Harness: &harness,
					Check: readinessCheckWebBuild, State: contract.ReadinessProbeStateFailed,
					Cause: &cause, Detail: &detail, CheckedAt: &ts,
				}
			} else {
				sig := lockHash + "|" + pnpmPath + "|" + strings.Join(storeDirs, ",")
				entry = c.observeWebBuildProbe(pk, sig, dataDir, pnpmPath, storeDirs, now)
			}
			out = append(out, entry)
			if entry.State == contract.ReadinessProbeStateFailed {
				for _, wsTarget := range readyWebBuildWorkspaces(sessions, lockHash) {
					wt := wsTarget
					out = append(out, contract.HostReadinessEntry{
						Project: &proj, Target: &wt, Harness: &harness,
						Check: readinessCheckWebBuild, State: contract.ReadinessProbeStatePassed,
						CheckedAt: &ts,
					})
				}
			}
		}
	}
	c.mu.Lock()
	for k := range c.webBuildSlots {
		if !activeKeys[k] {
			delete(c.webBuildSlots, k)
		}
	}
	c.mu.Unlock()
	return out
}

func (c *hostReadinessCache) observeWebBuildProbe(
	key webBuildProbeKey,
	sig, dataDir, pnpmPath string,
	storeDirs []string,
	now time.Time,
) contract.HostReadinessEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.webBuildSlots == nil {
		c.webBuildSlots = map[webBuildProbeKey]*worktreeProbeSlot{}
	}
	slot := c.webBuildSlots[key]
	if slot == nil {
		slot = &worktreeProbeSlot{}
		c.webBuildSlots[key] = slot
	}
	if slot.sig != sig {
		slot.sig = sig
		slot.epoch++
		slot.state = ""
		slot.detail = ""
		slot.checked = time.Time{}
		slot.measuringSince = time.Time{}
	}
	if slot.state == "" && slot.measuringSince.IsZero() {
		slot.measuringSince = now
	}
	if !slot.busy && (slot.state == "" || now.Sub(slot.checked) >= readinessRecheck) {
		slot.busy = true
		epoch := slot.epoch
		dirsCopy := slices.Clone(storeDirs)
		var fill func(dir string) error
		if key.project == webBuildProject {
			fill = func(dir string) error { return fillProjectPnpmStore(dataDir, key.project, pnpmPath, dir) }
		}
		errtrack.Go("readiness.web-build", func() {
			if fill != nil {
				c.webBuildFill.Lock()
				defer c.webBuildFill.Unlock()
				// Another harness's check may have filled the project's store since the listing.
				if dir := filepath.Join(projectCacheDirPath(dataDir, key.project), "pnpm-store"); pnpmStorePopulated(dir) && !slices.Contains(dirsCopy, dir) {
					dirsCopy = append(dirsCopy, dir)
				}
			}
			err := verifyPnpmStore(key.checkout, pnpmPath, dirsCopy, fill)
			c.mu.Lock()
			defer c.mu.Unlock()
			slot.busy = false
			if slot.epoch != epoch {
				return
			}
			slot.checked = time.Now()
			slot.measuringSince = time.Time{}
			if err != nil {
				slot.state = contract.ReadinessProbeStateFailed
				slot.detail = "offline pnpm store does not satisfy pnpm-lock.yaml for " + key.project
				if fill != nil {
					slot.detail += ": " + err.Error()
				}
			} else {
				slot.state = contract.ReadinessProbeStatePassed
				slot.detail = ""
			}
		})
	}
	proj, target, harness := key.project, key.checkout, key.harness
	entry := contract.HostReadinessEntry{
		Project: &proj, Target: &target, Harness: &harness,
		Check: readinessCheckWebBuild, State: slot.state,
	}
	if slot.state == "" {
		entry.State = contract.ReadinessProbeStateNotMeasured
		since := slot.measuringSince.UnixMilli()
		entry.Since = &since
		return entry
	}
	checkedAt := slot.checked.UnixMilli()
	entry.CheckedAt = &checkedAt
	if slot.state == contract.ReadinessProbeStateFailed {
		cause := readinessCausePnpmStoreMismatch
		entry.Cause = &cause
		if slot.detail != "" {
			d := slot.detail
			entry.Detail = &d
		}
	}
	return entry
}

func (c *hostReadinessCache) observeAll(
	now time.Time,
	sessions string,
	versions []contract.HarnessVersion,
	registry map[string]registryEntry,
	targets []contract.HostReadinessTarget,
) []contract.HostReadinessEntry {
	var out []contract.HostReadinessEntry

	// Sort account names for deterministic output.
	accounts := make([]string, 0, len(registry))
	for name := range registry {
		accounts = append(accounts, name)
	}
	sort.Strings(accounts)

	// 1. Worktree-root write access for codex and claude.
	activeKeys := map[worktreeProbeKey]bool{}
	for _, name := range accounts {
		b := registry[name]
		if (b.Harness != "codex" && b.Harness != "claude") || b.Readiness != "ready" {
			continue
		}
		ver := harnessVersionString(versions, b.Harness)
		if len(targets) == 0 {
			key := worktreeProbeKey{project: "", harness: b.Harness, account: name}
			activeKeys[key] = true
			sig := sessions + "||" + b.Executable + "|" + ver
			out = append(out, c.observeWorktreeWrite(key, sig, sessions, "", now))
			continue
		}
		for _, t := range targets {
			checkout := ""
			if t.CheckoutPath != nil {
				checkout = *t.CheckoutPath
			}
			key := worktreeProbeKey{project: t.Project, checkout: checkout, harness: b.Harness, account: name}
			if activeKeys[key] {
				continue
			}
			activeKeys[key] = true
			sig := sessions + "|" + checkout + "|" + b.Executable + "|" + ver
			out = append(out, c.observeWorktreeWrite(key, sig, sessions, checkout, now))
		}
	}
	// Prune stale cache slots for removed accounts or projects.
	c.mu.Lock()
	for k := range c.slots {
		if !activeKeys[k] {
			delete(c.slots, k)
		}
	}
	c.mu.Unlock()

	// 2. Forge login readiness for configured project targets (aligned with Access forge rows).
	seenForge := map[string]bool{}
	for _, t := range targets {
		if t.Forge == nil || *t.Forge == "" || t.ForgeHost == nil || *t.ForgeHost == "" {
			continue
		}
		provider := strings.ToLower(*t.Forge)
		forgeHost := strings.ToLower(*t.ForgeHost)
		dedup := t.Project + "|" + provider + "|" + forgeHost
		if seenForge[dedup] {
			continue
		}
		seenForge[dedup] = true
		state, checkedAt, since := forgeLoginObserve(provider, forgeHost)
		proj := t.Project
		target := provider + ":" + forgeHost
		entry := contract.HostReadinessEntry{
			Project: &proj,
			Check:   readinessCheckForgeLogin,
			Target:  &target,
			State:   state,
		}
		if state == contract.ReadinessProbeStateNotMeasured && since > 0 {
			entry.Since = &since
		} else if checkedAt > 0 {
			entry.CheckedAt = &checkedAt
		}
		if state == contract.ReadinessProbeStateFailed {
			cause := readinessCauseForgeMissing
			entry.Cause = &cause
		}
		out = append(out, entry)
	}

	// 3. Browser grant of the projects that depend on this host for it. Read on every snapshot, so a grant the owner
	// adds counts at the next poll.
	grants := map[string]browserGrantSlot{}
	for _, t := range targets {
		if _, seen := grants[t.Project]; seen || t.Browser == nil || !*t.Browser {
			continue
		}
		proj, checkedAt := t.Project, now.UnixMilli()
		c.mu.Lock()
		slot, known := c.browser[proj]
		c.mu.Unlock()
		if granted := hostGrantsBrowser(proj); !known || slot.granted != granted {
			slot = browserGrantSlot{granted: granted, since: checkedAt}
		}
		grants[proj] = slot
		entry := contract.HostReadinessEntry{Project: &proj, Check: contract.ReadinessCheckBrowserGrant,
			State: contract.ReadinessProbeStatePassed, CheckedAt: &checkedAt, Since: &slot.since}
		if !slot.granted {
			cause := contract.BrowserNotGranted
			entry.State, entry.Cause = contract.ReadinessProbeStateFailed, &cause
		}
		out = append(out, entry)
	}
	c.mu.Lock()
	c.browser = grants
	c.mu.Unlock()

	// 4. Claude login credential presence on windows-wsl.
	if pl, err := claudePlacementHere(); err == nil && pl == "windows-wsl" {
		for _, name := range accounts {
			b := registry[name]
			if b.Harness != "claude" || b.NativeHome == "" {
				continue
			}
			h := "claude"
			acc := name
			ts := now.UnixMilli()
			entry := contract.HostReadinessEntry{
				Harness:   &h,
				Account:   &acc,
				Check:     readinessCheckClaudeLogin,
				CheckedAt: &ts,
			}
			if isFile(filepath.Join(b.NativeHome, ".credentials.json")) {
				entry.State = contract.ReadinessProbeStatePassed
			} else {
				entry.State = contract.ReadinessProbeStateFailed
				cause := readinessCauseClaudeLogin
				entry.Cause = &cause
			}
			out = append(out, entry)
		}
	}

	return out
}
