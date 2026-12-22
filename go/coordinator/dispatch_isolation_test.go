package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"fleet/contract"
)

// Requirement: one broken run or command is refused or retried alone. Risk: it fails the whole dispatch pass or every
// poll of its host, and the queue stops. The dispatch half raises a database invariant after the placement writes, so
// only the broken run may roll back; a healthy run of another host still gets its start in the same pass.
func TestOneBadItemStopsNothingElse(t *testing.T) {
	for _, c := range []struct {
		name    string
		err     error
		reason  string
		outcome pollCommandOutcome
	}{
		{"refused", fail(403, "No longer granted"), "refused: No longer granted", pollStopsCommand},
		{"its row is gone", fail(404, "Not found"), "handoff failed: Not found", pollStopsCommand},
		{"conflict", fail(409, "Plan changed"), "", pollRetriesCommand},
		{"coordinator error", fail(500, "Not found"), "", pollRetriesCommand},
		{"database rule", &pgconn.PgError{Code: "23503"}, "", pollRetriesCommand},
		{"broken statement", &pgconn.PgError{Code: "42703"}, "", pollRetriesCommand},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, "", pollFails}, // the poll itself is repeated
		{"the host hung up", fmt.Errorf("wrapped: %w", context.Canceled), "", pollFails},
	} {
		if reason, outcome := pollCommandRefusal(c.err); reason != c.reason || outcome != c.outcome {
			t.Errorf("poll command, %s: %q %v, want %q %v", c.name, reason, outcome, c.reason, c.outcome)
		}
	}

	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	for _, host := range []string{"poison-host", "healthy-host"} {
		headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: &contract.HostLoad{MemTotal: ptr(30e9), MemFree: ptr(15e9)},
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, headers)
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
			VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+host, testOwnerEmail,
			jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": host + "-login", "readiness": "ready"}}}))
	}
	queue := func(host string) string {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
			"requestId": host, "text": "Run the invented dispatch fixture."}, e.ownerHeaders(), &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return id
	}
	poison := queue("poison-host")
	healthy := queue("healthy-host")
	lifecycleSQL(t, e, `CREATE FUNCTION reject_test_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.host_id='poison-host' THEN RAISE EXCEPTION 'invented dispatch invariant'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_test_dispatch BEFORE INSERT ON command
		FOR EACH ROW EXECUTE FUNCTION reject_test_dispatch()`)

	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("dispatch pass: %v", err)
	}
	const reason = "ERROR: invented dispatch invariant (SQLSTATE P0001)"
	var state, failure string
	var assigned bool
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, problem, host_id IS NOT NULL,
		(SELECT count(*) FROM command WHERE execution_id=$1) FROM execution WHERE id=$1`, poison).
		Scan(&state, &failure, &assigned, &commands); err != nil || state != "failed" || failure != reason || assigned || commands != 0 {
		t.Fatalf("poison execution: state=%q reason=%q assigned=%t commands=%d err=%v", state, failure, assigned, commands, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command
		WHERE execution_id=$1 AND host_id='healthy-host' AND kind='start' AND status='pending'`, healthy).
		Scan(&commands); err != nil || commands != 1 {
		t.Fatalf("healthy start commands=%d err=%v", commands, err)
	}
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("second dispatch pass: %v", err)
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
		WHERE cause=$1 AND state='open' AND text=$2`, "dispatch-failure:"+poison, reason).
		Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("dispatch Problems=%d err=%v", problems, err)
	}
}
