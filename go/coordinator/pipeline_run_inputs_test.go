package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

// pipeline_run inputs: each path is a distinct relative file path outside Fleet's reserved folders, checked before any
// artifact read.
func TestPipelineRunInputPaths(t *testing.T) {
	for _, bad := range [][]contract.PipelineRunInput{
		{{Path: "../passport.jpg", ArtifactId: new("a")}},
		{{Path: "/etc/passwd", ArtifactId: new("a")}},
		{{Path: "__fleet_control/pipeline.json", ArtifactId: new("a")}},
		{{Path: "", ArtifactId: new("a")}},
		{{Path: "a.jpg", ArtifactId: new("a")}, {Path: "a.jpg", ArtifactId: new("b")}},
	} {
		if _, _, err := pipelineRunInputs(&Request{}, "dam", bad); err == nil {
			t.Fatalf("inputs %v must be refused", bad)
		}
	}
	if out, refs, err := pipelineRunInputs(&Request{}, "dam", nil); err != nil || len(out) != 0 || len(refs) != 0 {
		t.Fatalf("no inputs: %v %v %v", out, refs, err)
	}
}

// Requirement: pipeline_run with an input by reference answers its run in preparing before any file is read; the read
// runs on the input-refs queue, and a file that cannot be read fails the run with input:<path>: <reason> in its result,
// with the staging time on the run. A retried requestId answers the same run and reads nothing. Risk: a slow server
// holds the request past the client's and Cloudflare's timeouts and the run is never created (2026-11-27).
func TestPipelineRunRefStagedAfterAnswer(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, sql := range []string{
		`INSERT INTO access_server (id, address) VALUES ('pds9', '10.0.0.9')`,
		`INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload)
		 VALUES ('ag-files', 'desiign', 'pds9', 'files', 'read', 'ready', 'g1', 'agent:worker', '{"connection": "desiign-files"}')`,
	} {
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	reads := 0
	pipelineRefFetch = func(_ context.Context, _ *App, _, input string, _ contract.PipelineRunRef, _ string) (string, refFile, error) {
		reads++
		return "", refFile{}, refInputError(400, input, "file-refused: no such file")
	}
	t.Cleanup(func() { pipelineRefFetch = pipelineRefRead })
	body := doc{"projectId": "desiign", "requestId": "ref-async", "query": "read", "wait": false,
		"inputs": []doc{{"path": "a.pdf", "ref": doc{"connection": "desiign-files", "path": "/srv/a.pdf"}}}}
	var run, again struct {
		ID     string `json:"id"`
		State  string `json:"state"`
		Result *struct {
			Error *pipelineStepError `json:"error"`
		} `json:"result"`
		InputRefs []pipelineInputRef `json:"inputRefs"`
	}
	e.opInto(t, "pipeline_run", body, e.ownerHeaders(), &run)
	if run.State != "preparing" || reads != 0 || len(run.InputRefs) != 1 || run.InputRefs[0].File != "/srv/a.pdf" {
		t.Fatalf("answer %+v after %d reads, want preparing with the ref as asked and no read", run, reads)
	}
	var key string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM pipeline_input_ref WHERE run_id=$1`, run.ID).Scan(&key); err != nil {
		t.Fatalf("the ref waits on no queue row: %v", err)
	}
	if err := kitOf(e.app).runOne(e.ctx, "input-refs", &kitClaim{Key: key, Guard: []any{int32(0)}}); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "pipeline_get", doc{"runId": run.ID}, e.ownerHeaders(), &again)
	if again.State != "failed" || again.Result == nil || again.Result.Error == nil || again.Result.Error.Message != "input:a.pdf: file-refused: no such file" ||
		len(again.InputRefs) != 1 || again.InputRefs[0].StageMs == nil || reads != 1 {
		t.Fatalf("after staging %+v (%d reads), want failed with the input's message and its staging time", again, reads)
	}
	e.opInto(t, "pipeline_run", body, e.ownerHeaders(), &again)
	if again.ID != run.ID || reads != 1 {
		t.Fatalf("retry answered %s after %d reads, want %s and no new read", again.ID, reads, run.ID)
	}
}

// A promoted method carries its overrides (the Lab variant's profile): pipeline_run reads them from the catalogue.
func TestPipelineCatalogueMethodOverrides(t *testing.T) {
	var c pipelineCatalogue
	raw := `{"recommendedMethod":"m","methods":[{"id":"m","pipeline":"doc-recognize-agent.json","overrides":{"profile":"doc-reader-codex"}}]}`
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	var o pipelineOverrides
	if err := json.Unmarshal(c.Methods[0].Overrides, &o); err != nil || o.Profile != "doc-reader-codex" {
		t.Fatalf("method overrides lost: %s %v", c.Methods[0].Overrides, err)
	}
}

// The public operations launch and rerun primary task work. The test acts as a
// host at the receipt boundary and uses the real pipeline runner and acceptance reducer.
func TestPrimaryTaskPipelineHTTP(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldEvery := pipelineEvery
	pipelineEvery = 0 // Resume must wake the pipeline even when periodic looks are disabled.
	t.Cleanup(func() { pipelineEvery = oldEvery })
	const project, host, definition = "hello-world", "pipeline-task-host", "task-result-fixture"
	owner := e.ownerHeaders()
	const memberEmail = "member@trial.test"
	lifecycleSQL(t, e, "INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1, 'project', $2)", memberEmail, project)
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = memberEmail
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case http.MethodPut:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(store.Close)
	oldDir, oldLocations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldDir, oldLocations })
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "task-result-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('task-result-store',$1,'fleet',$2,'reachable')`, host, store.URL)
	files, broken := shippedDefinitions()
	files = append(files, definitionFile{"pipeline", definition, "fixtures/pipeline.json", []byte(`{"id":"task-result-fixture","version":2,"steps":[{"id":"first","kind":"script","command":"true","host":"pipeline-task-host"},{"id":"result","kind":"script","command":"true","host":"pipeline-task-host"}]}`)})
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return reconcileDefinitions(q, files, broken, "test") }); err != nil {
		t.Fatal(err)
	}
	var task, other contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Primary pipeline", "completionRequirements": doc{"artifacts": []string{"output.json"}, "acceptance": "human"}}, owner, &task)
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Other task"}, owner, &other)
	body := doc{"projectId": project, "taskId": task.Id, "pipelineId": definition, "requestId": "run-task-pipeline"}
	var launch, replay contract.PipelineRunCreateReply
	e.opInto(t, "pipeline_run_create", body, member, &launch)
	e.opInto(t, "pipeline_run_create", body, member, &replay)
	if launch.RunId != replay.RunId {
		t.Fatal("launch replay changed run identity")
	}
	body["taskId"] = other.Id
	if status, reply := e.callJSON(t, "POST", "/api/ops/pipeline_run_create", body, member); status != 409 {
		t.Fatalf("the request identity allowed a different task: %d %v", status, reply)
	}
	body["requestId"], body["projectId"] = "wrong-task-project", "desiign"
	if status, reply := e.callJSON(t, "POST", "/api/ops/pipeline_run_create", body, owner); status != 403 {
		t.Fatalf("cross-project task binding: %d %v", status, reply)
	}
	tick := func(id string) {
		t.Helper()
		if err := kitOf(e.app).runOne(e.ctx, "pipeline", &kitClaim{Key: id, Guard: []any{int32(0)}}); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() []contract.Command {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/hosts/poll", doc{"platform": "linux", "load": testPlacementLoad(), "capabilities": []string{}, "stores": []string{}, "problems": []string{}}, hostHeaders)
		if code != 200 {
			t.Fatalf("host poll: %d %v", code, reply)
		}
		var commands []contract.Command
		if err := json.Unmarshal(jsonBytes(reply["commands"]), &commands); err != nil {
			t.Fatal(err)
		}
		return commands
	}
	script := func() contract.Command {
		t.Helper()
		commands := poll()
		for _, cmd := range commands {
			if cmd.Kind() == string(contract.CommandKindScript) {
				return cmd
			}
		}
		t.Fatalf("host did not receive its script: %+v", commands)
		return contract.Command{}
	}
	noScript := func() {
		t.Helper()
		for _, cmd := range poll() {
			if cmd.Kind() == string(contract.CommandKindScript) {
				t.Fatalf("paused task handed out a new script: %+v", cmd)
			}
		}
	}
	taskAction := func(action string) {
		t.Helper()
		e.opInto(t, "task_update", doc{"taskId": task.Id, "action": action}, owner, &contract.TaskDetail{})
	}
	read := func(id string) contract.PipelineRunReply {
		t.Helper()
		var run contract.PipelineRunReply
		e.opInto(t, "pipeline_get", doc{"runId": id}, owner, &run)
		return run
	}
	receipt := func(command contract.Command, status contract.ReceiptStatus) {
		t.Helper()
		r := contract.Receipt{HostId: host, CommandId: command.Id(), ExecutionId: command.ExecutionId(), Status: status, Artifacts: []string{}}
		if status == contract.ReceiptStatusFailed {
			r.Error = ptr("synthetic script exited with status 1")
		}
		if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, r, hostHeaders); code != 200 {
			t.Fatalf("receipt %s: %d %v", status, code, reply)
		}
	}
	assertPending := func(id string, index int) {
		t.Helper()
		run := read(id)
		if run.State != "running" || run.Plan == nil || run.Plan.Entries[index].Activation != contract.PipelineActivationPending {
			t.Fatalf("paused pipeline advanced step %d: %+v", index, run.Plan)
		}
		noScript()
	}
	questions := func(kind string) []contract.QuestionRow {
		t.Helper()
		var reply contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"taskId": task.Id, "state": "open", "kind": kind}, owner, &reply)
		return reply.Questions
	}
	taskAction("pause")
	tick(launch.RunId)
	assertPending(launch.RunId, 0)
	taskAction("resume")
	var due bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT next_attempt_at<=now() FROM pipeline_work WHERE run_id=$1`, launch.RunId).Scan(&due); err != nil || !due {
		t.Fatalf("task resume did not wake the pipeline: due=%t err=%v", due, err)
	}

	// Pause after selection but before the input preparation callback returns.
	claim := &kitClaim{Key: launch.RunId, Guard: []any{int32(0)}}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return pipelineWorkStep(q, time.Now(), claim)
	}); err != nil || claim.Call == nil {
		t.Fatalf("pipeline input preparation: %v", err)
	}
	taskAction("pause")
	claim.Result = claim.Call(e.ctx)
	if err := kitOf(e.app).runOne(e.ctx, "pipeline", claim); err != nil {
		t.Fatal(err)
	}
	noScript()
	taskAction("resume")

	e.opInto(t, "balance_set", doc{"item": doc{"kind": "host", "id": host}, "field": "intake", "value": "out"},
		owner, &contract.BalanceSetReply{})
	tick(launch.RunId)
	waiting := read(launch.RunId)
	if waiting.State != "running" || waiting.Plan.Entries[0].Execution == nil ||
		waiting.Plan.Entries[0].Execution.State != contract.ExecutionStateWaiting ||
		deref(waiting.Plan.Entries[0].Execution.WaitDetail) != host+" is paused" {
		t.Fatalf("script did not retain its pipeline and placement wait: %+v", waiting.Plan)
	}
	noScript()
	e.opInto(t, "hosts_update", doc{"id": host, "intake": "all"}, owner, &contract.HostsUpdateReply{})
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT next_attempt_at<=now() FROM pipeline_work WHERE run_id=$1`, launch.RunId).Scan(&due); err != nil || !due {
		t.Fatalf("host intake did not wake the waiting script: due=%t err=%v", due, err)
	}

	tick(launch.RunId)
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "host", "id": host}, "field": "intake", "value": "out"},
		owner, &contract.BalanceSetReply{})
	noScript()
	waiting = read(launch.RunId)
	if waiting.State != "running" || waiting.Plan.Entries[0].Execution == nil ||
		waiting.Plan.Entries[0].Execution.State != contract.ExecutionStateWaiting ||
		waiting.Plan.Entries[0].Execution.NativeExecutionId != nil {
		t.Fatalf("script reservation was not retired before first handoff: %+v", waiting.Plan)
	}
	e.opInto(t, "hosts_update", doc{"id": host, "intake": "all"}, owner, &contract.HostsUpdateReply{})

	tick(launch.RunId)
	taskAction("pause")
	noScript() // A prepared command stays pending until the task resumes.
	taskAction("resume")
	first := script()
	receipt(first, contract.ReceiptStatusStarted)
	receipt(first, contract.ReceiptStatusFailed)
	tick(launch.RunId)
	runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
	if len(questions("acceptance")) != 0 || len(questions("operator_decision")) != 0 {
		t.Fatalf("failed pipeline produced questions: acceptance=%+v operator=%+v", questions("acceptance"), questions("operator_decision"))
	}
	assertTaskRecoveryProblem(t, e, task.Id, "run_failed", "failed")
	rerun := func(id, mode, request string) contract.PipelineRerunReply {
		t.Helper()
		var reply, duplicate contract.PipelineRerunReply
		body := doc{"runId": id, "mode": mode, "requestId": request}
		e.opInto(t, "pipeline_rerun", body, owner, &reply)
		e.opInto(t, "pipeline_rerun", body, owner, &duplicate)
		if reply.RunId == id || reply.RunId != duplicate.RunId {
			t.Fatalf("unexpected rerun identities source=%s rerun=%s replay=%s", id, reply.RunId, duplicate.RunId)
		}
		return reply
	}
	result := func(id string) string {
		t.Helper()
		var run contract.PipelineRunReply
		e.opInto(t, "pipeline_get", doc{"runId": id}, owner, &run)
		if run.State != "succeeded" || deref(run.TaskId) != task.Id || run.ParentExecutionId != nil || run.CanonicalResult == nil {
			t.Fatalf("expected a primary run with a canonical result, got state=%s task=%v parent=%v result=%+v", run.State, run.TaskId, run.ParentExecutionId, run.CanonicalResult)
		}
		var td contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task.Id}, owner, &td)
		if td.Delivered == nil || deref(td.Delivered.ExecutionId) != id || !slices.Equal(td.Delivered.ArtifactIds, []string{run.CanonicalResult.Artifact.ArtifactId}) {
			status, reply := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": task.Id}, owner)
			t.Fatalf("wrong pipeline result delivered state: %+v, explicit request=%d %v; expected %s", td.Delivered, status, reply, run.CanonicalResult.Artifact.ArtifactId)
		}
		return deref(td.Delivered.ExecutionId)
	}
	success := rerun(launch.RunId, "all", "rerun-failed-primary")
	tick(success.RunId)
	inFlight := script()
	taskAction("pause")
	if again := script(); again.Id() != inFlight.Id() {
		t.Fatalf("pause replaced an in-flight command: %s, %s", inFlight.Id(), again.Id())
	}
	receipt(inFlight, contract.ReceiptStatusStarted)
	receipt(inFlight, contract.ReceiptStatusCompleted)
	tick(success.RunId)
	tick(success.RunId)
	assertPending(success.RunId, 1)
	taskAction("resume")
	tick(success.RunId)
	final := script()
	if final.Id() == inFlight.Id() {
		t.Fatal("resume reissued the completed step")
	}
	receipt(final, contract.ReceiptStatusStarted)
	receipt(final, contract.ReceiptStatusCompleted)
	tick(success.RunId)
	tick(success.RunId)
	runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
	previousOffer := result(success.RunId)
	reused := rerun(success.RunId, "failed", "replay-verified-primary")
	if !slices.Equal(reused.Reused, []string{"first", "result"}) {
		t.Fatalf("expected the verified final step to be reused: %+v", reused)
	}
	tick(reused.RunId)
	runLifecycleWake(t, e, "task:"+task.Id, time.Now().Add(time.Second))
	currentOffer := result(reused.RunId)
	if currentOffer == previousOffer {
		t.Fatal("rerun replaced the artifact's offered execution in place")
	}
	var accepted contract.TaskAcceptReply
	e.opInto(t, "task_accept", doc{"taskId": task.Id}, owner, &accepted)
	if accepted.State != contract.TaskStateCompleted {
		t.Fatalf("pipeline task did not complete on accept: %+v", accepted)
	}
}

func TestPipelineDraftLaunchHTTPReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pipeline, project = "doc-recognize-agent", "hello-world"
	owner := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Draft pipeline replay"}, owner, &task)
	draft := func(description string) {
		t.Helper()
		content := doc{"id": pipeline, "version": 2, "description": description,
			"steps": []doc{{"id": "result", "kind": "script", "command": "true"}}}
		e.opInto(t, "definition_draft_put", doc{"kind": "pipeline", "id": pipeline, "baseRevision": 1,
			"content": doc{"pipeline": content}}, owner, &contract.DefinitionDraftPutReply{})
	}
	draft("original draft")
	body := doc{"pipelineId": pipeline, "projectId": project, "taskId": task.Id, "requestId": "draft-launch",
		"draft": true, "example": doc{"input": "original"}}
	var first, replay contract.PipelineRunCreateReply
	e.opInto(t, "pipeline_run_create", body, owner, &first)
	draft("edited draft")
	e.opInto(t, "pipeline_run_create", body, owner, &replay)
	if replay.RunId != first.RunId {
		t.Fatalf("draft edit changed replay identity: %s, %s", first.RunId, replay.RunId)
	}
	conflict := func(key string, changed any) {
		t.Helper()
		old := body[key]
		body[key] = changed
		status, reply := e.callJSON(t, "POST", "/api/ops/pipeline_run_create", body, owner)
		body[key] = old
		if status != 409 || reply["message"] != "Request identity conflict" {
			t.Fatalf("changed %s: HTTP %d %v", key, status, reply)
		}
	}
	conflict("example", doc{"input": "changed"})
	conflict("exampleArtifactId", "changed-input-artifact")
	conflict("overrides", doc{"prompt": "changed"})
	conflict("draft", false)
	body = doc{"pipelineId": pipeline, "projectId": project, "requestId": "stored-launch"}
	e.opInto(t, "pipeline_run_create", body, owner, &contract.PipelineRunCreateReply{})
	conflict("draft", true)
}
