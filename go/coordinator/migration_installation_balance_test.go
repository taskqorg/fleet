package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"fleet/contract"
)

// B5: preserve the current reapplication of the named production change, including
// its expiry and provenance, without moving other director settings or rewriting history.
func TestMigrationInstallationBalancePreference(t *testing.T) {
	e := openTestCoordinator(t, false)
	const originalID = "dacb080f-cb93-4c9b-91dd-d939ef2ee97e"
	const field = "harnessPreferences.antigravity"
	const person = "person:site-agents"
	until := time.Date(2026, time.December, 15, 15, 10, 0, 0, time.UTC).UnixMilli()
	current := contract.BalancePreferenceSetting{Value: "prefer", Until: &until, SetBy: "site-agents",
		SetAt: until - 6*24*hourMs, Fallback: ptr(contract.BalancePreferenceDefault)}
	original := current
	original.SetAt -= hourMs
	other := contract.BalancePreferenceSetting{Value: "avoid", SetBy: "site-agents", SetAt: current.SetAt}
	lifecycleSQL(t, e, `INSERT INTO person(email, name, roles) VALUES ('site-agents', 'Invented director', ARRAY['operator'])`)
	lifecycleSQL(t, e, `INSERT INTO person_setting(id, email, payload) VALUES ('person-setting:site-agents', 'site-agents', $1)`,
		jsonBytes(doc{"order": "soonest_reset", "harnessPreferences": doc{"antigravity": current, "codex": other},
			"modelPreferences": doc{"invented-model": other}}))
	for _, row := range []struct {
		id      string
		setting *contract.BalancePreferenceSetting
	}{{originalID, &original}, {"invented-undo", nil}, {"invented-reapply", &current}} {
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, target, field, value, actor, holder) VALUES ($1, $2, $3, $4, 'site-agents', 'site-agents')`,
			row.id, person, field, auditValue(row.setting))
	}
	migration, err := os.ReadFile("migrations/20261211T1129Z_installation_balance_preference.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		lifecycleSQL(t, e, string(migration))
	}
	var installed, remaining json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
	 SELECT b.payload #> '{harnessPreferences,antigravity}', p.payload
	 FROM person_setting p, person_setting b
	 WHERE p.id='person-setting:site-agents' AND b.id='person-setting:__installation__'`).Scan(&installed, &remaining); err != nil {
		t.Fatal(err)
	}
	if !sameJSON(installed, jsonBytes(current)) || !sameJSON(remaining, jsonBytes(doc{
		"order": "soonest_reset", "harnessPreferences": doc{"codex": other}, "modelPreferences": doc{"invented-model": other},
	})) {
		t.Fatalf("unexpected installation preference or remaining director settings: %s / %s", installed, remaining)
	}
	var auditCount int
	var journalMatches bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
	 SELECT count(*), bool_and(value=$1 AND actor='site-agents' AND payload->>'sourceChange'='invented-reapply')
	 FROM audit_log WHERE target=$2 AND field=$3`, installed, installationBalanceTarget, field).Scan(&auditCount, &journalMatches); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 || !journalMatches {
		t.Fatalf("expected one installation audit with original provenance, got %d, matches=%t", auditCount, journalMatches)
	}
	if err := expireBalanceSettings(e.ctx, e.app, until); err != nil {
		t.Fatal(err)
	}
	var expired bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `
	 SELECT NOT (payload->'harnessPreferences' ? 'antigravity') OR NOT (payload ? 'harnessPreferences')
	 FROM person_setting WHERE id='person-setting:__installation__'`).Scan(&expired); err != nil || !expired {
		t.Fatalf("migration expiry should restore the fallback: expired=%t err=%v", expired, err)
	}
}
