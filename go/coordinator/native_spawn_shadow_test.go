package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	"fleet/contract"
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
