// Host cleanup (docs/designs/fleet-host-cleanup.md): every process a run starts carries the run marker
// (FLEET_EXECUTION_ID plus FLEET_EXECUTION_OWNER, this executor's data directory) and the run's own TMPDIR. At run end
// and at executor start, marked processes of runs that are not live are killed and run temporary directories removed;
// every hour, session directories nothing needs any more go and, with FLEET_TMP_SWEEP=owned, old entries of /tmp the
// executor user owns. Each pass that removed something writes one host.cleanup span.
package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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
	worktreesRemoved                         int              // worktrees made outside Fleet (foreign_worktrees.go)
	worktreesKept                            map[string]int   // the same, kept, by reason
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

// record writes one host.cleanup span when the pass removed something. An hourly sweep always writes it: the host page
// reads the kept worktrees from the latest one, so a sweep that keeps none has to say so.
func (c cleanupLedger) record(trigger string) {
	if trigger != "sweep" && c.processes == 0 && c.dirs == 0 && c.bytes == 0 && c.registrationsReleased == 0 && c.registrationsKept == 0 && c.worktreesRemoved == 0 && len(c.worktreesKept) == 0 && c.fstrim == "" {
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
		s.Set("fleet.cleanup.worktrees_removed", strconv.Itoa(c.worktreesRemoved))
		for reason, n := range c.worktreesKept {
			s.Set("fleet.cleanup.worktrees_kept."+reason, strconv.Itoa(n))
		}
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
	return newDiskFileScan().measure(d, observe)
}

type diskFileKey struct {
	dev uint64
	ino uint64
}

// diskFileScan shares the hard-link census across the roots of one inventory.
// gap names the first root it could not measure and why.
type diskFileScan struct {
	seen map[diskFileKey]struct{}
	err  error // the last walk's first error
	gap  string
}

var errNotRepository = errors.New("not a usable Git checkout")

func newDiskFileScan() *diskFileScan { return &diskFileScan{seen: map[diskFileKey]struct{}{}} }

// missed records why the total is unknown; the first cause stays. It names the measured root, never a file in it.
func (s *diskFileScan) missed(root string, err error) {
	if s.gap != "" {
		return
	}
	cause := "unreadable"
	if no, ok := errors.AsType[syscall.Errno](err); ok {
		cause = no.Error()
	} else if err == errNotRepository {
		cause = err.Error()
	}
	s.gap = root + ": " + cause
}

func (s *diskFileScan) measure(d string, observe func(string, int64, bool)) (int64, bool) {
	return s.measureFiles(d, observe, false)
}

func (s *diskFileScan) measureFiles(d string, observe func(string, int64, bool), lastLinkOnly bool) (int64, bool) {
	return s.measureLinked(d, observe, lastLinkOnly, nil)
}

func (s *diskFileScan) measureLinked(d string, observe func(string, int64, bool), lastLinkOnly bool, link func(string, diskFileKey, int64, bool)) (int64, bool) {
	var n int64
	s.err = nil
	unread := func(err error) {
		if s.err == nil {
			s.err = err
		}
	}
	_ = filepath.WalkDir(d, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			unread(err)
		} else if e.IsDir() {
			if observe != nil && path != d {
				observe(strings.TrimPrefix(path, d+string(filepath.Separator)), 0, true)
			}
		} else {
			info, err := e.Info()
			if err != nil {
				unread(err)
				return nil
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Blocks < 0 {
				unread(fs.ErrInvalid)
				return nil
			}
			// A remaining link can retain every block after this unit is removed.
			if lastLinkOnly && stat.Nlink != 1 {
				return nil
			}
			key := diskFileKey{dev: uint64(stat.Dev), ino: uint64(stat.Ino)}
			_, counted := s.seen[key]
			size := stat.Blocks * 512
			if link != nil && stat.Nlink > 1 {
				link(strings.TrimPrefix(path, d+string(filepath.Separator)), key, size, !counted)
			}
			if counted {
				return nil
			}
			s.seen[key] = struct{}{}
			n += size
			if observe != nil {
				observe(strings.TrimPrefix(path, d+string(filepath.Separator)), size, false)
			}
		}
		return nil
	})
	return n, s.err == nil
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
		keepGoPhaseSummary(workerDirFor(root, execution), execution, filepath.Join(d, "go-phases.jsonl"))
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
			c := e.sweepLocal(roots, tmp, 0)
			repos := e.knownRepositories(ctx)
			if ctx.Err() == nil {
				c.add(e.sweepWorktreeRegistrations(roots, repos))
				inventory, budgetBytes := e.inventoryPass(roots, tmp, repos, false)
				c.add(inventory)
				if budgetBytes > 0 && ctx.Err() == nil && e.sweeping.CompareAndSwap(false, true) {
					// The existing guarded sweep and inventory teardown own all removal decisions.
					c.add(e.sweepLocal(roots, tmp, 0))
					c.add(e.evictCacheBytes(e.root, maxEvictionTier, float64(budgetBytes), true))
					e.sweeping.Store(false)
					remeasured, _ := e.inventoryPass(roots, tmp, repos, true)
					c.add(remeasured)
				}
				c.add(e.sweepForeignWorktrees(ctx, roots, repos))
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
func (e *executor) sweepLocal(roots []string, tmp bool, tier int) cleanupLedger {
	now := time.Now()
	age := time.Duration(setting("FLEET_TMP_SWEEP_AGE_HOURS", 1)) * time.Hour
	c := sweepSessionRoots(roots, age, now, func(path string, st fs.FileInfo, gone string) bool {
		return e.sweepSessionDirectory(path, st, gone)
	})
	trimAge := time.Duration(setting("FLEET_GO_CACHE_TRIM_AGE_HOURS", 24)) * time.Hour
	c.add(trimSharedGoCaches(e.root, trimAge, now))
	c.add(trimUserGoCache(trimAge, now))
	c.add(e.evictForReserve(e.root, tier))
	c.add(sweepTmp(filepath.Join(e.root, "spool"), publishingTemp, age, now))
	if tmp {
		c.add(sweepTmp("/tmp", "", age, now))
	}
	c.trimVolume(e.root)
	return c
}

func (e *executor) sweepSessionDirectory(path string, observed fs.FileInfo, gone string) bool {
	ctx := e.baseCtx()
	session := strings.TrimPrefix(filepath.Base(path), ".sweep-")
	accepted, block := sessionCleanupState(ctx, e.cleanupDB, session, "")
	if block != "" {
		return false
	}
	bot, _, err := sessionBotStatus(ctx, e.cleanupDB, session)
	if err != nil || !bot && e.proveSessionOutputs(path, session) != nil {
		return false
	}
	return e.quarantineIdleSession(path, observed, gone, accepted, bot)
}

func (e *executor) quarantineIdleSession(path string, observed fs.FileInfo, gone string, accepted int64, bot bool) bool {
	e.cleanupMu.Lock()
	defer e.cleanupMu.Unlock()
	ctx := e.baseCtx()
	session := strings.TrimPrefix(filepath.Base(path), ".sweep-")
	latest, block := sessionCleanupState(ctx, e.db, session, "")
	if block != "" || latest != accepted || ctx.Err() != nil || hasWorktree(path) {
		return false
	}
	if bot {
		// Bot logs are also a mutation. Confirm this is the directory observed before probing the journal.
		if sameSweepDir(path, observed) {
			if dirs, err := sessionWorkspaceDirs(path); err == nil {
				for _, dir := range dirs {
					if cleanupWorkspaceFiles(dir, true) != nil {
						break
					}
				}
			}
		}
		return false
	}
	return quarantineSweepDir(path, observed, gone) == ""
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
		c.trimGoBuild(buildDir, "build", maxAge, now)
	}
	return c
}

// trimGoBuild removes the entries of one Go build cache that nothing used for maxAge.
func (c *cleanupLedger) trimGoBuild(buildDir, category string, maxAge time.Duration, now time.Time) {
	_ = filepath.WalkDir(buildDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if path == filepath.Join(buildDir, "fuzz") {
				return fs.SkipDir // the fuzz corpus is not a build cache; go clean -cache keeps it too
			}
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
				c.freed(category, info.Size())
			}
		}
		return nil
	})
}

// sessionCleanupBlock classifies the fail-closed journal guard. A host job without a session uses its executionId.
func (e *executor) sessionCleanupBlock(session string) contract.InventoryOutcome {
	return e.sessionCleanupBlockExcept(session, "")
}

func (e *executor) sessionCleanupBlockExcept(session, command string) contract.InventoryOutcome {
	_, block := sessionCleanupState(e.baseCtx(), e.db, session, command)
	return block
}

// Commands are retained, including after finish and across changes to their staging hold. Their latest rowid
// fences a proof against commands accepted and finished while the cleanup lock was free.
func sessionCleanupState(ctx context.Context, db *sql.DB, session, command string) (int64, contract.InventoryOutcome) {
	if db == nil {
		return 0, contract.InventoryOutcomeJournalReadError
	}
	var accepted int64
	var launched, held bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM launches WHERE session=?1),
		EXISTS(SELECT 1 FROM commands WHERE id<>?2 AND (terminal=0 OR script_staging_held=1) AND coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId'))=?1),
		coalesce((SELECT max(rowid) FROM commands WHERE coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId'))=?1),0)`,
		session, command).Scan(&launched, &held, &accepted)
	switch {
	case err != nil:
		return 0, contract.InventoryOutcomeJournalReadError
	case launched && held:
		return accepted, contract.InventoryOutcomeBusyLaunchAndCommand
	case launched:
		return accepted, contract.InventoryOutcomeBusyLaunch
	case held:
		return accepted, contract.InventoryOutcomeBusyCommand
	default:
		return accepted, ""
	}
}

// sweepSessions: a session directory goes when it holds no worktree and no set-aside copy of one (worktree*, also under
// workspaces/*: teardown on delivery or archive removes those, keeping work it must keep), no launch of its session is
// journaled, and nothing in it changed for age. What remains is rebuilt by the next turn: per-run logs already sent,
// inputs fetched per run, caches.
func sweepSessions(roots []string, block func(string) contract.InventoryOutcome, age time.Duration, now time.Time) cleanupLedger {
	return sweepSessionRoots(roots, age, now, func(path string, st fs.FileInfo, gone string) bool {
		return block(filepath.Base(path)) == "" && quarantineSweepDir(path, st, gone) == ""
	})
}

func sweepSessionRoots(roots []string, age time.Duration, now time.Time,
	quarantine func(path string, st fs.FileInfo, gone string) bool) cleanupLedger {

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
				continue
			}
			newest, keep := recent(p, st, 2)
			if keep || now.Sub(newest) < age {
				continue
			}
			gone := filepath.Join(root, ".sweep-"+en.Name())
			if strings.HasPrefix(en.Name(), ".sweep-") {
				gone = p // finish a removal interrupted after quarantine
			}
			if quarantine(p, st, gone) {
				c.removeDir(gone)
			}
		}
	}
	return c
}

func quarantineSweepDir(path string, observed fs.FileInfo, gone string) string {
	if !sameSweepDir(path, observed) {
		return "recent"
	}
	if path != gone {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) || os.Rename(path, gone) != nil {
			return "rename-failed"
		}
	}
	return ""
}

func sameSweepDir(path string, observed fs.FileInfo) bool {
	current, err := os.Lstat(path)
	return err == nil && os.SameFile(current, observed) && current.ModTime().Equal(observed.ModTime())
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
	c.worktreesRemoved += o.worktreesRemoved
	if o.worktreesKept != nil {
		c.worktreesKept = o.worktreesKept // one pass per sweep reports it
	}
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

// sweepTmp: an entry whose name starts with prefix is removed when the executor user owns it, its newest change within two levels is older than age,
// and it holds no socket within those levels (a live program's endpoint).
func sweepTmp(dir, prefix string, age time.Duration, now time.Time) cleanupLedger {
	var c cleanupLedger
	entries, err := os.ReadDir(dir)
	if err != nil {
		return c
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		st, err := os.Lstat(p)
		if err != nil || owner(st) != os.Geteuid() || !strings.HasPrefix(e.Name(), prefix) {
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

// trimUserGoCache gives the user's default Go build cache the age rule of Fleet's own (trimGoBuild).
func trimUserGoCache(maxAge time.Duration, now time.Time) cleanupLedger {
	var c cleanupLedger
	// Go's default place only: a configured GOCACHE may be a folder that holds other files.
	base, err := os.UserCacheDir()
	if dir := filepath.Join(base, "go-build"); err == nil && maxAge > 0 && exists(filepath.Join(dir, "README")) {
		c.trimGoBuild(dir, "user-go-build", maxAge, now)
	}
	return c
}
