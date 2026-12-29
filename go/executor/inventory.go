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
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"
)

// inventoryEntry: one session directory with a worktree, as measured.
type inventoryEntry struct {
	root, id         string
	legacy           bool
	worktrees        []string // the worktree directories in it (worktree, workspaces/*/worktree)
	bytes, workBytes int64
	workspaceBytes   map[string]int64
	changed          time.Time
	output           bool
	outputWorktrees  []string
	outputOnly       *bool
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
func takeInventory(roots []string, scan *diskFileScan) ([]inventoryEntry, contract.HostDisk, map[string]int64, []contract.InventoryWorkspaceLinks) {
	otherSessions := map[string]int64{}
	links := workspaceLinkCensus{}
	refs := map[workspaceLinkPath]contract.InventoryWorkspaceRef{}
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
				scan.missed(root, err)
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
				scan.missed(p, err)
				continue
			}
			if !st.IsDir() {
				continue
			}
			var local sessionDiskBuckets
			linkDirs := map[string]string{}
			size, measured := scan.measureLinked(p, local.add, false, func(path string, inode diskFileKey, n int64, first bool) {
				dir, ok := inventoryWorktreePath(strings.Split(filepath.ToSlash(path), "/"))
				if ok {
					name, exists := linkDirs[dir]
					if !exists {
						name = strings.Clone(dir)
						linkDirs[name] = name
					}
					links.observe(inode, workspaceLinkPath{p, name}, n, first)
				}
			})
			buckets.cache += local.cache
			buckets.logs += local.logs
			buckets.work += local.work
			buckets.egm += local.egm
			buckets.input += local.input
			buckets.cacheDirs += local.cacheDirs
			if !measured {
				complete = false
				scan.missed(p, scan.err)
			}
			ws := worktreesIn(p)
			newest, _ := recent(p, st, 2)
			if len(ws) == 0 {
				if now.Sub(newest) > 2*time.Hour {
					oldNoWorktree++
				}
				otherBytes += float64(size)
				if inventorySessionID.MatchString(en.Name()) {
					otherSessions[en.Name()] += size
				}
				otherCount++
				continue
			}
			e := inventoryEntry{root: root, id: en.Name(), legacy: i > 0, worktrees: ws, bytes: size, workBytes: int64(local.work + local.workEgm)}
			only, read := false, true
			for _, w := range ws {
				dir := inventoryWorkspaceDirectory(w, filepath.Join(p, "worktree"))
				refs[workspaceLinkPath{p, dir}] = contract.InventoryWorkspaceRef{SessionIndex: int64(len(entries)), Directory: dir}
				if n := local.workspaces[dir]; n > 0 {
					if e.workspaceBytes == nil {
						e.workspaceBytes = map[string]int64{}
					}
					e.workspaceBytes[dir] = n
				}
				if st, err := os.Lstat(w); err == nil {
					if at, _ := recent(w, st, 2); at.After(e.changed) {
						e.changed = at
					}
				}
				if _, err := os.Lstat(filepath.Join(w, "output")); err == nil {
					e.output = true
					e.outputWorktrees = append(e.outputWorktrees, w)
					cmd := hardenedGit("-C", w, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
					var status bytes.Buffer
					cmd.Stdout = &status
					proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd.Cmd, Deadline: 5 * time.Second, KillLeftovers: true})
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
	return entries, d, otherSessions, links.groups(refs)
}

type sessionDiskBuckets struct {
	cache, logs, work, egm, workEgm, input float64
	cacheDirs                              int64
	workspaces                             map[string]int64
}

func (b *sessionDiskBuckets) add(path string, size int64, dir bool) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if workspace, worktree := inventoryWorktreePath(parts); !dir && worktree && size > 0 {
		if b.workspaces == nil {
			b.workspaces = map[string]int64{}
		}
		b.workspaces[workspace] += size
	}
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
	case len(parts) >= 2 && strings.HasPrefix(parts[0], "worktree") && parts[1] == ".egm":
		b.workEgm += bytes
		b.egm += bytes
	case parts[0] == ".egm":
		b.egm += bytes
	case isSessionLog(parts[0]):
		b.logs += bytes
	case strings.HasPrefix(parts[0], "worktree"):
		b.work += bytes
	}
}

func inventoryWorktreePath(parts []string) (string, bool) {
	if len(parts) >= 4 && parts[0] == "workspaces" && parts[2] == "worktree" {
		return parts[1], true
	}
	return "", len(parts) > 1 && parts[0] == "worktree"
}

type workspaceLinkPath struct{ session, directory string }

type workspaceInodeLinks struct {
	first   workspaceLinkPath
	aliases []workspaceLinkPath
	bytes   int64
}

type workspaceLinkCensus map[diskFileKey]workspaceInodeLinks

func (c workspaceLinkCensus) observe(inode diskFileKey, path workspaceLinkPath, n int64, first bool) {
	if first && n > 0 {
		c[inode] = workspaceInodeLinks{first: path, bytes: n}
	} else if link, ok := c[inode]; ok && path != link.first && !slices.Contains(link.aliases, path) {
		link.aliases = append(link.aliases, path)
		c[inode] = link
	}
}

func (c workspaceLinkCensus) groups(refs map[workspaceLinkPath]contract.InventoryWorkspaceRef) []contract.InventoryWorkspaceLinks {
	groups := map[string]contract.InventoryWorkspaceLinks{}
	for _, link := range c {
		first, known := refs[link.first]
		if !known || len(link.aliases) == 0 {
			continue
		}
		workspaces := []contract.InventoryWorkspaceRef{first}
		for _, alias := range link.aliases {
			if ref, ok := refs[alias]; ok {
				workspaces = append(workspaces, ref)
			}
		}
		if len(workspaces) < 2 {
			continue
		}
		key := string(enc(workspaces))
		g := groups[key]
		g.Workspaces = workspaces
		g.Bytes += link.bytes
		groups[key] = g
	}
	out := make([]contract.InventoryWorkspaceLinks, 0, len(groups))
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		out = append(out, groups[key])
	}
	return out
}

// measureData: the executor's own data directory and releases root, added to a disk reading.
func measureData(d *contract.HostDisk, root string, tmpOwned bool, scan *diskFileScan, projects map[string]contract.DiskProjectAllocation, runTmpBytes map[string]int64) bool {
	complete := d.SessionGoCacheCount != nil
	f := func(v int64) *float64 { x := float64(v); return &x }
	size := func(path string) int64 {
		n, ok := scan.measure(path, nil)
		if !ok {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				complete = false
				scan.missed(path, scan.err)
			}
		}
		return n
	}
	runTmp := filepath.Join(root, "run-tmp")
	n, ok := scan.measure(runTmp, func(path string, n int64, dir bool) {
		id, _, nested := strings.Cut(path, string(filepath.Separator))
		if !dir && nested && inventorySessionID.MatchString(id) {
			runTmpBytes[id] += n
		}
	})
	if !ok {
		if _, err := os.Lstat(runTmp); !os.IsNotExist(err) {
			complete = false
			scan.missed(runTmp, scan.err)
		}
	}
	d.RunTmp = f(n)
	cache := filepath.Join(root, "go-cache")
	var cacheBytes int64
	cacheDirs, err := os.ReadDir(cache)
	if err != nil && !os.IsNotExist(err) {
		complete = false
		scan.missed(cache, err)
	}
	byHash := make(map[string]string, len(projects))
	for project := range projects {
		byHash[sha([]byte(project))] = project
	}
	for _, dir := range cacheDirs {
		n := size(filepath.Join(cache, dir.Name()))
		cacheBytes += n
		project := byHash[dir.Name()]
		v := projects[project]
		v.ProjectGoCache = new(n + derefInt64(v.ProjectGoCache))
		projects[project] = v
	}
	d.ProjectGoCache = f(cacheBytes)
	d.Candidates = f(size(filepath.Join(root, "candidates")))
	d.Spool = f(size(filepath.Join(root, "spool")) + size(filepath.Join(root, "spans")))
	var journal int64
	for _, n := range []string{"journal.sqlite", "journal.sqlite-wal", "journal.sqlite-shm"} {
		journal += size(filepath.Join(root, n))
	}
	d.Journal = f(journal)
	if exe, err := os.Executable(); err == nil {
		if exe, err = filepath.EvalSymlinks(exe); err == nil {
			releases := filepath.Dir(filepath.Dir(exe))
			if filepath.Base(releases) == "releases" {
				harness := size(filepath.Join(releases, "harnesses"))
				d.Releases, d.Harnesses = f(size(releases)), f(harness)
			}
		}
	}
	if tmpOwned {
		var n int64
		if list, err := os.ReadDir("/tmp"); err == nil {
			for _, en := range list {
				p := filepath.Join("/tmp", en.Name())
				if st, err := os.Lstat(p); err == nil && owner(st) == os.Geteuid() {
					n += size(p)
				}
			}
		}
		d.TmpOwned = f(n)
	}
	d.Free, d.Total = readHostVolume(root)
	d.Other = otherDiskBytes(*d)
	return complete && d.Releases != nil && d.Harnesses != nil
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

// diskSpan writes host-wide readings. The coordinator records project attribution after resolving session ownership.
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
func (e *executor) inventoryPass(roots []string, tmpOwned bool, repos []knownRepository, swept bool) (cleanupLedger, int64) {
	startedAt := nowMs()
	scan := newDiskFileScan()
	entries, disk, otherSessions, links := takeInventory(roots, scan)
	projects, sharedBases, baseBytes, basesComplete := e.measureCheckoutAllocation(repos, scan)
	footprint := &contract.HostInventoryFootprint{RunTmpBytes: map[string]int64{}, SharedBaseBytes: sharedBases, WorkspaceLinks: links}
	complete := measureData(&disk, e.root, tmpOwned, scan, projects, footprint.RunTmpBytes) && basesComplete
	diskSpan(disk)
	if e.url == "" {
		return cleanupLedger{}, 0
	}
	req := contract.HostInventoryRequest{Sessions: make([]contract.HostInventorySession, 0, len(entries)), Disk: &disk, RetentionTeardown: new(true), DiskProjects: projects, DiskSessionBytes: otherSessions, BudgetSwept: &swept}
	if complete {
		total := baseBytes
		for _, n := range []*float64{disk.SessionsWorktree, disk.SessionsOther, disk.ProjectGoCache, disk.RunTmp, disk.Candidates, disk.Spool, disk.Journal, disk.Releases, disk.Harnesses, disk.TmpOwned} {
			if n != nil {
				total += int64(*n)
			}
		}
		req.AllocatedBytes = &total
	} else {
		scan.missed("releases", nil) // the only cause that names no path of its own
		req.AllocationGap = &scan.gap
	}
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
					branchRefs = append(branchRefs, contract.InventoryBranchRef{Workspace: dir, Sha256: sha([]byte(ref)), Evidence: new(worktreeEvidence(worktree))})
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
		s := contract.HostInventorySession{Id: en.id, Bytes: float64(en.bytes), WorktreeBytes: &en.workBytes, ChangedAt: float64(en.changed.UnixMilli()), Output: &en.output, OutputOnly: en.outputOnly, Workspaces: workspaces}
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
	transcripts := scanTranscripts(transcriptAccounts(), e.sessions, filepath.Join(e.root, "sessions"))
	old, ask := transcriptCandidates(transcripts, time.Now())
	req.Transcripts = ask
	dehydrated := e.dehydratedSnapshots()
	for _, entry := range dehydrated {
		if !slices.Contains(req.DehydratedSessions, entry.session) {
			req.DehydratedSessions = append(req.DehydratedSessions, entry.session)
		}
	}
	if len(enc(req)) > maxRequestBytes {
		for i := range req.Sessions {
			req.Sessions[i].Branches = nil
		}
	}
	if len(enc(req)) > maxRequestBytes {
		// Keep the cleanup protocol usable for large legacy censuses.
		req.DiskProjects, req.DiskSessionBytes, req.AllocatedBytes = nil, nil, nil
		req.AllocationGap = new("inventory report: over the request limit")
	}
	if req.DiskProjects != nil {
		req.Footprint = footprint
		for i := range req.Sessions {
			req.Sessions[i].WorkspaceBytes = entries[i].workspaceBytes
		}
		if len(enc(req)) > maxRequestBytes {
			req.Footprint = nil
			for i := range req.Sessions {
				req.Sessions[i].WorkspaceBytes = nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(e.baseCtx(), time.Minute)
	defer cancel()
	a := sendWithClient(ctx, httpClient(time.Minute), e.url, e.token, contract.RouteInventory.Path, contract.RouteInventory.Path, req)
	report, c := e.reconcileInventory(startedAt, entries, a)
	var reply contract.HostInventoryReply
	if a.kind == answerOK && json.Unmarshal(a.value, &reply) == nil {
		ids := transcriptPlan(transcripts, old, reply.TranscriptsDrop)
		c.add(deleteTranscripts(e.baseCtx(), transcripts, ids, filepath.Join(e.root, "codex-instructions")))
		e.expireDehydratedSnapshots(dehydrated, reply.DehydratedDrop)
	}
	e.lastInventory.Store(report)
	if a.kind != answerOK || reply.Validate() != nil {
		return c, 0
	}
	return c, derefInt64(reply.BudgetSweepBytes)
}

func inventoryWorkspaceDirectory(worktree, direct string) string {
	if worktree == direct {
		return ""
	}
	return filepath.Base(filepath.Dir(worktree))
}

// Only Fleet session IDs are reported. An arbitrary legacy directory name can contain private text.
var inventorySessionID = regexp.MustCompile(`(?i)^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func (e *executor) reconcileInventory(startedAt int64, entries []inventoryEntry, a answer) (*contract.DiagnosisInventory, cleanupLedger) {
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
				candidate.Outcome = e.teardownUnknown(w, en.id)
			}
			report.Candidates = append(report.Candidates, candidate)
		}
		e.cleanupMu.Unlock()
	}
	return report, c
}

// teardownUnknown: the worktree of a session the coordinator has no live row for goes through teardown with the
// default keepWhen. Bot and ownership evidence come from the owning journal. The branch goes only when merged
// (git branch -d).
func (e *executor) teardownUnknown(w, session string) contract.InventoryOutcome {
	if privateGitPathExists(filepath.Dir(w)) {
		// The private Git registration does not identify the owning project checkout.
		return contract.InventoryOutcomeOwnershipUnverified
	}
	common, err := hardenedGit("-C", w, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return contract.InventoryOutcomeGitCommonDirError
	}
	top := filepath.Dir(strings.TrimSpace(string(common)))
	dir := filepath.Dir(w)
	bot, known, err := sessionBotStatus(e.baseCtx(), e.db, session)
	if err != nil {
		return contract.InventoryOutcomeJournalReadError
	}
	if !known || !e.insideDirs(dir) {
		return contract.InventoryOutcomeOwnershipUnverified
	}
	if bot {
		if err := cleanupWorkspaceFiles(dir, true); err != nil {
			return contract.InventoryOutcomeTeardownFailed
		}
		return contract.InventoryOutcomeBotRetained
	}
	name := session
	if filepath.Base(filepath.Dir(dir)) == "workspaces" { // a workspace's worktree: its branch names the workspace session
		name = session + "-" + filepath.Base(dir)
	}
	t, outcome := teardownWithOutcome(dir, name, top, contract.ProjectContext{}, teardownOptions{})
	if t.Removed {
		if cleanupWorkspaceFiles(dir, false) != nil {
			return contract.InventoryOutcomeTeardownFailed
		}
	}
	return outcome
}

// projectPersonal: the command's project has data: personal (docs/designs/fleet-project-access.md#personal-data).
func projectPersonal(project map[string]json.RawMessage) bool {
	var d string
	return json.Unmarshal(project["data"], &d) == nil && d == "personal"
}

func derefInt64(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func (e *executor) measureCheckoutAllocation(repos []knownRepository, scan *diskFileScan) (map[string]contract.DiskProjectAllocation, map[string]int64, int64, bool) {
	projects := map[string]contract.DiskProjectAllocation{}
	if e.cleanupDB == nil || repos == nil {
		scan.missed("journal checkouts", nil)
	}
	if e.cleanupDB == nil {
		return projects, nil, 0, false
	}
	rows, err := e.cleanupDB.QueryContext(e.baseCtx(), `SELECT json_extract(body, '$.payload.projectId'),
		coalesce(json_extract(env.value, '$.checkoutPath'), ''),
		coalesce(json_extract(body, '$.payload.workingDirectory'), ''), min(terminal) = 0
		FROM commands LEFT JOIN json_each(body, '$.payload.project.environments') env
		ON json_extract(env.value, '$.hostId') = ?
		WHERE json_type(body, '$.payload.projectId') = 'text'
		GROUP BY 1, 2, 3 ORDER BY 1, 2`, e.host)
	if err != nil {
		scan.missed("journal checkouts", err)
		return projects, nil, 0, false
	}
	defer rows.Close()
	owners := map[string]string{}
	sharedBases := map[string]bool{}
	complete := repos != nil
	checkoutBases := map[string]string{}
	for _, repo := range repos {
		for _, path := range repo.checkouts {
			checkoutBases[path] = repo.base
		}
	}
	targets := e.readinessCache.getTargets() // the checkouts of today's projects; nil until the coordinator sends them
	for rows.Next() {
		var project, declared, explicit string
		var open bool
		if err := rows.Scan(&project, &declared, &explicit, &open); err != nil {
			scan.missed("journal checkouts", err)
			return projects, nil, 0, false
		}
		projects[project] = contract.DiskProjectAllocation{}
		for _, path := range []string{declared, explicit} {
			if !filepath.IsAbs(path) {
				continue
			}
			absolute, err := canon(path)
			if err != nil {
				// A path that only finished commands name is no gap: no project has its checkout there now.
				named := open || targets == nil || slices.ContainsFunc(targets, func(t contract.HostReadinessTarget) bool { return str0(t.CheckoutPath) == path })
				if !errors.Is(err, fs.ErrNotExist) && named {
					complete = false
					scan.missed(path, err)
				}
				continue
			}
			base, knownCheckout := checkoutBases[absolute]
			if base == "" && !knownCheckout && path == declared && !slices.ContainsFunc(e.forbidden(), func(own string) bool {
				own, err := canon(own)
				return err == nil && under(own, absolute)
			}) {
				base = absolute // not a repository Fleet works in: its files count as they are
				if link, err := os.Lstat(filepath.Join(base, ".git")); err == nil && !link.IsDir() {
					complete = false // a linked worktree: Git did not name its main repository
					scan.missed(base, errNotRepository)
				}
			}
			if base == "" {
				if knownCheckout || path == declared {
					complete = false
					scan.missed(absolute, errNotRepository)
				}
			} else {
				if first, found := owners[base]; !found {
					owners[base] = project
				} else if first != project {
					sharedBases[base] = true
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		scan.missed("journal checkouts", err)
		return projects, nil, 0, false
	}
	var total int64
	sharedBytes := map[string]int64{}
	for _, base := range slices.Sorted(maps.Keys(owners)) {
		project := owners[base]
		n, measured := scan.measure(base, nil)
		if !measured {
			complete = false
			scan.missed(base, scan.err)
		}
		total += n
		v := projects[project]
		v.BaseCheckouts = new(n + derefInt64(v.BaseCheckouts))
		if sharedBases[base] {
			sharedBytes[project] += n
		}
		projects[project] = v
	}
	return projects, sharedBytes, total, complete
}
