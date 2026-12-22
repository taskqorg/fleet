package main

import (
	"slices"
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
		{"unused chat", db.InventorySessionsRow{Known: true, Taskless: true}, inventoryRetained},
		{"settled chat", db.InventorySessionsRow{Known: true, Taskless: true, AllTerminal: true}, inventoryTeardown},
		{"open task", db.InventorySessionsRow{Known: true, AllTerminal: true}, inventoryRetained},
		{"task review ended", db.InventorySessionsRow{Known: true, Review: true, AllTerminal: true}, inventoryTeardown},
		{"pipeline step ended", db.InventorySessionsRow{Known: true, Pipeline: true, AllTerminal: true}, inventoryTeardown},
		{"pipeline step uploading", db.InventorySessionsRow{Known: true, Pipeline: true, Uploading: true}, inventoryDeferred},
		{"archived, live run", db.InventorySessionsRow{Known: true, Archived: true, Live: true}, inventoryKeep},
		{"delivered, question open", db.InventorySessionsRow{Known: true, Accepted: true, Asking: true}, inventoryDeferred},
		{"delivered, command pending", db.InventorySessionsRow{Known: true, Accepted: true, Busy: true}, inventoryDeferred},
		{"delivered", db.InventorySessionsRow{Known: true, Accepted: true}, inventoryTeardown},
		{"terminal task", db.InventorySessionsRow{Known: true, TaskTerminal: true}, inventoryTeardown},
		{"merged, task open", db.InventorySessionsRow{Known: true, Merges: []byte(`{"fleet/example":{"head":"head"}}`)}, inventoryRetained},
		{"settled bot", db.InventorySessionsRow{Known: true, Bot: true}, inventoryTeardown},
	} {
		if got := classifyInventory(c.row); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Inventory picks the last run per (host, workspace) from a slim read of the session's runs and reads only those runs
// whole (A11): the reporting host's runs only, newest first, limited to the workspaces it still holds when given.
func TestInventoryLastRuns(t *testing.T) {
	e := openTestCoordinator(t, false)
	const a, b = "last-runs-a", "last-runs-b"
	e.registerHost(t, a)
	e.registerHost(t, b)
	task, sid, first := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, first, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, data='{"dispatch":{"workspaceKey":"w1"}}' WHERE id=$1`, first, a)
	run := func(host, data string) string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,host_id,directed_by,data)
			VALUES($1,'agent_run','succeeded','confirmed',$2,$3,NULLIF($4,''),$5,$6::jsonb)`, id, task, sid, host, testOwnerEmail, data)
		return id
	}
	w1a := run(a, `{"dispatch":{"workspaceKey":"w1"}}`)
	w2a := run(a, `{"dispatch":{"workspaceKey":"w2"}}`)
	noKeyA := run(a, `{"dispatch":{"workspaceKey":7}}`)
	run("", `{"dispatch":{"workspaceKey":"w1"}}`)
	w1b := run(b, `{"dispatch":{"workspaceKey":"w1"}}`)
	dir := contract.WorkspaceDirectory
	for _, tc := range []struct {
		name, host string
		dirs       []string
		want       []string
	}{
		{"reporting host, every workspace", a, nil, []string{noKeyA, w2a, w1a}},
		{"reporting host, held workspaces", a, []string{dir("w1")}, []string{w1a}},
		{"other host", b, nil, []string{w1b}},
		{"no host reads every host", "", []string{dir("w1")}, []string{w1b, w1a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				runs, ids, err := inventoryLastRuns(q, sid, tc.host, tc.dirs)
				if err != nil {
					return err
				}
				if !slices.Equal(ids, tc.want) || len(runs) != len(ids) {
					t.Fatalf("last runs = %v (%d whole), want %v", ids, len(runs), tc.want)
				}
				for i, r := range runs {
					if r.ID != ids[i] || r.SessionID != sid || deref(r.HostID) == "" {
						t.Fatalf("whole run %d = %+v, want %s", i, r, ids[i])
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
