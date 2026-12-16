package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5/pgconn"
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
	env.opInto(t, "task_create", doc{"title": "Publish an invented nonvisual fix", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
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
		Action: "publish_draft", Title: ptr("fixture"), Body: ptr(""), ExpectedHeadSha: ptr(strings.Repeat("a", 40)),
		RequestId: ptr("invented-direct-draft")}
	hits := 0
	authorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		hits++
		if op.Branch != "fleet/"+contract.WorkspaceSession(session, key) || op.Base != "main" || op.Head != *b.ExpectedHeadSha {
			t.Fatalf("incorrect scoped operation: %+v", op)
		}
		if err := env.app.store.Read(env.ctx, nil, func(q *Request) error {
			pending, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), source)
			if err == nil && pending != (op.Action != "status") {
				t.Fatalf("unconfirmed publishing intent during %s = %t", op.Action, pending)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return projectpublisher.Reply{Ticket: "invented-single-use-ticket"}, nil
	}
	got, err := publishApp(q, &b, authorize)
	if err != nil || deref(got.Ticket) != "invented-single-use-ticket" || hits != 1 {
		t.Fatalf("normal start command could not publish: %+v, %v", got, err)
	}
	if _, err := publishApp(q, &b, authorize); err == nil || !strings.Contains(err.Error(), "authorization is already recorded") || hits != 1 {
		t.Fatalf("the same authorization reached the publisher again: %v", err)
	}
	overlap := b
	overlap.AgentToolKey = "invented-overlap-authorization"
	if reply, err := publishApp(q, &overlap, func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error) {
		return projectpublisher.Reply{Ticket: "invented-overlap-ticket"}, nil
	}); err != nil || deref(reply.Ticket) != "invented-overlap-ticket" {
		t.Fatalf("second authorization with the same request: %+v, %v", reply, err)
	}
	// One task cannot recover its PR from a fresh managed branch. The prior publication
	// receipt belongs to this very task, but names its original workspace.
	branch := "fleet/" + contract.WorkspaceSession(session, key)
	write(func(q *Request) error {
		for _, key := range []string{"invented-other-authorization", b.AgentToolKey, overlap.AgentToolKey} {
			record := contract.PublishingHostRecord{CommandId: &cmd, RequestId: b.RequestId,
				SourceExecutionId: &source, Branch: branch, HeadSha: *b.ExpectedHeadSha,
				Result: jsonBytes(doc{"appAuthorizationKey": key})}
			if err := audit(q, "publishing:"+projectpublisher.Repo, b.Action, nil, record, auditExtra{ProjectID: ptr("fleet")}); err != nil {
				return err
			}
			pending, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), source)
			if err != nil || pending != (key != overlap.AgentToolKey) {
				t.Fatalf("pending publication after receipt for %s = %t, %v", key, pending, err)
			}
		}
		return nil
	})
	merge := b
	merge.Action = "request_merge"
	merge.AgentToolKey = "invented-merge-authorization"
	mergeResult := jsonBytes(doc{"number": 3, "branch": branch, "headSha": *b.ExpectedHeadSha})
	mergeCalls := 0
	if _, err := publishApp(q, &merge, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.Action == projectpublisher.ResolveMergeTarget {
			return projectpublisher.Reply{Result: mergeResult}, nil
		}
		mergeCalls++
		return projectpublisher.Reply{Result: mergeResult}, env.app.store.Read(env.ctx, nil, func(q *Request) error {
			pending, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), source)
			if err == nil && !pending {
				return fmt.Errorf("merge reached the provider before committing its authorization")
			}
			return err
		})
	}); err != nil || mergeCalls != 1 {
		t.Fatalf("direct merge authorization called the provider %d times: %v", mergeCalls, err)
	}
	write(func(q *Request) error {
		record := contract.PublishingHostRecord{CommandId: &cmd, RequestId: merge.RequestId,
			SourceExecutionId: &source, Branch: branch, HeadSha: *b.ExpectedHeadSha,
			Result: jsonBytes(doc{"appAuthorizationKey": merge.AgentToolKey})}
		return audit(q, "publishing:"+projectpublisher.Repo, merge.Action, nil, record, auditExtra{ProjectID: ptr("fleet")})
	})
	t.Run("delayed initial draft reuses its verified pack and audited relay", func(t *testing.T) {
		prior := newID()
		request := "invented-initial-draft"
		pack := projectpublisher.DraftPackID(prior, request)
		legacyPack := newID()
		write(func(q *Request) error {
			if err := executionWrite(q, &agentExecution{ID: prior, SessionID: session, ProjectID: "fleet", TaskID: task.Id, HostID: ptr("invented-remote"),
				State: "succeeded", CreatedAt: now.UnixMilli(), AgentConfig: jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"}),
				Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key)}}); err != nil {
				return err
			}
			row := db.ArtInsertParams{ID: pack, ProjectID: ptr("fleet"), Scope: "prod",
				ContentHash: strings.Repeat("c", 64), Size: 23, MediaType: projectpublisher.PackMediaType, Name: "publishing-" + *b.ExpectedHeadSha + ".pack",
				ExecutionID: &prior, TaskID: &task.Id, Role: "diagnostic", State: "pending"}
			if err := q.db().ArtInsert(q.ctx(), row); err != nil {
				return err
			}
			row.ID, row.State = legacyPack, "stored"
			return q.db().ArtInsert(q.ctx(), row)
		})
		g := appPublishingGrant{source: source, request: request, packTask: task.Id, packSession: session,
			packWorkspace: "/" + contract.WorkspaceSession(session, key), packWorkspaceKey: key, packReuseReady: true,
			op: projectpublisher.Operation{Action: "publish_draft", Branch: branch, Base: "main", Head: *b.ExpectedHeadSha, Title: "fixture", MergeMethod: "squash"}}
		var relay string
		write(func(q *Request) error {
			g.person = q.peopleSnapshot().person(testOwnerEmail)
			if _, err := q.tx.Exec(q.ctx(), `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES ('pack-base-store',$1,'fleet','http://invalid.test','reachable')`, host); err != nil {
				return err
			}
			if err := artifactCopyInsertVerified(q.ctx(), q.db(), legacyPack, "pack-base-store", ptr("fleet")); err != nil {
				return err
			}
			var offer projectpublisher.PackOffer
			if err := lastAppPackBase(q, g, &offer); err != nil {
				return err
			}
			if offer.BaseArtifact != legacyPack || offer.BaseHead != g.op.Head {
				t.Fatalf("last verified workspace base = %+v", offer)
			}
			if id, err := queueAppPack(q, g, pack); id != "" || err != appPackState(projectpublisher.PackPending) {
				t.Fatalf("pending pack reached the publisher: %s, %v", id, err)
			}
			if err := q.db().ArtStoredNow(q.ctx(), pack); err != nil {
				return err
			}
			other := g
			other.request = "another-draft"
			if id, err := queueAppPack(q, other, pack); id != "" || !strings.Contains(fmt.Sprint(err), "another draft request") {
				t.Fatalf("another request got the pack: %s, %v", id, err)
			}
			other = g
			other.packWorkspace += "-other"
			if id, err := queueAppPack(q, other, pack); id != "" || !strings.Contains(fmt.Sprint(err), "owning task session and workspace") {
				t.Fatalf("another workspace got the pack: %s, %v", id, err)
			}
			other = g
			other.packReuseReady = false
			if id, err := queueAppPack(q, other, pack); id != "" || !strings.Contains(fmt.Sprint(err), "not advertised") {
				t.Fatalf("older relay got a cross-turn pack: %s, %v", id, err)
			}
			if id, err := queueAppPack(q, g, legacyPack); id != "" || !strings.Contains(fmt.Sprint(err), "no unambiguous retained draft request") {
				t.Fatalf("legacy pack without provenance got a relay: %s, %v", id, err)
			}
			if err := q.db().EventsInsert(q.ctx(), jsonBytes([]doc{{
				"id": newID(), "delta": false, "executionId": prior, "sessionId": session, "projectId": "fleet",
				"seq": 1, "type": "item.completed", "at": now.UnixMilli(),
				"payload": doc{"data": doc{"item": doc{"type": "mcpToolCall", "server": "project-publishing", "tool": "publish_draft", "status": "failed",
					"error":     doc{"message": "publishing pack upload unconfirmed"},
					"arguments": doc{"requestId": request, "expectedHeadSha": g.op.Head, "title": g.op.Title, "body": g.op.Body}}}},
			}})); err != nil {
				return err
			}
			other = g
			other.request = "another-draft"
			if id, err := queueAppPack(q, other, legacyPack); id != "" || !strings.Contains(fmt.Sprint(err), "no unambiguous retained draft request") {
				t.Fatalf("legacy pack crossed requests: %s, %v", id, err)
			}
			var err error
			relay, err = queueAppPack(q, g, legacyPack)
			if err != nil {
				return err
			}
			if relay != appPackCommandID(source, request) {
				t.Fatal("initial relay must keep its rollback-compatible identity")
			}
			c, err := commandGet(q, relay)
			if err != nil {
				return err
			}
			var payload contract.PublishingCommandPayload
			if err := json.Unmarshal(c.Payload, &payload); err != nil {
				return err
			}
			if deref(payload.PackArtifactId) != legacyPack || deref(payload.SourceExecutionId) != source ||
				deref(payload.ExpectedHeadSha) != g.op.Head || deref(payload.Branch) != branch || payload.RequestId != request {
				t.Fatalf("relay changed the request or pack binding: %+v", payload)
			}
			c.Status = "completed"
			if err := commandPut(q, &c); err != nil {
				return err
			}
			return audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
				HostId: projectpublisher.Executor, CommandId: &relay, Result: json.RawMessage(`{"number":42}`),
			}, auditExtra{ProjectID: ptr("fleet")})
		})
		write(func(q *Request) error {
			later := g
			later.source = newID() // the active source has already been scoped by the caller
			if id, err := queueAppPack(q, later, ""); id != relay || err != nil {
				t.Fatalf("same request did not reconcile the existing relay: %s, %v", id, err)
			}
			return nil
		})
		out, err := appPackReadback(q, relay)
		var result struct {
			Number int `json:"number"`
		}
		if err != nil || out.outcome != "completed" || json.Unmarshal(out.result, &result) != nil || result.Number != 42 {
			t.Fatalf("audited publication receipt was lost: %+v, %v", out, err)
		}
	})
	write(func(q *Request) error {
		return audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			ExecutionId: &source, SourceExecutionId: &source, ProjectId: ptr("fleet"), Provider: "github",
			Host: projectpublisher.Host, Repo: projectpublisher.Repo, Branch: branch, BaseBranch: ptr("main"), Number: 42,
			State: "OPEN", HeadSha: strings.Repeat("b", 40),
		}, auditExtra{ProjectID: ptr("fleet")})
	})
	recovery := b
	recovery.Action, recovery.Number, recovery.Lease = projectpublisher.RepublishDraft, ptr(int64(42)), ptr(strings.Repeat("b", 40))
	recovery.RequestId, recovery.ArtifactId = ptr("invented-recovery"), ptr("invented-review")
	if _, err := publishApp(q, &recovery, authorize); err == nil || !strings.Contains(err.Error(), "Unknown artifact") || hits != 1 {
		t.Fatalf("owning branch must reach the review check before authorization: %v, hits %d", err, hits)
	}
	draft := recovery
	draft.ArtifactId = nil
	draft.AgentToolKey, draft.RequestId = "invented-draft-rebase", ptr("invented-draft-rebase")
	draftAuthorizations := 0
	draftAuthorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.RecoverDraftReceipt != (draftAuthorizations > 0) {
			t.Fatalf("readback must require an earlier matching rebase authorization: %+v", op)
		}
		draftAuthorizations++
		if op.Action != projectpublisher.RepublishDraft || !op.DraftOnly || op.Number != 42 || op.Branch != branch ||
			op.Head != deref(draft.ExpectedHeadSha) || op.Lease != deref(draft.Lease) {
			t.Fatalf("draft rebase lost its exact target: %+v", op)
		}
		return projectpublisher.Reply{Ticket: "invented-draft-rebase-ticket"}, nil
	}
	unknownLease := draft
	unknownLease.Lease = ptr(strings.Repeat("c", 40))
	if _, err := publishApp(q, &unknownLease, draftAuthorize); err == nil || !strings.Contains(err.Error(), "requires a recorded publication of the current head") {
		t.Fatalf("unmanaged remote head reached the publisher: %v", err)
	}
	// A head Fleet itself authorized to push keeps that authorization when its publication receipt is lost.
	statusHead := strings.Repeat("d", 40)
	earlier := newID()
	write(func(q *Request) error {
		if err := executionWrite(q, &agentExecution{ID: earlier, SessionID: session, ProjectID: "fleet", TaskID: task.Id, HostID: ptr(host),
			State: "succeeded", CreatedAt: now.UnixMilli(), AgentConfig: jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"}),
			Dispatch: &agentDispatch{ProjectID: ptr("fleet"), WorkspaceKey: ptr(key)}}); err != nil {
			return err
		}
		return audit(q, "execution:"+earlier, "publishing_intent", nil, doc{
			"commandId": cmd, "requestId": "invented-lost-receipt", "authorizationKey": "invented-lost-receipt-key",
			"action": projectpublisher.RepublishDraft, "branch": branch, "head": statusHead,
			"draftRebase": true, "lease": strings.Repeat("b", 40), "number": 42,
		}, auditExtra{ProjectID: ptr("fleet")})
	})
	// An unnumbered intent cannot be tied to this PR, so its head stays refused.
	unnumberedHead := strings.Repeat("f", 40)
	write(func(q *Request) error {
		return audit(q, "execution:"+earlier, "publishing_intent", nil, doc{
			"commandId": cmd, "requestId": "invented-unnumbered", "authorizationKey": "invented-unnumbered-key",
			"action": "publish_draft", "branch": branch, "head": unnumberedHead,
		}, auditExtra{ProjectID: ptr("fleet")})
	})
	unnumbered := draft
	unnumbered.Lease = &unnumberedHead
	if _, err := publishApp(q, &unnumbered, draftAuthorize); err == nil || !strings.Contains(err.Error(), "requires a recorded publication of the current head") {
		t.Fatalf("unnumbered intent authorized a PR: %v", err)
	}
	// A head pushed by someone else has provider status receipts at most, never an authorization, and is refused.
	foreignHead := strings.Repeat("e", 40)
	write(func(q *Request) error {
		return audit(q, "publishing:"+projectpublisher.Repo, "status", nil, contract.PublishingHostRecord{
			ExecutionId: &source, SourceExecutionId: &source, ProjectId: ptr("fleet"), Provider: "github",
			Host: projectpublisher.Host, Repo: projectpublisher.Repo, Branch: branch, BaseBranch: ptr("main"), Number: 42,
			State: "OPEN", IsDraft: true, HeadSha: foreignHead,
		}, auditExtra{ProjectID: ptr("fleet")})
	})
	foreign := draft
	foreign.Lease = &foreignHead
	if _, err := publishApp(q, &foreign, draftAuthorize); err == nil || !strings.Contains(err.Error(), "requires a recorded publication of the current head") {
		t.Fatalf("unauthorized head reached the publisher: %v", err)
	}
	statusLease := draft
	statusLease.Lease = &statusHead
	statusLease.AgentToolKey, statusLease.RequestId = "invented-status-rebase", ptr("invented-status-rebase")
	statusAuthorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.Lease != statusHead || !op.DraftOnly {
			t.Fatalf("authorized rebase lost its lease: %+v", op)
		}
		return projectpublisher.Reply{Ticket: "invented-draft-rebase-ticket"}, nil
	}
	if got, err := publishApp(q, &statusLease, statusAuthorize); err != nil || deref(got.Ticket) != "invented-draft-rebase-ticket" {
		t.Fatalf("authorized draft head refused: %+v, %v", got, err)
	}
	// A relayed remote push (PR 2316 shape): it records no intent and its publication receipt was never
	// confirmed. Fleet's handed-out relay command for that exact head is the authorization.
	relayHead := strings.Repeat("9", 40)
	write(func(q *Request) error {
		return commandPut(q, &agentCommand{ID: newID(), ExecutionID: earlier, ProjectID: "fleet", HostID: host, Kind: "publishing",
			Status: "completed", HandedOut: ptr(true), Payload: jsonBytes(doc{
				"action": "publish_draft", "branch": branch, "expectedHeadSha": relayHead, "sourceExecutionId": earlier})})
	})
	// A relay still queued (not handed out) has pushed nothing yet and authorizes nothing.
	queuedHead := strings.Repeat("8", 40)
	write(func(q *Request) error {
		return commandPut(q, &agentCommand{ID: newID(), ExecutionID: earlier, ProjectID: "fleet", HostID: host, Kind: "publishing",
			Status: "pending", Payload: jsonBytes(doc{
				"action": "publish_draft", "branch": branch, "expectedHeadSha": queuedHead, "sourceExecutionId": earlier})})
	})
	queuedLease := draft
	queuedLease.Lease = &queuedHead
	if _, err := publishApp(q, &queuedLease, draftAuthorize); err == nil || !strings.Contains(err.Error(), "requires a recorded publication of the current head") {
		t.Fatalf("queued relay authorized a head: %v", err)
	}
	relayLease := draft
	relayLease.Lease = &relayHead
	relayLease.AgentToolKey, relayLease.RequestId = "invented-relay-rebase", ptr("invented-relay-rebase")
	relayAuthorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
		if op.Lease != relayHead || !op.DraftOnly || op.Number != 42 {
			t.Fatalf("relay rebase lost its lease: %+v", op)
		}
		return projectpublisher.Reply{Ticket: "invented-draft-rebase-ticket"}, nil
	}
	if got, err := publishApp(q, &relayLease, relayAuthorize); err != nil || deref(got.Ticket) != "invented-draft-rebase-ticket" {
		t.Fatalf("relayed draft head with a lost receipt refused: %+v, %v", got, err)
	}
	if _, err := publishingRecordRoute(q, &contract.PublishingHostRecord{
		HostId: host, CommandId: &cmd, ExecutionId: &source, RequestId: relayLease.RequestId, Action: &relayLease.Action,
		ProjectId: ptr("fleet"), SourceExecutionId: &source, Provider: "github", Host: projectpublisher.Host,
		Repo: projectpublisher.Repo, Branch: branch, BaseBranch: ptr("main"), Number: 42,
		State: "OPEN", IsDraft: true, HeadSha: deref(relayLease.ExpectedHeadSha),
		Result: jsonBytes(doc{"appAuthorizationKey": relayLease.AgentToolKey, "draftRebase": true, "expectedRemoteHeadSha": relayHead}),
	}); err != nil {
		t.Fatalf("record relay rebase readback: %v", err)
	}
	if _, err := publishingRecordRoute(q, &contract.PublishingHostRecord{
		HostId: host, CommandId: &cmd, ExecutionId: &source, RequestId: statusLease.RequestId, Action: &statusLease.Action,
		ProjectId: ptr("fleet"), SourceExecutionId: &source, Provider: "github", Host: projectpublisher.Host,
		Repo: projectpublisher.Repo, Branch: branch, BaseBranch: ptr("main"), Number: 42,
		State: "OPEN", IsDraft: true, HeadSha: deref(statusLease.ExpectedHeadSha),
		Result: jsonBytes(doc{"appAuthorizationKey": statusLease.AgentToolKey, "draftRebase": true, "expectedRemoteHeadSha": statusHead}),
	}); err != nil {
		t.Fatalf("record authorized rebase readback: %v", err)
	}
	if got, err := publishApp(q, &draft, draftAuthorize); err != nil || deref(got.Ticket) != "invented-draft-rebase-ticket" {
		t.Fatalf("owned draft rebase without a review = %+v, %v", got, err)
	}

	draft.AgentToolKey, draft.RequestId = "invented-draft-rebase-readback", ptr("invented-draft-rebase-readback")
	if _, err := publishApp(q, &draft, draftAuthorize); err != nil || draftAuthorizations != 2 {
		t.Fatalf("second authorization could not reconcile the exact draft: %v", err)
	}
	if _, err := publishingRecordRoute(q, &contract.PublishingHostRecord{
		HostId: host, CommandId: &cmd, ExecutionId: &source, RequestId: draft.RequestId, Action: &draft.Action,
		ProjectId: ptr("fleet"), SourceExecutionId: &source, Provider: "github", Host: projectpublisher.Host,
		Repo: projectpublisher.Repo, Branch: branch, BaseBranch: ptr("main"), Number: 42,
		State: "OPEN", IsDraft: true, HeadSha: deref(draft.ExpectedHeadSha),
		Result: jsonBytes(doc{"appAuthorizationKey": draft.AgentToolKey, "draftRebase": true, "expectedRemoteHeadSha": deref(draft.Lease)}),
	}); err != nil {
		t.Fatalf("record draft rebase readback: %v", err)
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
		workerCancellation := scope
		workerCancellation.CommandId, workerCancellation.ExecutionId = &cmd, &source
		if err := audit(q, "publishing:"+projectpublisher.Repo, "cancel_merge_request", nil, workerCancellation, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := checkAppPublishingVeto(q, &projectpublisher.Operation{Branch: branch, Number: 42}); err != nil {
			t.Fatalf("worker cancellation blocked reviewed rebase recovery: %v", err)
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "merge_veto", nil, scope, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "cancel_merge_request", nil, workerCancellation, auditExtra{ProjectID: ptr("fleet")}); err != nil {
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
		vetoCommand := newID()
		if err := insertPublishingCommand(q, host, vetoCommand, contract.PublishingCommandPayload{
			Action: "cancel_merge_request", ProjectId: "fleet", Repo: projectpublisher.Repo, Host: projectpublisher.Host,
			Provider: "github", BaseBranch: "main", Number: ptr(int64(43)),
		}); err != nil {
			return err
		}
		veto, err := commandGet(q, vetoCommand)
		if err != nil {
			return err
		}
		scope.Number, scope.Branch, scope.CommandId, scope.ExecutionId = 43, "fleet/invented-without-original-receipt", &vetoCommand, &veto.ExecutionID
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

	t.Run("fresh writer can publish while the earlier PR is open", func(t *testing.T) {
		start := doc{"projectId": "fleet", "taskId": task.Id, "profileId": "coding-worker",
			"startFresh": true, "requestId": "invented-fresh-writer", "text": "Publish the replacement on a fresh branch."}
		env.app.fenceTaskPublishing = func(context.Context, string) error {
			return fail(409, "A publishing push for this task is in progress")
		}
		defer func() { env.app.fenceTaskPublishing = nil }()
		if status, _ := env.callJSON(t, "POST", "/api/ops/session_start", start, env.ownerHeaders()); status != 409 {
			t.Fatalf("fresh writer started while the prior push still had custody: %d", status)
		}
		var fenced string
		env.app.fenceTaskPublishing = func(_ context.Context, taskID string) error {
			fenced = taskID
			return nil
		}
		var fresh contract.SessionStartReply
		env.opInto(t, "session_start", start, env.ownerHeaders(), &fresh)
		freshExecution, _ := jsonText(fresh.ExecutionId)
		if fresh.SessionId == session || freshExecution == "" || fenced != task.Id {
			t.Fatalf("fresh session did not queue a separate execution: %+v", fresh)
		}
		var command dispatchStartCommand
		if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			run, err := executionGetAs[dispatchExecution](q, freshExecution)
			if err != nil {
				return err
			}
			command, err = env.app.startCommand(q, &run, host, nil)
			if err != nil {
				return err
			}
			var payload contract.StartPayload
			var worktree contract.ProjectWorktree
			if err := json.Unmarshal(command.Payload, &payload); err != nil {
				return err
			}
			if err := json.Unmarshal(payload.Project["worktree"], &worktree); err != nil {
				return err
			}
			if deref(worktree.BaseRef) != "origin/main" || !isTrue(worktree.StartFromOrigin) {
				t.Fatalf("replacement checkout does not fetch main: %+v", worktree)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, env, "UPDATE execution SET state='running',host_id=$2 WHERE id=$1", freshExecution, host)
		lifecycleSQL(t, env, "UPDATE command SET status='accepted' WHERE id=$1", command.ID)
		freshRequest := b
		freshRequest.CommandId, freshRequest.ExecutionId = command.ID, freshExecution
		freshRequest.AgentToolKey, freshRequest.RequestId = "invented-fresh-authorization", ptr("invented-fresh-draft")
		freshRequest.ExpectedHeadSha = ptr(strings.Repeat("c", 40))
		reply, err := publishApp(q, &freshRequest, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
			if op.Branch != "fleet/"+fresh.SessionId || op.Branch == branch || op.Number != 0 || op.Head != *freshRequest.ExpectedHeadSha || op.TaskID != task.Id {
				t.Fatalf("fresh draft used the wrong publishing binding: %+v", op)
			}
			_, err := env.ownerStore.pool.Exec(env.ctx, "SELECT 1 FROM task WHERE id=$1 FOR UPDATE NOWAIT", task.Id)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("task handoff was not locked during ticket issuance: %v", err)
			}
			return projectpublisher.Reply{Ticket: "invented-fresh-ticket"}, nil
		})
		if err != nil || deref(reply.Ticket) != "invented-fresh-ticket" {
			t.Fatalf("replacement could not authorize a fresh draft: %+v, %v", reply, err)
		}
		previous := b
		previous.AgentToolKey, previous.RequestId = "invented-superseded-authorization", ptr("invented-superseded-draft")
		if _, err := publishApp(q, &previous, authorize); err == nil || !strings.Contains(err.Error(), "Publishing moved to a fresh writer") || hits != 1 {
			t.Fatalf("superseded writer reached the provider: %v, hits %d", err, hits)
		}
		for _, action := range []string{"mark_ready", "request_merge"} {
			if err := env.app.store.Write(env.ctx, q, []string{GLOBAL}, func(rq *Request) error {
				rq.person = rq.peopleSnapshot().person(testOwnerEmail)
				id := newID()
				if err := insertPublishingCommand(rq, host, id, contract.PublishingCommandPayload{
					Action: action, ProjectId: "fleet", Repo: projectpublisher.Repo, Provider: "github", Host: projectpublisher.Host,
					BaseBranch: "main", Branch: &branch, Number: ptr(int64(42)), MergeMethod: "squash", AutoMerge: true,
				}); err != nil {
					return err
				}
				c, err := commandGet(rq, id)
				if err != nil {
					return err
				}
				c.Status = "accepted"
				if err := commandPut(rq, &c); err != nil {
					return err
				}
				grant, err := appPublishingScope(rq, &contract.PublishingAppRequest{
					Action: action, HostId: host, CommandId: id, ExecutionId: c.ExecutionID,
				})
				if err == nil && (grant.op.Branch != branch || grant.op.TaskID != "") {
					return fmt.Errorf("operator action received the wrong grant: %+v", grant.op)
				}
				return err
			}); err != nil {
				t.Fatalf("operator %s on the earlier PR: %v", action, err)
			}
		}
		var replay contract.SessionStartReply
		env.opInto(t, "session_start", start, env.ownerHeaders(), &replay)
		if replay.SessionId != fresh.SessionId || !isTrue(replay.Existing) {
			t.Fatalf("replayed fresh start created another writer: %+v", replay)
		}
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
		{head, "Pass", true},
		{head, "**Pass** — no findings.", true},
		{head, "pass: no findings", true},
		{head, "Pass - no findings", true},
		{head, "Changes requested. The word Pass appears in the findings.", false},
		{head, "Fail: the invented change drops a check.", false},
		{head, "Passes with nits.", false},
		{head, "Pass with nits.", false},
		{strings.Repeat("b", 40), "Pass. Candidate " + head + " is referenced elsewhere.", false},
	} {
		report := "# Review\n\nhead_sha: " + tc.header + "\n\n## Verdict\n\n" + tc.verdict
		if passingRepublishReview(report, head) != tc.pass {
			t.Fatalf("wrong recovery approval for %q", report)
		}
	}
	for _, report := range []string{
		"head_sha: " + head + "\n\n## verdict\n\nPass\n",
		"**head_sha:** `" + head + "`\n\n## **Verdict**\n\n_Pass._\n",
		"head_sha: " + head + "\n\n## Verdict: Pass\n\n## Findings\n\nNone.\n",
	} {
		if !passingRepublishReview(report, head) {
			t.Fatalf("readable passing report refused: %q", report)
		}
	}
}

// Requirement: T-FLT-829 — rebase-recovery republish_draft requires a passing review from an independent reviewer session, never the writer itself.
// Risk: a writer saves its own Pass report and satisfies checkAppRepublish to force-push a rebased head without independent review.
func TestRepublishNeedsIndependentReviewer(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "republish-review-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution":   doc{"forge": true, "profiles": []string{"coding-worker"}},
			"repos":       []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"integration": doc{"mode": "pr", "autoMerge": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented republish fixture."}},
	}}, env.ownerHeaders(), &project)
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Rebase an invented change", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
	q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail},
		person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := env.app.store.Write(env.ctx, q, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	writer, source, cmd := newID(), newID(), newID()
	branch := "fleet/" + writer
	lease := strings.Repeat("b", 40)
	head := strings.Repeat("a", 40)
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	now := time.Now()
	write(func(q *Request) error {
		if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail), LastSeenAt: &now,
			Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{projectpublisher.Capability}})}); err != nil {
			return err
		}
		if err := sessionPut(q, &agentSession{ID: writer, ProjectID: "fleet", TaskID: task.Id, Access: "write", Branch: ptr(true),
			HostID: host, DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		if err := executionWrite(q, &agentExecution{ID: source, SessionID: writer, ProjectID: "fleet", TaskID: task.Id, HostID: ptr(host),
			State: "running", CreatedAt: now.UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		if err := commandPut(q, &agentCommand{ID: cmd, ExecutionID: source, SessionID: writer, HostID: host, Kind: "start", Status: "accepted",
			Payload: jsonBytes(contract.StartPayload{ProjectId: ptr("fleet"), Branch: ptr(true),
				Project: map[string]json.RawMessage{"execution": jsonBytes(contract.ProjectExecution{Forge: ptr(true)})}})}); err != nil {
			return err
		}
		return audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			ExecutionId: &source, SourceExecutionId: &source, ProjectId: ptr("fleet"), Provider: "github",
			Host: projectpublisher.Host, Branch: branch, BaseBranch: ptr("main"), Number: 42,
			State: "OPEN", HeadSha: lease,
		}, auditExtra{ProjectID: ptr("fleet")})
	})

	storeHost := "republish-review-store"
	env.registerHost(t, storeHost)
	objects := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := objects[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	oldSecrets := storeSecretsDir
	storeSecretsDir = t.TempDir()
	t.Cleanup(func() { storeSecretsDir = oldSecrets })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "republish-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, env, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('republish-store',$1,'fleet',$2,'reachable')`, storeHost, srv.URL)

	session := func(s agentSession) string {
		t.Helper()
		s.ID, s.ProjectID = newID(), "fleet"
		run := newID()
		write(func(q *Request) error {
			if err := sessionPut(q, &s); err != nil {
				return err
			}
			return executionWrite(q, &agentExecution{ID: run, SessionID: s.ID, ProjectID: "fleet", TaskID: task.Id,
				State: "running", CreatedAt: now.UnixMilli(), DirectedBy: testOwnerEmail})
		})
		return run
	}
	report := func(execution string) string {
		t.Helper()
		id := newID()
		b := []byte("head_sha: " + head + "\n\n## Verdict\n\nPass\n")
		hash := sha256hex(b)
		objects[hash] = b
		lifecycleSQL(t, env, `INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state,role)
			VALUES ($1,'fleet','prod',$2,$3,'text/markdown','code-review.md',$4,$5,'stored','original')`, id, hash, len(b), task.Id, execution)
		lifecycleSQL(t, env, `INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'republish-store','fleet','verified')`, id)
		return id
	}
	hits := 0
	authorize := func(_ context.Context, _ projectpublisher.Operation) (projectpublisher.Reply, error) {
		hits++
		return projectpublisher.Reply{Ticket: "invented-ticket"}, nil
	}
	republish := func(artifact string) error {
		_, err := publishApp(q, &contract.PublishingAppRequest{
			HostId: host, ExecutionId: source, CommandId: cmd, AgentToolKey: newID(),
			Action: projectpublisher.RepublishDraft, Number: ptr(int64(42)), Lease: &lease,
			ExpectedHeadSha: &head, RequestId: ptr(newID()), ArtifactId: &artifact,
			Title: ptr("Invented rebased PR"), Body: ptr("Invented body"),
		}, authorize)
		return err
	}
	refused := func(name, artifact, says string) {
		t.Helper()
		before := hits
		err := republish(artifact)
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != 409 || !strings.Contains(err.Error(), says) || hits != before {
			t.Fatalf("%s: got err=%v, hits=%d (before %d); want 409 containing %q without authorizing", name, err, hits, before, says)
		}
	}

	reviewer := jsonBytes(doc{"id": codexReviewProfile})
	refused("writer's own Pass report", report(source), "independent reviewer")
	refused("another writing session", report(session(agentSession{TaskID: task.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail})), "independent reviewer")
	refused("writer profile labelled reviewer", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: profile})), "independent reviewer")
	refused("branchless session that is no reviewer", report(session(agentSession{CreatedBySessionID: writer, Access: "read", Branch: ptr(false), AgentConfig: reviewer})), "independent reviewer")

	detachedUnpushed := session(agentSession{CreatedBySessionID: writer, CreatedByExecutionID: source, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: reviewer})
	before := hits
	if err := republish(report(detachedUnpushed)); err != nil || hits != before+1 {
		t.Fatalf("independent detached reviewer for unpushed rebased head failed: err=%v, hits=%d", err, hits)
	}
	detachedPriorCheckout := session(agentSession{CreatedBySessionID: writer, CreatedByExecutionID: source, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: reviewer, ReviewHead: lease})
	before = hits
	if err := republish(report(detachedPriorCheckout)); err != nil || hits != before+1 {
		t.Fatalf("independent detached reviewer with prior checkout reviewing staged rebase failed: err=%v, hits=%d", err, hits)
	}
}

// Requirement: record_code_review and rebase recovery read one verdict: the first line of the report's Verdict section.
// Risk: a failing review passes, or a passing one is unreadable, and the refusal cannot say which.
func TestReviewVerdict(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct{ report, head, verdict string }{
		{"head_sha: " + head + "\n\n## Verdict\n\nFail: drops a check.\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## VERDICT: **Fail** — drops a check\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## Verdict\n\nLooks fine.\n", head, ""},
		{"head_sha: " + head + "\n\nNo verdict section; Pass appears here.\n", head, ""},
		{"## Verdict\n\nPass\n", "", reviewPass},
		{"head_sha: " + head + "\n\n## Verdict\n\nPass-fail criteria are listed below.\n", head, ""},
		{"head_sha: " + head + "\n\n## Verdict\n\nPass \u2014 no findings.\n", head, reviewPass},
		{"```\nhead_sha: " + strings.Repeat("b", 40) + "\n## Verdict\nPass\n```\nhead_sha: " + head + "\n\n## Verdict\n\nFail: the quoted report is not this one.\n", head, reviewFail},
		{"head_sha: " + head + "\n\n## Verdict\n\n~~~\nPass\n~~~\n", head, ""},
		{"head_sha: " + head + "\nhead_sha: " + strings.Repeat("b", 40) + "\n\n## Verdict\n\nPass\n", head, reviewPass},
	} {
		if gotHead, got := reviewVerdict(tc.report); gotHead != tc.head || got != tc.verdict {
			t.Errorf("reviewVerdict(%q) = %q, %q; want %q, %q", tc.report, gotHead, got, tc.head, tc.verdict)
		}
	}
}

func TestFleetAppPublishingCloseFence(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "app-close-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true},
			"repos": []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing fixture."}},
	}}, env.ownerHeaders(), &project)
	head := strings.Repeat("a", 40)
	session := newID()
	branch := "fleet/" + session
	if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := sessionPut(q, &agentSession{ID: session, ProjectID: "fleet", Access: "write", Branch: ptr(true), HostID: host,
			DirectedBy: testOwnerEmail}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: newID(), SessionID: session, ProjectID: "fleet", HostID: ptr(host),
			State: "succeeded", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail})
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		branch, prefix string
		allowed        bool
	}{
		{branch, "fleet", true},
		{"fleet/invented-unowned", "fleet", false},
		{"fleet-other/invented", "fleet", false},
		{branch, "changed", false},
	} {
		t.Run(tc.branch+"/"+tc.prefix, func(t *testing.T) {
			var cmd, job string
			if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				now := time.Now()
				if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
					LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{
						projectpublisher.Capability, string(contract.CapabilityPublishingClosePrV2),
					}})}); err != nil {
					return err
				}
				job, cmd = newID(), newID()
				if err := executionWrite(q, &agentExecution{ID: job, ProjectID: "fleet", HostID: ptr(host),
					DirectedBy: testOwnerEmail, State: "running", CreatedAt: now.UnixMilli()}); err != nil {
					return err
				}
				return commandPut(q, &agentCommand{ID: cmd, ExecutionID: job, ProjectID: "fleet", HostID: host, Kind: "publishing", Status: "accepted",
					Payload: jsonBytes(contract.PublishingCommandPayload{Action: projectpublisher.ClosePR, ProjectId: "fleet", RequestId: cmd, RepoId: ptr("main"),
						Repo: projectpublisher.Repo, Provider: "github", Host: projectpublisher.Host, BaseBranch: "main",
						Branch: &tc.branch, Prefix: &tc.prefix, Number: ptr(int64(42)), ExpectedHeadSha: &head, MergeMethod: "squash",
						Body: ptr("Invented authorized comment")})})
			}); err != nil {
				t.Fatal(err)
			}
			q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
			b := contract.PublishingAppRequest{HostId: host, ExecutionId: job, CommandId: cmd, AgentToolKey: "invented-close",
				Action: projectpublisher.ClosePR, ExpectedHeadSha: &head, Body: ptr("Invented host override")}
			called := false
			_, err := publishApp(q, &b, func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
				called = true
				if op.Number != 42 || op.Branch != tc.branch || op.Prefix != tc.prefix || op.Head != head || op.Body != "Invented authorized comment" {
					t.Fatalf("close escaped command scope: %+v", op)
				}
				return projectpublisher.Reply{Result: json.RawMessage(`{"state":"closed","providerRepositoryId":1}`)}, nil
			})
			if called != tc.allowed || (err == nil) != tc.allowed {
				t.Fatalf("allowed %v, called %v, error %v", tc.allowed, called, err)
			}
		})
	}

	t.Run("operator cannot retire a branchless or read-only workspace", func(t *testing.T) {
		for _, tc := range []struct {
			access string
			branch bool
		}{{"read", true}, {"write", false}} {
			owner := newID()
			if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := sessionPut(q, &agentSession{ID: owner, ProjectID: "fleet", Access: tc.access, Branch: &tc.branch,
					HostID: host, DirectedBy: testOwnerEmail}); err != nil {
					return err
				}
				return executionWrite(q, &agentExecution{ID: newID(), SessionID: owner, ProjectID: "fleet",
					HostID: ptr(host), State: "succeeded", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail})
			}); err != nil {
				t.Fatal(err)
			}
			code, got := env.callJSON(t, "POST", "/api/ops/publishing_close_pr", contract.PublishingClosePrRequest{
				RequestId: "invented-unwritable-" + tc.access, ProjectId: "fleet",
				Branch: "fleet/" + owner, ExpectedHeadSha: head, Number: 42,
			}, env.ownerHeaders())
			if code != 403 || !strings.Contains(fmt.Sprint(got), "writable managed workspace") {
				t.Fatalf("operator close for %s branch=%t returned %d: %v", tc.access, tc.branch, code, got)
			}
		}
	})

	retryRetirement := func(t *testing.T, lostPollReply bool) {
		requestID := "invented-retirement-retry-" + t.Name()
		var cmd, job string
		write := func(fn func(*Request) error) {
			t.Helper()
			if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, fn); err != nil {
				t.Fatal(err)
			}
		}
		payload := contract.PublishingCommandPayload{
			Action: projectpublisher.ClosePR, ProjectId: "fleet", RequestId: requestID, RepoId: ptr("main"),
			Provider: "github", Host: projectpublisher.Host, Repo: projectpublisher.Repo, BaseBranch: "main",
			Branch: &branch, Prefix: ptr("fleet"), Number: ptr(int64(42)), ExpectedHeadSha: &head, MergeMethod: "squash",
			Body: ptr("invented closing comment"),
		}
		pollAt := func(q *Request, seen time.Time) error {
			return q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
				LastSeenAt: &seen, Payload: jsonBytes(hostPollObservationPayload{
					ActiveExecutions: &[]string{}, Capabilities: &[]string{projectpublisher.Capability, string(contract.CapabilityPublishingClosePrV2)},
				})})
		}
		queueAndHandOut := func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			var err error
			cmd, err = queueRetirementCommand(q, host, payload)
			if err != nil {
				return err
			}
			c, err := commandGet(q, cmd)
			if err != nil {
				return err
			}
			job = c.ExecutionID
			return q.db().CommandHandOut(q.ctx(), cmd)
		}
		abandon := func() {
			t.Helper()
			lifecycleSQL(t, env, `UPDATE execution SET started_at = now()-interval '20 minutes', last_seen_at = NULL WHERE id=$1`, job)
			if err := reconcileLostExecutions(env.ctx, env.app); err != nil {
				t.Fatal(err)
			}
		}
		write(queueAndHandOut)
		if lostPollReply {
			// A dropped first poll leaves only the command, before any provider inspection.
			oldCommand := cmd
			write(func(q *Request) error {
				q.person = q.peopleSnapshot().person(testOwnerEmail)
				got, err := queueRetirementCommand(q, host, payload)
				if err != nil || got != oldCommand {
					t.Fatalf("initial replay did not reuse the outstanding command: %q, %v", got, err)
				}
				return pollAt(q, time.Now().Add(-20*time.Minute))
			})
			abandon()
			write(func(q *Request) error {
				status, err := commandStatus(q, oldCommand)
				if err != nil || status != "stopped" {
					t.Fatalf("unconfirmed initial handout not fenced: %q, %v", status, err)
				}
				if err := pollAt(q, time.Now()); err != nil {
					return err
				}
				return queueAndHandOut(q)
			})
			if cmd == oldCommand {
				t.Fatal("fenced initial command was reused")
			}
		}

		readRetirement := func() db.ForgeRetirement {
			t.Helper()
			var row db.ForgeRetirement
			write(func(q *Request) error {
				var err error
				row, err = q.db().ForgeRetirementGet(q.ctx(), retirementID("fleet", requestID))
				return err
			})
			return row
		}
		q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
		b := contract.PublishingAppRequest{HostId: host, ExecutionId: job, CommandId: cmd, AgentToolKey: "invented-retry",
			Action: projectpublisher.ClosePR, ExpectedHeadSha: &head}
		assertSharedCommand := func() {
			t.Helper()
			write(func(q *Request) error {
				q.person = q.peopleSnapshot().person(testOwnerEmail)
				got, err := queueRetirementCommand(q, host, payload)
				if err != nil || got != b.CommandId {
					t.Fatalf("active retirement replay returned %q, %v, want %q", got, err, b.CommandId)
				}
				return nil
			})
		}
		const closedAt = "2026-12-07T21:00:00Z"
		const providerRepo = int64(123)
		var steps []string
		allowDelete := false
		authorize := func(_ context.Context, op projectpublisher.Operation) (projectpublisher.Reply, error) {
			steps = append(steps, op.RetirementStep)
			out := projectpublisher.RetirementObservation{URL: "https://github.com/" + projectpublisher.Repo + "/pull/42", ProviderRepositoryID: providerRepo}
			switch op.RetirementStep {
			case projectpublisher.RetireInspect:
				out.State = "open"
			case projectpublisher.RetireClose:
				assertSharedCommand()
				row := readRetirement()
				if row.State != "closing" || row.ProviderRepositoryID != providerRepo ||
					row.ExpectedHeadSha != head || row.SourceRef != branch || op.ProviderRepositoryID != providerRepo {
					t.Fatalf("close before durable and exact intent: %+v", row)
				}
				out.State, out.ClosedAt, out.ClosedBy = "closed", closedAt, projectpublisher.Actor
			case projectpublisher.RetireDelete:
				assertSharedCommand()
				row := readRetirement()
				if row.State != "closed" || op.ClosedAt != closedAt || op.ClosedBy != projectpublisher.Actor || op.Head != head {
					t.Fatalf("deletion without matching closure proof: %+v", row)
				}
				if !allowDelete {
					return projectpublisher.Reply{}, fmt.Errorf("invented transport failure deleting branch")
				}
				out.State, out.BranchAbsent = "closed", true
			case projectpublisher.RetireComment:
				row := readRetirement()
				if row.State != "done" || row.BlockedReason == nil {
					t.Fatalf("comment before branch removal was recorded: %+v", row)
				}
				assertSharedCommand()
			default:
				t.Fatalf("unexpected retirement step %+v", op)
			}
			return projectpublisher.Reply{Result: jsonBytes(out)}, nil
		}
		reply, err := publishApp(q, &b, authorize)
		if err != nil || !strings.Contains(deref(reply.Error), "transport failure") {
			t.Fatalf("first retirement attempt = %+v, %v", reply, err)
		}
		if row := readRetirement(); row.State != "closed" || deref(row.CommandID) != cmd {
			t.Fatalf("failed deletion lost the closure: %+v", row)
		}
		write(func(q *Request) error {
			if lostPollReply {
				return pollAt(q, time.Now().Add(-20*time.Minute))
			}
			if err := commandTransition(q, cmd, "accepted", nil); err != nil {
				return err
			}
			return pollAt(q, time.Now())
		})
		abandon()
		write(func(q *Request) error { return pollAt(q, time.Now()) })
		if err := kitOf(env.app).runOne(env.ctx, retirementQueue, &kitClaim{Key: retirementID("fleet", requestID)}); err != nil {
			t.Fatal(err)
		}
		row := readRetirement()
		if deref(row.CommandID) == "" || deref(row.CommandID) == cmd {
			t.Fatalf("reconciliation did not hand off the same retirement: %+v", row)
		}
		write(func(q *Request) error {
			retry, err := commandGet(q, *row.CommandID)
			if err != nil {
				return err
			}
			b.CommandId, b.ExecutionId = retry.ID, retry.ExecutionID
			return q.db().CommandHandOut(q.ctx(), retry.ID)
		})
		allowDelete = true
		reply, err = publishApp(q, &b, authorize)
		var result contract.PublishingClosePrReply
		if err != nil || reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil ||
			!result.BranchAbsent || result.RequestId != requestID {
			t.Fatalf("resumed retirement = %+v, %v", reply, err)
		}
		if got := strings.Join(steps, ","); got != "inspect,close,delete,delete,comment" {
			t.Fatalf("resumed retirement repeated a provider effect: %s", got)
		}
		if row := readRetirement(); row.State != "done" || row.BlockedReason != nil {
			t.Fatalf("branch absence and comment confirmation were not retained: %+v", row)
		}
	}
	t.Run("accepted-job-missing", func(t *testing.T) { retryRetirement(t, false) })
	t.Run("poll-reply-lost-and-host-offline", func(t *testing.T) { retryRetirement(t, true) })
}

func TestRetirementPublishingWakesEveryCaller(t *testing.T) {
	cmd := newID()
	t.Cleanup(func() {
		pubMu.Lock()
		delete(pubCmdOutcomes, cmd)
		pubMu.Unlock()
	})
	first, cancelFirst := publishingRegisterWaiter(cmd)
	defer cancelFirst()
	second, cancelSecond := publishingRegisterWaiter(cmd)
	defer cancelSecond()
	_, cancelThird := publishingRegisterWaiter(cmd)
	cancelThird()
	publishingNotifyCommand(cmd, "completed", "")
	for _, signal := range []chan struct{}{first, second} {
		select {
		case <-signal:
		default:
			t.Fatal("a caller waiting on the shared retirement missed completion")
		}
	}
}

func TestPublishingReceiptCheckActivity(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, b := range []contract.PublishingHostRecord{
		{State: "OPEN", Provider: "github", HeadSha: head, Result: json.RawMessage(`{"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}`)},
		{State: "OPEN", Provider: "gitlab", HeadSha: head, Result: jsonBytes(doc{"headPipeline": doc{"sha": head, "status": "success"}})},
	} {
		record := publishingRecordToContract(&b, "")
		if record.Stage != string(contract.DeliveryStagePrOpen) || deref(record.ChecksState) != "completed" {
			t.Fatalf("%s check completion not recorded: %+v", b.Provider, record)
		}
	}
	for _, status := range []string{"WAITING", "REQUESTED", "UNRECOGNIZED"} {
		t.Run(status, func(t *testing.T) {
			b := contract.PublishingHostRecord{State: "OPEN", Provider: "github", HeadSha: head,
				Result: jsonBytes(doc{"statusCheckRollup": []doc{{"status": "COMPLETED", "conclusion": "SUCCESS"}, {"status": status}}})}
			record := publishingRecordToContract(&b, "")
			if status == "UNRECOGNIZED" {
				if record.ChecksState != nil {
					t.Fatalf("unknown check status settled activity: %+v", record)
				}
			} else if record.Stage != string(contract.DeliveryStagePrCi) || deref(record.ChecksState) != "running" {
				t.Fatalf("pending check did not preserve activity: %+v", record)
			}
		})
	}
}
