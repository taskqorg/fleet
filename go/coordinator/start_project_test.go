package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-1132: a run no host has started reads the project as it is now (start_project.go). Every test changes the
// project through project_update, the operation people and agents use, and then lets the run reach a host.

// changeProject saves a new revision of the project with change applied to its current settings; it returns the new
// revision.
func changeProject(t *testing.T, e *testCoordEnv, id, request string, change func(settings map[string]any)) int64 {
	t.Helper()
	var head definitionRow
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		heads, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: "project", id: id, current: true})
		if err == nil && len(heads) > 0 {
			head = heads[0]
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var content map[string]any
	if err := json.Unmarshal(head.Content, &content); err != nil {
		t.Fatal(err)
	}
	settings, _ := content["settings"].(map[string]any)
	change(settings)
	var out projectWriteResult
	e.opInto(t, "project_update", doc{"projectId": id, "requestId": request, "baseRevision": head.Head, "content": content},
		e.ownerHeaders(), &out)
	return head.Head + 1
}

// startRunRecord reads the fields of a run this file checks.
type startRunRecord struct {
	Host, Revision, ProjectRef, Profile, Harness, Skills, Workspace string
}

func readRun(t *testing.T, e *testCoordEnv, run string) startRunRecord {
	t.Helper()
	var r startRunRecord
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce(data#>>'{projectSnapshot,revision}',''),
	 coalesce((SELECT d->>'revision' FROM jsonb_array_elements(coalesce(data->'definitions','[]')) d WHERE d->>'kind'='project'),''),
	 coalesce(data#>>'{agentConfig,id}',''), coalesce(data#>>'{dispatch,harness}',''),
	 coalesce(data#>>'{dispatch,payload,skills}',''), coalesce(data#>>'{workspaceSnapshot,revision}','')
	 FROM execution WHERE id=$1`, run).Scan(&r.Host, &r.Revision, &r.ProjectRef, &r.Profile, &r.Harness, &r.Skills, &r.Workspace); err != nil {
		t.Fatal(err)
	}
	return r
}

// Requirement (item 1, 4): change the project, then retry, and the run uses the new revision; a retry queued before the
// change starts under the new one too, with the profile the worker role maps now and that profile's skills.
// Risk: T-TGH-3's retry kept a revision frozen before tight reached revision 5 and failed in preparation.
func TestRetryStartsUnderCurrentProjectRevision(t *testing.T) {
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "project changed", "requestId": "current-project"}, e.ownerHeaders(), &got)
	var run string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 AND state='preparing'`, task).Scan(&run); err != nil {
		t.Fatal(err)
	}
	before := readRun(t, e, run)
	if before.Profile == "" || before.Revision == "" {
		t.Fatalf("retry run carries no profile or revision: %+v", before)
	}
	remap := "claude-worker"
	if before.Profile == remap {
		remap = "coding-worker"
	}
	rev := changeProject(t, e, "desiign", "current-project-roles", func(s map[string]any) {
		roles, _ := s["roles"].(map[string]any)
		if roles == nil {
			roles = map[string]any{}
		}
		roles["worker"] = remap
		s["roles"] = roles
	})
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	after := readRun(t, e, run)
	want := itoa(int(rev))
	if after.Revision != want || after.ProjectRef != want {
		t.Fatalf("retry run snapshot %s, project ref %s, want revision %s", after.Revision, after.ProjectRef, want)
	}
	if after.Profile != remap {
		t.Fatalf("retry run profile %s, want the worker role's current %s", after.Profile, remap)
	}
	var session string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(s.payload#>>'{agentConfig,id}','') FROM session s JOIN execution x ON x.session_id=s.id WHERE x.id=$1`, run).Scan(&session); err != nil || session != remap {
		t.Fatalf("session profile %q (%v), want %s", session, err, remap)
	}
	if remap == "claude-worker" && (after.Harness != "claude" || strings.Contains(after.Skills, "fstart") || !strings.Contains(after.Skills, "code-review")) {
		t.Fatalf("claude-worker run: harness %q skills %s", after.Harness, after.Skills)
	}
	if remap == "coding-worker" && !strings.Contains(after.Skills, "fstart") { // the model class draws the kind at placement
		t.Fatalf("coding-worker run: harness %q skills %s", after.Harness, after.Skills)
	}
}

// Requirement (item 1): an explicit profileId is never replaced by the role mapping.
func TestExplicitProfileSurvivesRoleRemap(t *testing.T) {
	f := newHostFaultFixture(t, "explicit-host")
	var started contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "role": "worker", "profileId": "codex-researcher",
		"requestId": "explicit-profile", "text": "Invented explicit profile fixture."}, f.e.ownerHeaders(), &started)
	run, _ := jsonText(started.ExecutionId)
	changeProject(t, f.e, fleetReviewProject, "explicit-profile-roles", func(s map[string]any) {
		s["roles"] = map[string]any{"worker": "claude-worker"}
	})
	f.dispatch()
	if got := readRun(t, f.e, run); got.Profile != "codex-researcher" {
		t.Fatalf("explicit profile replaced by %s", got.Profile)
	}
}

// placedRun starts a run, places it on the fixture's host and checks its start is pending, never handed out.
func placedRun(t *testing.T, f *hostFaultFixture, request string) string {
	t.Helper()
	run := f.run(request)
	f.dispatch()
	if f.hostOf(run) == "" {
		t.Fatalf("run %s is not placed", run)
	}
	var pending int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start' AND status='pending' AND handed_out=false`, run).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending unhanded starts %d (%v)", pending, err)
	}
	return run
}

func bumpBudget(text string) func(map[string]any) {
	return func(s map[string]any) { s["taskRunBudget"] = float64(len(text) + 3) }
}

// replaced reports the start-replaced audit rows of the run that name a changed project.
func replaced(t *testing.T, e *testCoordEnv, run string) int {
	t.Helper()
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='execution:'||$1::text AND field='start-replaced'
	 AND payload->>'reason' LIKE '%project definition changed%'`, run).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Requirement (item 1, 4): a placed start no host has taken is placed again under the current revision by the dispatch
// sweep, and the workspace it records is the new revision's, not the one its first placement wrote.
func TestPlacedStartFollowsProjectChange(t *testing.T) {
	f := newHostFaultFixture(t, "placed-host")
	run := placedRun(t, f, "placed-stale")
	first := readRun(t, f.e, run)
	rev := changeProject(t, f.e, fleetReviewProject, "placed-stale-change", bumpBudget("placed"))
	f.dispatch()
	after := readRun(t, f.e, run)
	if want := itoa(int(rev)); after.Revision != want || after.ProjectRef != want || after.Host == "" {
		t.Fatalf("placed run after the change: %+v (first %+v), want revision %s on a host", after, first, want)
	}
	if replaced(t, f.e, run) != 1 {
		t.Fatal("the stale start was not replaced")
	}
	if after.Workspace != "" && after.Workspace != itoa(int(rev)) {
		t.Fatalf("workspace snapshot revision %s, want %d", after.Workspace, rev)
	}
	var stale string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(string_agg(v->>'revision', ','),'') FROM session s, jsonb_each(coalesce(s.payload->'workspaceSnapshots','{}')) w(k,v)
	 WHERE s.id=(SELECT session_id FROM execution WHERE id=$1) AND v->>'executionId'=$1 AND v->>'revision'<>$2`, run, itoa(int(rev))).Scan(&stale); err != nil || stale != "" {
		t.Fatalf("session keeps the first start's workspace revision %q (%v)", stale, err)
	}
	var pending int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start' AND status='pending'`, run).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending starts %d (%v), want the new one only", pending, err)
	}
}

// Requirement (item 1, 4): a placed review replan follows a project change as any other run does.
func TestPlacedReplanFollowsProjectChange(t *testing.T) {
	f := newHostFaultFixture(t, "replan-host")
	run := placedRun(t, f, "replan-stale")
	lifecycleSQL(t, f.e, `UPDATE execution SET data=data||'{"reviewReplan":true}' WHERE id=$1`, run)
	rev := changeProject(t, f.e, fleetReviewProject, "replan-stale-change", bumpBudget("replan"))
	f.dispatch()
	if got := readRun(t, f.e, run); got.Revision != itoa(int(rev)) || replaced(t, f.e, run) != 1 {
		t.Fatalf("replan run %+v, replacements %d, want revision %d", got, replaced(t, f.e, run), rev)
	}
}

// pollStarts polls as the host's command loop and returns the start commands it hands out for run.
func pollStarts(t *testing.T, f *hostFaultFixture, host, query, run string) int {
	t.Helper()
	code, body := f.e.callJSON(t, "POST", contract.RoutePoll.Path+query, contract.PollRequest{
		HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, f.headers[host])
	if code != 200 {
		t.Fatalf("poll: %d %v", code, body)
	}
	n := 0
	commands, _ := body["commands"].([]any)
	for _, c := range commands {
		cmd, _ := c.(map[string]any)
		if cmd["kind"] == "start" && cmd["executionId"] == run {
			n++
		}
	}
	return n
}

// Requirement (item 1, 4): the host's long poll never hands out a start frozen before a project change; the run goes
// back to the queue and is placed again under the current revision.
func TestLongPollTakesBackStaleStart(t *testing.T) {
	f := newHostFaultFixture(t, "long-poll-host")
	run := placedRun(t, f, "long-poll-stale")
	rev := changeProject(t, f.e, fleetReviewProject, "long-poll-change", bumpBudget("long poll"))
	if n := pollStarts(t, f, "long-poll-host", "?wait=50ms", run); n != 0 {
		t.Fatalf("long poll handed out %d stale starts", n)
	}
	if f.hostOf(run) != "" || replaced(t, f.e, run) != 1 {
		t.Fatalf("stale start kept on %q, replacements %d", f.hostOf(run), replaced(t, f.e, run))
	}
	f.dispatch()
	if got := readRun(t, f.e, run); got.Revision != itoa(int(rev)) || got.Host == "" {
		t.Fatalf("run after the long poll: %+v, want revision %d on a host", got, rev)
	}
	if n := pollStarts(t, f, "long-poll-host", "?wait=50ms", run); n != 1 {
		t.Fatalf("long poll handed out %d current starts, want 1", n)
	}
}

// Requirement (item 1, 4): the host's ordinary poll hands out only a start under the current revision.
func TestPollHandsOutCurrentRevisionOnly(t *testing.T) {
	f := newHostFaultFixture(t, "poll-host")
	run := placedRun(t, f, "poll-stale")
	rev := changeProject(t, f.e, fleetReviewProject, "poll-change", bumpBudget("poll"))
	pollStarts(t, f, "poll-host", "", run)
	var handed string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(string_agg(x.data#>>'{projectSnapshot,revision}', ','),'') FROM command c
	 JOIN execution x ON x.id=c.execution_id WHERE c.execution_id=$1 AND c.kind='start' AND c.handed_out`, run).Scan(&handed); err != nil {
		t.Fatal(err)
	}
	if handed != "" && handed != itoa(int(rev)) {
		t.Fatalf("poll handed out a start under revision %s, want %d", handed, rev)
	}
	if replaced(t, f.e, run) != 1 {
		t.Fatal("the stale start was not replaced before the poll")
	}
}

// Requirement (item 2): a project save wakes dispatch, so waiting work is placed again or names its blocker. The
// revision is appended directly, so no other write of the operation can wake it (invalidateEnvCacheOnCommit wakes).
func TestProjectSaveWakesDispatch(t *testing.T) {
	f := newHostFaultFixture(t, "wake-host")
	before := f.e.app.currentDispatchReqGen()
	if err := f.e.app.store.Write(f.e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		heads, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: "project", id: fleetReviewProject, current: true})
		if err != nil || len(heads) == 0 {
			return err
		}
		var content map[string]any
		if err := json.Unmarshal(heads[0].Content, &content); err != nil {
			return err
		}
		content["settings"].(map[string]any)["taskRunBudget"] = 9
		text := string(jsonBytes(content))
		_, err = appendRevision(q, "project", fleetReviewProject, heads[0].Head, &text, nil, "editor", "Wake test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if f.e.app.currentDispatchReqGen() <= before {
		t.Fatal("a project save did not wake dispatch")
	}
}

// Requirement (item 3): a harness no host the project's placement allows can run waits with the subscription cause
// (and its stall Problem), whether an excluded host was seen or not, for a fixed harness as for a drawn kind.
func TestEligibilityWaitNamesHarnessNoAllowedHostOffers(t *testing.T) {
	excluded := &candidate{Harness: "claude", Host: "owner-mac", Cause: "placement:only:host", Skipped: "Project placement excludes owner-mac"}
	noSub := &candidate{Harness: "claude", Host: "pds18-native", Cause: "host:pds18-native:subscription:claude", Skipped: "no claude subscription is bound to pds18-native"}
	reason, _, cause := eligibilityWait([]*candidate{excluded, noSub}, "d", "tight")
	if cause != "director:d:tight:claude" || reason != "No Claude subscription is allowed for d in project tight" {
		t.Fatalf("wait = %q %q", reason, cause)
	}
	if r, fix, c := eligibilityWait([]*candidate{excluded}, "d", "tight"); c != "director:d:tight:claude" ||
		!strings.Contains(r, "No host the project's placement allows offers a Claude subscription") || !strings.Contains(fix, "placement allows") {
		t.Fatalf("only excluded hosts must name the harness mismatch with a fix: %q %q %q", r, fix, c)
	}
	// A run pinned to an excluded host says nothing about the allowed hosts: no project-wide shortage.
	if r, _, c := eligibilityWaitFor([]*candidate{excluded}, "d", "tight", true); r != "" || c != "" {
		t.Fatalf("a host pin must not raise the project-wide mismatch: %q %q", r, c)
	}
	// Every host allowed, the project's subscription list allows only another kind: a fixed Claude run.
	listed := &candidate{Harness: "claude", Host: "pds18-native", Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}
	if _, fix, c := eligibilityWait([]*candidate{listed}, "d", "tight"); c != "director:d:tight:claude" || !strings.Contains(fix, "tight's placement allows") {
		t.Fatalf("fixed run refused by the subscription list: %q %q", c, fix)
	}
	// The allowed host's candidate refused by the list, the subscription bound only to an excluded host.
	if _, _, c := eligibilityWait([]*candidate{excluded, listed}, "d", "tight"); c != "director:d:tight:claude" {
		t.Fatalf("allowed host refused by the list beside an excluded host: %q", c)
	}
}

// Requirement (item 3): a run whose harness no allowed host offers waits with that reason and a Problem through
// dispatch, never unnamed in preparing.
func TestHarnessPlacementMismatchGivesNamedWait(t *testing.T) {
	f := newHostFaultFixture(t, "codex-only-host", "excluded-host")
	changeProject(t, f.e, fleetReviewProject, "mismatch-only", func(s map[string]any) {
		s["placement"] = map[string]any{"only": map[string]any{"hosts": []string{"codex-only-host"}}}
	})
	var started contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "profileId": "claude-worker",
		"requestId": "mismatch", "text": "Invented mismatch fixture."}, f.e.ownerHeaders(), &started)
	run, _ := jsonText(started.ExecutionId)
	f.dispatch()
	var host, reason, detail string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(host_id,''), coalesce(wait_reason,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, run).Scan(&host, &reason, &detail); err != nil {
		t.Fatal(err)
	}
	// The diagnostic appendix lists every refused host, including those outside placement.
	summary, _, _ := strings.Cut(detail, hostRefusalSeparator)
	if host != "" || reason == "" || !strings.Contains(summary, "Claude") || strings.Contains(summary, "excluded-host") {
		t.Fatalf("mismatch run: host %q wait %q %q", host, reason, detail)
	}
	cause := "director:" + testOwnerEmail + ":" + fleetReviewProject + ":claude"
	var open int
	var text string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FILTER (WHERE state='open'), coalesce(max(text),'') FROM problem WHERE cause=$1`, cause).Scan(&open, &text); err != nil {
		t.Fatal(err)
	}
	if open != 1 || !strings.Contains(text, "No Claude subscription is allowed") {
		t.Fatalf("item 3 Problem %s: open=%d text=%q", cause, open, text)
	}
}

// inTx runs fn in a coordinator write transaction.
func inTx(t *testing.T, e *testCoordEnv, fn func(q *Request) error) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
		t.Fatal(err)
	}
}

// Requirement (item 1, kept on purpose): a pipeline run, a trial and a run of a pipeline run's session keep the
// definition they were frozen with; neither the queued path nor the take-back adopts a new revision.
func TestFrozenRunsKeepTheirRevision(t *testing.T) {
	f := newHostFaultFixture(t, "frozen-host")
	queued := f.run("frozen-queued")
	first := readRun(t, f.e, queued).Revision
	changeProject(t, f.e, fleetReviewProject, "frozen-change", bumpBudget("frozen"))
	for name, freeze := range map[string]func(x *dispatchExecution){
		"pipeline run": func(x *dispatchExecution) { x.PipelineRunID = ptr("frozen-pipeline-run") },
		"trial":        func(x *dispatchExecution) { x.ExperimentID = ptr("frozen-trial") },
	} {
		inTx(t, f.e, func(q *Request) error {
			x, err := executionGetAs[dispatchExecution](q, queued)
			if err != nil {
				return err
			}
			freeze(&x)
			if err := adoptCurrentProject(q, &x); err != nil {
				return err
			}
			x.HostID = ptr("frozen-host")
			back, err := takeBackStaleStart(q, &x)
			if back {
				t.Errorf("%s: taken back", name)
			}
			return err
		})
		if got := readRun(t, f.e, queued).Revision; got != first {
			t.Fatalf("%s adopted revision %s, want its frozen %s", name, got, first)
		}
	}
	var session string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT session_id FROM execution WHERE id=$1`, queued).Scan(&session); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, f.e, `UPDATE session SET pipeline_run_id='frozen-pipeline-run' WHERE id=$1`, session)
	inTx(t, f.e, func(q *Request) error {
		x, err := executionGetAs[dispatchExecution](q, queued)
		if err != nil {
			return err
		}
		return adoptCurrentProject(q, &x)
	})
	if got := readRun(t, f.e, queued).Revision; got != first {
		t.Fatalf("pipeline session run adopted revision %s, want its frozen %s", got, first)
	}
}

// Requirement (item 1): a start a host has taken keeps the revision it started with; taking it back would start the
// run twice. Risk: a handed-out start replaced while the host runs it.
func TestHandedOutStartIsNeverTakenBack(t *testing.T) {
	f := newHostFaultFixture(t, "handed-host")
	run := placedRun(t, f, "handed-stale")
	lifecycleSQL(t, f.e, `UPDATE command SET handed_out=true WHERE execution_id=$1 AND kind='start'`, run)
	changeProject(t, f.e, fleetReviewProject, "handed-change", bumpBudget("handed"))
	inTx(t, f.e, func(q *Request) error {
		x, err := executionGetAs[dispatchExecution](q, run)
		if err != nil {
			return err
		}
		back, err := takeBackStaleStart(q, &x)
		if back {
			t.Error("a handed-out start was taken back")
		}
		return err
	})
	f.dispatch()
	if f.hostOf(run) != "handed-host" || replaced(t, f.e, run) != 0 {
		t.Fatalf("handed-out start moved: host %q, replacements %d", f.hostOf(run), replaced(t, f.e, run))
	}
}

// Requirement (item 1): a handoff the stale start carried is pending on the session again, so the next start
// delivers it.
func TestTakeBackRestoresHandoff(t *testing.T) {
	f := newHostFaultFixture(t, "handoff-host")
	run := placedRun(t, f, "handoff-stale")
	hid := newID()
	var session string
	inTx(t, f.e, func(q *Request) error {
		x, err := executionGetAs[dispatchExecution](q, run)
		if err != nil {
			return err
		}
		session = x.SessionID
		h := agentHandoff{ID: hid, SessionID: x.SessionID, ProjectID: ptr(fleetReviewProject), Strategy: "host_move",
			Source: "fixture", Text: "Invented handoff.", State: "sent", ExecutionID: run, CreatedAt: nowMs()}
		if err := handoffPut(q, &h); err != nil {
			return err
		}
		x.HandoffID = hid
		return executionPut(q, &x)
	})
	changeProject(t, f.e, fleetReviewProject, "handoff-change", bumpBudget("handoff"))
	if n := pollStarts(t, f, "handoff-host", "?wait=50ms", run); n != 0 || replaced(t, f.e, run) != 1 {
		t.Fatalf("stale start handed out %d, replacements %d", n, replaced(t, f.e, run))
	}
	var state, owner, pending, carried string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(h.state::text,''), coalesce(h.payload->>'executionId',''),
	 coalesce((SELECT payload->>'pendingHandoffId' FROM session WHERE id=$2),''), coalesce((SELECT data->>'handoffId' FROM execution WHERE id=$3),'')
	 FROM handoff h WHERE h.id=$1`, hid, session, run).Scan(&state, &owner, &pending, &carried); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || owner != "" || pending != hid || carried != "" {
		t.Fatalf("handoff state %q execution %q, session pending %q, run carries %q", state, owner, pending, carried)
	}
}

// retryRunAfterRemap: a retry run whose session is changed by prepare, then the worker role remapped and dispatch run;
// it returns the run's profile before and after.
func retryRunAfterRemap(t *testing.T, request string, prepare func(e *testCoordEnv, run, session string)) (before, after string) {
	t.Helper()
	e := retryFixture(t)
	task, _ := seedFailedRetryTask(t, e)
	var got contract.TaskDetail
	e.opInto(t, "task_retry", doc{"taskId": task, "reason": "role remap", "requestId": request}, e.ownerHeaders(), &got)
	var run, session string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, session_id FROM execution WHERE task_id=$1 AND state='preparing'`, task).Scan(&run, &session); err != nil {
		t.Fatal(err)
	}
	before = readRun(t, e, run).Profile
	prepare(e, run, session)
	remap := "claude-worker"
	if before == remap {
		remap = "coding-worker"
	}
	changeProject(t, e, "desiign", request+"-roles", func(s map[string]any) {
		roles, _ := s["roles"].(map[string]any)
		if roles == nil {
			roles = map[string]any{}
		}
		roles["worker"] = remap
		s["roles"] = roles
	})
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	return before, readRun(t, e, run).Profile
}

// Requirement (item 1): a session with a native conversation keeps its profile; the role mapping applies only before
// its first run starts.
func TestRoleRemapSkipsSessionWithNativeConversation(t *testing.T) {
	before, after := retryRunAfterRemap(t, "remap-native", func(e *testCoordEnv, _, session string) {
		lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"nativeSessionId":"invented-native"}' WHERE id=$1`, session)
	})
	if after != before {
		t.Fatalf("profile %s replaced by %s in a session with a native conversation", before, after)
	}
}

// Requirement (item 1): a session with an earlier run keeps its profile.
func TestRoleRemapSkipsSessionWithEarlierRun(t *testing.T) {
	before, after := retryRunAfterRemap(t, "remap-earlier", func(e *testCoordEnv, _, session string) {
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, directed_by, problem, started_at)
		 VALUES ($1, 'agent_run', 'failed', 'confirmed', 'desiign', $2, $3, 'step:earlier', now())`, newID(), session, testOwnerEmail)
	})
	if after != before {
		t.Fatalf("profile %s replaced by %s in a session with an earlier run", before, after)
	}
}

// T-FLT-1125 with T-FLT-1132: an unstarted run that adopts the current project keeps its effective roles: the default
// worker and the blocked designer stay in the adopted snapshot (projectSnapshotOf), and the site grant reads them
// through the resolver, also from a snapshot frozen before roles were resolved.
func TestAdoptedProjectKeepsEffectiveRoles(t *testing.T) {
	f := newHostFaultFixture(t, "adopt-roles-host")
	run := f.run("adopt-roles")
	changeProject(t, f.e, fleetReviewProject, "adopt-roles-change", func(s map[string]any) {
		s["roles"] = map[string]any{"designer": "none"}
	})
	var worker string
	inTx(t, f.e, func(q *Request) error {
		x, err := executionGetAs[dispatchExecution](q, run)
		if err != nil {
			return err
		}
		if err := adoptCurrentProject(q, &x); err != nil {
			return err
		}
		worker = defaultRoles(q)["worker"]
		return nil
	})
	var roles, blocked string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(data#>>'{projectSnapshot,settings,roles}',''),
	 coalesce(data#>>'{projectSnapshot,settings,blockedRoles}','') FROM execution WHERE id=$1`, run).Scan(&roles, &blocked); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	_ = json.Unmarshal([]byte(roles), &got)
	if worker == "" || got["worker"] != worker || got["designer"] != "" || !strings.Contains(blocked, `"designer"`) {
		t.Fatalf("adopted snapshot roles %s blocked %s; want the default worker %q and the designer blocked", roles, blocked, worker)
	}
	// The site grant reads the adopted snapshot, and an older snapshot with only the project's own roles, the same way.
	legacy := `{"settings":{"roles":{"designer":"none"}}}`
	inTx(t, f.e, func(q *Request) error {
		var snapshot json.RawMessage
		if err := q.tx.QueryRow(q.ctx(), `SELECT data->'projectSnapshot' FROM execution WHERE id=$1`, run).Scan(&snapshot); err != nil {
			return err
		}
		for name, snap := range map[string]json.RawMessage{"adopted": snapshot, "legacy": json.RawMessage(legacy)} {
			p := frozenSiteProject(q, snap)
			if rawText(p.Roles["worker"]) != worker || rawText(p.Roles["designer"]) != "" {
				t.Errorf("%s snapshot: site grant roles %s; want worker %q, no designer", name, jsonBytes(p.Roles), worker)
			}
		}
		return nil
	})
}

// T-FLT-1142: an earlier turn that no host ever started is no evidence of a first run: the remap still applies.
func TestRoleRemapIgnoresEarlierTurnThatNeverStarted(t *testing.T) {
	before, after := retryRunAfterRemap(t, "remap-never-started", func(e *testCoordEnv, _, session string) {
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, directed_by, problem)
		 VALUES ($1, 'agent_run', 'failed', 'confirmed', 'desiign', $2, $3, 'step:earlier')`, newID(), session, testOwnerEmail)
	})
	if after == before {
		t.Fatalf("profile %s kept although no earlier turn started", before)
	}
}

// T-FLT-1142: a profile chosen after the role (session_transition) is never replaced by the role mapping.
func TestRoleRemapKeepsProfileChosenByTransition(t *testing.T) {
	// The chosen profile differs from the role's, or is the role's own profile selected explicitly (same id).
	for _, chosen := range []string{"codex-researcher", "coding-worker"} {
		f := newHostFaultFixture(t, "transition-host")
		var started contract.SessionStartReply
		f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "role": "worker", "requestId": "transition-role"}, f.e.ownerHeaders(), &started)
		f.e.opInto(t, "session_transition", doc{"sessionId": started.SessionId, "profileId": chosen}, f.e.ownerHeaders(), &doc{})
		changeProject(t, f.e, fleetReviewProject, "transition-remap", func(s map[string]any) {
			s["roles"] = map[string]any{"worker": "claude-worker"}
		})
		f.e.opInto(t, "message_send", doc{"sessionId": started.SessionId, "requestId": "transition-first", "text": "First message."}, f.e.ownerHeaders(), &doc{})
		var run string
		if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM execution WHERE session_id=$1`, started.SessionId).Scan(&run); err != nil {
			t.Fatal(err)
		}
		f.dispatch()
		if got := readRun(t, f.e, run).Profile; got != chosen {
			t.Fatalf("profile %s chosen by transition replaced by %s", chosen, got)
		}
	}
}

// F1 (T-FLT-1142): a role-chosen session that is idle when its role is remapped sends its first message under the new
// profile even though the snapshot taken at that enqueue is already current; a removed mapping makes the run wait.
func TestIdleRoleSessionFollowsRemapOnFirstMessage(t *testing.T) {
	for _, remove := range []bool{false, true} {
		f := newHostFaultFixture(t, "idle-role-host")
		var started contract.SessionStartReply
		f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "role": "worker", "requestId": "idle-role"}, f.e.ownerHeaders(), &started)
		changeProject(t, f.e, fleetReviewProject, "idle-role-remap", func(s map[string]any) {
			if remove {
				s["roles"] = map[string]any{"worker": "none"} // blocked: the system default no longer fills it in (T-FLT-1125)
			} else {
				s["roles"] = map[string]any{"worker": "claude-worker"}
			}
		})
		var sent doc
		f.e.opInto(t, "message_send", doc{"sessionId": started.SessionId, "requestId": "idle-role-first", "text": "First message."}, f.e.ownerHeaders(), &sent)
		var run string
		if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT id FROM execution WHERE session_id=$1`, started.SessionId).Scan(&run); err != nil {
			t.Fatal(err)
		}
		f.dispatch()
		if remove {
			var detail string
			if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1 AND host_id IS NULL`, run).Scan(&detail); err != nil || !strings.Contains(detail, "no longer maps the role worker") {
				t.Fatalf("removed mapping: wait %q (%v)", detail, err)
			}
			continue
		}
		if got := readRun(t, f.e, run); got.Profile != "claude-worker" {
			t.Fatalf("first message ran under %s, want the remapped claude-worker", got.Profile)
		}
	}
}

// A project-only queued transition preserves the role's implicit profile choice.
func TestQueuedProjectTransitionPreservesImplicitRole(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		f := newHostFaultFixture(t, "transition-host")
		var started contract.SessionStartReply
		f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "role": "worker", "requestId": "queued-transition", "text": "First message"}, f.e.ownerHeaders(), &started)
		args := doc{"sessionId": started.SessionId, "projectId": fleetReviewProject}
		if explicit {
			args["profileId"] = "coding-worker"
		}
		f.e.opInto(t, "session_transition", args, f.e.ownerHeaders(), &doc{})
		var profile string
		if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(payload#>>'{pendingTransition,profileId}','') FROM session WHERE id=$1`, started.SessionId).Scan(&profile); err != nil {
			t.Fatal(err)
		}
		if explicit && profile != "coding-worker" || !explicit && profile != "" {
			t.Fatalf("explicit=%v pending profile %q", explicit, profile)
		}
	}
}

// Coordinator admission marks its own generated execution, not a request-id lookalike.
func TestAutostartRecordsGeneratedBriefProvenance(t *testing.T) {
	e := openTestCoordinator(t, false)
	task := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,directed_by) VALUES($1,'Provenance fixture','desiign','queued',$2)`, task, testOwnerEmail)
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	var marked bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((data->>'coordinatorAutostart')::boolean,false) FROM execution WHERE task_id=$1 AND kind='agent_run'`, task).Scan(&marked); err != nil || !marked {
		t.Fatalf("autostart provenance %v (%v)", marked, err)
	}
}
