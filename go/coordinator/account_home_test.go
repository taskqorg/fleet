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
	commands := poll(win).Commands
	if len(commands) != 1 || commands[0].AccountInspect == nil {
		t.Fatalf("expected one Windows inspection: %+v", commands)
	}
	cmd := commands[0].AccountInspect
	if deref(cmd.Payload.Mode) != contract.AccountProvisionLoginMode || deref(cmd.Payload.Binding) != binding {
		t.Fatalf("unexpected preparation: %+v", cmd.Payload)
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
		Login: &contract.AccountLoginPrompt{State: "waiting", StartedAt: nowMs(), NeedsCode: ptr(true), Url: ptr("https://provider.example.invalid/login")}}
	report(prompt, 409)
	receipt.AccountCatalogue = &contract.AccountCatalogue{AccountId: account.ID, Binding: ptr(binding), Bindings: []contract.AccountBinding{{
		Name: binding, OwnerAccountId: &account.ID, Executable: "/mnt/c/invented/codex",
		Environment: contract.AccountEnvironment{HOME: ptr("/invented/home"), CODEXHOME: ptr("/invented/codex")},
	}}}
	report(receipt, 200)
	report(receipt, 200)
	collision := req
	collision.AccountId, collision.Binding = &other.ID, ptr(binding)
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_onboard", collision, owner); status != 409 {
		t.Fatalf("another subscription could start a reserved binding: HTTP %d", status)
	}
	report(prompt, 200)
	var access contract.AccessStatusReply
	e.opInto(t, "access_status", contract.AccessStatusRequest{}, member, &access)
	for _, item := range access.Items {
		if item.Id == "account:"+account.ID && slices.ContainsFunc(item.Hosts, func(h contract.AccessHost) bool {
			return h.HostId == win && h.Binding == binding && h.Login != nil && sameText(h.Login.Url, prompt.AccountObservation.Login.Url)
		}) {
			return
		}
	}
	t.Fatal("provider prompt missing for the prepared Windows binding")
}
