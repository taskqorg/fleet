package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A change whose answer comes after the reply window is sent once, and its result reaches the run.
func TestProjectToolPendingRecovery(t *testing.T) {
	second := replyWaitSecond
	replyWaitSecond = 10 * time.Millisecond
	t.Cleanup(func() { replyWaitSecond = second })
	db := journal(t)
	_, err := db.Exec("INSERT INTO commands(id,body) VALUES('command','{\"id\":\"command\",\"executionId\":\"execution\",\"kind\":\"start\"}')")
	noErr(t, err)
	call := func(name string, args M) string {
		t.Helper()
		r, err := delegationCall(name, args, M{"hostId": "host", "commandId": "command", "executionId": "execution", "projectId": "fixture"}, db)
		noErr(t, err)
		return jStr(jArr(r, "content")[0], "text")
	}
	change := M{"requestId": "mutation", "query": "diagnostic"}
	pending := decM(call("pipeline_run", change))
	if jStr(pending, "status") != "pending" {
		t.Fatalf("the late change is not pending: %v", pending)
	}
	const answer = `{"revision":7}`
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		w.Write([]byte(answer))
	}))
	defer server.Close()
	noErr(t, flush(db, server.URL, "token", "host"))
	result, again := call("agent_tool_result", M{"requestKey": jStr(pending, "requestKey")}), call("pipeline_run", change)
	noErr(t, flush(db, server.URL, "token", "host"))
	if result != answer || again != answer || sent.Load() != 1 {
		t.Fatalf("result %s, the same change again %s, sent %d times", result, again, sent.Load())
	}
}
