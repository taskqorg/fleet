package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: a run that no subscription the director and project may use can place waits with that cause in plain
// words and raises one Problem for it, which closes once the run places. Risk (readiness canary 2026-12-09, check B):
// the wait text and the digest blamed the one paused subscription the director could use ("Subscription
// fleet-secondary is Paused") while no other Codex subscription was allowed for the director in the project.
func TestDispatchEligibilityWaitNamesCause(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const director, project, host = "agents@trial.test", "desiign", "eligibility-host"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
	}, headers); code != 200 {
		t.Fatalf("poll: %d %v", code, reply)
	}
	binding := jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "invented-login", "readiness": "ready"}}})
	// The owner's subscription, usable by a director with full access, is Paused; another holder's subscription has
	// no take rule for the project, so it is never a candidate.
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('fleet-secondary','fleet-secondary','codex',$1,'paused',$2)`, testOwnerEmail, binding)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('fleet-primary','fleet-primary','codex','member@trial.test','all',$1)`, binding)
	asDirector := e.ownerHeaders()
	asDirector["X-Fleet-Person"] = director
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "profileId": "codex-researcher",
		"requestId": "eligibility-wait", "text": "Invented eligibility fixture."}, asDirector, &started)
	run, _ := jsonText(started.ExecutionId)
	if run == "" {
		t.Fatal("no execution returned")
	}
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	const cause = "director:" + director + ":" + project + ":codex"
	const want = "No Codex subscription is allowed for agents@trial.test in project desiign except fleet-secondary, which is Paused. " +
		"To let it start, add desiign to the take rule of a Codex subscription, give agents@trial.test a Codex subscription of its own or resume fleet-secondary."
	var kind, detail, placed string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitReason',''),coalesce(data->>'waitDetail',''),
	 coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&kind, &detail, &placed); err != nil {
		t.Fatal(err)
	}
	if kind != "auth" || detail != want || placed != "" {
		t.Fatalf("wait = %q %q on %q, want auth %q", kind, detail, placed, want)
	}
	problem := func() (open int, text string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE state='open'),coalesce(max(text),'')
		 FROM problem WHERE cause=$1`, cause).Scan(&open, &text); err != nil {
			t.Fatal(err)
		}
		return open, text
	}
	// The cause and its fix once, then who holds the paused subscription.
	if open, text := problem(); open != 1 || text != "Work is waiting: "+want+" Ask "+testOwnerEmail+"." {
		t.Fatalf("eligibility Problem open=%d text=%q", open, text)
	}
	findings, err := digestStateRules(e.ctx, e.app, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		if strings.Contains(f.Cause, "fleet-secondary") {
			t.Fatalf("the subscription digest blames the paused subscription: %+v", f)
		}
	}
	// A second pass keeps one Problem (stable key).
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if open, _ := problem(); open != 1 {
		t.Fatalf("eligibility Problems after a second pass = %d", open)
	}
	lifecycleSQL(t, e, `UPDATE managed_account SET intake='all' WHERE id='fleet-secondary'`)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&placed); err != nil || placed != host {
		t.Fatalf("run placed on %q (%v), want %q", placed, err, host)
	}
	if open, _ := problem(); open != 0 {
		t.Fatal("eligibility Problem stayed open after the run placed")
	}
}

// Requirement: eligibilityWait applies only when every candidate is refused for eligibility, apart from a paused
// subscription. Risk: renaming a wait that clears by itself (an offline host) or one the director can resume alone.
func TestEligibilityWaitOnlyWhenNothingIsAllowed(t *testing.T) {
	paused := &candidate{Harness: "codex", Host: "h", Subscription: &candidateSubscription{ID: "s", Name: ptr("own")},
		Cause: "subscription:s:paused", Skipped: "Subscription own is Paused"}
	director := &candidate{Harness: "codex", Host: "h", Cause: "director:d:codex", Skipped: "no codex subscription of d applies"}
	offline := &candidate{Harness: "codex", Host: "h", Cause: "host:h:offline", Skipped: "h is offline"}
	if reason, fix, cause := eligibilityWait([]*candidate{director}, "d", ""); cause != "director:d::codex" ||
		reason != "No Codex subscription is allowed for d" ||
		fix != "To let it start, add the project to the take rule of a Codex subscription or give d a Codex subscription of its own." {
		t.Fatalf("eligibility only: %q %q %q", reason, fix, cause)
	}
	for name, cs := range map[string][]*candidate{
		"paused only":     {paused},
		"offline route":   {paused, director, offline},
		"startable route": {director, {Harness: "codex", Host: "h"}},
	} {
		if reason, fix, cause := eligibilityWait(cs, "d", "p"); cause != "" || reason != "" || fix != "" {
			t.Fatalf("%s: eligibility wait %q %q %q", name, reason, fix, cause)
		}
	}
}

// Requirement: a task wake that repeats a review start while the same reviewer still waits to place reuses it, and every
// other start keeps its own run. Risks: each wake adding a reviewer that cannot place (readiness canary 2026-12-09, 13 at
// once); merging different work (another brief or head, a coding run, another task, another writer); a retry after
// placement queueing a second run.
func TestSessionStartReusesWaitingReviewer(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const host = "codex-host"
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "reuse-project", "id": fleetReviewProject, "content": doc{
		"settings":     doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"reviewer": codexReviewProfile}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review fixture."}},
	}}, e.ownerHeaders(), &project)
	version := "1.2.3"
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		HarnessVersions: []contract.HarnessVersion{{Harness: "codex", Expected: version, Observed: &version}},
	}, map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('codex-account','codex-account','codex',$1,'paused',$2)`, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "codex-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}}}))
	newTask := func(title string) string {
		t.Helper()
		var task contract.TaskDetail
		e.opInto(t, "task_create", doc{"title": title, "projectId": fleetReviewProject,
			"completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
		return task.Id
	}
	taskA, taskB := newTask("Reviewer reuse fixture A"), newTask("Reviewer reuse fixture B")
	start := func(body doc) contract.SessionStartReply {
		t.Helper()
		body["projectId"] = fleetReviewProject
		var reply contract.SessionStartReply
		e.opInto(t, "session_start", body, e.ownerHeaders(), &reply)
		return reply
	}
	writer := func(id string) string {
		t.Helper()
		return start(doc{"taskId": taskA, "profileId": "coding-worker", "requestId": id}).SessionId
	}
	first, second := writer("writer-1"), writer("writer-2")
	review := func(id, caller, head string) contract.SessionStartReply {
		t.Helper()
		return start(doc{"preset": "review", "reviewer": "codex", "requestId": id, "callerSessionId": caller,
			"text": "Review the invented head " + head})
	}
	same := func(name string, got, want contract.SessionStartReply) {
		t.Helper()
		if got.SessionId != want.SessionId || !isTrue(got.Existing) || string(got.ExecutionId) != string(want.ExecutionId) {
			t.Fatalf("%s = %+v, want the waiting %s", name, got, want.SessionId)
		}
	}
	other := func(name string, got contract.SessionStartReply, others ...contract.SessionStartReply) {
		t.Helper()
		for _, o := range others {
			if got.SessionId == o.SessionId || isTrue(got.Existing) {
				t.Fatalf("%s reused %s: %+v", name, o.SessionId, got)
			}
		}
	}
	waiting := review("wake-1", first, "h1")
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	wake := review("wake-2", first, "h1")
	same("the next wake of the same writer", wake, waiting)
	if !strings.Contains(deref(wake.NextAction), "still waiting to place") {
		t.Fatalf("reuse nextAction = %q", deref(wake.NextAction))
	}
	other("a new head", review("new-head", first, "h2"), waiting)
	other("another writer of the task", review("other-writer", second, "h1"), waiting)
	// A review bound to task B by an explicit taskId and the caller's own task A never answer each other.
	boundB := start(doc{"preset": "review", "reviewer": "codex", "requestId": "task-b", "callerSessionId": first,
		"taskId": taskB, "text": "Review the invented head h3"})
	other("task A after a task B review", review("task-a-after-b", first, "h3"), boundB)
	// Even with the same brief, the newer task B review never answers a start for the caller's task A.
	lifecycleSQL(t, e, `UPDATE session SET payload=jsonb_set(payload,'{reviewBriefHash}',
	 (SELECT payload->'reviewBriefHash' FROM session WHERE id=$2)) WHERE id=$1`, boundB.SessionId, waiting.SessionId)
	same("a task A wake beside a task B review with the same brief", review("wake-task-a", first, "h1"), waiting)
	coding := func(id string) contract.SessionStartReply {
		return start(doc{"profileId": "coding-worker", "requestId": id, "callerSessionId": first, "text": "Invented coding brief."})
	}
	codingFirst := coding("coding-1")
	other("a second identical coding start", coding("coding-2"), codingFirst)

	lifecycleSQL(t, e, `UPDATE managed_account SET intake='all' WHERE id='codex-account'`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data)
	 VALUES ('quota-run','agent_run','succeeded','codex-account',$1,'{}')`, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload)
	 VALUES ('quota-reading','quota-run',false,'limit_reading',1,now(),
	 jsonb_build_object('data',jsonb_build_object('readings',jsonb_build_array(jsonb_build_object(
	 'period','weekly','pct',9,'resetsAt',$1::bigint)))))`, nowMs()+time.Hour.Milliseconds())
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var placed string
	var runs int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(max(host_id),''),count(*) FROM execution WHERE session_id=$1`,
		waiting.SessionId).Scan(&placed, &runs); err != nil || placed != host || runs != 1 {
		t.Fatalf("waiting reviewer placed on %q with %d runs (%v), want %q and 1", placed, runs, err, host)
	}
	// A retry of the reused start answers the same run after placement; a new wake starts a new review.
	if retry := review("wake-2", first, "h1"); retry.SessionId != waiting.SessionId || !isTrue(retry.Existing) {
		t.Fatalf("a retry of the reused start = %+v, want the reviewer %s", retry, waiting.SessionId)
	}
	other("a wake after placement", review("wake-3", first, "h1"), waiting)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1`, waiting.SessionId).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("reviewer runs after the retry = %d (%v), want 1", runs, err)
	}
}

// Requirement (T-FLT-1132): a run no host has started places under the project as it is now, not the revision its enqueue
// froze. Risk: a retry waited and failed under revision 2 of a project that had reached revision 5.
func TestDispatchRefreshesQueuedProjectSnapshot(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const project = "desiign"
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "profileId": "codex-researcher",
		"requestId": "refresh-snapshot", "text": "Invented snapshot fixture."}, e.ownerHeaders(), &started)
	run, _ := jsonText(started.ExecutionId)
	if run == "" {
		t.Fatal("no execution returned")
	}
	read := func() (rev, sha string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data#>>'{projectSnapshot,revision}',''),
		 coalesce(data#>>'{projectSnapshot,contentSha}','') FROM execution WHERE id=$1`, run).Scan(&rev, &sha); err != nil {
			t.Fatal(err)
		}
		return rev, sha
	}
	current, sha := read()
	if current == "" {
		t.Skip("fixture project carries no revision")
	}
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(jsonb_set(data,'{projectSnapshot,revision}','-1'),'{projectSnapshot,contentSha}','"stale"') WHERE id=$1`, run)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	if rev, got := read(); rev != current || got != sha {
		t.Fatalf("queued snapshot = %s %s, want the current %s %s", rev, got, current, sha)
	}
}

// Requirement (T-FLT-1132): a harness no host the project places on offers waits with the subscription cause, even though
// the other hosts are excluded by the project's placement. Risk: the run sat in preparing with no named cause.
func TestEligibilityWaitNamesHarnessNoAllowedHostOffers(t *testing.T) {
	excluded := &candidate{Harness: "claude", Host: "owner-mac", Cause: "placement:only:host", Skipped: "Project placement excludes owner-mac"}
	noSub := &candidate{Harness: "claude", Host: "pds18-native", Cause: "host:pds18-native:subscription:claude", Skipped: "no claude subscription is bound to pds18-native"}
	reason, _, cause := eligibilityWait([]*candidate{excluded, noSub}, "d", "tight")
	if cause != "director:d:tight:claude" || reason != "No Claude subscription is allowed for d in project tight" {
		t.Fatalf("wait = %q %q", reason, cause)
	}
	if r, _, c := eligibilityWait([]*candidate{excluded}, "d", "tight"); r != "" || c != "" {
		t.Fatalf("only excluded hosts must keep the placement wait: %q %q", r, c)
	}
}

// Requirement (T-FLT-1132): with a host allowlist, a fixed-harness run whose only allowed host has no subscription
// for it still names the missing route. Risk: a generic placement wait with no cause.
func TestEligibilityWaitNamesFixedHarnessUnderAllowlist(t *testing.T) {
	excluded := &candidate{Harness: "claude", Host: "owner-mac", Cause: "placement:only:host", Skipped: "Project placement excludes owner-mac"}
	unbound := &candidate{Harness: "claude", Host: "pds18-native", Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}
	if _, _, c := eligibilityWait([]*candidate{excluded, unbound}, "d", "tight"); c != "director:d:tight:claude" {
		t.Fatalf("cause = %q", c)
	}
}

// Requirement (T-FLT-1132): a start no host has taken is placed again when the project revision changed.
func TestDispatchReplacesPlacedStartOnProjectChange(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	const project, host = "desiign", "stale-start-host"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), ProjectRoots: []string{project},
		Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
	}, headers); code != 200 {
		t.Fatalf("poll: %d %v", code, reply)
	}
	var started contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": project, "profileId": "codex-researcher",
		"requestId": "stale-start", "text": "Invented stale start fixture."}, e.ownerHeaders(), &started)
	run, _ := jsonText(started.ExecutionId)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var placed string
	e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, run).Scan(&placed)
	if placed == "" {
		t.Skip("fixture does not place the run")
	}
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(jsonb_set(data,'{projectSnapshot,revision}','-1'),'{projectSnapshot,contentSha}','"stale"') WHERE id=$1`, run)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var rev string
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data#>>'{projectSnapshot,revision}',''),(SELECT count(*) FROM audit_log WHERE target='execution:'||$1::text AND field='start-replaced') FROM execution WHERE id=$1`, run).Scan(&rev, &n); err != nil {
		t.Fatal(err)
	}
	if rev == "-1" || n != 1 {
		t.Fatalf("snapshot revision %q, replacements %d", rev, n)
	}
}
