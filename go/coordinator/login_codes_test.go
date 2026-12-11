package main

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A submitted code crosses only the original host's poll for the exact waiting login.
// A durable SQL snapshot detects accidental writes through the ordinary operation or receipt paths.
func TestAccountLoginCodeHandoff(t *testing.T) {
	e := openTestCoordinator(t, false)
	const nativeHost = "test-coord"
	const otherHost = "other-login-host"
	const binding = "antigravity-fixture"
	const invented = "invented-one-time-code#for-fleet-459"
	owner := e.ownerHeaders()
	person := func(email string) map[string]string {
		h := e.ownerHeaders()
		h["X-Fleet-Person"] = email
		return h
	}
	var account accountRec
	e.opInto(t, "account_create", contract.AccountCreateRequest{Name: binding, Harness: "antigravity", Holder: ptr("member@trial.test")}, owner, &account)
	hostHeaders := func(host string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	}
	native, other := hostHeaders(nativeHost), hostHeaders(otherHost)
	request := contract.AccessOnboardRequest{Kind: contract.AccessOnboardKindLogin, AccountId: &account.ID, HostId: ptr(nativeHost), Binding: ptr(binding), Code: ptr(invented)}
	submit := func(headers map[string]string, want int) {
		t.Helper()
		got, reply := e.callJSON(t, "POST", "/api/ops/access_onboard", request, headers)
		if got != want || strings.Contains(string(jsonBytes(reply)), invented) {
			t.Fatalf("submission status %d, want %d, with no code in reply", got, want)
		}
	}
	submit(owner, 409)
	submit(person("agents@trial.test"), 403)
	q := &Request{app: e.app, r: httptest.NewRequest("POST", "/api/hosts/agent-tools", nil), person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + newID()}
	if _, err := e.app.runOp(q, "access_onboard", jsonBytes(request), nil); err == nil {
		t.Fatal("agent was allowed to submit a code")
	} else if status, _, _ := errorAnswer(err); status != 403 {
		t.Fatalf("agent submission status %d, want 403", status)
	}

	poll := func(host string, headers map[string]string, attempts ...contract.AccountLoginAttempt) contract.PollReply {
		t.Helper()
		status, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformWin32, ActiveAccountLogins: attempts,
		}, headers)
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); status != 200 || err != nil {
			t.Fatalf("host poll: status %d, decode %v", status, err)
		}
		return reply
	}
	poll(nativeHost, native)
	var competitor accountRec
	e.opInto(t, "account_create", contract.AccountCreateRequest{Name: "other-subscription", Harness: "antigravity"}, owner, &competitor)
	lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload,'{bindings}',$1) WHERE id=$2`,
		jsonBytes([]doc{{"hostId": nativeHost, "binding": "old-unavailable", "readiness": "unavailable"}}), account.ID)
	lifecycleSQL(t, e, `UPDATE managed_account SET project_id='hello-world', payload=jsonb_set(payload,'{bindings}',$1) WHERE id=$2`,
		jsonBytes([]doc{{"hostId": nativeHost, "binding": "private-slot", "readiness": "ready"}}), competitor.ID)
	lifecycleSQL(t, e, `INSERT INTO account_catalogue(id,host_id,harness,project_id,payload) VALUES
	 ('login-catalogue',$1,'antigravity','desiign',$2)`, nativeHost, jsonBytes(doc{"bindings": []doc{
		{"name": "private-slot", "executable": "/invented/antigravity"},
		{"name": "old-unavailable", "executable": "/invented/antigravity"},
		{"name": binding, "executable": "/invented/antigravity"},
		{"name": "second-free-slot", "executable": "/invented/antigravity"},
	}}))
	lifecycleSQL(t, e, `UPDATE host SET project_id='desiign' WHERE id=$1`, "host:"+nativeHost)
	lifecycleSQL(t, e, `UPDATE host_observation SET project_id='desiign' WHERE id=$1`, nativeHost)
	member := person("member@trial.test")
	var hostStates contract.AccountHostsReply
	e.opInto(t, "account_hosts", contract.AccountHostsRequest{AccountId: &account.ID}, member, &hostStates)
	if !slices.ContainsFunc(hostStates.Hosts, func(h contract.AccountHost) bool {
		return h.Id == nativeHost && h.Connectivity == "online" && h.OnboardingSupported && isTrue(h.FreeSlot) && deref(h.Binding) == binding
	}) {
		t.Fatalf("unsigned host did not select the free slot: %+v", hostStates.Hosts)
	}
	crossScope := contract.AccessOnboardRequest{Kind: contract.AccessOnboardKindLogin, AccountId: &account.ID,
		HostId: ptr(nativeHost), Binding: ptr("private-slot"), Start: ptr(true)}
	if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard", crossScope, member); code != 409 ||
		!strings.Contains(string(jsonBytes(reply)), "Host binding already belongs to another managed account") {
		t.Fatalf("slot held outside the subscription holder's scope must be refused: %d %v", code, reply)
	}
	start := contract.AccessOnboardRequest{Kind: contract.AccessOnboardKindLogin, AccountId: &account.ID, HostId: ptr(nativeHost), Binding: ptr(binding), Start: ptr(true)}
	var started contract.AccessOnboardReply
	e.opInto(t, "access_onboard", start, owner, &started)
	if !isTrue(started.Started) {
		t.Fatal("discovered free slot did not start")
	}
	otherSlot := start
	otherSlot.Binding = ptr("second-free-slot")
	expectCompetingLogin := func() {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard", otherSlot, owner)
		if code != 409 || !strings.Contains(string(jsonBytes(reply)), "Another sign-in is already in progress") {
			t.Fatalf("a competing start should leave the earlier login intact: %d %v", code, reply)
		}
	}
	expectCompetingLogin() // the earlier login reserves the host before its first receipt
	taken := start
	taken.AccountId = &competitor.ID
	expectTaken := func() {
		t.Helper()
		status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", taken, owner)
		if status != 409 {
			t.Fatalf("slot claimed by another account returned %d, want 409", status)
		}
	}
	expectTaken() // the first inspection is queued and has not yet produced a binding
	initial := poll(nativeHost, native)
	if len(initial.Commands) != 1 || initial.Commands[0].AccountInspect == nil {
		t.Fatal("fixture login command missing")
	}
	command := initial.Commands[0].AccountInspect.Id
	execution := initial.Commands[0].AccountInspect.ExecutionId
	prompt := contract.AccountLoginPrompt{State: "waiting", NeedsCode: ptr(true), StartedAt: nowMs(),
		Url: ptr("https://provider.example.invalid/login?redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback")}
	attempt := contract.AccountLoginAttempt{AccountId: account.ID, Binding: binding, StartedAt: prompt.StartedAt}
	report := func(prompt contract.AccountLoginPrompt, readiness string) {
		t.Helper()
		status, body := e.callJSON(t, "POST", contract.RouteAccountsReport.Path, contract.AccountReceipt{
			HostId: nativeHost, CommandId: command, ExecutionId: execution,
			AccountObservation: &contract.AccountObservation{AccountId: account.ID, Binding: binding, Platform: contract.PlatformWin32,
				Quota: "unknown", Readiness: readiness, Reason: "login-started", Login: &prompt},
		}, native)
		if status != 200 || strings.Contains(string(jsonBytes(body)), invented) {
			t.Fatalf("login receipt status %d, want 200 and no code", status)
		}
	}
	report(prompt, "unknown")
	expectCompetingLogin()
	e.opInto(t, "account_hosts", contract.AccountHostsRequest{AccountId: &account.ID}, owner, &hostStates)
	if !slices.ContainsFunc(hostStates.Hosts, func(h contract.AccountHost) bool {
		return h.Id == nativeHost && deref(h.Binding) == binding && h.Reason == "Sign-in is already in progress on "+nativeHost
	}) {
		t.Fatalf("waiting sign-in must not offer another binding: %+v", hostStates.Hosts)
	}
	expectTaken() // the host has now reported the binding
	var access contract.AccessStatusReply
	e.opInto(t, "access_status", contract.AccessStatusRequest{}, owner, &access)
	seen := false
	for _, i := range access.Items {
		for _, h := range i.Hosts {
			if i.Id == "account:"+account.ID && h.HostId == nativeHost && h.Login != nil && h.Login.NeedsCode != nil && *h.Login.NeedsCode {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatal("waiting prompt missing from access_status")
	}
	request.StartedAt = ptr(prompt.StartedAt - 1)
	submit(owner, 409)
	request.StartedAt = &prompt.StartedAt
	wrong := attempt
	wrong.StartedAt--
	poll(nativeHost, native, wrong)
	submit(owner, 409)
	poll(nativeHost, native, attempt)
	submit(person("agents@trial.test"), 403)
	submit(person("member@trial.test"), 200)
	submit(owner, 409)
	if len(poll(otherHost, other, attempt).AccountLoginCodes) != 0 {
		t.Fatal("another host picked up the code")
	}
	got := poll(nativeHost, native, attempt).AccountLoginCodes
	if len(got) != 1 || got[0].Attempt != attempt || got[0].Code != invented {
		t.Fatal("the live host did not pick up its code")
	}
	// The executor did not apply its previous reply and still reports the attempt.
	// Neither of these legacy polls supplies an accountLoginPoll sequence.
	if len(poll(nativeHost, native, attempt).AccountLoginCodes) != 0 {
		t.Fatal("a lost reply replayed the code")
	}
	key := loginBindingKey{nativeHost, account.ID, binding}
	if !e.app.loginDeliveryLost(key, attempt.StartedAt) {
		t.Fatal("legacy poll did not report the lost reply")
	}
	if err := e.app.reserveLoginRetry(key, attempt.StartedAt); err != nil {
		t.Fatalf("an undelivered legacy code still blocked retry: %v", err)
	}
	submit(owner, 409)
	report(contract.AccountLoginPrompt{State: "signed-in", StartedAt: prompt.StartedAt}, "ready")
	report(prompt, "unknown") // a delayed waiting receipt cannot reopen the signed-in attempt
	submit(owner, 409)

	for _, table := range []string{"managed_account", "account_check", "execution", "event", "command", "audit_log"} {
		var saved bool
		query := "SELECT EXISTS(SELECT FROM " + table + " AS r WHERE strpos(row_to_json(r)::text, $1) > 0)"
		if err := e.ownerStore.pool.QueryRow(e.ctx, query, invented).Scan(&saved); err != nil || saved {
			t.Fatalf("authorization code retention check for %s: saved %t, error %v", table, saved, err)
		}
	}
}

func TestAccountLoginCodeExpired(t *testing.T) {
	a := &App{}
	key := loginBindingKey{"windows", "fixture", "claude"}
	a.observeLoginPrompt(key, key.host, contract.AccountLoginPrompt{
		StartedAt: time.Now().Add(-contract.AccountLoginWindow - time.Second).UnixMilli(),
		State:     "waiting", NeedsCode: ptr(true),
	})
	if err := a.submitLoginCode(key, nil, "invented-expired-code"); err == nil {
		t.Fatal("expired login was allowed to receive a code")
	}
}
