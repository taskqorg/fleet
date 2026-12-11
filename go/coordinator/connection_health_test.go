package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestConnectionHealthProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	const name = "health-meshy"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision, paused) VALUES ('health-holder','fleet',$1,1,true)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, created_at)
		VALUES ('health-holder',1,'Health holder','','pm','','','','',false,now())`)
	lifecycleSQL(t, e, `INSERT INTO api_connection (id, name, provider, holder, payload)
		VALUES ('connection:health-meshy', 'health-meshy', 'meshy', 'bot:health-holder', '{"intake":"all","access":{"projects":["*"]},"tools":["balance"]}')`)
	lifecycleSQL(t, e, `INSERT INTO connection_key (id, connection_id, fingerprint, state, payload)
		VALUES ('key:health-fixture','health-meshy','health-fixture','active','{}')`)
	at := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	record := func(id, state, code string, when time.Time) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, project_id, started_at, data, observation, config_ref)
			VALUES ($1, 'tool_run', $2, 'fleet', $3, jsonb_build_object('connection', $4::text,
				'tool','balance','startedAt',$5::bigint,'errorCode',$6::text), 'confirmed', '{}')`,
			id, state, when, name, when.UnixMilli(), code)
	}

	dir := t.TempDir()
	spool := filepath.Join(dir, "state", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_GATEWAY_DIR", dir)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	probes := make(chan string, 4)
	var noReceipt atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes <- r.URL.Path
		if noReceipt.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		hash := secretHash(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		line := contract.CallLine{CallId: "health-confirmation", Connection: name, Tool: "balance",
			TokenSha256: &hash, ExecutionId: ptr("fixture"), Outcome: contract.CallOutcomeError,
			ErrorCode: ptr("provider-timeout"), Status: http.StatusGatewayTimeout, StartedAt: nowMs()}
		path := filepath.Join(spool, time.Now().UTC().Format("2006-01-02")+".jsonl")
		if err := os.WriteFile(path, append(jsonBytes(line), '\n'), 0o600); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Fleet-Call-Id", line.CallId)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(doc{"error": "provider-timeout"})
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)

	cause := connectionServiceCause(name)
	check := func(want bool) db.Problem {
		t.Helper()
		if err := connectionHealthPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		var p db.Problem
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			open, err := q.db().ProblemIsOpen(q.ctx(), cause)
			if err != nil {
				return err
			}
			if open != want {
				t.Fatalf("problem open = %t, want %t", open, want)
			}
			if open {
				p, err = q.db().ProblemOpenGet(q.ctx(), cause)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}

	record("health-previous-success", "succeeded", "", at.Add(-time.Second))
	record("health-caller", "failed", "bad-query", at)
	check(false)
	if len(probes) != 0 {
		t.Fatal("caller rejection triggered a probe")
	}

	record("health-failure", "failed", "provider-timeout", at.Add(time.Second))
	p := check(true)
	if len(probes) != 1 || <-probes != "/v1/call/health-meshy/balance" {
		t.Fatal("expected one read-only probe on the affected connection")
	}
	if p.OwnerBotID != nil || jsonPathString(p.Data, "reader") != testOwnerEmail {
		t.Fatalf("paused holder problem routing: %+v", p)
	}

	lifecycleSQL(t, e, `UPDATE bot SET paused=false WHERE id='health-holder'`)
	p = check(true)
	if deref(p.OwnerBotID) != "health-holder" || len(probes) != 0 {
		t.Fatalf("holder did not regain the Problem or the probe repeated: %+v", p)
	}
	success := time.Now().Add(time.Second)
	record("health-success", "succeeded", "", success)
	check(false)

	// A probe with no gateway receipt still claims the outage durably.
	noReceipt.Store(true)
	record("health-next-failure", "failed", "provider-timeout", success.Add(time.Millisecond))
	if err := connectionHealthPass(e.ctx, e.app); err == nil || len(probes) != 1 {
		t.Fatalf("unconfirmed probe: probes=%d, err=%v", len(probes), err)
	}
	<-probes
	check(false)
	if len(probes) != 0 {
		t.Fatal("unconfirmed probe was repeated")
	}
}

func TestConnectionHealthStaleness(t *testing.T) {
	for _, tc := range []struct {
		age   time.Duration
		state contract.AccessState
		text  string
	}{
		{23*time.Hour + 59*time.Minute, contract.AccessStateWorks, "Works"},
		{25 * time.Hour, contract.AccessStateUnknown, "Unknown, last evidence 25 h ago"},
	} {
		var item contract.AccessItem
		setCallHealth(&item, db.AccessLastCallsRow{HealthState: "succeeded", HealthStartedAt: time.Now().Add(-tc.age).UnixMilli()})
		if item.State != tc.state || item.StateText != tc.text {
			t.Fatalf("evidence aged %s: %+v", tc.age, item)
		}
	}
}
