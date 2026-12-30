package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/phaseadmission"
)

func init() {
	op("heavy_command_group_preview", heavyCommandGroupPreview)
	op("heavy_command_group_change", heavyCommandGroupChange)
}

func heavyCommandGroupPreview(q *Request, b *contract.HeavyCommandGroupPreviewRequest) (contract.HeavyCommandGroupPreviewReply, error) {
	var out contract.HeavyCommandGroupPreviewReply
	if err := operatorOnly(q); err != nil {
		return out, err
	}
	if strings.TrimSpace(b.GroupId) == "" {
		return out, fail(400, "Group ID required")
	}
	var queue phaseadmission.Queue
	raw, err := q.db().HeavyCommandGroupRead(q.ctx(), b.GroupId)
	exists := err == nil
	if exists {
		err = json.Unmarshal(raw, &queue)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	return heavyCommandGroupPlan(q, b.GroupId, exists, queue, b.Hosts)
}

func heavyCommandGroupPlan(q *Request, group string, exists bool, queue phaseadmission.Queue, proposed []string) (contract.HeavyCommandGroupPreviewReply, error) {
	out := contract.HeavyCommandGroupPreviewReply{
		GroupId: group, Exists: exists, Revision: queue.Revision, Mode: "disabled",
		Hosts: []contract.HeavyCommandGroupHost{}, Pending: []contract.HeavyCommandGroupPending{},
	}
	hosts := slices.Clone(proposed)
	if exists {
		if len(proposed) != 0 {
			return out, fail(409, "Group membership is fixed; omit hosts for an existing group")
		}
		members, err := q.db().HeavyCommandMembers(q.ctx(), group)
		if err != nil {
			return out, err
		}
		hosts = members
	} else if len(hosts) == 0 {
		return out, fail(404, "Group not found; provide hosts to preview creation")
	}
	slices.Sort(hosts)
	for i, host := range hosts {
		if strings.TrimSpace(host) == "" || i > 0 && host == hosts[i-1] {
			return out, fail(400, "Expected unique actual host IDs")
		}
	}

	observed, err := q.db().HeavyCommandOperatorHosts(q.ctx(), hosts)
	if err != nil {
		return out, err
	}
	byHost := make(map[string]db.HeavyCommandOperatorHostsRow, len(observed))
	for _, host := range observed {
		byHost[host.HostID] = host
	}
	now := nowMs()
	registrations := make([]string, 0, len(hosts))
	for _, id := range hosts {
		host := byHost[id]
		registrations = append(registrations, host.Registration)
		readiness := "observed"
		switch {
		case host.HostID == "" || host.State == "removed":
			readiness = "missing"
		case host.LastSeenAt == nil || host.ObservedRegistration != host.Registration ||
			now-host.LastSeenAt.UnixMilli() >= hostStaleMs || now < host.LastSeenAt.UnixMilli():
			readiness = "unobserved"
		case host.Platform != string(contract.PlatformLinux):
			readiness = "incompatible-platform"
		case host.Version == "":
			readiness = "unobserved-version"
		}
		out.Hosts = append(out.Hosts, contract.HeavyCommandGroupHost{HostId: id, Platform: host.Platform, Version: host.Version, Readiness: readiness})
	}

	switch {
	case queue.Enabled:
		out.Mode = "enabled"
	case queue.Draining:
		out.Mode = "draining"
	}
	for _, entry := range queue.Entries {
		if entry.State == phaseadmission.Settled {
			continue
		}
		pending := contract.HeavyCommandGroupPending{
			RequestId: entry.ID, Generation: int64(entry.Generation), Round: int64(entry.Round),
			State: string(entry.State), UnconfirmedHosts: []string{},
		}
		if entry.State != phaseadmission.Waiting {
			for host := range entry.Hosts {
				if !entry.Released[host] {
					pending.UnconfirmedHosts = append(pending.UnconfirmedHosts, host)
				}
			}
		}
		slices.Sort(pending.UnconfirmedHosts)
		out.Pending = append(out.Pending, pending)
	}
	// An unchanged heartbeat does not invalidate the preview.
	out.PlanToken = sha256hex(jsonBytes(struct {
		Plan          contract.HeavyCommandGroupPreviewReply
		Registrations []string
	}{out, registrations}))
	return out, nil
}

type heavyCommandOperatorReceipt struct {
	Mutation contract.HeavyCommandGroupChangeRequest `json:"mutation"`
	Result   contract.HeavyCommandGroupPreviewReply  `json:"result"`
}

func heavyCommandGroupChange(q *Request, b *contract.HeavyCommandGroupChangeRequest) (contract.HeavyCommandGroupChangeReply, error) {
	var out contract.HeavyCommandGroupChangeReply
	if err := operatorOnly(q); err != nil {
		return out, err
	}
	if strings.TrimSpace(b.GroupId) == "" || strings.TrimSpace(b.RequestId) == "" {
		return out, fail(400, "Group ID and request ID required")
	}
	if len(b.Hosts) != 0 && string(b.Action) != "create" {
		return out, fail(400, "Only creation takes host IDs")
	}

	target := "heavy-command-group:" + b.GroupId
	raw, err := q.db().HeavyCommandOperatorReceipt(q.ctx(), db.HeavyCommandOperatorReceiptParams{Target: target, RequestID: b.RequestId})
	if err == nil {
		var receipt heavyCommandOperatorReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return out, err
		}
		if !slices.Equal(jsonBytes(receipt.Mutation), jsonBytes(b)) {
			return out, fail(409, "Request ID already used with different arguments")
		}
		return contract.HeavyCommandGroupChangeReply{Result: receipt.Result, Replayed: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}

	queue, err := lockHeavyCommandGroup(q, b.GroupId)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	action := string(b.Action)
	if action == "create" && exists {
		return out, fail(409, "Group already exists")
	}
	if action != "create" && !exists {
		return out, fail(404, "Group not found")
	}
	if b.Revision != queue.Revision {
		return out, fail(409, "Group changed since preview")
	}
	if action == "enable" {
		hosts, err := q.db().HeavyCommandMembers(q.ctx(), b.GroupId)
		if err != nil {
			return out, err
		}
		if _, err := q.db().HeavyCommandLockHostObservations(q.ctx(), hosts); err != nil {
			return out, err
		}
	}

	before, err := heavyCommandGroupPlan(q, b.GroupId, exists, queue, b.Hosts)
	if err != nil {
		return out, err
	}
	if action == "create" || action == "enable" {
		if deref(b.PlanToken) != before.PlanToken {
			return out, fail(409, "Host plan changed since preview")
		}
	}
	switch action {
	case "create":
		for _, host := range before.Hosts {
			if host.Readiness == "missing" {
				return out, fail(409, "Host is missing: "+host.HostId)
			}
		}
		n, err := q.db().HeavyCommandGroupCreate(q.ctx(), b.GroupId)
		if err != nil {
			return out, err
		}
		if n == 0 {
			return out, fail(409, "Group already exists")
		}
		for _, host := range before.Hosts {
			n, err := q.db().HeavyCommandMemberAdd(q.ctx(), db.HeavyCommandMemberAddParams{HostID: host.HostId, GroupID: b.GroupId})
			if err != nil {
				return out, err
			}
			if n == 0 {
				return out, fail(409, "Host already belongs to a group: "+host.HostId)
			}
		}
	case "enable":
		if queue.Enabled || len(before.Pending) != 0 || len(before.Hosts) == 0 {
			return out, fail(409, "Enable requires a disabled group with members and no unresolved tickets")
		}
		if strings.TrimSpace(deref(b.Evidence)) == "" || strings.TrimSpace(deref(b.VerifiedVersion)) == "" {
			return out, fail(400, "Independent pilot evidence and its verified installed version required")
		}
		for _, host := range before.Hosts {
			if host.Readiness != "observed" || host.Version != *b.VerifiedVersion {
				return out, fail(409, "Host is not on the observed verified Linux version: "+host.HostId)
			}
		}
	case "drain", "emergency-stop":
		for _, entry := range queue.Entries {
			if entry.Stop || entry.State == phaseadmission.Settled || action == "drain" && entry.State == phaseadmission.Granted {
				continue
			}
			if byAgent(q) {
				// The ordinary stop treats a missing execution as a no-op.
				// Here a ticket can still own a reserve even if the execution is hidden or gone.
				if _, err := getExecution(q, entry.Execution); err != nil {
					return out, closed("stop another agent's work")
				}
			}
			if err := agentMayStop(q, entry.Execution); err != nil {
				return out, err
			}
		}
	default:
		return out, fail(400, "Unknown group action")
	}
	err = applyHeavyCommandGroup(q, b.GroupId, &queue, func(_ *Request, queue *phaseadmission.Queue) error {
		queue.Revision++
		queue.Enabled = action == "enable"
		queue.Draining = action == "drain"
		if !queue.Enabled {
			queue.Next(time.Now().UTC())
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Result, err = heavyCommandGroupPlan(q, b.GroupId, true, queue, nil)
	if err != nil {
		return out, err
	}
	return out, audit(q, target, "heavy-command-group", before, heavyCommandOperatorReceipt{Mutation: *b, Result: out.Result}, auditExtra{})
}
