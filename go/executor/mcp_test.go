package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// The hosted schema must advertise the same gap values the worker report accepts.
func TestHostedWorkerDoneLiveCheckGapSchema(t *testing.T) {
	for _, tool := range jArr(mcpTools(M{}), "tools") {
		if jStr(tool, "name") != "worker_done" {
			continue
		}
		schema := jAt(tool, "inputSchema", "properties", "liveCheckGap")
		if jStr(schema, "type") != "string" || enc(jAt(schema, "enum")) != enc(contract.LiveCheckGapValues) {
			t.Fatalf("hosted gap schema diverges from the worker report: %v", schema)
		}
		return
	}
	t.Fatal("hosted worker_done is missing")
}

// Delegation must preserve the issued pair and let the coordinator bind the report to its execution.
func TestHostedWorkerDoneLiveCheckGapForwarding(t *testing.T) {
	db := journal(t)
	defer db.Close()
	ctx := M{"hostId": "invented-host", "commandId": "invented-command", "executionId": "invented-run"}
	for _, gap := range []any{"", "invented-gap", nil, 1} {
		if _, err := delegationCall("worker_done", M{"liveCheckGap": gap}, ctx, db); err == nil {
			t.Fatalf("host allowed an invalid gap %v", gap)
		}
	}
	if count(db, "outbox") != 0 {
		t.Fatal("invalid gaps reached the outbox")
	}
	args := M{"outcome": "failed", "summary": "Invented observation gap", "liveCheck": strings.Repeat("a", 64),
		"liveCheckGap": "missing_fixture"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope contract.AgentToolsRequest
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil ||
			r.URL.Path != contract.RouteAgentTools.Path || envelope.HostId != ctx["hostId"] ||
			envelope.CommandId != ctx["commandId"] || str0(envelope.ExecutionId) != ctx["executionId"] ||
			jStr(decRaw(envelope.Request), "params", "name") != "worker_done" ||
			enc(jAt(decRaw(envelope.Request), "params", "arguments")) != enc(args) {
			t.Errorf("bound worker report changed in transport: %+v (%v)", envelope, err)
		}
		io.WriteString(w, `{"result":{"content":[{"type":"text","text":"invented receipt"}]}}`)
	}))
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		reply, err := delegationCall("worker_done", args, ctx, db)
		if err == nil {
			content := jArr(reply, "content")
			if len(content) != 1 || jStr(content[0], "text") != "invented receipt" {
				t.Errorf("host lost the worker_done receipt: %v", reply)
			}
		}
		done <- err
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("worker_done receipt did not arrive")
		case <-tick.C:
			if err := flush(db, server.URL, "invented-token", "invented-host"); err != nil {
				t.Fatal(err)
			}
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestReviewerDelegationProfiles(t *testing.T) {
	for _, project := range []string{"fleet", "cs", ""} {
		ctx := contextOf(M{"projectId": project, "profiles": []any{"claude-reviewer"}})
		want := []string{"claude-reviewer"}
		if project != "" {
			want = append(want, "review-auto", "codex-reviewer")
		}
		if got := ctx.profiles(); !slices.Equal(got, want) {
			t.Fatalf("project %q reviewer delegation: got %v, want %v", project, got, want)
		}
	}
}

// Risk: a provider charge is reported as a plain error (or the reverse), so an agent repeats a paid call
// (fleet-connections.md §5). Fake gateway; one case per outcome rule.
func TestConnectionCallOutcomes(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("x-fleet-call-id", "c1")
		switch r.URL.Path {
		case "/v1/call/web/ok":
			w.Write([]byte(`{"usage":{"credits":1},"r":1}`))
		case "/v1/call/web/garbled":
			w.Write([]byte(`not json`))
		case "/v1/call/web/provider":
			w.Header().Set("x-fleet-error", "provider-502")
			w.WriteHeader(502)
			w.Write([]byte(`{}`))
		case "/v1/call/web/timeout":
			w.Header().Set("x-fleet-error", "provider-timeout")
			w.WriteHeader(504)
		}
	}))
	defer gw.Close()
	t.Setenv("FLEET_GATEWAY_URL", gw.URL)
	t.Setenv("FLEET_RUN_TOKEN", "tok")
	code := func(r contract.CallLine) string {
		if r.ErrorCode == nil {
			return ""
		}
		return *r.ErrorCode
	}
	for tool, want := range map[string][2]string{"ok": {"ok", ""}, "garbled": {"unknown", "invalid-response"}, "provider": {"error", "http-502"}, "timeout": {"unknown", "provider-timeout"}} {
		r := connectionCall("web", M{"name": tool}, M{})
		if string(r.Outcome) != want[0] || code(r) != want[1] || r.CallId != "c1" {
			t.Fatal(tool, r)
		}
	}
	gw.Close()
	if r := connectionCall("web", M{"name": "ok"}, M{}); r.Outcome != contract.CallOutcomeError || code(r) != "unreachable" {
		t.Fatal("refused connection", r)
	}
}

// Risk: an operation the coordinator offers a profile (fleetOperations) never reaches the model, or a name outside the
// list is forwarded as an agent call.
func TestFleetOperationsListed(t *testing.T) {
	ctx := M{"operations": []any{M{"name": "task_create", "description": "d"}, M{"name": "ask", "description": "dup"}}}
	names := []string{}
	for _, x := range mcpTools(ctx)["tools"].([]any) {
		names = append(names, jStr(jAt(x, "name")))
	}
	n := 0
	for _, x := range names {
		if x == "task_create" {
			n++
		}
		if x == "ask" {
			n += 10
		}
	}
	if n != 11 {
		t.Fatalf("task_create once and ask once expected, got %v", names)
	}
	if len(operationsOf(M{})) != 0 {
		t.Fatal("no operations without the list")
	}
}

// Requirement: each project tool tells the model its own arguments (review C5, C6): the project tools in mcp-tools.json
// are exactly the contract's ProjectOperation list, each with a closed schema, and a call outside its schema is refused
// here, before it reaches the coordinator. Risk: the model gets one generic schema and learns a missing or wrong argument
// only from a runtime error after a coordinator round trip.
func TestProjectToolSchemas(t *testing.T) {
	ctx := M{"projectId": "p1", "hostId": "h", "commandId": "c", "executionId": "e"}
	listed := []string{}
	for _, x := range mcpTools(ctx)["tools"].([]any) {
		name := jStr(x, "name")
		if name == "ask" || name == "question_ask" {
			if jAt(x, "inputSchema", "properties", "taskLaunch", "type") != "boolean" {
				t.Errorf("%s: taskLaunch must be discoverable as a boolean", name)
			}
		}
		if slices.Contains(projectTools, name) {
			listed = append(listed, name)
			if jAt(x, "inputSchema", "additionalProperties") != false {
				t.Errorf("%s: open schema", name)
			}
		}
	}
	want := []string{}
	for _, o := range contract.ProjectOperationValues {
		want = append(want, string(o))
	}
	slices.Sort(listed)
	slices.Sort(want)
	if !slices.Equal(listed, want) {
		t.Fatalf("project tools %v, contract %v", listed, want)
	}
	for _, bad := range []M{
		{"name": "pipeline_get", "arguments": M{"text": "x", "runId": "r"}}, // not an argument of pipeline_get
		{"name": "pipeline_get", "arguments": M{}},                          // runId missing
		{"name": "question_ask", "arguments": M{"requestId": "r"}},          // text missing
	} {
		if _, err := delegationCall(jStr(bad, "name"), bad["arguments"], ctx, nil); err == nil || !strings.Contains(err.Error(), "Invalid project request") {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// Risk: native discovery omits the readiness ID or shadows the ownership and grant recovery guidance.
func TestStatusToolDiscovery(t *testing.T) {
	ctx := M{"projectId": "p1", "hostId": "h", "commandId": "c", "executionId": "e"}
	listed := mcpTools(ctx)["tools"].([]any)
	for _, name := range []string{"execution_status", "service_grant_status"} {
		idx := slices.IndexFunc(listed, func(tool any) bool { return jStr(tool, "name") == name })
		if idx < 0 {
			t.Fatalf("%s is missing from tools/list", name)
		}
		if got := jStr(listed[idx], "description"); got != contract.Operations[name].Description {
			t.Errorf("%s shadows the contract description: %q", name, got)
		}
		if name == "execution_status" {
			got := enc(jAt(listed[idx], "inputSchema"))
			if want := string(contract.Operations[name].AgentSchema()); got != want {
				t.Errorf("%s must publish the host-agent schema: got %s, want %s", name, got, want)
			}
		}
	}
}

// The static worker catalog and optional director catalog must both respect discovery restrictions.
func TestQueueListDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		context M
		listed  bool
	}{
		{"worker", M{}, true},
		{"machine without a project execution binding", M{"hideQueueList": true}, false},
		{"machine PM with a director catalog", M{"hideQueueList": true, "operations": []M{{"name": "queue_list"}}}, false},
		{"designer", M{"fleetDesigner": true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := mcpTools(tc.context)["tools"].([]any)
			i := slices.IndexFunc(entries, func(tool any) bool { return jStr(tool, "name") == "queue_list" })
			if (i >= 0) != tc.listed {
				t.Fatalf("queue_list discovery index = %d, want listed = %t", i, tc.listed)
			}
			if !tc.listed {
				return
			}
			description := jStr(entries[i], "description")
			if description != contract.Operations["queue_list"].Description {
				t.Fatalf("generated description was shadowed: %q", description)
			}
			for _, phrase := range []string{"queue_list {}", "Session belongs to another agent", "machine-directed project agent"} {
				if !strings.Contains(description, phrase) {
					t.Errorf("description is missing %q", phrase)
				}
			}
		})
	}
}

// T-FLT-143: coding workers should be able to route a blocker without the
// optional director operations list or a working project-publishing mediator.
func TestPublishingBlockerInDefaultFleetTools(t *testing.T) {
	const name = "publishing_report_blocker"
	ctx := M{"projectId": "p1", "hostId": "h", "commandId": "c", "executionId": "e"}
	tools := mcpTools(ctx)["tools"].([]any)
	idx := slices.IndexFunc(tools, func(tool any) bool { return jStr(tool, "name") == name })
	if idx < 0 || !slices.Contains(agentTools, name) {
		t.Fatal("ordinary workers cannot call the bound blocker operation")
	}
	wire := decM(enc(tools[idx]))
	if !strings.Contains(enc(wire["inputSchema"]), `"required":["operation","reason"]`) {
		t.Fatalf("missing generated blocker schema: %v", wire["inputSchema"])
	}
	delete(ctx, "projectId")
	if slices.ContainsFunc(mcpTools(ctx)["tools"].([]any), func(tool any) bool { return jStr(tool, "name") == name }) {
		t.Fatal("a projectless session saw the blocker operation")
	}
}

// R1; risk: an opaque rejection prevents correction of invalid model arguments.
// The outbox retries a transient failure under the same identity and delivers the coordinator's definitive read or write reply.
func TestAgentRejectionKeepsValidation(t *testing.T) {
	for _, name := range []string{"message_send", "task_get"} {
		t.Run(name, func(t *testing.T) { checkAgentToolRetry(t, name) })
	}
}

func checkAgentToolRetry(t *testing.T, name string) {
	t.Helper()
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	const traceparent = "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01"
	cmd := contract.StartCommand{Id: "command", ExecutionId: "execution", Kind: "start", Traceparent: optStr(traceparent)}
	if _, err := db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cmd.Id, enc(cmd)); err != nil {
		t.Fatal(err)
	}
	// An earlier row in the caller's execution must still leave before its tool request.
	if err := queue(db, contract.RouteEvents.Path, M{"executionId": "execution", "events": []any{M{"id": "earlier"}}}); err != nil {
		t.Fatal(err)
	}
	var spans []*obs.Span
	var eventSpan *obs.Span
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "fleet.event.delivery" && eventSpan == nil {
			eventSpan = s
			return
		}
		if s.Name == "fleet.tool.delivery" {
			spans = append(spans, s)
		}
	})
	defer obs.SetSink(nil)
	var attempts atomic.Int32
	attemptKeys := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RouteEvents.Path {
			io.WriteString(w, "{}")
			return
		}
		b, _ := io.ReadAll(r.Body)
		attemptKeys <- jStr(decM(string(b)), "agentToolKey")
		trace, parent, ok := obs.ParseTraceparent(r.Header.Get("traceparent"))
		if !ok || trace != strings.Split(traceparent, "-")[1] || parent == strings.Split(traceparent, "-")[2] {
			t.Errorf("HTTP did not carry a child of the execution trace: %q", r.Header.Get("traceparent"))
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "{}")
			return
		}
		if contract.Operations[name].Read {
			w.Write([]byte(`{"result":{"content":[{"type":"text","text":"fixture result"}]}}`))
			return
		}
		w.WriteHeader(400)
		w.Write([]byte(`{"message":"Expected id","rawPayload":"must not be retained"}`))
	}))
	defer server.Close()
	type result struct {
		value any
		err   error
	}
	caller := make(chan result, 1)
	go func() {
		v, err := delegationCall(name, M{"text": "invented private argument"}, M{"hostId": "host", "commandId": cmd.Id, "executionId": cmd.ExecutionId, "operations": []any{M{"name": name}}}, db)
		caller <- result{v, err}
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticks := time.NewTicker(5 * time.Millisecond)
	defer ticks.Stop()
	var row int64
	for row == 0 {
		select {
		case <-deadline.C:
			t.Fatal("agent tool did not enter the outbox")
		case <-ticks.C:
			db.QueryRow("SELECT rowid FROM outbox WHERE route=?", contract.RouteAgentTools.Path).Scan(&row)
		}
	}
	if err := flush(db, server.URL, "token", "host"); err == nil || attempts.Load() != 1 {
		t.Fatalf("expected retryable response from first attempt: %v", err)
	}
	key := <-attemptKeys
	var receipt string
	if err := db.QueryRow("SELECT coalesce(response,'') FROM delegation_requests WHERE id=?", key).Scan(&receipt); err != nil || receipt != "" {
		t.Fatalf("retry settled the request: %q, %v", receipt, err)
	}
	retryDone(rowKey(row)) // exercise the next attempt without waiting out backoff, covered by TestRetryingRowBacksOff
	if err := flush(db, server.URL, "token", "host"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deadline.C:
		t.Fatal("agent did not receive the definitive rejection")
	case r := <-caller:
		if contract.Operations[name].Read {
			value, failure := mcpValue(r.value)
			if r.err != nil || failure != nil || value != "fixture result" {
				t.Fatalf("read retry did not return the result in direct MCP and Code Mode: %+v, %v", r, failure)
			}
			break
		}
		if r.err != nil || jAt(r.value, "isError") != true || !strings.Contains(enc(r.value), "Expected id") {
			t.Fatalf("bad direct tool reply: %+v", r)
		}
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected two attempts, got %d", attempts.Load())
	}
	if retryKey := <-attemptKeys; key == "" || key != retryKey {
		t.Fatalf("retry changed the request identity: %q, %q", key, retryKey)
	}
	if eventSpan == nil || eventSpan.Attrs["fleet.request"] != wakeName(key) ||
		eventSpan.TraceID != strings.Split(traceparent, "-")[1] ||
		eventSpan.Attrs["fleet.transport"] != "answered" || eventSpan.Attrs["fleet.event_disposition"] != "dequeued" {
		t.Fatalf("earlier event did not acknowledge and dequeue on the tool trace: %+v", eventSpan)
	}
	wantTransport := "rejected"
	if contract.Operations[name].Read {
		wantTransport = "answered"
	}
	if len(spans) != 2 || spans[0].Attrs["fleet.transport"] != "retry" || spans[0].Attrs["fleet.local_receipt"] != "" ||
		spans[1].Attrs["fleet.transport"] != wantTransport || spans[1].Attrs["fleet.local_receipt"] != "written" {
		t.Fatalf("expected a retry then %s with local receipt, got %+v", wantTransport, spans)
	}
	for _, s := range spans {
		if s.Name != "fleet.tool.delivery" || s.ExecutionID == nil || *s.ExecutionID != cmd.ExecutionId ||
			s.Attrs["fleet.operation"] != name || s.Attrs["fleet.request"] != wakeName(key) ||
			s.Attrs["fleet.queue_ms"] == "" || s.Attrs["fleet.queued_behind_execution_row"] != "true" ||
			strings.Contains(enc(s), "invented private argument") || strings.Contains(enc(s), "Expected id") {
			t.Fatalf("incorrect or unsafe transport evidence: %+v", s)
		}
	}
	if contract.Operations[name].Read {
		return
	}
	if err := db.QueryRow("SELECT response FROM delegation_requests WHERE id=?", key).Scan(&receipt); err != nil {
		t.Fatal(err)
	}
	r := decM(receipt)
	if jStr(r, "message") != "Expected id" || jAt(r, "statusCode") == nil || strings.Contains(receipt, "rawPayload") {
		t.Fatal(receipt)
	}
}
