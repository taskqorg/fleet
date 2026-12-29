package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("hosts_disk", hostsDisk)
}

type diskFootprint struct {
	Shared             contract.DiskFootprintBytes            `json:"shared"`
	Unassigned         contract.DiskFootprintBytes            `json:"unassigned"`
	Projects           map[string]contract.DiskFootprintBytes `json:"projects"`
	AttributionPartial bool                                   `json:"attributionPartial,omitempty"`
}

type diskSession struct {
	bytes      int64
	workspaces map[string]int64
	ambiguous  bool
}

type diskInventory struct {
	diskFootprint
	sessions map[string]diskSession
	active   map[[2]string]map[string]bool
	owners   map[string]string
	queued   map[string]map[string]bool
}

func inventoryFootprint(q *Request, host string, b *contract.HostInventoryRequest, ids []string) (*diskInventory, error) {
	if b.Footprint == nil || b.Disk == nil {
		return nil, nil
	}
	f := &diskInventory{
		diskFootprint: diskFootprint{
			Projects:           make(map[string]contract.DiskFootprintBytes),
			AttributionPartial: len(b.Sessions) != len(ids) || len(b.DiskSessionBytes) > maxInventorySessions,
		},
		sessions: make(map[string]diskSession, len(b.Sessions)),
		active:   make(map[[2]string]map[string]bool),
		owners:   make(map[string]string),
		queued:   make(map[string]map[string]bool),
	}
	for _, s := range b.Sessions {
		previous, duplicate := f.sessions[s.Id]
		f.sessions[s.Id] = diskSession{previous.bytes + int64(s.Bytes), maps.Clone(s.WorkspaceBytes), duplicate}
	}
	if !f.removeLinkCharges(b) {
		return nil, nil
	}
	tempIDs := slices.Sorted(maps.Keys(b.Footprint.RunTmpBytes))
	runs, err := q.db().InventoryDiskRuns(q.ctx(), db.InventoryDiskRunsParams{Host: host, Sessions: ids, TempRuns: tempIDs})
	if err != nil {
		return nil, err
	}
	tempRemaining := diskBytes(b.Disk.RunTmp)
	for _, run := range runs {
		if run.LeasesWorkspace && run.SessionID != "" {
			key := [2]string{run.SessionID, run.ProjectID}
			if f.active[key] == nil {
				f.active[key] = map[string]bool{}
			}
			f.active[key][contract.WorkspaceDirectory(run.WorkspaceKey)] = true
		}
		n, measured := b.Footprint.RunTmpBytes[run.ID]
		if !measured {
			continue
		}
		if n < 0 || n > tempRemaining {
			return nil, nil
		}
		tempRemaining -= n
		p := contract.DiskFootprintBytes{IdleBytes: n}
		if run.Live {
			p = contract.DiskFootprintBytes{ActiveBytes: n}
		}
		f.add(run.ProjectID, p)
	}
	f.Unassigned.UnclassifiedBytes += tempRemaining
	return f, nil
}

// Move each group out of the workspace first charged for it. Decide its
// category after all its aliases have a lease and cleanup classification.
func (f *diskInventory) removeLinkCharges(b *contract.HostInventoryRequest) bool {
	for _, group := range b.Footprint.WorkspaceLinks {
		if len(group.Workspaces) < 2 || group.Bytes < 0 {
			return false
		}
		for _, ref := range group.Workspaces {
			if ref.SessionIndex < 0 || ref.SessionIndex >= int64(len(b.Sessions)) ||
				!slices.Contains(b.Sessions[ref.SessionIndex].Workspaces, ref.Directory) {
				return false
			}
		}
		ref := group.Workspaces[0]
		id := b.Sessions[ref.SessionIndex].Id
		session := f.sessions[id]
		if group.Bytes > session.bytes || !session.ambiguous && group.Bytes > session.workspaces[ref.Directory] {
			return false
		}
		session.bytes -= group.Bytes
		if !session.ambiguous && group.Bytes > 0 {
			session.workspaces[ref.Directory] -= group.Bytes
		}
		f.sessions[id] = session
	}
	return true
}

func (f *diskInventory) addSession(row db.InventorySessionsRow, verdict inventoryVerdict, queued map[string]bool) {
	s := f.sessions[row.ID]
	f.owners[row.ID] = row.ProjectID
	if s.ambiguous || verdict == inventoryUnknown {
		f.add(row.ProjectID, contract.DiskFootprintBytes{UnclassifiedBytes: s.bytes})
		return
	}
	f.queued[row.ID] = queued
	var active, idle int64
	leased := f.active[[2]string{row.ID, row.ProjectID}]
	for dir, n := range s.workspaces {
		if n < 0 || n > s.bytes-active-idle {
			continue
		}
		if leased[dir] {
			active += n
		} else if queued[dir] {
			idle += n
		}
	}
	f.add(row.ProjectID, contract.DiskFootprintBytes{ActiveBytes: active, IdleBytes: idle, RetainedBytes: s.bytes - active - idle})
}

func (f *diskInventory) addLinkedWorkspaces(b *contract.HostInventoryRequest, attribution map[string]contract.DiskProjectAllocation) {
	for _, group := range b.Footprint.WorkspaceLinks {
		firstID := b.Sessions[group.Workspaces[0].SessionIndex].Id
		owner := f.owners[firstID]
		sameProject, known, allQueued, hasLease := owner != "", true, true, false
		for _, ref := range group.Workspaces {
			id := b.Sessions[ref.SessionIndex].Id
			project := f.owners[id]
			queued, classified := f.queued[id]
			known = known && classified
			sameProject = sameProject && project == owner
			allQueued = allQueued && queued[ref.Directory]
			hasLease = hasLease || classified && f.active[[2]string{id, project}][ref.Directory]
		}
		var value contract.DiskFootprintBytes
		switch {
		case hasLease:
			value.ActiveBytes = group.Bytes
		case allQueued:
			value.IdleBytes = group.Bytes
		case known:
			value.RetainedBytes = group.Bytes
		default:
			value.UnclassifiedBytes = group.Bytes
		}
		if sameProject {
			f.add(owner, value)
			continue
		}
		addFootprint(&f.Shared, value)
		// The legacy trend must not disclose blocks moved to the shared partition.
		// A capped or ambiguous source row may not have been recorded there.
		if p, ok := attribution[owner]; ok && p.Worktrees != nil {
			p.Worktrees = new(max(0, *p.Worktrees-group.Bytes))
			attribution[owner] = p
		}
	}
}

func (f *diskInventory) addOtherSession(row db.InventorySessionsRow, n int64) {
	if !row.Known {
		f.add("", contract.DiskFootprintBytes{UnclassifiedBytes: n})
		return
	}
	f.add(row.ProjectID, contract.DiskFootprintBytes{RetainedBytes: n})
}

func (f *diskInventory) finish(b *contract.HostInventoryRequest, attribution map[string]contract.DiskProjectAllocation) *diskFootprint {
	f.addLinkedWorkspaces(b, attribution)
	d := b.Disk
	f.Shared.BaselineBytes += diskBytes(d.Releases) + diskBytes(d.Harnesses)
	f.Shared.RetainedBytes += diskBytes(d.Journal) + diskBytes(d.Spool) + diskBytes(d.Candidates)
	f.Unassigned.UnclassifiedBytes += diskBytes(d.TmpOwned)
	measured := diskBytes(d.SessionsWorktree) + diskBytes(d.SessionsOther) + diskBytes(d.RunTmp) +
		diskBytes(d.Releases) + diskBytes(d.Harnesses) + diskBytes(d.ProjectGoCache) +
		diskBytes(d.Journal) + diskBytes(d.Spool) + diskBytes(d.Candidates) + diskBytes(d.TmpOwned)
	for id, p := range b.DiskProjects {
		base, shared := deref64(p.BaseCheckouts), b.Footprint.SharedBaseBytes[id]
		if shared < 0 || shared > base {
			return nil
		}
		measured += base
		f.Shared.BaselineBytes += shared
		if base == 0 && p.ProjectGoCache == nil {
			continue
		}
		f.add(id, contract.DiskFootprintBytes{BaselineBytes: base - shared + deref64(p.ProjectGoCache)})
	}
	sum := footprintTotal(f.diskFootprint.total())
	if sum < 0 || measured < sum || b.AllocatedBytes != nil && measured != *b.AllocatedBytes {
		return nil
	}
	// Entries the bounded session lookup could not classify stay in the measured total.
	f.Unassigned.UnclassifiedBytes += measured - sum
	return &f.diskFootprint
}

func diskBytes(n *float64) int64 {
	if n == nil {
		return 0
	}
	return int64(*n)
}

func addFootprint(a *contract.DiskFootprintBytes, b contract.DiskFootprintBytes) {
	a.BaselineBytes += b.BaselineBytes
	a.ActiveBytes += b.ActiveBytes
	a.IdleBytes += b.IdleBytes
	a.RetainedBytes += b.RetainedBytes
	a.UnclassifiedBytes += b.UnclassifiedBytes
}

func (f *diskFootprint) total() contract.DiskFootprintBytes {
	total := f.Shared
	addFootprint(&total, f.Unassigned)
	for _, p := range f.Projects {
		addFootprint(&total, p)
	}
	return total
}

func footprintTotal(p contract.DiskFootprintBytes) int64 {
	return p.BaselineBytes + p.ActiveBytes + p.IdleBytes + p.RetainedBytes + p.UnclassifiedBytes
}

func (f *diskInventory) add(id string, p contract.DiskFootprintBytes) {
	if id == "" {
		addFootprint(&f.Unassigned, p)
		return
	}
	project := f.Projects[id]
	addFootprint(&project, p)
	f.Projects[id] = project
}

func fullHostDiskAccess(q *Request) bool {
	return fullAccess(q.person) && q.hubSpanProjects == nil && (q.person == nil || q.person.MachineProjects == nil)
}

func hostsDisk(q *Request, r *contract.HostsDiskRequest) (contract.HostsDiskReply, error) {
	out := contract.HostsDiskReply{HostId: r.HostId, Coverage: "unknown", Projects: map[string]contract.DiskFootprintBytes{}}
	host, err := hostRecordByID(q, r.HostId)
	if err != nil {
		return out, err
	}
	if host != nil {
		if host.removed() {
			out.CoverageReason = ptr(contract.HostDiskCoverageReasonRemoved)
			return out, nil
		}
		out.BudgetBytes = host.FleetMaxBytes
	}
	row, err := q.db().HostObservationOf(q.ctx(), r.HostId)
	if errors.Is(err, pgx.ErrNoRows) {
		if host == nil {
			return out, fail(404, "host not found")
		}
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonNoObservation)
		return out, nil
	}
	if err != nil {
		return out, err
	}
	now := nowMs()
	seen := q.app.effectiveHostSeen(r.HostId, timeMs(row.LastSeenAt))
	if seen <= 0 || now-int64(seen) >= onlineMs {
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonOffline)
		return out, nil
	}
	var observation struct {
		Inventory *inventorySummary `json:"inventory"`
	}
	if json.Unmarshal(row.Payload, &observation) != nil {
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonInvalidObservation)
		return out, nil
	}
	inv := observation.Inventory
	if inv == nil || inv.Footprint == nil {
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonNotReported)
		return out, nil
	}
	if !inv.freshInventory(now) {
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonStale)
		return out, nil
	}
	visible, err := q.db().InventoryDiskVisibleProjects(q.ctx(), slices.Collect(maps.Keys(inv.Footprint.Projects)))
	if err != nil {
		return out, err
	}
	return footprintReply(q, out, inv, visible), nil
}

func footprintReply(q *Request, out contract.HostsDiskReply, inv *inventorySummary, visible []string) contract.HostsDiskReply {
	f := inv.Footprint
	out.At = new(int64(inv.At))
	if inv.AllocatedBytes == nil {
		out.Coverage = "partial"
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonIncompleteCensus)
	} else if f.AttributionPartial {
		out.Coverage = "partial"
		out.CoverageReason = ptr(contract.HostDiskCoverageReasonIncompleteAttribution)
	} else {
		out.Coverage = "complete"
	}
	all := fullHostDiskAccess(q)
	if all {
		if out.Coverage == "complete" {
			out.AllocatedBytes = inv.AllocatedBytes
		} else if inv.AllocatedBytes == nil && inv.AllocationGap != "" {
			out.CoverageDetail = &inv.AllocationGap
		}
		out.Host = new(f.total())
		out.Shared = new(f.Shared)
		out.Unassigned = new(f.Unassigned)
	}
	for _, id := range visible {
		if !mayAccessProjectID(q.person, id) || q.hubSpanProjects != nil && !slices.Contains(q.hubSpanProjects, id) {
			continue
		}
		if p, ok := f.Projects[id]; ok {
			out.Projects[id] = p
		}
	}
	if all {
		for id, p := range f.Projects {
			if _, visible := out.Projects[id]; !visible {
				addFootprint(out.Unassigned, p)
			}
		}
	}
	return out
}
