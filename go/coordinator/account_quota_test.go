package main

import (
	"slices"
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
	seedAt := func(probe, record, host, binding, provider, period string, pct int, createdAt int64) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		 VALUES ($1,'host_job','succeeded',$2,$3,jsonb_build_object('createdAt',$4::bigint))`, "run-"+probe, record, host, createdAt)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
		 VALUES ($1,$2,$3,'account-inspect','completed',
		 jsonb_build_object('payload',jsonb_build_object('mode','limits','binding',$4::text)))`, "cmd-"+probe, "run-"+probe, host, binding)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,payload)
		 VALUES ($1,$2,false,'limit_reading',1,jsonb_build_object('data',jsonb_build_object('source','probe',
		 'native',jsonb_build_object('result',jsonb_build_object('accountId',$3::text)),
		 'readings',jsonb_build_array(jsonb_build_object('period',$5::text,'pct',$4::int,'resetsAt',extract(epoch FROM now()+interval '3 days')*1000)))))`,
			"ev-"+probe, "run-"+probe, provider, pct, period)
	}
	seed := func(probe, record, host, binding, provider string, pct int) {
		t.Helper()
		seedAt(probe, record, host, binding, provider, "weekly", pct, nowMs())
	}
	seed("initial-main", "qa-main", "mac", "main", "invented-provider-account", 100)
	seed("initial-alias", "qa-alias", "windows", "alias", "invented-provider-account", 3)
	link := func(target doc) {
		t.Helper()
		var reply contract.AccountQuotasLinkReply
		target["accountId"] = "qa-alias"
		e.opInto(t, "account_quotas_link", doc{"links": []doc{target}}, e.ownerHeaders(), &reply)
	}
	limits := func() contract.SubscriptionLimitsReply {
		t.Helper()
		var reply contract.SubscriptionLimitsReply
		e.opInto(t, "subscription_limits", doc{}, e.ownerHeaders(), &reply)
		return reply
	}
	link(doc{"quotaAccountId": "qa-main"})
	assertShared := func(got contract.SubscriptionLimitsReply, pct float64) {
		t.Helper()
		if len(got.Subscriptions) != 2 || got.Subscriptions[0].Id != "qa-main" || got.Subscriptions[1].Id != "qa-alias" ||
			deref(got.Subscriptions[1].QuotaAccountId) != "qa-main" ||
			len(got.Pools) != 1 || got.Pools[0].Capacity != 100 || len(got.Pools[0].Members) != 1 || got.Pools[0].Members[0] != "qa-main" {
			t.Fatalf("linked quota should retain two routing rows and one pool member: %+v", got)
		}
		for _, subscription := range got.Subscriptions {
			if len(subscription.Readings) != 1 || subscription.Readings[0].Period != "weekly" ||
				subscription.Readings[0].Pct == nil || *subscription.Readings[0].Pct != pct {
				t.Fatalf("shared weekly reading: %+v", subscription.Readings)
			}
		}
	}
	assertShared(limits(), 3)
	t.Run("Access follows linked quota intake", func(t *testing.T) {
		owner := e.ownerHeaders()
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload,'{bindings,0,authVerifiedAt}',to_jsonb($1::bigint))
		 WHERE id IN ('qa-main', 'qa-alias')`, nowMs())
		read := func() contract.AccessItem {
			t.Helper()
			var access contract.AccessStatusReply
			e.opInto(t, "access_status", doc{}, owner, &access)
			i := slices.IndexFunc(access.Items, func(item contract.AccessItem) bool { return item.Id == "account:qa-alias" })
			if i < 0 {
				t.Fatal("linked login item key changed")
			}
			return access.Items[i]
		}
		if item := read(); item.State != contract.AccessStateWorks {
			t.Fatalf("ready linked login under open intake: %+v", item)
		}
		var changed contract.AccountUpdateReply
		e.opInto(t, "account_update", doc{"accountId": "qa-main", "intake": "paused"}, owner, &changed)
		item := read()
		if item.State != contract.AccessStatePaused || item.StateText != "Paused with qa-main" || deref(item.PausedWith) != "qa-main" ||
			len(item.Hosts) != 1 || item.Hosts[0].HostId != "windows" {
			t.Fatalf("linked login must reflect out intake and retain its host: %+v", item)
		}
		e.opInto(t, "account_update", doc{"accountId": "qa-main", "intake": "all"}, owner, &changed)
	})
	t.Run("balance groups login and spend attribution", func(t *testing.T) {
		e.registerHost(t, "mac")
		e.registerHost(t, "windows")
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,code,title,state)
		 VALUES ('balance-task','hello-world','T-BAL-1','Invented usage','queued')`)
		var taskCode string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id='balance-task'").Scan(&taskCode); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,account_id,host_id,started_at,data) VALUES
		 ('balance-active','agent_run','running','hello-world','balance-task','qa-alias','windows',now()-interval '1 minute','{}'),
		 ('balance-older','agent_run','succeeded','hello-world','balance-task','qa-main','mac',now()-interval '2 days','{}'),
		 ('balance-paid','tool_run','succeeded','hello-world','balance-task',null,'mac',now()-interval '1 minute','{"connection":"balance-api","keyFingerprint":"invented-fingerprint"}')`)
		lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,payload) VALUES ('connection:balance-api','balance-api','{}')`)
		lifecycleSQL(t, e, `INSERT INTO connection_key(id,connection_id,fingerprint,payload) VALUES
		 ('balance-key','balance-api','invented-fingerprint','{}')`)
		lifecycleSQL(t, e, `INSERT INTO execution_spend(execution_id,project_id,started_at,kind,state,purpose,account_id,connection,tokens_input,cost_currency,cost_basis,cost_value)
		 SELECT id,project_id,started_at,kind,state,'task',account_id,data->>'connection',100,'USD',
		  CASE WHEN account_id IS NULL THEN 'measured' ELSE 'subscription' END,
		  CASE id WHEN 'balance-active' THEN 2 WHEN 'balance-older' THEN 3 ELSE 4 END
		 FROM execution WHERE id IN ('balance-active','balance-older','balance-paid')
		 ON CONFLICT(execution_id) DO UPDATE SET tokens_input=excluded.tokens_input,cost_currency=excluded.cost_currency,
		 cost_basis=excluded.cost_basis,cost_value=excluded.cost_value,stale=false,payload=null,cost_unpriced=0`)
		lifecycleSQL(t, e, `INSERT INTO tool_call_receipt(id,project_id,connection,tool,started_at) VALUES
		 ('balance-receipt','hello-world','balance-api','invented-tool',now()-interval '1 minute')`)
		for _, tc := range []struct {
			window   string
			sub, api float64
		}{
			{"", 2, 4}, {"7d", 5, 4}, {"now", 2, 0},
		} {
			var got contract.BalanceViewReply
			req := doc{"project": "hello-world"}
			if tc.window != "" {
				req["window"] = tc.window
			}
			e.opInto(t, "balance_view", req, e.ownerHeaders(), &got)
			if len(got.Subscriptions) != 1 {
				t.Fatalf("verified pool was not represented by one subscription: %+v", got.Subscriptions)
			}
			sub := got.Subscriptions[0]
			if sub.Id != "qa-main" || len(sub.Logins) != 2 || len(sub.Periods) != 1 || len(sub.Usage) != 1 ||
				deref(sub.Logins[1].Binding) != "alias" || sub.Logins[1].HostId != "windows" || sub.Logins[1].State != "ready" ||
				deref(sub.Usage[0].TaskCode) != taskCode {
				t.Fatalf("grouped balance read for %q: %+v", tc.window, sub)
			}
			if usd, _ := costUsdAndUnpriced(sub.Usage[0].Cost); usd != tc.sub {
				t.Fatalf("subscription usage for %q: %v, want %v", tc.window, usd, tc.sub)
			}
			if len(got.Projects) != 1 || got.Projects[0].Running != 1 || !slices.Contains(got.Projects[0].SubscriptionIds, "qa-main") {
				t.Fatalf("project attribution: %+v", got.Projects)
			}
			if usd, _ := costUsdAndUnpriced(got.Projects[0].Spend); usd != tc.sub+tc.api {
				t.Fatalf("project USD for %q: %v, want %v", tc.window, usd, tc.sub+tc.api)
			}
			if tc.api != 0 && (len(got.Spend.ByApiKey) != 1 || got.Spend.ByApiKey[0].Key != "balance-key") {
				t.Fatalf("observed key attribution: %+v", got.Spend.ByApiKey)
			}
			for _, host := range got.Hosts {
				if host.Id == "windows" && (host.Running != 1 || len(host.Work) != 1 ||
					deref(host.Work[0].TaskCode) != taskCode || !slices.Equal(host.Work[0].Running, []string{"balance-active"}) ||
					host.Load.Cpus != nil) {
					t.Fatalf("host attribution with unknown load: %+v", host)
				}
			}
		}
		var change contract.BalanceSetReply
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "subscription", "id": "qa-alias"}, "field": "preference",
			"value": "prefer", "until": "reset", "reason": "Invented reset fixture"}, e.ownerHeaders(), &change)
		if change.Item.Id != "qa-main" || change.ChangeId == nil || change.Setting.Until == nil || *change.Setting.Until <= nowMs() {
			t.Fatalf("verified account reset: %+v", change)
		}
		e.opInto(t, "balance_undo", doc{"change": *change.ChangeId}, e.ownerHeaders(), &contract.BalanceUndoReply{})
	})
	if code, _ := e.callJSON(t, "POST", "/api/ops/account_quotas_link", doc{"links": []doc{{"accountId": "qa-alias"}}}, e.ownerHeaders()); code != 400 {
		t.Fatalf("omitting the quota target is not an unlink: HTTP %d", code)
	}
	assertShared(limits(), 3)
	seed("second-main", "qa-main", "mac", "main", "invented-provider-account", 3)
	if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
		links, err := activeQuotaLinks(q)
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
		if err := refreshPlacementLimits(q, candidates, seen, links.aliases); err != nil {
			return err
		}
		return refreshPlacementLimits(q, candidates, seen, links.aliases)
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
	seedAt("mismatched-extra-window", "qa-alias", "windows", "alias", "different-invented-account", "5h", 100, nowMs())
	seed("restored-alias", "qa-alias", "windows", "alias", "invented-provider-account", 7)
	assertShared(limits(), 7)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		links, err := activeQuotaLinks(q)
		if err != nil {
			return err
		}
		history, err := limitHistory(withTx(q), q.app, nowMs()-hourMs, links)
		if err != nil {
			return err
		}
		if len(history["qa-main"]["weekly"]) != 4 || len(history["qa-main"]["5h"]) != 0 {
			t.Errorf("history must exclude both windows of the other provider identity: %+v", history["qa-main"])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seedRun := func(run, account, host, binding string, pct int) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,started_at,data)
		 VALUES ($1,'agent_run','running',$2,$3,now(),'{}')`, run, account, host)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
		 VALUES ($1,$2,$3,'start','started',
		 jsonb_build_object('payload',jsonb_build_object('account',$4::text,'verifyQuotaIdentity',true)))`, "cmd-"+run, run, host, binding)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,payload)
		 VALUES ($1,$2,false,'limit_reading',1,jsonb_build_object('data',jsonb_build_object('source','execution',
		 'quotaIdentityFingerprint', encode(sha256(convert_to('invented-provider-account','UTF8')),'hex'),
		 'readings',jsonb_build_array(jsonb_build_object('period','weekly','pct',$3::int,'resetsAt',extract(epoch FROM now()+interval '3 days')*1000)))))`,
			"ev-"+run, run, pct)
	}
	seedRun("verified-main-run", "qa-main", "mac", "main", 100)
	assertShared(limits(), 100)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		links, err := activeQuotaLinks(q)
		if err != nil {
			return err
		}
		shared, _, err := latestReadings(withTx(q), q.app, links)
		if err != nil {
			return err
		}
		for _, account := range []string{"qa-main", "qa-alias"} {
			if skip, _, _ := placementLimit(nil, shared[quotaAccountID(account, links.aliases)], nowMs(), time.Minute); skip == "" {
				t.Errorf("verified full run reading did not block %s", account)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	seedRun("verified-alias-run", "qa-alias", "windows", "alias", 9)
	assertShared(limits(), 9)
	rechecked := nowMs() + 1000
	lifecycleSQL(t, e, `UPDATE managed_account
	  SET payload=jsonb_set(payload,'{bindings,0,observedAt}',to_jsonb($1::bigint))
	  WHERE id='qa-alias'`, rechecked)
	seedAt("late-old-proof", "qa-alias", "windows", "alias", "invented-provider-account", "weekly", 5, rechecked-1)
	if got := limits(); len(got.Subscriptions) != 2 || got.Subscriptions[1].QuotaAccountId != nil {
		t.Fatalf("late delivery of an older probe cannot re-prove the binding: %+v", got)
	}
	seedAt("new-proof", "qa-alias", "windows", "alias", "invented-provider-account", "weekly", 6, rechecked+1)
	assertShared(limits(), 6)
	link(doc{"unlink": true})
	if got := limits(); len(got.Subscriptions) != 2 || got.Subscriptions[1].QuotaAccountId != nil || len(got.Pools) != 2 {
		t.Fatalf("unlink restores independent readings without changing history: %+v", got)
	}
}
