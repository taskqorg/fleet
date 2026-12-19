package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestCheckoutOriginRollbackHoldsPreviouslyBoundWriter(t *testing.T) {
	const host, project = "rollback-writer-host", "rollback-writer-project"
	const repoA = "https://forge.example.invalid/synthetic/alpha.git"
	const repoB = "https://forge.example.invalid/synthetic/beta.git"
	const savedRef = "gitlab:forge.example.invalid/synthetic/beta"
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	owner := e.ownerHeaders()
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": project, "taskRunBudget": 8, "contextFiles": []string{"rules.md"},
			"roles": doc{"worker": "coding-worker", "reviewer": codexReviewProfile},
			"repos": []doc{{"id": "alpha", "forge": "gitlab", "remote": repoA}, {"id": "beta", "forge": "gitlab", "remote": repoB}},
			"environments": []doc{{"hostId": host, "checkoutPath": "/synthetic/alpha", "repo": "alpha"},
				{"hostId": host, "checkoutPath": "/synthetic/beta", "repo": "beta"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Synthetic rollback."}},
	}}, owner, &projectWriteResult{})
	const account = "rollback-writer-account"
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ($1,$1,'codex',$2,'all',$3)`, account, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "rollback-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
			"take": doc{"projects": []string{project}}}))
	reading := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, reading, account, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES ($1,$2,false,'limit_reading',1,now(),$3)`,
		newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + time.Hour.Milliseconds()}}}}))
	poll := func() contract.PollReply {
		t.Helper()
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
			Capabilities: []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityCheckoutOriginV1), "codex"},
		}, headers)
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); code != 200 || err != nil {
			t.Fatalf("host poll: %d %v (%v)", code, body, err)
		}
		return reply
	}
	poll()

	const note = "Continue the synthetic writer"
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Bound writer from a later version", "completionRequirements": doc{"visualImpact": "nonvisual"}}, owner, &task)
	var prior contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "access": "write", "branch": true,
		"role": "worker", "requestId": "rollback-writer-b"}, owner, &prior)
	// Seed only the session fields persisted by #2309's ordinary writer admission.
	// The rollback coordinator creates the new execution and command normally.
	savedPin := jsonBytes(doc{"projectId": project, "id": "beta", "ref": savedRef})
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || jsonb_build_object('startRepo',$2::text,'taskWriterRepo',$3::jsonb) WHERE id=$1`,
		prior.SessionId, savedRef, savedPin)
	var runID string
	if err := e.app.store.Write(e.ctx, &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail)}, []string{GLOBAL}, func(q *Request) error {
		session, err := sessionLocked(q, prior.SessionId)
		if err != nil {
			return err
		}
		run, err := agentEnqueue(q, &session, note, "rollback-continued-b", nil, nil, host, nil)
		runID = run.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	commands := poll().Commands
	for _, command := range commands {
		if command.Start == nil {
			continue
		}
		if command.Start.ExecutionId == runID {
			payload := command.Start.Payload
			t.Errorf("rollback handed out the B writer: verifyOrigin=%v repos=%s environments=%s",
				isTrue(payload.VerifyCheckoutOrigin), payload.Project["repos"], payload.Project["environments"])
		}
	}

	var hostAssigned, marker bool
	var commandsCount int
	var wait, restoredPin string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.host_id IS NOT NULL,
		coalesce(e.data#>'{dispatch,verifyCheckoutOrigin}'='true'::jsonb,false),
		(SELECT count(*) FROM command c WHERE c.execution_id=e.id AND c.kind='start'),
		coalesce(e.data->>'waitDetail',''),coalesce(e.data#>>'{dispatch,taskWriterRepo,id}','')
		FROM execution e WHERE e.id=$1`, runID).Scan(&hostAssigned, &marker, &commandsCount, &wait, &restoredPin); err != nil {
		t.Fatal(err)
	}
	if hostAssigned || marker || commandsCount != 0 || restoredPin != "beta" || !strings.Contains(wait, checkoutOriginPlacementWait) {
		t.Errorf("rollback turn lost its hold or binding: placed=%t marker=%t starts=%d wait=%q repo=%q",
			hostAssigned, marker, commandsCount, wait, restoredPin)
	}
	// The compatibility release already applied the additive task migration.
	lifecycleSQL(t, e, `UPDATE task SET repository_id='beta' WHERE id=$1`, task.Id)
	code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": project,
		"taskId": task.Id, "access": "write", "branch": true, "role": "worker",
		"requestId": "rollback-new-writer-b", "text": "Start a new writer for the pinned task."}, owner)
	if code != 409 || body["message"] != checkoutOriginPlacementWait {
		t.Errorf("rollback opened a new writer for a pinned task: HTTP %d message %v", code, body["message"])
	}
	var ordinaryTask contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Task without a stored pin"}, owner, &ordinaryTask)
	var ordinary contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": ordinaryTask.Id, "access": "write", "branch": true,
		"role": "worker", "requestId": "rollback-unpinned-writer", "text": "Start an ordinary writer."}, owner, &ordinary)
	legacyID, _ := jsonText(ordinary.ExecutionId)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, command := range poll().Commands {
		if command.Start != nil && command.Start.ExecutionId == legacyID {
			if command.Start.Payload == nil || command.Start.Payload.VerifyCheckoutOrigin != nil {
				t.Fatal("ordinary legacy start acquired a verification flag")
			}
			return
		}
	}
	t.Error("ordinary writer without a stored pin did not get a start")

}
