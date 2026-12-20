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
	"sync"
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
	const checkout = "/synthetic/review-head"
	repoNow := contract.RepoRef{Provider: "gitlab", Host: "forge.example.invalid", Slug: "synthetic/review-head"}
	settings := doc{
		"repos":        []doc{{"id": "main", "remote": "https://forge.example.invalid/synthetic/review-head.git", "forge": "gitlab"}},
		"environments": []doc{{"repo": "main", "hostId": host, "checkoutPath": checkout}},
	}
	hostHeaders := map[string]string{"Authorization": "Bearer " + env.registerHost(t, host)}
	otherRepoConfig := doc{"id": "other", "remote": "https://forge.example.invalid/synthetic/other.git", "forge": "gitlab"}
	multiRepos := append([]doc{otherRepoConfig}, settings["repos"].([]doc)...)
	multiEnvironments := append([]doc{{"repo": "other", "hostId": host, "checkoutPath": "/synthetic/other"}}, settings["environments"].([]doc)...)
	projectContent := func(repos, environments any) doc {
		return doc{
			"settings": doc{"id": projectID, "name": "Review head", "taskRunBudget": 4, "contextFiles": []string{"rules.md"},
				"roles": doc{"reviewer": codexReviewProfile}, "repos": repos, "environments": environments},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
		}
	}
	var project projectWriteResult
	env.opInto(t, "project_create", doc{"requestId": "review-head-project", "id": projectID,
		"content": projectContent(settings["repos"], settings["environments"]),
	}, env.ownerHeaders(), &project)
	updateRepos := func(repos, environments any) {
		t.Helper()
		env.opInto(t, "project_update", doc{"projectId": projectID, "requestId": newID(), "baseRevision": project.Revision,
			"content": projectContent(repos, environments),
		}, env.ownerHeaders(), &project)
	}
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
	env.opInto(t, "task_create", doc{"title": "Review an invented head", "projectId": projectID, "expectedOutcome": "Review exact trace F1", "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &task)
	q := &Request{app: env.app, person: env.app.peopleSnapshot().person(testOwnerEmail)}
	write := func(fn func(*Request) error) error {
		return env.app.store.Write(env.ctx, q, []string{GLOBAL, DISPATCH}, fn)
	}
	profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
	writer, source, other, otherRun := newID(), newID(), newID(), newID()
	head := strings.Repeat("c", 40)
	if err := write(func(q *Request) error {
		for _, pair := range [][2]string{{writer, source}, {other, otherRun}} {
			taskID := ""
			if pair[0] == writer {
				taskID = task.Id
			}
			if err := sessionPut(q, &agentSession{ID: pair[0], ProjectID: projectID, TaskID: taskID, Access: "write", Branch: ptr(true),
				DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
			if err := executionWrite(q, &agentExecution{ID: pair[1], SessionID: pair[0], ProjectID: projectID, TaskID: taskID, State: "running",
				CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile,
				ProjectSnapshot: jsonBytes(doc{"settings": settings})}); err != nil {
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
	// The writer started while A was the sole repository. Adding B ahead of A must not reroute the exact review.
	originalHead := strings.Repeat("9", 40)
	if err := write(func(q *Request) error {
		return audit(q, "publishing:"+repoNow.Slug, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(projectID), SourceExecutionId: &source, Branch: "fleet/" + writer, HeadSha: originalHead,
			Number: 7, State: "OPEN", Provider: repoNow.Provider, Host: repoNow.Host, Repo: repoNow.Slug,
		}, auditExtra{ProjectID: ptr(projectID)})
	}); err != nil {
		t.Fatal(err)
	}
	updateRepos(multiRepos, multiEnvironments)
	if _, err := start("existing-writer-after-reorder", "fleet/"+writer, originalHead); err != nil {
		t.Fatalf("writer's published head refused after adding a new first repository: %v", err)
	}
	// An outside force-push leaves no receipt. The locked path accepts only an exact pre-lock provider observation.
	liveHead := ""
	refused("a head that was never pushed", 409, "was not pushed with publish_draft", "fleet/"+writer, head)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var block bool
	defer func(prev func(context.Context, *App, string, contract.RepoRef, string) (string, error)) {
		reviewLiveBranchHead = prev
	}(reviewLiveBranchHead)
	reviewLiveBranchHead = func(_ context.Context, _ *App, _ string, ref contract.RepoRef, branch string) (string, error) {
		if block {
			entered <- struct{}{}
			<-release
		}
		if branch != "fleet/"+writer || ref != repoNow {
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
			_, _, err := sessionReviewHead(q, r, projectID, true)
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
	updateRepos(multiRepos[:1], multiEnvironments[:1]) // A was removed after the provider read.
	wantRefused("the repository was removed after observing its head", startLive(own, "fleet/"+writer, unreceipted),
		409, "review repository is missing, changed, or ambiguous")
	refused("the repository was removed despite its retained exact receipt", 409,
		"review repository is missing, changed, or ambiguous", "fleet/"+writer, originalHead)
	updateRepos(multiRepos, multiEnvironments)
	liveHead = ""
	collidingHead := strings.Repeat("a", 40)
	if err := write(func(q *Request) error {
		return audit(q, "publishing:synthetic/other", "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(projectID), SourceExecutionId: &source, Branch: "fleet/" + writer, HeadSha: collidingHead,
			Number: 7, State: "OPEN", Provider: repoNow.Provider, Host: repoNow.Host, Repo: "synthetic/other",
		}, auditExtra{ProjectID: ptr(projectID)})
	}); err != nil {
		t.Fatal(err)
	}
	wantRefused("a receipt in another repository for the same writer, branch and SHA",
		startLive(nil, "fleet/"+writer, collidingHead), 409, "was not pushed with publish_draft")
	liveHead = collidingHead
	if live := observe("fleet/"+writer, collidingHead); live == nil || live.Repo != repoNow ||
		startLive(live, "fleet/"+writer, collidingHead) != nil {
		t.Fatalf("an unrelated receipt suppressed the exact external-head check: %+v", live)
	}
	liveHead = ""
	if err := write(func(q *Request) error {
		for _, pair := range [][2]string{{writer, source}, {other, otherRun}} {
			if err := audit(q, "publishing:"+repoNow.Slug, "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(projectID), SourceExecutionId: ptr(pair[1]), Branch: "fleet/" + pair[0], HeadSha: head,
				Number: 7, State: "OPEN", Provider: repoNow.Provider, Host: repoNow.Host, Repo: repoNow.Slug,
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
	// An exact receipt from an earlier execution of the writer remains usable by its continuation.
	priorSource := source
	source = newID()
	multiSettings := doc{"repos": multiRepos, "environments": multiEnvironments}
	if err := write(func(q *Request) error {
		if err := executionWrite(q, &agentExecution{ID: source, SessionID: writer, ProjectID: projectID, TaskID: task.Id,
			State: "running", CreatedAt: nowMs(), DirectedBy: testOwnerEmail, AgentConfig: profile,
			ProjectSnapshot: jsonBytes(doc{"settings": multiSettings})}); err != nil {
			return err
		}
		for _, rec := range []contract.PublishingHostRecord{
			{SourceExecutionId: &otherRun, HeadSha: strings.Repeat("b", 40), Repo: repoNow.Slug},
			{SourceExecutionId: &priorSource, HeadSha: head, Repo: "synthetic/other"},
		} {
			rec.ProjectId, rec.Branch, rec.Number, rec.State = ptr(projectID), "fleet/"+writer, 7, "OPEN"
			rec.Provider, rec.Host = repoNow.Provider, repoNow.Host
			if err := audit(q, "publishing:"+rec.Repo, "publish_draft", nil, rec, auditExtra{ProjectID: ptr(projectID)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refused("multi-repository writer without a durable binding", 409, "review repository is missing, changed, or ambiguous", "fleet/"+writer, head)
	if err := write(func(q *Request) error {
		s, err := sessionByID(q, writer)
		if err != nil {
			return err
		}
		s.StartRepo = reviewRepoKey(repoNow)
		return sessionPut(q, &s)
	}); err != nil {
		t.Fatal(err)
	}
	refused("matching repository and head from a different conversation", 409, "was not pushed with publish_draft",
		"fleet/"+writer, strings.Repeat("b", 40))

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
		if s.ReviewHead != head || !detachedReview(&s) || s.StartRepo != reviewRepoKey(repoNow) {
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
	for _, want := range []string{"Review an invented head", "Review exact trace F1", task.Id} {
		if !strings.Contains(deref(payload.Text), want) {
			t.Fatalf("review start missing %q: %s", want, deref(payload.Text))
		}
	}
	var checkoutSettings struct {
		Repos        []projectRepo        `json:"repos"`
		Environments []projectEnvironment `json:"environments"`
	}
	if err := lenientDecode(jsonBytes(payload.Project), &checkoutSettings); err != nil ||
		len(checkoutSettings.Repos) != 1 || checkoutSettings.Repos[0].ID != "main" ||
		len(checkoutSettings.Environments) != 1 || checkoutSettings.Environments[0].CheckoutPath != checkout {
		t.Fatalf("reviewer checkout was not scoped to the writer's repository: %+v, %v", checkoutSettings, err)
	}
	var worktree contract.ProjectWorktree
	if err := json.Unmarshal(payload.Project["worktree"], &worktree); err != nil || deref(worktree.BaseRef) != head {
		t.Fatalf("reviewer start does not check out the reviewed head: %s, %v", payload.Project["worktree"], err)
	}
	var final contract.SessionStartReply
	if err := write(func(q *Request) error {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("last-review"), Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
		q.body = jsonBytes(r)
		var err error
		final, err = sessionStart(q, &r)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deref(final.NextAction) == "" || !strings.Contains(deref(final.NextAction), "no ordinary task-run slots") || len(final.ExecutionId) == 0 || string(final.ExecutionId) == "null" {
		t.Fatalf("missing admitted reviewer guidance: %+v", final)
	}
	if err := write(func(q *Request) error {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("last-review"), Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
		q.body = jsonBytes(r)
		replayed, err := sessionStart(q, &r)
		if err != nil {
			return err
		}
		if replayed.SessionId != final.SessionId || string(replayed.ExecutionId) != string(final.ExecutionId) || deref(replayed.NextAction) != deref(final.NextAction) {
			t.Fatalf("replay lost reviewer guidance: %+v", replayed)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Another wake's request must reuse the waiting review, and retrying its alias must preserve the same run.
	for i := 0; i < 2; i++ {
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("review-alias"), Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
			q.body = jsonBytes(r)
			again, err := sessionStart(q, &r)
			if err != nil {
				return err
			}
			if again.SessionId != final.SessionId || string(again.ExecutionId) != string(final.ExecutionId) || !strings.Contains(deref(again.NextAction), "no ordinary task-run slots") {
				t.Fatalf("waiting review reuse %d: %+v", i, again)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := write(func(q *Request) error {
		waiting, err := sessionByID(q, final.SessionId)
		if err != nil {
			return err
		}
		waiting.StartRepo = "gitlab:forge.example.invalid/synthetic/other"
		return sessionPut(q, &waiting)
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(func(q *Request) error {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("different-repo"),
			Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source,
			ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
		q.body = jsonBytes(r)
		_, err := sessionStart(q, &r)
		return err
	}); err == nil || !strings.Contains(err.Error(), "waiting review has a different or unconfirmed repository") {
		t.Fatalf("another repository reused the waiting reviewer: %v", err)
	}
	// A later run of the reviewer conversation must not replace the run the alias reused.
	if err := write(func(q *Request) error {
		return executionWrite(q, &agentExecution{ID: newID(), SessionID: final.SessionId, ProjectID: projectID, State: "running", CreatedAt: time.Now().UnixMilli() + 60000, DirectedBy: testOwnerEmail, AgentConfig: profile})
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(func(q *Request) error {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("review-alias"), Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
		q.body = jsonBytes(r)
		again, err := sessionStart(q, &r)
		if err != nil {
			return err
		}
		if string(again.ExecutionId) != string(final.ExecutionId) || !strings.Contains(deref(again.NextAction), "no ordinary task-run slots") {
			t.Fatalf("alias replay moved to a later run: %+v", again)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(final)
	if err != nil || !strings.Contains(string(encoded), "no ordinary task-run slots") {
		t.Fatalf("guidance absent from tool reply: %s %v", encoded, err)
	}
	var headlessTask contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Review without a head", "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &headlessTask)
	headlessWriter, headlessSource := newID(), newID()
	if err := write(func(q *Request) error {
		if err := sessionPut(q, &agentSession{ID: headlessWriter, ProjectID: projectID, TaskID: headlessTask.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		for _, id := range []string{headlessSource, newID(), newID()} {
			if err := executionWrite(q, &agentExecution{ID: id, SessionID: headlessWriter, ProjectID: projectID, TaskID: headlessTask.Id, State: "running", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var original contract.SessionStartReply
	for i := 0; i < 2; i++ {
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("headless-review"), Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &headlessWriter, CallerExecutionId: &headlessSource}
			q.body = jsonBytes(r)
			reply, err := sessionStart(q, &r)
			if err != nil {
				return err
			}
			if i == 0 {
				original = reply
			}
			if len(reply.ExecutionId) == 0 || string(reply.ExecutionId) == "null" || !strings.Contains(deref(reply.NextAction), "no ordinary task-run slots") || reply.SessionId != original.SessionId || string(reply.ExecutionId) != string(original.ExecutionId) {
				t.Fatalf("headless reviewer reply %d: %+v", i, reply)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A second request without reviewHead reuses the admitted run, and its own replay
	// remains bound to that run even if the conversation later gains another execution.
	for i := 0; i < 2; i++ {
		if i == 1 {
			if err := write(func(q *Request) error {
				return executionWrite(q, &agentExecution{ID: newID(), SessionID: original.SessionId, ProjectID: projectID, State: "running", CreatedAt: time.Now().UnixMilli() + 60000, DirectedBy: testOwnerEmail, AgentConfig: profile})
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr("headless-alias"), Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &headlessWriter, CallerExecutionId: &headlessSource}
			q.body = jsonBytes(r)
			again, err := sessionStart(q, &r)
			if err != nil {
				return err
			}
			if again.SessionId != original.SessionId || string(again.ExecutionId) != string(original.ExecutionId) || !strings.Contains(deref(again.NextAction), "no ordinary task-run slots") {
				t.Fatalf("headless alias %d: %+v", i, again)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A reviewer started with an explicit taskId and no writer caller is charged to that task like any other.
	for _, by := range []string{"role", "profileId"} {
		var explicitTask contract.TaskDetail
		env.opInto(t, "task_create", doc{"title": "Review by task id " + by, "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &explicitTask)
		if err := write(func(q *Request) error {
			other := newID()
			if err := sessionPut(q, &agentSession{ID: other, ProjectID: projectID, TaskID: explicitTask.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
			for i := 0; i < 3; i++ {
				if err := executionWrite(q, &agentExecution{ID: newID(), SessionID: other, ProjectID: projectID, TaskID: explicitTask.Id, State: "running", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var byTask contract.SessionStartReply
		for i := 0; i < 2; i++ {
			if err := write(func(q *Request) error {
				r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(explicitTask.Id), RequestId: ptr("explicit-task-review-" + by), Text: ptr("Review the task.")}
				if by == "role" {
					r.Role = ptr("reviewer")
				} else {
					r.ProfileId = ptr(codexReviewProfile)
				}
				q.body = jsonBytes(r)
				reply, err := sessionStart(q, &r)
				if err != nil {
					return err
				}
				if i == 0 {
					byTask = reply
				}
				if len(reply.ExecutionId) == 0 || string(reply.ExecutionId) == "null" || !strings.Contains(deref(reply.NextAction), "no ordinary task-run slots") || string(reply.ExecutionId) != string(byTask.ExecutionId) {
					t.Fatalf("explicit-task reviewer (%s) reply %d: %+v", by, i, reply)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A writer admitted in its last slot must never receive reviewer guidance.
	var writerTask contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Writer last slot", "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &writerTask)
	if err := write(func(q *Request) error {
		other := newID()
		if err := sessionPut(q, &agentSession{ID: other, ProjectID: projectID, TaskID: writerTask.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		for i := 0; i < 3; i++ {
			if err := executionWrite(q, &agentExecution{ID: newID(), SessionID: other, ProjectID: projectID, TaskID: writerTask.Id, State: "running", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
		}
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(writerTask.Id), RequestId: ptr("last-writer"), Role: ptr("worker"), Text: ptr("Do the task.")}
		q.body = jsonBytes(r)
		reply, err := sessionStart(q, &r)
		if err != nil {
			return err
		}
		if strings.Contains(deref(reply.NextAction), "admitted reviewer") {
			t.Fatalf("writer received reviewer guidance: %+v", reply)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A project may map its reviewer role to a non-standard profile. The same
	// last-slot notice must survive admission and replay for that role.
	var customContext contract.ProjectContextReply
	env.opInto(t, "project_context", doc{"projectId": projectID}, env.ownerHeaders(), &customContext)
	customContext.Content.Settings.Rest["roles"] = jsonBytes(doc{"reviewer": "pm"})
	env.opInto(t, "project_update", doc{"projectId": projectID, "requestId": "custom-review-role", "baseRevision": customContext.Revision, "content": customContext.Content}, env.ownerHeaders(), &projectWriteResult{})
	var customTask contract.TaskDetail
	env.opInto(t, "task_create", doc{"title": "Custom reviewer last slot", "projectId": projectID, "completionRequirements": doc{"visualImpact": "nonvisual"}}, env.ownerHeaders(), &customTask)
	customWriter, customSource := newID(), newID()
	if err := write(func(q *Request) error {
		other := customWriter
		if err := sessionPut(q, &agentSession{ID: other, ProjectID: projectID, TaskID: customTask.Id, Access: "write", Branch: ptr(true), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		for i := 0; i < 3; i++ {
			runID := newID()
			if i == 0 {
				runID = customSource
			}
			if err := executionWrite(q, &agentExecution{ID: runID, SessionID: other, ProjectID: projectID, TaskID: customTask.Id, State: "running", CreatedAt: time.Now().UnixMilli(), DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var custom contract.SessionStartReply
	for i := 0; i < 2; i++ {
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(customTask.Id), RequestId: ptr("custom-review"), Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &customWriter, CallerExecutionId: &customSource}
			q.body = jsonBytes(r)
			reply, err := sessionStart(q, &r)
			if err != nil {
				return err
			}
			if i == 0 {
				custom = reply
			}
			if string(reply.ProfileId) != `"pm"` || len(reply.ExecutionId) == 0 || string(reply.ExecutionId) == "null" || string(reply.ExecutionId) != string(custom.ExecutionId) || !strings.Contains(deref(reply.NextAction), "no ordinary task-run slots") {
				t.Fatalf("custom role review %d: %+v", i, reply)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	customID, _ := jsonText(custom.ExecutionId)
	var placementPreview dispatchExecution
	if err := write(func(q *Request) error {
		var err error
		placementPreview, err = executionGetAs[dispatchExecution](q, customID)
		if err != nil {
			return err
		}
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(customTask.Id), RequestId: ptr("custom-review-alias"), Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &customWriter, CallerExecutionId: &customSource}
		q.body = jsonBytes(r)
		reply, err := sessionStart(q, &r)
		if err != nil {
			t.Fatalf("custom reviewer alias was not reused: %v", err)
		}
		if reply.SessionId != custom.SessionId || string(reply.ExecutionId) != string(custom.ExecutionId) {
			t.Fatalf("custom reviewer duplicated instead of reuse: %+v", reply)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A different caller, profile, or head cannot spend this waiting review's identity.
	for name, mutate := range map[string]func(*contract.SessionStartRequest){
		"caller": func(r *contract.SessionStartRequest) {
			r.CallerSessionId = &headlessWriter
			r.CallerExecutionId = &headlessSource
		},
		"profile": func(r *contract.SessionStartRequest) { r.ProfileId = ptr(codexReviewProfile) },
		"head": func(r *contract.SessionStartRequest) {
			r.ReviewHeadSha = ptr(strings.Repeat("d", 40))
			r.ReviewBranch = ptr("fleet/" + customWriter)
		},
	} {
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(customTask.Id), RequestId: ptr("custom-other-" + name), Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &customWriter, CallerExecutionId: &customSource}
			mutate(&r)
			q.body = jsonBytes(r)
			reply, err := sessionStart(q, &r)
			if err == nil && reply.SessionId == custom.SessionId {
				t.Fatalf("%s reused a different waiting review: %+v", name, reply)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The flag is stored at admission: raising the budget later changes neither the replay nor the alias.
	var ctx contract.ProjectContextReply
	env.opInto(t, "project_context", doc{"projectId": projectID}, env.ownerHeaders(), &ctx)
	ctx.Content.Settings.Rest["taskRunBudget"] = jsonBytes(40)
	env.opInto(t, "project_update", doc{"projectId": projectID, "requestId": "review-budget-raise", "baseRevision": ctx.Revision, "content": ctx.Content}, env.ownerHeaders(), &projectWriteResult{})
	for _, id := range []string{"last-review", "review-alias"} {
		if err := write(func(q *Request) error {
			r := contract.SessionStartRequest{ProjectId: ptr(projectID), RequestId: ptr(id), Role: ptr("reviewer"), Text: ptr("Review this head."), CallerSessionId: &writer, CallerExecutionId: &source, ReviewHeadSha: &head, ReviewBranch: ptr("fleet/" + writer)}
			q.body = jsonBytes(r)
			again, err := sessionStart(q, &r)
			if err != nil {
				return err
			}
			if string(again.ExecutionId) != string(final.ExecutionId) || !strings.Contains(deref(again.NextAction), "no ordinary task-run slots") {
				t.Fatalf("%s after a budget raise: %+v", id, again)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	placed := placeReviewDuringWaitingReuse(t, env, q.person, placementPreview, host)
	customStart := func(q *Request, key string) (contract.SessionStartReply, error) {
		r := contract.SessionStartRequest{ProjectId: ptr(projectID), TaskId: ptr(customTask.Id), RequestId: &key, Role: ptr("reviewer"), Text: ptr("Review the task."), CallerSessionId: &customWriter, CallerExecutionId: &customSource}
		q.body = jsonBytes(r)
		return sessionStart(q, &r)
	}
	if err := write(func(q *Request) error {
		reply, err := customStart(q, "custom-review-alias")
		if err != nil {
			return err
		}
		if reply.SessionId != custom.SessionId || string(reply.ExecutionId) != string(custom.ExecutionId) ||
			string(reply.HostId) != string(jsonBytes(host)) || !strings.Contains(deref(reply.NextAction), "no ordinary task-run slots") {
			t.Fatalf("replay lost the placed original or its notice: %+v", reply)
		}
		command, err := commandGet(q, placed.ID)
		if err != nil {
			return err
		}
		if command.HostID != host || command.ExecutionID != customID {
			t.Fatalf("placement command changed after alias retry: %+v", command)
		}
		sessions, err := sessionsByStartRequest(q, projectID+":raced-review-alias")
		if len(sessions) != 0 {
			t.Fatal("the request that lost to placement left a session alias")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Only the execution owning the first start message can match its brief.
	lifecycleSQL(t, env, `UPDATE command SET status='completed' WHERE id=$1`, placed.ID)
	lifecycleSQL(t, env, `UPDATE execution SET state='succeeded', started_at=now(), ended_at=now() WHERE id=$1`, customID)
	var followupID string
	if err := write(func(q *Request) error {
		followup, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &custom.SessionId, RequestId: ptr("review-follow-up"),
			Text: ptr("Explain the remaining findings.")}, "")
		if err != nil {
			return err
		}
		if followup.execution == nil || deref(followup.execution.HostID) != "" || followup.execution.State != "preparing" {
			t.Fatalf("fixture did not leave the other brief waiting to place: %+v", followup.execution)
		}
		followupID = followup.execution.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(func(q *Request) error {
		fresh, err := customStart(q, "custom-review-new-after-placement")
		if err != nil {
			return err
		}
		if fresh.SessionId == custom.SessionId || string(fresh.ExecutionId) == string(jsonBytes(followupID)) ||
			len(fresh.ExecutionId) == 0 || string(fresh.ExecutionId) == "null" {
			t.Fatalf("fresh review reused a waiting turn with a different brief: %+v", fresh)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Log("placement kept the bound alias; a later waiting brief did not become the original review")
}

// Finish placement only after the concurrent reuse has found the still-unplaced execution and is waiting.
func placeReviewDuringWaitingReuse(t *testing.T, env *testCoordEnv, owner *Person, preview dispatchExecution, host string) dispatchStartCommand {
	t.Helper()
	ctx, cancel := context.WithTimeout(env.ctx, 8*time.Second)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	session := preview.SessionID
	claimedPID := make(chan int32, 1)
	finishPlacement := make(chan struct{})
	placementDone := make(chan error, 1)
	var placed dispatchStartCommand
	workers.Go(func() {
		placementDone <- env.app.store.writeOnce(ctx, nil, []string{"session:" + session}, func(q *Request) error {
			row, err := claimRow(q, preview.ID)
			if err != nil {
				return err
			}
			if row == nil {
				return errors.New("fixture reviewer is not waiting to place")
			}
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			claimedPID <- pid
			select {
			case <-finishPlacement:
			case <-ctx.Done():
				return ctx.Err()
			}
			// First placement can also write the session snapshot after claiming the execution.
			if _, err := sessionLocked(q, session); err != nil {
				return err
			}
			// The placement preview predates the alias. As in dispatch, use only its dispatch fields on the fresh row.
			row.Dispatch = preview.Dispatch
			placed, err = env.app.startCommand(q, row, host, nil)
			return err
		})
	})
	var pid int32
	select {
	case pid = <-claimedPID:
	case err := <-placementDone:
		t.Fatalf("placement stopped before claiming the reviewer: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	reuseDone := make(chan error, 1)
	workers.Go(func() {
		reuseDone <- env.app.store.writeOnce(ctx, &Request{app: env.app, person: owner}, []string{GLOBAL}, func(q *Request) error {
			s, err := sessionByID(q, session)
			if err != nil {
				return err
			}
			_, reused, err := reuseWaitingReview(q, &s, s.ProjectID+":raced-review-alias")
			if err != nil {
				return err
			}
			if reused {
				return errors.New("the reuse bound an alias after placement won")
			}
			return nil
		})
	})
	waitForBlockingPIDCount(t, env, ctx, pid, 1)
	close(finishPlacement)
	if err := <-placementDone; err != nil {
		t.Fatalf("reuse prevented placement: %v", err)
	}
	if err := <-reuseDone; err != nil {
		t.Fatalf("reuse did not recheck the placed row: %v", err)
	}
	return placed
}

func TestRestrictReviewCheckoutRetainsOnlyDeclaredInstructionSourceBindings(t *testing.T) {
	const host = "owner-mac"
	p := &contract.StartPayload{Project: map[string]json.RawMessage{
		"repos": jsonBytes([]projectRepo{
			{ID: "other", Remote: "https://github.com/taskqorg/other.git"},
			{ID: "specq", Remote: "https://github.com/taskqorg/specq.git", Connection: "source-credential"},
			{ID: "main", Remote: "https://github.com/taskqorg/fleet.git"},
		}),
		"environments": jsonBytes([]projectEnvironment{
			{HostID: host, Repo: ptr("specq"), CheckoutPath: "/fixtures/specq"},
			{HostID: host, Repo: ptr("main"), CheckoutPath: "/fixtures/fleet"},
			{HostID: "other-host", Repo: ptr("specq"), CheckoutPath: "/other/specq"},
			{HostID: host, Repo: ptr("other"), CheckoutPath: "/fixtures/other"},
		}),
		"contextSources": jsonBytes([]contract.ContextSource{{Repo: "specq", Revision: strings.Repeat("a", 40),
			Core: []contract.ContextSourceFile{{Path: "engineering/core.md", Sha256: strings.Repeat("b", 64)}},
		}}),
	}}
	const pin = "github:github.com/taskqorg/fleet"
	if err := restrictReviewCheckout(nil, "", host, p, pin); err != nil {
		t.Fatal(err)
	}
	var project contract.ProjectContext
	if err := json.Unmarshal(jsonBytes(p.Project), &project); err != nil {
		t.Fatal(err)
	}
	if len(project.Repos) != 1 || deref(project.Repos[0].Id) != "main" || len(project.Environments) != 1 ||
		deref(project.Environments[0].CheckoutPath) != "/fixtures/fleet" || len(project.ContextSources) != 1 {
		t.Fatalf("reviewer checkout leaked or lost its source manifest: %+v", project)
	}
	b := p.ContextSourceBindings
	if b == nil || len(b.Repos) != 1 || deref(b.Repos[0].Id) != "specq" ||
		deref(b.Repos[0].Remote) != "https://github.com/taskqorg/specq.git" || b.Repos[0].Connection != nil ||
		len(b.Environments) != 1 || deref(b.Environments[0].CheckoutPath) != "/fixtures/specq" {
		t.Fatalf("wrong source-only bindings: %+v", b)
	}
}
