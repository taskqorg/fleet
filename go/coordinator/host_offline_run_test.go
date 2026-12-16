package main

import (
	"context"
	"fleet/contract"
	"slices"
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

// offlineRun seeds a running run of a fleet task on host, with a started start command, its host unseen for seen.
func offlineRun(t *testing.T, e *testCoordEnv, host, seen string) (task, sid, run, start string) {
	t.Helper()
	task, sid, run, start = newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='fleet' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE session SET project_id='fleet' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,project_id='fleet' WHERE id=$1", run, host)
	// A start whose profile holds no forge grant: a lost run of it cannot publish outside the Fleet App.
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,handed_out,payload)
		VALUES ($1,$2,$3,$4,'fleet','start','started',true,jsonb_build_object('payload',jsonb_build_object(
			'projectId','fleet','agentConfig',jsonb_build_object('id','reader'),
			'project','{"execution":{"forge":true,"profiles":["publisher"]}}'::jsonb)))`, start, run, sid, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-$2::interval,'{"outbox":{"executions":[]}}')
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host, seen)
	return
}

func stopOutcome(t *testing.T, e *testCoordEnv, run string) string {
	t.Helper()
	var out doc
	e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &out)
	stop, _ := out["stop"].(doc)
	outcome, _ := stop["outcome"].(string)
	return outcome
}

// Acceptance 1 and 3: reclaim places one continuation, counts one budget turn however often the pass runs, fences the
// task's publishing tickets first, and the returning host's late reports change neither the lost run nor the new one.
func TestOfflineReclaimReplacesRunAndRefusesLateReports(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	seedFleetReviewProject(t, e)
	task, sid, run, start := offlineRun(t, e, host, "11 minutes")
	var fenced []string
	e.app.fenceTaskPublishing = func(_ context.Context, id string) error {
		var continuations int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM execution WHERE task_id=$1 AND id<>$2", task, run).Scan(&continuations); err != nil || continuations != 0 {
			t.Errorf("publishing fenced after the continuation was placed: %d %v", continuations, err)
		}
		fenced = append(fenced, id)
		return nil
	}
	t.Cleanup(func() { e.app.fenceTaskPublishing = nil })
	for range 2 {
		if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	var next, oldErr string
	var continuations, turns int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM execution WHERE task_id=$2 AND session_id=$3 AND id<>$1 AND state='preparing'),
		coalesce((SELECT id FROM execution WHERE task_id=$2 AND id<>$1 ORDER BY seq DESC LIMIT 1),''),
		coalesce((SELECT turns FROM task_recovery WHERE task_id=$2),0),
		(SELECT coalesce(data->>'error','') FROM execution WHERE id=$1 AND state='failed' AND data ? 'hostOfflineLost')`,
		run, task, sid).Scan(&continuations, &next, &turns, &oldErr); err != nil {
		t.Fatal(err)
	}
	if continuations != 1 || turns != 1 || !slices.Equal(fenced, []string{task}) {
		t.Fatalf("reclaim placed %d continuations, counted %d budget turns, fenced %v; want one each for task %s", continuations, turns, fenced, task)
	}

	// The returning host reports the lost run's work: finished, then failed with its own error.
	if reply := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded", "summary": "late"}); reply.Action == "accepted" {
		t.Fatalf("late worker_done of the reclaimed run was accepted: %+v", reply)
	}
	for _, status := range []contract.ReceiptStatus{contract.ReceiptStatusCompleted, contract.ReceiptStatusFailed} {
		r := contract.Receipt{HostId: host, CommandId: start, ExecutionId: run, Status: status, Error: ptr("late host error"), Artifacts: []string{}}
		if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
			t.Fatalf("late %s receipt: HTTP %d %v", status, code, body)
		}
	}
	var state, errText, nextState string
	var stale int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(data->>'error',''),
		(SELECT state::text FROM execution WHERE id=$2),
		(SELECT count(*) FROM audit_log WHERE target='execution:'||$1 AND field='stale_receipt')
		FROM execution WHERE id=$1`, run, next).Scan(&state, &errText, &nextState, &stale); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || errText != oldErr || strings.Contains(errText, "late host error") || nextState != "preparing" || stale != 2 {
		t.Fatalf("late reports: lost run %s %q (was %q), continuation %s, stale receipts stored %d", state, errText, oldErr, nextState, stale)
	}
}

// Acceptance 2 and 3: a stop settled while the host is offline reads unknown until the returning host's own stop
// receipt, which is recorded; its late work receipts are stored stale and leave the stopped run as it was.
func TestOfflineStopProvenOnlyByReturningHost(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	stopCommand := func(run string) (id, status string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id,status::text FROM command WHERE execution_id=$1 AND kind='stop'", run).Scan(&id, &status); err != nil {
			t.Fatal(err)
		}
		return
	}
	receipt := func(run, command string, status contract.ReceiptStatus) {
		t.Helper()
		r := contract.Receipt{HostId: host, CommandId: command, ExecutionId: run, Status: status, Error: ptr("late host error"), Artifacts: []string{}}
		if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
			t.Fatalf("%s receipt: HTTP %d %v", status, code, body)
		}
	}

	t.Run("stop settled at the coordinator", func(t *testing.T) {
		_, _, run, start := offlineRun(t, e, host, "11 minutes")
		if got := stopOutcome(t, e, run); got != "unknown" {
			t.Fatalf("offline stop outcome %q, want unknown", got)
		}
		receipt(run, start, contract.ReceiptStatusFailed)
		var state, errText, startStatus string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(data->>'error',''),
			(SELECT status::text FROM command WHERE id=$2) FROM execution WHERE id=$1`, run, start).Scan(&state, &errText, &startStatus); err != nil {
			t.Fatal(err)
		}
		if state != "cancelled" || errText != "" || startStatus != "started" {
			t.Fatalf("late failed start receipt changed the stopped run: %s %q, start command %s", state, errText, startStatus)
		}
		stop, status := stopCommand(run)
		if status != "pending" {
			t.Fatalf("stop command %s, want pending for the returning host", status)
		}
		receipt(run, stop, contract.ReceiptStatusStopped)
		if got := stopOutcome(t, e, run); got != "proven" {
			t.Fatalf("stop outcome after the host's stop receipt %q, want proven", got)
		}
	})

	t.Run("stop pending when the run was reclaimed", func(t *testing.T) {
		_, sid, run, _ := offlineRun(t, e, host, "5 minutes")
		if got := stopOutcome(t, e, run); got != "unknown" {
			t.Fatalf("stop on a host unseen under the limit %q, want unknown", got)
		}
		stop, _ := stopCommand(run)
		lifecycleSQL(t, e, "UPDATE command SET handed_out=true WHERE id=$1", stop)
		lifecycleSQL(t, e, "UPDATE host_observation SET last_seen_at=now()-interval '11 minutes' WHERE id=$1", host)
		lifecycleSQL(t, e, "UPDATE session SET task_id=NULL WHERE id=$1", sid) // no continuation: only the stop proof is checked here
		if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if _, status := stopCommand(run); status != "stopped" {
			t.Fatalf("reclaim left the stop command %s", status)
		}
		if got := stopOutcome(t, e, run); got != "unknown" {
			t.Fatalf("stop closed by the reclaim reads %q, want unknown", got)
		}
		receipt(run, stop, contract.ReceiptStatusStopped)
		if got := stopOutcome(t, e, run); got != "proven" {
			t.Fatalf("stop outcome after the host's stop receipt %q, want proven", got)
		}
	})
}

// Acceptance 2 and 4 for a project-scoped operator: the host record and heartbeat have no project, yet the operator's
// Live names the host and its last-seen time and the operator's stop settles at once.
func TestOfflineRunForProjectScopedOperator(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, member = "owner-mac", "member@trial.test"
	headers := map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": member}
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE task SET project_id='desiign' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE session SET project_id='desiign' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,project_id='desiign' WHERE id=$1", run, host)
	lifecycleSQL(t, e, `INSERT INTO host(id,host_id,state,payload,seq,updated_at) VALUES ($1,$1,'active','{"name":"Owner Mac"}',(SELECT coalesce(max(seq),0)+1 FROM host),now())`, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-interval '45 minutes','{}')`, host)
	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{}, headers, &live)
	var reason string
	for _, s := range live.Stalls {
		if s.TaskId == task && s.Kind == "host_offline" {
			reason = s.Reason
		}
	}
	if !strings.Contains(reason, "Host Owner Mac offline, last seen 20") {
		t.Fatalf("scoped operator's Live reason %q, stalls %+v", reason, live.Stalls)
	}
	var out doc
	e.opInto(t, "execution_stop", doc{"executionId": run}, headers, &out)
	var state, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text,coalesce(data->>'stopDetail','') FROM execution WHERE id=$1", run).Scan(&state, &detail); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || !strings.Contains(detail, "Host Owner Mac offline, last seen 20") {
		t.Fatalf("scoped operator's stop: %s %q", state, detail)
	}
}

// A closed run with undelivered host outbox work stays open (task-lifecycle.md, Recovery and reconciliation) on all four
// paths: it is not offline-reclaimable, so stop waits for the host and Live shows no offline row, and once its host is
// unseen past the limit the lost-run pass sends that work to duty without losing the run.
func TestClosedRunWithPendingOutboxGoesToDuty(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	for _, tc := range []struct{ name, close, outbox string }{
		{name: "process close recorded", close: `{"exitCode":1,"cleanupUnknown":false}`,
			outbox: `{"executions":[{"executionId":"RUN_ID","depth":2,"terminalQueued":false}]}`},
		{name: "close queued in the outbox",
			outbox: `{"executions":[{"executionId":"RUN_ID","depth":1,"terminalQueued":true,"close":{"exitCode":1,"cleanupUnknown":false}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
			if tc.close != "" {
				lifecycleSQL(t, e, `INSERT INTO event (id,execution_id,delta,type,event_seq,updated_at,payload)
					VALUES ($1||'-close',$1,false,'process.closed',1,now()-interval '1 hour',jsonb_build_object('timestamp',2000,'data',$2::jsonb))`, run, tc.close)
			}
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
				VALUES ($1,now()-interval '11 minutes',jsonb_build_object('activeExecutions','[]'::jsonb,'outbox',$2::jsonb))
				ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`,
				host, strings.ReplaceAll(tc.outbox, "RUN_ID", run))

			// Each path is checked on its own, so the old code fails every one of them.
			var reclaimable bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_offline_reclaimable(e,600) FROM execution e WHERE id=$1", run).Scan(&reclaimable); err != nil || reclaimable {
				t.Errorf("predicate: closed run with pending outbox reclaimable = %v, %v", reclaimable, err)
			}
			var live contract.WorkStallsViewReply
			e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
			for _, s := range live.Stalls {
				if s.TaskId == task && s.Kind == "host_offline" {
					t.Errorf("Live: the open closed run shows as host offline: %+v", s)
				}
			}
			for range 2 {
				if err := reconcileLostExecutions(e.ctx, e.app); err != nil {
					t.Fatal(err)
				}
			}
			var state, text string
			var continuations, problems int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,
				(SELECT count(*) FROM execution WHERE task_id=$2 AND id<>$1),
				(SELECT count(*) FROM problem WHERE state='open' AND cause=$3),
				coalesce((SELECT text FROM problem WHERE state='open' AND cause=$3 LIMIT 1),'')
				FROM execution WHERE id=$1`, run, task, taskRecoveryCause(task, "abandoned")).Scan(&state, &continuations, &problems, &text); err != nil {
				t.Fatal(err)
			}
			if state != "running" || continuations != 0 || problems != 1 || !strings.Contains(text, "undelivered host outbox work") {
				t.Errorf("reclaim: run %s, continuations %d, open duty Problems %d (%q); want the run open and one duty Problem", state, continuations, problems, text)
			}
			if got := stopOutcome(t, e, run); got != "unknown" {
				t.Errorf("stop: outcome %q, want unknown", got)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM execution WHERE id=$1", run).Scan(&state); err != nil || state != "running" {
				t.Errorf("stop: settled the open closed run at the coordinator: %s %v", state, err)
			}
		})
	}
}

// A manual executions_reconcile never settles a closed run with undelivered host outbox work: it reports it left open.
func TestManualReconcileLeavesClosedRunWithPendingOutboxOpen(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "running")
	lifecycleSQL(t, e, "UPDATE execution SET host_id=$2 WHERE id=$1", run, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
		VALUES ($1,now()-interval '11 minutes',jsonb_build_object('activeExecutions','[]'::jsonb,'outbox',
			jsonb_build_object('executions',jsonb_build_array(jsonb_build_object('executionId',$2::text,'depth',1,'terminalQueued',true,
				'close','{"exitCode":1,"cleanupUnknown":false}'::jsonb)))))
		ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host, run)
	for _, body := range []contract.ExecutionsReconcileRequest{{}, {Ids: []string{run}, Reason: ptr("operator check")}} {
		var rep contract.ExecutionsReconcileReply
		e.opInto(t, "executions_reconcile", body, e.ownerHeaders(), &rep)
		if slices.Contains(rep.Reconciled, run) || slices.ContainsFunc(rep.Candidates, func(c contract.ExecutionsReconcileItem) bool { return c.Id == run }) {
			t.Fatalf("manual reconcile took the open closed run: %+v", rep)
		}
		if body.Ids != nil && !slices.ContainsFunc(rep.Skipped, func(s contract.ExecutionSkipped) bool {
			return s.Id == run && s.Reason != nil && *s.Reason == "left open: outbox pending"
		}) {
			t.Fatalf("skipped %+v, want the run left open: outbox pending", rep.Skipped)
		}
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM execution WHERE id=$1", run).Scan(&state); err != nil || state != "running" {
		t.Fatalf("run %s, %v; want running", state, err)
	}
}
