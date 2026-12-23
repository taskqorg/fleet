package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	secrets := map[string]string{}
	for _, host := range []string{"poison-host", "healthy-host"} {
		secrets[host] = e.registerHost(t, host)
		headers := map[string]string{"Authorization": "Bearer " + secrets[host]}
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

	// A refusal that depends on a project's browser grant is not repeated (T-FCNR-92: six starts in one minute), also
	// when the coordinator holds a binding this host does not get. The report keeps the run waiting before any start, a
	// refused start does it for a host that has not reported, and a grant lets the run start by itself. The missing
	// grant is no defect of the host and hides none: node, really missing, is still reported.
	const project, host = "browser-project", "healthy-host"
	secretRoot := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", secretRoot)
	if err := errors.Join(os.Mkdir(filepath.Join(secretRoot, "project-browser"), 0o700),
		os.WriteFile(filepath.Join(secretRoot, "project-browser", project+".binding.json"), []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}
	e.app.defectProducer = NewPlacementDefectProducer(PlacementDefectWindow)
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": "Browser fixture", "contextFiles": []string{"rules.md"},
			"execution":    doc{"tools": []string{"node", "browser"}, "profiles": []string{"codex-researcher"}},
			"environments": []doc{{"hostId": host, "checkoutPath": "/invented/checkout"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &doc{})
	lifecycleSQL(t, e, `UPDATE host SET holder='agents@trial.test' WHERE host_id=$1`, host) // no owner: gets no binding
	headers := map[string]string{"Authorization": "Bearer " + secrets[host]}
	report := func(state contract.ReadinessProbeState, tools ...string) {
		t.Helper()
		var readiness []contract.HostReadinessEntry
		if state != "" {
			readiness = []contract.HostReadinessEntry{{Project: ptr(project), Check: contract.ReadinessCheckBrowserGrant, State: state, Since: ptr(nowMs() + 1)}}
		}
		caps := []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityAgentSiteAccessV1), "codex"}
		for _, tool := range tools {
			caps = append(caps, contract.ToolCapability(tool))
		}
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
			Load: &contract.HostLoad{MemTotal: ptr(30e9), MemFree: ptr(15e9)}, Readiness: readiness, Capabilities: caps}, headers); code != 200 {
			t.Fatalf("poll: %d %v", code, reply)
		}
	}
	report(contract.ReadinessProbeStateFailed, "node", "browser")
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"hostId": host, "projectId": project, "profileId": "codex-researcher",
		"requestId": "browser", "text": "Run the invented browser fixture."}, e.ownerHeaders(), &session)
	run, _ := jsonText(session.ExecutionId)
	// Each step runs two passes a defect window apart: a defect opens on the second one.
	step := func(name string, starts int, wait, defect string) {
		t.Helper()
		for range 2 {
			if err := e.app.dispatchPass(e.ctx, true); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, o := range e.app.defectProducer.obs {
				o.firstSeen = o.firstSeen.Add(-PlacementDefectWindow)
			}
		}
		var got int
		var detail, defects string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'),
			coalesce(data->>'waitDetail', ''), (SELECT coalesce(string_agg(text, ' '), '') FROM problem WHERE state='open' AND cause LIKE 'placement-defect:%')
			FROM execution WHERE id=$1`, run).Scan(&got, &detail, &defects); err != nil || got != starts || !strings.Contains(detail, wait) ||
			(defect == "") != (defects == "") || !strings.Contains(defects, defect) {
			t.Fatalf("%s: %d starts, want %d; wait %q, want %q; defects %q, want %q; err %v", name, got, starts, detail, wait, defects, defect, err)
		}
	}
	const noGrant = "no browser grant for project " + project
	step("the host reports no grant", 0, noGrant, "")
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1 AND text LIKE '%'||$2`,
		"host:"+host+":"+project+browserGrantCause, browserGrantFix).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("the general wait names who acts: %d Problems, err %v", problems, err)
	}
	report(contract.ReadinessProbeStateFailed, "browser")
	step("the host lacks node too", 0, "node on "+host, "coding tool unavailable: node")
	report("", "node", "browser")
	step("the host does not report", 1, "", "")
	var command string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='start'`, run).Scan(&command); err != nil {
		t.Fatal(err)
	}
	if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: run, CommandId: command,
		Status: contract.ReceiptStatusFailed, Error: ptr(browserGrantRefusal)}, headers); code != 200 {
		t.Fatalf("receipt: %d %v", code, reply)
	}
	step("the host refused the start", 0, noGrant, "")
	report(contract.ReadinessProbeStatePassed, "node", "browser")
	step("the host reports the grant", 1, "", "")

	// P-4663: one failed login check without a verdict is no defect while its retry is due, however many runs pass it
	// on their way to another subscription. A rejected login, a second failure and a retry that never came are. The
	// Problem closes when the login passes its check again, also when no run starts on that subscription.
	login := func(reason, readiness string, errors int, state doc) {
		t.Helper()
		binding := doc{"hostId": host, "binding": "checked-login", "readiness": readiness, "authProbeErrors": errors,
			"lastCheck": doc{"reason": reason, "readiness": readiness}}
		for k, v := range state {
			binding[k] = v
		}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('checked','checked','codex',$1,'all',$2)
			ON CONFLICT (id) DO UPDATE SET payload=EXCLUDED.payload`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	}
	lifecycleSQL(t, e, `DROP TRIGGER reject_test_dispatch ON command`) // the login pass may queue a check on that host
	const notReady = "placement-defect:subscription:checked:subscription_not_ready"
	now := nowMs()
	verified, retry := now-accountAuthInterval.Milliseconds(), now+accountAuthPassInterval.Milliseconds()
	for i, c := range []struct {
		name, reason, readiness string
		errors                  int
		state                   doc
		open                    bool
	}{
		{"one failed check", "auth-failed", "unknown", 1, doc{"authVerifiedAt": verified, "authRetryAt": retry}, false},
		{"a second failed check", "auth-failed", "unknown", 2, doc{"authVerifiedAt": verified, "authRetryAt": retry}, true},
		{"a retry that never came", "auth-failed", "unknown", 1, doc{"authVerifiedAt": verified, "authRetryAt": verified}, true},
		{"a rejected login", "auth-expired", "unavailable", 0, doc{"authVerifiedAt": verified, "authFailedAt": now}, true},
	} {
		login(c.reason, c.readiness, c.errors, c.state)
		for n := range 2 {
			var session contract.SessionStartReply
			e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
				"requestId": fmt.Sprintf("login-%d-%d", i, n), "text": "Run the invented login fixture."}, e.ownerHeaders(), &session)
			id, _ := jsonText(session.ExecutionId)
			report(contract.ReadinessProbeStatePassed, "node", "browser") // still online on a slow machine
			if err := e.app.dispatchPass(e.ctx, true); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			var refused bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM route_decision
				WHERE execution_id=$1 AND winner IS NOT NULL AND candidates::text LIKE '%subscription:checked:not-ready%')`, id).Scan(&refused); err != nil || !refused {
				t.Fatalf("%s: the run did not pass the refused login to another one (err %v)", c.name, err)
			}
			lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, id) // frees the slot
			for _, o := range e.app.defectProducer.obs {
				o.firstSeen = o.firstSeen.Add(-PlacementDefectWindow)
			}
		}
		opened := func(when string, want bool) {
			t.Helper()
			var got bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, notReady).Scan(&got); err != nil || got != want {
				t.Fatalf("%s, %s: Problem open=%t, want %t (err %v)", c.name, when, got, want, err)
			}
		}
		pass := func() {
			t.Helper()
			for _, o := range e.app.defectProducer.obs {
				o.lastSeen = o.lastSeen.Add(-2 * PlacementDefectWindow)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return accountAuthPass(e.app, q) }); err != nil {
				t.Fatal(err)
			}
		}
		opened("after two runs", c.open)
		pass()
		opened("while the login is not ready", c.open)
		login("auth-verified", "ready", 0, doc{"authVerifiedAt": now})
		pass()
		opened("after the login passed", false)
		clear(e.app.defectProducer.obs)
	}
	var s accountAuthState
	if s.backOff(now); s.AuthRetryAt != retry {
		t.Errorf("the retry after a first failed check is in %d ms", s.AuthRetryAt-now)
	}

	checked := func(at int64) string {
		return hostStateSignature(hostPollObservation{hostPollObservationPayload: hostPollObservationPayload{
			Readiness: &[]contract.HostReadinessEntry{{Check: contract.ReadinessCheckBrowserGrant, CheckedAt: &at}}}})
	}
	if checked(1) != checked(2) {
		t.Error("a check that only ran again is a new state of the host")
	}
}
