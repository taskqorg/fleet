package main

import (
	"encoding/json"
	"slices"
	"testing"

	"fleet/contract"
)

func TestAccountSignInPreparesProtectedHome(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		win      = "windows"
		excluded = "excluded-host"
		binding  = "fleet-secondary-windows"
	)
	owner := e.ownerHeaders()
	var account, other accountRec
	e.opInto(t, "account_create", contract.AccountCreateRequest{Name: "fleet-secondary", Harness: "codex", Holder: ptr("member@trial.test")}, owner, &account)
	e.opInto(t, "account_create", contract.AccountCreateRequest{Name: "different-subscription", Harness: "codex"}, owner, &other)
	headers := map[string]map[string]string{}
	poll := func(host string) contract.PollReply {
		t.Helper()
		status, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformWin32, Capabilities: []string{string(contract.CapabilityCodexHomeProvisionV1)},
		}, headers[host])
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); status != 200 || err != nil {
			t.Fatalf("poll %s: HTTP %d, %v", host, status, err)
		}
		return reply
	}
	for _, host := range []string{win, excluded} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		poll(host)
	}
	lifecycleSQL(t, e, `UPDATE host SET payload=jsonb_set(payload,'{harnesses}','{"codex":{"allowed":false}}') WHERE id=$1`, "host:"+excluded)
	lifecycleSQL(t, e, `UPDATE host SET project_id='desiign' WHERE id=$1`, "host:"+win)
	lifecycleSQL(t, e, `UPDATE host_observation SET project_id='desiign' WHERE id=$1`, win)
	lifecycleSQL(t, e, `UPDATE managed_account SET project_id='desiign' WHERE id=$1`, account.ID)
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	var hosts contract.AccountHostsReply
	e.opInto(t, "account_hosts", contract.AccountHostsRequest{AccountId: &account.ID}, member, &hosts)
	if !slices.ContainsFunc(hosts.Hosts, func(h contract.AccountHost) bool {
		return h.Id == win && isTrue(h.CanPrepare) && !isTrue(h.FreeSlot) && h.Binding == nil
	}) {
		t.Fatalf("Windows should offer home preparation: %+v", hosts.Hosts)
	}
	req := contract.AccessOnboardRequest{Kind: contract.AccessOnboardKindLogin, AccountId: &account.ID, Start: ptr(true), HostId: ptr(excluded)}
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", req, owner); status != 403 || len(poll(excluded).Commands) != 0 {
		t.Fatalf("excluded host should receive no command: HTTP %d", status)
	}
	req.HostId = ptr(win)
	var first, repeated contract.AccessOnboardReply
	e.opInto(t, "access_onboard", req, member, &first)
	e.opInto(t, "access_onboard", req, member, &repeated)
	if deref(first.Binding) != binding || first.ExecutionId == nil || !sameText(first.ExecutionId, repeated.ExecutionId) {
		t.Fatalf("repeated starts should identify one job: %+v, %+v", first, repeated)
	}
	var job contract.ExecutionStatusReply
	e.opInto(t, "execution_status", contract.ExecutionStatusRequest{ExecutionId: *first.ExecutionId}, member, &job)
	var discovery contract.AccountDiscoverReply
	e.opInto(t, "account_discover", contract.AccountDiscoverRequest{AccountId: account.ID, HostId: ptr(win)}, owner, &discovery)
	var cmd, catalogue *contract.AccountInspectCommand
	for _, command := range poll(win).Commands {
		if c := command.AccountInspect; c != nil && c.ExecutionId == *first.ExecutionId {
			cmd = c
		} else if c != nil && c.ExecutionId == discovery.ExecutionId {
			catalogue = c
		}
	}
	if cmd == nil || catalogue == nil || deref(cmd.Payload.Mode) != contract.AccountProvisionLoginMode || deref(cmd.Payload.Binding) != binding {
		t.Fatalf("unexpected Windows preparation or discovery: %+v, %+v", cmd, catalogue)
	}
	receipt := contract.AccountReceipt{HostId: win, CommandId: cmd.Id, ExecutionId: cmd.ExecutionId}
	report := func(r contract.AccountReceipt, want int) {
		t.Helper()
		if status, body := e.callJSON(t, "POST", contract.RouteAccountsReport.Path, r, headers[win]); status != want {
			t.Fatalf("account receipt: HTTP %d, want %d, %v", status, want, body)
		}
	}
	prompt := receipt
	prompt.AccountObservation = &contract.AccountObservation{AccountId: account.ID, Binding: binding,
		Platform: contract.PlatformWin32, Quota: "unknown", Readiness: "unknown", Reason: "login-started",
		Roots: &contract.AccountRoots{Home: ptr("/invented/home"), NativeHome: ptr("/invented/codex"), Executable: ptr("/mnt/c/invented/codex")},
		Login: &contract.AccountLoginPrompt{State: "waiting", StartedAt: nowMs(), NeedsCode: ptr(true), Url: ptr("https://provider.example.invalid/login")}}
	report(prompt, 409)
	receipt.AccountCatalogue = &contract.AccountCatalogue{AccountId: account.ID, Binding: ptr(binding), Bindings: []contract.AccountBinding{{
		Name: binding, OwnerAccountId: &account.ID, Executable: "/mnt/c/invented/codex",
		Environment: contract.AccountEnvironment{HOME: ptr("/invented/home"), CODEXHOME: ptr("/invented/codex")},
	}}}
	report(receipt, 200)
	report(receipt, 200)
	// An ordinary snapshot captured before provisioning arrives after the new binding was acknowledged.
	report(contract.AccountReceipt{
		HostId: win, CommandId: catalogue.Id, ExecutionId: catalogue.ExecutionId,
		AccountCatalogue: &contract.AccountCatalogue{AccountId: account.ID, Bindings: []contract.AccountBinding{
			{Name: "free-slot", Executable: "/mnt/c/invented/codex"},
		}},
	}, 200)

	collision := req
	collision.AccountId, collision.Binding = &other.ID, ptr(binding)
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", collision, owner); status != 409 {
		t.Fatalf("another subscription could start a reserved binding: HTTP %d", status)
	}
	report(prompt, 200)
	var access contract.AccessStatusReply
	e.opInto(t, "access_status", contract.AccessStatusRequest{}, member, &access)
	if !slices.ContainsFunc(access.Items, func(item contract.AccessItem) bool {
		return item.Id == "account:"+account.ID && slices.ContainsFunc(item.Hosts, func(h contract.AccessHost) bool {
			return h.HostId == win && h.Binding == binding && h.Login != nil && sameText(h.Login.Url, prompt.AccountObservation.Login.Url)
		})
	}) {
		t.Fatal("provider prompt missing after delayed discovery")
	}

	startedAt := prompt.AccountObservation.Login.StartedAt
	key := loginBindingKey{win, account.ID, binding}
	submit := contract.AccessOnboardRequest{Kind: req.Kind, AccountId: req.AccountId, HostId: req.HostId,
		Binding: ptr(binding), StartedAt: &startedAt, Code: ptr("invented-one-time-code")}
	req.StartedAt = &startedAt
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", submit, member); status != 200 {
		t.Fatalf("expected to submit the first code: HTTP %d", status)
	}
	expectInProgress := func(request contract.AccessOnboardRequest) {
		t.Helper()
		if status, body := e.callJSON(t, "POST", "/api/ops/access_onboard", request, member); status != 409 || body["reason"] != "login-code-in-progress" {
			t.Fatalf("must keep the existing code and provider process: HTTP %d", status)
		}
	}
	expectInProgress(submit)
	expectInProgress(req)
	explicit := req
	explicit.Binding = ptr(binding)
	expectInProgress(explicit)
	if pickedUp := e.app.takeLoginCodes(win, 11, []contract.AccountLoginAttempt{key.attempt(startedAt)}); len(pickedUp) != 1 || pickedUp[0].Code != *submit.Code {
		t.Fatal("a conflicting start discarded the submitted code")
	}
	expectInProgress(submit)
	expectInProgress(req)

	active := []contract.AccountLoginAttempt{key.attempt(startedAt)}
	e.app.observeLoginPoll(win, 10, active)
	expectInProgress(req) // A delayed earlier poll cannot disprove the offer.
	e.app.observeLoginPoll(win, 12, active)
	if len(e.app.takeLoginCodes(win, 12, active)) != 0 || !e.app.loginDeliveryLost(key, startedAt) {
		t.Fatal("a lost poll reply must require a fresh sign-in, with no replay of its code")
	}
	e.opInto(t, "access_status", contract.AccessStatusRequest{}, member, &access)
	if !slices.ContainsFunc(access.Items, func(item contract.AccessItem) bool {
		return item.Id == "account:"+account.ID && slices.ContainsFunc(item.Hosts, func(h contract.AccessHost) bool {
			return h.HostId == win && h.Binding == binding && h.Login != nil && h.Login.State == "failed"
		})
	}) {
		t.Fatal("Access must offer retry after confirmed loss")
	}

	if status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", submit, member); status != 409 {
		t.Fatalf("missing handoff returned HTTP %d, want 409", status)
	}
	e.opInto(t, "access_onboard", req, member, &first)
	e.opInto(t, "access_onboard", req, member, &repeated)
	if first.ExecutionId == nil || *first.ExecutionId == cmd.ExecutionId || !sameText(first.ExecutionId, repeated.ExecutionId) {
		t.Fatalf("stale prompt should be replaced once: %+v, %+v", first, repeated)
	}

	// A replayed old prompt cannot reopen code intake during the replacement.
	report(prompt, 200)
	if status, body := e.callJSON(t, "POST", "/api/ops/access_onboard", submit, member); status != 409 || body["reason"] != nil {
		t.Fatalf("old code intake reopened during replacement: HTTP %d", status)
	}

	// Two starts on an ordinary free binding share the same command before the provider prompt arrives.
	free := contract.AccessOnboardRequest{Kind: req.Kind, AccountId: &other.ID, HostId: req.HostId, Start: ptr(true)}
	e.opInto(t, "access_onboard", free, owner, &first)
	e.opInto(t, "access_onboard", free, owner, &repeated)
	if deref(first.Binding) != "free-slot" || first.ExecutionId == nil || !sameText(first.ExecutionId, repeated.ExecutionId) {
		t.Fatalf("free slot should share one login: %+v, %+v", first, repeated)
	}

	prompt.AccountObservation.Login.State = "failed"
	report(prompt, 200)
	req.StartedAt = nil
	e.opInto(t, "access_onboard", req, member, &first)
	if deref(first.Binding) != binding || first.ExecutionId == nil || *first.ExecutionId == cmd.ExecutionId {
		t.Fatalf("failed binding should allow another sign-in: %+v", first)
	}
}
