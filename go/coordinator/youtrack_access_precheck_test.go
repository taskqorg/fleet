package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type ytPrecheckEnv struct {
	e           *testCoordEnv
	owner       map[string]string
	project     string
	email       string
	rights      []string // permission names the connection user holds
	ready       bool
	ready503    int  // readiness answers 503 this many times first
	readyNull   bool // the readiness answer has no ready field
	permsFail   bool
	readyRefuse bool // the readiness endpoint answers 403
	searchOut   any  // outside_issues_search answer; nil: an empty collection
	opened      int
	setTools    func([]string)
	allTools    []string
	connectTo   func()
}

// ytPrecheck: a project with the YouTrack connection, an outside-agent person and (when bind) a binding. The provider
// answers the app as not ready and the connection user's rights from env.rights.
func ytPrecheck(t *testing.T, project string, bind bool) *ytPrecheckEnv {
	t.Helper()
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	env := &ytPrecheckEnv{e: e, owner: e.ownerHeaders(), project: project, email: project + "@trial.test",
		rights: []string{"Update Project", "Update App Content", "Create Issue", "Update Issue"}}
	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "YT precheck", "contextFiles": []string{}}, "contextFiles": []doc{}}}, env.owner, &doc{})
	e.opInto(t, "people_update", doc{"email": env.email, "baseVersion": "", "name": "Fixture", "roles": []string{"operator"}, "projects": []string{project}}, env.owner, &doc{})
	env.setTools = func(tools []string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
				Tools: tools, Access: connAccess{Projects: []string{project}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	env.allTools = toolNames(youtrackConnection)
	env.setTools(env.allTools)
	issue := ytTestIssue(ytTestFirst, ytTestProject, ytTestReviewer, time.Now().Add(-time.Minute).UnixMilli())
	provider := &ytTestProvider{issues: map[string]youtrackIssue{ytTestFirst: issue}}
	old := youtrackOpen
	t.Cleanup(func() { youtrackOpen = old })
	youtrackOpen = func(_ context.Context, _ *App, _ string) (youtrackCall, func(), error) {
		env.opened++
		return func(ctx context.Context, tool string, args any) contract.CallLine {
			ok := func(v any) contract.CallLine {
				return contract.CallLine{Outcome: contract.CallOutcomeOk, Status: 200, Output: jsonBytes(v)}
			}
			switch tool {
			case "outside_comment_ready":
				if env.ready503 > 0 {
					env.ready503--
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 503}
				}
				if env.readyRefuse {
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 403, ErrorCode: new("http-403")}
				}
				if env.readyNull {
					return ok(doc{})
				}
				if env.ready {
					return ok(doc{"ready": true})
				}
				return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 404, ErrorCode: new("http-404")}
			case "handoff_permissions":
				if env.permsFail {
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 503}
				}
				var rows []doc
				for _, name := range env.rights {
					rows = append(rows, doc{"permission": doc{"key": "k", "name": name}, "global": true})
				}
				return ok(rows)
			case "outside_issues_search":
				if env.searchOut != nil {
					return ok(env.searchOut)
				}
				return ok([]doc{})
			case "outside_app":
				return ok(doc{"id": "9-1", "version": "1.0.0"})
			case "handoff_project_apps":
				return ok([]doc{{"id": "9-2", "app": doc{"id": "9-1"}}})
			case "handoff_app_settings":
				env.ready = true
				return ok(doc{"isActive": true})
			}
			return provider.call(ctx, tool, args)
		}, func() {}, nil
	}
	if bind {
		e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: newID(),
			ProjectId: project, YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestFirst},
			ReviewerUserId: new(ytTestReviewer), ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true},
			env.owner, &doc{})
	}
	return env
}

func (env *ytPrecheckEnv) askBody(level, request string) doc {
	return doc{"projectId": env.project, "requestId": request, "kind": "youtrack", "level": level,
		"people": []string{env.email}, "reason": "precheck"}
}

func (env *ytPrecheckEnv) ask(t *testing.T, level, request string) contract.AccessGrantView {
	t.Helper()
	var g contract.AccessGrantView
	env.e.opInto(t, "access_grant_ask", env.askBody(level, request), env.owner, &g)
	return g
}

func (env *ytPrecheckEnv) grant(t *testing.T, id string) contract.AccessGrantRead {
	t.Helper()
	var grants contract.AccessGrantsReply
	env.e.opInto(t, "access_grants", doc{"projectId": env.project}, env.owner, &grants)
	for _, g := range grants.Grants {
		if g.Id == id {
			return g
		}
	}
	t.Fatalf("grant %s not listed", id)
	return contract.AccessGrantRead{}
}

func (env *ytPrecheckEnv) approve(t *testing.T, g contract.AccessGrantView) {
	t.Helper()
	env.e.opInto(t, "question_answer", doc{"questionId": *g.QuestionId, "answer": approvalYes}, env.owner, &doc{})
	if err := kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work")); err != nil {
		t.Fatal(err)
	}
}

func (env *ytPrecheckEnv) refusal(t *testing.T, level, request string) string {
	t.Helper()
	status, body := env.e.callJSON(t, "POST", "/api/ops/access_grant_ask", env.askBody(level, request), env.owner)
	if status != 400 {
		t.Fatalf("ask answered %d, want one 400: %v", status, body)
	}
	return string(jsonBytes(body))
}

// State table, row asked: every checkable precondition holds, so the question opens. Row approved-waiting: a tool that
// vanishes after the ask leaves the approved grant provisioning with the missing item named, the approval is not rolled
// back, and access_grant_check activates it once the tool is back. Row active follows that check. Risk: an approved grant
// dropped to failed by something retry can fix, or ready with a required tool missing.
func TestYoutrackGrantWaitsAfterApproval(t *testing.T) {
	env := ytPrecheck(t, "ytp-wait", true)
	g := env.ask(t, "comment", "c1")
	if g.State != "asked" || g.QuestionId == nil {
		t.Fatalf("asked row: %+v", g)
	}
	env.setTools(slices.DeleteFunc(slices.Clone(env.allTools), func(n string) bool { return n == "project_app_attach" }))
	env.approve(t, g)
	got := env.grant(t, g.Id)
	if got.State != "provisioning" || got.Error == nil || !strings.Contains(*got.Error, "project_app_attach") {
		t.Fatalf("approved-waiting row: %+v", got)
	}
	env.setTools(env.allTools)
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	if err := kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work")); err != nil {
		t.Fatal(err)
	}
	if got := env.grant(t, g.Id); got.State != "ready" {
		t.Fatalf("active row: %+v", got)
	}
}

// A waiting grant is verified again by the queue five minutes later, not left alone and not failed.
func TestYoutrackWaitingGrantIsScheduledAgain(t *testing.T) {
	env := ytPrecheck(t, "ytp-probe", true)
	g := env.ask(t, "read", "r1")
	env.setTools([]string{"issue_get"})
	env.approve(t, g)
	var due time.Time
	if err := env.e.ownerStore.pool.QueryRow(env.e.ctx, `SELECT next_attempt_at FROM access_work WHERE grant_id = $1`, g.Id).Scan(&due); err != nil {
		t.Fatalf("a waiting grant keeps its work item: %v", err)
	}
	if d := time.Until(due); d < 4*time.Minute || d > 6*time.Minute {
		t.Fatalf("next probe in %v, want about 5 minutes", d)
	}
	if got := env.grant(t, g.Id); got.State != "provisioning" {
		t.Fatalf("state %s", got.State)
	}
}

// State table, row failed: a binding gone before approval records the answer and fails the grant; nothing is left open.
func TestYoutrackGrantFailsOnlyWhenRetryCannotFix(t *testing.T) {
	env := ytPrecheck(t, "ytp-fail", true)
	g := env.ask(t, "read", "r1")
	lifecycleSQL(t, env.e, `UPDATE youtrack_binding SET remote_project_id = '0-99' WHERE project_id = 'ytp-fail'`)
	env.e.opInto(t, "question_answer", doc{"questionId": *g.QuestionId, "answer": approvalYes}, env.owner, &doc{})
	got := env.grant(t, g.Id)
	if got.State != "failed" || got.Error == nil || !strings.Contains(*got.Error, "binding") {
		t.Fatalf("failed row: %+v", got)
	}
	var open int
	if err := env.e.ownerStore.pool.QueryRow(env.e.ctx, `SELECT count(*) FROM question WHERE id = $1 AND state = 'open'`, *g.QuestionId).Scan(&open); err != nil || open != 0 {
		t.Fatalf("the answered card stays open: %d, %v", open, err)
	}
}

// The ask lists every missing item at once: a missing tool and a missing YouTrack right in one 400, no question opened.
func TestYoutrackAskRefusalListsTwoMissingItems(t *testing.T) {
	env := ytPrecheck(t, "ytp-two", true)
	env.rights = []string{"Update Project"}
	env.setTools(slices.DeleteFunc(slices.Clone(env.allTools), func(n string) bool { return n == "project_apps" }))
	msg := env.refusal(t, "comment", "c1")
	for _, want := range []string{"project_apps", "connections_set_tools", "Update App Content", "(1)", "(2)"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal lacks %q: %s", want, msg)
		}
	}
	var n int
	if err := env.e.ownerStore.pool.QueryRow(env.e.ctx, `SELECT count(*) FROM access_grant WHERE project_id = $1`, env.project).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused ask stored %d grants: %v", n, err)
	}
}

// Missing binding and missing tools are one 400, never a 403 and a 409.
func TestYoutrackAskRefusalMergesBindingAndTools(t *testing.T) {
	env := ytPrecheck(t, "ytp-merge", false)
	env.setTools([]string{"issue_get"})
	msg := env.refusal(t, "read", "r1")
	if !strings.Contains(msg, "binding") || !strings.Contains(msg, "issues_search") {
		t.Fatalf("one refusal names both: %s", msg)
	}
}

// A right the app does not need while it is ready is not asked for, and a rights list that cannot be read never refuses.
func TestYoutrackAskLiveUnknownNeverRefuses(t *testing.T) {
	env := ytPrecheck(t, "ytp-unknown", true)
	env.rights = nil // an empty permission list is unreadable, not "no rights"
	env.ask(t, "comment", "c1")
	env.rights = []string{"Update Project"}
	env.ready = true
	env.ask(t, "comment", "c2")
}

// The ask returns within its deadline when the live read never answers; the unknown state does not refuse.
func TestYoutrackAskHonoursItsDeadline(t *testing.T) {
	env := ytPrecheck(t, "ytp-deadline", true)
	old := youtrackAskDeadline
	youtrackAskDeadline = 100 * time.Millisecond
	t.Cleanup(func() { youtrackAskDeadline = old })
	youtrackOpen = func(ctx context.Context, _ *App, _ string) (youtrackCall, func(), error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	start := time.Now()
	g := env.ask(t, "comment", "c1")
	if g.State != "asked" || time.Since(start) > 5*time.Second {
		t.Fatalf("ask took %v, state %s", time.Since(start), g.State)
	}
}

// A cold token whose mint is held by another caller stops at the deadline: the per-key wait honours the context.
func TestReadTokenWaitStopsAtDeadline(t *testing.T) {
	const key = "youtrack ytp-lock youtrack-handoff"
	release := readTokLocks.lock(key)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := readTokenForActor(ctx, nil, "youtrack", "ytp-lock", "youtrack-handoff")
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("waited %v, err %v", time.Since(start), err)
	}
}

// The ask's live reads never run inside its write transaction: while a concurrent writer holds the global lock the
// live read still starts, and the ask finishes once the lock is free.
func TestYoutrackAskLiveReadRunsOutsideGlobalLock(t *testing.T) {
	env := ytPrecheck(t, "ytp-lock", true)
	started := make(chan struct{}, 1)
	proceed := make(chan struct{})
	inner := youtrackOpen
	youtrackOpen = func(ctx context.Context, a *App, p string) (youtrackCall, func(), error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-proceed
		return inner(ctx, a, p)
	}
	done := make(chan error, 1)
	go func() {
		status, body := env.e.callJSON(t, "POST", "/api/ops/access_grant_ask", env.askBody("comment", "c1"), env.owner)
		if status != 200 {
			done <- &HTTPError{Code: status, Msg: string(jsonBytes(body))}
			return
		}
		done <- nil
	}()
	<-started
	// The ask is in its live read: another write needs the global lock and must not wait for it.
	wrote := make(chan error, 1)
	go func() {
		wrote <- env.e.app.store.Write(env.e.ctx, nil, []string{GLOBAL}, func(*Request) error { return nil })
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ask holds the global lock during its live read")
	}
	close(proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Unreadable app readiness is unknown: the app rights are not asked for, so the ask is not refused for them.
func TestYoutrackAskUnreadableReadinessNeverRefuses(t *testing.T) {
	env := ytPrecheck(t, "ytp-f4", true)
	env.rights = []string{"Create Issue"}
	env.readyRefuse = true
	env.ask(t, "comment", "c1")
}

// A right of a write grant that disappears between ask and approval keeps the approved grant waiting.
func TestYoutrackWriteWaitsWhenIssueRightDisappears(t *testing.T) {
	env := ytPrecheck(t, "ytp-f5", true)
	g := env.ask(t, "write", "w1")
	env.rights = []string{ytUpdate + " Project", ytUpdate + " App Content", "Create Issue"}
	env.approve(t, g)
	got := env.grant(t, g.Id)
	if got.State != "provisioning" || got.Error == nil || !strings.Contains(*got.Error, ytUpdate+" Issue") {
		t.Fatalf("%+v", got)
	}
}

// A read grant is active only after the live search returns a collection of the bound project.
func TestYoutrackReadActivationNeedsACollection(t *testing.T) {
	env := ytPrecheck(t, "ytp-f6", true)
	g := env.ask(t, "read", "r1")
	env.searchOut = map[string]any{"not": "a collection"}
	env.approve(t, g)
	if got := env.grant(t, g.Id); got.State != "provisioning" {
		t.Fatalf("%+v", got)
	}
	env.searchOut = []doc{{"project": doc{"id": "0-99"}}}
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	_ = kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work"))
	if got := env.grant(t, g.Id); got.State != "provisioning" {
		t.Fatalf("another project's rows: %+v", got)
	}
	env.searchOut = nil
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	_ = kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work"))
	if got := env.grant(t, g.Id); got.State != "ready" {
		t.Fatalf("%+v", got)
	}
}

// A ready grant whose tool vanished is moved to provisioning by access_grant_check, with the item named.
func TestYoutrackCheckMovesReadyGrantToWaiting(t *testing.T) {
	env := ytPrecheck(t, "ytp-f7", true)
	g := env.ask(t, "comment", "c1")
	env.approve(t, g)
	if got := env.grant(t, g.Id); got.State != "ready" {
		t.Fatalf("%+v", got)
	}
	env.setTools(slices.DeleteFunc(slices.Clone(env.allTools), func(n string) bool { return n == "project_app_attach" }))
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	if err := kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work")); err != nil {
		t.Fatal(err)
	}
	got := env.grant(t, g.Id)
	if got.State != "provisioning" || got.Error == nil || !strings.Contains(*got.Error, "project_app_attach") {
		t.Fatalf("%+v", got)
	}
}

// A missing connection names the operation that fixes that cause, not one fix for all.
func TestYoutrackRefusalNamesTheConnectionFix(t *testing.T) {
	env := ytPrecheck(t, "ytp-f8", true)
	if err := env.e.app.store.Write(env.e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
			Tools: env.allTools, Access: connAccess{Projects: []string{"other"}}})
	}); err != nil {
		t.Fatal(err)
	}
	if msg := env.refusal(t, "read", "r1"); !strings.Contains(msg, "connections_set_access") || strings.Contains(msg, "connections_update") {
		t.Fatal(msg)
	}
}

// A live read that outlives the deadline is abandoned, not waited for.
func TestUntilDeadlineReturnsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	_, ok := untilDeadline(ctx, func() int { <-release; return 1 })
	if ok || time.Since(start) > 2*time.Second {
		t.Fatalf("ok %v after %v", ok, time.Since(start))
	}
}

// An ask whose live result was read for another bound project is not refused by it.
func TestYoutrackLiveItemsApplyOnlyToTheirProject(t *testing.T) {
	l := youtrackLive{Remote: "0-1", Items: []string{"x"}}
	if len(l.itemsFor("0-2")) != 0 || len(l.itemsFor("0-1")) != 1 {
		t.Fatal("items cross projects")
	}
}

// A readiness answer without a ready field is unknown, not "not ready".
func TestYoutrackAskReadinessWithoutFieldIsUnknown(t *testing.T) {
	env := ytPrecheck(t, "ytp-r2f4", true)
	env.rights = []string{"Create Issue"}
	env.readyNull = true
	env.ask(t, "comment", "c1")
}

// A write grant stays waiting while its issue rights cannot be read, even with the app ready.
func TestYoutrackWriteWaitsWhileRightsUnreadable(t *testing.T) {
	env := ytPrecheck(t, "ytp-r2f5", true)
	g := env.ask(t, "write", "w1")
	env.ready, env.permsFail = true, true
	env.approve(t, g)
	if got := env.grant(t, g.Id); got.State != "provisioning" {
		t.Fatalf("%+v", got)
	}
}

// A successful check of a ready grant clears its queued probe, and a revoke clears one still queued.
func TestYoutrackCheckProbeIsCleared(t *testing.T) {
	env := ytPrecheck(t, "ytp-r2f7", true)
	g := env.ask(t, "read", "r1")
	env.approve(t, g)
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	if err := kitOf(env.e.app).passQueue(env.e.ctx, kitQueueNamed("access-work")); err != nil {
		t.Fatal(err)
	}
	var n int
	q := `SELECT count(*) FROM access_work WHERE grant_id = $1`
	if err := env.e.ownerStore.pool.QueryRow(env.e.ctx, q, g.Id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("probe left queued: %d %v", n, err)
	}
	env.e.opInto(t, "access_grant_check", doc{"grant": g.Id}, env.owner, &doc{})
	env.e.opInto(t, "access_grant_revoke", doc{"grant": g.Id}, env.owner, &doc{})
	if err := env.e.ownerStore.pool.QueryRow(env.e.ctx, q, g.Id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("revoke left work: %d %v", n, err)
	}
}

// Access, intake and tools of one connection are reported together.
func TestYoutrackRefusalListsConnectionProblemsTogether(t *testing.T) {
	env := ytPrecheck(t, "ytp-r2f8", true)
	if err := env.e.app.store.Write(env.e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "paused",
			Tools: []string{"issue_get"}, Access: connAccess{Projects: []string{"other"}}})
	}); err != nil {
		t.Fatal(err)
	}
	msg := env.refusal(t, "read", "r1")
	for _, want := range []string{"connections_set_access", "connections_set_intake", "connections_set_tools"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("lacks %s: %s", want, msg)
		}
	}
}

// The readiness answer that triggers setup decides which rights are verified: an unreadable first answer cannot be
// followed by a setup on a second one while the permissions are unavailable.
func TestYoutrackActivationUsesOneReadinessAnswer(t *testing.T) {
	env := ytPrecheck(t, "ytp-r3f5", true)
	g := env.ask(t, "comment", "c1")
	env.ready503, env.permsFail = 1, true
	env.approve(t, g)
	if got := env.grant(t, g.Id); got.State != "provisioning" || env.ready {
		t.Fatalf("%+v ready %v", got, env.ready)
	}
}
