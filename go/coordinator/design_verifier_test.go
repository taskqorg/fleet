package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"github.com/jackc/pgx/v5"
)

const verifierTestAlias = "invented-verifier-client-id"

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
