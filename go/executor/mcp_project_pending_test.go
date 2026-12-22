package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Risk: a pending long read is called a mutation or loses its same-command receipt in MCP or Code Mode.
func TestAgentToolPendingGuidance(t *testing.T) {
	const telemetryPending = "Outcome unknown; use agent_tool_result with this requestKey. The original telemetry read is still pending."
	const telemetryLookup = "Outcome unknown; inspect this request again. The original telemetry read is still pending."
	const turnScope = " The key works only in this turn, under the same command and execution. On a later turn, use an authorized status read for the affected resource if available."
	for _, tc := range []struct {
		name, initial, lookup string
	}{
		{"telemetry_trace", telemetryPending, telemetryLookup},
		{"telemetry_findings", telemetryPending, telemetryLookup},
		{"task_create", "Outcome unknown; use agent_tool_result with this requestKey. Do not repeat the mutation.", "Outcome unknown; inspect this request again. Do not repeat the mutation."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := journal(t)
			defer db.Close()
			const key = "command:agent:original"
			call := M{"method": "tools/call", "params": M{"name": tc.name, "arguments": M{}}}
			request := contract.AgentToolsRequest{CommandId: "command", ExecutionId: optStr("execution"), AgentToolKey: optStr(key), Request: json.RawMessage(enc(call))}
			if err := journalOnce(db, key, enc(request), contract.RouteAgentTools.Path, "execution"); err != nil {
				t.Fatal(err)
			}
			lookup := func(execution string) any {
				t.Helper()
				result, err := delegationCall("agent_tool_result", M{"requestKey": key}, M{"commandId": "command", "executionId": execution}, db)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			checkPending := func(result any, instruction string) {
				t.Helper()
				want := M{"status": "pending", "requestKey": key, "instruction": instruction}
				if jAt(result, "isError") != true || jStr(jArr(result, "content")[0], "text") != enc(want) {
					t.Fatalf("MCP pending reply: %v", result)
				}
				if _, failure := mcpValue(result); failure == nil || failure.Outcome != "unknown" || failure.Code != "pending" || enc(failure.Output) != enc(want) {
					t.Fatalf("Code Mode pending reply: %+v", failure)
				}
			}
			checkPending(pendingToolReply(tc.name, key, false), tc.initial+turnScope)
			checkPending(lookup("execution"), tc.lookup+turnScope)
			original := mcpText(M{"original": tc.name}, &no)
			if _, err := db.Exec("UPDATE delegation_requests SET response=? WHERE id=?", enc(M{"result": original}), key); err != nil {
				t.Fatal(err)
			}
			if got := lookup("execution"); enc(got) != enc(original) {
				t.Fatalf("same-key lookup lost the late receipt: %v", got)
			} else if value, failure := mcpValue(got); failure != nil || jStr(value, "original") != tc.name {
				t.Fatalf("Code Mode lost the late receipt: %v, %+v", value, failure)
			}
			if denied := lookup("foreign"); jAt(denied, "isError") != true || !strings.Contains(enc(denied), "another execution") {
				t.Fatalf("foreign receipt was not denied: %v", denied)
			}
			if rows := count(db, "outbox"); rows != 1 {
				t.Fatalf("receipt lookup changed outbox rows: %d", rows)
			}
		})
	}
}

// Fleet R3/R5: a delayed read must be retryable and a delayed write must remain recoverable within its execution.
func TestProjectToolPendingRecovery(t *testing.T) {
	prevSecond := replyWaitSecond
	replyWaitSecond = 10 * time.Millisecond // the reply windows expire without waiting seconds
	t.Cleanup(func() { replyWaitSecond = prevSecond })
	for _, name := range []string{"project_context", "account_list", "pipeline_run"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := journal(t)
			const traceparent = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"
			cmd := contract.StartCommand{Id: "command", ExecutionId: "execution", Kind: "start", Traceparent: optStr(traceparent)}
			if _, err := db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cmd.Id, enc(cmd)); err != nil {
				t.Fatal(err)
			}
			spool := filepath.Join(journalDir(db), "spans")
			if err := os.Mkdir(spool, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx := M{"hostId": "host", "commandId": "command", "executionId": "execution", "projectId": "fixture"}
			call := func(name string, args M, context M) any {
				t.Helper()
				r, err := delegationCall(name, args, context, db)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			args := M{}
			if name == "pipeline_run" {
				args = M{"requestId": "mutation", "query": "diagnostic"}
			}
			pending := call(name, args, ctx)
			body, err := dec(jStr(jArr(pending, "content")[0], "text"))
			if contract.Operations[name].Read {
				if err != nil || jAt(body, "retryable") != true || jAt(pending, "isError") != true ||
					jStr(body, "requestKey") != "" || strings.Contains(enc(pending), "mutation") {
					t.Fatal("read timeout must return a retryable error", pending, err)
				}
				if _, failure := mcpValue(pending); failure == nil || failure.Outcome != "error" || jAt(failure.Output, "retryable") != true {
					t.Fatal("Code Mode lost the retryable read error", failure)
				}
				var storedKey string
				if err := db.QueryRow("SELECT id FROM delegation_requests").Scan(&storedKey); err != nil {
					t.Fatal(err)
				}
				again := call("agent_tool_result", M{"requestKey": storedKey}, ctx)
				if enc(again) != enc(pending) {
					t.Fatal("lookup returned a different error for the pending read", again)
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Error("read reached the coordinator after its reply window")
					w.Write([]byte("{}"))
				}))
				defer server.Close()
				if err := flush(db, server.URL, "token", "host"); err != nil {
					t.Fatal(err)
				}
				var count int
				if err := db.QueryRow("SELECT count(*) FROM outbox").Scan(&count); err != nil || count != 0 {
					t.Fatal("expired read remains in outbox", count, err)
				}
				return
			}
			if err != nil || jStr(body, "status") != "pending" || jAt(pending, "isError") != true {
				t.Fatal("timeout must be pending, not null", pending, err)
			}
			key := jStr(body, "requestKey")
			if !strings.HasPrefix(key, "command:") {
				t.Fatal(body)
			}
			again := call("agent_tool_result", M{"requestKey": key}, ctx)
			if !strings.Contains(enc(again), "pending") {
				t.Fatal(again)
			}
			call("agent_tool_result", M{"requestKey": key}, ctx)
			raw, err := os.ReadFile(filepath.Join(spool, "current.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var span obs.Span
			if err := json.Unmarshal(raw, &span); err != nil || !obs.Valid(&span) || span.TraceID != strings.Split(traceparent, "-")[1] ||
				span.ExecutionID == nil || *span.ExecutionID != "execution" || span.Name != "fleet.tool.wait" ||
				span.Attrs["fleet.wait"] != "pending" || span.Attrs["fleet.operation"] != name || span.Attrs["fleet.request"] != wakeName(key) ||
				strings.Contains(string(raw), key) || strings.Contains(string(raw), "diagnostic") {
				t.Fatalf("bad pending evidence %s (%v)", raw, err)
			}
			// The retained response arrives after the native call stopped waiting. A result-named field is project data, not a JSON-RPC envelope.
			response := M{"revision": 7, "result": "project data", "accounts": []any{}}
			var effects atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				effects.Add(1)
				trace, _, ok := obs.ParseTraceparent(r.Header.Get("traceparent"))
				if !ok || trace != span.TraceID || r.URL.Path != contract.RouteProjectOperations.Path {
					t.Errorf("project route did not carry the execution trace: %s, %s", r.URL.Path, trace)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(enc(response)))
			}))
			defer server.Close()
			if err := flush(db, server.URL, "token", "host"); err != nil {
				t.Fatal(err)
			}

			recovered := call("agent_tool_result", M{"requestKey": key}, ctx)
			if jAt(recovered, "isError") != false || jStr(jArr(recovered, "content")[0], "text") != enc(response) {
				t.Fatal(recovered)
			}
			if name == "pipeline_run" {
				retried := call(name, args, ctx)
				if jStr(jArr(retried, "content")[0], "text") != enc(response) {
					t.Fatal(retried)
				}
			}
			call("agent_tool_result", M{"requestKey": key}, ctx)
			if err := flush(db, server.URL, "token", "host"); err != nil || effects.Load() != 1 {
				t.Fatal("recovery/retry duplicated effect", effects.Load(), err)
			}
			if _, err := db.Exec("UPDATE delegation_requests SET response=? WHERE id=?", enc(M{"error": "Project grant rejected"}), key); err != nil {
				t.Fatal(err)
			}
			refused := call("agent_tool_result", M{"requestKey": key}, ctx)
			if jAt(refused, "isError") != true || !strings.Contains(enc(refused), "Project grant rejected") {
				t.Fatal("late refusal hidden", refused)
			}
			for _, tc := range []struct {
				status  json.Number
				message string
			}{
				{"409", "The problem is closed"},
				{"403", "Only the problem's owner bot or the owner acts on it"},
			} {
				if _, err := db.Exec("UPDATE delegation_requests SET response=? WHERE id=?",
					enc(M{"error": "Coordinator rejected delegation", "statusCode": tc.status, "message": tc.message}), key); err != nil {
					t.Fatal(err)
				}
				settled := call("agent_tool_result", M{"requestKey": key}, ctx)
				if jAt(settled, "isError") != true {
					t.Fatalf("settled %s refusal not marked isError: %v", tc.status, settled)
				}
				body, err := dec(jStr(jArr(settled, "content")[0], "text"))
				if err != nil {
					t.Fatalf("settled %s body decode: %v", tc.status, err)
				}
				if jStr(body, "tool") != name || jStr(body, "message") != tc.message || jAt(body, "statusCode") != tc.status {
					t.Fatalf("settled %s payload lost operation or refusal fields: %v", tc.status, body)
				}
			}
			for _, foreign := range []M{
				{"commandId": "other", "executionId": "execution"},
				{"commandId": "command", "executionId": "other"},
			} {
				denied := call("agent_tool_result", M{"requestKey": key}, foreign)
				if jAt(denied, "isError") != true || !strings.Contains(enc(denied), "belongs to another") {
					t.Fatal("foreign result escaped", denied)
				}
			}
			// A forged key prefix cannot override the identities in the stored request.
			if _, err := db.Exec("UPDATE delegation_requests SET body=? WHERE id=?", enc(M{"commandId": "other", "executionId": "execution"}), key); err != nil {
				t.Fatal(err)
			}
			denied := call("agent_tool_result", M{"requestKey": key}, ctx)
			if !strings.Contains(enc(denied), "another command") {
				t.Fatal(denied)
			}
			var n int
			if err := db.QueryRow("SELECT count(*) FROM delegation_requests").Scan(&n); err != nil || n != 1 {
				t.Fatal("recovery repeated operation", n, err)
			}
		})
	}
}
