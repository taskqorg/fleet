package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// A caller rejection cannot open a Problem or obscure confirmed service evidence.
func TestConnectionHealthProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	const name = "invented-health"
	const bot = "invented-health-holder"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision, paused) VALUES ($1,'fleet',$2,1,true)`, bot, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Invented connection holder','','pm','','','','',false,'{}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO api_connection (id,name,provider,holder,payload) VALUES ($1,$2,'meshy',$3,'{"tools":["balance"]}')`,
		"connection:"+name, name, "bot:"+bot)
	at := time.Now().UTC().Add(-time.Hour)
	call := func(id, state, code string) {
		t.Helper()
		at = at.Add(time.Minute)
		lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,started_at,data)
		 VALUES ($1,'tool_run',$2::execution_state,$3,jsonb_build_object('connection',$4::text,'tool','balance','startedAt',$5::bigint,'errorCode',$6::text))`,
			id, state, at, name, at.UnixMilli(), code)
	}
	var prob db.Problem
	read := func(want bool) {
		t.Helper()
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			prob, err = q.db().ProblemOpenGet(q.ctx(), connectionHealthCause(name))
			return err
		})
		if want && err != nil || !want && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("want open=%v, observed %+v (%v)", want, prob, err)
		}
	}
	probes := 0
	line := contract.CallLine{CallId: "invented-confirmation", Outcome: contract.CallOutcomeError, ErrorCode: ptr("bad-query")}
	probe := func(context.Context, *App, apiConnection, accessGuide) (contract.CallLine, error) {
		probes++
		return line, nil
	}
	tried := map[string]int64{}
	pass := func() {
		t.Helper()
		if err := connectionHealthPass(e.ctx, e.app, tried, probe); err != nil {
			t.Fatal(err)
		}
	}
	call("caller-rejection", "failed", "bad-query")
	pass()
	read(false)
	if probes != 0 {
		t.Fatal("caller error triggered a probe")
	}
	call("service-spike", "failed", "provider-timeout")
	pass()
	pass()
	read(false)
	if probes != 1 {
		t.Fatalf("inconclusive service confirmation was repeated %d times", probes)
	}
	line.ErrorCode = ptr("provider-timeout")
	call("service-outage", "failed", "provider-timeout")
	call("later-rejection", "failed", "bad-path")
	pass()
	pass()
	read(true)
	if probes != 2 || prob.OwnerBotID != nil || rawObject(recOf(json.RawMessage(prob.Data))).text("reader") != ownerEmailOf(e.app) {
		t.Fatalf("confirmed outage should have one probe and the operator reader: probes=%d owner=%v data=%s", probes, prob.OwnerBotID, prob.Data)
	}
	lifecycleSQL(t, e, `UPDATE bot SET paused=false WHERE id=$1`, bot)
	pass()
	read(true)
	if deref(prob.OwnerBotID) != bot {
		t.Fatalf("the holder should read the same open Problem after resume: %+v", prob)
	}
	call("connection-recovered", "succeeded", "")
	pass()
	read(false)
}

func TestConnectionHealthStaleEvidence(t *testing.T) {
	now := nowMs()
	for _, state := range []string{"succeeded", "failed"} {
		t.Run(state, func(t *testing.T) {
			c := apiConnection{Name: "invented", Provider: "meshy", Intake: "all"}
			keys := []connKey{{State: "active"}}
			stale := db.AccessLastCallsRow{HealthState: state, HealthCode: "provider-503", HealthStartedAt: now - (25 * time.Hour).Milliseconds()}
			if got := accessConnection(c, keys, stale, nil, nil); got.State != contract.AccessStateUnknown || got.StateText != "Unknown, last evidence 25 h ago" {
				t.Fatalf("stale %s evidence: %+v", state, got)
			}
			stale.HealthStartedAt = now - (23 * time.Hour).Milliseconds()
			if got := accessConnection(c, keys, stale, nil, nil); got.State == contract.AccessStateUnknown {
				t.Fatalf("fresh %s evidence: %+v", state, got)
			}
		})
	}
}

func TestAgentGapCallerDiversity(t *testing.T) {
	e := openTestCoordinator(t, false)
	const code = "bad-query"
	add := func(id, caller, tool string) {
		t.Helper()
		at := time.Now().UTC()
		lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, started_at, directed_by, data)
		 VALUES ($1,'tool_run','failed',$2,$3,jsonb_build_object('connection','invented-db','tool',$4::text,'errorCode',$5::text,'startedAt',$6::bigint))`,
			id, at, caller, tool, code, at.UnixMilli())
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return ingestCallGap(q, id, nil, nil, new(at.UnixMilli()), contract.CallLine{Connection: "invented-db", Tool: tool, ErrorCode: ptr(code)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM agent_gap WHERE class='gateway-rejected:invented-db/sql_query'").Scan(&n); err != nil || n != want {
			t.Fatalf("caller findings %d, want %d: %v", n, want, err)
		}
	}
	add("invented-call-a", "a@example.invalid", "sql_query")
	add("invented-call-a2", "a@example.invalid", "sql_query")
	add("invented-call-other-tool", "b@example.invalid", "sql_schema")
	count(0)
	add("invented-call-b", "b@example.invalid", "sql_query")
	count(3)
}
