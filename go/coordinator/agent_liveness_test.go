package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"fleet/contract"
)

func replayLaunchReceipt(t *testing.T, e *testCoordEnv, headers map[string]string, host, command, run string, status contract.ReceiptStatus, problem string) {
	t.Helper()
	r := contract.Receipt{HostId: host, CommandId: command, ExecutionId: run, Status: status, Artifacts: []string{}, Error: strPtr(problem)}
	if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
		t.Fatalf("%s receipt for %s returned HTTP %d: %v", status, run, code, body)
	}
}

func replayNativeEvent(t *testing.T, e *testCoordEnv, headers map[string]string, host, run, kind string, seq int64, payload ...string) {
	t.Helper()
	data := `{"fleetNormalized":{},"item":{"type":"reasoning"}}`
	if len(payload) > 0 {
		data = payload[0]
	}
	batch := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
		Id: kind + "-" + fmt.Sprint(seq), Seq: seq, Type: kind, Timestamp: nowMs(), Data: json.RawMessage(data),
	}}}
	if code, body := e.callJSON(t, "POST", "/api/hosts/events", batch, headers); code != 200 {
		t.Fatalf("%s event for %s returned HTTP %d: %v", kind, run, code, body)
	}
}
