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
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		ex, err := getExecution(q, run)
		if err != nil {
			return err
		}
		// No stop command exists yet: the outcome must not dereference one, and must not claim proof.
		out, err := agentStopOutcome(q, &ex)
		if err == nil && out.Outcome != "unknown" {
			t.Fatalf("reclaimed run stop outcome %+v, want unknown", out)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var again doc
	e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &again)
	if stop, _ := again["stop"].(doc); stop["outcome"] != "unknown" {
		t.Fatalf("stop after reclaim must read unknown, not proven: %v", again["stop"])
	}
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
		{"offline host settles at once", "11 minutes", "cancelled"},
		{"host unseen under the limit waits", "5 minutes", "running"},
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
			lifecycleSQL(t, e, `INSERT INTO host(id,host_id,state,payload,seq,updated_at) VALUES ($1,$1,'active','{"name":"Owner Mac"}',(SELECT coalesce(max(seq),0)+1 FROM host),now())`, host)
			var live contract.WorkStallsViewReply
			e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
			for _, s := range live.Stalls {
				if s.TaskId == task {
					if s.Kind != "host_offline" {
						t.Fatalf("stall kind %q", s.Kind)
					}
					if !strings.Contains(s.Reason, "Host offline") || !strings.Contains(s.Reason, "Owner Mac") || !strings.Contains(s.Reason, "last seen") {
						t.Fatalf("stall reason %q", s.Reason)
					}
					return
				}
			}
			t.Fatalf("no stall for the task: %+v", live.Stalls)
		})
	}
}

// One definition of an offline-reclaimable run serves reclaim, stop and Live (execution_offline_reclaimable).
func TestOfflineReclaimableRunStates(t *testing.T) {
	e := openTestCoordinator(t, false)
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

// A stop settled at the coordinator must not let the returning host's worker_done bind the task.
func TestLateWorkerDoneRefusedAfterOfflineStop(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-interval '11 minutes','{}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at`, host)
	var out doc
	e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &out)
	if reply := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded", "summary": "late"}); reply.Action == "accepted" {
		t.Fatalf("late worker_done after an offline stop was accepted: %+v", reply)
	}
	var flagged bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT data ? 'hostOfflineLost' FROM execution WHERE id=$1", run).Scan(&flagged); err != nil || !flagged {
		t.Fatalf("stop did not mark the run lost to its offline host: %v %v", flagged, err)
	}
}
