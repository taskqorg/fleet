package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// A normal dispatch writes its project into the execution and start payload, not the command column. The
// App route must authorize the exact keyed workspace and reject legacy login readiness before contacting GitHub.
func TestFleetAppPublishingStartAuthority(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "app-publishing-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution":   doc{"forge": true, "profiles": []string{"coding-worker"}},
			"repos":       []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"integration": doc{"mode": "pr", "autoMerge": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing fixture."}},
	}}, env.ownerHeaders(), &project)
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Publish an invented nonvisual fix", "projectId": "fleet"}, env.ownerHeaders(), &task)
	env.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "nonvisual"}, env.ownerHeaders(), &task)
	session, source, cmd := newID(), newID(), newID()
	now := time.Now()
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(q *Request, cap string) error {
		return q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
			LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{cap}})})
	}
	const key = "invented-transition-workspace"
	write(func(q *Request) error {
		if err := observe(q, projectpublisher.Capability); err != nil {
			return err
		}
		profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
		if err := sessionPut(q, &agentSession{ID: session, ProjectID: "fleet", TaskID: task.Id, Access: "write", Branch: ptr(true), HostID: host,
			DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		if err := executionWrite(q, &agentExecution{ID: source, SessionID: session, ProjectID: "fleet", TaskID: task.Id, HostID: ptr(host),
			State: "running", CreatedAt: now.UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile,
			Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key)}}); err != nil {
			return err
		}
		return commandPut(q, &agentCommand{ID: cmd, ExecutionID: source, SessionID: session, HostID: host, Kind: "start", Status: "accepted",
			Payload: jsonBytes(contract.StartPayload{ProjectId: ptr("fleet"), WorkspaceKey: ptr(key), Branch: ptr(true),
				Project: rawObject{"execution": jsonBytes(contract.ProjectExecution{Forge: ptr(true)})}})})
	})
	q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
	b := contract.PublishingAppRequest{HostId: host, ExecutionId: source, CommandId: cmd, AgentToolKey: "invented-request",
		Action: "publish_draft", Title: ptr("fixture"), Body: ptr(""), ExpectedHeadSha: ptr(strings.Repeat("a", 40))}
	hits := 0
	authorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		hits++
		if op.Branch != "fleet/"+contract.WorkspaceSession(session, key) || op.Base != "main" || op.Head != *b.ExpectedHeadSha {
			t.Fatalf("incorrect scoped operation: %+v", op)
		}
		return projectpublisher.Reply{Ticket: "invented-single-use-ticket"}, nil
	}
	got, err := publishApp(q, &b, authorize)
	if err != nil || deref(got.Ticket) != "invented-single-use-ticket" || hits != 1 {
		t.Fatalf("normal start command could not publish: %+v, %v", got, err)
	}
	// One task cannot recover its PR from a fresh managed branch. The prior publication
	// receipt belongs to this very task, but names its original workspace.
	branch := "fleet/" + contract.WorkspaceSession(session, key)
	write(func(q *Request) error {
		return audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			ExecutionId: &source, SourceExecutionId: &source, ProjectId: ptr("fleet"), Provider: "github",
			Host: projectpublisher.Host, Branch: branch, BaseBranch: ptr("main"), Number: 42,
			State: "OPEN", HeadSha: strings.Repeat("b", 40),
		}, auditExtra{ProjectID: ptr("fleet")})
	})
	recovery := b
	recovery.Action, recovery.Number, recovery.Lease = projectpublisher.RepublishDraft, ptr(int64(42)), ptr(strings.Repeat("b", 40))
	recovery.RequestId, recovery.ArtifactId = ptr("invented-recovery"), ptr("invented-review")
	if _, err := publishApp(q, &recovery, authorize); err == nil || !strings.Contains(err.Error(), "Unknown artifact") || hits != 1 {
		t.Fatalf("owning branch must reach the review check before authorization: %v, hits %d", err, hits)
	}
	write(func(q *Request) error {
		c, err := commandGet(q, cmd)
		if err != nil {
			return err
		}
		var start contract.StartPayload
		if err := json.Unmarshal(c.Payload, &start); err != nil {
			return err
		}
		start.WorkspaceKey = ptr("invented-fresh-branch")
		c.Payload = jsonBytes(start)
		return commandPut(q, &c)
	})
	if _, err := publishApp(q, &recovery, authorize); err == nil || !strings.Contains(err.Error(), "resume its owning workspace") || hits != 1 {
		t.Fatalf("fresh branch reached the publisher: %v, hits %d", err, hits)
	}

	write(func(q *Request) error {
		scope := contract.PublishingHostRecord{Number: 42, Branch: branch, CommandId: ptr("invented-veto-command")}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "merge_veto", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "request_merge", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		op := projectpublisher.Operation{Branch: branch}
		if err := checkAppPublishingVeto(q, &op); err == nil || !strings.Contains(err.Error(), "on hold after a merge veto") {
			t.Fatalf("worker merge receipt cleared an operator veto: %v", err)
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "merge_resume", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "cancel_merge_request", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := checkAppPublishingVeto(q, &op); err != nil {
			t.Fatalf("delayed receipt overrode the later operator resume: %v", err)
		}
		scope.CommandId = ptr("invented-later-legacy-veto")
		legacy := scope
		legacy.Branch = ""
		if err := audit(q, "publishing:"+projectpublisher.Repo, "merge_veto_legacy", nil, legacy, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := checkAppPublishingVeto(q, &op); err != nil {
			t.Fatalf("unconfirmed legacy cancellation was reported as a veto: %v", err)
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "cancel_merge_request", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := checkAppPublishingVeto(q, &op); err == nil {
			t.Fatal("a later completed legacy cancellation failed to restore the hold")
		}
		scope.Number, scope.Branch, scope.CommandId = 43, "fleet/invented-without-original-receipt", ptr("invented-numbered-veto")
		if err := audit(q, "publishing:"+projectpublisher.Repo, "cancel_merge_request", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := checkAppPublishingVeto(q, &projectpublisher.Operation{Branch: scope.Branch}); err == nil {
			t.Fatal("branch-only check missed a numbered cancellation without a publication receipt")
		}
		stale := scope
		stale.Number, stale.State = 12, "CLOSED"
		if err := audit(q, "publishing:"+projectpublisher.Repo, "status", nil, stale, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		merge := projectpublisher.Operation{Action: "request_merge", Branch: scope.Branch}
		lookup := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
			if op.Action != projectpublisher.ResolveMergeTarget {
				t.Fatalf("unexpected provider mutation: %s", op.Action)
			}
			return projectpublisher.Reply{Result: jsonBytes(struct {
				Number int64  `json:"number"`
				Branch string `json:"branch"`
				Head   string `json:"headSha"`
			}{43, scope.Branch, strings.Repeat("a", 40)})}, nil
		}
		if err := bindAppMergeTarget(q.ctx(), q, &merge, lookup); err == nil || !strings.Contains(err.Error(), "on hold after a merge veto") {
			t.Fatalf("stale closed-PR receipt bypassed the hold on the live merge target: %v", err)
		}
		return nil
	})

	// With forge removed from the dispatched start, only the branch-scoped read is eligible.
	write(func(q *Request) error {
		c, err := commandGet(q, cmd)
		if err != nil {
			return err
		}
		c.Payload = jsonBytes(contract.StartPayload{ProjectId: ptr("fleet"), WorkspaceKey: ptr(key), Branch: ptr(true), ReadOnly: ptr(true)})
		return commandPut(q, &c)
	})
	if _, err := publishApp(q, &b, authorize); err == nil || hits != 1 {
		t.Fatal("read-only start submitted a write")
	}
	b.Action = "status"
	if _, err := publishApp(q, &b, authorize); err != nil || hits != 2 {
		t.Fatalf("read-only status failed: %v", err)
	}

	write(func(q *Request) error {
		return observe(q, contract.PublishingHostCapability("github", "github.com", projectpublisher.Repo))
	})
	if _, err := publishApp(q, &b, authorize); err == nil || hits != 2 {
		t.Fatal("legacy GitHub capability reached App provider")
	}
}

func TestFleetAppPublishingOperatorVeto(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "app-veto-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true},
			"repos": []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing fixture."}},
	}}, env.ownerHeaders(), &project)
	var cmd, source string
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		now := time.Now()
		if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
			LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{projectpublisher.Capability}})}); err != nil {
			return err
		}
		source, cmd = newID(), newID()
		if err := executionWrite(q, &agentExecution{ID: source, ProjectID: "fleet", HostID: ptr(host), DirectedBy: testOwnerEmail, State: "running", CreatedAt: now.UnixMilli()}); err != nil {
			return err
		}
		return commandPut(q, &agentCommand{ID: cmd, ExecutionID: source, ProjectID: "fleet", HostID: host, Kind: "publishing", Status: "accepted",
			Payload: jsonBytes(contract.PublishingCommandPayload{Action: "cancel_merge_request", ProjectId: "fleet", Repo: projectpublisher.Repo,
				Provider: "github", Host: projectpublisher.Host, BaseBranch: "main", Number: ptr(int64(42)), MergeMethod: "squash"})})
	}); err != nil {
		t.Fatal(err)
	}
	q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
	b := contract.PublishingAppRequest{HostId: host, ExecutionId: source, CommandId: cmd, AgentToolKey: "invented-request", Action: "cancel_merge_request"}
	got, err := publishApp(q, &b, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.Action != "cancel_merge_request" || op.Number != 42 || op.Branch != "" {
			t.Fatalf("unexpected veto: %+v", op)
		}
		return projectpublisher.Reply{Result: json.RawMessage(`{"cancelled":true}`)}, nil
	})
	if err != nil || string(got.Result) != `{"cancelled":true}` {
		t.Fatalf("operator veto needs no live worker: %+v, %v", got, err)
	}
}

func TestPassingRepublishReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		header  string
		verdict string
		pass    bool
	}{
		{head, "Pass. The reviewed candidate passed.", true},
		{head, "Changes requested. The word Pass appears in the findings.", false},
		{strings.Repeat("b", 40), "Pass. Candidate " + head + " is referenced elsewhere.", false},
	} {
		report := "# Review\n\nhead_sha: " + tc.header + "\n\n## Verdict\n\n" + tc.verdict
		if passingRepublishReview(report, head) != tc.pass {
			t.Fatalf("wrong recovery approval for %q", report)
		}
	}
}
