package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/obs"
)

// Requirement: typed poll replies keep the complete old command identity across executor updates.
// Risk: dropping coordinator extensions changes the journal body and admits or fails a terminal replay.
func TestTypedPollRetainsTerminalCommandIdentity(t *testing.T) {
	e, _ := scriptExecutor(t)
	original := decM(`{"id":"retained","executionId":"retained-x","sessionId":"retained-s","kind":"script","status":"pending","payload":{"command":"exit 99"},"sourceGuard":{"revision":9007199254740993,"ratio":1.0,"scale":1e3}}`)
	body := enc(original)
	reply, err := decodePoll(json.RawMessage(enc(M{"commands": []any{original}})))
	if err != nil || len(reply.bodies) != 1 || enc(reply.bodies[0]) != body {
		t.Fatalf("decoded command identity changed: %v", err)
	}
	if _, err := e.db.Exec("INSERT INTO commands(id,body,terminal) VALUES(?,?,1)", "retained", body); err != nil {
		t.Fatal(err)
	}
	// The first poll's send and outcome lines go to this log, in that order. They are written on their own goroutine
	// (logFirstPollAsync keeps file writes off the poll), so the test drains that writer before it reads the log.
	f, err := os.CreateTemp(t.TempDir(), "executor.log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	oldLog, oldPath := executorLog, logPath
	executorLog, logPath = &logSink{path: f.Name(), file: f, orig: os.Stderr}, f.Name()
	defer func() { executorLog, logPath = oldLog, oldPath }()
	e.startedAt = 1796057875324000
	ctx, span := obs.Start(t.Context(), "test.poll", obs.KindClient)
	e.stopCtx = ctx
	firstPollKey := "host=\"fake\" release=\"" + version + "\" executorStartedAt=1796057875324000 traceId=" + span.TraceID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == pollRoute {
			if r.URL.Query().Has("wait") {
				t.Error("the startup exchange asked the coordinator to hold the poll")
			}
		}
		json.NewEncoder(w).Encode(M{"commands": []any{original}, "target": "1.2.3", "autoUpdate": "off"})
	}))
	defer server.Close()
	e.url = server.URL
	lastSignal = nil
	t.Cleanup(func() { lastSignal = nil })
	if err := e.exchange(); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.commandBody("retained", false); !ok || got != body {
		t.Fatal("retained command identity changed")
	}
	if len(e.live) != 0 || count(e.db, "launches") != 0 || count(e.db, "outbox") != 0 {
		t.Fatal("terminal replay caused work or a new receipt")
	}
	if lastSignal == nil || lastSignal.Target == nil || *lastSignal.Target != "1.2.3" || lastSignal.AutoUpdate != "off" ||
		lastSignal.ExecutorStartedAt == nil || *lastSignal.ExecutorStartedAt != e.startedAt {
		t.Fatal("typed poll lost update fields")
	}
	data, err := os.ReadFile(filepath.Join(e.root, "update", "update.json"))
	if err != nil {
		t.Fatal(err)
	}
	var signal updateSignal
	if json.Unmarshal(data, &signal) != nil || !signal.PollOk || signal.Running != version ||
		signal.ExecutorStartedAt == nil || *signal.ExecutorStartedAt != e.startedAt {
		t.Fatalf("startup exchange did not persist health for this process: %+v", signal)
	}
	if _, err := e.poll(); err != nil {
		t.Fatal(err)
	}
	drainFirstPollLog(t)
	tail := strings.Join(diagnosis(e.db).LogTail, "\n")
	send := strings.Index(tail, "first command poll send: "+firstPollKey)
	outcome := strings.Index(tail, "first command poll outcome: "+firstPollKey+" outcome=ok status=200")
	if strings.Count(tail, "first command poll") != 2 || send < 0 || outcome < send || strings.Contains(tail, "exit 99") {
		t.Fatalf("first command poll evidence: %q", tail)
	}
}

// drainFirstPollLog waits until the first-poll log writer has written every line queued before this call.
func drainFirstPollLog(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	select {
	case firstPollLog <- func() { close(done) }:
	case <-time.After(5 * time.Second):
		t.Fatal("first-poll log queue stayed full")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("first-poll log writer did not run")
	}
}

// Requirement: malformed coordinator-owned reply fields cannot acknowledge or execute journaled work.
// Risk: a 2xx JSON response with wrong field types silently becomes a healthy empty poll.
func TestTypedPollMismatchRetainsPendingWork(t *testing.T) {
	e, _ := scriptExecutor(t)
	body := enc(M{"id": "pending", "kind": "script", "executionId": "pending-x"})
	if _, err := e.db.Exec("INSERT INTO commands(id,body,terminal) VALUES(?,?,0)", "pending", body); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"commands":[{"id":17,"kind":"script","executionId":"x"}]}`)
	}))
	defer server.Close()
	e.url = server.URL
	lastSignal = nil
	t.Cleanup(func() { lastSignal = nil })
	if err := e.exchange(); err == nil {
		t.Fatal("malformed typed reply accepted")
	}
	if got, ok := e.commandBody("pending", false); !ok || got != body {
		t.Fatal("pending work changed after decode failure")
	}
	if len(e.live) != 0 || count(e.db, "outbox") != 0 || lastSignal == nil || lastSignal.PollOk {
		t.Fatal("decode failure executed or acknowledged work")
	}
}
