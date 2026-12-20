package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"fleet/contract"
)

// A writer without a pin can start an exact-head review in a multi-repository project
// only when its own successful publication identifies one currently configured repo.
func TestReviewerPinsOnlyUniqueOwnedPublication(t *testing.T) {
	env := openTestCoordinator(t, false)
	const projectID, host = "review-publication-pin", "review-pin-host"
	const checkout, sourceCheckout = "/invented/review-pin/selected", "/invented/review-pin/specq"
	instructionSource := contract.ContextSource{Repo: "specq", Revision: strings.Repeat("a", 40),
		Core: []contract.ContextSourceFile{{Path: "engineering/core.md", Sha256: strings.Repeat("b", 64)}},
	}
	candidate := contract.RepoRef{Provider: "gitlab", Host: "forge.example.invalid", Slug: "invented/selected"}
	other := contract.RepoRef{Provider: candidate.Provider, Host: candidate.Host, Slug: "invented/other"}
	repos := []doc{
		{"id": "specq", "remote": "https://forge.example.invalid/invented/other.git", "forge": other.Provider},
		{"id": "selected", "remote": "https://forge.example.invalid/invented/selected.git", "forge": candidate.Provider},
	}
	environments := []doc{
		{"repo": "specq", "hostId": host, "checkoutPath": sourceCheckout},
		{"repo": "selected", "hostId": host, "checkoutPath": checkout},
	}
	content := func(repos, environments []doc) doc {
		return doc{
			"settings": doc{
				"id": projectID, "name": "Publication pin test", "taskRunBudget": 8,
				"contextFiles": []string{"rules.md"}, "roles": doc{"reviewer": codexReviewProfile},
				"repos": repos, "environments": environments, "contextSources": []contract.ContextSource{instructionSource},
			},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
		}
	}
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"id": projectID, "requestId": newID(),
		"content": content(repos, environments)}, env.ownerHeaders(), &project)
	hostHeaders := map[string]string{"Authorization": "Bearer " + env.registerHost(t, host)}
	if code, body := env.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(),
		Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, env, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-pin-account','review-pin-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{{"hostId": host, "binding": "review-pin-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
		"take":     doc{"projects": []string{projectID}},
	}))
	reading := newID()
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
		VALUES ($1,'agent_run','succeeded','review-pin-account',$2,'{}')`, reading, host)
	lifecycleSQL(t, env, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
		VALUES ($1,$2,false,'limit_reading',1,now(),$3)`, newID(), reading,
		jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Review the exact published change", "projectId": projectID,
		"expectedOutcome": "Review the single matching repository.", "completionRequirements": doc{"visualImpact": "nonvisual"}},
		env.ownerHeaders(), &task)

	var anotherTask contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "An unrelated task", "projectId": projectID,
		"expectedOutcome": "Do unrelated work."}, env.ownerHeaders(), &anotherTask)

	request := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) error {
		return env.app.store.Write(env.ctx, request, []string{GLOBAL, DISPATCH}, fn)
	}
	writer, foreign := newID(), newID()
	source, prior, foreignSource, otherTaskSource := newID(), newID(), newID(), newID()
	branch := "fleet/" + writer
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	frozen := jsonBytes(doc{"settings": doc{"repos": repos, "environments": environments}})
	if err := write(func(q *Request) error {
		for _, id := range []string{writer, foreign} {
			if err := sessionPut(q, &agentSession{ID: id, ProjectID: projectID, TaskID: task.Id, Access: "write",
				Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
		}
		for _, run := range [][3]string{{source, writer, task.Id}, {prior, writer, task.Id}, {foreignSource, foreign, task.Id}, {otherTaskSource, writer, anotherTask.Id}} {
			if err := executionWrite(q, &agentExecution{ID: run[0], SessionID: run[1], ProjectID: projectID, TaskID: run[2],
				State: "running", CreatedAt: nowMs(), DirectedBy: testOwnerEmail, AgentConfig: profile, ProjectSnapshot: frozen}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Normal writes bind to the conversation's current task; this simulates a historical run
	// recorded before that conversation was bound to the current task.
	lifecycleSQL(t, env, `UPDATE execution SET task_id=$2 WHERE id=$1`, otherTaskSource, anotherTask.Id)

	publish := func(ref contract.RepoRef, run, refBranch, sha, field, outcome string, failure *string) {
		t.Helper()
		if err := write(func(q *Request) error {
			receipt := doc{"action": field, "projectId": projectID, "sourceExecutionId": run, "branch": refBranch,
				"headSha": sha, "number": 42, "state": "OPEN", "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug}
			if outcome != "" {
				receipt["outcome"] = outcome
			}
			if failure != nil {
				receipt["error"] = *failure
			}
			return audit(q, "publishing:"+ref.Slug, field, nil, receipt, auditExtra{ProjectID: ptr(projectID)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	startRequest := func(sha string) *contract.SessionStartRequest {
		return &contract.SessionStartRequest{
			ProjectId: ptr(projectID), RequestId: ptr(newID()), Role: ptr("reviewer"), CallerSessionId: &writer,
			CallerExecutionId: &source, ReviewHeadSha: &sha, ReviewBranch: &branch,
		}
	}
	var providerReads int
	previousBranchHead := reviewLiveBranchHead
	t.Cleanup(func() { reviewLiveBranchHead = previousBranchHead })
	reviewLiveBranchHead = func(context.Context, *App, string, contract.RepoRef, string) (string, error) {
		providerReads++
		return strings.Repeat("a", 40), nil
	}
	withoutProvider := func(t *testing.T, r *contract.SessionStartRequest) {
		t.Helper()
		if live := env.app.readReviewLiveHead(request, "session_start", jsonBytes(r)); live != nil || providerReads != 0 {
			t.Fatalf("unbound multi-repo preflight consulted the provider: observation=%+v calls=%d", live, providerReads)
		}
	}
	refuses := func(t *testing.T, sha string) {
		t.Helper()
		r := startRequest(sha)
		withoutProvider(t, r)
		err := write(func(q *Request) error {
			_, _, err := sessionReviewHead(q, r, projectID, true)
			return err
		})
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != 409 {
			t.Fatalf("sessionReviewHead = %v, want 409", err)
		}
	}
	acceptedHead := strings.Repeat("a", 40)
	publish(candidate, prior, branch, acceptedHead, "publish_draft", "", nil)
	publish(candidate, prior, branch, acceptedHead, "republish_draft", "completed", nil)
	t.Run("same repository receipts identify exactly one checkout", func(t *testing.T) {
		r := startRequest(acceptedHead)
		withoutProvider(t, r)
		var reply contract.SessionStartReply
		if err := write(func(q *Request) error {
			q.body = jsonBytes(r)
			var err error
			reply, err = sessionStart(q, r)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var payload contract.StartPayload
		if err := write(func(q *Request) error {
			s, err := sessionByID(q, reply.SessionId)
			if err != nil {
				return err
			}
			if s.StartRepo != reviewRepoKey(candidate) || s.ReviewHead != acceptedHead || !detachedReview(&s) {
				t.Fatalf("review binding repo=%q head=%q detached=%t", s.StartRepo, s.ReviewHead, detachedReview(&s))
			}
			turn, err := agentEnqueue(q, &s, "Review the exact head.", newID(), nil, nil, host, nil)
			if err != nil {
				return err
			}
			run, err := executionGetAs[dispatchExecution](q, turn.ID)
			if err != nil {
				return err
			}
			cmd, err := env.app.startCommand(q, &run, host, nil)
			if err != nil {
				return err
			}
			wire, err := commandRawByID(q, cmd.ID)
			if err != nil {
				return err
			}
			delete(wire, "handedOut")
			decoded, err := asT[contract.Command](wire)
			if err != nil {
				return err
			}
			if decoded.Start == nil || decoded.Start.Payload == nil {
				t.Fatal("persisted reviewer command is missing its start payload")
			}
			payload = *decoded.Start.Payload
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var bound runSettings
		if err := json.Unmarshal(jsonBytes(payload.Project), &bound); err != nil {
			t.Fatal(err)
		}
		if len(bound.Repos) != 1 || bound.Repos[0].ID != "selected" ||
			len(bound.Environments) != 1 || bound.Environments[0].CheckoutPath != checkout {
			t.Fatalf("review checkout exposed the wrong bindings: repos=%+v environments=%+v", bound.Repos, bound.Environments)
		}
		sources, err := contract.ParseContextSources(payload.Project["contextSources"])
		if err != nil || len(sources) != 1 || sources[0].Repo != instructionSource.Repo || sources[0].Revision != instructionSource.Revision ||
			len(sources[0].Core) != 1 || sources[0].Core[0] != instructionSource.Core[0] {
			t.Fatalf("serialized reviewer command lost the pinned source: %+v, %v", sources, err)
		}
		bindings := payload.ContextSourceBindings
		if bindings == nil || len(bindings.Repos) != 1 || deref(bindings.Repos[0].Id) != instructionSource.Repo ||
			deref(bindings.Repos[0].Remote) != "https://forge.example.invalid/invented/other.git" ||
			len(bindings.Environments) != 1 || deref(bindings.Environments[0].Repo) != instructionSource.Repo ||
			deref(bindings.Environments[0].HostId) != host || deref(bindings.Environments[0].CheckoutPath) != sourceCheckout {
			t.Fatalf("serialized reviewer command lost its source-only bindings: %+v", bindings)
		}
		var worktree contract.ProjectWorktree
		if err := json.Unmarshal(payload.Project["worktree"], &worktree); err != nil || deref(worktree.BaseRef) != acceptedHead {
			t.Fatalf("review checkout base=%q, err=%v", deref(worktree.BaseRef), err)
		}
	})

	t.Run("no exact successful receipt", func(t *testing.T) {
		sha := strings.Repeat("b", 40)
		publish(candidate, prior, branch+"-other", sha, "publish_draft", "completed", nil)
		publish(candidate, prior, branch, sha, "publish_draft", "completed", ptr("invented refusal"))
		publish(candidate, prior, branch, sha, "publish_draft", "pending", nil)
		refuses(t, sha)
	})
	t.Run("receipt owned by another session", func(t *testing.T) {
		sha := strings.Repeat("c", 40)
		publish(candidate, foreignSource, branch, sha, "publish_draft", "completed", nil)
		refuses(t, sha)
	})
	t.Run("two matching repositories", func(t *testing.T) {
		sha := strings.Repeat("d", 40)
		publish(candidate, prior, branch, sha, "publish_draft", "completed", nil)
		publish(other, prior, branch, sha, "publish_draft", "completed", nil)
		refuses(t, sha)
	})
	t.Run("receipt owned by a different task in the writer session", func(t *testing.T) {
		sha := strings.Repeat("e", 40)
		publish(candidate, otherTaskSource, branch, sha, "publish_draft", "completed", nil)
		refuses(t, sha)
	})
	t.Run("repository removed from live project", func(t *testing.T) {
		env.opInto(t, "project_update", doc{"projectId": projectID, "requestId": newID(), "baseRevision": project.Revision,
			"content": content(repos[:1], environments[:1])}, env.ownerHeaders(), &project)
		refuses(t, acceptedHead)
		env.opInto(t, "project_update", doc{"projectId": projectID, "requestId": newID(), "baseRevision": project.Revision,
			"content": content(repos, environments)}, env.ownerHeaders(), &project)
	})
	t.Run("live project cannot stand in for a missing frozen snapshot", func(t *testing.T) {
		lifecycleSQL(t, env, `UPDATE execution SET data=data-'projectSnapshot' WHERE id=$1`, source)
		defer lifecycleSQL(t, env, `UPDATE execution SET data=jsonb_set(data,'{projectSnapshot}',$2::jsonb) WHERE id=$1`, source, frozen)
		refuses(t, acceptedHead)
	})

	t.Run("legacy nonempty pin keeps its prior multi-repo refusal", func(t *testing.T) {
		if err := write(func(q *Request) error {
			s, err := sessionByID(q, writer)
			if err != nil {
				return err
			}
			s.StartRepo = candidate.Slug
			return sessionPut(q, &s)
		}); err != nil {
			t.Fatal(err)
		}
		refuses(t, acceptedHead)
	})
}
