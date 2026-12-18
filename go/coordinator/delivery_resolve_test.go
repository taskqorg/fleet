package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// The resolver gives exactly the branch each old formula gave (S1 of the delivery-flow brief), except the
// unkeyed blocker formula for a keyed workspace, which is the bug S1 fixes.
func TestResolveDeliveryMatchesOldFormulas(t *testing.T) {
	const sid = "4c1d0b7e-1f7a-4a57-9d36-1e2b3c4d5e6f"
	for _, path := range []struct {
		name, prefix string
		app          bool
	}{
		{"app", "fleet", true},         // the PDS18 App path: the Fleet repository on GitHub
		{"forge", "fleet", false},      // the executor forge path, default prefix
		{"forge-prefix", "gdz", false}, // the executor forge path, a project's own branch prefix
	} {
		for _, key := range []string{"", "invented-workspace"} {
			t.Run(path.name+"/keyed="+boolWord(key != ""), func(t *testing.T) {
				e := agentExecution{SessionID: sid}
				if key != "" {
					e.Dispatch = &agentDispatch{WorkspaceKey: &key}
				}
				project := contract.ProjectContext{Worktree: &contract.ProjectWorktree{BranchPrefix: &path.prefix}}
				got := resolveDelivery(e, path.prefix)
				// publicationExecutionBranch (publishing_app.go before S1), the checks of forge review, App
				// publication, review recovery and the source branch of publishing.
				old := path.prefix + "/" + contract.WorkspaceSession(sid, key)
				// The executor's managed branch: the worktree always carries the workspace key.
				worktree := contract.SessionBranch(project, contract.WorkspaceSession(sid, key))
				if got.Branch() != old || !got.Is(old) || got.Branch() != worktree {
					t.Fatalf("resolver %q, old formula %q, worktree branch %q", got.Branch(), old, worktree)
				}
				// The command-start formulas of publishing_app.go and forge_merge_problem.go.
				if start := resolveWorkspaceDelivery(path.prefix, sid, key).Branch(); start != old {
					t.Fatalf("workspace resolver %q, old formula %q", start, old)
				}
				// The pack workspace of publishing_app.go: "/" plus the branch below the prefix.
				if pack := resolveDelivery(e, "").Branch(); pack != "/"+strings.TrimPrefix(old, path.prefix+"/") {
					t.Fatalf("pack workspace %q from branch %q", pack, old)
				}
				// appBranchExecution's parser, now delivery.SessionOf.
				if session, ok := oldAppBranchSession(path.prefix, old); !ok || session != sid {
					t.Fatalf("old parser read %q, %v", session, ok)
				}
				if path.app && !projectpublisher.Required(contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}) {
					t.Fatal("the App path serves the Fleet repository")
				}
				// publishing_blockers.go:91 before S1 left the key out.
				unkeyed := path.prefix + "/" + sid
				if (key == "") != (got.Branch() == unkeyed) {
					t.Fatalf("unkeyed blocker formula %q against resolver %q", unkeyed, got.Branch())
				}
				if got.Is(path.prefix+"/invented-other") || got.Is("") {
					t.Fatal("resolver matched another branch")
				}
			})
		}
	}
}

func boolWord(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// oldAppBranchSession is appBranchExecution's parser before S1, kept to prove delivery.SessionOf equal.
func oldAppBranchSession(prefix, branch string) (string, bool) {
	sid, ok := strings.CutPrefix(branch, prefix+"/")
	if !ok || sid == "" || strings.Contains(sid, "/") {
		return "", false
	}
	if i := strings.LastIndexByte(sid, '-'); i >= 0 && len(sid)-i == 65 {
		sid = sid[:i]
	}
	return sid, true
}

// A keyed worker's blocker report names its real branch, so the snapshot's own pull request no longer
// refuses it (the S1 fix), and a pull request on another branch is still refused 409.
func TestReportedDeliveryBranchResolves(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project, task, worker, run = "resolve-fixture", "resolve-task", "resolve-worker", "resolve-run"
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "resolve-fixture", "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Resolver fixture", "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"id": "main", "remote": "https://github.com/example/resolve", "forge": "github"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr", "autoMerge": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Fixture for the delivery resolver."}},
	}}, h, &created)
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO task(id,project_id,title,state) VALUES ($1,$2,'Resolver fixture','in_progress')`, task, project); err != nil {
		t.Fatal(err)
	}
	key := "invented-workspace"
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
		if err := sessionPut(q, &agentSession{ID: worker, ProjectID: project, TaskID: task, DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: run, SessionID: worker, ProjectID: project, TaskID: task, DirectedBy: testOwnerEmail,
			State: "running", AgentConfig: profile, Dispatch: &agentDispatch{WorkspaceKey: &key}})
	})
	keyed := resolveDelivery(agentExecution{SessionID: worker, Dispatch: &agentDispatch{WorkspaceKey: &key}}, "fleet").Branch()
	head := strings.Repeat("b", 40)
	snapshot := func(branch string) {
		write(func(q *Request) error {
			return q.db().DeliverySnapshotPut(q.ctx(), jsonBytes(deliverySnapshot{Repos: map[string]deliverySnapRepo{"example/resolve": {
				Projects: []string{project}, CI: deliveryEvidence{ReadAt: time.Now(),
					Changes: map[int64]deliveryRevision{7: {Branch: branch, Base: "main", Head: head}}},
			}}}))
		})
	}
	report := func() error {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		_, err := e.app.runOp(q, "publishing_report_blocker", jsonBytes(contract.PublishingReportBlockerRequest{
			ProjectId: ptr(project), SourceExecutionId: ptr(run), Operation: "ci_logs", Reason: "access_unavailable",
			Number: ptr(int64(7)), ExpectedHeadSha: &head,
		}), nil)
		return err
	}

	snapshot("fleet/" + worker + "-" + contract.WorkspaceDirectory("other-workspace"))
	if refusal, ok := errors.AsType[*HTTPError](report()); !ok || refusal.Code != 409 || refusal.Msg != "The reported delivery belongs to another branch" {
		t.Fatalf("a pull request on another branch: got %v, want 409 belongs to another branch", refusal)
	}
	// Before S1 the report named fleet/<session> without the key and got the same 409 for its own PR.
	snapshot(keyed)
	if err := report(); err != nil {
		t.Fatalf("keyed worker's report on its own PR %s: %v", keyed, err)
	}
	var data []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM problem WHERE source=$1 AND project_id=$2`, publishingBlockerSource, project).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var evidence publishingBlockerData
	if err := json.Unmarshal(data, &evidence); err != nil || evidence.Delivery.Branch != keyed {
		t.Fatalf("blocker branch %q, want %q (%v)", evidence.Delivery.Branch, keyed, err)
	}
}

// App publication refuses a host command whose branch is not its source execution's change.
func TestAppPublicationSourceMustOwnBranch(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "app-source-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "execution": doc{"forge": true},
			"repos": []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented publishing fixture."}},
	}}, env.ownerHeaders(), &project)
	session, source := newID(), newID()
	key := "invented-workspace"
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := env.app.store.Write(env.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		now := time.Now()
		if err := q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{ID: host, Holder: ptr(testOwnerEmail),
			LastSeenAt: &now, Payload: jsonBytes(hostPollObservationPayload{Capabilities: &[]string{projectpublisher.Capability}})}); err != nil {
			return err
		}
		if err := sessionPut(q, &agentSession{ID: session, ProjectID: "fleet", Access: "write", Branch: ptr(true), HostID: host,
			DirectedBy: testOwnerEmail}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: source, SessionID: session, ProjectID: "fleet", HostID: ptr(host),
			State: "running", CreatedAt: now.UnixMilli(), DirectedBy: testOwnerEmail, Dispatch: &agentDispatch{WorkspaceKey: &key}})
	})
	own := resolveDelivery(agentExecution{SessionID: session, Dispatch: &agentDispatch{WorkspaceKey: &key}}, "fleet").Branch()
	for _, tc := range []struct {
		branch  string
		refused bool
	}{
		{"fleet/" + session, true}, // the unkeyed branch of a keyed workspace
		{"fleet/invented-other", true},
		{own, false},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			var cmd, job string
			write(func(q *Request) error {
				job, cmd = newID(), newID()
				if err := executionWrite(q, &agentExecution{ID: job, ProjectID: "fleet", HostID: ptr(host),
					DirectedBy: testOwnerEmail, State: "running", CreatedAt: time.Now().UnixMilli()}); err != nil {
					return err
				}
				return commandPut(q, &agentCommand{ID: cmd, ExecutionID: job, ProjectID: "fleet", HostID: host, Kind: "publishing", Status: "accepted",
					Payload: jsonBytes(contract.PublishingCommandPayload{Action: "status", ProjectId: "fleet", RequestId: cmd, RepoId: ptr("main"),
						Repo: projectpublisher.Repo, Provider: "github", Host: projectpublisher.Host, BaseBranch: "main",
						Branch: &tc.branch, Prefix: ptr("fleet"), SourceExecutionId: ptr(source), MergeMethod: "squash"})})
			})
			q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
			b := contract.PublishingAppRequest{HostId: host, ExecutionId: job, CommandId: cmd, AgentToolKey: "invented-source", Action: "status"}
			_, err := publishApp(q, &b, func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error) {
				return projectpublisher.Reply{Result: json.RawMessage(`{}`)}, nil
			})
			refusal, _ := errors.AsType[*HTTPError](err)
			mismatch := refusal != nil && refusal.Code == 403 && refusal.Msg == "Publishing source does not match the managed branch"
			if mismatch != tc.refused {
				t.Fatalf("branch %s: refused %v, got %v", tc.branch, tc.refused, err)
			}
		})
	}
}
