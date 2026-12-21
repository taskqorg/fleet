// Inventory and disk readings (docs/designs/fleet-host-cleanup.md sections 11 and 12): the hourly sweep lists every
// session directory that still holds a worktree and measures what Fleet keeps on the host, sends both in one request
// (POST /api/hosts/inventory) and writes one host.disk span. The coordinator queues teardowns for settled sessions and
// answers the ones it has no live row for; their worktrees are torn down here through the same teardown, keepWhen
// included.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"
)

// inventoryEntry: one session directory with a worktree, as measured.
type inventoryEntry struct {
	root, id        string
	legacy          bool
	worktrees       []string // the worktree directories in it (worktree, workspaces/*/worktree)
	bytes           int64
	changed         time.Time
	output          bool
	outputWorktrees []string
	outputOnly      *bool
}

// worktreesIn: the worktree directories of a session directory (its own and its workspaces'); set-aside copies
// (worktree-stale-*) are not worktrees git knows, so they are left to teardown's removeStale.
func worktreesIn(p string) []string {
	var out []string
	add := func(w string) {
		if realDirectory(w) && exists(filepath.Join(w, ".git")) {
			out = append(out, w)
		}
	}
	add(filepath.Join(p, "worktree"))
	root := filepath.Join(p, "workspaces")
	if realDirectory(root) {
		dirs, _ := os.ReadDir(root)
		for _, entry := range dirs {
			if entry.IsDir() {
				add(filepath.Join(root, entry.Name(), "worktree"))
			}
		}
	}
	return out
}

// takeInventory walks the sessions roots once: the directories that hold a worktree (measured each) and the disk use
// of the others.
func takeInventory(roots []string, diagnostic *inventoryDiagnostic) ([]inventoryEntry, contract.HostDisk) {
	var entries []inventoryEntry
	var worktreeBytes, otherBytes float64
	var worktreeCount, otherCount, oldNoWorktree int64
	now := time.Now()
	var buckets sessionDiskBuckets
	complete := true
	for i, root := range roots {
		list, err := os.ReadDir(root)
		if err != nil {
			if i == 0 || !os.IsNotExist(err) {
				complete = false
			}
			if diagnostic != nil && (i == 0 || !os.IsNotExist(err)) {
				diagnostic.incomplete = true
			}
			continue
		}
		for _, en := range list {
			if strings.HasPrefix(en.Name(), ".") && !strings.HasPrefix(en.Name(), ".sweep-") {
				continue
			}
			p := filepath.Join(root, en.Name())
			st, err := os.Lstat(p)
			if err != nil {
				complete = false
				if diagnostic != nil {
					diagnostic.incomplete = true
				}
				continue
			}
			if !st.IsDir() {
				continue
			}
			size, measured := measureTreeFiles(p, buckets.add)
			complete = complete && measured
			ws := worktreesIn(p)
			diagnostic.measured(p, i > 0, size, len(ws) > 0, measured)
			newest, _ := recent(p, st, 2)
			if len(ws) == 0 {
				if now.Sub(newest) > 2*time.Hour {
					oldNoWorktree++
				}
				otherBytes += float64(size)
				otherCount++
				continue
			}
			e := inventoryEntry{root: root, id: en.Name(), legacy: i > 0, worktrees: ws, bytes: size, changed: newest}
			only, read := false, true
			for _, w := range ws {
				if _, err := os.Lstat(filepath.Join(w, "output")); err == nil {
					e.output = true
					e.outputWorktrees = append(e.outputWorktrees, w)
					cmd := hardenedGit("-C", w, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
					var status bytes.Buffer
					cmd.Stdout = &status
					proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: 5 * time.Second, KillLeftovers: true})
					if err == nil {
						err = proc.Wait()
					}
					only = only || status.String() == "?? output/\x00"
					read = read && err == nil
				} else if !os.IsNotExist(err) {
					read = false
				}
			}
			if read {
				e.outputOnly = &only
			}
			entries = append(entries, e)
			worktreeBytes += float64(size)
			worktreeCount++
		}
	}
	d := contract.HostDisk{SessionsWorktree: &worktreeBytes, SessionsWorktreeCount: &worktreeCount, SessionsOther: &otherBytes, SessionsOtherCount: &otherCount}
	if complete {
		d.SessionGoCacheCount, d.SessionsWithoutWorktreeOlderThanTwoHours = &buckets.cacheDirs, &oldNoWorktree
		d.SessionsGoCache, d.SessionsLogs = &buckets.cache, &buckets.logs
		d.SessionsWorktreeFiles, d.SessionsEgm, d.SessionsInput = &buckets.work, &buckets.egm, &buckets.input
	}
	return entries, d
}

type sessionDiskBuckets struct {
	cache, logs, work, egm, input float64
	cacheDirs                     int64
}

func (b *sessionDiskBuckets) add(path string, size int64, dir bool) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if len(parts) >= 3 && parts[0] == "workspaces" {
		parts = parts[2:]
	}
	if dir {
		if len(parts) == 1 && parts[0] == "go-cache" {
			b.cacheDirs++
		}
		return
	}
	bytes := float64(size)
	switch {
	case parts[0] == "go-cache":
		b.cache += bytes
	case parts[0] == "input":
		b.input += bytes
	case parts[0] == ".egm" || len(parts) >= 2 && strings.HasPrefix(parts[0], "worktree") && parts[1] == ".egm":
		b.egm += bytes
	case isSessionLog(parts[0]):
		b.logs += bytes
	case strings.HasPrefix(parts[0], "worktree"):
		b.work += bytes
	}
}

// measureData: the executor's own data directory and releases root, added to a disk reading.
func measureData(d *contract.HostDisk, root string, tmpOwned bool, roots ...string) {
	sameVolume := platform() != string(contract.PlatformWin32) // "other" needs every measured root on the data volume, and no WSL guest/host split
	f := func(v int64) *float64 { x := float64(v); return &x }
	for _, n := range []string{"run-tmp", "go-cache", "candidates", "spool", "spans"} {
		sameVolume = sameVolume && onVolume(root, filepath.Join(root, n)) // a mount inside the data root splits the volume
	}
	d.RunTmp = f(treeSize(filepath.Join(root, "run-tmp")))
	cache := filepath.Join(root, "go-cache")
	if n, complete := measureTree(cache); complete {
		d.ProjectGoCache = f(n)
	} else if _, err := os.Lstat(cache); os.IsNotExist(err) {
		d.ProjectGoCache = f(0)
	}
	d.Candidates = f(treeSize(filepath.Join(root, "candidates")))
	d.Spool = f(treeSize(filepath.Join(root, "spool")) + treeSize(filepath.Join(root, "spans")))
	var journal int64
	for _, n := range []string{"journal.sqlite", "journal.sqlite-wal", "journal.sqlite-shm"} {
		if st, err := os.Stat(filepath.Join(root, n)); err == nil {
			journal += st.Size()
		}
	}
	d.Journal = f(journal)
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			releases := filepath.Dir(filepath.Dir(exe))
			if filepath.Base(releases) == "releases" {
				sameVolume = sameVolume && onVolume(root, releases)
				harness := treeSize(filepath.Join(releases, "harnesses"))
				d.Releases, d.Harnesses = f(treeSize(releases)-harness), f(harness)
			}
		}
	}
	if tmpOwned {
		sameVolume = sameVolume && onVolume(root, "/tmp")
		var n int64
		if list, err := os.ReadDir("/tmp"); err == nil {
			for _, en := range list {
				p := filepath.Join("/tmp", en.Name())
				if st, err := os.Lstat(p); err == nil && owner(st) == os.Geteuid() {
					n += treeSize(p)
				}
			}
		}
		d.TmpOwned = f(n)
	}
	d.Free, d.Total = readHostVolume(root)
	if sameVolume && onVolume(root, roots...) {
		d.Other = otherDiskBytes(*d)
	}
}

// onVolume: every existing path is on the same device as root.
func onVolume(root string, paths ...string) bool {
	var base unix.Stat_t
	if unix.Stat(root, &base) != nil {
		return false
	}
	for _, p := range paths {
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err == nil && st.Dev != base.Dev {
			return false
		}
	}
	return true
}

// otherDiskBytes: used bytes of the volume (total - free) minus every Fleet category, so growth outside Fleet's roots
// shows without walking the account home. Unknown when the volume or the Fleet categories are unreadable.
func otherDiskBytes(d contract.HostDisk) *float64 {
	if d.Free == nil || d.Total == nil || d.SessionsWorktree == nil || d.SessionsOther == nil {
		return nil
	}
	other := *d.Total - *d.Free
	for _, v := range []*float64{d.SessionsWorktree, d.SessionsOther, d.RunTmp, d.TmpOwned, d.Releases, d.Harnesses, d.Journal, d.Candidates, d.Spool, d.ProjectGoCache} {
		if v != nil {
			other -= *v
		}
	}
	return new(max(other, 0))
}

// diskSpan writes the host.disk check span: every reading as fleet.disk.<name> plus the largest sessions by project
// are left to the coordinator, which knows each session's project.
func diskSpan(d contract.HostDisk) {
	_, s := obs.Start(context.Background(), "host.disk", obs.KindCheck)
	b, _ := json.Marshal(d)
	var m map[string]float64
	json.Unmarshal(b, &m)
	for k, v := range m {
		s.Set("fleet.disk."+snake(k), strconv.FormatFloat(v, 'f', 0, 64))
	}
	s.End(nil)
}

// snake: sessionsWorktreeCount -> sessions_worktree_count.
func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// inventoryPass: one hourly inventory; answers the ledger of the worktrees torn down here.
func (e *executor) inventoryPass(roots []string, tmpOwned bool, diagnostic *inventoryDiagnostic) cleanupLedger {
	startedAt := nowMs()
	entries, disk := takeInventory(roots, diagnostic)
	measureData(&disk, e.root, tmpOwned, roots...)
	diskSpan(disk)
	if e.url == "" {
		return cleanupLedger{}
	}
	req := contract.HostInventoryRequest{Sessions: make([]contract.HostInventorySession, 0, len(entries)), Disk: &disk, RetentionTeardown: new(true)}
	secret, _ := inventorySecret(e.root)
	keys := make(map[string]map[string]string)
	for _, en := range entries {
		sessionDir := filepath.Join(en.root, en.id)
		direct := filepath.Join(sessionDir, "worktree")
		selected := sessionDir == e.sessionDir(en.id)
		workspaces := make([]string, 0, len(en.worktrees))
		var branchRefs []contract.InventoryBranchRef
		for _, worktree := range en.worktrees {
			dir := inventoryWorkspaceDirectory(worktree, direct)
			workspaces = append(workspaces, dir)
			if selected {
				if ref, err := worktreeHeadRef(worktree); err == nil && ref != "" {
					branchRefs = append(branchRefs, contract.InventoryBranchRef{Workspace: dir, Sha256: sha([]byte(ref))})
				}
			}
		}
		// Match the existing last-root-wins handling for duplicate session IDs.
		delete(keys, en.id)
		if secret != nil && len(en.outputWorktrees) > 0 {
			keys[en.id] = make(map[string]string, len(en.outputWorktrees))
			for _, w := range en.outputWorktrees {
				keys[en.id][inventoryWorkspaceDirectory(w, direct)] = personalOutputKey(secret, e.host, w)
			}
		}
		s := contract.HostInventorySession{Id: en.id, Bytes: float64(en.bytes), ChangedAt: float64(en.changed.UnixMilli()), Output: &en.output, OutputOnly: en.outputOnly, Workspaces: workspaces}
		if len(branchRefs) > 0 {
			s.Branches = &contract.InventoryBranchScan{StartedAt: startedAt, Refs: branchRefs}
		}
		req.Sessions = append(req.Sessions, s)
	}
	if secret != nil {
		req.PersonalOutputKeys = json.RawMessage(enc(keys))
		if len(enc(req)) > maxRequestBytes {
			req.PersonalOutputKeys = nil
		}
	}
	if len(enc(req)) > maxRequestBytes {
		for i := range req.Sessions {
			req.Sessions[i].Branches = nil
		}
	}
	ctx, cancel := context.WithTimeout(e.baseCtx(), time.Minute)
	defer cancel()
	a := sendWithClient(ctx, httpClient(time.Minute), e.url, e.token, contract.RouteInventory.Path, contract.RouteInventory.Path, req)
	report, c := e.reconcileInventory(startedAt, entries, a, diagnostic)
	e.lastInventory.Store(report)
	return c
}

func inventoryWorkspaceDirectory(worktree, direct string) string {
	if worktree == direct {
		return ""
	}
	return filepath.Base(filepath.Dir(worktree))
}

// Only Fleet session IDs are reported. An arbitrary legacy directory name can contain private text.
var inventorySessionID = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func (e *executor) reconcileInventory(startedAt int64, entries []inventoryEntry, a answer, diagnostic *inventoryDiagnostic) (*contract.DiagnosisInventory, cleanupLedger) {
	report := &contract.DiagnosisInventory{
		StartedAt: startedAt, Response: contract.InventoryResponseResponseFailed, Candidates: []contract.InventoryCandidate{},
	}
	var c cleanupLedger
	if a.kind != answerOK {
		if a.kind == answerEdge && a.status >= 200 && a.status < 300 {
			report.Response = contract.InventoryResponseDecodeFailed
		}
		return report, c
	}
	var reply contract.HostInventoryReply
	report.Response = contract.InventoryResponseDecodeFailed
	if json.Unmarshal(a.value, &reply) != nil {
		return report, c
	}
	// A malformed but decodable reply is still handled by the existing unknown-ID and journal checks.
	valid := reply.Validate() == nil
	if valid {
		report.Response = contract.InventoryResponseReceived
		report.InventoryAt = reply.InventoryAt
	}
	unknown := map[string]bool{}
	for _, id := range reply.Unknown {
		unknown[id] = true
	}
	for _, en := range entries {
		if !unknown[en.id] {
			continue
		}
		e.cleanupMu.Lock()
		block := e.sessionCleanupBlock(en.id)
		candidate := contract.InventoryCandidate{Root: contract.InventoryRootEffective}
		if en.legacy {
			candidate.Root = contract.InventoryRootLegacy
		}
		if inventorySessionID.MatchString(en.id) {
			candidate.SessionId = &en.id
		}
		for _, w := range en.worktrees {
			candidate.Layout = contract.InventoryLayoutDirect
			if w != filepath.Join(en.root, en.id, "worktree") {
				candidate.Layout = contract.InventoryLayoutWorkspace
			}
			candidate.Outcome = block
			if block == "" {
				var removed cleanupLedger
				removed, candidate.Outcome = e.teardownUnknown(w, en.id)
				c.add(removed)
			}
			report.Candidates = append(report.Candidates, candidate)
			diagnostic.reconciled(filepath.Join(en.root, en.id), candidate.Layout, candidate.Outcome)
		}
		e.cleanupMu.Unlock()
	}
	if valid && reply.RetainDiagnostic != nil && *reply.RetainDiagnostic && reply.InventoryAt != nil {
		e.retainInventoryDiagnostic(diagnostic, *reply.InventoryAt)
	}
	return report, c
}

// teardownUnknown: the worktree of a session the coordinator has no live row for goes through teardown with the
// default keepWhen. Bot and ownership evidence come from the owning journal. The branch goes only when merged
// (git branch -d).
func (e *executor) teardownUnknown(w, session string) (cleanupLedger, contract.InventoryOutcome) {
	var c cleanupLedger
	if privateGitPathExists(filepath.Dir(w)) {
		// The private Git registration does not identify the owning project checkout.
		return c, contract.InventoryOutcomeOwnershipUnverified
	}
	common, err := hardenedGit("-C", w, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return c, contract.InventoryOutcomeGitCommonDirError
	}
	top := filepath.Dir(strings.TrimSpace(string(common)))
	dir := filepath.Dir(w)
	bot, known, err := e.sessionBotStatus(session)
	if err != nil {
		return c, contract.InventoryOutcomeJournalReadError
	}
	if !known || !e.insideDirs(dir) {
		return c, contract.InventoryOutcomeOwnershipUnverified
	}
	if bot {
		if err := cleanupWorkspaceFiles(dir, true); err != nil {
			return c, contract.InventoryOutcomeTeardownFailed
		}
		return c, contract.InventoryOutcomeBotRetained
	}
	name := session
	if filepath.Base(filepath.Dir(dir)) == "workspaces" { // a workspace's worktree: its branch names the workspace session
		name = session + "-" + filepath.Base(dir)
	}
	size := treeSize(w)
	t, outcome := teardownWithOutcome(dir, name, top, contract.ProjectContext{}, teardownOptions{})
	if t.Removed {
		if cleanupWorkspaceFiles(dir, false) != nil {
			return c, contract.InventoryOutcomeTeardownFailed
		}
		c.dirs++
		c.bytes += size
	}
	return c, outcome
}

// projectPersonal: the command's project has data: personal (docs/designs/fleet-project-access.md#personal-data).
func projectPersonal(project map[string]json.RawMessage) bool {
	var d string
	return json.Unmarshal(project["data"], &d) == nil && d == "personal"
}
