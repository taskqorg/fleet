package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"github.com/jackc/pgx/v5"
)

const verifierTestAlias = "invented-verifier-client-id"

func verifierTestHeaders(t *testing.T, e *testCoordEnv) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(e.app.peopleFile)
	if err != nil {
		t.Fatal(err)
	}
	var roster []json.RawMessage
	if err := json.Unmarshal(raw, &roster); err != nil {
		t.Fatal(err)
	}
	roster = append(roster, json.RawMessage(`{"email":"fleet-design-verifier","roles":["viewer"],"accessCommonName":"`+verifierTestAlias+`","grants":[{"kind":"project","id":"fleet"}]}`))
	if err := os.WriteFile(e.app.peopleFile, jsonBytes(roster), 0600); err != nil {
		t.Fatal(err)
	}
	headers := e.ownerHeaders()
	headers["X-Fleet-Person"] = verifierTestAlias
	return headers
}

// T-FLT-181: registration and a live App observation are separate. Other callers cannot forge a receipt.
func TestDesignVerifierStatusAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := verifierTestHeaders(t, e)
	var status contract.DesignVerifierStatusReply
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if !status.FleetIdentityConfigured || status.AppId != 5962560 || status.Provider != "unknown" || status.LastReady != nil {
		t.Fatalf("registration read as live readiness: %+v", status)
	}
	ready := contract.DesignVerifierObservation{Kind: "provider", State: "ready", Revision: strings.Repeat("a", 40),
		KeyFingerprint:  ptr("SHA256:" + base64.StdEncoding.EncodeToString(make([]byte, 32))),
		AuthenticatedAt: ptr(nowMs()), ExpiresAt: ptr(nowMs() + 600_000)}
	const path = "/api/ops/design_verifier_observe"
	if code, _ := e.callJSON(t, "POST", path, ready, e.ownerHeaders()); code != 403 {
		t.Fatalf("human impersonated the verifier: %d", code)
	}
	bare := e.ownerHeaders()
	bare["X-Fleet-Person"] = designVerifierIdentity
	if code, _ := e.callJSON(t, "POST", path, ready, bare); code != 403 {
		t.Fatalf("bare identity bypassed the Access alias: %d", code)
	}
	observe := func(o contract.DesignVerifierObservation, wantAudits int) {
		t.Helper()
		if code, body := e.callJSON(t, "POST", path, o, headers); code != 200 {
			t.Fatalf("protected observation returned %d: %v", code, body)
		}
		var count int
		err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM audit_log WHERE target = $1", designVerifierAudit).Scan(&count)
		if err != nil || count != wantAudits {
			t.Fatalf("%s %s: %d audit rows, want %d (%v)", o.Kind, o.State, count, wantAudits, err)
		}
	}
	observe(ready, 1)
	if code, _ := e.callJSON(t, "POST", "/api/ops/project_list", doc{}, headers); code != 403 {
		t.Fatalf("verifier got an unrelated read: %d", code)
	}
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if status.Provider != "ready" || status.LastReady == nil || status.LatestPR != nil || status.LatestMergeGroup != nil {
		t.Fatalf("unexpected readiness or invented check: %+v", status)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, "UPDATE design_verifier_state SET observed_at = now() - interval '3 minutes'"); err != nil {
		t.Fatal(err)
	}
	status = contract.DesignVerifierStatusReply{}
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if status.Provider != "unknown" || deref(status.ProviderReason) != "The verifier heartbeat is stale" || status.LastReady == nil {
		t.Fatalf("a stale heartbeat appeared ready: %+v", status)
	}
	staleAt := status.LastReady.At
	ready.AuthenticatedAt, ready.ExpiresAt = ptr(*ready.AuthenticatedAt+1), ptr(*ready.ExpiresAt+60_000)
	observe(ready, 1)
	status = contract.DesignVerifierStatusReply{}
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if status.Provider != "ready" || status.LastReady == nil || status.LastReady.At <= staleAt ||
		deref64(status.LastReady.Observation.ExpiresAt) != *ready.ExpiresAt {
		t.Fatalf("unchanged heartbeat failed to refresh readiness and token expiry: %+v", status)
	}
	unknown := contract.DesignVerifierObservation{Kind: "provider", State: "unknown", Revision: ready.Revision}
	observe(unknown, 2)
	observe(unknown, 2)
	status = contract.DesignVerifierStatusReply{}
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if status.Provider != "unknown" || status.LastReady == nil || status.LastReady.Observation.Revision != ready.Revision {
		t.Fatalf("lost retained readiness after provider failure: %+v", status)
	}
	observe(ready, 3) // Recovery must audit even though the previous ready row has the same identity.
	ready.Revision = strings.Repeat("b", 40)
	observe(ready, 4)
	ready.KeyFingerprint = ptr("SHA256:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("b", 32))))
	observe(ready, 5)
	verdict := contract.DesignVerifierObservation{Kind: "pull_request", State: "success", Revision: ready.Revision,
		Head: ptr(strings.Repeat("c", 40)), ExternalId: ptr(strings.Repeat("d", 64)), CheckRunId: ptr(int64(1))}
	observe(verdict, 6)
	observe(verdict, 7)
	verdict.Kind = "merge_group"
	observe(verdict, 8)
	status = contract.DesignVerifierStatusReply{}
	e.opInto(t, "design_verifier_status", doc{}, e.ownerHeaders(), &status)
	if status.Provider != "ready" || status.LatestPR == nil || status.LatestMergeGroup == nil {
		t.Fatalf("verdicts displaced provider readiness or were lost: %+v", status)
	}
}

// A heartbeat is valid through exactly two minutes and a token expires at its exact expiry.
func TestDesignVerifierReadinessBoundary(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, tc := range []struct {
		name       string
		age        time.Duration
		expiry     int64
		wantReason string
	}{
		{"two minutes", 2 * time.Minute, now + 1, ""},
		{"stale", 2*time.Minute + time.Millisecond, now + 1, "The verifier heartbeat is stale"},
		{"expired", 2 * time.Minute, now, "The observed installation token expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := contract.DesignVerifierStatusReply{Provider: "unknown", FleetIdentityConfigured: true,
				LatestProvider: &contract.DesignVerifierObservationRecord{
					At: now - tc.age.Milliseconds(), Observation: contract.DesignVerifierObservation{State: "ready", ExpiresAt: &tc.expiry},
				}}
			setDesignVerifierReadiness(&out, now)
			wantProvider := "unknown"
			if tc.wantReason == "" {
				wantProvider = "ready"
			}
			if out.Provider != wantProvider || deref(out.ProviderReason) != tc.wantReason {
				t.Fatalf("provider %q (%q), want %q (%q)", out.Provider, deref(out.ProviderReason), wantProvider, tc.wantReason)
			}
		})
	}
}

// An upgrade seeds live state and removes only repeated provider observations from History.
func TestDesignVerifierStateMigration(t *testing.T) {
	e := openTestCoordinator(t, false)
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if !strings.HasSuffix(m.id, "_design_verifier_state") {
			continue
		}
		err = e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
			_, err := q.tx.Exec(q.ctx(), `
DROP TABLE design_verifier_state;
INSERT INTO audit_log (id, target, field, actor, project_id, at, value)
SELECT 'verifier-migration-' || i, 'design-verifier:taskqorg/fleet', field, 'fleet-design-verifier', 'fleet',
       now() + i * interval '1 second', value::jsonb
FROM (VALUES
 (1, 'provider-ready', '{"state":"ready","revision":"a","expiresAt":1000}'),
 (2, 'provider-ready', '{"state":"ready","revision":"a","expiresAt":2000}'),
 (3, 'provider-unknown', '{"state":"unknown","revision":"a"}'),
 (4, 'provider-ready', '{"state":"ready","revision":"a","expiresAt":4000}'),
 (5, 'provider-ready', '{"state":"ready","revision":"a","expiresAt":5000}'),
 (6, 'pull_request', '{"state":"success","revision":"a"}')
) seed(i, field, value) ORDER BY i;
-- Seed the old History projection explicitly; the current trigger keeps verifier rows in audit only.
INSERT INTO activity (at, kind, verb, outcome, section, subject, actor, project_id, group_key, detail)
SELECT at, 'settings', 'changed', 'info', 'system', target, actor, project_id, target || ':' || field,
       jsonb_build_object('field', field, 'value', value)
FROM audit_log WHERE target = 'design-verifier:taskqorg/fleet' ORDER BY seq;`+m.body, pgx.QueryExecModeSimpleProtocol)
			if err != nil {
				return err
			}
			var audits, activities, stateRows int
			var latestExpiry string
			err = q.tx.QueryRow(q.ctx(), `
SELECT (SELECT count(*) FROM audit_log WHERE target = $1),
       (SELECT count(*) FROM activity WHERE subject = $1),
       (SELECT count(*) FROM design_verifier_state),
       (SELECT value->>'expiresAt' FROM design_verifier_state WHERE field = 'provider-ready')`, designVerifierAudit).
				Scan(&audits, &activities, &stateRows, &latestExpiry)
			if err == nil && (audits != 6 || activities != 4 || stateRows != 3 || latestExpiry != "5000") {
				t.Errorf("migration left %d audits, %d activities, %d state rows and expiry %s", audits, activities, stateRows, latestExpiry)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("design verifier state migration is missing")
}

// A renderer unavailable for 30 minutes, as the verifier's provider heartbeat reports it, opens one Fleet problem
// naming the reason; 29 minutes does not, and a heartbeat with the renderer back clears it.
func TestDesignVerifierParityStallProblem(t *testing.T) {
	reason := "Isolated renderer runtime or Chromium probe failed: Protected VM identity does not match this signed release"
	now := nowMs()
	at := func(minutes int64) contract.DesignVerifierObservation {
		return contract.DesignVerifierObservation{Kind: "provider", State: "unknown", Revision: strings.Repeat("a", 40),
			ParitySince: ptr(now - minutes*60_000), ParityReason: ptr(reason)}
	}
	if got := designVerifierParityProblems(at(29), now); len(got) != 0 {
		t.Fatalf("stall at 29 minutes: %+v", got)
	}
	got := designVerifierParityProblems(at(30), now)
	if len(got) != 1 || got[0].Cause != designVerifierParityCause || !strings.Contains(got[0].Text, reason) {
		t.Fatalf("no stall naming the reason at 30 minutes: %+v", got)
	}
	if designVerifierObservationField(at(30), now) != "provider-unknown" {
		t.Fatal("a provider heartbeat with the renderer state was refused")
	}
	bad := at(30)
	bad.ParityReason = nil
	if designVerifierObservationField(bad, now) != "" {
		t.Fatal("a renderer onset without its reason was accepted")
	}

	e := openTestCoordinator(t, false)
	headers := verifierTestHeaders(t, e)
	open := func() (n int, text string) {
		t.Helper()
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*)::int, coalesce(max(text),'') FROM problem
			WHERE source='design-verifier' AND cause=$1 AND state='open'`, designVerifierParityCause).Scan(&n, &text)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	observe := func(o contract.DesignVerifierObservation) {
		t.Helper()
		if code, body := e.callJSON(t, "POST", "/api/ops/design_verifier_observe", o, headers); code != 200 {
			t.Fatalf("observation returned %d: %v", code, body)
		}
	}
	observe(at(29))
	if n, _ := open(); n != 0 {
		t.Fatalf("problem opened at 29 minutes: %d", n)
	}
	observe(at(30))
	if n, text := open(); n != 1 || !strings.Contains(text, reason) {
		t.Fatalf("no open problem naming the reason at 30 minutes: %d %q", n, text)
	}
	back := contract.DesignVerifierObservation{Kind: "provider", State: "unknown", Revision: strings.Repeat("a", 40)}
	for range problemCleanRuns {
		observe(back)
	}
	if n, _ := open(); n != 0 {
		t.Fatalf("problem stayed open after the renderer came back: %d", n)
	}
}
