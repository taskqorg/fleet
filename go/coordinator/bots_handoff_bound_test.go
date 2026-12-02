package main

import (
	"fmt"
	"strings"
	"testing"
)

// Requirement: docs/contracts/persistent-bots.md#persistent-bots: a bot conversation whose next run lands on another host gets a bounded
// handoff, as a host move of any other conversation does; an account change alone still resumes the account's own
// thread with every turn since its last run.
// Risk: dispatch reads every reply of a long bot conversation under DISPATCH on each host change (2026-11-30: 15 s and
// 68 s per placement on conversations of 529 and 1090 runs, 107 such handoffs of 156 KB on average in 48 hours), or
// the bound drops the reply text of a delta's older turns.
func TestBotCompatibilityHandoffIsBounded(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// One run of account a, then more runs of account b than the bound keeps, all on host pds; then the run to place.
	const session, runs = "s-bot-long", hostMoveTurns + 3
	exec(`INSERT INTO session (id,project_id,payload) VALUES ($1,'fleet',jsonb_build_object('nativeSessionId','thread-b'))`, session)
	id := func(i int) string { return fmt.Sprintf("bot-run-%02d", i) }
	for i := range runs {
		binding, native := "b", "thread-b"
		if i == 0 {
			binding, native = "a", "thread-a"
		}
		exec(`INSERT INTO execution (id,kind,state,observation,session_id,project_id,host_id,harness,started_at,config_ref,data)
		 VALUES ($1,'agent_run','succeeded','confirmed',$2,'fleet','pds','codex',now()+make_interval(secs => $3),'{}',
		  jsonb_build_object('effectiveAccount',jsonb_build_object('binding',$4::text),'nativeSessionId',$5::text))`, id(i), session, i, binding, native)
		exec(`INSERT INTO event (id,execution_id,session_id,project_id,delta,type,event_seq,payload)
		 VALUES ($1,$2,$3,'fleet',false,'item.completed',1,
		  jsonb_build_object('data',jsonb_build_object('fleetNormalized',jsonb_build_object('blocks',jsonb_build_array(jsonb_build_object('kind','text','role','agent','markdown','reply of '||$2))))))`,
			"event:"+id(i)+":1", id(i), session)
	}
	exec(`INSERT INTO execution (id,kind,state,session_id,project_id,harness,config_ref,data) VALUES ('bot-run-next','agent_run','preparing',$1,'fleet','codex','{}','{}')`, session)

	place := func(host, binding string) agentHandoff {
		t.Helper()
		var h agentHandoff
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			s, err := dispatchSessionByID(q, session)
			if err != nil {
				return err
			}
			s.PendingHandoffID = ""
			run := &dispatchExecution{ID: "bot-run-next", BotContext: &botExecutionContext{}}
			d := dispatchSpec{ProjectID: ptr("fleet"), Harness: "codex", Last: ptr("pds")}
			if err := checkBotDispatchCompatibility(q, run, &s, host, binding, d); err != nil {
				return err
			}
			h, err = handoffGet(q, s.PendingHandoffID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return h
	}

	// The account alone changes back to a on the same host: its thread resumes with every turn since its run, also
	// the ones before the bound of the transcript read. (First: the host change below drops the native session.)
	delta := place("pds", "a")
	if delta.Strategy != "delta_since_target_last_seen" || len(delta.Turns) != runs-1 {
		t.Fatalf("account change: strategy %q, %d turns", delta.Strategy, len(delta.Turns))
	}
	for i := 1; i < runs; i++ {
		if !strings.Contains(delta.Text, "reply of "+id(i)) {
			t.Fatalf("the delta lacks the reply of turn %d:\n%s", i, delta.Text)
		}
	}
	if strings.Contains(delta.Text, "reply of "+id(0)) {
		t.Fatalf("the delta repeats a turn the account's thread holds:\n%s", delta.Text)
	}

	// Another host: every turn is named, the text keeps the last turns only.
	moved := place("mac", "b")
	if moved.Strategy != "bot_compatibility_handoff" || len(moved.Turns) != runs {
		t.Fatalf("host change: strategy %q, %d turns", moved.Strategy, len(moved.Turns))
	}
	first := runs - hostMoveTurns // the oldest prior turn the bound keeps
	if !strings.Contains(moved.Text, fmt.Sprintf("Only the last %d of %d turns follow.", hostMoveTurns, runs)) ||
		!strings.Contains(moved.Text, "reply of "+id(runs-1)) || !strings.Contains(moved.Text, "reply of "+id(first)) ||
		strings.Contains(moved.Text, "reply of "+id(first-1)) {
		t.Fatalf("host change handoff is not bounded to the last %d turns:\n%s", hostMoveTurns, moved.Text)
	}

	// Once a PM rolls over, changing back to account a must not revive its retired native thread.
	t.Setenv("FLEET_PM_ROLLOVER_TURNS", "1")
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		s, err := dispatchSessionByID(q, session)
		if err != nil {
			return err
		}
		run := &dispatchExecution{ID: "bot-run-next", HostID: ptr("pds")}
		d := dispatchSpec{ProjectID: ptr("fleet"), Harness: "codex"}
		s.NativeSessionID = ptr("thread-b")
		if err := stagePMRollover(q, run, &s, d, "pm", nil); err != nil {
			return err
		}
		if s.PMRolloverSeq == 0 || s.NativeSessionID != nil {
			t.Fatal("the role-less PM profile did not rotate")
		}
		native, _, err := botAccountThread(q, run, &s, "a", "pds", "", d, []agentTurn{{executionID: id(0)}})
		if native != "" {
			t.Errorf("account a resumed retired native thread %q", native)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
