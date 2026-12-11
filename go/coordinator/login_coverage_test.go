package main

import (
	"slices"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestLoginCoverageWindows(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := nowMs()
	const host = "windows"
	key := loginCoverageKey{host, "codex"}
	for _, tc := range []struct {
		name           string
		secondaryUsed  float64
		recoverPrimary bool
		wantOpen       bool
		slots          []string
	}{
		{"secondary signs in", 20, false, true, []string{"invented-primary", "invented-secondary"}},
		{"primary returns to intake", 20, true, true, nil},
		{"no subscription with limit left", 100, false, false, nil},
		{"all protected slots assigned", 20, false, false, []string{"invented-primary"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.slots != nil {
				bindings := []catalogueBinding{}
				for _, name := range tc.slots {
					bindings = append(bindings, catalogueBinding{Name: &name})
				}
				lifecycleSQL(t, e, `INSERT INTO account_catalogue(id,host_id,harness,payload) VALUES ('invented-windows','windows','codex',$1)`,
					jsonBytes(struct {
						Bindings []catalogueBinding `json:"bindings"`
					}{bindings}))
				t.Cleanup(func() { lifecycleSQL(t, e, `DELETE FROM account_catalogue WHERE id='invented-windows'`) })
			}
			k := &dispatchContext{
				hosts: map[string]dispatchHost{host: {ID: host}},
				accounts: []dispatchAccountRec{
					{ID: "fleet-primary", Harness: ptr("codex"), Intake: ptr("paused"), parsedBindings: []accountBinding{
						{HostID: ptr(host), Binding: ptr("invented-primary"), Readiness: ptr("ready")},
					}},
					{ID: "fleet-secondary", Harness: ptr("codex"), Intake: ptr("all")},
				},
				readings: map[string][]Reading{"fleet-secondary": {
					{State: "known", Period: "weekly", Pct: &tc.secondaryUsed, ResetsAt: ptr(float64(now + 24*hourMs)), At: now},
				}},
				persistedSeen: map[string]float64{},
			}
			first := map[loginCoverageKey]int64{}
			check := func(at int64, want bool) {
				t.Helper()
				k.persistedSeen[host] = float64(at)
				if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					if err := loginCoveragePass(q, k, first, at); err != nil {
						return err
					}
					open, err := q.db().ProblemsOpenOfSource(q.ctx(), loginCoverageSource)
					if err != nil {
						return err
					}
					if len(open) > 1 || slices.ContainsFunc(open, func(p db.ProblemsOpenOfSourceRow) bool { return p.Cause == key.cause() }) != want {
						t.Fatalf("want open=%v, observed %+v", want, open)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(now, false)
			check(now+loginCoverageDelay.Milliseconds()-1, false)
			check(now+loginCoverageDelay.Milliseconds(), tc.wantOpen)
			if !tc.wantOpen {
				return
			}
			check(now+loginCoverageDelay.Milliseconds()+1, true)
			if tc.recoverPrimary {
				k.accounts[0].Intake = ptr("all")
			} else {
				k.accounts[1].parsedBindings = []accountBinding{
					{HostID: ptr(host), Binding: ptr("invented-secondary"), Readiness: ptr("ready")},
				}
			}
			check(now+11*time.Minute.Milliseconds(), true)
			check(now+12*time.Minute.Milliseconds(), false)
		})
	}
}

func TestBalanceIntakePreviewWarnsOfOnlyLogin(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.registerHost(t, "windows")
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
	 ('fleet-primary','fleet-primary','codex',$1,'all','{"bindings":[{"hostId":"windows","binding":"invented-primary","readiness":"ready"}]}'),
	 ('fleet-secondary','fleet-secondary','codex',$1,'all','{"bindings":[]}' )`, testOwnerEmail)
	request := doc{"item": doc{"kind": "subscription", "id": "fleet-primary"}, "field": "intake", "value": "out", "dryRun": true}
	for _, dry := range []bool{true, false} {
		request["dryRun"] = dry
		var out contract.BalanceSetReply
		e.opInto(t, "balance_set", request, e.ownerHeaders(), &out)
		if deref(out.Warning) != "windows loses its only Codex login" || (out.ChangeId == nil) != dry {
			t.Fatalf("dryRun=%v: %+v", dry, out)
		}
	}
}
