// Host cleanup (docs/designs/fleet-host-cleanup.md): every process a run starts carries the run marker
// (FLEET_EXECUTION_ID plus FLEET_EXECUTION_OWNER, this executor's data directory) and the run's own TMPDIR. At run end
// and at executor start, marked processes of runs that are not live are killed and run temporary directories removed;
// every hour, session directories nothing needs any more go and, with FLEET_TMP_SWEEP=owned, old entries of /tmp the
// executor user owns. Each pass that removed something writes one host.cleanup span.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

const (
	runMarkerKey = "FLEET_EXECUTION_ID"
	runOwnerKey  = "FLEET_EXECUTION_OWNER"
)

// runTempDir: the run's TMPDIR, under the executor's private data directory.
func runTempDir(root, execution string) string { return filepath.Join(root, "run-tmp", execution) }

// markRun sets the run marker and creates the run's TMPDIR (mode 0700).
func markRun(cmd *exec.Cmd, root, execution string) error {
	d := runTempDir(root, execution)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	setEnv(cmd, runMarkerKey, execution)
	setEnv(cmd, runOwnerKey, root)
	setEnv(cmd, "TMPDIR", d)
	return nil
}

type markedProc struct {
	pid              int
	ident, execution string
}

// markedProcesses reads live processes carrying this executor's run marker and their incarnations.
// An empty execution includes all runs. An unreadable identity leaves matching live work unconfirmed.
func markedProcesses(root, execution string) ([]markedProc, error) {
	table, err := settledProcesses()
	if err != nil {
		return nil, err
	}
	var out []markedProc
	var scanErr error
	for _, p := range table {
		if p.pid == os.Getpid() || strings.HasPrefix(p.stat, "Z") {
			continue
		}
		if owner, ok := processEnv(p.pid, runOwnerKey); !ok || owner != root {
			continue
		}
		ex, ok := processEnv(p.pid, runMarkerKey)
		if !ok || execution != "" && ex != execution {
			continue
		}
		if id, err := identity(p.pid); err == nil {
			out = append(out, markedProc{p.pid, id, ex})
		} else if scanErr == nil && !errors.Is(syscall.Kill(p.pid, 0), syscall.ESRCH) {
			scanErr = identityUnknown{p.pid, err}
		}
	}
	return out, scanErr
}

// killMarked: SIGTERM (so a database shuts down and frees its shared memory), up to 3 s to leave, then SIGKILL; each
// signal bound to the listed incarnation. Shared memory segments the killed processes created or last used are then
// removed. Answers how many processes were signalled.
func killMarked(ps []markedProc) int {
	n := 0
	for _, p := range ps {
		if signalOwned(p.pid, p.ident, syscall.SIGTERM) == nil {
			n++
		}
	}
	for i := 0; i < 30; i++ {
		alive := false
		for _, p := range ps {
			alive = alive || !gone(p.pid, p.ident)
		}
		if !alive {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	pids := map[string]bool{}
	for _, p := range ps {
		pids[strconv.Itoa(p.pid)] = true
		if !gone(p.pid, p.ident) {
			_ = signalOwned(p.pid, p.ident, syscall.SIGKILL)
		}
	}
	removeSharedMemory(pids)
	return n
}

// removeSharedMemory: SysV segments whose creator or last user is one of pids (ipcs -m -p: Linux "shmid owner cpid
// lpid", macOS "m ID KEY MODE OWNER GROUP CPID LPID").
func removeSharedMemory(pids map[string]bool) {
	if len(pids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := obs.CommandContext(ctx, "/usr/bin/ipcs", "-m", "-p").Output()
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		var id, cpid, lpid string
		switch {
		case len(f) >= 8 && f[0] == "m":
			id, cpid, lpid = f[1], f[6], f[7]
		case len(f) >= 4:
			if _, err := strconv.Atoi(f[0]); err != nil {
				continue
			}
			id, cpid, lpid = f[0], f[2], f[3]
		default:
			continue
		}
		if pids[cpid] || pids[lpid] {
			_ = obs.CommandContext(ctx, "/usr/bin/ipcrm", "-m", id).Run()
		}
	}
}

type cleanupLedger struct {
	processes, dirs                          int
	bytes                                    int64
	registrationsReleased, registrationsKept int
	byCategory                               map[string]int64 // bytes freed per bounded directory (cache_sweep.go)
	fstrim                                   string           // "", "ok", "missing", "refused" or "failed": WSL volume trim after freeing bytes
	fstrimReason                             string           // why fstrim is not "ok"
}

// freed adds bytes freed from one category.
func (c *cleanupLedger) freed(category string, n int64) {
	if c.byCategory == nil {
		c.byCategory = map[string]int64{}
	}
	c.byCategory[category] += n
	c.bytes += n
}

// record writes one host.cleanup span when the pass removed something.
func (c cleanupLedger) record(trigger string) {
	if c.processes == 0 && c.dirs == 0 && c.bytes == 0 && c.registrationsReleased == 0 && c.registrationsKept == 0 && c.fstrim == "" {
		return
	}
	_, s := obs.Start(context.Background(), "host.cleanup", obs.KindCheck)
	s.Set("fleet.cleanup.trigger", trigger)
	s.Set("fleet.cleanup.processes", strconv.Itoa(c.processes))
	s.Set("fleet.cleanup.dirs", strconv.Itoa(c.dirs))
	s.Set("fleet.cleanup.bytes", strconv.FormatInt(c.bytes, 10))
	for category, n := range c.byCategory {
		s.Set("fleet.cleanup.bytes."+category, strconv.FormatInt(n, 10))
	}
	if c.fstrim != "" {
		s.Set("fleet.cleanup.fstrim", c.fstrim)
	}
	if c.fstrimReason != "" {
		s.Set("fleet.cleanup.fstrim_reason", c.fstrimReason)
	}
	if trigger == "sweep" {
		s.Set("fleet.cleanup.registrations_released", strconv.Itoa(c.registrationsReleased))
		s.Set("fleet.cleanup.registrations_kept", strconv.Itoa(c.registrationsKept))
	}
	s.End(nil)
}

// removeDir removes a directory tree and adds it to the ledger.
func (c *cleanupLedger) removeDir(d string) error {
	size := treeSize(d)
	if err := removeTree(d); err != nil {
		return err
	}
	c.dirs++
	c.bytes += size
	return nil
}

// removeTree: os.RemoveAll, and once more after making every folder writable: a Go module cache (GOMODCACHE) is
// read-only, so a plain RemoveAll leaves it in place.
func removeTree(d string) error {
	if os.RemoveAll(d) == nil {
		return nil
	}
	_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(d)
}

func treeSize(d string) int64 {
	size, _ := measureTree(d)
	return size
}

func measureTree(d string) (int64, bool) { return measureTreeFiles(d, nil) }

func measureTreeFiles(d string, observe func(string, int64, bool)) (int64, bool) {
	var n int64
	complete := true
	_ = filepath.WalkDir(d, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			complete = false
		} else if e.IsDir() {
			if observe != nil && path != d {
				observe(strings.TrimPrefix(path, d+string(filepath.Separator)), 0, true)
			}
		} else {
			i, err := e.Info()
			if err != nil {
				complete = false
			} else {
				n += i.Size()
				if observe != nil {
					observe(strings.TrimPrefix(path, d+string(filepath.Separator)), i.Size(), false)
				}
			}
		}
		return nil
	})
	return n, complete
}

// cleanupRun: after a run's owned tree is killed, its marked processes that escaped it (double fork, setsid) are
// killed and its TMPDIR removed. Returns the number signalled and any unresolved scan or process.
func cleanupRun(root, execution string) (int, error) {
	var c cleanupLedger
	mine, scanErr := markedProcesses(root, execution)
	c.processes = killMarked(mine)
	for _, p := range mine {
		if scanErr == nil && !gone(p.pid, p.ident) {
			scanErr = errors.New("escaped process cleanup unconfirmed")
			break
		}
	}
	d := runTempDir(root, execution)
	if _, err := os.Lstat(d); err == nil {
		// The run's own directory is expected: only what it held counts.
		c.bytes += treeSize(d)
		_ = removeTree(d)
	}
	if captures := browserCaptureDir(root, execution); !strings.HasPrefix(captures, d+string(filepath.Separator)) {
		if _, err := os.Lstat(captures); err == nil {
			c.bytes += treeSize(captures)
			_ = removeTree(captures)
		}
	}
	if c.processes > 0 || c.bytes > 0 {
		c.dirs = max(c.dirs, 1)
	}
	c.record("run-end")
	return c.processes, scanErr
}

// cleanupAtStart: after reconcileProcesses, every marked process and run TMPDIR of an execution that is not still
// unresolved is a leftover of an earlier executor.
func cleanupAtStart(root string, unresolved map[string]bool) {
	var c cleanupLedger
	if ps, _ := markedProcesses(root, ""); len(ps) > 0 {
		var left []markedProc
		for _, p := range ps {
			if !unresolved[p.execution] {
				left = append(left, p)
			}
		}
		c.processes = killMarked(left)
	}
	dirs, _ := filepath.Glob(filepath.Join(root, "run-tmp", "*"))
	captures, _ := filepath.Glob(filepath.Join(root, "shell-guard", "captures", "*"))
	dirs = append(dirs, captures...)
	for _, d := range dirs {
		if !unresolved[filepath.Base(d)] {
			c.removeDir(d)
		}
	}
	c.record("start")
}

// startSweep: at start and every hour, remove session directories nothing needs any more (sweepSessions) and, with
// FLEET_TMP_SWEEP=owned (a host whose executor has a user of its own), top-level entries of /tmp the executor user owns.
// Both use FLEET_TMP_SWEEP_AGE_HOURS (1): nothing in the entry changed for that long.
func (e *executor) startSweep() {
	roots := e.sessionSweepRoots()
	tmp := os.Getenv("FLEET_TMP_SWEEP") == "owned"
	ctx := e.baseCtx()
	errtrack.Go("cleanup.sweep", func() {
		for ctx.Err() == nil {
			_, turn := obs.Start(ctx, "pass.cleanup-sweep", obs.KindPass)
			diagnostic := e.newInventoryDiagnostic()
			c := e.sweepLocal(roots, tmp, diagnostic, 0)
			if ctx.Err() == nil {
				c.add(e.inventoryPass(roots, tmp, diagnostic))
			}
			c.record("sweep")
			turn.End(nil)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	})
}

func (e *executor) sessionSweepRoots() []string {
	roots := []string{e.sessions}
	if legacy := filepath.Join(e.root, "sessions"); legacy != e.sessions {
		roots = append(roots, legacy)
	}
	return roots
}

// tier is the deepest eviction tier of the free-space reserve (cache_sweep.go); the hourly sweep passes 0.
func (e *executor) sweepLocal(roots []string, tmp bool, diagnostic *inventoryDiagnostic, tier int) cleanupLedger {
	now := time.Now()
	age := time.Duration(setting("FLEET_TMP_SWEEP_AGE_HOURS", 1)) * time.Hour
	c := sweepSessionRoots(roots, age, now, diagnostic, func(path string, st fs.FileInfo, gone string) contract.InventorySweepOutcome {
		e.cleanupMu.Lock()
		defer e.cleanupMu.Unlock()
		if block := e.sessionCleanupBlock(filepath.Base(path)); block != "" {
			if block == contract.InventoryOutcomeJournalReadError {
				return contract.InventorySweepOutcomeJournalReadError
			}
			return contract.InventorySweepOutcomeBusy
		}
		if err := e.proveSweepOutputs(path); err != nil {
			return contract.InventorySweepOutcomeProtected
		}
		return quarantineSweepDir(path, st, gone)
	})
	c.add(e.sweepLegacyGoCaches(roots))
	c.add(e.sweepAccountGoCaches(accountHomes()))
	c.add(trimSharedGoCaches(e.root, time.Duration(setting("FLEET_GO_CACHE_TRIM_AGE_HOURS", 24))*time.Hour, now))
	c.add(e.evictForReserve(e.root, tier))
	c.add(e.sweepWorktreeRegistrations(roots))
	if tmp {
		c.add(sweepTmp("/tmp", age, now))
	}
	c.trimVolume(e.root)
	return c
}

// A legacy Go cache is disposable even when its worktree has to stay. The
// journal guard also protects workers started before the shared-cache release.
func (e *executor) sweepLegacyGoCaches(roots []string) cleanupLedger {
	var c cleanupLedger
	for _, root := range roots {
		sessions, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, session := range sessions {
			if !session.IsDir() || strings.HasPrefix(session.Name(), ".") {
				continue
			}
			dirs, err := sessionWorkspaceDirs(filepath.Join(root, session.Name()))
			if err != nil {
				continue
			}
			for _, dir := range dirs {
				cache := filepath.Join(dir, "go-cache")
				if !realDirectory(cache) || !e.insideDirs(dir) {
					continue
				}
				e.cleanupMu.Lock()
				if !e.sessionBusy(session.Name()) {
					if err := c.removeDir(cache); err != nil {
						diagnostic := fmt.Errorf("legacy Go cache removal failed")
						_, span := obs.Start(e.baseCtx(), "host.cleanup", obs.KindCheck)
						span.Set("fleet.cleanup.trigger", "legacy-go-cache")
						span.End(diagnostic)
					}
				}
				e.cleanupMu.Unlock()
			}
		}
	}
	return c
}

// legacyAccountGoCache: where a Go build without GOCACHE wrote under a launch home. The ".cache" parent and the
// "go-build" leaf must both be real directories, so a link never leads the removal outside the home.
func legacyAccountGoCache(home string) (string, bool) {
	parent := filepath.Join(home, ".cache")
	cache := filepath.Join(parent, "go-build")
	return cache, realDirectory(home) && realDirectory(parent) && realDirectory(cache)
}

// accountHome: one launch home of a named host account (the registry key is the owner).
type accountHome struct{ owner, home string }

// accountHomes: every launch home of every named host account: Home, and the CredentialHome only for a native-current
// Claude or ACP login, the one case that launches with HOME there (harness_command.go). Unknown (no registry) is none.
func accountHomes() []accountHome {
	reg, err := readRegistry()
	if err != nil {
		return nil
	}
	var homes []accountHome
	for _, name := range sortedKeysOf(reg) {
		x := reg[name]
		list := []string{x.Home}
		if x.CredentialAuthority == "native-current" && (isACP(x.Harness) || x.Harness == "claude") {
			list = append(list, x.CredentialHome)
		}
		for _, h := range list {
			if filepath.IsAbs(h) && !slices.Contains(homes, accountHome{name, h}) {
				homes = append(homes, accountHome{name, h})
			}
		}
	}
	return homes
}

// accountGoCacheBytes: size of the legacy Go cache of each launch home.
func accountGoCacheBytes(homes []accountHome) map[accountHome]float64 {
	out := map[accountHome]float64{}
	for _, h := range homes {
		if c, ok := legacyAccountGoCache(h.home); ok {
			out[h] = float64(treeSize(c))
		}
	}
	return out
}

// sweepAccountGoCaches removes the legacy ~/.cache/go-build of each account home: runs now use the per-project cache,
// so it is disposable (a build still using it only rebuilds). The size found is kept per owner until the next
// inventory reads it, so the reading shows the cache before the removal.
func (e *executor) sweepAccountGoCaches(homes []accountHome) cleanupLedger {
	var c cleanupLedger
	e.cleanupMu.Lock()
	defer e.cleanupMu.Unlock()
	for _, h := range homes {
		cache, ok := legacyAccountGoCache(h.home)
		if !ok {
			continue
		}
		if e.accountSeen == nil {
			e.accountSeen = map[accountHome]float64{}
		}
		// Set, not add: a cache a failed sweep left is found again by the next one.
		e.accountSeen[h] = max(e.accountSeen[h], float64(treeSize(cache)))
		if err := c.removeDir(cache); err != nil {
			_, span := obs.Start(e.baseCtx(), "host.cleanup", obs.KindCheck)
			span.Set("fleet.cleanup.trigger", "account-go-cache")
			span.End(fmt.Errorf("account Go cache removal failed"))
		}
	}
	return c
}

// accountGoCacheReading: per owner, the sum over its launch homes of the larger of what remains in a home and what
// the sweeps found there since the last reading (a leftover a failed sweep found again is counted once).
func (e *executor) accountGoCacheReading(homes []accountHome) map[string]float64 {
	now := accountGoCacheBytes(homes)
	e.cleanupMu.Lock()
	for h, v := range e.accountSeen {
		now[h] = max(now[h], v)
	}
	e.accountSeen = nil
	e.cleanupMu.Unlock()
	out := map[string]float64{}
	for h, v := range now {
		out[h.owner] += v
	}
	return out
}

// trimSharedGoCaches removes Go build-cache entries under <root>/go-cache/<hash>/build
// whose modification time is older than maxAge. Deleting by age of last use avoids
// disrupting active builds while bounding cache growth.
func trimSharedGoCaches(root string, maxAge time.Duration, now time.Time) cleanupLedger {
	var c cleanupLedger
	if root == "" || maxAge <= 0 {
		return c
	}
	parent := filepath.Join(root, "go-cache")
	projects, err := os.ReadDir(parent)
	if err != nil {
		return c
	}
	for _, proj := range projects {
		if !proj.IsDir() || proj.Type()&fs.ModeSymlink != 0 {
			continue
		}
		buildDir := filepath.Join(parent, proj.Name(), "build")
		if !realDirectory(buildDir) {
			continue
		}
		_ = filepath.WalkDir(buildDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			// Keep Go's top-level metadata files in build/ (README, trim.txt).
			if filepath.Dir(path) == buildDir {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if now.Sub(info.ModTime()) > maxAge {
				if os.Remove(path) == nil {
					c.freed("build", info.Size())
				}
			}
			return nil
		})
	}
	return c
}

// sessionBusy: the journal holds an open command of the session (accepted, so preparation may be writing into its
// directory) or a launch of it (a live run, or one whose end is not proven yet). A host job without a session keeps its
// directory under its executionId (workID).
func (e *executor) sessionBusy(session string) bool {
	return e.sessionCleanupBlock(session) != ""
}

// sessionCleanupBlock classifies the same fail-closed journal guard for inventory and the age sweep.
func (e *executor) sessionCleanupBlock(session string) contract.InventoryOutcome {
	return e.sessionCleanupBlockExcept(session, "")
}

func (e *executor) sessionCleanupBlockExcept(session, command string) contract.InventoryOutcome {
	if e.db == nil {
		return contract.InventoryOutcomeJournalReadError
	}
	var launches, commands int
	err := e.db.QueryRow(`SELECT (SELECT count(*) FROM launches WHERE session=?1),
		(SELECT count(*) FROM commands WHERE id<>?2 AND (terminal=0 OR script_staging_held=1) AND coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId'))=?1)`, session, command).Scan(&launches, &commands)
	switch {
	case err != nil:
		return contract.InventoryOutcomeJournalReadError
	case launches > 0 && commands > 0:
		return contract.InventoryOutcomeBusyLaunchAndCommand
	case launches > 0:
		return contract.InventoryOutcomeBusyLaunch
	case commands > 0:
		return contract.InventoryOutcomeBusyCommand
	default:
		return ""
	}
}

// sweepSessions: a session directory goes when it holds no worktree and no set-aside copy of one (worktree*, also under
// workspaces/*: teardown on delivery or archive removes those, keeping work it must keep), no launch of its session is
// journaled, and nothing in it changed for age. What remains is rebuilt by the next turn: per-run logs already sent,
// inputs fetched per run, caches.
func sweepSessions(roots []string, block func(string) contract.InventoryOutcome, age time.Duration, now time.Time, diagnostic *inventoryDiagnostic) cleanupLedger {
	return sweepSessionRoots(roots, age, now, diagnostic, func(path string, st fs.FileInfo, gone string) contract.InventorySweepOutcome {
		switch block(filepath.Base(path)) {
		case contract.InventoryOutcomeJournalReadError:
			return contract.InventorySweepOutcomeJournalReadError
		case "":
			return quarantineSweepDir(path, st, gone)
		default:
			return contract.InventorySweepOutcomeBusy
		}
	})
}

func sweepSessionRoots(roots []string, age time.Duration, now time.Time, diagnostic *inventoryDiagnostic,
	quarantine func(path string, st fs.FileInfo, gone string) contract.InventorySweepOutcome) cleanupLedger {

	var c cleanupLedger
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, en := range entries {
			p := filepath.Join(root, en.Name())
			st, err := os.Lstat(p)
			if err != nil || !st.IsDir() {
				continue
			}
			if hasWorktree(p) {
				diagnostic.swept(p, contract.InventorySweepOutcomeWorktreeLike)
				continue
			}
			newest, keep := recent(p, st, 2)
			if keep {
				diagnostic.swept(p, contract.InventorySweepOutcomeProtected)
				continue
			}
			if now.Sub(newest) < age {
				diagnostic.swept(p, contract.InventorySweepOutcomeRecent)
				continue
			}
			gone := filepath.Join(root, ".sweep-"+en.Name())
			if strings.HasPrefix(en.Name(), ".sweep-") {
				gone = p // finish a removal interrupted after quarantine
			}
			if reason := quarantine(p, st, gone); reason != "" {
				diagnostic.swept(p, reason)
				continue
			}
			if c.removeDir(gone) != nil {
				diagnostic.swept(p, contract.InventorySweepOutcomeRemoveFailed)
			} else {
				diagnostic.swept(p, contract.InventorySweepOutcomeRemoved)
			}

		}
	}
	return c
}

func quarantineSweepDir(path string, observed fs.FileInfo, gone string) contract.InventorySweepOutcome {
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(current, observed) || !current.ModTime().Equal(observed.ModTime()) {
		return contract.InventorySweepOutcomeRecent
	}
	if path != gone {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) || os.Rename(path, gone) != nil {
			return contract.InventorySweepOutcomeRenameFailed
		}
	}
	return ""
}

func hasWorktree(dir string) bool {
	for _, pattern := range []string{filepath.Join(dir, "worktree*"), filepath.Join(dir, "workspaces", "*", "worktree*")} {
		if paths, _ := filepath.Glob(pattern); len(paths) > 0 {
			return true
		}
	}
	return false
}

func (c *cleanupLedger) add(o cleanupLedger) {
	c.processes += o.processes
	c.dirs += o.dirs
	c.bytes += o.bytes
	c.registrationsReleased += o.registrationsReleased
	c.registrationsKept += o.registrationsKept
	for category, n := range o.byCategory {
		if c.byCategory == nil {
			c.byCategory = map[string]int64{}
		}
		c.byCategory[category] += n
	}
	if o.fstrim != "" {
		c.fstrim, c.fstrimReason = o.fstrim, o.fstrimReason
	}
}

// sweepTmp: an entry is removed when the executor user owns it, its newest change within two levels is older than age,
// and it holds no socket within those levels (a live program's endpoint).
func sweepTmp(dir string, age time.Duration, now time.Time) cleanupLedger {
	var c cleanupLedger
	entries, err := os.ReadDir(dir)
	if err != nil {
		return c
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		st, err := os.Lstat(p)
		if err != nil || owner(st) != os.Geteuid() {
			continue
		}
		newest, keep := recent(p, st, 2)
		if keep || now.Sub(newest) < age {
			continue
		}
		if st.IsDir() {
			c.removeDir(p)
		} else if os.Remove(p) == nil {
			c.dirs++
			c.bytes += st.Size()
		}
	}
	return c
}

// recent: the newest modification time of p and its entries down to depth levels, and whether p must be kept (a socket
// or an unreadable folder among them).
func recent(p string, st os.FileInfo, depth int) (time.Time, bool) {
	newest := st.ModTime()
	if st.Mode()&os.ModeSocket != 0 {
		return newest, true
	}
	if !st.IsDir() || depth == 0 {
		return newest, false
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return newest, errors.Is(err, fs.ErrPermission)
	}
	for _, e := range entries {
		i, err := os.Lstat(filepath.Join(p, e.Name()))
		if err != nil {
			continue
		}
		t, keep := recent(filepath.Join(p, e.Name()), i, depth-1)
		if keep {
			return t, true
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, false
}
