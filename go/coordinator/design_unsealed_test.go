package main

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement (owner decision of 2026-11-30): the Fleet owner's recorded choice of an unsealed draft admits one
// writer with the named artifacts and an unsealed mark; nobody else can record it; a sealed answer after it wins.
func TestDesignUnsealedOwnerSelection(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const project, repo = "fleet", fleetDesignRepository
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "unsealed-design-project", "id": project, "content": doc{
		"settings":     doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented unsealed design fixture."}},
	}}, e.ownerHeaders(), &created)
	var task, other contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Build from a draft", "projectId": project, "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "visual"}, e.ownerHeaders(), &task)
	e.opInto(t, "task_create", doc{"title": "Another task", "projectId": project, "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &other)
	artifact := func(taskID, name, hash string) string {
		id := newID()
		exec("INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,state) VALUES ($1,$2,'prod',$3,9,'text/html',$4,$5,'stored')", id, project, strings.Repeat(hash, 64), name, taskID)
		return id
	}
	draft, source := artifact(task.Id, "owner-review/review selection.html", "a"), artifact(task.Id, "owner-review/../source.tar.gz", "b")
	foreign := artifact(other.Id, "foreign.html", "c")
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	as := func(person *Person, agent string, fn func(q *Request) error) error {
		return e.appStore.Write(e.ctx, &Request{app: e.app, person: person, agent: agent}, nil, fn)
	}
	wait := func(err error) string {
		var pending *designBuildWait
		if errors.As(err, &pending) {
			return pending.reason
		}
		return ""
	}
	session := newID()
	hostSecret := e.registerHost(t, "unsealed-host")
	exec("INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)", session, project, task.Id, testOwnerEmail)
	writer := func() string {
		id := newID()
		exec("INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running','unsealed-host',$2,$3,$4,'codex',now(),'{}','confirmed','{}')", id, project, session, task.Id)
		return id
	}
	var inputs []contract.InputArtifact
	var notice string
	claim := func(id, command string) error {
		return as(owner, "", func(q *Request) (err error) {
			inputs, notice, err = claimDesignInputs(q, task.Id, id, command, repo)
			return err
		})
	}
	first := writer()
	// An agent's sealed answer is recorded as its execution. Its authority is the principal the run acted for, read
	// even when the caller (the verifier, scoped to the fleet project) cannot see a projectless run.
	projectless, stranger := newID(), newID()
	exec("INSERT INTO execution (id,kind,state,host_id,directed_by,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running','unsealed-host',$2,'codex',now(),'{}','confirmed','{}')", projectless, testOwnerEmail)
	exec("INSERT INTO execution (id,kind,state,host_id,directed_by,harness,started_at,data,observation,config_ref) VALUES ($1,'agent_run','running','unsealed-host','builder@example.com','codex',now(),'{}','confirmed','{}')", stranger)
	scoped := &Person{Email: "verifier@example.com", Grants: []personGrant{{Kind: "project", ID: project}}}
	for answeredBy, want := range map[string]bool{
		testOwnerEmail: true, "execution:" + projectless: true, "execution:" + stranger: false,
		"execution:" + newID(): false, "builder@example.com": false, "": false,
	} {
		var got bool
		if err := as(scoped, "", func(q *Request) (err error) { got, err = designChosenWithAuthority(q, answeredBy); return err }); err != nil || got != want {
			t.Fatalf("chooser %q: authority %v, want %v (%v)", answeredBy, got, want, err)
		}
	}
	getSelection := func(taskID string, headers map[string]string) (int, doc) {
		t.Helper()
		return e.callJSON(t, "POST", "/api/ops/design_unsealed_get", doc{"taskId": taskID}, headers)
	}
	// T-FLT-289: only an authorized read can confirm absence. A hidden task and a missing task are opaque.
	missingCode, missing := getSelection(newID(), e.ownerHeaders())
	outsider := e.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	if code, hidden := getSelection(task.Id, outsider); code != 404 || missingCode != 404 || !reflect.DeepEqual(hidden, missing) {
		t.Fatalf("hidden and missing tasks must return the same 404: hidden %d %v, missing %d %v", code, hidden, missingCode, missing)
	}
	if code, absent := getSelection(task.Id, e.ownerHeaders()); code != 200 || absent["state"] != "absent" || absent["taskId"] != task.Id || len(absent) != 2 {
		t.Fatalf("visible task without a selection: %d %v", code, absent)
	}
	command := newID()
	exec("INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES ($1,$2,'unsealed-host',$3,'start','started','{}',true)", command, first, project)
	agentGet := func(taskID string) (int, doc) {
		t.Helper()
		return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: "unsealed-host", CommandId: command, ExecutionId: &first,
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": "design_unsealed_get", "arguments": doc{"taskId": taskID},
			}}),
		}, map[string]string{"Authorization": "Bearer " + hostSecret})
	}
	if code, receipt := agentGet(task.Id); code != 200 || !reflect.DeepEqual(receipt["result"], doc{
		"content": []any{doc{"type": "text", "text": string(jsonBytes(doc{"state": "absent", "taskId": task.Id}))}},
	}) {
		t.Fatalf("absence did not reach the host as a successful MCP result: %d %v", code, receipt)
	}
	if code, receipt := agentGet(newID()); code != 404 || !reflect.DeepEqual(receipt, missing) {
		t.Fatalf("missing task did not reach the host as a generic refusal: %d %v", code, receipt)
	}
	if got := wait(claim(first, "c1")); got != designWaitsForDesigner {
		t.Fatalf("a task without any decision did not wait for the designer's pictures: %q", got)
	}

	request := contract.DesignUnsealedSelectRequest{TaskId: task.Id, ArtifactIds: []string{draft, source}, Note: ptr("  Option one as drawn.  ")}
	var reply contract.DesignUnsealedSelectReply
	record := func(person *Person, agent string, r contract.DesignUnsealedSelectRequest) error {
		return as(person, agent, func(q *Request) (err error) { reply, err = selectUnsealedDesign(q, &r); return err })
	}
	for name, err := range map[string]error{
		"a run of the task itself":      record(owner, "execution:"+first, request),
		"a person who is not the owner": record(&Person{Email: "builder@example.com", Roles: []string{"architect"}}, "", request),
	} {
		var refused *HTTPError
		if !errors.As(err, &refused) || refused.Code != 403 {
			t.Fatalf("%s recorded an unsealed selection: %v", name, err)
		}
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_unsealed_select", doc{"taskId": task.Id, "artifactIds": []string{foreign}}, e.ownerHeaders()); code != 409 {
		t.Fatalf("an artifact of another task was selected: %d", code)
	}
	if got := wait(claim(first, "c1")); got != designWaitsForDesigner {
		t.Fatalf("a refused selection changed admission: %q", got)
	}

	e.opInto(t, "design_unsealed_select", request, e.ownerHeaders(), &reply)
	selection := reply.QuestionId
	if !reply.Unsealed || reply.State != "selected" || reply.Owner != testOwnerEmail || deref(reply.Note) != "Option one as drawn." ||
		len(reply.Artifacts) != 2 || reply.Artifacts[0].ArtifactId != draft || reply.Artifacts[1].Sha256 != strings.Repeat("b", 64) {
		t.Fatalf("wrong stored selection: %+v", reply)
	}
	e.opInto(t, "design_unsealed_select", request, e.ownerHeaders(), &reply)
	if reply.QuestionId != selection {
		t.Fatal("a retry recorded a second selection")
	}
	var row db.Question
	var audits int
	if err := as(owner, "", func(q *Request) (err error) {
		if row, err = q.db().TaskQuestion(q.ctx(), selection); err != nil {
			return err
		}
		return q.tx.QueryRow(q.ctx(), "SELECT count(*) FROM audit_log WHERE target=$1 AND field='designUnsealedSelection'", "task:"+task.Id).Scan(&audits)
	}); err != nil {
		t.Fatal(err)
	}
	if row.State != db.QuestionStateAnswered || deref(row.AnsweredBy) != testOwnerEmail || deref(row.AddressedTo) != testOwnerEmail ||
		!strings.HasPrefix(row.Text, "Design selection for ") || !strings.Contains(row.Text, "The designer took them in its own run") || audits != 1 {
		t.Fatalf("the selection is not a marked, audited owner decision: %+v, audits %d", row, audits)
	}

	if err := claim(first, "c1"); err != nil {
		t.Fatal(err)
	}
	prefix := "design-review/" + first + "/c1/"
	if len(inputs) != 2 || inputs[0] != (contract.InputArtifact{ArtifactId: draft, Path: prefix + "unsealed-1-review-selection.html"}) ||
		inputs[1] != (contract.InputArtifact{ArtifactId: source, Path: prefix + "unsealed-2-source.tar.gz"}) {
		t.Fatalf("writer inputs are not the selected artifacts: %+v", inputs)
	}
	for _, mark := range []string{"Design selection: the Fleet owner chose these pictures", "decision " + deref(row.Code) + ")", "The designer took them in its own run", "Owner note: Option one as drawn."} {
		if !strings.Contains(notice, mark) {
			t.Fatalf("writer notice lacks %q: %q", mark, notice)
		}
	}
	if got := wait(claim(writer(), "c2")); got != "Another execution is implementing this design" {
		t.Fatalf("two writers on one unsealed selection: %q", got)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_unsealed_select", doc{"taskId": task.Id, "artifactIds": []string{draft}}, e.ownerHeaders()); code != 409 {
		t.Fatalf("a replacement stranded the running writer: %d", code)
	}
	var read contract.DesignUnsealedSelectReply
	var now contract.TaskDetail
	e.opInto(t, "design_unsealed_get", doc{"taskId": task.Id}, e.ownerHeaders(), &read)
	e.opInto(t, "task_get", doc{"taskId": task.Id}, e.ownerHeaders(), &now)
	if read.QuestionId != selection || !read.Unsealed || read.State != "selected" || now.State != task.State {
		t.Fatalf("wrong read of the selection, or the record moved the task from %s to %s: %+v", task.State, now.State, read)
	}
	publish := func(id string) error {
		return as(owner, "", func(q *Request) error { return checkDesignPublication(q, task.Id, id, repo, "publish_draft", "") })
	}
	if err := publish(first); err != nil {
		t.Fatalf("the admitted writer cannot publish: %v", err)
	}
	if err := publish(newID()); err == nil {
		t.Fatal("an execution without the claim published")
	}
	exec("UPDATE artifact SET content_hash=$2 WHERE id=$1", source, strings.Repeat("d", 64))
	if got := wait(claim(first, "c3")); got != "Selected design evidence has changed" {
		t.Fatalf("a changed draft kept its admission: %q", got)
	}
	exec("UPDATE artifact SET content_hash=$2 WHERE id=$1", source, strings.Repeat("b", 64))

	// A sealed offer answered after the selection governs, with rework as with an option, also once it is replaced.
	sealed := newID()
	exec(`INSERT INTO question (id,kind,project_id,task_id,text,asked_by,addressed_to,data) VALUES ($1,'operator_decision',$2,$3,'Choose a design','execution:designer',$4,'{"designOffer":{"revision":1,"requestId":"r","digest":"x","request":{"repository":"github.com/taskqorg/fleet"}}}')`, sealed, project, task.Id, testOwnerEmail)
	if err := claim(first, "c4"); err != nil {
		t.Fatalf("an open sealed offer displaced the owner's selection: %v", err)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": sealed, "answer": designRework}, e.ownerHeaders()); code != 409 {
		t.Fatalf("a sealed answer took the admission from the running writer: %d", code)
	}
	exec("UPDATE question SET state='answered',answer=$2,answered_by=$3,answered_at=now() WHERE id=$1", sealed, designRework, testOwnerEmail)
	if got := wait(claim(first, "c5")); got != designWaitsForDesigner {
		t.Fatalf("sealed rework did not return the task to the designer: %q", got)
	}
	if err := publish(first); err == nil {
		t.Fatal("the writer published after sealed rework")
	}
	e.opInto(t, "design_unsealed_get", doc{"taskId": task.Id}, e.ownerHeaders(), &read)
	if read.State != "superseded" {
		t.Fatalf("an outranked selection still reads as %s", read.State)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/design_unsealed_select", doc{"taskId": task.Id, "artifactIds": []string{draft}}, e.ownerHeaders()); code != 409 {
		t.Fatalf("a new selection stranded the running writer after sealed rework: %d", code)
	}
	exec("UPDATE question SET answer='A' WHERE id=$1", sealed)
	var active db.Question
	if err := as(owner, "", func(q *Request) (err error) { _, active, err = activeDesignOffer(q, task.Id); return err }); err != nil || active.ID != sealed {
		t.Fatalf("a later sealed selection did not take precedence: %s, %v", active.ID, err)
	}
	exec(`INSERT INTO question (id,kind,project_id,task_id,text,asked_by,addressed_to,data) VALUES ($1,'operator_decision',$2,$3,'Choose a design','execution:designer',$4,'{"designOffer":{"revision":2,"requestId":"r2","digest":"x","request":{"repository":"github.com/taskqorg/fleet"}}}')`, newID(), project, task.Id, testOwnerEmail)
	if got := wait(claim(first, "c6")); got != designWaitsForOwner {
		t.Fatalf("a replacement offer revived the outranked unsealed selection: %q", got)
	}
}

// T-FLT-351: accepting a standalone draft releases the design wait without offering the designer's result.
func TestStandaloneDraftAcceptanceLeavesTaskForImplementation(t *testing.T) {
	e := openTestCoordinator(t, false)
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "standalone-draft-project", "id": "fleet", "content": doc{
		"settings":     doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented standalone draft fixture."}},
	}}, e.ownerHeaders(), &project)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Implement the selected draft", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "visual"}, e.ownerHeaders(), &task)

	session, designer := newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", session, task.Id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id,started_at,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,now(),now(),'{"report":{"outcome":"succeeded","summary":"Prepared design previews"}}')`,
		designer, task.Id, session, designProfileID)
	preview := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'fleet',$2,$3,'prod',$4,9,'image/png','draft.png','stored')`, preview, task.Id, designer, strings.Repeat("a", 64))

	const option = "draft"
	choice := &contract.ProductChoice{
		Decision: ptr("Use this layout?"), OnSilence: ptr("Implementation waits for a decision."),
		Options: []string{option},
		OptionDetails: map[string]contract.ProductChoiceOption{
			option: {Label: ptr("Accept this layout"), Effect: ptr("Build the proposed layout."), ImageArtifactIds: []string{preview}},
		},
		UnsealedArtifacts: map[string][]string{option: {preview}},
	}
	pmSession, pmRun := newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,directed_by) VALUES ($1,'fleet',$2)", pmSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,session_id,started_at,ended_at)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,now(),now())`, pmRun, pmSession)
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	request := scopedRequest(e.ctx, e.app, owner)
	request.agent = "execution:" + pmRun
	asked, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
		ProjectId: "fleet", TaskId: &task.Id, RequestId: "standalone-draft", Text: "Use this layout?", Choice: choice,
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	questionID := asked.(contract.QuestionAskReply).Id
	checkChoices := func(want string, blocked []string) {
		t.Helper()
		var list contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": questionID}, e.ownerHeaders(), &list)
		if len(list.Questions) != 1 || deref(list.Questions[0].AnswerEligibility) != want ||
			!slices.Equal(list.Questions[0].BlockedAnswers, blocked) {
			t.Fatalf("draft choices: %+v", list.Questions)
		}
	}
	checkChoices("eligible", nil)
	lifecycleSQL(t, e, "UPDATE artifact SET state='pending' WHERE id=$1", preview)
	checkChoices("rework-only", []string{option})
	lifecycleSQL(t, e, "UPDATE artifact SET state='stored' WHERE id=$1", preview)
	checkChoices("eligible", nil)

	var answered doc
	e.opInto(t, "questions_answer", doc{"questionId": questionID, "answer": option}, e.ownerHeaders(), &answered)
	var selection contract.DesignUnsealedSelectReply
	e.opInto(t, "design_unsealed_get", doc{"taskId": task.Id}, e.ownerHeaders(), &selection)
	if selection.State != "selected" || len(selection.Artifacts) != 1 || selection.Artifacts[0].ArtifactId != preview {
		t.Fatalf("draft selection was not recorded: %+v", selection)
	}
	checkAwaitingImplementation := func() {
		t.Helper()
		var state, reason string
		var offers int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(wait_reason,''), (SELECT count(*) FROM question WHERE task_id=$1 AND kind='acceptance')
			FROM task WHERE id=$1`, task.Id).Scan(&state, &reason, &offers); err != nil {
			t.Fatal(err)
		}
		if state != "waiting" || reason != awaitingImplementation || offers != 0 {
			t.Fatalf("after draft acceptance, task state = %s, wait reason = %q, final acceptance offers = %d", state, reason, offers)
		}
	}
	checkAwaitingImplementation()
	now := time.Now().Add(time.Second)
	checkWake := func(id, want string) {
		t.Helper()
		runLifecycleWake(t, e, id, now)
		var disposition *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT disposition FROM task_wake WHERE id=$1", id).Scan(&disposition); err != nil {
			t.Fatal(err)
		}
		if deref(disposition) != want {
			t.Fatalf("wake %s = %q, want %q", id, deref(disposition), want)
		}
	}
	checkWake("reply:"+questionID, "ordinary message admitted")
	checkWake("task:"+task.Id, "awaiting implementation")
	checkAwaitingImplementation()
}

func TestDesignChoiceAuthorityFollowsTheGrant(t *testing.T) {
	full := &Person{Email: "site-agents", Grants: []personGrant{{Kind: "*"}}}
	for name, c := range map[string]struct {
		q    *Request
		want bool
	}{
		"the owner":                        {&Request{person: &Person{Email: "owner@example.com", Owner: true}}, true},
		"a machine with a full grant":      {&Request{person: full}, true},
		"an agent acting under that grant": {&Request{person: full, agent: "execution:x"}, true},
		"an architect":                     {&Request{person: &Person{Email: "builder@example.com", Roles: []string{"architect"}}}, false},
		"no authenticated person":          {&Request{}, false},
	} {
		if got := designChoiceAuthority(c.q); got != c.want {
			t.Errorf("%s: authority %v, want %v", name, got, c.want)
		}
	}
}
