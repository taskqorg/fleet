package main

// T-FLT-1142 (FLT-114 A01): placement remainder of the superseded #2300 — bounded static refusals, portable home
// pressure, full refusal detail and excluded-host naming.

import (
	"strings"
	"testing"

	"fleet/contract"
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
	if got := hostRefusalDetail(two[:1], "x"); got != "" {
		t.Fatalf("one refusal adds nothing: %q", got)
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
