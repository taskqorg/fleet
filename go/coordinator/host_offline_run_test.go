package main

import (
	"fleet/contract"
	"strings"
	"testing"
)

// Live watch 2026-12-16: T-CBZ-200 ran on a host that went offline and was never reclaimed (T-FLT-1122).
func TestHostOfflineRunIsReclaimedOnlyPastTheLimit(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,last_seen_at=now()-interval '1 hour' WHERE id=$1", run, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-interval '5 minutes','{"activeExecutions":["`+run+`"]}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host)
	state := func() (st, detail string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text,coalesce(data->>'error','') FROM execution WHERE id=$1", run).Scan(&st, &detail); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if st, _ := state(); st != "running" {
		t.Fatalf("host seen 5 minutes ago: run is %s, want running", st)
	}
	lifecycleSQL(t, e, "UPDATE host_observation SET last_seen_at=now()-interval '11 minutes' WHERE id=$1", host)
	if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	st, detail := state()
	if st != "failed" || !strings.Contains(detail, "host_offline") || !strings.Contains(detail, "Host windows offline, last seen") {
		t.Fatalf("host unseen 11 minutes: %s %q", st, detail)
	}
}

func TestExecutionStopSettlesRunOnOfflineHost(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	for _, tc := range []struct {
		name, seen, want string
	}{
		{"offline host settles at once", "2 minutes", "cancelled"},
		{"live host waits for its acknowledgement", "1 second", "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-$2::interval,'{}')
				ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host, tc.seen)
			var out doc
			e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &out)
			if stop, _ := out["stop"].(doc); tc.want == "cancelled" && stop["outcome"] != "unknown" {
				t.Fatalf("settled without host proof must read unknown: %v", out["stop"])
			}
			var state, detail, cmd string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(data->>'stopDetail',''),
				coalesce((SELECT status::text FROM command WHERE execution_id=$1 AND kind='stop'),'') FROM execution WHERE id=$1`, run).Scan(&state, &detail, &cmd); err != nil {
				t.Fatal(err)
			}
			if state != tc.want {
				t.Fatalf("state = %s (%s), want %s", state, detail, tc.want)
			}
			if tc.want == "cancelled" && (!strings.Contains(detail, "offline") || cmd != "pending") {
				t.Fatalf("stop detail %q, stop command %q", detail, cmd)
			}
		})
	}
}

func TestLiveStallNamesOfflineHost(t *testing.T) {
	for _, preparing := range []bool{false, true} {
		t.Run(map[bool]string{false: "running", true: "preparing with a handed-out start"}[preparing], func(t *testing.T) {
			e := openTestCoordinator(t, false)
			const host = "owner-mac"
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
			if preparing {
				lifecycleSQL(t, e, "UPDATE execution SET state='preparing' WHERE id=$1", run)
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,$3,'start','pending',true,'{}')`, newID(), run, host)
			}
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-interval '45 minutes','{}')`, host)
			var live contract.WorkStallsViewReply
			e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
			for _, s := range live.Stalls {
				if s.TaskId == task {
					if s.Kind != "host_offline" {
						t.Fatalf("stall kind %q", s.Kind)
					}
					if !strings.Contains(s.Reason, "Host offline") || !strings.Contains(s.Reason, host) || !strings.Contains(s.Reason, "last seen") {
						t.Fatalf("stall reason %q", s.Reason)
					}
					return
				}
			}
			t.Fatalf("no stall for the task: %+v", live.Stalls)
		})
	}
}
