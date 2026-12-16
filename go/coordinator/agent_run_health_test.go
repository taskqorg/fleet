package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func runWorkSample(phase, head, digest string) *contract.WorktreeObservation {
	return &contract.WorktreeObservation{Phase: phase, State: "observed", Head: &head, WorktreeDigest: &digest, ChangedFiles: new(int64)}
}

// Retained production runs predate worktree sampling. Reconstruct the supplied
// unchanged Windows state and use the recorded Fleet errors and ordinary exits.
func TestRunWorkDecemberReplay(t *testing.T) {
	rules := shippedGapRules(t)
	const read = "Fleet read could not complete. Retry the read."
	const delegation = "Coordinator rejected delegation: Director fleet-machine-tight is not a person of this project."
	for _, tc := range []struct {
		name, tool, output string
		repeats            int
		wantGap            bool
	}{
		{"T-FLT-764", "commandExecution", "FAIL tests/ui/example.test.ts\nAssertionError", 17, false},
		{"Windows Codex at 10:46:16, 3 calls", "execution_status", read, 3, true},
		{"Windows Codex at 10:46:16, 6 calls", "task_get", read, 5, true},
		{"Windows Codex at 10:50:42", "execution_status", read, 7, true},
		{"Windows Codex at 10:50:47", "execution_status", read, 6, true},
		{"C-FLT-1465 at 02:17:45, failed", "session_view", read, 2, true},
		{"C-FLT-592 at 02:17:43, failed", "session_view", read, 3, true},
		{"Codex, repeated director rejection", "session_start", delegation, 2, true},
		{"P-1920 closed problem_update race", "problem_update", `{"error":"Coordinator rejected delegation","message":"The problem is closed","statusCode":409}`, 2, false},
		{"problem_update owner refusal", "problem_update", `{"error":"Coordinator rejected delegation","message":"Only the problem's owner bot or the owner acts on it","statusCode":403}`, 2, true},
		{"problem_update unrelated 409", "problem_update", `{"error":"Coordinator rejected delegation","message":"Resolve the task blocker. Fleet clears the stall when it observes recovery.","statusCode":409}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, _, ok := rules.classify(gapFailure{Source: "agent", Tool: tc.tool, Text: tc.output})
			if got := ok && liveGapClass(class) && liveGapRepeated(tc.repeats); got != tc.wantGap {
				t.Fatalf("gap %q repeated %d times: alert=%v", class, tc.repeats, got)
			}
		})
	}
	for _, name := range []string{"T-FLT-750", "T-FLT-754"} {
		t.Run(name, func(t *testing.T) {
			var h runHealth
			head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
			h.observe(runWorkSample("start", head, digest), 1000)
			h.CommitClaim = true
			if got := h.observe(runWorkSample("turn", head, digest), 2000); got != "commit" {
				t.Fatalf("no commit mismatch: %q", got)
			}
			h.observe(runWorkSample("exit", head, digest), 3000)
			if !h.emptyExit() {
				t.Fatal("unchanged worktree yielded a deliverable")
			}
		})
	}
}

// The same no-edit signal opens in every case. Only a retained artifact bound
// to that run changes its classification, even if verification follows exit.
func TestRunEditProblemBlockedDiagnostic(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, storeID = "blocked-diagnostic-host", "blocked-diagnostic-store"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	t.Setenv("FLEET_GATEWAY_DIR", "")
	oldSecrets, oldLocations, oldOrigin := storeSecretsDir, defaultLocations, browserOrigin
	storeSecretsDir, defaultLocations, browserOrigin = t.TempDir(), []string{host}, "https://fleet.example.test"
	t.Cleanup(func() { storeSecretsDir, defaultLocations, browserOrigin = oldSecrets, oldLocations, oldOrigin })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, storeID+".key"), []byte(`{"accessKeyId":"test","secretAccessKey":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			io.WriteString(w, "<UploadId>fixture</UploadId>")
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(store.Close)
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet',$3,'reachable')`, storeID, host, store.URL)

	const noEdits, kept = "no source edits", "blocked, diagnostic kept"
	for _, tc := range []struct {
		name, filePath, initialClass string
		late, clockAhead, foreign    bool
	}{
		{name: "diagnostic before alert", filePath: "/run-tmp/diagnostic.md", initialClass: kept},
		{name: "diagnostic after alert", filePath: "/run-tmp/diagnostic.md", initialClass: noEdits, late: true},
		{name: "file outside temp directory", filePath: "/worktree/output/diagnostic.md", initialClass: kept},
		{name: "worker clock ahead of PostgreSQL", filePath: "/run-tmp/diagnostic.md", initialClass: kept, clockAhead: true},
		{name: "another execution", filePath: "/run-tmp/diagnostic.md", initialClass: noEdits, foreign: true},
		{name: "no diagnostic", initialClass: noEdits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.late {
				origin := browserOrigin
				browserOrigin = ""
				t.Cleanup(func() { browserOrigin = origin })
			}
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "running")
			nativeCommand := func(executionID, sessionID string) string {
				commandID := "start-" + executionID
				lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,harness='codex' WHERE id=$1`, executionID, host)
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status)
     VALUES($1,$2,$3,$4,'start','started')`, commandID, executionID, sessionID, host)
				return commandID
			}
			command := nativeCommand(run, session)
			producer, producerCommand := run, command
			if tc.foreign {
				producer = newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id,started_at)
     VALUES($1,'agent_run','running',$2,$3,now())`, producer, task, session)
				producerCommand = nativeCommand(producer, session)
			}
			// A unique digest per case prevents an earlier verified copy from
			// turning the late case's reservation into a deduplicated save.
			artifactID, digest := newID(), fmt.Sprintf("%x", sha256.Sum256([]byte(tc.name)))
			reserve := func(executionID, commandID, id string, want int) {
				t.Helper()
				req := contract.ArtifactReserveRequest{
					HostId: host, ExecutionId: executionID, CommandId: &commandID, ArtifactId: &id,
					Name: strings.TrimPrefix(tc.filePath, "/"), MediaType: "text/markdown", Sha256: digest, Size: 1, Role: new(contract.BlockedDiagnosticRole),
				}
				if status, body := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, headers); status != want {
					t.Fatalf("reserve diagnostic: got %d, want %d: %v", status, want, body)
				}
			}
			verify := func() {
				t.Helper()
				// Exercise the storage transition without an object-store byte transfer.
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					return copyVerified(q.ctx(), q.tx, &Artifact{ID: artifactID, ExecutionID: &producer, Role: contract.BlockedDiagnosticRole}, &StoreRow{ID: storeID})
				}); err != nil {
					t.Fatal(err)
				}
			}
			at := time.Now()
			if tc.clockAhead {
				at = at.Add(time.Hour)
			}
			event := func(seq int64, kind string, data any) {
				t.Helper()
				batch := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
					Id: fmt.Sprintf("%s-%d", command, seq), Seq: seq, Type: kind, Timestamp: at.UnixMilli() + seq, Data: jsonBytes(data),
				}}}
				if status, body := e.callJSON(t, "POST", contract.RouteEvents.Path, batch, headers); status != http.StatusOK {
					t.Fatalf("event %s: %d %v", kind, status, body)
				}
			}
			head := strings.Repeat("a", 40)
			event(1, "worktree.observation", runWorkSample("start", head, digest))
			if tc.foreign {
				reserve(run, producerCommand, newID(), http.StatusForbidden)
			}
			if tc.filePath != "" {
				reserve(producer, producerCommand, artifactID, http.StatusOK)
				if !tc.late {
					verify()
				}
			}
			event(2, "item.completed", doc{"fleetNormalized": doc{"blocks": []doc{{
				"kind": "tool", "name": "fileChange", "state": "completed",
				"input": []doc{{"path": "/worktree/source.go", "kind": doc{"type": "add"}}},
			}}}})
			event(3, "worktree.observation", runWorkSample("turn", head, digest))
			if tc.clockAhead {
				var ahead bool
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (e.data#>>'{runHealth,work,checkedAt}')::bigint
					> extract(epoch FROM a.created_at)*1000 FROM execution e JOIN artifact a ON a.execution_id=e.id
					WHERE e.id=$1 AND a.id=$2`, run, artifactID).Scan(&ahead)
				if err != nil || !ahead {
					t.Fatalf("fixture did not retain a worktree observation ahead of the artifact clock: ahead=%t err=%v", ahead, err)
				}
			}

			readProblem := func(wantClass string) string {
				t.Helper()
				var state, class, text, link, unchanged string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,data->>'class',text,COALESCE(data->>'url',''),
     (to_jsonb(p)-'text'-'data')::text FROM problem p WHERE cause=$1`, "gap:run:"+run+":unobserved-edit").
					Scan(&state, &class, &text, &link, &unchanged)
				if err != nil {
					t.Fatal(err)
				}
				wantText, wantLink := "No source edits", ""
				if wantClass == kept {
					var result contract.ArtifactView
					e.opInto(t, "artifact_get", doc{"artifactId": artifactID}, e.ownerHeaders(), &result)
					if result.Id != artifactID || deref(result.ExecutionId) != run || result.State != "stored" || result.Availability != "available" {
						t.Fatalf("diagnostic link did not resolve to this run's stored artifact: %+v", result)
					}
					wantText, wantLink = "Blocked, diagnostic kept", browserOrigin+"/results/"+artifactID
				}
				if state != "open" || class != wantClass || text != wantText || link != wantLink {
					t.Fatalf("Problem state=%s class=%q text=%q link=%q; want open %q %q %q", state, class, text, link, wantClass, wantText, wantLink)
				}
				return unchanged
			}
			before := readProblem(tc.initialClass)
			if tc.late {
				var problem contract.ProblemGetReply
				cause := runGapCause(run, unobservedEdit)
				e.opInto(t, "problem_get", doc{"cause": cause}, e.ownerHeaders(), &problem)
				changeCount := func() int {
					t.Helper()
					var count int
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM change WHERE kind='problem' AND id=$1 AND op='U'`, problem.Problem.Id).Scan(&count); err != nil {
						t.Fatal(err)
					}
					return count
				}
				exit := contract.ProcessClosed{ExitCode: new(int64(1)), StdoutClosed: true, WorktreeObservation: runWorkSample("exit", head, digest)}
				event(4, "process.closed", exit)
				reserve(run, command, newID(), http.StatusConflict)
				receipt := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{}}
				if status, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, headers); status != http.StatusOK {
					t.Fatalf("finish: %d %v", status, body)
				}
				reserve(run, command, newID(), http.StatusConflict)
				changes := changeCount()
				verify()
				if got := changeCount(); got != changes+1 {
					t.Fatalf("late diagnostic emitted %d Problem changes, want 1", got-changes)
				}
				if after := readProblem(kept); after != before {
					t.Fatalf("late diagnostic changed Problem fields outside text and data: before=%s after=%s", before, after)
				}
				var purge contract.ArtifactPurgeReply
				e.opInto(t, "artifact_purge", doc{"contentHash": digest, "reason": "test diagnostic purge"}, e.ownerHeaders(), &purge)
				if purge.Artifacts != 1 || purge.Deleted != 1 {
					t.Fatalf("linked diagnostic was not purged: %+v", purge)
				}
				if after := readProblem(noEdits); after != before {
					t.Fatalf("purge changed Problem fields outside text and data: before=%s after=%s", before, after)
				}
			}
		})
	}
}

func TestRunWorkHostReceipt(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	host := "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	for _, tc := range []struct{ name, expected string }{
		{"empty", "failed"}, {"review-paper-only", "failed"}, {"open-question", "succeeded"}, {"answered-question", "failed"},
		{"diagnostic-result", "succeeded"}, {"diagnostic-review-result", "succeeded"}, {"diagnostic-edit-only", "failed"}, {"host-edit", "succeeded"}, {"host-commit", "succeeded"},
		{"host-unavailable", "failed"}, {"legacy-host", "succeeded"},
		{"open-handoff", "succeeded"}, {"finished-handoff", "failed"},
		{"session-delivered", "succeeded"}, {"other-session-delivered", "failed"}, {"session-rework", "failed"},
		{"session-failed-report", "failed"}, {"session-rejected", "failed"}, {"handoff-chain", "failed"},
		{"earlier-helper-open", "succeeded"}, {"earlier-helper-new-helper", "failed"},
		{"earlier-helper-owner-message", "failed"}, {"earlier-helper-defect", "failed"},
		{"session-delivered-pr-task", "failed"}, {"session-delivered-artifact-rules", "succeeded"},
		// T-CBZ-173: the only delivery record is a change closed without merge.
		{"closed-unmerged-delivery", "failed"}, {"open-delivery", "succeeded"},
		// T-FLT-1124: a capture session whose profile the project never granted the browser.
		{"missing-capability", "failed"},
		{"site-reference", "failed"},
		{"missing-capability-task", "failed"},
		{"missing-capability-livecheck", "failed"},
		{"missing-capability-unobserved", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "running")
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,harness='codex' WHERE id=$1`, run, host)
			command := "start-" + run
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status)
				VALUES($1,$2,$3,'start','started')`, command, run, host)
			event := func(seq int64, kind string, data any) {
				t.Helper()
				b := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
					Id: fmt.Sprint(seq), Seq: seq, Type: kind, Timestamp: 1000 + seq, Data: jsonBytes(data),
				}}}
				if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, b, headers); code != 200 {
					t.Fatalf("event %s: %d %v", kind, code, body)
				}
			}
			var exit *contract.WorktreeObservation
			if tc.name != "legacy-host" {
				event(1, "worktree.observation", runWorkSample("start", head, digest))
				exit = runWorkSample("exit", head, digest)
			}
			switch tc.name {
			case "empty":
				failed := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__execution_status","state":"failed","output":"Fleet read could not complete. Retry the read."}]}}`)
				event(2, "item.completed", failed)
				event(2, "item.completed", failed)
				var count int
				readProblems := func(class string) int {
					t.Helper()
					err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "gap:run:"+run+":"+class).Scan(&count)
					if err != nil {
						t.Fatal(err)
					}
					return count
				}
				readDefectProblems := func(cause string) int {
					t.Helper()
					err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&count)
					if err != nil {
						t.Fatal(err)
					}
					return count
				}
				if readDefectProblems("gap:fleet-read:execution_status") != 0 {
					t.Fatal("transport retry opened a fleet-read Problem")
				}
				event(3, "item.completed", failed)
				event(3, "item.completed", failed)
				if readDefectProblems("gap:fleet-read:execution_status") != 1 {
					t.Fatal("distinct calls did not open exactly one per-tool gap:fleet-read Problem")
				}
				var fleetReadData []byte
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM problem WHERE cause='gap:fleet-read:execution_status' AND state='open'`).Scan(&fleetReadData); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(fleetReadData), run) {
					t.Fatalf("execution id missing from gap:fleet-read data: %s", string(fleetReadData))
				}
				closedUpdate := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__problem_update","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"The problem is closed\",\"statusCode\":409}"}]}}]}}`)
				event(4, "item.completed", closedUpdate)
				event(5, "item.completed", closedUpdate)
				closedLookup := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__agent_tool_result","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"The problem is closed\",\"statusCode\":409,\"tool\":\"problem_update\"}"}]}}]}}`)
				event(6, "item.completed", closedLookup)
				event(7, "item.completed", closedLookup)
				if readProblems("fleet-refused:problem_update") != 0 || readProblems("fleet-refused:agent_tool_result") != 0 {
					t.Fatal("closed problem_update conflict opened a run Problem")
				}
				forbiddenUpdate := json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"mcp__fleet__problem_update","state":"failed","output":{"content":[{"type":"text","text":"{\"error\":\"Coordinator rejected delegation\",\"message\":\"Only the problem's owner bot or the owner acts on it\",\"statusCode\":403}"}]}}]}}`)
				event(8, "item.completed", forbiddenUpdate)
				event(9, "item.completed", forbiddenUpdate)
				if readProblems("fleet-refused:problem_update") != 1 {
					t.Fatal("repeated owner refusal on problem_update did not open a run Problem")
				}
				event(10, "item.completed", json.RawMessage(`{"fleetNormalized":{"blocks":[{"kind":"tool","name":"fileChange","state":"completed"}]}}`))
				event(11, "worktree.observation", runWorkSample("turn", head, digest))
				if readProblems("unobserved-edit") != 1 {
					t.Fatal("claimed edit without a host effect did not open a Problem")
				}
			case "closed-unmerged-delivery", "open-delivery":
				stage := "closed"
				if tc.name == "open-delivery" {
					stage = "pr_open"
				}
				proof := doc{"url": "https://gitlab.example/g/r/-/merge_requests/240", "repo": "g/r", "stage": stage,
					"number": 240, "headSha": head, "delivered": false, "mergedAt": ""}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					SELECT id,project_id,$2::jsonb,'k' FROM task WHERE id=$1`, task, jsonBytes(proof))
			case "open-question", "answered-question":
				state := "open"
				if tc.name == "answered-question" {
					state = "answered"
				}
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,session_id,text,asked_by,state)
					VALUES($1,'agent_question',$2,$3,$4,'Continue?','agent',$5)`, newID(), task, run, session, state)
			case "diagnostic-result", "diagnostic-review-result", "review-paper-only":
				name := "diagnosis.md"
				if tc.name != "diagnostic-result" {
					name = "code-review-T-FLT-754.md"
				}
				if tc.name == "diagnostic-review-result" {
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"resultOnly":true}' WHERE id=$1`, task)
				}
				lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,content_hash,media_type,size)
					VALUES($1,$2,$3,$5,'prod','stored','original',$4,'text/markdown',1)`, newID(), run, task, digest, name)
			case "diagnostic-edit-only":
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"resultOnly":true}' WHERE id=$1`, task)
				fallthrough
			case "host-edit":
				exit.WorktreeDigest = new(strings.Repeat("c", 64))
				exit.ChangedFiles = new(int64(1))
			case "site-reference", "missing-capability", "missing-capability-task", "missing-capability-livecheck", "missing-capability-unobserved":
				// Each case reaches the run's browser need by its own route; the snapshot is the same.
				switch tc.name {
				case "site-reference":
					lifecycleSQL(t, e, `UPDATE task SET expected_outcome='Past incident on dev-next.' WHERE id=$1`, task)
				case "missing-capability":
					lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"siteTargetId":"dev-next"}' WHERE id=$1`, session)
				case "missing-capability-task", "missing-capability-unobserved":
					// T-FLT-1130: the task declares the browser; its session names no site target.
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"requiredCapabilities":["browser"]}' WHERE id=$1`, task)
				case "missing-capability-livecheck":
					// T-FLT-1130: the task's live check names a declared site target; no session target, no explicit field.
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"liveCheck":"Verify the result on dev-next."}' WHERE id=$1`, task)
				}
				if tc.name == "missing-capability-unobserved" {
					exit.State = "unavailable" // the worktree sample failed; the browser denial still decides the outcome
				}
				lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('agentConfig','{"id":"coding-worker-codex"}'::jsonb,
					'projectSnapshot',jsonb_build_object('settings',jsonb_build_object('execution',
					jsonb_build_object('tools',jsonb_build_array('browser'),'profiles',jsonb_build_array('coding-worker')),
					'agentSiteAccess',jsonb_build_object('mode','web','targets',jsonb_build_array(jsonb_build_object('id','dev-next')))))) WHERE id=$1`, run)
			case "host-commit":
				exit.Head = new(strings.Repeat("d", 40))
			case "host-unavailable":
				exit.State = "unavailable"
			case "open-handoff", "finished-handoff", "handoff-chain":
				// The worker started a helper conversation and ended its turn waiting for it.
				state := "running"
				if tc.name == "finished-handoff" {
					state = "succeeded"
				}
				if tc.name == "handoff-chain" {
					// The previous turn of this conversation already passed on its own helper.
					previous := newID()
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
						VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
						'{"runHealth":{"handoff":true}}')`, previous, task, session, testOwnerEmail)
					lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				}
				helper := newID()
				lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, run)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at)
					VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,now())`, newID(), state, helper, testOwnerEmail)
			case "earlier-helper-open", "earlier-helper-new-helper", "earlier-helper-owner-message", "earlier-helper-defect":
				// The worker passed on its helper conversation; this child-result wake
				// acknowledges another helper while that one still works.
				worker := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
					'{"runHealth":{"handoff":true}}')`, worker, task, session, testOwnerEmail)
				lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				if tc.name != "earlier-helper-owner-message" {
					// An owner's message answered with no change carries no automation source.
					lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"automationSource":"builtin:child-result"}' WHERE id=$1`, run)
				}
				starters := []string{worker}
				if tc.name == "earlier-helper-new-helper" {
					starters = append(starters, run) // this wake starts yet another helper
				}
				helperState, helperWait, helperData := "running", "", `{}`
				if tc.name == "earlier-helper-defect" {
					// The other helper cannot place until someone repairs its host.
					helperState, helperWait, helperData = "preparing", "placement", `{"placementDefect":true}`
				}
				for _, by := range starters {
					helper := newID()
					lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, by)
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,started_at,wait_reason,data)
						VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,now(),nullif($5,''),$6::jsonb)`,
						newID(), helperState, helper, testOwnerEmail, helperWait, helperData)
				}
			case "session-delivered", "other-session-delivered", "session-rework", "session-failed-report", "session-rejected",
				"session-delivered-pr-task", "session-delivered-artifact-rules":
				switch tc.name {
				case "session-delivered-pr-task":
					lifecycleSQL(t, e, `UPDATE task SET result_destination='The reviewed pull request' WHERE id=$1`, task)
				case "session-delivered-artifact-rules":
					lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"artifacts":["walkthrough*.md"]}' WHERE id=$1`, task)
				}
				// An earlier run stored the result; this follow-up turn only acknowledged.
				where, outcome := session, "succeeded"
				if tc.name == "other-session-delivered" {
					where = newID()
					lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", where, task, testOwnerEmail)
				}
				if tc.name == "session-failed-report" {
					outcome = "failed"
				}
				earlier := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '1 hour',now()-interval '50 minutes',
					jsonb_build_object('report',jsonb_build_object('outcome',$5::text)))`, earlier, task, where, testOwnerEmail, outcome)
				lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
				if tc.name != "session-rework" {
					// A wake turn; an owner's rework message carries no automation source.
					lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"automationSource":"builtin:wake"}' WHERE id=$1`, run)
				}
				lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,content_hash,media_type,size)
					VALUES($1,$2,$3,'walkthrough.md','prod','stored','original',$4,'text/markdown',1)`, newID(), earlier, task, digest)
				if tc.name == "session-rejected" {
					lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,text,asked_by,state,answer)
						VALUES($1,'acceptance',$2,$3,'Accept?','fleet','answered','rejected')`, newID(), task, earlier)
				}
			}
			b := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{},
				ProcessClosed: &contract.HostEvent{Id: command + "-12", Seq: 12, Type: "process.closed", Timestamp: 1012,
					Data: jsonBytes(contract.ProcessClosed{ExitCode: new(int64), StdoutClosed: true, WorktreeObservation: exit})}}
			if status, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers); status != 200 {
				t.Fatalf("finish: %d %v", status, body)
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", run).Scan(&state); err != nil || state != tc.expected {
				t.Fatalf("state = %q, want %q (%v)", state, tc.expected, err)
			}
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
			if tc.name != "legacy-host" && (detail.RunWork == nil || !isTrue(detail.RunWork.Ended)) {
				t.Fatalf("task detail lost worktree evidence: %+v", detail.RunWork)
			}
			var page contract.TaskPageReply
			e.opInto(t, "task_page", doc{"limit": 100}, e.ownerHeaders(), &page)
			found := false
			for _, row := range page.Tasks {
				if row.Id == task {
					found = true
					if !same(row.RunWork, detail.RunWork) {
						t.Fatalf("Live and task detail disagree: %+v and %+v", row.RunWork, detail.RunWork)
					}
				}
			}
			if !found {
				t.Fatal("task did not appear in task_page")
			}
			if slices.Contains(missingCapabilityCases, tc.name) {
				// Automatic recovery spends no turn: the stall is recorded with its Problem and no new run starts.
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return recordTaskStallSignal(q, task, time.Now(), true)
				}); err != nil {
					t.Fatal(err)
				}
				var runs int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1 AND kind='agent_run'`, session).Scan(&runs); err != nil || runs != 1 {
					t.Fatalf("missing capability spent a recovery turn: %d runs (%v)", runs, err)
				}
				var problems int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND stall_stage='owner' AND data::text LIKE '%missing capability browser%' AND data::text LIKE '%'||$1||'%'`, task).Scan(&problems); err != nil || problems == 0 {
					t.Fatalf("no Problem names the missing capability: %d (%v)", problems, err)
				}
			}
			if state == "failed" && tc.name != "host-unavailable" {
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
					signals, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(time.Now(), &task))
					wantBlocker, wantReason := nothingDelivered, "Nothing delivered"
					if slices.Contains(missingCapabilityCases, tc.name) {
						wantBlocker, wantReason = missingCapabilityBlocker, "blocked: missing capability browser"
					}
					if err == nil && (len(signals) != 1 || signals[0].Blocker != wantBlocker || signals[0].Reason != wantReason) {
						return fmt.Errorf("wrong work-stall signal: %+v", signals)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// T-CBZ-150 (J1): the worker hands the walkthroughs to helper conversations
// and ends its turn, a wake turn stores the required report, and two more wake
// turns only acknowledge the helpers' results. The task offers the stored
// report for acceptance instead of waiting for recovery.
func TestRunWorkAcknowledgeTurnsKeepDeliveredResult(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	host := "pds18-native"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	task, session, worker := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, worker, "running")
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"visualImpact":"nonvisual"}',
		result_destination='Fleet artifact attached to this task (report-only; no merge request).' WHERE id=$1`, task)
	finish := func(run string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,harness='antigravity',data=data||'{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run, host)
		command := "start-" + run
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status) VALUES($1,$2,$3,'start','started')`, command, run, host)
		start := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
			Id: run + "-1", Seq: 1, Type: "worktree.observation", Timestamp: 1001, Data: jsonBytes(runWorkSample("start", head, digest)),
		}}}
		if code, body := e.callJSON(t, "POST", contract.RouteEvents.Path, start, headers); code != 200 {
			t.Fatalf("start sample: %d %v", code, body)
		}
		b := contract.Receipt{HostId: host, ExecutionId: run, CommandId: command, Status: "completed", Artifacts: []string{},
			ProcessClosed: &contract.HostEvent{Id: command + "-2", Seq: 2, Type: "process.closed", Timestamp: 1002,
				Data: jsonBytes(contract.ProcessClosed{ExitCode: new(int64), StdoutClosed: true, WorktreeObservation: runWorkSample("exit", head, digest)})}}
		if code, body := e.callJSON(t, "POST", contract.RouteReceipts.Path, b, headers); code != 200 {
			t.Fatalf("finish %s: %d %v", run, code, body)
		}
	}
	state := func(run string) string {
		t.Helper()
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM execution WHERE id=$1", run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	turn := func() string {
		t.Helper()
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,data)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now(),'{"automationSource":"builtin:wake"}')`, run, task, session, testOwnerEmail)
		return run
	}

	var helpers []string
	for range 2 {
		helper, helperRun := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, worker)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,parent_execution_id,directed_by,started_at)
			VALUES($1,'agent_run','running','confirmed',$2,$3,$4,now())`, helperRun, helper, worker, testOwnerEmail)
		helpers = append(helpers, helperRun)
	}
	finish(worker)
	if got := state(worker); got != "succeeded" {
		t.Fatalf("worker waiting on its helpers = %q, want succeeded", got)
	}
	// The open handoff is pending work: no acceptance while the helpers run.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	var early bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_result IS NOT NULL OR accepted_at IS NOT NULL FROM task WHERE id=$1`, task).Scan(&early); err != nil || early {
		t.Fatalf("acceptance offered while helpers run: %t, %v", early, err)
	}
	for _, helper := range helpers {
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1`, helper)
	}
	report, original := turn(), newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size)
		VALUES($1,$2,$3,'J1 signed-in walkthrough on next.md','prod','stored','original',true,$4,'text/markdown',1)`, original, report, task, digest)
	finish(report)
	acknowledged := []string{turn()}
	finish(acknowledged[0])
	acknowledged = append(acknowledged, turn())
	finish(acknowledged[1])
	for _, run := range append([]string{report}, acknowledged...) {
		if got := state(run); got != "succeeded" {
			t.Fatalf("turn %s = %q, want succeeded", run, got)
		}
	}

	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, task) }); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	var completed contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &completed)
	if completed.State != "completed" || !slices.Equal(completed.AcceptedArtifactIds, []string{original}) ||
		completed.AcceptanceEvidence == nil || completed.AcceptanceEvidence.AutomaticBy == nil {
		t.Fatalf("acknowledgement turns displaced the evidence-only result: %+v", completed)
	}
}

// The acknowledged result stands only while nothing contradicts it: not after a
// rejection, a failed report, an owner's rework turn or a task that delivers
// through a branch or PR. Artifact rules on the task do not block it.
func TestSessionDeliveredResultSelection(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name     string
		selected bool
	}{
		{"acknowledged", true}, {"artifact-rules", true}, {"rejected", false},
		{"failed-report", false}, {"rework-turn", false}, {"pr-task-later-commit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, report := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, report, "succeeded")
			requirements, destination, outcome := `{"visualImpact":"nonvisual"}`, "Fleet artifact attached to this task.", "succeeded"
			switch tc.name {
			case "artifact-rules":
				requirements = `{"visualImpact":"nonvisual","artifacts":["walkthrough-*.md"]}`
			case "pr-task-later-commit":
				destination = "The reviewed pull request"
			case "failed-report":
				outcome = "failed"
			}
			lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2,result_destination=$3 WHERE id=$1`, task, requirements, destination)
			lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome',$2::text)) WHERE id=$1`, report, outcome)
			lifecycleSQL(t, e, `INSERT INTO artifact(id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size)
				VALUES($1,$2,$3,'walkthrough-j1.md','prod','stored','original',true,$4,'text/markdown',1)`, newID(), report, task, strings.Repeat("b", 64))
			if tc.name == "rejected" {
				lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,execution_id,text,asked_by,state,answer)
					VALUES($1,'acceptance',$2,$3,'Accept?','fleet','answered','rejected')`, newID(), task, report)
			}
			source, health := `"builtin:wake"`, `{}`
			if tc.name == "rework-turn" {
				source = `null`
			}
			if tc.name == "pr-task-later-commit" {
				health = `{"work":{"state":"observed","lastChange":"commit"}}`
			}
			follow := newID()
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at,data)
				VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now(),jsonb_build_object('report','{"outcome":"succeeded"}'::jsonb,
				'automationSource',$5::jsonb,'runHealth',$6::jsonb))`, follow, task, session, testOwnerEmail, source, health)
			var got taskAcceptanceResult
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				got, _ = acceptanceResult(q, task, false, false, true)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if (got.id == report) != tc.selected {
				t.Fatalf("selected %q; want the report run selected=%v", got.id, tc.selected)
			}
		})
	}
}

// A helper conversation a task run started holds back the task's offer while
// it is preparing, running or waiting, however long a passing placement wait
// lasts. Only a run held by a defect-class placement cause releases it.
func TestHelperConversationPendingWork(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, state, wait string
		defect            bool
		pending           bool
	}{
		{"running", "running", "", false, true}, {"waiting", "waiting", "", false, true},
		{"preparing-passing-wait", "preparing", "placement", false, true},
		{"preparing-defect-wait", "preparing", "placement", true, false},
		{"finished", "succeeded", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			helper := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,created_by_execution_id) VALUES($1,$2,$3)`, helper, testOwnerEmail, run)
			data := `{}`
			if tc.defect {
				data = `{"placementDefect":true}`
			}
			// A passing wait can last for hours: the run was created long ago.
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,wait_reason,data,started_at)
				VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,nullif($5,''),$6::jsonb,now()-interval '3 hours')`,
				newID(), tc.state, helper, testOwnerEmail, tc.wait, data)
			var pending bool
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				pending, err = q.db().TaskHasPendingWork(q.ctx(), &task)
				return err
			}); err != nil || pending != tc.pending {
				t.Fatalf("pending = %v, want %v (%v)", pending, tc.pending, err)
			}
		})
	}
}

// Only a defect-class placement cause marks a wait as needing a fix: every
// registered code, by its class.
func TestPlacementDefectWait(t *testing.T) {
	defects := 0
	for _, def := range refusalRegistryList {
		want := def.Class == ClassDefect
		if want {
			defects++
		}
		if got := placementDefectCode(def.Code); got != want {
			t.Errorf("placementDefectCode(%s) = %v, want %v (class %s)", def.Code, got, want, def.Class)
		}
	}
	if defects == 0 {
		t.Fatal("no defect-class refusal codes registered")
	}
}

// The defect rule reads the same routes as the stall: no route at all needs a
// fix, and a held continuation home is the only route that counts. The held
// case is tested here, not through dispatchRun: the fixture has no executor
// that keeps a conversation home across turns, so dispatchChoice never holds one.
func TestPlacementDefectWaitRoutes(t *testing.T) {
	defect := func(host string) *candidate {
		return &candidate{Host: host, Cause: "host:" + host + ":start-access", Skipped: host + " lacks start-access-v1"}
	}
	offline := &candidate{Host: "other", Cause: "host:other:offline", Skipped: "other is offline"}
	if !placementDefectWait(nil) {
		t.Error("no candidate is not a defect wait")
	}
	home := defect("home")
	home.isHome = true
	cs := []*candidate{offline, home}
	_, _, held := dispatchChoice(cs)
	if held != home {
		t.Fatalf("dispatchChoice held %v, want the home", held)
	}
	if !placementDefectWait(stallCandidates(cs, held)) {
		t.Error("a held home refused for a defect is not a defect wait")
	}
	if placementDefectWait(stallCandidates(cs, nil)) {
		t.Error("an offline route counts as a defect wait")
	}
}

var missingCapabilityCases = []string{"missing-capability", "missing-capability-task", "missing-capability-livecheck", "missing-capability-unobserved"}

func TestStaticPlacementRefusals(t *testing.T) {
	missing := &candidate{Host: "pds18-native", Cause: "host:pds18-native:path-missing", Skipped: "missing path"}
	mac := &candidate{Host: "owner-mac", Cause: "host:owner-mac:roots:repo", Skipped: "missing root"}
	for _, tc := range []struct {
		name       string
		candidates []*candidate
		want       bool
	}{
		{"all paths", []*candidate{missing, mac}, true},
		{"busy alternate", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:overloaded", Skipped: "busy"}}, false},
		{"browser wait", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:tool:browser", Skipped: "browser unavailable"}}, false},
		{"eligible alternative", []*candidate{missing, {Host: "owner-mac"}}, false},
		{"no host", nil, false},
		{"excluded host beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}, missing}, true},
		{"only excluded hosts", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}}, false},
		{"start access", []*candidate{{Host: "old", Cause: "host:old:start-access", Skipped: "old lacks start-access-v1"}}, true},
		{"workspace key", []*candidate{{Host: "old", Cause: "host:old:workspace-version", Skipped: "old lacks workspace-key-v1"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := staticPlacementRefusals(tc.candidates); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
