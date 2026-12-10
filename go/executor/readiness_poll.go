package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

const (
	readinessRecheck = 10 * time.Minute

	readinessCheckWorktreeWrite = "worktree-write"
	readinessCheckForgeLogin    = "forge-login"
	readinessCheckClaudeLogin   = "claude-login"

	readinessCauseWorktreeReadOnly = "worktree-root-readonly"
	readinessCauseForgeMissing     = "forge-credentials-missing"
	readinessCauseClaudeLogin      = "claude-login-absent"
)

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

type hostReadinessCache struct {
	mu      sync.Mutex
	targets []contract.HostReadinessTarget
	slots   map[worktreeProbeKey]*worktreeProbeSlot
	probeFn func(sessions, checkoutPath string) error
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
	return e.readinessCache.observeAll(now, e.sessions, versions, registry, targets)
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

	// 2. Forge login readiness for configured project targets and confirmed host-level forge logins.
	seenForge := map[string]bool{}
	seenHostForge := map[string]bool{}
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
		seenHostForge[provider+"|"+forgeHost] = true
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
	// Also emit host-level forge login observations for forges configured in this host's own
	// FLEET_FORGE_CONFIG_DIR / FLEET_FORGE_REPOSITORIES (excluding retired project targets).
	// Emitting not-measured/unknown here lets coordinator reconciliation hold open Problems during
	// transient errors while closing them once a forge is removed from local config or gains a project target.
	localForges := localConfiguredForgeHosts()
	localKeys := make([]string, 0, len(localForges))
	for k := range localForges {
		localKeys = append(localKeys, k)
	}
	sort.Strings(localKeys)
	for _, k := range localKeys {
		if seenHostForge[k] {
			continue
		}
		provider, forgeHost, ok := strings.Cut(k, "|")
		if !ok || provider == "" || forgeHost == "" {
			continue
		}
		seenHostForge[k] = true
		state, checkedAt, since := forgeLoginObserve(provider, forgeHost)
		target := provider + ":" + forgeHost
		entry := contract.HostReadinessEntry{
			Check:  readinessCheckForgeLogin,
			Target: &target,
			State:  state,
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

	// 3. Claude login credential presence on windows-wsl.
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

func localConfiguredForgeHosts() map[string]bool {
	out := map[string]bool{}
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	if filepath.IsAbs(store) {
		if isFile(filepath.Join(store, "hosts.yml")) {
			out["github|github.com"] = true
		}
		for _, h := range glabConfiguredHosts(store) {
			if h != "" {
				out["gitlab|"+strings.ToLower(h)] = true
			}
		}
	}
	for _, raw := range strings.Split(os.Getenv("FLEET_FORGE_REPOSITORIES"), ",") {
		h, _, ok := contract.ParseForgeRepoEntry(raw)
		if !ok || h == "" {
			continue
		}
		h = strings.ToLower(h)
		if h == "github.com" {
			out["github|github.com"] = true
		} else {
			out["gitlab|"+h] = true
		}
	}
	return out
}
