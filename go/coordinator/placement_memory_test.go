package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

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
	poll := func(free float64) {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			Load: &contract.HostLoad{Cpus: ptr(int64(24)), Load1: ptr(0.0), MemTotal: ptr(30.0 * gib), MemFree: ptr(free * gib)},
		}, hostHeaders)
		if code != 200 {
			t.Fatalf("poll: %d %v", code, body)
		}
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
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT candidates FROM route_decision
	 WHERE execution_id=$1 AND winner IS NULL ORDER BY at DESC LIMIT 1`, ids[7]).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(candidates), "15.00 GiB minus 12.60 GiB reserved for assigned runs and 1.80 GiB for this run leaves 0.60 GiB") {
		t.Fatalf("expected memory reservation reason, got %s", candidates)
	}
	// The seven runs started after the reading used for the burst.
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now(),state='running' WHERE id=ANY($1::text[]) AND host_id=$2`, ids, host)
	dispatch()
	count(7)
	// A reading after the measured ramp sees the seven runs holding their memory.
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now()-interval '3 minutes' WHERE id=ANY($1::text[]) AND host_id=$2`, ids, host)
	poll(2.4)
	dispatch()
	count(7)
	poll(4)
	dispatch()
	count(8)
}
