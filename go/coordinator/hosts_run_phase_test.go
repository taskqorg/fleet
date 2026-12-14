package main

import (
	"testing"
	"time"

	"fleet/contract"
)

// A busy slot names the run's real phase and when it began (T-FLT-1039 item 4): preparing from the handoff to the host,
// running from the start, finishing once the start command completed while the run still waits for settlement.
func TestHostRunsPhase(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "windows"
	e.registerHost(t, host)
	placed := time.Now().Add(-3 * time.Minute).Truncate(time.Millisecond)
	started := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	lifecycleSQL(t, e, `INSERT INTO session(id, title) VALUES ('phase-session', 'Phase conversation')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,session_id,data)
		VALUES ('phase-prep','agent_run','preparing','windows','phase-session', jsonb_build_object('handoffPlacedAt', $1::bigint))`, placed.UnixMilli())
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,host_id,session_id,started_at)
		VALUES ('phase-run','agent_run','running','windows','phase-session',$1), ('phase-fin','agent_run','running','windows','phase-session',$1)`, started)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status) VALUES ('phase-fin-start','phase-fin','windows','start','completed'),
		('phase-run-start','phase-run','windows','start','started')`)
	var reply contract.HostsListReply
	e.opInto(t, "hosts_list", map[string]any{}, e.ownerHeaders(), &reply)
	got := map[string]contract.HostRun{}
	for _, h := range reply.Hosts {
		if h.Id == host {
			for _, r := range h.Runs {
				got[r.Id] = r
			}
		}
	}
	phase := func(id, want string) contract.HostRun {
		t.Helper()
		r, ok := got[id]
		if !ok || r.Phase == nil || *r.Phase != want {
			t.Fatalf("%s: phase %v, want %s (runs %+v)", id, r.Phase, want, got)
		}
		if r.Title == nil || *r.Title != "Phase conversation" {
			t.Fatalf("%s: title %v, want the conversation's", id, r.Title)
		}
		return r
	}
	at := func(r contract.HostRun) time.Time {
		t.Helper()
		if r.PhaseAt == nil {
			t.Fatalf("%s: no phaseAt", r.Id)
		}
		v, err := time.Parse(time.RFC3339Nano, *r.PhaseAt)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := at(phase("phase-prep", "preparing")); !v.Equal(placed) {
		t.Fatalf("preparing since %v, want the handoff %v", v, placed)
	}
	if v := at(phase("phase-run", "running")); !v.Equal(started) {
		t.Fatalf("running since %v, want the start %v", v, started)
	}
	if v := at(phase("phase-fin", "finishing")); v.Before(started) {
		t.Fatalf("finishing since %v, before the start %v", v, started)
	}
}
