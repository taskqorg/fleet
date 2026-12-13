package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Runs on derives availability for the selected account, even on a host bound to a different account.
func TestAccountHostsPerAccountState(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id, failed, excluded, windows = "fixture-subscription", "test-coord", "fixture-disallowed", "windows"
	e.registerHost(t, excluded)
	e.registerHost(t, windows)
	lifecycleSQL(t, e, `UPDATE host SET payload=jsonb_set(payload,'{harnesses}','{"codex":{"allowed":false}}') WHERE id=$1`, "host:"+excluded)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
	 ($1,$1,'codex',$2,'all',$3), ('fixture-other','fixture-other','codex',$2,'all',$4)`, id, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{
			{"hostId": failed, "binding": "expired", "readiness": "ready", "authFailedAt": nowMs()},
			{"hostId": excluded, "binding": "disallowed", "readiness": "ready", "authVerifiedAt": nowMs()},
		}}), jsonBytes(doc{"bindings": []doc{{"hostId": windows, "binding": "taken", "readiness": "unknown",
			"lastCheck": doc{"reason": "auth-failed"}}}}))
	lifecycleSQL(t, e, `INSERT INTO account_catalogue(id,host_id,harness,payload) VALUES ('windows-catalogue',$1,'codex',$2)`,
		windows, jsonBytes(doc{"bindings": []doc{
			{"name": "taken", "executable": "/invented/codex"},
			{"name": "free", "executable": "/invented/codex"},
		}}))
	read := func(request contract.AccountHostsRequest) map[string]contract.AccountHost {
		t.Helper()
		var reply contract.AccountHostsReply
		e.opInto(t, "account_hosts", request, e.ownerHeaders(), &reply)
		got := map[string]contract.AccountHost{}
		for _, h := range reply.Hosts {
			got[h.Id] = h
		}
		if len(got) != 3 {
			t.Fatalf("expected three login hosts: %+v", got)
		}
		return got
	}
	request := contract.AccountHostsRequest{AccountId: ptr(id), Harness: ptr("claude")}
	got := read(request)
	if h := got[windows]; deref(h.State) != "not-signed-in" || !isTrue(h.FreeSlot) || deref(h.Binding) != "free" || deref(h.Readiness) != "unknown" {
		t.Fatalf("free Windows slot: %+v", h)
	}
	if h := got[excluded]; h.Eligible || deref(h.State) != "excluded" || deref(h.Binding) != "disallowed" {
		t.Fatalf("excluded host: %+v", h)
	}
	if h := got[failed]; deref(h.State) != "failed" || deref(h.Readiness) != "unavailable" || h.Reason != "Authorization expired" {
		t.Fatalf("expired binding: %+v", h)
	}
	lifecycleSQL(t, e, `UPDATE account_catalogue SET payload=jsonb_set(payload,'{bindings}',(payload->'bindings')-1) WHERE id='windows-catalogue'`)
	if h := read(request)[windows]; isTrue(h.FreeSlot) || h.Binding != nil || h.Reason != "No free login slot on windows yet" {
		t.Fatalf("owned Windows slot must not be offered: %+v", h)
	}
	var access contract.AccessStatusReply
	e.opInto(t, "access_status", doc{}, e.ownerHeaders(), &access)
	rows := map[string][]contract.AccessHost{}
	for _, item := range access.Items {
		rows[item.Id] = item.Hosts
	}
	if !slices.ContainsFunc(rows["account:"+id], func(h contract.AccessHost) bool {
		return h.HostId == windows && h.Binding == "" && h.Readiness == "unknown" && deref(h.Reason) == "login-absent"
	}) {
		t.Fatalf("Access must include unbound eligible Windows: %+v", rows["account:"+id])
	}
	other := rows["account:fixture-other"]
	if slices.ContainsFunc(other, func(h contract.AccessHost) bool { return h.HostId == excluded }) {
		t.Fatalf("Access must omit disallowed unbound hosts: %+v", other)
	}
	if !slices.ContainsFunc(other, func(h contract.AccessHost) bool {
		return h.HostId == windows && h.Binding == "taken" && deref(h.Reason) == "auth-failed"
	}) {
		t.Fatalf("Access must retain the Windows failure and its binding: %+v", other)
	}
	lifecycleSQL(t, e, `UPDATE managed_account SET project_id='desiign' WHERE id=$1`, id)
	lifecycleSQL(t, e, `UPDATE host SET project_id='desiign' WHERE id=$1`, "host:"+windows)
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	code, body := e.callJSON(t, "POST", "/api/ops/account_hosts", request, member)
	if code != 200 {
		t.Fatalf("a person who can read the account could not read its hosts: %d", code)
	}
	type wireHost struct {
		ID      string          `json:"id"`
		Binding json.RawMessage `json:"binding"`
	}
	var wire struct {
		Hosts []wireHost `json:"hosts"`
	}
	if err := json.Unmarshal(jsonBytes(body), &wire); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(wire.Hosts, func(h wireHost) bool {
		return h.ID == windows && string(h.Binding) == "null"
	}) {
		t.Fatalf("missing explicit null on an account host without a binding: %+v", body)
	}
	if h := read(contract.AccountHostsRequest{})[windows]; h.State != nil || h.FreeSlot != nil || h.Binding != nil {
		t.Fatalf("host-only discovery should preserve its shape: %+v", h)
	}
}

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
		if routed, err := resolveAccount(q, id, "codex", mac, testOwnerEmail, &dispatchContext{}); err == nil || routed != nil {
			t.Fatalf("expired binding still routes: %v %v", routed, err)
		}
		if routed, err := resolveAccount(q, id, "codex", win, testOwnerEmail, &dispatchContext{}); err != nil || routed == nil {
			t.Fatalf("healthy sibling blocked: %v %v", routed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-981 F3: a delayed subscription-ended report must preserve a sibling login's newer successful use.
func TestAccountAuthUseKeepsNewerVerification(t *testing.T) {
	b := accountBinding{HostID: ptr("host"), Binding: ptr("invented-login"), Readiness: ptr("ready"),
		accountAuthState: accountAuthState{AuthVerifiedAt: 200},
		raw:              jsonBytes(doc{"hostId": "host", "binding": "invented-login", "readiness": "ready", "authVerifiedAt": 200})}
	if patch, err := accountAuthUsePatch(b, 100, 300, contract.AccountSubscriptionEnded); err != nil || patch != nil {
		t.Fatalf("late subscription report overwrote newer verification: %s (%v)", patch, err)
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

// Requirement: the harness's own message on protocol.failed (detail) is display only. It is stored on the run's problem,
// redacted again, and never classified: a resume error that quotes a missing model or an expired login does not mark
// the model rejected or the sign-in failed. The same words in a turn failure still do (control).
// Risk: a Codex resume error text kept for diagnosis (PR #1833) marked a working binding rejected or signed out and
// routed every run away from it.
func TestProtocolFailureDetailIsNotClassified(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id, mac, model = "detail-subscription", "owner-mac", "gpt-test"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, mac)}
	at := nowMs() - time.Minute.Milliseconds()
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ($1,$1,'codex',$2,'all',$3)`, id, testOwnerEmail, jsonBytes(doc{"bindings": []doc{
		{"hostId": mac, "binding": "mac-native", "readiness": "ready", "authVerifiedAt": at, "authCheckedAt": at},
	}}))
	for _, run := range []string{"detail-run", "control-run"} {
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,model,started_at)
		  VALUES ($1,'agent_run','running',$2,$3,$4,now())`, run, id, mac, model)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,payload)
		  VALUES ($1,$2,$3,'start','started','{"payload":{"account":"mac-native"}}')`, run+"-command", run, mac)
	}
	const words = "model_not_found: The model `gpt-test` does not exist; expired OAuth session"
	post := func(run, typ string, data doc) {
		t.Helper()
		if code, reply := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{HostId: mac, ExecutionId: run,
			Events: []contract.HostEvent{{Id: run + "-event", Seq: 1, Timestamp: nowMs(), Type: typ, Data: jsonBytes(data)}},
		}, headers); code != 200 {
			t.Fatalf("%s event: %d %v", run, code, reply)
		}
	}
	marked := func() (rejected, signedOut bool) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT b ? 'rejectedModels', coalesce((b->>'authFailedAt')::bigint,0) > 0
		 FROM managed_account, jsonb_array_elements(payload->'bindings') b WHERE id=$1`, id).Scan(&rejected, &signedOut); err != nil {
			t.Fatal(err)
		}
		return rejected, signedOut
	}
	post("detail-run", "protocol.failed", doc{"error": "native resume failed before the turn started",
		"reason": "thread/resume rejected by Codex (RPC -32603)", "resumeRejected": true, "detail": words + " token=abc123secret"})
	if rejected, signedOut := marked(); rejected || signedOut {
		t.Fatalf("display detail classified: model rejected=%t, sign-in failed=%t", rejected, signedOut)
	}
	var problem string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT problem FROM execution WHERE id='detail-run'`).Scan(&problem); err != nil ||
		problem != "harness protocol failed: thread/resume rejected by Codex (RPC -32603): "+words+" [redacted]" {
		t.Fatalf("stored problem = %q, %v", problem, err)
	}
	post("control-run", "turn.failed", doc{"error": doc{"message": words}})
	if rejected, signedOut := marked(); !rejected || !signedOut {
		t.Fatalf("control turn failure not classified: model rejected=%t, sign-in failed=%t", rejected, signedOut)
	}
}
