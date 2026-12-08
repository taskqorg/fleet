package main

// Host inventory (docs/designs/fleet-host-cleanup.md sections 10 and 11): once an hour each host sends the session
// directories that still hold a worktree, with its disk reading. One read classifies the whole batch; one write queues
// the teardowns of settled sessions and keeps the summary for hosts_list (disk) and the leftovers rule. A session the
// coordinator has no live row for, or whose work moved to another host, is answered unknown: the host tears it down
// itself.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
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

// inventorySummary: the host's latest inventory as hosts_list shows it (HostDiskReading) plus the ids the leftovers
// rule compares between two inventories.
type inventorySummary struct {
	contract.HostDiskReading
	Leftovers            []string            `json:"leftovers,omitempty"` // teardown or unknown in this inventory
	Repeated             int64               `json:"repeated"`            // of them, also leftovers in the previous inventory
	Kept                 int64               `json:"kept"`                // settled sessions whose teardown kept the worktree (keepWhen)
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
	case !(r.Archived || r.Pipeline || r.Accepted || r.TaskTerminal || r.Bot || string(r.Merges) != "{}" && len(r.Merges) > 0):
		return inventoryRetained
	}
	return inventoryTeardown
}

func hostInventory(q *Request, b *contract.HostInventoryRequest) (contract.HostInventoryReply, error) {
	host := hostOf(q)
	out := contract.HostInventoryReply{Teardown: []string{}, Unknown: []string{}}
	ids := make([]string, 0, len(b.Sessions))
	bytes := map[string]float64{}
	output := map[string]bool{}
	outputAbsent := map[string]bool{}
	outputOnly := map[string]*bool{}
	workspaces := map[string][]string{}
	branchScans := map[string]*contract.InventoryBranchScan{}
	measuredAll := b.RetentionTeardown != nil && *b.RetentionTeardown && b.Disk != nil && b.Disk.SessionGoCacheCount != nil
	for _, s := range b.Sessions {
		if s.Id == "" || len(ids) >= 5000 {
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
	var windows bool
	var scans []personalOutputScan
	var outputKeys map[string]map[string]string
	if json.Unmarshal(b.PersonalOutputKeys, &outputKeys) != nil {
		outputKeys = nil
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		scans = nil
		if outputKeys != nil {
			summary.PersonalOutputTraces = make(map[string][]string)
		}
		var prev inventorySummary
		if r, err := q.db().HostObservationOf(q.ctx(), host); err == nil {
			var p struct {
				Inventory inventorySummary  `json:"inventory"`
				Platform  contract.Platform `json:"platform"`
			}
			json.Unmarshal(r.Payload, &p)
			prev = p.Inventory
			windows = p.Platform == contract.PlatformWin32
		}
		at = max(nowMs(), int64(prev.At)+1)
		summary.At = float64(at)
		rows, err := q.db().InventorySessions(q.ctx(), ids)
		if err != nil {
			return err
		}
		projects := map[string]*contract.HostDiskProject{}
		var terminalKeep, outputOnlyLeftovers int64
		outputOnlyComplete := measuredAll
		closedComplete := measuredAll
		closedWorktrees := map[string]int{}
		for _, r := range rows {
			p := projects[r.ProjectID]
			if p == nil {
				p = &contract.HostDiskProject{ProjectId: r.ProjectID}
				projects[r.ProjectID] = p
			}
			p.Bytes += bytes[r.ID]
			p.Worktrees++
			if r.Known && r.TaskTerminal {
				if n := len(workspaces[r.ID]); n > 0 {
					closedWorktrees[r.ID] = n
				} else {
					closedComplete = false
				}
			}
			verdict, err := inventoryTeardownOf(q, host, r, workspaces[r.ID], outputAbsent[r.ID], branchScans[r.ID])
			if err != nil {
				return err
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
				out.Teardown = append(out.Teardown, r.ID)
			case inventoryKept:
				summary.Kept++
			case inventoryUnknown:
				out.Unknown = append(out.Unknown, r.ID)
			case inventoryKeep:
				out.Keep++
			case inventoryDeferred:
				summary.Deferred++
			}
		}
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
			}
		}
		personal := map[string]bool{}
		for id := range projects {
			if id != "" {
				personal[id] = projectPersonal(q, id)
			}
		}
		for _, r := range rows {
			if output[r.ID] && personal[r.ProjectID] {
				if summary.Personal == nil {
					summary.Personal = map[string]int64{}
				}
				summary.Personal[r.ProjectID]++
				for _, scan := range inventoryPersonalOutputScans(q, host, r, workspaces[r.ID], outputKeys[r.ID]) {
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
		n, err := q.db().HostInventorySet(q.ctx(), db.HostInventorySetParams{ID: host, Inventory: jsonBytes(summary)})
		saved = n
		return err
	})
	if err == nil && saved > 0 {
		for _, scan := range scans {
			scan.record(host, at)
		}
		out.InventoryAt = &at
		if windows {
			out.RetainDiagnostic = ptr(true)
		}
	}
	if b.RetentionTeardown == nil || !*b.RetentionTeardown {
		// Old executors blindly discard output on orphan cleanup.
		out.Unknown = []string{}
	}
	return out, err
}

type personalOutputScan struct {
	key, project, execution, state string
}

func inventoryPersonalOutputScans(q *Request, host string, row db.InventorySessionsRow, dirs []string, keys map[string]string) []personalOutputScan {
	if len(dirs) == 0 || len(keys) == 0 {
		return nil
	}
	var runs []agentExecution
	if row.Known {
		runs, _ = agentExecutions(q, row.ID)
	}
	var scans []personalOutputScan
	seen := map[string]bool{}
	for _, dir := range dirs {
		key := keys[dir]
		if len(key) == 32 && !seen[key] && strings.Trim(key, "0123456789abcdef") == "" && strings.Trim(key, "0") != "" {
			seen[key] = true
			execution, state := inventoryOutputRun(host, row.ProjectID, dir, runs)
			scans = append(scans, personalOutputScan{key: key, project: row.ProjectID, execution: execution, state: state})
		}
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

var inventoryDiagnosticKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Decode the optional projection independently so malformed evidence cannot hold up a host's commands.
func recordInventoryDiagnostic(q *Request, host string, b *contract.PollRequest) *int64 {
	if b.Platform != contract.PlatformWin32 || len(b.InventoryDiagnostic) == 0 {
		return nil
	}
	sample, err := decodeValid[contract.InventoryDiagnostic](b.InventoryDiagnostic, true)
	if err != nil || sample.InventoryAt <= 0 {
		return nil
	}
	for _, d := range sample.Directories {
		if d.Bytes < 0 || !inventoryDiagnosticKey.MatchString(d.Key) {
			return nil
		}
	}
	for _, r := range sample.Sweep {
		if !inventoryDiagnosticKey.MatchString(r.Key) {
			return nil
		}
	}
	for _, r := range sample.Reconciled {
		if !inventoryDiagnosticKey.MatchString(r.Key) {
			return nil
		}
	}
	if err := q.app.store.Write(q.ctx(), nil, []string{"host:" + host}, func(q *Request) error {
		return q.db().HostInventoryDiagnosticSet(q.ctx(), db.HostInventoryDiagnosticSetParams{
			ID: host, InventoryAt: sample.InventoryAt, Snapshot: jsonBytes(sample),
		})
	}); err != nil {
		log.Print("host inventory diagnostic storage failed")
		return nil
	}
	return &sample.InventoryAt
}

// inventoryTeardownOf uses the most recent launch for each workspace the
// reporting host still holds. The delivery path visits the same launch set.
func inventoryTeardownOf(q *Request, host string, r db.InventorySessionsRow, workspaceDirs []string, outputAbsent bool, branchScan *contract.InventoryBranchScan) (inventoryVerdict, error) {
	if verdict := classifyInventory(r); verdict != inventoryTeardown {
		return verdict, nil
	}
	s, err := sessionByID(q, r.ID)
	if err != nil {
		return inventoryKeep, err
	}
	es, err := agentExecutions(q, r.ID)
	if err != nil {
		return inventoryKeep, err
	}
	var candidates []*agentExecution
	var ids []string
	seen := map[[2]string]bool{}
	for i := len(es) - 1; i >= 0; i-- {
		run := &es[i]
		runHost := deref(run.HostID)
		if runHost == "" || host != "" && runHost != host {
			continue
		}
		var workspace string
		if run.Dispatch != nil {
			workspace = deref(run.Dispatch.WorkspaceKey)
		}
		dir := contract.WorkspaceDirectory(workspace)
		key := [2]string{runHost, dir}
		if seen[key] || workspaceDirs != nil && !slices.Contains(workspaceDirs, dir) {
			continue
		}
		seen[key] = true
		candidates = append(candidates, run)
		ids = append(ids, run.ID)
	}
	if len(ids) == 0 {
		return inventoryKept, nil
	}
	kept, err := q.db().KeptTeardownWorkspaces(q.ctx(), ids)
	if err != nil {
		return inventoryKeep, err
	}
	var merges map[string]sessionMergeEvidence
	if err := json.Unmarshal(r.Merges, &merges); err != nil {
		return inventoryKeep, err
	}
	verdict := inventoryKept
	if r.Bot {
		verdict = inventoryRetained
	}
	previous := make(map[string]db.KeptTeardownWorkspacesRow, len(kept))
	for _, result := range kept {
		previous[result.RunID] = result
	}
	for _, last := range candidates {
		result := previous[last.ID]
		if result.Reason == "teardown-failed" || result.Reason == "bot-retained" {
			continue
		}
		cmd, err := teardownCommandWith(q, s, *last, teardownFlags{
			preserveSource: true, deleteBranch: r.Accepted || r.Pipeline, outputsStored: r.OutputsStored != nil && *r.OutputsStored, step: r.Pipeline,
			merges: merges, mergeRequired: !(r.Accepted || r.Archived || r.Pipeline || r.TaskTerminal || r.Bot), priorKeep: result,
			outputAbsent: outputAbsent, branchScan: branchScan,
		})
		if err != nil {
			return inventoryKeep, err
		}
		if _, queued := cmd.(agentCommand); queued {
			verdict = inventoryTeardown
		}
	}
	return verdict, nil
}

// projectPersonal: the project's settings say data: personal (fleet-project-access.md#personal-data).
func projectPersonal(q *Request, id string) bool {
	set, err := projectSettingsByID(q, id)
	return err == nil && set.text("data") == "personal"
}

// The Idle archive (docs/designs/fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind): every hour, project
// chats without a task that saw no turn, message or run for FLEET_SESSIONS_IDLE_ARCHIVE_DAYS (7) are archived by Fleet,
// as session_archive does it, so their worktrees go (keepWhen still keeps unpushed work); unarchive brings them back.
func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "idle-archive", envMs("FLEET_IDLE_ARCHIVE_TICK_MS", 3_600_000), func(ctx context.Context) error {
			return idleArchivePass(ctx, a)
		})
	})
}

func idleArchivePass(ctx context.Context, a *App) error {
	days, err := strconv.Atoi(envOr("FLEET_SESSIONS_IDLE_ARCHIVE_DAYS", "7"))
	if err != nil || days < 1 {
		days = 7
	}
	before := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		ids, err = q.db().IdleSessionsToArchive(q.ctx(), db.IdleSessionsToArchiveParams{Before: &before})
		return err
	}); err != nil {
		return err
	}
	var failures int
	var firstFailure error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := a.store.Write(ctx, nil, []string{GLOBAL, "session:" + id}, func(q *Request) error {
			eligible, err := q.db().IdleSessionsToArchive(q.ctx(), db.IdleSessionsToArchiveParams{Before: &before, SessionID: &id})
			if err != nil || len(eligible) == 0 {
				return err
			}
			_, err = sessionArchive(q, id)
			return err
		})
		if err != nil && ctx.Err() == nil {
			log.Printf("idle-archive: session %s: %v", id, err)
			if he := (*HTTPError)(nil); !errors.As(err, &he) {
				failures++
				if firstFailure == nil {
					firstFailure = err
				}
			}
		}
	}
	if failures != 0 {
		return fmt.Errorf("idle archive failed for %d sessions: %w", failures, firstFailure)
	}
	return nil
}
