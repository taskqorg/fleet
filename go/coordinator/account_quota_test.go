package main

import (
	"testing"
	"time"

	"fleet/contract"
)

// A verified link combines quota readings and pool weight without rewriting the
// recorded binding or its execution history. Unlink restores the two views.
func TestVerifiedCodexQuotaLink(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
	 ('qa-main','qa-main','codex',$1,'all','{"bindings":[{"hostId":"mac","binding":"main","readiness":"ready"}]}'),
	 ('qa-alias','qa-alias','codex',$1,'all','{"bindings":[{"hostId":"windows","binding":"alias","readiness":"ready"}]}')`, testOwnerEmail)
	seed := func(probe, record, host, binding, provider string, pct int) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		 VALUES ($1,'host_job','succeeded',$2,$3,'{}')`, "run-"+probe, record, host)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
		 VALUES ($1,$2,$3,'account-inspect','completed',
		 jsonb_build_object('payload',jsonb_build_object('mode','limits','binding',$4::text)))`, "cmd-"+probe, "run-"+probe, host, binding)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,payload)
		 VALUES ($1,$2,false,'limit_reading',1,jsonb_build_object('data',jsonb_build_object('source','probe',
		 'native',jsonb_build_object('result',jsonb_build_object('accountId',$3::text)),
		 'readings',jsonb_build_array(jsonb_build_object('period','weekly','pct',$4::int,'resetsAt',extract(epoch FROM now()+interval '3 days')*1000)))))`,
			"ev-"+probe, "run-"+probe, provider, pct)
	}
	seed("initial-main", "qa-main", "mac", "main", "invented-provider-account", 100)
	seed("initial-alias", "qa-alias", "windows", "alias", "invented-provider-account", 3)
	link := func(quotaAccount string) {
		t.Helper()
		var reply contract.AccountQuotasLinkReply
		e.opInto(t, "account_quotas_link", doc{"links": []doc{{"accountId": "qa-alias", "quotaAccountId": quotaAccount}}}, e.ownerHeaders(), &reply)
	}
	limits := func() contract.SubscriptionLimitsReply {
		t.Helper()
		var reply contract.SubscriptionLimitsReply
		e.opInto(t, "subscription_limits", doc{}, e.ownerHeaders(), &reply)
		return reply
	}
	link("qa-main")
	got := limits()
	if len(got.Subscriptions) != 1 || got.Subscriptions[0].Id != "qa-main" ||
		len(got.Subscriptions[0].Readings) != 1 || got.Subscriptions[0].Readings[0].Pct == nil || *got.Subscriptions[0].Readings[0].Pct != 3 ||
		len(got.Pools) != 1 || got.Pools[0].Capacity != 100 {
		t.Fatalf("linked quota: %+v", got)
	}
	seed("second-main", "qa-main", "mac", "main", "invented-provider-account", 3)
	if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
		aliases, err := quotaAliases(q)
		if err != nil {
			return err
		}
		candidateFor := func(id, host, binding string) *candidate {
			return &candidate{Host: host, probeSince: time.UnixMilli(nowMs() + 1000),
				limitAccount: &dispatchAccountRec{ID: id, Harness: ptr("codex"),
					parsedBindings: []accountBinding{{HostID: ptr(host), Binding: ptr(binding), Readiness: ptr("ready")}}}}
		}
		candidates := []*candidate{candidateFor("qa-alias", "windows", "alias"), candidateFor("qa-main", "mac", "main")}
		seen := map[string]float64{"windows": float64(nowMs()), "mac": float64(nowMs())}
		if err := refreshPlacementLimits(q, candidates, seen, aliases); err != nil {
			return err
		}
		return refreshPlacementLimits(q, candidates, seen, aliases)
	}); err != nil {
		t.Fatal(err)
	}
	var jobs int
	var recordedAccount string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(min(account_id),'')
	  FROM execution WHERE kind='host_job' AND data->>'trigger'='placement'`).Scan(&jobs, &recordedAccount); err != nil || jobs != 1 || recordedAccount != "qa-alias" {
		t.Fatalf("linked probe jobs = %d on %q: %v", jobs, recordedAccount, err)
	}
	seed("mismatched-alias", "qa-alias", "windows", "alias", "different-invented-account", 15)
	if got := limits(); len(got.Subscriptions) != 2 || len(got.Pools) != 1 || got.Pools[0].Capacity != 200 {
		t.Fatalf("quota after identity change: %+v", got)
	}
	seed("restored-alias", "qa-alias", "windows", "alias", "invented-provider-account", 7)
	if got := limits(); len(got.Subscriptions) != 1 || len(got.Pools) != 1 || got.Pools[0].Capacity != 100 {
		t.Fatalf("quota after restoring original identity: %+v", got)
	}
	lifecycleSQL(t, e, `UPDATE managed_account
	  SET payload=jsonb_set(payload,'{bindings,0,observedAt}',to_jsonb($1::bigint))
	  WHERE id='qa-alias'`, nowMs()+1000)
	if got := limits(); len(got.Subscriptions) != 2 {
		t.Fatalf("quota after a newer binding observation without native proof: %+v", got)
	}
	link("")
	if got := limits(); len(got.Subscriptions) != 2 || len(got.Pools) != 1 || got.Pools[0].Capacity != 200 {
		t.Fatalf("unlinked quota: %+v", got)
	}
}
