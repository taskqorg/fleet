package main

import (
	"testing"
)

// One definition of an offline-reclaimable run serves reclaim, stop and Live (execution_offline_reclaimable).
func checkOfflineReclaimableRunStates(t *testing.T, e *testCoordEnv) {
	const host = "owner-mac"
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-interval '11 minutes','{}')`, host)
	for _, tc := range []struct {
		name, state, wait, start string
		want                     bool
	}{
		{name: "running", state: "running", want: true},
		{name: "waiting", state: "waiting", want: true},
		{name: "waiting for artifacts", state: "waiting", wait: "artifacts"},
		{name: "preparing, start not handed out", state: "preparing", start: "pending"},
		{name: "preparing, start handed out", state: "preparing", start: "handed", want: true},
		{name: "preparing, start accepted", state: "preparing", start: "accepted", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,state=$3::execution_state,wait_reason=nullif($4,'') WHERE id=$1", run, host, tc.state, tc.wait)
			if tc.start != "" {
				status, handed := tc.start, false
				if tc.start == "handed" {
					status, handed = "pending", true
				}
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,$3,'start',$4,$5,'{}')`, newID(), run, host, status, handed)
			}
			var got bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_offline_reclaimable(e,600) FROM execution e WHERE id=$1", run).Scan(&got); err != nil || got != tc.want {
				t.Fatalf("reclaimable = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
