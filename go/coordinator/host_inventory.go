package main

// Host inventory (docs/designs/fleet-host-cleanup.md sections 10 and 11): once an hour each host sends the session
// directories that still hold a worktree, with its disk reading. One read classifies the whole batch; one write queues
// the teardowns of settled sessions and keeps the summary for hosts_list (disk) and the leftovers rule. A session the
// coordinator has no live row for, or whose work moved to another host, is answered unknown: the host tears it down
// itself.

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

func init() {
	hostRoute(contract.RouteInventory, hostInventory)
}

const maxInventorySessions = 5000

// inventorySummary: the host's latest inventory as hosts_list shows it (HostDiskReading) plus the ids the leftovers
// rule compares between two inventories.
type inventorySummary struct {
	contract.HostDiskReading
	AllocationReported   bool                `json:"allocationReported,omitempty"`
	AllocatedBytes       *int64              `json:"allocatedBytes,omitempty"`
	AllocationGap        string              `json:"allocationGap,omitempty"` // why AllocatedBytes is absent
	BudgetSwept          bool                `json:"budgetSwept,omitempty"`
	IdleBytes            int64               `json:"idleBytes,omitempty"`
	Footprint            *diskFootprint      `json:"footprint,omitempty"`
	Leftovers            []string            `json:"leftovers,omitempty"` // teardown or unknown in this inventory
	Repeated             int64               `json:"repeated"`            // of them, also leftovers in the previous inventory
	RepeatedBytes        float64             `json:"repeatedBytes,omitempty"`
	Kept                 int64               `json:"kept"` // settled sessions whose teardown kept the worktree (keepWhen)
	Deferred             int64               `json:"deferred"`
	TerminalKeep         *int64              `json:"terminalKeep,omitempty"`
	ClosedTaskWorktrees  *map[string]int     `json:"closedTaskWorktrees,omitempty"`
	OutputOnlyLeftovers  *int64              `json:"outputOnlyLeftovers,omitempty"`
	Personal             map[string]int64    `json:"personal,omitempty"`   // personal projects: worktrees still holding output/
	PersonalOutputTraces map[string][]string `json:"personalOutputTraces"` // nil on reports without workspace evidence
}

// inventoryVerdict: what the coordinator answers for one session of the batch.
type inventoryVerdict int

const (
	inventoryKeep inventoryVerdict = iota
	inventoryDeferred
	inventoryTeardown
	inventoryUnknown
	inventoryRetained
	inventoryKept // settled, but an earlier teardown kept it (keepWhen): left alone, counted
)

// classifyInventory: the verdict for one session row (InventorySessions).
func classifyInventory(r db.InventorySessionsRow) inventoryVerdict {
	switch {
	case !r.Known:
		return inventoryUnknown
	case r.Live:
		return inventoryKeep
	case r.Busy || r.Asking || r.Uploading:
		return inventoryDeferred
	case !(r.Archived || r.TaskTerminal || r.Accepted || r.Bot || r.AllTerminal && (r.Pipeline || r.Review || r.Taskless)):
		return inventoryRetained
	}
	return inventoryTeardown
}

func hostInventory(q *Request, b *contract.HostInventoryRequest) (contract.HostInventoryReply, error) {
	host := hostOf(q)
	out := contract.HostInventoryReply{Teardown: []string{}, Unknown: []string{}}
	ids := make([]string, 0, len(b.Sessions))
	bytes := map[string]float64{}
	workBytes := map[string]int64{}
	attribution := map[string]contract.DiskProjectAllocation{}
	output := map[string]bool{}
	outputAbsent := map[string]bool{}
	outputOnly := map[string]*bool{}
	workspaces := map[string][]string{}
	branchScans := map[string]*contract.InventoryBranchScan{}
	measuredAll := b.RetentionTeardown != nil && *b.RetentionTeardown && b.Disk != nil && b.Disk.SessionGoCacheCount != nil
	for _, s := range b.Sessions {
		if s.Id == "" || len(ids) >= maxInventorySessions {
			measuredAll = false
			continue
		}
		if _, duplicate := bytes[s.Id]; !duplicate {
			ids = append(ids, s.Id)
		} else {
			// Both roots can temporarily contain this session. The executor
			// reports the legacy root last and will use it until it is swept.
			measuredAll = false
		}
		bytes[s.Id] += s.Bytes
		workBytes[s.Id] += deref64(s.WorktreeBytes)
		output[s.Id] = s.Output != nil && *s.Output
		// A partial output census omits OutputOnly even when Output is false.
		outputAbsent[s.Id] = s.Output != nil && !*s.Output && s.OutputOnly != nil && !*s.OutputOnly
		outputOnly[s.Id] = s.OutputOnly
		workspaces[s.Id] = s.Workspaces
		branchScans[s.Id] = s.Branches
	}
	summary := inventorySummary{HostDiskReading: contract.HostDiskReading{Projects: []contract.HostDiskProject{}}}
	if b.Disk != nil {
		summary.Disk = *b.Disk
	}
	var at, saved int64
	var scans []personalOutputScan
	var outputKeys map[string]map[string]string
	if json.Unmarshal(b.PersonalOutputKeys, &outputKeys) != nil {
		outputKeys = nil
	}
	keysBySession := make(map[string][]personalOutputKey)
	for _, id := range ids {
		if output[id] {
			keysBySession[id] = inventoryPersonalOutputKeys(workspaces[id], outputKeys[id])
		}
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		timing := beginHostInventoryHold(q, len(bytes))
		scans = nil
		summary.AllocatedBytes = b.AllocatedBytes
		summary.AllocationGap = deref(b.AllocationGap)
		summary.AllocationReported = b.BudgetSwept != nil
		summary.BudgetSwept = b.BudgetSwept != nil && *b.BudgetSwept
		out.BudgetSweepBytes = nil
		summary.IdleBytes = 0
		summary.Footprint = nil
		attribution = make(map[string]contract.DiskProjectAllocation, len(b.DiskProjects))
		for id, value := range b.DiskProjects {
			if b.Footprint != nil && value.BaseCheckouts != nil {
				shared := b.Footprint.SharedBaseBytes[id]
				value.BaseCheckouts = new(*value.BaseCheckouts - min(max(0, shared), *value.BaseCheckouts))
			}
			attribution[id] = value
		}
		if outputKeys != nil {
			summary.PersonalOutputTraces = make(map[string][]string)
		}
		var prev inventorySummary
		phaseStarted := time.Now()
		if r, err := q.db().HostObservationOf(q.ctx(), host); err == nil {
			var p struct {
				Inventory inventorySummary `json:"inventory"`
			}
			json.Unmarshal(r.Payload, &p)
			prev = p.Inventory
		}
		timing.previous.record(time.Since(phaseStarted))
		at = max(nowMs(), int64(prev.At)+1)
		summary.At = float64(at)
		// Retry after Git removal even if the host no longer reports a worktree.
		phaseStarted = time.Now()
		retries, err := q.db().InventoryReleaseRetrySessions(q.ctx(), &host)
		timing.retrySelector.record(time.Since(phaseStarted))
		if err != nil {
			return err
		}
		timing.selectedRetries = len(retries)
		for _, id := range retries {
			if _, reported := bytes[id]; !reported {
				ids = append(ids, id)
				timing.addedRetries++
			}
		}
		timing.batchIDs = len(ids)
		phaseStarted = time.Now()
		rows, err := q.db().InventorySessions(q.ctx(), ids)
		timing.batch.record(time.Since(phaseStarted))
		if err != nil {
			return err
		}
		projects := map[string]*contract.HostDiskProject{}
		footprint, err := inventoryFootprint(q, host, b, ids[:len(bytes)])
		if err != nil {
			return err
		}
		var terminalKeep, outputOnlyLeftovers int64
		outputOnlyComplete := measuredAll
		closedComplete := measuredAll
		closedWorktrees := map[string]int{}
		for _, r := range rows {
			rowStarted, freshBefore := time.Now(), timing.fresh.elapsed
			if _, reported := bytes[r.ID]; !reported {
				_, err := inventoryTeardownOf(q, host, r, nil, false, nil, nil)
				timing.recordRow(false, rowStarted, freshBefore)
				if err != nil {
					return err
				}
				continue
			}
			p := projects[r.ProjectID]
			if p == nil {
				p = &contract.HostDiskProject{ProjectId: r.ProjectID}
				projects[r.ProjectID] = p
			}
			p.Bytes += bytes[r.ID]
			p.Worktrees++
			if b.AllocatedBytes != nil || b.DiskProjects != nil {
				value := attribution[r.ProjectID]
				value.Worktrees = new(deref64(value.Worktrees) + workBytes[r.ID])
				value.Sessions = new(deref64(value.Sessions) + max(0, int64(bytes[r.ID])-workBytes[r.ID]))
				attribution[r.ProjectID] = value
			}
			if r.Known && r.TaskTerminal {
				if n := len(workspaces[r.ID]); n > 0 {
					closedWorktrees[r.ID] = n
				} else {
					closedComplete = false
				}
			}
			var queued map[string]bool
			if footprint != nil {
				queued = map[string]bool{}
			}
			verdict, err := inventoryTeardownOf(q, host, r, workspaces[r.ID], outputAbsent[r.ID], branchScans[r.ID], queued)
			if err != nil {
				timing.recordRow(true, rowStarted, freshBefore)
				return err
			}
			if footprint != nil {
				footprint.addSession(r, verdict, queued)
			}
			if verdict == inventoryKeep && r.AllTerminal {
				terminalKeep++
			}
			if !r.Live && !r.Bot && verdict != inventoryRetained {
				switch result := outputOnly[r.ID]; {
				case result == nil:
					outputOnlyComplete = false
				case *result:
					outputOnlyLeftovers++
				}
			}
			switch verdict {
			case inventoryTeardown:
				summary.IdleBytes += int64(bytes[r.ID])
				out.Teardown = append(out.Teardown, r.ID)
			case inventoryKept:
				summary.Kept++
				timing.reportedKept++
			case inventoryUnknown:
				summary.IdleBytes += int64(bytes[r.ID])
				out.Unknown = append(out.Unknown, r.ID)
			case inventoryKeep:
				out.Keep++
			case inventoryDeferred:
				summary.Deferred++
				timing.reportedDeferred++
			}
			timing.recordRow(true, rowStarted, freshBefore)
		}
		if len(b.DiskSessionBytes) > 0 {
			otherIDs := slices.Sorted(maps.Keys(b.DiskSessionBytes))
			if len(otherIDs) > maxInventorySessions {
				otherIDs = otherIDs[:maxInventorySessions]
			}
			otherRows, err := q.db().InventorySessions(q.ctx(), otherIDs)
			if err != nil {
				return err
			}
			for _, r := range otherRows {
				if footprint != nil {
					footprint.addOtherSession(r, b.DiskSessionBytes[r.ID])
				}
				value := attribution[r.ProjectID]
				value.Sessions = new(deref64(value.Sessions) + b.DiskSessionBytes[r.ID])
				attribution[r.ProjectID] = value
			}
		}
		if footprint != nil {
			summary.Footprint = footprint.finish(b, attribution)
		}
		phaseStarted = time.Now()
		if measuredAll {
			summary.TerminalKeep = &terminalKeep
		}
		if closedComplete {
			summary.ClosedTaskWorktrees = &closedWorktrees
		}
		if outputOnlyComplete {
			summary.OutputOnlyLeftovers = &outputOnlyLeftovers
		}
		out.Deferred = &summary.Deferred
		summary.Keep, summary.Teardown, summary.Unknown = out.Keep, int64(len(out.Teardown)), int64(len(out.Unknown))
		for _, id := range append(slices.Clone(out.Teardown), out.Unknown...) {
			summary.Leftovers = append(summary.Leftovers, id)
			if summary.LeftoverBytes == nil {
				summary.LeftoverBytes = new(float64)
			}
			*summary.LeftoverBytes += bytes[id]
			if slices.Contains(prev.Leftovers, id) {
				summary.Repeated++
				summary.RepeatedBytes += bytes[id]
			}
		}
		personal := map[string]bool{}
		for _, r := range rows {
			if !output[r.ID] || r.ProjectID == "" {
				continue
			}
			isPersonal, checked := personal[r.ProjectID]
			if !checked {
				subStarted := time.Now()
				isPersonal = projectPersonal(q, r.ProjectID)
				personal[r.ProjectID] = isPersonal
				timing.summaryPersonal.record(time.Since(subStarted))
			}
			if isPersonal {
				if summary.Personal == nil {
					summary.Personal = map[string]int64{}
				}
				summary.Personal[r.ProjectID]++
				subStarted := time.Now()
				rowScans := inventoryPersonalOutputScans(q, host, r, keysBySession[r.ID])
				timing.summaryScans.record(time.Since(subStarted))
				for _, scan := range rowScans {
					summary.PersonalOutputTraces[r.ProjectID] = append(summary.PersonalOutputTraces[r.ProjectID], scan.key)
					scans = append(scans, scan)
				}
			}
		}
		for _, p := range projects {
			summary.Projects = append(summary.Projects, *p)
		}
		slices.SortFunc(summary.Projects, func(a, b contract.HostDiskProject) int {
			switch {
			case a.Bytes > b.Bytes:
				return -1
			case a.Bytes < b.Bytes:
				return 1
			}
			return 0
		})
		if b.AllocatedBytes != nil {
			h, err := liveHost(q, host)
			if err != nil {
				return err
			}
			if !summary.BudgetSwept && h != nil && summary.overDiskWatermark(h.FleetMaxBytes) {
				need := summary.IdleBytes
				if h.FleetMaxBytes != nil {
					need = max(need, *summary.AllocatedBytes-(*h.FleetMaxBytes-*h.FleetMaxBytes/5)+1)
				}
				out.BudgetSweepBytes = &need
			}
		}
		summaryElapsed := time.Since(phaseStarted)
		timing.reported.record(summaryElapsed)
		if other, ok := (hostInventoryPhase{elapsed: summaryElapsed}).remainder(timing.summaryPersonal, timing.summaryScans); ok {
			timing.summaryOther.record(other)
		}
		phaseStarted = time.Now()
		n, err := q.db().HostInventorySet(q.ctx(), db.HostInventorySetParams{ID: host, Inventory: jsonBytes(summary)})
		timing.save.record(time.Since(phaseStarted))
		saved = n
		if err == nil && n > 0 && summary.AllocationReported {
			wakeDispatchAfter(q)
			return wakeWaitingScripts(q)
		}
		return err
	})
	if err == nil && saved > 0 {
		for _, scan := range scans {
			scan.record(host, at)
		}
		out.InventoryAt = &at
		if summary.AllocationReported {
			recordDiskAllocation(host, at, summary, attribution)
		}
	}
	if b.RetentionTeardown == nil || !*b.RetentionTeardown {
		// Old executors blindly discard output on orphan cleanup.
		out.Unknown = []string{}
	}
	// Transcript retention needs current committed references, independent of
	// the inventory write and its GLOBAL queue.
	if err == nil && (len(b.Transcripts) > 0 || len(b.DehydratedSessions) > 0) {
		err = q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
			if len(b.Transcripts) > 0 {
				out.TranscriptsDrop, err = transcriptsToDrop(q, b.Transcripts)
				if err != nil {
					return err
				}
			}
			if len(b.DehydratedSessions) > 0 {
				out.DehydratedDrop, err = q.db().InventoryExpiredWorktreeSnapshots(q.ctx(), db.InventoryExpiredWorktreeSnapshotsParams{
					HostID: host, Sessions: b.DehydratedSessions,
				})
			}
			return err
		})
	}
	return out, err
}

// transcriptsToDrop: of the ids a host asks about, those no open or bot conversation holds.
func transcriptsToDrop(q *Request, ids []string) ([]string, error) {
	kept, err := q.db().InventoryKeptTranscripts(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(kept))
	for _, id := range kept {
		keep[id] = true
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return keep[id] }), nil
}

type personalOutputScan struct {
	key, project, execution, state string
}

type personalOutputKey struct {
	dir, key string
}

// The reported keys only depend on the request. Their run attribution uses
// current state in the inventory write transaction.
func inventoryPersonalOutputKeys(dirs []string, keys map[string]string) []personalOutputKey {
	var result []personalOutputKey
	seen := map[string]bool{}
	for _, dir := range dirs {
		key := keys[dir]
		if len(key) == 32 && !seen[key] && strings.Trim(key, "0123456789abcdef") == "" && strings.Trim(key, "0") != "" {
			seen[key] = true
			result = append(result, personalOutputKey{dir: dir, key: key})
		}
	}
	return result
}

func inventoryPersonalOutputScans(q *Request, host string, row db.InventorySessionsRow, keys []personalOutputKey) []personalOutputScan {
	if len(keys) == 0 {
		return nil
	}
	var runs []agentExecution
	if row.Known {
		runs, _ = agentExecutions(q, row.ID)
	}
	scans := make([]personalOutputScan, 0, len(keys))
	for _, key := range keys {
		execution, state := inventoryOutputRun(host, row.ProjectID, key.dir, runs)
		scans = append(scans, personalOutputScan{key: key.key, project: row.ProjectID, execution: execution, state: state})
	}
	return scans
}

func inventoryOutputRun(host, project, dir string, runs []agentExecution) (execution, state string) {
	state = "unknown"
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if deref(r.HostID) != host || r.ProjectID != project {
			continue
		}
		var workspace string
		if r.Dispatch != nil {
			workspace = deref(r.Dispatch.WorkspaceKey)
		}
		if contract.WorkspaceDirectory(workspace) != dir {
			continue
		}
		switch r.State {
		case "preparing", "running", "waiting":
			return r.ID, r.State
		case "succeeded", "failed", "cancelled":
			if execution == "" {
				execution, state = r.ID, r.State
			}
		}
	}
	return execution, state
}

func (s personalOutputScan) record(host string, at int64) {
	ctx := obs.WithRun(context.Background(), obs.Run{ProjectID: s.project, ExecutionID: s.execution})
	_, span := obs.Start(ctx, "personal-output.inventory", obs.KindCheck)
	span.TraceID = s.key
	span.HostID = host
	span.Set("fleet.inventory.at", strconv.FormatInt(at, 10))
	span.Set("fleet.run.state", s.state)
	span.End(nil)
}

// inventoryTeardownOf uses the most recent launch for each workspace the
// reporting host still holds. The delivery path visits the same launch set.
func inventoryTeardownOf(q *Request, host string, r db.InventorySessionsRow, workspaceDirs []string, outputAbsent bool, branchScan *contract.InventoryBranchScan, queuedWorkspaces map[string]bool) (inventoryVerdict, error) {
	verdict := classifyInventory(r)
	dehydrate := (verdict == inventoryRetained || verdict == inventoryDeferred && !r.Busy && !r.Uploading) &&
		host != "" && !r.Bot && !r.Taskless && !r.Review && !r.Pipeline && !r.Archived && !r.TaskTerminal && !r.Accepted &&
		len(workspaceDirs) > 0
	if dehydrate {
		ready, err := capable(q, host, string(contract.CapabilityWorktreeDehydrateV1))
		if err != nil {
			return inventoryDeferred, err
		}
		dehydrate = ready
	}
	if verdict != inventoryTeardown && !dehydrate {
		return verdict, nil
	}
	// A new turn uses this same lock before reading its release fence.
	// Recheck after taking it so an inventory cannot race an admitted turn.
	lock := "session:" + r.ID
	// Timing only: sub-phases of an inventory row (host_inventory_timing.go).
	var inventoryHold *hostInventoryHold
	if host != "" {
		inventoryHold = inventoryHoldOf(q)
	}
	subStarted := time.Now()
	sub := func(p func(*hostInventorySplit) *hostInventoryPhase) {
		now := time.Now()
		if inventoryHold != nil {
			p(&inventoryHold.row).record(now.Sub(subStarted))
		}
		subStarted = now
	}
	if !txHasLock(q.tx, lock) {
		if !canAcquireTxLock(q.tx, lock) {
			return inventoryDeferred, nil
		}
		subStarted = time.Now()
		busy, err := trySessionLock(q, r.ID)
		sub(func(s *hostInventorySplit) *hostInventoryPhase { return &s.sessionLock })
		if err != nil || busy {
			return inventoryDeferred, err
		}
		readStarted := time.Now()
		current, err := q.db().InventorySessions(q.ctx(), []string{r.ID})
		if inventoryHold != nil {
			inventoryHold.fresh.record(time.Since(readStarted))
		}
		if err != nil {
			return inventoryKeep, err
		}
		r = current[0]
		fresh := classifyInventory(r)
		if fresh != verdict {
			return inventoryDeferred, nil
		}
	}
	subStarted = time.Now()
	s, err := sessionByID(q, r.ID)
	sub(func(s *hostInventorySplit) *hostInventoryPhase { return &s.session })
	if err != nil {
		return inventoryKeep, err
	}
	if r.TaskTerminal || r.BotSubjectClosed {
		// Closing work has already authorized this coordinator-owned
		// action, including when the closer cannot edit the session.
		err := unscopedNoVal(q, func() error { return markSessionArchived(q, &s) })
		sub(func(s *hostInventorySplit) *hostInventoryPhase { return &s.archive })
		if err != nil {
			return inventoryKeep, err
		}
	}
	subStarted = time.Now()
	candidates, ids, err := inventoryLastRuns(q, r.ID, host, workspaceDirs)
	sub(func(s *hostInventorySplit) *hostInventoryPhase { return &s.runs })
	if err != nil {
		return inventoryKeep, err
	}
	if len(ids) == 0 {
		return inventoryKept, nil
	}
	subStarted = time.Now()
	kept, err := q.db().KeptTeardownWorkspaces(q.ctx(), ids)
	sub(func(s *hostInventorySplit) *hostInventoryPhase { return &s.kept })
	if err != nil {
		return inventoryKeep, err
	}
	var merges map[string]sessionMergeEvidence
	if err := json.Unmarshal(r.Merges, &merges); err != nil {
		return inventoryKeep, err
	}
	verdict = inventoryKept
	if dehydrate {
		verdict = inventoryRetained
	}
	keepBot := r.Bot && !(r.TaskTerminal || r.BotSubjectClosed || r.Archived)
	if keepBot {
		verdict = inventoryRetained
	}
	previous := make(map[string]db.KeptTeardownWorkspacesRow, len(kept))
	for _, result := range kept {
		previous[result.RunID] = result
	}
	for _, last := range candidates {
		result := previous[last.ID]
		if keepBot && (result.Reason == "teardown-failed" || result.Reason == "bot-retained") {
			continue
		}
		if host == "" && result.Removed && result.Reason == "" && !r.TaskCancelled {
			continue
		}
		var nested time.Duration
		if inventoryHold != nil {
			inventoryHold.inCommand = true
			nested = inventoryHold.row.hostChecks.elapsed + inventoryHold.row.outputs.elapsed
		}
		subStarted = time.Now()
		cmd, err := teardownCommandWith(q, s, *last, teardownFlags{
			preserveSource: true, deleteBranch: r.Accepted || r.Pipeline, outputsStored: r.OutputsStored != nil && *r.OutputsStored, step: r.Pipeline,
			release: !keepBot && !dehydrate, dehydrate: dehydrate, keepBranch: r.TaskFailed || (!r.Archived && !r.Bot && r.Taskless && !r.Review && !r.Pipeline),
			discardSource: r.TaskCancelled, keepBot: keepBot, merges: merges, priorKeep: result,
			outputAbsent: outputAbsent, branchScan: branchScan,
		})
		if inventoryHold != nil {
			inventoryHold.inCommand = false
			nested = inventoryHold.row.hostChecks.elapsed + inventoryHold.row.outputs.elapsed - nested
			inventoryHold.row.command.record(time.Since(subStarted) - nested)
		}
		if err != nil {
			return inventoryKeep, err
		}
		if _, queued := cmd.(agentCommand); queued && !dehydrate {
			verdict = inventoryTeardown
			if queuedWorkspaces != nil {
				dir := ""
				if last.Dispatch != nil {
					dir = contract.WorkspaceDirectory(deref(last.Dispatch.WorkspaceKey))
				}
				queuedWorkspaces[dir] = true
			}
		}
	}
	return verdict, nil
}

// inventoryLastRuns: the session's last run per (host, workspace directory), newest first, limited to the
// reporting host and to workspaceDirs when given. It reads every run's host and workspace key but only the chosen
// runs whole: a long bot session has thousands of runs, and reading them all whole held GLOBAL during inventory.
func inventoryLastRuns(q *Request, sid, host string, workspaceDirs []string) ([]*agentExecution, []string, error) {
	rs, err := q.db().ExecutionWorkspacesOfSession(q.ctx(), db.ExecutionWorkspacesOfSessionParams{SessionID: sid, HostID: host})
	if err != nil {
		return nil, nil, err
	}
	var candidates []*agentExecution
	var ids []string
	seen := map[[2]string]bool{}
	for i := len(rs) - 1; i >= 0; i-- {
		run := rs[i]
		if run.HostID == "" || host != "" && run.HostID != host {
			continue
		}
		dir := contract.WorkspaceDirectory(run.WorkspaceKey)
		key := [2]string{run.HostID, dir}
		if seen[key] || workspaceDirs != nil && !slices.Contains(workspaceDirs, dir) {
			continue
		}
		seen[key] = true
		e, err := getExecution(q, run.ID)
		if err != nil {
			return nil, nil, err
		}
		candidates = append(candidates, &e)
		ids = append(ids, run.ID)
	}
	return candidates, ids, nil
}

// projectPersonal: the project's settings say data: personal (fleet-project-access.md#personal-data).
func projectPersonal(q *Request, id string) bool {
	head, found, err := headText(q, "project", id)
	return err == nil && found && projectHeadSettings(id, head).text("data") == "personal"
}

// overDiskWatermark: the host is asked for a guarded sweep. The Problem has its own test (diskBudgetFinding).
func (s inventorySummary) overDiskWatermark(limit *int64) bool {
	return s.AllocatedBytes != nil && (s.IdleBytes > 0 || limit != nil && *s.AllocatedBytes >= *limit-*limit/5)
}

func recordDiskAllocation(host string, at int64, summary inventorySummary, projects map[string]contract.DiskProjectAllocation) {
	for project, p := range projects {
		if project == "" {
			continue
		}
		_, span := obs.Start(obs.WithRun(context.Background(), obs.Run{ProjectID: project}), "host.disk", obs.KindCheck)
		span.HostID = host
		span.Set("fleet.disk.scope", "project")
		if summary.Footprint != nil && !summary.Footprint.AttributionPartial {
			span.Set(exclusiveDiskProjectAttribute, "exclusive")
		}
		if summary.AllocatedBytes == nil {
			span.Set("fleet.disk.coverage", "partial")
		}
		span.Set("fleet.inventory.at", strconv.FormatInt(at, 10))
		for key, value := range map[string]*int64{
			"worktrees": p.Worktrees, "sessions": p.Sessions, "project_go_cache": p.ProjectGoCache, "base_checkouts": p.BaseCheckouts,
		} {
			if value != nil {
				span.Set("fleet.disk."+key, strconv.FormatInt(*value, 10))
			}
		}
		span.End(nil)
	}
	_, span := obs.Start(context.Background(), "host.disk.allocation", obs.KindCheck)
	span.HostID = host
	span.Set("fleet.inventory.at", strconv.FormatInt(at, 10))
	span.Set("fleet.disk.idle", strconv.FormatInt(summary.IdleBytes, 10))
	if summary.AllocatedBytes == nil {
		span.Set("fleet.disk.coverage", "partial")
		if summary.AllocationGap != "" {
			span.Set("fleet.disk.coverage_gap", summary.AllocationGap)
		}
	} else {
		span.Set("fleet.disk.coverage", "complete")
		span.Set("fleet.disk.allocated", strconv.FormatInt(*summary.AllocatedBytes, 10))
	}
	span.End(nil)
}
