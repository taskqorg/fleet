package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-host-cleanup.md#11-inventory-reconcile: an inventory tears down only settled
// sessions of the kinds that end (pipeline steps, archived or delivered sessions), never one with work in flight, and
// answers unknown for a session with no live row. Risk: a running chat loses its worktree, or a leftover is kept.
func TestClassifyInventory(t *testing.T) {
	for _, c := range []struct {
		name string
		row  db.InventorySessionsRow
		want inventoryVerdict
	}{
		{"no row", db.InventorySessionsRow{}, inventoryUnknown},
		{"open chat", db.InventorySessionsRow{Known: true}, inventoryKeep},
		{"pipeline step ended", db.InventorySessionsRow{Known: true, Pipeline: true}, inventoryTeardown},
		{"pipeline step uploading", db.InventorySessionsRow{Known: true, Pipeline: true, Uploading: true}, inventoryKeep},
		{"archived, live run", db.InventorySessionsRow{Known: true, Archived: true, Live: true}, inventoryKeep},
		{"delivered, question open", db.InventorySessionsRow{Known: true, Accepted: true, Asking: true}, inventoryKeep},
		{"delivered, command pending", db.InventorySessionsRow{Known: true, Accepted: true, Busy: true}, inventoryKeep},
		{"delivered", db.InventorySessionsRow{Known: true, Accepted: true}, inventoryTeardown},
		{"archived, kept by keepWhen", db.InventorySessionsRow{Known: true, Archived: true, Torn: true}, inventoryKept},
	} {
		if got := classifyInventory(c.row); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// The optional Windows projection must survive ordinary polls and rotate once per accepted
// inventory, even when a reply is lost. Legacy, invalid and non-Windows reports must not rotate it.
func TestWindowsInventoryDiagnosticRetention(t *testing.T) {
	e := openTestCoordinator(t, false)
	const windows, linux = "inventory-windows", "inventory-linux"
	headers := make(map[string]map[string]string)
	for _, host := range []string{windows, linux} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	}
	poll := func(host, platform string, snapshot any) any {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{
			"hostId": host, "platform": platform, "inventoryDiagnostic": snapshot,
		}, headers[host])
		if code != 200 {
			t.Fatalf("poll = %d %v", code, reply)
		}
		return reply["inventoryDiagnosticAck"]
	}
	inventory := func(host string, wantDiagnostic bool) int64 {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/inventory", contract.HostInventoryRequest{
			Sessions: []contract.HostInventorySession{},
		}, headers[host])
		at, ok := reply["inventoryAt"].(float64)
		if code != 200 || !ok || (reply["retainDiagnostic"] == true) != wantDiagnostic {
			t.Fatalf("ordinary inventory = %d %v", code, reply)
		}
		return int64(at)
	}
	key := strings.Repeat("a", 64)
	snapshot := func(at, size int64, key string) contract.InventoryDiagnostic {
		return contract.InventoryDiagnostic{
			InventoryAt: at,
			Directories: []contract.InventoryDirectory{{Key: key, Root: contract.InventoryRootEffective, Bytes: size}},
			Sweep:       []contract.InventorySweepReceipt{{Key: key, Outcome: contract.InventorySweepOutcomeRecent}},
			Reconciled:  []contract.InventoryReconcileReceipt{},
		}
	}
	pair := func(host string) []contract.InventoryDiagnostic {
		t.Helper()
		var row struct {
			Pair []contract.InventoryDiagnostic `json:"inventoryDiagnostics"`
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			r, err := q.db().HostObservationOf(q.ctx(), host)
			if err != nil {
				return err
			}
			return json.Unmarshal(r.Payload, &row)
		}); err != nil {
			t.Fatal(err)
		}
		return row.Pair
	}

	poll(windows, "win32", nil)
	poll(linux, "linux", nil)
	at := inventory(linux, false)
	if ack := poll(linux, "linux", snapshot(at, 10, key)); ack != nil || len(pair(linux)) != 0 {
		t.Fatal("non-Windows poll stored a diagnostic")
	}

	var times []int64
	for i := int64(1); i <= 3; i++ {
		at := inventory(windows, true)
		times = append(times, at)
		if ack := poll(windows, "win32", snapshot(at, i, key)); ack != float64(at) {
			t.Fatalf("acknowledged %v, want %v", ack, at)
		}
		// Resending after a lost reply must preserve the first committed sample.
		if ack := poll(windows, "win32", snapshot(at, 99, key)); ack != float64(at) {
			t.Fatalf("replay acknowledgment = %v", ack)
		}
	}
	poll(windows, "win32", snapshot(times[0], 100, key)) // a delayed copy of an evicted sample
	at = inventory(windows, true)
	if ack := poll(windows, "win32", snapshot(at, 42, "fixture/private/path")); ack != nil {
		t.Fatalf("invalid key acknowledged: %v", ack)
	}
	if ack := poll(windows, "win32", snapshot(at, -1, key)); ack != nil {
		t.Fatalf("invalid byte count acknowledged: %v", ack)
	}
	poll(windows, "win32", nil) // a legacy host still updates ordinary observations
	got := pair(windows)
	var retained []int64
	for _, sample := range got {
		retained = append(retained, sample.InventoryAt)
	}
	if !slices.Equal(retained, []int64{times[2], times[1]}) ||
		got[0].Directories[0].Bytes != 3 || got[1].Directories[0].Bytes != 2 ||
		got[0].Directories[0].Key != got[1].Directories[0].Key {
		t.Fatalf("retained comparison = %+v", got)
	}
}
