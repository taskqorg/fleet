package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The legacy Receipt from before nativeSpawn was added used strict host-body decoding.
type legacySpawnReceipt struct {
	Artifacts       []string               `json:"artifacts,omitempty"`
	CommandId       string                 `json:"commandId"`
	Error           *string                `json:"error,omitempty"`
	ExecutionId     string                 `json:"executionId"`
	HostId          string                 `json:"hostId"`
	NativeSessionId *string                `json:"nativeSessionId,omitempty"`
	Status          contract.ReceiptStatus `json:"status"`
}

func (r *legacySpawnReceipt) Validate() error {
	return (&contract.Receipt{Status: r.Status}).Validate()
}

func TestNativeSpawnLegacyDecoderRefusal(t *testing.T) {
	receipt := contract.Receipt{HostId: "fixture", CommandId: "cmd", ExecutionId: "run", Status: contract.ReceiptStatusFailed,
		NativeSpawn: &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn, Errno: ptr(contract.NativeSpawnErrnoE2BIG)}}
	_, err := decodeValid[legacySpawnReceipt](jsonBytes(receipt), true)
	if err == nil {
		t.Fatal("legacy decoder accepted the extra field")
	}
	code, msg, _ := errorAnswer(err)
	if code != 400 || msg != "Invalid body" {
		t.Fatalf("legacy decoder refusal = %d %q", code, msg)
	}
	receipt.NativeSpawn = nil
	got, err := decodeValid[legacySpawnReceipt](jsonBytes(receipt), true)
	if err != nil || got.CommandId != receipt.CommandId || got.Status != receipt.Status {
		t.Fatalf("legacy lifecycle receipt = %+v, %v", got, err)
	}
}

// Exercise real trigger submission, dispatch, receipt settlement and pending-message promotion.
func TestNativeSpawnShadowSettlement(t *testing.T) {
	e := openTestCoordinator(t, false)
	const primary, alternate, sid = "primary-fixture", "alternate-fixture", "shadow-session"
	e.app.hostID = primary
	headers := map[string]map[string]string{}
	for _, host := range []string{primary, alternate} {
		headers[host] = map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path,
			contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{"codex"}}, headers[host])
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
	}
	lifecycleSQL(t, e, `INSERT INTO session (id,directed_by) VALUES ($1,$2)`, sid, testOwnerEmail)
	trigger := db.Trigger{ID: "fixture-trigger", Name: "Checks", Text: "fixture"}
	fire := func(sessionID, slot string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{"session:" + sessionID}, func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			_, err := triggerSendOne(q, trigger, triggerTarget{sessionID: sessionID}, slot, nil, "", time.Now(), false)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := func(slot, host string) contract.Receipt {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		b := contract.Receipt{HostId: host}
		var placed string
		var observed bool
		var starts int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.execution_id, c.id, c.host_id,
			(c.payload->'payload'->>'observeNativeSpawn')::boolean, count(*) OVER ()
			FROM message m JOIN command c ON c.execution_id=m.execution_id AND c.kind='start'
			WHERE m.request_id=$1 AND m.payload->>'triggerId'=$2`, "trigger:"+trigger.ID+":"+slot, trigger.ID).
			Scan(&b.ExecutionId, &b.CommandId, &placed, &observed, &starts); err != nil {
			t.Fatal(err)
		}
		if placed != host || !observed || starts != 1 {
			t.Fatalf("slot %s placed on %s with observation %t and %d starts, want %s and one start", slot, placed, observed, starts, host)
		}
		return b
	}
	receipt := func(b contract.Receipt) {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers[b.HostId])
		if code != 200 {
			t.Fatalf("receipt %s: %d %v", b.ExecutionId, code, body)
		}
	}
	check := func(b contract.Receipt, decision, prior, state string) {
		t.Helper()
		var got, previous, settled string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,
			coalesce(data->'nativeSpawnObservation'->>'decision',''), coalesce(data->'nativeSpawnObservation'->>'priorExecutionId','')
			FROM execution WHERE id=$1`, b.ExecutionId).Scan(&settled, &got, &previous); err != nil {
			t.Fatal(err)
		}
		if got != decision || previous != prior || settled != state {
			t.Fatalf("%s: got (%s, %s, %s), want (%s, %s, %s)", b.ExecutionId, got, previous, settled, decision, prior, state)
		}
	}
	e2big := func(b contract.Receipt, generation string) contract.Receipt {
		b.Status = contract.ReceiptStatusFailed
		b.NativeSpawn = &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn,
			Errno: ptr(contract.NativeSpawnErrnoE2BIG), Generation: strPtr(generation)}
		return b
	}
	gen := strings.Repeat("a", 64)
	fire(sid, "first")
	first := e2big(dispatch("first", primary), gen)
	fire(sid, "repeat") // a new scheduled slot while the first still owns the session
	receipt(first)
	receipt(first)
	check(first, "first_failure", "", "failed")
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM queued_message
		WHERE session_id=$1 AND state='queued' AND request_id=$2 AND payload->>'triggerId'=$3`,
		sid, "trigger:"+trigger.ID+":repeat", trigger.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("next slot was not retained: %d (%v)", count, err)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { return agentPromoteOnly(q, sid) }); err != nil {
		t.Fatal(err)
	}
	repeat := e2big(dispatch("repeat", primary), gen)
	receipt(repeat)
	receipt(repeat)
	check(repeat, "would_hold_failed", first.ExecutionId, "failed")

	for _, tc := range []struct{ slot, generation, decision string }{
		{"generation-changed", strings.Repeat("b", 64), "first_failure"},
		{"generation-unknown", "", "unknown_generation"},
		{"old-executor", "", ""},
	} {
		fire(sid, tc.slot)
		b := e2big(dispatch(tc.slot, primary), tc.generation)
		if tc.slot == "old-executor" {
			b.NativeSpawn, b.Error = nil, ptr("harness did not start: argument list too long")
		}
		receipt(b)
		check(b, tc.decision, "", "failed")
	}

	const otherSubject = "shadow-other-subject"
	lifecycleSQL(t, e, `INSERT INTO session (id,directed_by) VALUES ($1,$2)`, otherSubject, testOwnerEmail)
	fire(sid, "race-a")
	fire(otherSubject, "race-b")
	raceGeneration := strings.Repeat("c", 64)
	a := e2big(dispatch("race-a", primary), raceGeneration)
	b := e2big(dispatch("race-b", primary), raceGeneration)
	concurrent := []contract.Receipt{a, b, a}
	results := make(chan error, len(concurrent))
	for _, r := range concurrent {
		go func() {
			results <- e.app.store.Write(e.ctx, nil, receiptLocks(&r), func(q *Request) error {
				_, _, err := e.app.statusReceiptIn(q, &r, receiptLocks(&r))
				return err
			})
		}()
	}
	for range concurrent {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	check(a, "first_failure", "", "failed")
	check(b, "first_failure", "", "failed")

	// A query-only PostgreSQL error must leave the outer terminal write usable.
	lifecycleSQL(t, e, `CREATE POLICY native_spawn_lookup_failure ON execution AS RESTRICTIVE FOR SELECT TO fleet_app
		USING (CASE WHEN strpos(current_query(), 'NativeSpawnFirstFailure') > 0
			THEN 1/(length(id)-length(id)) = 0 ELSE true END)`)
	fire(sid, "lookup-unavailable")
	unavailable := e2big(dispatch("lookup-unavailable", primary), gen)
	receipt(unavailable)
	receipt(unavailable)
	check(unavailable, "unknown_lookup", "", "failed")
	lifecycleSQL(t, e, `DROP POLICY native_spawn_lookup_failure ON execution`)

	fire(sid, "same-host-started")
	b = dispatch("same-host-started", primary)
	b.Status = contract.ReceiptStatusStarted
	b.NativeSpawn = &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn, Generation: &gen}
	receipt(b)
	check(b, "would_hold_started", first.ExecutionId, "running")
	b.Status, b.NativeSpawn = contract.ReceiptStatusCompleted, nil
	receipt(b)

	fire(sid, "after-matching-success")
	afterSuccess := e2big(dispatch("after-matching-success", primary), gen)
	receipt(afterSuccess)
	check(afterSuccess, "would_hold_failed", first.ExecutionId, "failed")

	// FLT-80 holds an overloaded home. Removing it lets the same trigger select the alternate
	// independently of the retained E2BIG observation.
	e.app.recordHostLoad(primary, &hostLoadObservation{UpdatedAt: nowMs(), Cpus: ptr(int64(1)), Load1: ptr(2.0)}, false)
	fire(sid, "alternate")
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var homeWait string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.data->>'waitDetail' FROM execution e JOIN message m
	 ON m.execution_id=e.id WHERE m.request_id=$1 AND e.host_id IS NULL AND e.state='preparing'`,
		"trigger:"+trigger.ID+":alternate").Scan(&homeWait); err != nil || !strings.Contains(homeWait, "is overloaded") {
		t.Fatalf("continuation wait = %q, %v", homeWait, err)
	}
	lifecycleSQL(t, e, `UPDATE host SET state='removed' WHERE host_id=$1`, primary)
	b = dispatch("alternate", alternate)
	b.Status = contract.ReceiptStatusStarted
	b.NativeSpawn = &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn, Generation: &gen}
	receipt(b)
	check(b, "no_matching_failure", "", "running")
	check(first, "first_failure", "", "failed")
}

// The retained artifact is an optional offline input. Historical text must never supply a live generation.
func TestNativeSpawnHistoryReplay(t *testing.T) {
	path := os.Getenv("FLEET_NATIVE_SPAWN_REPLAY")
	if path == "" {
		t.Skip("set FLEET_NATIVE_SPAWN_REPLAY to the sanitized history JSON")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(body)); sum != "93ecab960bc418b83433b7fef479f6a04f403d5aadbe6c32e3b75ee0be73f91e" {
		t.Fatalf("unexpected history checksum %s", sum)
	}
	type historicalEvent struct {
		AtMs                     int64
		Work, Placement, Outcome string
	}
	var history struct {
		Schema string
		Events []historicalEvent
	}
	if err := json.Unmarshal(body, &history); err != nil {
		t.Fatal(err)
	}
	if history.Schema != "fleet-e2big-historical-shadow-example.v1" {
		t.Fatalf("unexpected schema %q", history.Schema)
	}
	slices.SortStableFunc(history.Events, func(a, b historicalEvent) int {
		return cmp.Compare(a.AtMs, b.AtMs)
	})
	for _, generation := range []string{"", "assumed-unchanged"} {
		counts := map[string]int{}
		first := map[[3]string]string{}
		for _, event := range history.Events {
			failed := event.Outcome == "pre_start_e2big_legacy_text"
			if !failed && event.Outcome != "started_successfully" {
				t.Fatalf("unexpected outcome %q", event.Outcome)
			}
			// Each sanitized work alias denotes one trigger and destination conversation pair.
			scope := [3]string{event.Work, event.Placement, generation}
			decision := decideNativeSpawn(event.Work != "" && event.Placement != "", generation, first[scope], failed)
			counts[decision]++
			if decision == "first_failure" {
				first[scope] = "observed"
			}
			if failed {
				counts["legacy_failures"]++
			} else {
				if decision == "would_hold_started" {
					t.Fatalf("alternate success was held: %+v", event)
				}
				counts["alternate_successes_eligible"]++
			}
		}
		t.Logf("generation=%q %v", generation, counts)
		if counts["legacy_failures"] != 139 || counts["alternate_successes_eligible"] != 8 {
			t.Fatalf("history counts %v", counts)
		}
		if generation == "" && (counts["unknown_generation"] != 147 || len(first) != 0) ||
			generation != "" && (counts["first_failure"] != 2 || counts["would_hold_failed"] != 137 || counts["no_matching_failure"] != 8) {
			t.Fatalf("unexpected replay counts %v", counts)
		}
	}
}
