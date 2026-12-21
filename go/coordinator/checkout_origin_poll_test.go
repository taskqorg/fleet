package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

func pollCheckoutOriginStarts(t *testing.T, f *hostFaultFixture, host string, capable bool) map[string]*contract.StartCommand {
	t.Helper()
	caps := []string{string(contract.CapabilityStartAccessV1), "codex"}
	if capable {
		caps = append(caps, string(contract.CapabilityCheckoutOriginV1))
	}
	status, body := f.e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms",
		contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Capabilities: caps, Load: testPlacementLoad()},
		f.headers[host])
	if status != 200 {
		t.Fatalf("poll: HTTP %d %v", status, body)
	}
	var reply contract.PollReply
	if err := json.Unmarshal(jsonBytes(body), &reply); err != nil {
		t.Fatal(err)
	}
	starts := make(map[string]*contract.StartCommand)
	for _, command := range reply.Commands {
		if command.Start != nil {
			starts[command.Start.Id] = command.Start
		}
	}
	return starts
}

func TestCheckoutOriginPollRequiresCurrentCapability(t *testing.T) {
	const host = "checkout-origin-fixture"
	f := newHostFaultFixture(t, host)
	markedRun, legacyRun := f.run("checkout-origin-marked"), f.run("checkout-origin-legacy")
	f.dispatch()
	markedID, legacyID := f.startCommand(markedRun), f.startCommand(legacyRun)
	// The compatibility coordinator never emits this flag. Simulate a pending command persisted before rollback.
	lifecycleSQL(t, f.e, `UPDATE command SET payload = jsonb_set(payload, '{payload,verifyCheckoutOrigin}', 'true'::jsonb)
		WHERE id = $1`, markedID)
	old := pollCheckoutOriginStarts(t, f, host, false)
	if old[markedID] != nil || old[legacyID] == nil || old[legacyID].Payload == nil ||
		old[legacyID].Payload.VerifyCheckoutOrigin != nil {
		t.Fatal("old executor must receive only the ordinary legacy start")
	}
	var handedOut, started bool
	var waitDetail string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT c.handed_out, e.started_at IS NOT NULL,
		coalesce(e.data->>'waitDetail','') FROM command c JOIN execution e ON e.id = c.execution_id
		WHERE c.id = $1`, markedID).Scan(&handedOut, &started, &waitDetail); err != nil {
		t.Fatal(err)
	}
	if handedOut || started || !strings.Contains(waitDetail, string(contract.CapabilityCheckoutOriginV1)) {
		t.Fatalf("old executor changed the marked start: handout=%t started=%t wait=%q", handedOut, started, waitDetail)
	}
	current := pollCheckoutOriginStarts(t, f, host, true)[markedID]
	if current == nil || current.Payload == nil || !isTrue(current.Payload.VerifyCheckoutOrigin) {
		t.Fatal("capable executor did not receive the original marked command")
	}
	if pollCheckoutOriginStarts(t, f, host, false)[markedID] != nil {
		t.Fatal("executor that no longer advertises the capability received a marked redelivery")
	}
}

// If an old marked command's project revision is stale, the coordinator retires it without preparing a replacement that
// loses the checkout-origin requirement. A project without exactly one repository to verify waits for one.
func TestCheckoutOriginRequeuePreservesVerification(t *testing.T) {
	const host = "checkout-origin-requeue"
	f := newHostFaultFixture(t, host)
	run := placedRun(t, f, "checkout-origin-stale")
	old := f.startCommand(run)
	lifecycleSQL(t, f.e, `UPDATE command SET payload = jsonb_set(payload, '{payload,verifyCheckoutOrigin}', 'true'::jsonb)
		WHERE id = $1`, old)
	changeProject(t, f.e, fleetReviewProject, "checkout-origin-project-changed", bumpBudget("checkout origin"))
	for _, command := range pollCheckoutOriginStarts(t, f, host, true) {
		if command.ExecutionId == run {
			t.Fatal("stale marked start was handed out")
		}
	}
	f.dispatch()
	var marked, handedOut, started bool
	var state, currentHost, oldStatus, waitDetail string
	var commands int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT
		coalesce(e.data#>'{dispatch,verifyCheckoutOrigin}' = 'true'::jsonb, false),
		c.handed_out,e.started_at IS NOT NULL,e.state::text,coalesce(e.host_id,''),c.status::text,
		coalesce(e.data->>'waitDetail',''),
		(SELECT count(*) FROM command WHERE execution_id=e.id AND kind='start')
		FROM execution e JOIN command c ON c.execution_id=e.id WHERE c.id=$1`, old).Scan(
		&marked, &handedOut, &started, &state, &currentHost, &oldStatus, &waitDetail, &commands); err != nil {
		t.Fatal(err)
	}
	if !marked || handedOut || started || state != "preparing" || currentHost != "" || oldStatus != "stopped" ||
		!strings.Contains(waitDetail, checkoutOriginRepositoryWait) || commands != 1 {
		t.Fatalf("marked start was not preserved while waiting: mark=%t handed=%t started=%t state=%q host=%q old=%q wait=%q commands=%d",
			marked, handedOut, started, state, currentHost, oldStatus, waitDetail, commands)
	}
}

// A marked command already delivered just before rollback keeps its requirement after an executor checkout fault.
func TestCheckoutOriginHostFaultRequeuesMarkedTask(t *testing.T) {
	const host = "checkout-origin-host-fault"
	f := newHostFaultFixture(t, host)
	task, run := f.taskRun("checkout-origin-fault")
	f.dispatch()
	command := f.startCommand(run)
	lifecycleSQL(t, f.e, `UPDATE command SET payload = jsonb_set(payload, '{payload,verifyCheckoutOrigin}', 'true'::jsonb)
		WHERE id = $1`, command)
	if got := pollCheckoutOriginStarts(t, f, host, true)[command]; got == nil || got.Payload == nil || !isTrue(got.Payload.VerifyCheckoutOrigin) {
		t.Fatal("capable executor did not receive the marked command")
	}
	event := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
		Id: command + "-1", Seq: 1, Type: string(contract.FleetEventTypePreparationFailed), Timestamp: nowMs(),
		Data: jsonBytes(contract.PreparationFailed{Reason: "readiness-check-failed: checkout: checkout origin does not match requested repository"}),
	}}}
	if status, body := f.e.callJSON(t, "POST", contract.RouteEvents.Path, event, f.headers[host]); status != 200 {
		t.Fatalf("preparation event: HTTP %d %v", status, body)
	}
	f.mustReceipt(host, run, "failed", "")
	f.dispatch()
	var marked, started bool
	var state, currentHost, waitDetail string
	var counted, pending int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT
		coalesce(e.data#>'{dispatch,verifyCheckoutOrigin}' = 'true'::jsonb, false),
		e.started_at IS NOT NULL,e.state::text,coalesce(e.host_id,''),coalesce(e.data->>'waitDetail',''),
		(SELECT count(*) FROM execution WHERE task_id=$2 AND kind='agent_run' AND task_primary_attempt(execution)),
		(SELECT count(*) FROM command WHERE execution_id=e.id AND kind='start' AND status='pending')
		FROM execution e WHERE e.id = $1`, run, task.Id).Scan(
		&marked, &started, &state, &currentHost, &waitDetail, &counted, &pending); err != nil {
		t.Fatal(err)
	}
	if !marked || started || state != "preparing" || currentHost != "" ||
		!strings.Contains(waitDetail, checkoutOriginRepositoryWait) || counted != 1 || pending != 0 || f.attempts(run) != 1 {
		t.Fatalf("marked checkout fault lost its requirement: mark=%t started=%t state=%q host=%q wait=%q counted=%d pending=%d attempts=%d",
			marked, started, state, currentHost, waitDetail, counted, pending, f.attempts(run))
	}
}
