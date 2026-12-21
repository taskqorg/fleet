package main

// T-FLT-1142 (FLT-114 A01): placement remainder of the superseded #2300 — bounded static refusals, portable home
// pressure, full refusal detail and excluded-host naming.

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

func TestStaticPlacementRefusals(t *testing.T) {
	missing := &candidate{Host: "pds18-native", Cause: "host:pds18-native:path-missing", Skipped: "missing path"}
	mac := &candidate{Host: "owner-mac", Cause: "host:owner-mac:roots:repo", Skipped: "missing root"}
	for _, tc := range []struct {
		name       string
		candidates []*candidate
		want       bool
	}{
		{"all paths", []*candidate{missing, mac}, true},
		{"busy alternate", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:overloaded", Skipped: "busy"}}, false},
		{"browser wait", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:tool:browser", Skipped: "browser unavailable"}}, false},
		{"eligible alternative", []*candidate{missing, {Host: "owner-mac"}}, false},
		{"no host", nil, false},
		{"excluded host beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}, missing}, true},
		{"only excluded hosts", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}}, false},
		{"excluded subscription beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}, missing}, true},
		{"zero-share kind keeps its share wait", []*candidate{{Host: "pds18-native", Cause: "host:pds18-native:path-missing", Skipped: "missing path", shareless: true}}, false},
		{"excluded zero-share route beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "excluded", shareless: true}, missing}, true},
		{"start access", []*candidate{{Host: "old", Cause: "host:old:start-access", Skipped: "old lacks start-access-v1"}}, true},
		{"workspace key", []*candidate{{Host: "old", Cause: "host:old:workspace-version", Skipped: "old lacks workspace-key-v1"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := staticPlacementRefusals(tc.candidates); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDispatchBoundsStaticPathRefusals(t *testing.T) {
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	e := openTestCoordinator(t, false)
	const host = "static-host"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('static-account','static-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "static-login", "readiness": "ready"}}}))
	if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux, Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"}}, map[string]string{"Authorization": "Bearer " + secret}); code != 200 {
		t.Fatalf("poll=%d %v", code, reply)
	}
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"profileId": "codex-researcher", "requestId": newID(), "access": "read", "text": "Read /Users/nonexistent-fleet-fixture/data"}, e.ownerHeaders(), &session)
	id, _ := jsonText(session.ExecutionId)
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{createdAt}',to_jsonb((extract(epoch from now()-interval '31 minutes')*1000)::bigint)) WHERE id=$1`, id)
	if err := e.app.dispatchRun(e.ctx, ""); err != nil {
		t.Fatal(err)
	}
	var state, detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(problem,'') FROM execution WHERE id=$1`, id).Scan(&state, &detail); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || !strings.Contains(detail, "/Users/nonexistent-fleet-fixture/data") {
		t.Fatalf("state=%q problem=%q", state, detail)
	}
}

func TestHomePressureAlternate(t *testing.T) {
	const host = "owner-mac"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
	for _, reason := range []string{"overloaded", "concurrency"} {
		cause := "host:" + host + ":" + reason
		if !temporaryHomeRefusal(host, cause) {
			t.Fatal(cause)
		}
		for _, canMove := range []bool{false, true} {
			home := &candidate{Host: host, Cause: cause, Skipped: reason}
			other := &candidate{Host: "windows"}
			routes := (&App{}).placeContinuation([]*candidate{other, home}, k, dispatchSpec{Last: ptr(host)}, nil, &dispatchExecution{}, 0, canMove)
			best, _, held := dispatchChoice(routes)
			if canMove && (best != other || other.move == nil || other.move.Cause != cause) || !canMove && (best != nil || held != home) {
				t.Fatalf("move=%v best=%v held=%v", canMove, best, held)
			}
		}
	}
}

// T-FLT-1142: the appendix lists every distinct refusal, also on a single host, and drops only repeats of the reason.
func TestHostRefusalDetailKeepsDistinctReasons(t *testing.T) {
	two := []*candidate{{Host: "a", Skipped: "Subscription s1 is Paused"}, {Host: "a", Skipped: "no probed model list"}}
	if got := hostRefusalDetail(two, "Subscription s1 is Paused"); got != hostRefusalSeparator+"a: Subscription s1 is Paused, no probed model list" {
		t.Fatalf("single host with two refusals: %q", got)
	}
	same := []*candidate{{Host: "a", Skipped: "no share"}, {Host: "b", Skipped: "no share"}}
	if got := hostRefusalDetail(same, "no share"); got != "" {
		t.Fatalf("repeats of the reason add nothing: %q", got)
	}
	if got := hostRefusalDetail(two[:1], "Waiting: Subscription s1 is Paused. Fix it"); got != "" {
		t.Fatalf("a refusal the reason already names adds nothing: %q", got)
	}
	// F1: a summary reason (a harness mismatch, the checkout-origin wait) hides no distinct refusal, even a single one.
	excluded := []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}}
	if got := hostRefusalDetail(excluded, "No host the project's placement allows offers a claude subscription for owner"); got != hostRefusalSeparator+"owner-b: Project placement excludes owner-b" {
		t.Fatalf("single distinct refusal dropped: %q", got)
	}
	origin := []*candidate{
		{Host: "a", Cause: "placement:checkout-origin-inactive", Skipped: checkoutOriginPlacementWait},
		{Host: "b", Cause: "host:b:checkout-origin-v1-version", Skipped: "b executor lacks checkout-origin-v1; update required"},
	}
	if got := hostRefusalDetail(origin, checkoutOriginPlacementWait); !strings.Contains(got, "b executor lacks checkout-origin-v1") {
		t.Fatalf("checkout-origin wait hides another host's refusal: %q", got)
	}
}

func TestEligibilityDetailsIncludeDistinctRefusalsOnOneHost(t *testing.T) {
	cs := []*candidate{
		{Host: "codex-host", Harness: "codex", Cause: "placement:only:subscription", Skipped: "Project placement excludes subscription alpha"},
		{Host: "codex-host", Harness: "codex", Cause: "subscription:beta:paused", Skipped: "Subscription beta is Paused", Subscription: &candidateSubscription{ID: "beta"}},
		{Host: "other-host", Harness: "claude", Skipped: balanceSharesReason, noShare: true},
	}
	reason, fix, cause := eligibilityWaitFor(cs, "owner", "fleet", false)
	if cause == "" {
		t.Fatal("expected eligibility wait")
	}
	details := hostRefusalDetail(eligibilityDetailCandidates(cs), reason+". "+fix)
	for _, want := range []string{"codex-host", "Project placement excludes subscription alpha", "Subscription beta is Paused"} {
		if !strings.Contains(details, want) {
			t.Errorf("details %q missing %q", details, want)
		}
	}
	if strings.Contains(details, "other-host") || strings.Contains(details, balanceSharesReason) {
		t.Fatalf("zero-share route included in details: %q", details)
	}
}

// T-FLT-1142: a busy home (overloaded) yields only an ordinary read-only continuation without a named workspace.
func TestTemporaryHomeCanMoveSafeguards(t *testing.T) {
	env := openTestCoordinator(t, false)
	sid, run := newID(), newID()
	lifecycleSQL(t, env, `INSERT INTO session(id,project_id,directed_by,payload) VALUES ($1,'fleet',$2,'{}'::jsonb)`, sid, testOwnerEmail)
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,directed_by) VALUES ($1,'agent_run','preparing','confirmed',$2,'fleet',$3)`, run, sid, testOwnerEmail)
	if err := env.ownerStore.Read(env.ctx, nil, func(q *Request) error {
		e := dispatchExecution{ID: run, SessionID: sid}
		routes := []*candidate{{Host: "mac", Skipped: "busy", Cause: "host:mac:overloaded"}, {Host: "windows"}}
		d := dispatchSpec{ProjectID: ptr("fleet"), Last: ptr("mac"), Branch: ptr(false)}
		for _, tc := range []struct {
			key, access string
			want        bool
		}{{"", "read", true}, {"named", "read", false}, {"", "write", false}} {
			d.WorkspaceKey, d.Access = ptr(tc.key), ptr(tc.access)
			got, err := temporaryHomeCanMove(q, &e, d, routes, nil)
			if err != nil || got != tc.want {
				t.Fatalf("move %+v: got %v, err %v", tc, got, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// ageRun moves a queued run's creation 31 minutes back, past the static-refusal bound.
func ageRun(t *testing.T, e *testCoordEnv, id string) {
	t.Helper()
	lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_set(data,'{createdAt}',to_jsonb((extract(epoch from now()-interval '31 minutes')*1000)::bigint)) WHERE id=$1`, id)
}

func runStateProblem(t *testing.T, e *testCoordEnv, id string) (state, problem string) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,coalesce(problem,'') FROM execution WHERE id=$1`, id).Scan(&state, &problem); err != nil {
		t.Fatal(err)
	}
	return state, problem
}

// F2 (T-FLT-1205 review): a pipeline agent step blocked only by static host refusals ends after 30 minutes like any
// other non-review run, with the reasons and a dispatch-failure Problem, instead of waiting forever.
func TestDispatchBoundsStaticRefusalsOfPipelineStep(t *testing.T) {
	f := newHostFaultFixture(t, "pipeline-static")
	changeProject(t, f.e, fleetReviewProject, "pipeline-static-all", func(s map[string]any) { delete(s, "subscriptions") })
	var session contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "requestId": "pipeline-static", "profileId": "codex-researcher",
		"access": "read", "text": "Read /Users/nonexistent-fleet-fixture/pipeline"}, f.e.ownerHeaders(), &session)
	run, _ := jsonText(session.ExecutionId)
	pipelineRun := newID() // a live pipeline run owns the step (DispLockOrphanedPreparing)
	lifecycleSQL(t, f.e, `INSERT INTO execution(id,kind,state,observation,project_id,directed_by) VALUES ($1,'pipeline_run','running','confirmed',$2,$3)`, pipelineRun, fleetReviewProject, testOwnerEmail)
	lifecycleSQL(t, f.e, `UPDATE execution SET data=data||jsonb_build_object('pipelineRunId',$2::text) WHERE id=$1`, run, pipelineRun)
	ageRun(t, f.e, run)
	f.dispatch()
	state, problem := runStateProblem(t, f.e, run)
	if state != "failed" || !strings.Contains(problem, "/Users/nonexistent-fleet-fixture/pipeline") {
		t.Fatalf("pipeline step: state=%q problem=%q", state, problem)
	}
	var problems int
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT count(*) FROM problem WHERE cause=$1`, "dispatch-failure:"+run).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("dispatch-failure problems=%d err=%v", problems, err)
	}
}

// F3 (T-FLT-1205 review): a start marked for checkout origin verification stays queued past 30 minutes while every
// allowed host lacks checkout-origin-v1 (the compatibility hold), instead of ending as a static capability refusal.
func TestStaticBoundKeepsCheckoutOriginHold(t *testing.T) {
	f := newHostFaultFixture(t, "origin-old")
	changeProject(t, f.e, fleetReviewProject, "origin-hold-all", func(s map[string]any) { delete(s, "subscriptions") })
	run := f.run("origin-hold")
	lifecycleSQL(t, f.e, `UPDATE execution SET data=jsonb_set(data,'{dispatch,verifyCheckoutOrigin}','true'::jsonb) WHERE id=$1`, run)
	ageRun(t, f.e, run)
	f.dispatch()
	state, problem := runStateProblem(t, f.e, run)
	var wait string
	if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, run).Scan(&wait); err != nil {
		t.Fatal(err)
	}
	if state != "preparing" || problem != "" || !strings.Contains(wait, "checkout-origin-v1") {
		t.Fatalf("marked start: state=%q problem=%q wait=%q", state, problem, wait)
	}
}

// F4 (T-FLT-1205 review): an overloaded home yields to an alternate whose only skip is a liftable route share; the move
// is recorded on that alternate, which the share fallback then starts.
func TestTemporaryHomeMovesToShareSkippedAlternate(t *testing.T) {
	env := openTestCoordinator(t, false)
	sid, run := newID(), newID()
	lifecycleSQL(t, env, `INSERT INTO session(id,project_id,directed_by,payload) VALUES ($1,'fleet',$2,'{}'::jsonb)`, sid, testOwnerEmail)
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,directed_by) VALUES ($1,'agent_run','preparing','confirmed',$2,'fleet',$3)`, run, sid, testOwnerEmail)
	const host = "mac"
	d := dispatchSpec{ProjectID: ptr("fleet"), Last: ptr(host), Branch: ptr(false), Access: ptr("read")}
	shareSkipped := func() []*candidate {
		return []*candidate{{Host: host, Skipped: "busy", Cause: "host:mac:overloaded"},
			{Host: "windows", Skipped: "route share used", Cause: "route:windows:codex:share"}}
	}
	if err := env.ownerStore.Read(env.ctx, nil, func(q *Request) error {
		e := dispatchExecution{ID: run, SessionID: sid}
		got, err := temporaryHomeCanMove(q, &e, d, shareSkipped(), nil)
		if err != nil || !got {
			t.Fatalf("share-skipped alternate: move=%v err=%v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
	routes := (&App{}).placeContinuation(shareSkipped(), k, d, nil, &dispatchExecution{}, 0, true)
	best, _, held := dispatchChoice(routes)
	if best == nil || best.Host != "windows" || held != nil || best.move == nil || best.move.Cause != "host:mac:overloaded" {
		t.Fatalf("best=%+v held=%+v", best, held)
	}
}

// F5 (T-FLT-1205 review): a pass that adopts a changed project and may then end the run keeps the lock order task,
// then execution (execution_stop's order). While it waits for an execution row another writer holds, it already holds
// the task row; before the fix it held the execution first and asked for the task later, closing a deadlock with a stop.
func TestProjectAdoptionLocksTaskBeforeExecution(t *testing.T) {
	f := newHostFaultFixture(t, "lock-order")
	var task contract.TaskDetail
	f.e.opInto(t, "task_create", doc{"title": "Lock order fixture", "projectId": fleetReviewProject, "completionRequirements": doc{"visualImpact": "nonvisual"}}, f.e.ownerHeaders(), &task)
	var session contract.SessionStartReply
	f.e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "taskId": task.Id, "profileId": "codex-researcher", "requestId": "lock-order",
		"access": "read", "text": "Read /Users/nonexistent-fleet-fixture/lock-order"}, f.e.ownerHeaders(), &session)
	run, _ := jsonText(session.ExecutionId)
	changeProject(t, f.e, fleetReviewProject, "lock-order-change", func(s map[string]any) { delete(s, "subscriptions") }) // also lifts the subscription exclusion
	ageRun(t, f.e, run)

	ctx := f.e.ctx
	// Own connections: the test pools are small, and the pass needs theirs.
	connect := func() *pgx.Conn {
		t.Helper()
		c, err := pgx.ConnectConfig(ctx, f.e.ownerStore.pool.Config().ConnConfig.Copy())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close(ctx) })
		return c
	}
	holder, watcher := connect(), connect()
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM execution WHERE id=$1 FOR UPDATE`, run); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.e.app.dispatchRun(ctx, "") }()
	waiting := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var n int
		if err := watcher.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))`, holder.PgConn().PID()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if waiting = n > 0; waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("dispatch ended without asking for the execution row: %v", err)
		default:
		}
	}
	if !waiting {
		t.Fatal("dispatch never waited for the execution row")
	}
	// The pass already holds the task FOR SHARE (TaskStartPauseBlocked). A SHARE probe conflicts only with the writer's
	// NO KEY UPDATE lock (DispLockExecutionTask), the one execution_stop and failDispatchExecution take.
	_, probe := watcher.Exec(ctx, `SELECT 1 FROM task WHERE id=$1 FOR SHARE NOWAIT`, task.Id)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if probe == nil {
		t.Fatal("dispatch asked for the execution row before it held the task row")
	}
	if state, problem := runStateProblem(t, f.e, run); state != "failed" || !strings.Contains(problem, "/Users/nonexistent-fleet-fixture/lock-order") {
		t.Fatalf("after the static bound: state=%q problem=%q", state, problem)
	}
}

func TestHostRefusalDetailHostNamePrefix(t *testing.T) {
	cs := []*candidate{{Host: "mac", Skipped: "No compatible repository checkout on mac"}, {Host: "mac-build", Skipped: "No compatible repository checkout on mac-build"}}
	got := hostRefusalDetail(cs, "No compatible repository checkout on mac-build")
	if !strings.Contains(got, "mac: No compatible repository checkout on mac") {
		t.Fatalf("the refusal of mac is hidden by mac-build: %q", got)
	}
	if !reasonNames("Waiting: no checkout on mac. Fix it", "no checkout on mac") {
		t.Fatal("a refusal followed by a sentence end is named")
	}
}

func TestReasonNamesBoundaries(t *testing.T) {
	for _, tc := range []struct {
		reason, refusal string
		want            bool
	}{
		{"build-mac executor lacks start-access-v1", "mac executor lacks start-access-v1", false},
		{"my_mac executor lacks x", "mac executor lacks x", false},
		{"eu.mac executor lacks x", "mac executor lacks x", false},
		{"checkout on mac-build", "checkout on mac", false},
		{"checkout on mac2", "checkout on mac", false},
		{"checkout on mac.local", "checkout on mac", false},
		{"Waiting: mac executor lacks x. Fix it", "mac executor lacks x", true},
		{"build-mac executor lacks x; mac executor lacks x", "mac executor lacks x", true},
		{"mac executor lacks x", "mac executor lacks x", true},
	} {
		if got := reasonNames(tc.reason, tc.refusal); got != tc.want {
			t.Errorf("reasonNames(%q, %q) = %v, want %v", tc.reason, tc.refusal, got, tc.want)
		}
	}
	cs := []*candidate{{Host: "build-mac", Skipped: "build-mac executor lacks start-access-v1"}, {Host: "mac", Skipped: "mac executor lacks start-access-v1"}}
	if got := hostRefusalDetail(cs, "build-mac executor lacks start-access-v1"); !strings.Contains(got, "mac: mac executor lacks") {
		t.Errorf("mac refusal hidden: %q", got)
	}
}
