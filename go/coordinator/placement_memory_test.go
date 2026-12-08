package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

func testPlacementLoad() *contract.HostLoad {
	const gib = 1 << 30
	return &contract.HostLoad{MemTotal: ptr(30.0 * gib), MemFree: ptr(15.0 * gib)}
}

// Replay eight starts on a 30 GiB host with 15 GiB free and a measured peak of 1.8 GiB.
// Pending launches and an older reading must not let the eighth run start.
func TestDispatchReservesMemoryForBurst(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const host, project, gib = "pds18-native", "burst-project", 1 << 30
	const peak = int64(1932735283)
	const ramp = 3 * time.Minute
	e.app.hostID = host
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	pollAt := func(free float64, at time.Time) {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			Load: &contract.HostLoad{Cpus: ptr(int64(24)), Load1: ptr(0.0), MemTotal: ptr(30.0 * gib),
				MemFree: ptr(free * gib), MemSampleAt: ptr(at.UnixMilli())},
		}, hostHeaders)
		if code != 200 {
			t.Fatalf("poll: %d %v", code, body)
		}
	}
	poll := func(free float64) {
		t.Helper()
		pollAt(free, time.Now())
	}
	owner := e.ownerHeaders()
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "burst-project", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Burst", "roles": doc{"worker": "coding-worker"},
			"subscriptions": []string{"burst-account"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented memory placement fixture."}},
	}}, owner, &created)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('burst-account','burst-account','codex',$1,'all',
	 '{"bindings":[{"hostId":"pds18-native","binding":"burst-login","readiness":"ready","models":["gpt-6.2-sol"]}]}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,ended_at,data)
	 VALUES ('measured-run','agent_run','succeeded',$1,$2,now(),'{}'),
	        ('old-run','agent_run','succeeded',$1,$2,now()-interval '1 year','{}'),
	        ('legacy-run','agent_run','succeeded',$1,$2,now(),'{}')`, project, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
	 SELECT id || '-close',id,false,'process.closed',1,ended_at,jsonb_build_object('data',jsonb_build_object('resources',
	  CASE id WHEN 'measured-run' THEN jsonb_build_object('peakMemoryBytes',$1::bigint,'memoryNearPeakMs',$2::bigint)
	  WHEN 'old-run' THEN '{"peakMemoryBytes":999999999999,"memoryNearPeakMs":0}'::jsonb
	  ELSE '{"peakMemoryBytes":999999999999}'::jsonb END))
	 FROM execution WHERE id IN ('measured-run','old-run','legacy-run')`, peak, ramp.Milliseconds())
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		for _, id := range []string{"measured-run", "old-run", "legacy-run"} {
			if err := writeTotals(q, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	poll(15)
	var ids []string
	for i := 0; i < 8; i++ {
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"projectId": project, "profileId": "coding-worker",
			"requestId": newID(), "text": "Invented memory placement fixture."}, owner, &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("session start returned no execution")
		}
		ids = append(ids, id)
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution
		 WHERE id=ANY($1::text[]) AND host_id=$2`, ids, host).Scan(&n); err != nil || n != want {
			t.Fatalf("placed %d of %d runs, want %d (%v)", n, len(ids), want, err)
		}
	}
	dispatch()
	count(7)
	var candidates json.RawMessage
	checkReason := func(want string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT candidates FROM route_decision
		 WHERE execution_id=$1 AND winner IS NULL ORDER BY at DESC, id DESC LIMIT 1`, ids[7]).Scan(&candidates); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(candidates), want) {
			t.Fatalf("expected %q in placement reason, got %s", want, candidates)
		}
	}
	const exhausted = "15.00 GiB minus 12.60 GiB reserved for assigned runs and 1.80 GiB for this run leaves 0.60 GiB"
	checkReason(exhausted)
	// Keep the host online but age its entire load observation past the limit.
	e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 24}, owner, new(doc))
	e.app.pollMu.Lock()
	stale := *e.app.heartbeats[host].load
	stale.UpdatedAt = nowMs() - hostLoadStaleMs
	stale.MemSampleAt, stale.MemPressureAt = stale.UpdatedAt, stale.UpdatedAt
	e.app.heartbeats[host].load = &stale
	e.app.pollMu.Unlock()
	lifecycleSQL(t, e, `UPDATE host_observation SET payload=jsonb_set(payload, '{load}', $2::jsonb) WHERE id=$1`, host, jsonBytes(stale))
	dispatch()
	count(7)
	checkReason("observation is stale")
	checkReason(exhausted)
	// The seven runs started after the reading used for the burst.
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now(),state='running' WHERE id=ANY($1::text[]) AND host_id=$2`, ids, host)
	dispatch()
	count(7)
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now()-interval '3 minutes' WHERE id=ANY($1::text[]) AND host_id=$2`, ids, host)
	// A poll received after the ramp can repeat an older free-memory sample.
	pollAt(15, time.Now().Add(-ramp-time.Minute))
	dispatch()
	count(7)
	checkReason("observation is stale")
	// A fresh reading sees the seven runs holding their memory.
	poll(2.4)
	dispatch()
	count(7)
	poll(4)
	dispatch()
	count(8)
}

func TestStalePlacementRequiresMemoryAndSlotRoom(t *testing.T) {
	const host = "memory-host"
	const now, gib = int64(2 * hostLoadStaleMs), 1 << 30
	stale := hostLoadFromContract(&contract.HostLoad{MemFree: ptr(4.0 * gib), MemTotal: ptr(30.0 * gib)}, now-hostLoadStaleMs)
	noMemory := hostLoadFromContract(&contract.HostLoad{Cpus: ptr(int64(24))}, now-hostLoadStaleMs)
	consumerOnly := hostLoadFromContract(&contract.HostLoad{TopCpu: []contract.HostCPUConsumer{{Command: "fixture"}}}, now)
	noHeadroom := *stale
	noHeadroom.MemFree = ptr(0.0)
	for _, tc := range []struct {
		name          string
		load          *hostLoadObservation
		active, slots int64
		want          string
	}{
		{"first observation", nil, 0, 24, "waiting for its first load observation"},
		{"consumer diagnostics only", consumerOnly, 0, 24, "waiting for its first load observation"},
		{"stale with capacity", stale, 1, 24, ""},
		{"missing cap", stale, 0, 0, "observation is stale and its concurrency limit is unknown"},
		{"full cap", stale, 24, 24, "observation is stale and its concurrency limit is reached"},
		{"missing memory", noMemory, 0, 24, "observation is stale and free memory is unknown"},
		{"below floor without estimates", &noHeadroom, 0, 24, "below the 1.50 GiB free-memory floor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := placementMemory{}
			for _, checkPressure := range []bool{true, false} {
				got := memory.wait(host, tc.load, now, "", tc.active, tc.slots, checkPressure)
				if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
					t.Fatalf("checkPressure=%v: got %q, want %q", checkPressure, got, tc.want)
				}
			}
		})
	}
}

func TestNewMemorySampleWakesWaitingScriptWithoutPipelineTick(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldEvery := pipelineEvery
	pipelineEvery = 0
	t.Cleanup(func() { pipelineEvery = oldEvery })
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,data)
	 VALUES ('memory-pipeline','pipeline_run','running','{}')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,parent_execution_id,data)
	 VALUES ('waiting-script','pipeline_step','preparing','memory-pipeline','{"placementWait":"Invented memory wait"}')`)
	lifecycleSQL(t, e, `INSERT INTO pipeline_work(run_id,next_attempt_at)
	 VALUES ('memory-pipeline',now())`)
	now := nowMs()
	load := &hostLoadObservation{MemTotal: ptr(30.0), MemFree: ptr(4.0), UpdatedAt: now, MemSampleAt: now, MemPressureAt: now}
	dispatched := make(chan error, 1)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var pid int
		if err := q.tx.QueryRow(q.ctx(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			return err
		}
		e.app.recordHostLoad("memory-host", load, false)
		select {
		case <-e.app.dispatchCh:
		default:
			t.Fatal("the new memory sample did not wake dispatch")
		}
		go func() { dispatched <- e.app.dispatchPass(e.ctx, true) }()
		// A retry already read the older reading and is about to park the still-due row.
		waitCaptureTestBlocker(t, e, pid)
		return pipelineLater(q, "memory-pipeline")
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-dispatched; err != nil {
		t.Fatal(err)
	}
	var due bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT next_attempt_at<=now() FROM pipeline_work
	 WHERE run_id='memory-pipeline'`).Scan(&due); err != nil || !due {
		t.Fatalf("script retry due=%v, error=%v", due, err)
	}
	load.UpdatedAt++
	e.app.recordHostLoad("memory-host", load, false)
	select {
	case <-e.app.dispatchCh:
		t.Fatal("a repeat of the same sample woke dispatch")
	default:
	}
}

func TestHostMemoryReadingKeepsAcquisitionTime(t *testing.T) {
	a := &App{}
	const host = "memory-host"
	const now = 10000
	load := &contract.HostLoad{MemSampleAt: ptr(int64(now + 1000)), MemFree: ptr(15.0), MemTotal: ptr(30.0)}
	a.recordHostLoad(host, hostLoadFromContract(load, now), false)
	a.recordHostLoad(host, hostLoadFromContract(load, now+2000), false)
	got := a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != now+1000 || got.memorySampleAt(now+2000) != 0 {
		t.Fatalf("a repeat made the future-dated sample usable: %+v", got)
	}
	// A heartbeat between the poll's first receipt and its claimed acquisition time
	// must not erase uncertainty when the cached sample repeats.
	hb := &obs.Span{Start: time.UnixMilli(now + 200).UTC().Format(obs.TimeFormat),
		MemFree: ptr(2.0), Attrs: map[string]string{"fleet.mem_total": "30", "fleet.mem_sample_at": "10500"}}
	a.recordHostLoad(host, spanHostLoad(hb, now+2100), true)
	if got := a.effectiveHostLoad(host, nil); got.memorySampleAt(now+2100) != now+500 {
		t.Fatalf("the intervening heartbeat did not replace the uncertain memory reading: %+v", got)
	}
	a.recordHostLoad(host, hostLoadFromContract(load, now+2200), false)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != now+1000 || got.memorySampleAt(now+2200) != 0 {
		t.Fatalf("an intervening heartbeat made the future-dated poll usable: %+v", got)
	}
	// The span starts before the cached poll's timestamp, but measures memory after it.
	hb.Attrs["fleet.mem_sample_at"] = "11500"
	a.recordHostLoad(host, spanHostLoad(hb, now+2300), true)
	a.recordHostLoad(host, hostLoadFromContract(load, now+2400), false)
	got = a.effectiveHostLoad(host, nil)
	if got.memorySampleAt(now+2400) != now+1500 || got.MemFree == nil || *got.MemFree != 2 {
		t.Fatalf("the older poll replaced the heartbeat's memory reading: %+v", got)
	}
	legacy := &contract.HostLoad{MemFree: ptr(1.0), MemTotal: ptr(30.0)}
	a.recordHostLoad(host, hostLoadFromContract(legacy, now+2500), false)
	hb.MemFree = ptr(15.0)
	a.recordHostLoad(host, spanHostLoad(hb, now+2600), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != 0 || !strings.Contains(hostOverloadReason(host, got, now+2600), "free memory") {
		t.Fatalf("the legacy poll's current pressure was discarded: %+v", got)
	}
	// Retaining the legacy bytes must also retain their original receipt time.
	load.MemSampleAt = ptr(int64(now + 2400))
	a.recordHostLoad(host, hostLoadFromContract(load, now+2800), false)
	hb.Attrs["fleet.mem_sample_at"] = "12600"
	a.recordHostLoad(host, spanHostLoad(hb, now+2900), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemPressureAt != now+2600 || got.MemFree == nil || *got.MemFree != 15 {
		t.Fatalf("a later poll advanced the retained legacy pressure time: %+v", got)
	}
	// A delayed heartbeat cannot replace current pressure even when the current poll has an uncertain clock.
	receivedAt := int64(now + 2*hostLoadStaleMs)
	load.MemSampleAt = ptr(receivedAt + 1000)
	a.recordHostLoad(host, hostLoadFromContract(load, receivedAt), false)
	a.recordHostLoad(host, spanHostLoad(hb, receivedAt), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != *load.MemSampleAt || got.MemFree == nil || *got.MemFree != 15 {
		t.Fatalf("the delayed heartbeat replaced the current poll: %+v", got)
	}
}
