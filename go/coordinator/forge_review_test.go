package main

import (
	"context"
	"encoding/json"
	"errors"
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
)

// Requirement: T-FLT-27 — forge review validation refuses malformed repository slugs, branches, descriptions, and GitHub actor names.
// Risk: path injection, newline injection, or invalid GitHub status payloads bypass coordinator validation.
func TestForgeReviewInputValidation(t *testing.T) {
	for _, badRepo := range []string{"", "owner", "owner/repo/extra", "../repo", "owner/.."} {
		if validForgeRepoSlug(badRepo) {
			t.Fatalf("accepted bad repo %q", badRepo)
		}
	}
	if !validForgeRepoSlug("taskqorg/fleet") {
		t.Fatal("refused valid repo slug")
	}
	for _, badBranch := range []string{"", "/fleet/a", "fleet/a/", "fleet//a", "fleet/../a", "fleet/a b", "fleet/a\nb", "fleet/a:b"} {
		if validForgeBranch(badBranch) {
			t.Fatalf("accepted bad branch %q", badBranch)
		}
	}
	if !validForgeBranch("fleet/session-123") {
		t.Fatal("refused valid branch")
	}
	for _, badDesc := range []string{"", "   ", "line1\nline2", strings.Repeat("a", 141)} {
		if validForgeDescription(badDesc) {
			t.Fatalf("accepted bad description %q", badDesc)
		}
	}
	if !validForgeDescription("medium, 0 findings fixed") {
		t.Fatal("refused valid description")
	}
	for _, badActor := range []string{"", "a b", "a/b", "a\nb"} {
		if validForgeGithubActor(badActor) {
			t.Fatalf("accepted bad github actor %q", badActor)
		}
	}
	if !validForgeGithubActor("fleet-bot") {
		t.Fatal("refused valid github actor")
	}
}

// A source host and execution actor can have separate grants to the same repository's project.
func TestForgeSourceUsesCurrentProjectGrants(t *testing.T) {
	e := openTestCoordinator(t, false)
	const holder, project = "member@trial.test", "desiign"
	run := agentExecution{DirectedBy: testOwnerEmail, EffectiveAccount: jsonBytes(resolvedAccount{Holder: holder})}
	check := func(target string, allowed bool) {
		t.Helper()
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			person, err := forgeResolveActor(q, run, target, holder)
			if allowed {
				if err != nil || person == nil || person.Email != testOwnerEmail {
					t.Fatalf("granted source returned person=%v, err=%v", person, err)
				}
			} else {
				var denied *HTTPError
				if person != nil || !errors.As(err, &denied) || denied.Code != 403 {
					t.Fatalf("ungranted source returned person=%v, err=%v", person, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(project, true)
	check("hello-world", false)
	run.TakenFrom = "outsider@trial.test"
	check(project, false)
}

// Requirement: the required code-review check comes from a reviewer other than the writer (owner rule, T-FLT-751).
// Risk: the writer reviews its own branch and turns the required check green, so changes merge without independent review.
func TestCodeReviewNeedsIndependentReviewer(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host = projectpublisher.Executor
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "independent-review-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution":   doc{"forge": true, "profiles": []string{"coding-worker"}},
			"repos":       []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"integration": doc{"mode": "pr", "autoMerge": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, env.ownerHeaders(), &project)
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Review an invented change", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
	q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail},
		person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := env.app.store.Write(env.ctx, q, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	writer, source, command := newID(), newID(), newID()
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
		return commandPut(q, &agentCommand{ID: command, ExecutionID: source, SessionID: writer, HostID: host, Kind: "start", Status: "accepted"})
	})
	// session adds a session of the task's project and one running execution in it.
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

	storeHost := "independent-review-store"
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
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "review-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, env, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('review-store',$1,'fleet',$2,'reachable')`, storeHost, srv.URL)
	head := strings.Repeat("c", 40)
	// reportText stores an exact-head review report with the given text written by the execution.
	reportText := func(execution, text string) string {
		t.Helper()
		id, b := newID(), []byte(text)
		hash := sha256hex(b)
		objects[hash] = b
		lifecycleSQL(t, env, `INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,task_id,execution_id,state,role)
			VALUES ($1,'fleet','prod',$2,$3,'text/markdown','code-review.md',$4,$5,'stored','original')`, id, hash, len(b), task.Id, execution)
		lifecycleSQL(t, env, `INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'review-store','fleet','verified')`, id)
		return id
	}
	// report stores a passing exact-head review report written by the execution.
	report := func(execution string) string {
		t.Helper()
		return reportText(execution, "head_sha: "+head+"\n\n## Verdict\n\nPass\n")
	}
	record := func(artifact string) (contract.ForgeReviewReply, error) {
		return verifyForgeReview(q, &contract.ForgeReviewRequest{HostId: host, ExecutionId: source, CommandId: command,
			AgentToolKey: newID(), Repo: projectpublisher.Repo, Branch: "fleet/" + writer, HeadSha: head, ArtifactId: artifact,
			Description: "medium, 0 findings fixed", GithubActor: projectpublisher.Actor}, true)
	}
	attestations := func() int {
		t.Helper()
		var n int
		if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='code-review'`,
			"forge:"+projectpublisher.Repo+":"+head).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refusedWith := func(name, artifact string, says ...string) {
		t.Helper()
		before := attestations()
		reply, err := record(artifact)
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != 409 || reply.Verified {
			t.Fatalf("%s satisfied the code-review check: %+v, %v", name, reply, err)
		}
		if strings.Contains(err.Error(), "review pipeline") {
			t.Fatalf("%s refusal sends the writer to a review pipeline no project has: %v", name, err)
		}
		for _, want := range says {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s refusal does not say %q: %v", name, want, err)
			}
		}
		if attestations() != before {
			t.Fatalf("%s left a code-review attestation", name)
		}
	}
	startReviewer := `session_start (role "reviewer", reviewHeadSha "` + head + `", reviewBranch "fleet/` + writer + `")`
	refused := func(name, artifact string) {
		t.Helper()
		refusedWith(name, artifact, "independent reviewer", startReviewer)
	}
	accepted := func(name, artifact, reviewRun string) {
		t.Helper()
		before := attestations()
		reply, err := record(artifact)
		if err != nil || !reply.Verified || !reply.Independent || deref(reply.ReviewExecutionId) != reviewRun {
			t.Fatalf("%s did not satisfy the code-review check: %+v, %v", name, reply, err)
		}
		var independent bool
		if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT (value->>'independent')::boolean FROM audit_log
			WHERE target=$1 AND field='code-review' AND value->>'reviewExecutionId'=$2`,
			"forge:"+projectpublisher.Repo+":"+head, reviewRun).Scan(&independent); err != nil || !independent || attestations() != before+1 {
			t.Fatalf("%s attestation is not recorded as independent: %v, %v", name, independent, err)
		}
	}

	refused("the writer's own review", report(source))
	refused("another writing session", report(session(agentSession{TaskID: task.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail})))
	refused("a reviewer that writes a branch", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "write", Branch: ptr(true), AgentConfig: jsonBytes(doc{"id": codexReviewProfile})})))
	reviewer := jsonBytes(doc{"id": codexReviewProfile})
	refused("a branchless session that is no reviewer", report(session(agentSession{CreatedBySessionID: writer, Access: "read", Branch: ptr(false), AgentConfig: reviewer})))
	refused("a writer profile labelled reviewer", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: profile, ReviewHead: head})))
	refused("a reviewer without a profile", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "read", Branch: ptr(false), ReviewHead: head})))
	refusedWith("a reviewer checked out at the base", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: reviewer})),
		"started without reviewHeadSha", "reviewHeadSha \""+head+"\"")
	refusedWith("a reviewer checked out at another head", report(session(agentSession{CreatedBySessionID: writer, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: reviewer, ReviewHead: strings.Repeat("d", 40)})),
		"checked out head "+strings.Repeat("d", 40), "not head "+head)
	detached := session(agentSession{CreatedBySessionID: writer, CreatedByExecutionID: source, Role: "reviewer", Access: "read", Branch: ptr(false), AgentConfig: reviewer, ReviewHead: head})
	for _, c := range []struct{ name, text, says string }{
		{"a failing verdict", "head_sha: " + head + "\n\n## Verdict\n\nFail: the invented change drops a check.\n", "says Fail"},
		{"a report without a verdict", "head_sha: " + head + "\n\n## Verdict\n\nLooks fine to me.\n", "verdict is unreadable"},
		{"a passing verdict for another head", "head_sha: " + strings.Repeat("d", 40) + "\n\nAlso mentions " + head + ".\n\n## Verdict\n\nPass\n",
			"no \"head_sha: " + head + "\" line"},
	} {
		refusedWith("a detached reviewer's report with "+c.name, reportText(detached, c.text), c.says)
	}
	accepted("a detached reviewer's inline verdict", reportText(detached, "**head_sha:** `"+head+"`\n\n## Verdict: **Pass** — no findings.\n"), detached)
	accepted("a detached reviewer", report(detached), detached)
	if err := env.ownerStore.Write(env.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
		otherBranch := contract.PublishingHostRecord{
			ProjectId: ptr("fleet"), SourceExecutionId: &source, Number: 1855, State: "OPEN",
			IsDraft: true, Provider: "github", Host: "github.com", Repo: projectpublisher.Repo,
			Branch: "fleet/other-branch", BaseBranch: ptr("main"), HeadSha: head,
			Mergeable: ptr("CONFLICTING"),
			Result:    json.RawMessage(`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","observedAt":"2026-12-10T09:11:00Z"}`),
		}
		return audit(wq, "publishing:"+projectpublisher.Repo, "status", nil, otherBranch, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if reply, err := record(report(detached)); err != nil || !reply.Verified || !strings.Contains(deref(reply.Advice), "base: unknown") {
		t.Fatalf("review without existing publishing record for this branch = %+v, %v, want verified with base: unknown advice", reply, err)
	}
	if err := env.ownerStore.Write(env.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
		rec := contract.PublishingHostRecord{
			ProjectId: ptr("fleet"), SourceExecutionId: &source, Number: 1856, State: "OPEN",
			IsDraft: true, Provider: "github", Host: "github.com", Repo: projectpublisher.Repo,
			Branch: "fleet/" + writer, BaseBranch: ptr("main"), HeadSha: head,
			Mergeable: ptr("CONFLICTING"),
			Result:    json.RawMessage(`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","observedAt":"2026-12-10T09:12:00Z"}`),
		}
		return audit(wq, "publishing:"+projectpublisher.Repo, "status", nil, rec, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if reply, err := record(report(detached)); err != nil || !reply.Verified ||
		!strings.Contains(deref(reply.Advice), "base: conflicts with main") ||
		!strings.Contains(deref(reply.Advice), "Rebase before the next review request.") {
		t.Fatalf("review with conflicting publishing record = %+v, %v, want verified with base-conflict advice", reply, err)
	}
	if err := env.ownerStore.Write(env.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
		rec := contract.PublishingHostRecord{
			ProjectId: ptr("fleet"), SourceExecutionId: &source, Number: 1856, State: "OPEN",
			IsDraft: false, Provider: "github", Host: "github.com", Repo: projectpublisher.Repo,
			Branch: "fleet/" + writer, BaseBranch: ptr("main"), HeadSha: head,
			Mergeable: ptr("MERGEABLE"),
			Result:    json.RawMessage(`{"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","observedAt":"2026-12-10T09:15:00Z"}`),
		}
		return audit(wq, "publishing:"+projectpublisher.Repo, "status", nil, rec, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if reply, err := record(report(detached)); err != nil || !reply.Verified || deref(reply.Advice) != "" {
		t.Fatalf("review with clean publishing record = %+v, %v, want verified with no advice", reply, err)
	}
	// Cross-source ambiguity: a second PR number in deliveryBaseObs for the same branch and SHA forces base: unknown.
	recordDeliveryBaseObservation("fleet", "github", "github.com", projectpublisher.Repo, 1857, "fleet/"+writer, "release",
		forgeBaseState("github", "CONFLICTING", "DIRTY", false, head, time.Date(2026, 12, 10, 9, 16, 0, 0, time.UTC)))
	t.Cleanup(func() {
		deliveryBaseMu.Lock()
		delete(deliveryBaseObs, deliveryBaseKey("fleet", "github", "github.com", projectpublisher.Repo, 1857))
		deliveryBaseMu.Unlock()
	})
	if reply, err := record(report(detached)); err != nil || !reply.Verified || !strings.Contains(deref(reply.Advice), "base: unknown") {
		t.Fatalf("review with ambiguous PR numbers across audit and cache = %+v, %v, want verified with base: unknown", reply, err)
	}

	// pipelineStep starts the review step of a reviewed coding pipeline for the candidate head and returns its execution.
	pipelineStep := func(candidate string) string {
		t.Helper()
		var pipelineReview string
		write(func(q *Request) error {
			if err := apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: "youtrack", Provider: "youtrack",
				Intake: "all", Tools: toolNames("youtrack"), Access: connAccess{Projects: []string{"fleet"}}}); err != nil {
				return err
			}
			definition, err := loadPipelineDef(q, "coding-task-reviewed.json")
			if err != nil {
				return err
			}
			run, err := startRun(q, pipelineStartOptions{File: "coding-task-reviewed.json", ProjectID: ptr("fleet"), draft: definition,
				Example: jsonBytes(doc{"prompt": "Review the invented change.", "reviewHeadSha": candidate})})
			if err != nil {
				return err
			}
			const reviewIndex = 1
			if err := run.selectStep(q, reviewIndex); err != nil {
				return err
			}
			pipelineReview, err = startAgentStep(q, run, run.def(reviewIndex), run.row(reviewIndex), "Review the invented candidate", nil)
			if err != nil {
				return err
			}
			run.Steps[reviewIndex].ExecutionID = pipelineReview
			run.entry(reviewIndex).Dispatch.NativeExecutionId = &pipelineReview
			if err := run.put(q); err != nil {
				return err
			}
			e, err := getExecution(q, pipelineReview)
			if err != nil {
				return err
			}
			s, err := sessionByID(q, e.SessionID)
			if err != nil {
				return err
			}
			if detachedReview(&s) {
				t.Fatal("the pipeline review step fixture is a detached review; it would not test the pipeline route")
			}
			return nil
		})
		return pipelineReview
	}
	refusedWith("a pipeline review of another candidate", report(pipelineStep(strings.Repeat("d", 40))),
		"pipeline review was of candidate "+strings.Repeat("d", 40), startReviewer)
	pipelineReview := pipelineStep(head)
	accepted("a pipeline review step", report(pipelineReview), pipelineReview)
}

// Requirement: a reviewer started for the writer's own pushed head checks out that head (session_start reviewHeadSha).
// Risk: the reviewer reviews the base it was checked out at, or a writer points its reviewer at another branch.
func TestReviewerSessionStartsAtPushedHead(t *testing.T) {
	env := openTestCoordinator(t, false)
	const host, projectID = "review-checkout-host", "review-head"
	hostHeaders := map[string]string{"Authorization": "Bearer " + env.registerHost(t, host)}
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "review-head-project", "id": projectID, "content": doc{
		"settings": doc{"id": projectID, "name": "Review head", "contextFiles": []string{"rules.md"},
			"roles": doc{"reviewer": codexReviewProfile}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, env.ownerHeaders(), &project)
	if code, body := env.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
		Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, env, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('review-account','review-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{{"hostId": host, "binding": "review-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
		"take":     doc{"projects": []string{projectID}},
	}))
	reading := newID()
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded','review-account',$2,'{}')`, reading, host)
	lifecycleSQL(t, env, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES ($1,$2,false,'limit_reading',1,now(),$3)`,
		newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))
	var task contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Review an invented head", "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
	q := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) error {
		return env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, fn)
	}
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	writer, source, other, otherRun := newID(), newID(), newID(), newID()
	head := strings.Repeat("c", 40)
	if err := write(func(q *Request) error {
		for _, s := range [][2]string{{writer, source}, {other, otherRun}} {
			if err := sessionPut(q, &agentSession{ID: s[0], ProjectID: projectID, TaskID: task.Id, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
			if err := executionWrite(q, &agentExecution{ID: s[1], SessionID: s[0], ProjectID: projectID, TaskID: task.Id, State: "running",
				CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile,
				ProjectSnapshot: jsonBytes(doc{"settings": doc{"repos": []doc{{"id": "main", "remote": "https://github.com/taskqorg/review-head.git", "forge": "github"}}}})}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := func(requestID, branch, sha string) (contract.SessionStartReply, error) {
		var reply contract.SessionStartReply
		err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: &requestID, Role: ptr("reviewer"),
				CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &sha, ReviewBranch: &branch}
			q.body = jsonBytes(r)
			var err error
			reply, err = sessionStart(q, &r)
			return err
		})
		return reply, err
	}
	refused := func(name string, code int, says, branch, sha string) {
		t.Helper()
		var httpErr *HTTPError
		if _, err := start(newID(), branch, sha); !errors.As(err, &httpErr) || httpErr.Code != code || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: got %v, want %d %q", name, err, code, says)
		}
	}
	refused("a head that was never pushed", 409, "was not pushed with publish_draft", "fleet/"+writer, head)
	// An outside force-push leaves no receipt: an observation of the caller's own branch live at the exact head, taken
	// before the lock, admits it. The locked path does no network IO.
	repoNow := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/review-head"}
	defer func(prev func(*Request, string, string) (contract.RepoRef, bool)) { reviewRepoOf = prev }(reviewRepoOf)
	reviewRepoOf = func(*Request, string, string) (contract.RepoRef, bool) { return repoNow, true }
	liveHead := ""
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var block bool
	defer func(prev func(context.Context, *App, string, contract.RepoRef, string) (string, error)) {
		reviewLiveBranchHead = prev
	}(reviewLiveBranchHead)
	reviewLiveBranchHead = func(_ context.Context, _ *App, _ string, _ contract.RepoRef, branch string) (string, error) {
		if block {
			entered <- struct{}{}
			<-release
		}
		if branch != "fleet/"+writer {
			return "", nil
		}
		return liveHead, nil
	}
	body := func(branch, sha string) (json.RawMessage, *contract.SessionStartRequest) {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr(newID()), Role: ptr("reviewer"),
			CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &sha, ReviewBranch: &branch}
		return jsonBytes(r), &r
	}
	observe := func(branch, sha string) *reviewLiveHead {
		b, _ := body(branch, sha)
		return env.app.readReviewLiveHead(q, "session_start", b)
	}
	// start with a prior observation.
	startLive := func(live *reviewLiveHead, branch, sha string) error {
		return write(func(q *Request) error {
			_, r := body(branch, sha)
			q.reviewLive = live
			_, err := sessionReviewHead(q, r, projectID, true)
			return err
		})
	}
	wantRefused := func(name string, err error, code int, says string) {
		t.Helper()
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != code || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: got %v, want %d %q", name, err, code, says)
		}
	}
	runStart := func(branch, sha string) error {
		b, _ := body(branch, sha)
		_, err := env.app.runOp(&Request{app: env.app, person: q.person}, "session_start", b, nil)
		return err
	}
	// A blocked provider holds no write lock, through the real session_start dispatch (a preset-free reviewer start).
	unreceipted := strings.Repeat("e", 40)
	liveHead, block = unreceipted, true
	started := make(chan error, 1)
	go func() { started <- runStart("fleet/"+writer, unreceipted) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the provider was never read before the lock")
	}
	unrelated := make(chan error, 1)
	go func() { unrelated <- write(func(*Request) error { return nil }) }()
	select {
	case err := <-unrelated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a blocked provider read held the write lock")
	}
	close(release)
	if err := <-started; err != nil {
		t.Fatalf("an own branch live at the exact head was refused: %v", err)
	}
	block = false
	// The provider moves, the repository switches after the read, or the branch is foreign: refused.
	liveHead = strings.Repeat("d", 40)
	wantRefused("a live head that moved", runStart("fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	liveHead = unreceipted
	wantRefused("a foreign branch", runStart("fleet/"+other, unreceipted), 403, "not the calling agent's own branch")
	own := observe("fleet/"+writer, unreceipted)
	if own == nil || own.Observed != unreceipted || observe("fleet/"+other, unreceipted) != nil {
		t.Fatalf("observation %+v", own)
	}
	if err := startLive(own, "fleet/"+writer, unreceipted); err != nil {
		t.Fatalf("fresh observation refused: %v", err)
	}
	wantRefused("no observation", startLive(nil, "fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	old := *own
	old.At -= (reviewLiveMaxAge + time.Second).Milliseconds()
	wantRefused("a stale observation", startLive(&old, "fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	otherCaller := *own
	otherCaller.Execution = otherRun
	wantRefused("another caller's observation", startLive(&otherCaller, "fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	otherRepo := *own
	otherRepo.Repo.Slug = "elsewhere/repo"
	wantRefused("another repository", startLive(&otherRepo, "fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	repoNow.Slug = "elsewhere/repo" // the project switched repositories after the read
	wantRefused("a switched repository", startLive(own, "fleet/"+writer, unreceipted), 409, "was not pushed with publish_draft")
	repoNow.Slug = "taskqorg/review-head"
	liveHead = ""
	if err := write(func(q *Request) error {
		for _, s := range []string{writer, other} {
			if err := audit(q, "publishing:invented/review-head", "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(projectID), Branch: "fleet/" + s, HeadSha: head, Number: 7, State: "OPEN",
			}, auditExtra{ProjectID: ptr(projectID)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused("a head of another agent's branch", 403, "not the calling agent's own branch", "fleet/"+other, head)
	refused("a short head", 400, "reviewHeadSha", "fleet/"+writer, "c0ffee")

	reply, err := start("own-head", "fleet/"+writer, head)
	if err != nil {
		t.Fatalf("reviewer for the writer's own pushed head refused: %v", err)
	}
	var payload contract.StartPayload
	if err := write(func(q *Request) error {
		s, err := sessionByID(q, reply.SessionId)
		if err != nil {
			return err
		}
		if s.ReviewHead != head || !detachedReview(&s) {
			t.Fatalf("reviewer session head %q, detached %v", s.ReviewHead, detachedReview(&s))
		}
		turn, err := agentEnqueue(q, &s, "Review the pushed head.", newID(), nil, nil, host, nil)
		if err != nil {
			return err
		}
		run, err := executionGetAs[dispatchExecution](q, turn.ID)
		if err != nil {
			return err
		}
		command, err := env.app.startCommand(q, &run, host, nil)
		if err != nil {
			return err
		}
		return json.Unmarshal(command.Payload, &payload)
	}); err != nil {
		t.Fatal(err)
	}
	var worktree contract.ProjectWorktree
	if err := json.Unmarshal(payload.Project["worktree"], &worktree); err != nil || deref(worktree.BaseRef) != head {
		t.Fatalf("reviewer start does not check out the reviewed head: %s, %v", payload.Project["worktree"], err)
	}
}
