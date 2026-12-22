package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"fleet/contract"
)

// Own test O2: work whose outcome is not known is neither started again nor reported as failed, which invites a repeat.
func TestUnknownIsNotRepeated(t *testing.T) {
	t.Run("start", startWaitsForStopOfLaunch)
	t.Run("connection call", connectionCallOutcomes)
	t.Run("code mode", codeModeOutcomes)
}

// A launch whose process may still run holds its session until a stop of that session.
func startWaitsForStopOfLaunch(t *testing.T) {
	e, root := scriptExecutor(t)
	if _, err := e.db.Exec("INSERT INTO commands(id,body,terminal) VALUES('c20','{}',1)"); err != nil {
		t.Fatal(err)
	}
	noErr(t, e.launch("x20", "c20", "s20"))
	runFile := mustWriteCleanup(t, filepath.Join(root, "runs", "x20.env"), "FLEET_RUN_TOKEN=t\n")
	noErr(t, e.reconcile())
	noErr(t, e.run(M{"id": "c21", "executionId": "x21", "sessionId": "s20", "kind": "start", "payload": M{}}))
	if count(e.db, "launches") != 1 || lastReceipt(e, "c21") != "failed" || !exists(runFile) {
		t.Fatal("a second process may start in the session")
	}
	noErr(t, e.run(M{"id": "c22", "executionId": "x20", "sessionId": "s99", "kind": "stop", "payload": M{}}))
	if count(e.db, "launches") != 1 {
		t.Fatal("a stop for another session released the session")
	}
	noErr(t, e.run(M{"id": "c23", "executionId": "x20", "sessionId": "s20", "kind": "stop", "payload": M{}}))
	if count(e.db, "launches") != 0 || lastReceipt(e, "c23") != "unknown" || exists(runFile) {
		t.Fatal("stop did not release the launch as unknown")
	}
}

func connectionCallOutcomes(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-fleet-call-id", "c1")
		switch filepath.Base(r.URL.Path) {
		case "ok":
			w.Write([]byte(`{"r":1}`))
		case "garbled":
			w.Write([]byte(`not json`))
		case "refused":
			w.Header().Set("x-fleet-error", "provider-502")
			w.WriteHeader(502)
			w.Write([]byte(`{}`))
		case "timeout":
			w.Header().Set("x-fleet-error", "provider-timeout")
			w.WriteHeader(504)
		}
	}))
	defer gateway.Close()
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
	t.Setenv("FLEET_RUN_TOKEN", "invented")
	for tool, want := range map[string]contract.CallOutcome{"ok": "ok", "garbled": "unknown", "refused": "error", "timeout": "unknown"} {
		if r := connectionCall("web", M{"name": tool}, M{}); r.Outcome != want {
			t.Errorf("%s: %s, want %s", tool, r.Outcome, want)
		}
	}
}

func codeModeOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		result     M
	}{
		{"pending", "unknown", mcpText(M{"status": "pending", "requestKey": "k"}, &yes)},
		{"request without an answer", "unknown", mcpText(M{"status": "pending-or-rejected", "response": nil}, &no)},
		{"refused request", "error", mcpText(M{"status": "pending-or-rejected", "response": M{"error": "no such profile"}}, &yes)},
		{"error", "error", mcpText(M{"error": "nope"}, &yes)},
	} {
		if _, fail := mcpValue(tc.result); fail == nil || string(fail.Outcome) != tc.want {
			t.Errorf("%s: %+v, want %s", tc.name, fail, tc.want)
		}
	}
	db := journal(t)
	s := &codeServer{db: db, ctx: M{"commandId": "cmd", "executionId": "ex", "hostId": "h"}, fleet: map[string]bool{"message_send": true}}
	db.Close()
	if _, fail := s.bridge(nil, "fleet", "message_send", M{"text": "hi"}); fail == nil || fail.Outcome != "unknown" {
		t.Errorf("message with a closed journal: %+v", fail)
	}
}
