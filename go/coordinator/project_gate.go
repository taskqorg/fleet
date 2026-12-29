package main

// The start gate (docs/contracts/execution-and-dispatch.md#project-readiness): projectReadinessOf, stored for dispatch,
// with the memory of each item's last proof.

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	readinessGateKey    = "project_readiness_gate:" // system_setting, per project
	readinessProofMs    = int64(30 * 60 * 60 * 1000)
	readinessRecheckMs  = int64(30 * 60 * 1000)
	readinessNotReady   = "project not ready: "
	readinessStaleProof = "Not checked: the last proof is older than 30 hours"
)

type readinessProof struct {
	Proven    bool   `json:"proven,omitempty"`
	At        int64  `json:"at,omitempty"` // of the proving test; 0: proven by settings, which do not age
	Test      string `json:"test,omitempty"`
	RefusedAt int64  `json:"refusedAt,omitempty"`
	Refusals  int    `json:"refusals,omitempty"` // refusing tests in a row
}

type readinessGate struct {
	ReadyAt int64                     `json:"readyAt,omitempty"` // first time ready: the rule holds from then on
	Inputs  string                    `json:"inputs"`            // repositories and checkouts the proofs are of
	Items   map[string]readinessProof `json:"items"`
	Hosts   map[string]string         `json:"hosts"`   // why a host may not start new work; "" ready
	Other   string                    `json:"other"`   // the same for a host the project is not bound to
	Recheck bool                      `json:"recheck"` // a refusal waits for its second look
}

// holds: why a run may not start on host; "" it may.
func (g readinessGate) holds(host string) string {
	if g.ReadyAt == 0 {
		return ""
	}
	if reason, ok := g.Hosts[host]; ok {
		return reason
	}
	return firstString(g.Other, readinessNotReady+"no checkout of the project (Fleet owner)")
}

// recheckSoon: the check of host repeats after 30 minutes instead of a day: a refusal waits for its second look, or host
// is held and none of the project's online hosts may start its work.
func (g readinessGate) recheckSoon(host string, online []string) bool {
	return g.Recheck || g.holds(host) != "" && !slices.ContainsFunc(online, func(h string) bool { return g.holds(h) == "" })
}

func storedReadinessGate(q *Request, pid string) (readinessGate, error) {
	var g readinessGate
	raw, err := unscoped(q, func() (json.RawMessage, error) {
		v, err := q.db().SystemSettingGet(q.ctx(), readinessGateKey+pid)
		return json.RawMessage(v), err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return g, nil
	}
	if err != nil {
		return g, err
	}
	return g, json.Unmarshal(raw, &g)
}

// keepProof applies an item's memory to what the stored evidence says now: a proof lives 30 hours, one refusal or no
// answer does not end it, a second refusal in a row does.
func keepProof(i *readinessItem, old readinessProof, now int64) readinessProof {
	at := valueOr(i.TestedAt)
	valid := old.Proven && (old.At == 0 || now-old.At < readinessProofMs)
	switch {
	case !i.SetUp || i.State == itemExpired:
		return readinessProof{}
	case i.State == itemProven && (at == 0 || now-at < readinessProofMs):
		return readinessProof{Proven: true, At: at, Test: i.Test}
	case i.State == itemProven:
		i.State, i.Actor, i.Next = itemNotTested, "Fleet", readinessStaleProof
		return readinessProof{}
	case i.State == itemRefused:
		if at != old.RefusedAt || old.Refusals == 0 {
			old.RefusedAt, old.Refusals = at, old.Refusals+1
		}
		if at == 0 || old.Refusals > 1 || !valid { // a refusal without a test time cannot be seen twice
			old.Proven = false
			return old
		}
	case !valid:
		if old.Refusals > 0 { // a refused tool stays refused when a later check says nothing of it
			i.Actor = firstString(i.Actor, "Host administrator")
		}
		return old
	}
	readinessProve(i, old.Test, 0)
	i.TestedAt = nil
	if old.At > 0 {
		i.TestedAt = &old.At
	}
	return old
}

// gateOf: the gate that follows from a report's items. global are the items that are no host's.
func gateOf(g readinessGate, r readinessReport, global []readinessItem, now int64) readinessGate {
	first := func(items []readinessItem) string {
		n := slices.IndexFunc(items, func(i readinessItem) bool {
			return i.Kind != contract.ProjectReadinessItemKindHygiene && (readinessBad(i) || readinessUnsure(i))
		})
		if n < 0 {
			return ""
		}
		i := items[n] // the wait names the hosts (hostRefusalDetail), so one reason reads the same on each
		return readinessNotReady + i.Label + " " + readinessText(i) + " (" + i.Actor + ")"
	}
	g.Hosts, g.Other, g.Recheck = map[string]string{}, first(global), false
	for _, h := range r.setup.Hosts {
		g.Hosts[h.HostId] = firstString(g.Other, first(h.Items))
	}
	for _, p := range g.Items {
		g.Recheck = g.Recheck || p.Proven && p.Refusals > 0
	}
	if g.ReadyAt == 0 && first(r.setup.Items) == "" && len(r.setup.Hosts) > 0 {
		g.ReadyAt = now
	}
	return g
}

// rememberReadinessGate stores the report's gate and wakes dispatch when a host may start work again.
func rememberReadinessGate(q *Request, pid string, r readinessReport) error {
	old, err := storedReadinessGate(q, pid)
	if err != nil || sameJSON(jsonBytes(old), jsonBytes(r.gate)) {
		return err
	}
	for host := range r.gate.Hosts {
		if old.holds(host) != "" && r.gate.holds(host) == "" {
			wakeDispatchAfter(q)
		}
	}
	return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: readinessGateKey + pid, Value: jsonBytes(r.gate), UpdatedBy: "system:readiness"})
}
