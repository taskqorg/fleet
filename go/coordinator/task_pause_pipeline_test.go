package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"fleet/contract"
)

// A nested reviewer carries task attribution for convergence and spend, while its
// pipeline owns placement and first handoff. A primary pipeline still honors Pause.
func TestPipelineReviewerPauseFollowsPipelineOwner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nested     bool
		pauseEarly bool
	}{
		{name: "nested reviewer places while parent task paused", nested: true, pauseEarly: true},
		{name: "nested prepared reviewer hands out while parent task paused", nested: true},
		{name: "primary prepared reviewer waits for resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
			const project, host = "c02-review-pipeline", "c02-pipeline-host"
			owner := e.ownerHeaders()
			e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
				"settings": doc{"id": project, "name": "C02 pipeline reviewer", "roles": doc{"reviewer": codexReviewProfile},
					"contextFiles": []string{"rules.md"}, "subscriptions": []string{"c02-review-account"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented reviewer pipeline fixture."}},
			}}, owner, new(projectWriteResult))
			var task contract.TaskDetail
			e.opInto(t, "task_create", doc{"requestId": project + "-task", "projectId": project,
				"title": "Pipeline review source", "expectedOutcome": "Review the candidate."}, owner, &task)
			hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
			poll := func() []contract.Command {
				t.Helper()
				code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
					HostId: host, Platform: contract.PlatformLinux,
					Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
					Load:         testPlacementLoad(),
				}, hostHeaders)
				var reply contract.PollReply
				if err := json.Unmarshal(jsonBytes(body), &reply); err != nil || code != http.StatusOK {
					t.Fatalf("host poll: HTTP %d, %v", code, err)
				}
				return reply.Commands
			}
			poll()
			e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 1}, owner, new(doc))
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
				VALUES ('c02-review-account','c02-review-account','codex',$1,'all',$2)`, testOwnerEmail,
				jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "review-login", "readiness": "ready",
					"models": []string{"gpt-6.2-sol"}}}}))

			request := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}
			options := pipelineStartOptions{ProjectID: ptr(project), draft: &pipelineDef{
				ID: "c02-review", Version: 2, Steps: []pipelineDefStep{
					{ID: "review", Kind: "agent", Profile: codexReviewProfile, Role: "reviewer", Prompt: jsonBytes("Review the invented candidate.")},
				},
			}}
			var parent string
			if tc.nested {
				var caller contract.SessionStartReply
				e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "requestId": "c02-parent",
					"profileId": "coding-worker", "text": "The caller starts a nested review."}, owner, &caller)
				parent, _ = jsonText(caller.ExecutionId)
				if parent == "" {
					t.Fatal("parent execution missing")
				}
				// Model the already running caller outside the sole reviewer slot. startRun
				// still derives and validates its project, task, session and actor lineage.
				lifecycleSQL(t, e, `UPDATE execution SET state='running',started_at=now() WHERE id=$1`, parent)
				request.agent = "execution:" + parent
			} else {
				options.primaryTaskID = task.Id
			}
			var runID string
			if err := e.appStore.Write(e.ctx, request, []string{GLOBAL}, func(q *Request) error {
				if err := apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack",
					Provider: "youtrack", Intake: "all", Tools: toolNames("youtrack"),
					Access: connAccess{Projects: []string{project}}}); err != nil {
					return err
				}
				run, err := startRun(q, options)
				if err == nil {
					runID = run.ID
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			read := func() *runRecord {
				t.Helper()
				var run *runRecord
				if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
					run, err = getRun(q, runID)
					return err
				}); err != nil || run == nil {
					t.Fatalf("reading pipeline %s: %v", runID, err)
				}
				return run
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				run, err := getRun(q, runID)
				if err != nil {
					return err
				}
				if err := run.selectStep(q, 0); err != nil {
					return err
				}
				if entry := run.entry(0); entry.ExecutionRef == nil {
					return fmt.Errorf("review step was not reserved: %s", jsonBytes(entry))
				}
				// Provide the prepared empty input result locally. The pipeline still
				// reserves, enqueues, prepares and hands off through production code.
				return pipelinePrepared(q, &kitClaim{Key: runID}, run, 0, new(pipelinePreparedInputs), nil)
			}); err != nil {
				t.Fatal(err)
			}
			run := read()
			execution := run.Steps[0].ExecutionID
			if execution == "" || run.ParentExecutionID != parent || (run.primaryTask() == "") != tc.nested {
				t.Fatalf("wrong pipeline lineage: native=%q parent=%q primaryTask=%q run=%s step=%+v", execution, run.ParentExecutionID, run.primaryTask(), run.State, run.Steps[0])
			}
			var reviewTask, pipeline string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(review_task_id,''),coalesce(data->>'pipelineRunId','')
				FROM execution WHERE id=$1`, execution).Scan(&reviewTask, &pipeline); err != nil || reviewTask != task.Id || pipeline != runID {
				t.Fatalf("wrong native reviewer attribution: reviewTask=%q pipeline=%q err=%v", reviewTask, pipeline, err)
			}
			action := func(value string) {
				t.Helper()
				e.opInto(t, "task_update", doc{"taskId": task.Id, "action": value}, owner, new(contract.TaskDetail))
			}
			if tc.pauseEarly {
				action("pause")
			}
			if err := e.app.dispatchRun(e.ctx, ""); err != nil {
				t.Fatal(err)
			}
			prepared := read().entry(0).Dispatch
			if prepared == nil || prepared.Phase != contract.PipelineDispatchPhasePrepared ||
				deref(prepared.NativeExecutionId) != execution || deref(prepared.HostId) != host || deref(prepared.CommandId) == "" {
				t.Fatalf("reviewer did not reach Prepared: %+v", prepared)
			}
			command := deref(prepared.CommandId)
			if !tc.pauseEarly {
				action("pause")
			}
			pollReviewer := func() string {
				t.Helper()
				for _, cmd := range poll() {
					if cmd.Start != nil && cmd.Start.ExecutionId == execution {
						return cmd.Start.Id
					}
				}
				return ""
			}
			if !tc.nested {
				if returned := pollReviewer(); returned != "" || read().entry(0).Dispatch.Phase != contract.PipelineDispatchPhasePrepared {
					t.Fatalf("primary pipeline handed out its Prepared start during Pause: %q", returned)
				}
				action("resume")
			}
			if got := pollReviewer(); got != command {
				t.Fatalf("poll returned %q, want existing Prepared command %q", got, command)
			}
			handed := read().entry(0).Dispatch
			if handed.Phase != contract.PipelineDispatchPhaseHandedOff || deref(handed.CommandId) != command {
				t.Fatalf("pipeline ledger did not retain handoff: %+v", handed)
			}
			if replayed := pollReviewer(); replayed != command || deref(read().entry(0).Dispatch.CommandId) != command {
				t.Fatalf("poll replay changed the handed-off command: %q, want %q", replayed, command)
			}
			replayLaunchReceipt(t, e, hostHeaders, host, command, execution, contract.ReceiptStatusStarted, "")
		})
	}
}
