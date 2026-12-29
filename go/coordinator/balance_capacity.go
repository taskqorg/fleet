// The capacity numbers of placement as one setting of the installation, stored beside the shares. balance_set stays closed
// to agents (closed_ops.go); this operation carries these numbers alone, for a person with full access and an agent that
// acts for one (owner decision 2026-12-29, docs/contracts/persistent-bots.md#capacity-numbers-of-placement).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

const (
	capacitySet   = "balance_capacity_set"
	capacityField = "capacity"
)

func init() { op(capacitySet, balanceCapacitySet) }

// capacityRanges keep out a slip of the hand. They protect nothing else: a high number inside them can stop new work on
// every host. words and unit are for the sentence in History.
var capacityRanges = map[string]struct {
	of          func(*admissionNumbers) *float64
	min, max    float64
	words, unit string
}{
	"freeMemoryGiB":   {func(n *admissionNumbers) *float64 { return &n.FreeMemoryGiB }, 0, 1024, "free memory that stays", " GiB"},
	"freeMemoryShare": {func(n *admissionNumbers) *float64 { return &n.FreeMemoryShare }, 0, 0.9, "share of memory that stays free", ""},
	"loadPerCpu":      {func(n *admissionNumbers) *float64 { return &n.LoadPerCpu }, 0.1, 100, "highest load per CPU", ""},
	"memoryPressure":  {func(n *admissionNumbers) *float64 { return &n.MemoryPressure }, 0.1, 100, "highest memory pressure", "%"},
	"pagingGiB":       {func(n *admissionNumbers) *float64 { return &n.PagingGiB }, 0, 1024, "more free memory while the host swaps", " GiB"},
	"startGiB":        {func(n *admissionNumbers) *float64 { return &n.StartGiB }, 0, 1024, "memory for a starting run", " GiB"},
	"startMinutes":    {func(n *admissionNumbers) *float64 { return &n.StartMinutes }, 0, 1440, "time that memory is kept for it", " min"},
}

// admissionOf: the numbers in force. One that is not stored, does not read or is out of range is Fleet's own.
func admissionOf(stored json.RawMessage) admissionNumbers {
	n := defaultAdmission
	given, _ := jsonAs[map[string]json.RawMessage](stored)
	for name, r := range capacityRanges {
		if v, ok := jsonAs[float64](given[name]); ok && v >= r.min && v <= r.max {
			*r.of(&n) = v
		}
	}
	return n
}

// capacityWords: each changed number with what was in force before and after: "free memory that stays 3 to 5 GiB".
func capacityWords(previous, value json.RawMessage) string {
	from, to := admissionOf(previous), admissionOf(value)
	var out []string
	for _, r := range capacityRanges {
		if a, b := *r.of(&from), *r.of(&to); a != b {
			out = append(out, fmt.Sprintf("%s %g to %g%s", r.words, a, b, r.unit))
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func balanceCapacitySet(q *Request, r *contract.BalanceCapacitySetRequest) (contract.BalanceCapacitySetReply, error) {
	return unscoped(q, func() (contract.BalanceCapacitySetReply, error) {
		out := contract.BalanceCapacitySetReply{Preview: []contract.BalancePreview{}}
		dry := isTrue(r.DryRun)
		named, _ := jsonAs[map[string]*float64](recOf(q.body)["capacity"])
		switch {
		case !fullAccess(q.person):
			return out, fail(403, "Full installation access is required")
		case !dry && q.botHome != "":
			return out, fail(403, "This bot changes nothing outside project "+q.botHome)
		case r.Undo != nil && (dry || r.Capacity != nil):
			return out, fail(400, "Send undo without capacity and dryRun")
		case r.Undo == nil && !dry && len(named) == 0:
			return out, fail(400, "Name at least one number in capacity, or undo a change")
		}
		for name, v := range named {
			if r := capacityRanges[name]; v != nil && (*v < r.min || *v > r.max) {
				return out, failf(400, "%s: expected a number from %g to %g, or null for Fleet's own", name, r.min, r.max)
			}
		}
		if !dry {
			if err := acquireTxLock(q, DISPATCH); err != nil {
				return out, err
			}
		}
		resource, err := loadInstallationSetting(q, capacityField, !dry)
		if err != nil {
			return out, err
		}
		out.Before = contract.BalanceCapacity(admissionOf(resource.previous))
		if r.Undo != nil {
			change, err := q.db().BalanceAuditChange(q.ctx(), *r.Undo)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && change.Field != capacityField {
				return out, fail(404, "Unknown change of the capacity numbers")
			}
			if err != nil {
				return out, err
			}
			undone, err := balanceResourceUndo(q, change)
			out.Capacity, out.ChangeId = contract.BalanceCapacity(admissionOf(change.Previous)), strPtr(undone.ChangeId)
			return out, err
		}
		stored := rawObject(recOf(resource.previous))
		for name, v := range named {
			if v == nil {
				delete(stored, name)
			} else {
				stored[name] = jsonBytes(*v)
			}
		}
		value := json.RawMessage("null")
		if len(stored) > 0 {
			value = jsonBytes(stored)
		}
		out.Capacity = contract.BalanceCapacity(admissionOf(value))
		visible, err := loadDispatchContext(q, context.Background())
		if err != nil {
			return out, err
		}
		out.Preview, err = balancePreview(q, visible, func(k *dispatchContext) { resource.apply(k, value) })
		if err != nil {
			return out, err
		}
		if q.hubFleet != nil { // an outside agent sees the runs of its project alone
			ids, err := q.db().BalanceQueuedIDs(q.ctx(), &q.hubProject)
			if err != nil {
				return out, err
			}
			out.Preview = slices.DeleteFunc(out.Preview, func(p contract.BalancePreview) bool { return !slices.Contains(ids, p.ExecutionId) })
		}
		if dry || sameJSON(orNull(resource.previous), value) {
			return out, nil
		}
		resource.extra.Reason = deref(r.Reason)
		id, err := saveBalanceResource(q, resource, value)
		out.ChangeId = strPtr(id)
		return out, err
	})
}
