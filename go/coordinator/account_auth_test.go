package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestAccountAuthInvalidatesExactRunBindingAndRoutesAroundIt(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id, mac, win = "test-subscription", "owner-mac", "windows"
	headers := map[string]map[string]string{}
	for _, host := range []string{mac, win} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{"codex"},
		}, headers[host]); code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
	}
	at := nowMs() - time.Minute.Milliseconds()
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ($1,$1,'codex',$2,'all',$3)`, id, testOwnerEmail, jsonBytes(doc{"bindings": []doc{
		{"hostId": mac, "binding": "mac-native", "readiness": "ready", "authVerifiedAt": at, "authCheckedAt": at},
		{"hostId": win, "binding": "win-native", "readiness": "ready", "authVerifiedAt": at, "authCheckedAt": at},
	}}))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,started_at)
	  VALUES ('auth-run','agent_run','running',$1,$2,now())`, id, mac)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
	  VALUES ('auth-command','auth-run',$1,'start','started','{"payload":{"account":"mac-native"}}')`, mac)

	var check contract.AccessCheckReply
	e.opInto(t, "access_check", doc{"id": "account:" + id, "hostId": win}, e.ownerHeaders(), &check)
	if !check.Queued || check.Item.State != contract.AccessStateWorks {
		t.Fatalf("targeted check: %+v", check)
	}
	var hosts []string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT array_agg(host_id) FROM account_inspection WHERE account_id=$1`, id).Scan(&hosts); err != nil || !slices.Equal(hosts, []string{win}) {
		t.Fatalf("targeted check queued on %v: %v", hosts, err)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/access_check", doc{"id": "account:" + id, "hostId": "unbound"}, e.ownerHeaders()); code != 404 {
		t.Fatalf("unbound host returned HTTP %d", code)
	}
	var priorChange int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(seq),0) FROM change WHERE kind='managed-account' AND id=$1`, id).Scan(&priorChange); err != nil {
		t.Fatal(err)
	}
	if code, reply := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{HostId: mac, ExecutionId: "auth-run",
		Events: []contract.HostEvent{{Id: "auth-event", Seq: 1, Timestamp: nowMs(), Type: "turn.failed",
			Data: jsonBytes(doc{"error": doc{"message": "expired OAuth session (invented private diagnostic)"}})}},
	}, headers[mac]); code != 200 {
		t.Fatalf("auth failure event: %d %v", code, reply)
	}
	var changed bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT FROM change WHERE kind='managed-account' AND id=$1 AND seq>$2)`, id, priorChange).Scan(&changed); err != nil || !changed {
		t.Fatalf("missing live Access change: %v %v", changed, err)
	}

	var access contract.AccessStatusReply
	e.opInto(t, "access_status", doc{}, e.ownerHeaders(), &access)
	i := slices.IndexFunc(access.Items, func(it contract.AccessItem) bool { return it.Id == "account:"+id })
	if i < 0 {
		t.Fatal("subscription missing from Access")
	}
	it := access.Items[i]
	if it.State != contract.AccessStateFailing || !strings.Contains(it.StateText, mac) || access.Counts.NeedYou == 0 ||
		it.LastCheck == nil || it.LastCheck.Ok || len(it.Hosts) != 2 ||
		deref(it.Hosts[0].Reason) != "auth-expired" || deref(it.Hosts[0].StateText) != contract.AccountAuthExpired ||
		it.Hosts[1].Readiness != "ready" {
		t.Fatalf("mixed readiness: %+v hosts=%+v", it, it.Hosts)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		if routed, err := resolveAccount(q, ptr(id), "codex", mac, testOwnerEmail, "", &dispatchContext{}); err == nil || routed != nil {
			t.Fatalf("expired binding still routes: %v %v", routed, err)
		}
		if routed, err := resolveAccount(q, ptr(id), "codex", win, testOwnerEmail, "", &dispatchContext{}); err != nil || routed == nil {
			t.Fatalf("healthy sibling blocked: %v %v", routed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAccountAuthWatchdogEligibilityAndTransientBackoff(t *testing.T) {
	at := nowMs()
	h := accountHost{ID: "windows", Eligible: true, OnboardingSupported: true, Connectivity: "online"}
	b := accountBinding{Binding: ptr("native"), HostID: &h.ID, Readiness: ptr("ready")}
	view := func(bindings ...accountBinding) contract.AccessItem {
		a := accountRec{Harness: "codex", Intake: "all"}
		for _, b := range bindings {
			a.Bindings = append(a.Bindings, jsonBytes(b))
		}
		return accessSubscription(a, contract.LimitPeriod{}, nil)
	}
	if !accountAuthDue(b, &h, at) || view(b).State != contract.AccessStateUnknown {
		t.Fatal("registry-only readiness must be unverified and eligible for its first check")
	}
	b.AuthVerifiedAt = at
	if accountAuthDue(b, &h, at) || view(b).State != contract.AccessStateWorks {
		t.Fatal("freshly verified readiness should defer another check")
	}
	at += accountAuthInterval.Milliseconds()
	if !accountAuthDue(b, &h, at) {
		t.Fatal("stale ready binding needs a check")
	}
	h.Connectivity = "offline"
	if accountAuthDue(b, &h, at) {
		t.Fatal("offline binding was eligible")
	}
	h.Connectivity = "online"
	b.Login = &contract.AccountLoginPrompt{State: "waiting", StartedAt: at}
	if accountAuthDue(b, &h, at) {
		t.Fatal("watchdog would interfere with active sign-in")
	}
	b.Login = nil
	for _, want := range []time.Duration{2 * accountAuthInterval, 4 * accountAuthInterval} {
		out := accountBindingOut{ObservedAt: at, Readiness: "unknown", LastCheck: accountLastCheck{Reason: "auth-failed"}}
		applyAccountAuthObservation(&out, &b, "codex", at)
		b.accountAuthState, b.Readiness = out.accountAuthState, &out.Readiness
		if out.AuthFailedAt != 0 || out.AuthRetryAt != at+want.Milliseconds() ||
			accountAuthDue(b, &h, out.AuthRetryAt-1) || !accountAuthDue(b, &h, out.AuthRetryAt) ||
			view(b).State != contract.AccessStateUnknown {
			t.Fatalf("transient check produced a false state or wrong backoff: %+v", out)
		}
		at = out.AuthRetryAt
	}
	old := b
	old.AuthFailedAt = at
	old.Readiness = ptr("unavailable")
	old.LastCheck = jsonBytes(accountLastCheck{Reason: "auth-expired", AuthCause: contract.AccountAuthExpired})
	if got := view(old); got.State != contract.AccessStateNeedsLogin || !strings.Contains(got.StateText, h.ID) {
		t.Fatalf("expired only host: %+v", got)
	}
	stale := accountBindingOut{ObservedAt: at + 10, Readiness: "ready", LastCheck: accountLastCheck{Reason: "auth-verified"}}
	if applyAccountAuthObservation(&stale, &old, "codex", at-1) {
		t.Fatalf("older proof was accepted over a newer failure: %+v", stale)
	}
	fresh := accountBindingOut{ObservedAt: at + 10, Readiness: "ready", LastCheck: accountLastCheck{Reason: "auth-verified"}}
	applyAccountAuthObservation(&fresh, &old, "codex", at+1)
	if fresh.AuthFailedAt != 0 || fresh.AuthRetryAt != 0 || fresh.AuthVerifiedAt != at+10 {
		t.Fatalf("newer proof did not recover the binding: %+v", fresh)
	}
}
