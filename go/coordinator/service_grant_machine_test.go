package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

// The invented Cloudflare transport retains provider state. It lets request, owner answer, queue,
// HTTP admission, secret transfer, renewal and revoke/restore exercise their normal entry points.
func TestServiceGrantManagedMachineLifecycle(t *testing.T) {
	const (
		account = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		appID   = "10000000-0000-4000-8000-000000000001"
		name    = "fleet-machine-invented"
		secret  = "invented-machine-secret"
	)
	app := doc{"id": appID, "domain": serviceGrantDomain, "type": "self_hosted", "aud": contract.FleetAccessAudience}
	var token, policy doc
	var creates, policyCreates, refreshes int
	var uncertain string
	var hideToken, hidePolicy bool
	var mu sync.Mutex
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer invented-machine-account" {
			w.WriteHeader(403)
			return
		}
		path, _ := strings.CutPrefix(r.URL.Path, "/accounts/"+account+"/access")
		var result any
		switch r.Method + " " + path {
		case "GET /apps":
			result = []doc{app}
		case "GET /apps/" + appID:
			result = app
		case "GET /apps/" + appID + "/policies":
			list := []doc{{"id": "10000000-0000-4000-8000-000000000015", "name": "invented-unrelated-tag-policy",
				"decision": "non_identity", "include": []doc{{"service_token_tag": doc{"key": "environment", "value": "unrelated"}}}}}
			if policy != nil && !hidePolicy {
				list = append(list, policy)
			}
			result = list
		case "POST /apps/" + appID + "/policies":
			var spec cfPolicyCreate
			if policy != nil || json.NewDecoder(r.Body).Decode(&spec) != nil || spec.Decision != "non_identity" ||
				len(spec.Include) != 1 || spec.Include[0].ServiceToken.TokenID != token["id"] ||
				!serviceGrantUUID.MatchString(strings.TrimPrefix(spec.Name, "fleet-machine-policy-")) {
				w.WriteHeader(409)
				return
			}
			policyCreates++
			policy = doc{"id": fmt.Sprintf("20000000-0000-4000-8000-%012d", creates), "name": spec.Name,
				"decision": spec.Decision, "include": spec.Include, "precedence": spec.Precedence}
			if uncertain == "policy" {
				hidePolicy = true
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			result = policy
		case fmt.Sprintf("DELETE /apps/%s/policies/%v", appID, policy["id"]):
			policy = nil
		case fmt.Sprintf("GET /apps/%s/policies/%v", appID, policy["id"]):
			result = policy
		case "GET /service_tokens":
			result = []doc{}
			if token != nil && !hideToken {
				result = []doc{token}
			}
		case "POST /service_tokens":
			var spec cfTokenCreate
			if token != nil || json.NewDecoder(r.Body).Decode(&spec) != nil || spec.Name != name ||
				spec.Duration != "8760h" || !serviceGrantUUID.MatchString(spec.Tags[machineGrantProviderTag]) {
				w.WriteHeader(409)
				return
			}
			creates++
			token = doc{"id": fmt.Sprintf("30000000-0000-4000-8000-%012d", creates), "name": name,
				"client_id": fmt.Sprintf("%032x.access", creates), "duration": spec.Duration,
				"expires_at": time.Now().Add(15 * 24 * time.Hour).UTC(), "client_secret_version": 1, "tags": spec.Tags}
			if uncertain == "token" {
				hideToken = true
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			made := doc{"client_secret": secret}
			for k, v := range token {
				made[k] = v
			}
			result = made
		case fmt.Sprintf("GET /service_tokens/%v", token["id"]):
			result = token
		case fmt.Sprintf("POST /service_tokens/%v/refresh", token["id"]):
			refreshes++
			token["expires_at"] = time.Now().Add(serviceGrantDuration).UTC()
			result = token
		case fmt.Sprintf("DELETE /service_tokens/%v", token["id"]):
			token = nil
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(doc{"success": true, "result": result})
	}))
	defer provider.Close()

	root := t.TempDir()
	accountFile := filepath.Join(root, "cloudflare-account")
	if err := os.WriteFile(accountFile, []byte("invented-machine-account"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_SECRET_DIR", root)
	t.Setenv("FLEET_CLOUDFLARE_ACCESS_ACCOUNT_ID", account)
	t.Setenv("FLEET_CLOUDFLARE_API_BASE", provider.URL)
	t.Setenv("FLEET_CLOUDFLARE_ACCESS_API_TOKEN_FILE", accountFile)
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	as := func(identity string) map[string]string {
		h := e.ownerHeaders()
		h["X-Fleet-Person"] = identity
		return h
	}
	apply := func() {
		t.Helper()
		if err := kitOf(e.app).passQueue(e.ctx, kitQueueNamed(serviceGrantQueue)); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(id, role string, projects []string) contract.ServiceGrantStatusReply {
		t.Helper()
		args := doc{"projectId": "desiign", "name": name, "requestId": id, "role": role, "reason": "Invented test enrollment"}
		if projects == nil {
			args["allProjects"] = true
		} else {
			args["projectIds"] = projects
		}
		var out contract.ServiceGrantStatusReply
		e.opInto(t, "service_grant_ask", args, owner, &out)
		return out
	}
	status := func() contract.ServiceGrantStatusReply {
		t.Helper()
		var out contract.ServiceGrantStatusReply
		e.opInto(t, "service_grant_status", doc{"projectId": "desiign", "name": name}, owner, &out)
		return out
	}
	expect := func(op string, body doc, h map[string]string, want int) doc {
		t.Helper()
		got, reply := e.callJSON(t, "POST", "/api/ops/"+op, body, h)
		if got != want {
			if op == "service_grant_take" {
				t.Fatalf("%s status %d, want %d", op, got, want)
			}
			t.Fatalf("%s status %d, want %d: %v", op, got, want, reply["message"])
		}
		if want >= 400 && reply["message"] == "" {
			t.Fatalf("%s refusal did not explain itself", op)
		}
		return reply
	}
	approve := func(asked contract.ServiceGrantStatusReply) {
		t.Helper()
		expect("questions_answer", doc{"questionId": asked.QuestionId, "answer": "Approve enrollment"}, owner, 200)
	}
	makeProject := func(id string) {
		t.Helper()
		expect("project_create", doc{"id": id, "requestId": "machine-test-" + id, "content": doc{
			"settings":     doc{"id": id, "name": id, "roles": doc{"worker": "coding-worker"}, "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented fixture."}},
		}}, owner, 200)
	}

	pm := expect("session_start", doc{"projectId": "desiign", "role": "pm", "profileId": "pm", "requestId": "machine-fixture-pm"}, owner, 200)
	first := ask("managed-1", "operator", nil)
	if first.Enrollment != "awaiting_approval" || !isTrue(first.AllProjects) || first.Role != "operator" {
		t.Fatal("the approval lost its role or scope")
	}
	apply()
	mu.Lock()
	if creates != 0 {
		t.Error("a pending approval dispatched Cloudflare work")
	}
	mu.Unlock()
	expect("service_grant_take", doc{"name": name}, owner, 409)
	expect("questions_answer", doc{"questionId": first.QuestionId, "answer": "Approve enrollment"}, as("agents@trial.test"), 403)
	agent := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	agent.agent = "execution:" + newID()
	if _, err := e.app.runOp(agent, "questions_answer", jsonBytes(doc{
		"questionId": first.QuestionId, "answer": "Approve enrollment",
	}), nil); err != nil {
		t.Fatalf("enrollment consent under the Fleet owner grant: %v", err)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,session_id,state,text,options,asked_at)
        SELECT $1,kind,project_id,session_id,'withdrawn','Withdrawn enrollment',options,asked_at+interval '1 second'
        FROM question WHERE id=$2`, newID(), deref(first.QuestionId))
	var pmView contract.SessionViewReply
	e.opInto(t, "session_view", doc{"sessionId": pm["sessionId"]}, owner, &pmView)
	if !slices.ContainsFunc(pmView.Questions, func(q contract.SessionViewQuestion) bool {
		return q.Id == deref(first.QuestionId) && q.MachineAnswer != nil && q.MachineAnswer.Answer == "Approve enrollment"
	}) {
		t.Fatal("a withdrawn request hid the most recent machine enrollment outcome")
	}
	apply()
	admitted := status()
	if admitted.Enrollment != "adopted" || admitted.ProviderReadiness != "verified" || admitted.BindingReadiness != "verified" ||
		!isTrue(admitted.CredentialsAvailable) || admitted.ServiceReadiness != "unknown" {
		t.Fatalf("enrollment did not independently verify provider and Fleet binding: %s/%s/%s",
			admitted.Enrollment, admitted.ProviderReadiness, admitted.BindingReadiness)
	}
	if !slices.Contains(contract.Touches("access-grant", "machine:"+name), "access_status") {
		t.Fatal("machine grant changes do not refresh System Access")
	}
	var access contract.AccessStatusReply
	e.opInto(t, "access_status", doc{}, owner, &access)
	if !slices.ContainsFunc(access.MachineGrants, func(g contract.ServiceGrantStatusReply) bool {
		return g.Name == name && g.Role == "operator" && isTrue(g.AllProjects) && g.LastConfirmedExpiry != nil && g.ClientId == nil
	}) {
		t.Fatal("System Access lacks the verified machine's role, scope or expiry")
	}
	machine := as(deref(admitted.ClientId))
	if me := expect("me", doc{}, machine, 200); me["owner"] != false || me["email"] != name {
		t.Fatal("the authenticated machine has the wrong actor or owner flag")
	}
	expect("me", doc{}, as(name), 403)
	expect("service_grant_take", doc{"name": name}, as("agents@trial.test"), 403)
	expect("service_grant_take", doc{"name": name}, machine, 403)
	take := expect("service_grant_take", doc{"name": name}, owner, 200)
	if take["clientId"] != deref(admitted.ClientId) || take["clientSecret"] != secret {
		t.Fatal("the pending invented credential was not transferred")
	}
	expect("service_grant_take", doc{"name": name}, owner, 409)
	apply()
	if _, err := os.Stat(filepath.Join(root, "machine-access", deref(first.QuestionId))); !os.IsNotExist(err) {
		t.Fatal("the coordinator retained the transferred credential")
	}

	makeProject("machine-future-one")
	makeProject("machine-future-two")
	for _, project := range []string{"desiign", "machine-future-one", "machine-future-two"} {
		var task contract.TaskDetail
		e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented held task"}, machine, &task)
		if deref(task.CreatedBy) != name || deref(task.DirectedBy) != name || task.HeldBy == nil {
			t.Fatal("machine task lost attribution or allowed automatic execution")
		}
		var list contract.TaskListReply
		e.opInto(t, "task_list", doc{"projectId": project}, machine, &list)
		if !slices.ContainsFunc(list.Tasks, func(row contract.TaskListItem) bool { return row.Id == task.Id }) {
			t.Fatal("all-project scope omitted a project created after approval")
		}
		e.opInto(t, "task_update", doc{"taskId": task.Id, "title": "Edited synthetic task"}, machine, &task)
		e.opInto(t, "task_release", doc{"taskId": task.Id}, machine, &task)
		e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, machine, &task)
		e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, machine, &task)
		e.opInto(t, "task_hold", doc{"taskId": task.Id}, machine, &task)
		e.opInto(t, "task_cancel", doc{"taskId": task.Id}, machine, &task)
		if task.Title != "Edited synthetic task" || task.State != contract.TaskStateCancelled || len(task.Executions) != 0 {
			t.Fatal("task CRUD started an execution or lost its update")
		}
	}
	var sharedCursor, sharedFeed contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, machine, &sharedCursor)
	lifecycleSQL(t, e, "INSERT INTO access_server(id,address) VALUES('private-feed-fixture','192.0.2.1')")
	var sharedTask, privateTask contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "machine-future-one", "title": "Shared project work"}, owner, &sharedTask)
	e.opInto(t, "task_create", doc{"title": "Private work"}, owner, &privateTask)
	humanQuestion := newID()
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,text,task_id,project_id,data)
		VALUES ($1,'agent_question','Invented human decision',$2,'machine-future-one','{"humanOnly":true}')`, humanQuestion, sharedTask.Id)
	e.opInto(t, "changes_since", doc{"cursor": sharedCursor.Cursor}, machine, &sharedFeed)
	sawShared, sawRouted := false, false
	for _, change := range sharedFeed.Changes {
		if change.Id == privateTask.Id || change.Kind == "access-server" {
			t.Fatalf("machine feed included a private change: %+v", change)
		}
		sawShared = sawShared || change.Id == sharedTask.Id
		sawRouted = sawRouted || change.Id == humanQuestion
	}
	if !sawShared {
		t.Fatal("machine feed omitted a granted project task started by another operator")
	}
	if !sawRouted {
		t.Fatal("the human notification route hid the project question change")
	}

	// Both project operators can start work on the task. Each principal keeps its native context.
	var inherited contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "machine-future-one", "title": "Invented takeover", "held": false}, owner, &inherited)
	inheritedStart := expect("session_start", doc{"projectId": "machine-future-one", "taskId": inherited.Id,
		"role": "worker", "requestId": "machine-takeover-base"}, owner, 200)
	inheritedMessage := doc{"sessionId": inheritedStart["sessionId"], "text": "Continue the invented task.", "requestId": "machine-takeover-turn"}
	expect("message_send", inheritedMessage, machine, 403)
	lifecycleSQL(t, e, "INSERT INTO person_grant (email, object_kind, object_id) VALUES ('member@trial.test', 'project', 'machine-future-one')")
	expect("message_send", inheritedMessage, as("member@trial.test"), 403)
	nextStart := doc{"projectId": "machine-future-one", "taskId": inherited.Id, "role": "worker", "requestId": "machine-takeover-session"}
	next := expect("session_start", nextStart, machine, 200)
	expect("task_take", doc{"taskId": inherited.Id}, machine, 200)
	expect("message_send", inheritedMessage, machine, 403)
	if next["sessionId"] == inheritedStart["sessionId"] {
		t.Fatal("starting task work reused another principal's conversation")
	}
	inheritedMessage["sessionId"] = next["sessionId"]
	if sent := expect("message_send", inheritedMessage, machine, 200); sent["directedBy"] != name {
		t.Fatal("taken-over task ran under the previous director")
	}
	inheritedMessage["requestId"] = "member-project-turn"
	if sent := expect("message_send", inheritedMessage, as("member@trial.test"), 200); sent["queued"] != true || sent["sentBy"] != "member@trial.test" {
		t.Fatalf("project operator message was not queued and attributed: %v", sent)
	}
	expect("task_take", doc{"taskId": inherited.Id}, owner, 200)
	inheritedMessage["requestId"] = "machine-takeover-reclaimed"
	expect("message_send", inheritedMessage, machine, 200)

	project := "machine-future-one"
	const peer, peerClient = "fleet-machine-peer", "invented-peer.access"
	lifecycleSQL(t, e, `INSERT INTO person(email,name,roles,owner,loaded_at) VALUES($1,$1,ARRAY['operator'],false,now())`, peer)
	lifecycleSQL(t, e, `INSERT INTO service_grant(name,project_id,request_id,asked_by,role,project_ids,approved_at,adopted_at,expires_at,provider_check,binding_check,client_id,next_attempt_at)
		VALUES($1,$2,'invented-peer',$3,'operator',ARRAY[$2],now(),now(),now()+interval '1 hour','','',$4,now()+interval '1 hour')`, peer, project, testOwnerEmail, peerClient)
	if err := e.app.loadMachinePeople(e.ctx); err != nil {
		t.Fatal(err)
	}
	peerMessage := doc{"sessionId": next["sessionId"], "text": "Continue the same project task.", "requestId": "machine-peer-message"}
	if queued := expect("message_send", peerMessage, as(peerClient), 200); queued["queued"] != true || queued["sentBy"] != peer {
		t.Fatalf("project peer message was not queued and attributed: %v", queued)
	}
	var work contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented finished work", "held": false}, machine, &work)
	start := doc{"projectId": project, "taskId": work.Id, "role": "worker", "requestId": "machine-task-session"}
	started := expect("session_start", start, machine, 200)
	sid, _ := started["sessionId"].(string)
	if sid == "" {
		t.Fatal("the machine did not start the task conversation")
	}
	sent := expect("message_send", doc{"sessionId": sid, "text": "Check the invented fixture.", "requestId": "machine-message"}, machine, 200)
	run, _ := sent["executionId"].(string)
	if run == "" {
		t.Fatal("the machine message did not create a turn")
	}
	var sender string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT sent_by FROM message WHERE session_id=$1 AND request_id='machine-message'", sid).Scan(&sender); err != nil || sender != name {
		t.Fatalf("message attribution = %q, err=%v", sender, err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', started_at=now(), ended_at=now(),
        data=data||'{"report":{"outcome":"succeeded"}}'::jsonb WHERE id=$1`, run)
	lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=$1", work.Id)
	artifact := newID()
	lifecycleSQL(t, e, `INSERT INTO artifact(id,scope,content_hash,size,media_type,name,task_id,execution_id,state,project_id)
        VALUES($1,'prod','invented-hash',1,'text/plain','invented.txt',$2,$3,'stored',$4)`, artifact, work.Id, run, project)
	expect("session_get", doc{"sessionId": sid}, machine, 200)
	expect("artifact_get", doc{"artifactId": artifact}, machine, 200)
	offer := expect("task_request_acceptance", doc{"taskId": work.Id}, machine, 200)
	result := offer["deliveredResult"].(map[string]any)
	if result["canSettle"] != false {
		t.Fatalf("ordinary result exposed human controls to a machine operator: %v", result)
	}
	expect("task_reopen", doc{"taskId": work.Id, "resultId": result["resultId"]}, machine, 403)
	expect("task_accept", doc{"taskId": work.Id, "resultId": result["resultId"]}, machine, 200)
	e.opInto(t, "task_get", doc{"taskId": work.Id}, machine, &work)
	if work.State != contract.TaskStateCompleted || deref(work.AcceptedBy) != name {
		t.Fatal("eligible acceptance lost its machine attribution")
	}

	var questionTask contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Invented work with a pending decision", "held": false}, machine, &questionTask)
	var cursor, feed contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, machine, &cursor)
	questions := map[string]string{}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, kind := range []string{"technical", "human", "product"} {
			// Each question acts on its answer (T-FLT-1224): a task question, or a typed product choice.
			qkind, taskID, data := "agent_question", questionTask.Id, doc{}
			switch kind {
			case "human":
				qkind, taskID = "operator_decision", questionTask.Id
				data["humanOnly"] = true
			case "product":
				qkind, data = "operator_decision", doc{"productChoice": doc{"options": []string{"Choose"}}}
			}
			id, err := askQuestionAs(q, questionAsk{Kind: qkind, ProjectID: project, TaskID: taskID, Text: "Invented question",
				AskedBy: ptr("fixture"), Data: jsonBytes(data)})
			if err != nil {
				return err
			}
			questions[kind] = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "changes_since", doc{"cursor": cursor.Cursor}, machine, &feed)
	if !slices.ContainsFunc(feed.Changes, func(change contract.Change) bool {
		return change.Id == questions["human"]
	}) {
		t.Fatalf("machine feed omitted the human-routed task question: %v", feed.Changes)
	}
	expect("questions_list", doc{"projectId": project}, machine, 200)
	tech := expect("questions_answer", doc{"questionId": questions["technical"], "answer": "Technical result"}, machine, 200)
	if tech["answeredBy"] != name {
		t.Fatal("technical answer lost machine attribution")
	}
	for kind, answer := range map[string]string{"human": "Human decision", "product": "Choose"} {
		got := expect("questions_answer", doc{"questionId": questions[kind], "answer": answer}, machine, 200)
		if got["answeredBy"] != name {
			t.Fatalf("%s answer lost the credential's identity", kind)
		}
	}
	for _, op := range []string{"design_unsealed_select", "people_set", "people_update",
		"connections_create", "service_grant_revoke"} {
		expect(op, doc{}, machine, 403)
	}
	expect("task_create", doc{"title": "Projectless task"}, machine, 403)

	expect("service_grant_maintain", doc{"projectId": "desiign", "name": name, "action": "renew", "requestId": "managed-renewal"}, owner, 200)
	apply()
	renewed := status()
	if renewed.Renewal == nil || renewed.Renewal.Result != "verified" || ms(renewed.LastConfirmedExpiry) <= ms(admitted.LastConfirmedExpiry) {
		t.Fatal("renewal lacks independent expiry verification")
	}
	expect("service_grant_revoke", doc{"name": name}, owner, 200)
	expect("me", doc{}, machine, 403)
	mu.Lock()
	if token == nil || policy == nil {
		t.Error("Fleet revocation waited for Cloudflare")
	}
	savedTag := token["tags"]
	token["tags"] = doc{}
	hidePolicy = true
	mu.Unlock()
	apply()
	if problem := deref(status().ReconcileError); !strings.Contains(problem, "prove ownership of the Cloudflare token") {
		t.Fatalf("cleanup accepted a token without its exact tag: %s", problem)
	}
	mu.Lock()
	token["tags"] = savedTag
	savedPolicyName := policy["name"]
	policy["name"] = "invented-unrelated-policy"
	mu.Unlock()
	lifecycleSQL(t, e, "UPDATE service_grant SET next_attempt_at=now() WHERE name=$1", name)
	apply()
	if problem := deref(status().ReconcileError); !strings.Contains(problem, "prove ownership of the Cloudflare policy") {
		t.Fatalf("cleanup accepted a pinned policy with a different binding: %s", problem)
	}
	mu.Lock()
	policy["name"] = savedPolicyName
	hidePolicy = false
	mu.Unlock()
	lifecycleSQL(t, e, "UPDATE service_grant SET next_attempt_at=now() WHERE name=$1", name)
	apply()
	if status().Enrollment != "revoked" {
		t.Fatal("provider cleanup was not confirmed")
	}

	named := ask("managed-2", "viewer", []string{"desiign"})
	approve(named)
	apply()
	newGrant := status()
	viewer := as(deref(newGrant.ClientId))
	expect("service_grant_maintain", doc{"projectId": "desiign", "name": name, "action": "restore", "requestId": "managed-2",
		"previousQuestionId": deref(first.QuestionId)}, owner, 409)
	expect("me", doc{}, machine, 403)
	expect("task_list", doc{"projectId": "desiign"}, viewer, 200)
	expect("task_list", doc{"projectId": "machine-future-one"}, viewer, 404)
	expect("task_create", doc{"projectId": "desiign", "title": "Forbidden viewer write"}, viewer, 403)
	if err := e.app.loadPeople(e.ctx, e.app.peopleFile); err != nil {
		t.Fatal(err)
	}
	expect("me", doc{}, viewer, 200)
	mu.Lock()
	if creates != 2 || policyCreates != 2 || refreshes != 1 {
		t.Errorf("provider got %d token creates, %d policy creates and %d refreshes", creates, policyCreates, refreshes)
	}
	mu.Unlock()

	expect("service_grant_revoke", doc{"name": name}, owner, 200)
	apply()
	restore := doc{"projectId": "desiign", "name": name, "action": "restore", "requestId": "restore-viewer",
		"previousQuestionId": deref(newGrant.QuestionId)}
	expect("service_grant_maintain", restore, as("agents@trial.test"), 403)
	staleRestore := doc{"projectId": "desiign", "name": name, "action": "restore", "requestId": "restore-stale",
		"previousQuestionId": deref(first.QuestionId)}
	expect("service_grant_maintain", staleRestore, owner, 409)
	restored := expect("service_grant_maintain", restore, owner, 200)
	if restored["enrollment"] != "provisioning" || restored["role"] != "viewer" || restored["allProjects"] != false ||
		restored["questionId"] == deref(newGrant.QuestionId) {
		t.Fatal("the owner's single restore did not approve a fresh grant for the original scope")
	}
	if repeat := expect("service_grant_maintain", restore, owner, 200); repeat["questionId"] != restored["questionId"] {
		t.Fatal("retry created a second restoration approval")
	}
	staleRestore["requestId"] = restore["requestId"]
	expect("service_grant_maintain", staleRestore, owner, 409)
	apply()
	restoredGrant := status()
	if restoredGrant.Enrollment != "adopted" || deref(restoredGrant.ClientId) == deref(newGrant.ClientId) {
		t.Fatal("restoration did not verify a fresh provider binding")
	}
	expect("me", doc{}, viewer, 403)
	expect("task_list", doc{"projectId": "desiign"}, as(deref(restoredGrant.ClientId)), 200)
	expect("task_list", doc{"projectId": "machine-future-one"}, as(deref(restoredGrant.ClientId)), 404)
	expect("service_grant_revoke", doc{"name": name}, owner, 200)
	apply()
	// A coordinator stop after reserving the job, before reaching its dispatch fence, can be cleaned.
	approve(ask("interrupted-before-create", "operator", nil))
	lifecycleSQL(t, e, "UPDATE service_grant SET check_sequence=check_sequence+1, check_started_at=now(), next_attempt_at=now() WHERE name=$1", name)
	expect("service_grant_revoke", doc{"name": name}, owner, 200)
	apply()
	if status().Enrollment != "revoked" {
		t.Fatal("an interrupted reservation prevented cleanup without an attempted provider create")
	}
	for _, stage := range []string{"token", "policy"} {
		mu.Lock()
		uncertain = stage
		mu.Unlock()
		approve(ask("uncertain-"+stage, "operator", nil))
		apply()
		mu.Lock()
		tokenCalls, policyCalls := creates, policyCreates
		mu.Unlock()
		lifecycleSQL(t, e, "UPDATE service_grant SET next_attempt_at=now() WHERE name=$1", name)
		apply()
		if problem := deref(status().ReconcileError); !strings.Contains(problem, stage+" creation is unconfirmed") {
			t.Fatalf("missing unknown-%s result: %s", stage, problem)
		}
		expect("service_grant_revoke", doc{"name": name}, owner, 200)
		apply()
		if status().Enrollment != "revoking" {
			t.Fatal("Fleet concluded cleanup before the unknown create became visible")
		}
		mu.Lock()
		if creates != tokenCalls || policyCreates != policyCalls {
			t.Error("Fleet replayed an uncertain create")
		}
		hideToken, hidePolicy, uncertain = false, false, ""
		mu.Unlock()

		lifecycleSQL(t, e, "UPDATE service_grant SET next_attempt_at=now() WHERE name=$1", name)
		apply()
		if status().Enrollment != "revoked" {
			t.Fatal("Fleet could not find and clean its late provider object")
		}
	}
}

func TestProjectWildcardOperatorScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	const email = "member@trial.test"
	lifecycleSQL(t, e, "INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1, 'project', '*')", email)
	p, err := e.app.resolveAccess(e.ctx, email)
	if err != nil || !hasAllProjects(p) || !mayAccessProjectID(p, "hello-world") || mayAccessProjectID(p, "") || fullAccess(p) {
		t.Fatalf("explicit wildcard must grant project access only: %v", err)
	}
	scope := strings.Split(databaseScopeOf(p).ProjectIDs, ",")
	if !slices.Contains(scope, "hello-world") || slices.Contains(scope, "") || slices.Contains(scope, "*") {
		t.Fatalf("wildcard scope escapes the project set: %q", scope)
	}
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = email
	var shared, hidden contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Shared", "projectId": "hello-world"}, e.ownerHeaders(), &shared)
	e.opInto(t, "task_create", doc{"title": "Private"}, e.ownerHeaders(), &hidden)
	const get = "/api/ops/task_get"
	if code, _ := e.callJSON(t, "POST", get, doc{"taskId": shared.Id}, member); code != 200 {
		t.Fatalf("granted task read: %d", code)
	}
	for _, id := range []string{hidden.Id, newID()} {
		if code, _ := e.callJSON(t, "POST", get, doc{"taskId": id}, member); code != 404 {
			t.Fatalf("hidden or unknown task read: %d", code)
		}
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/people_set", doc{}, member); code != 403 {
		t.Fatalf("project wildcard authorized administration: %d", code)
	}
}
