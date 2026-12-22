package main

import (
	"encoding/json"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: the activated coordinator starts a bound task writer (taskWriterRepo) only in its frozen repository and
// with verifyCheckoutOrigin, binds a new writer of a pinned task, and binds a default writer of a multi-repository
// project to the primary repository. Risk: a writer starts unverified, or in another repository than its binding.
func TestCheckoutOriginActivationBindsWriter(t *testing.T) {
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
	// Model a writer bound to beta before this task's selection changed.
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
	started := func(runID string) *contract.StartPayload {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
		for _, command := range poll().Commands {
			if command.Start != nil && command.Start.ExecutionId == runID {
				return command.Start.Payload
			}
		}
		t.Fatalf("run %s got no start", runID)
		return nil
	}
	onlyRepo := func(name string, payload *contract.StartPayload, want string) {
		t.Helper()
		var repos []struct{ ID string }
		_ = json.Unmarshal(payload.Project["repos"], &repos)
		if !isTrue(payload.VerifyCheckoutOrigin) || len(repos) != 1 || repos[0].ID != want {
			t.Errorf("%s: verifyOrigin=%v repos=%s, want only %s verified", name, isTrue(payload.VerifyCheckoutOrigin), payload.Project["repos"], want)
		}
	}
	onlyRepo("bound writer continuation", started(runID), "beta")
	var restoredPin string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(e.data#>>'{dispatch,taskWriterRepo,id}','') FROM execution e WHERE e.id=$1`,
		runID).Scan(&restoredPin); err != nil || restoredPin != "beta" {
		t.Errorf("continued turn lost its binding: %q %v", restoredPin, err)
	}

	// A new writer of a task that names beta is bound to beta when it opens.
	e.opInto(t, "task_update", doc{"taskId": task.Id, "repositoryId": "beta"}, owner, &contract.TaskDetail{})
	var pinned contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": task.Id, "access": "write", "branch": true, "role": "worker",
		"requestId": "activated-new-writer-b", "text": "Start a new writer for the pinned task."}, owner, &pinned)
	var sessionRepo, sessionPin string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(payload->>'startRepo',''),coalesce(payload#>>'{taskWriterRepo,id}','')
		FROM session WHERE id=$1`, pinned.SessionId).Scan(&sessionRepo, &sessionPin); err != nil {
		t.Fatal(err)
	}
	if sessionRepo != savedRef || sessionPin != "beta" {
		t.Errorf("new writer binding: startRepo=%q taskWriterRepo=%q", sessionRepo, sessionPin)
	}
	pinnedRun, _ := jsonText(pinned.ExecutionId)
	onlyRepo("new writer of a pinned task", started(pinnedRun), "beta")

	// A task without a selection in a project with two repositories works in the primary one.
	var ordinaryTask contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": project, "title": "Task without a stored pin"}, owner, &ordinaryTask)
	var ordinary contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "taskId": ordinaryTask.Id, "access": "write", "branch": true,
		"role": "worker", "requestId": "activated-default-writer", "text": "Start an ordinary writer."}, owner, &ordinary)
	ordinaryRun, _ := jsonText(ordinary.ExecutionId)
	onlyRepo("default writer of a two-repository project", started(ordinaryRun), "alpha")
}
