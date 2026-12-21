package main

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Replay of T-FLT-1139's route decisions: owner-mac was overloaded while pds18-native and windows refused the
// work with path-missing (the brief named a file that only owner-mac has).
func TestHostRefusalDetailNamesEveryHost(t *testing.T) {
	missing := func(host string) *candidate {
		return &candidate{Host: host, Skipped: "The task names /x, which " + host + " does not have", Cause: "host:" + host + ":path-missing"}
	}
	cs := []*candidate{
		{Host: "owner-mac", Skipped: "owner-mac is overloaded", Cause: "host:owner-mac:overloaded"},
		missing("pds18-native"), missing("windows"),
	}
	detail := hostRefusalDetail(cs)
	for _, want := range []string{"owner-mac: owner-mac is overloaded", "pds18-native: The task names /x", "windows: The task names /x"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the stall detail omits %q: %q", want, detail)
		}
	}
	if staticRefusal(cs) {
		t.Fatal("a run with an overloaded host is a transient wait, not a static refusal")
	}
}

func TestStaticRefusalIgnoresExcludedRoutesAndAvoidance(t *testing.T) {
	missing := &candidate{Host: "a", Skipped: "no file", Cause: "host:a:path-missing"}
	excluded := &candidate{Host: "b", Skipped: "excluded", Cause: "placement:only:host"}
	workspace := &candidate{Host: "c", Skipped: "lacks workspace-key-v1", Cause: "host:c:workspace-version"}
	avoided := &candidate{Host: "d", Skipped: "avoided", Cause: "host:d:avoided"}
	if !staticRefusal([]*candidate{missing, excluded}) || !staticRefusal([]*candidate{workspace}) {
		t.Fatal("excluded routes must not hide a static refusal, and workspace-version is static")
	}
	if !staticRefusal([]*candidate{avoided, missing}) {
		t.Fatal("an avoided host must not keep a statically refused run waiting")
	}
	harness := &candidate{Host: "e", Skipped: "codex is not allowed on host e", Cause: "placement:e:codex"}
	review := &candidate{Host: "f", Skipped: "no review harness", Cause: "host:f:review-harness"}
	if !staticRefusal([]*candidate{harness, missing}) {
		t.Fatalf("a host harness policy exclusion must not count as an eligible route (%v)", harness.Cause)
	}
	if !staticRefusal([]*candidate{review}) {
		t.Fatalf("a lost review harness is a static refusal (%v)", review.Cause)
	}
	holder := &candidate{Host: "g", Skipped: "login belongs to another director", Cause: "host:g:holder"}
	if !staticRefusal([]*candidate{holder, missing}) {
		t.Fatalf("an eligibility refusal must not count as an eligible route (%v)", holder.Cause)
	}
	home := []*candidate{missing, {Host: "b"}}
	if staticRefusal(home) || !staticRefusal(homeScope(home, missing)) {
		t.Fatal("a continuation held on its home waits on that host alone")
	}
	if staticRefusal([]*candidate{excluded}) || staticRefusal([]*candidate{avoided}) {
		t.Fatal("no eligible route, or a retry avoiding its only host, is not a static refusal")
	}
	// A single refusing host is still named.
	if !strings.Contains(hostRefusalDetail([]*candidate{missing}), "a: no file") {
		t.Fatal("a single host's refusal is dropped")
	}
}

func TestStaticRefusal(t *testing.T) {
	missing := &candidate{Host: "a", Skipped: "no file", Cause: "host:a:path-missing"}
	roots := &candidate{Host: "b", Skipped: "outside roots", Cause: "host:b:roots:x"}
	busy := &candidate{Host: "d", Skipped: "busy", Cause: "host:d:overloaded"}
	free := &candidate{Host: "e"}
	for name, tc := range map[string]struct {
		cs   []*candidate
		want bool
	}{
		"none":              {nil, false},
		"path-missing only": {[]*candidate{missing, missing}, true},
		"path and roots":    {[]*candidate{missing, roots}, true},
		"transient mixed":   {[]*candidate{missing, busy}, false},
		"a free candidate":  {[]*candidate{missing, free}, false},
	} {
		if got := staticRefusal(tc.cs); got != tc.want {
			t.Errorf("%s: staticRefusal = %v, want %v", name, got, tc.want)
		}
	}
	cs := []*candidate{missing, roots}
	limit := staticRefusalLimit.Milliseconds()
	if staticRefusalExpired(cs, 1000, 1000+limit-1) || !staticRefusalExpired(cs, 1000, 1000+limit) || staticRefusalExpired(cs, 0, 10*limit) {
		t.Fatal("a statically refused run must end as blocked exactly at the bounded time")
	}
	if staticRefusalExpired([]*candidate{missing, busy}, 0, 10*limit) {
		t.Fatal("a transient refusal must keep waiting however long")
	}
}

// T-FLT-1141 item 5: every eligible host lacks the named path.
func TestDispatchStaticRefusalEndsBlocked(t *testing.T) {
	e := retryFixture(t)
	const session, run = "resume-fixture", "resume-run"
	lifecycleSQL(t, e, `
	 INSERT INTO task(id,project_id,title,state,directed_by)
	 VALUES ('resume-task','desiign','Continue the invented fixture','in_progress',$1);
	 INSERT INTO session(id,project_id,task_id,directed_by,payload)
	 VALUES ('resume-fixture','desiign','resume-task',$1,
	  '{"role":"worker","branch":true,"agentConfig":{"harness":"claude"},"nativeSessionId":"old-thread"}');
	 INSERT INTO execution(id,kind,state,project_id,task_id,session_id,directed_by,host_id,account_id,harness,started_at,data)
	 VALUES ('prior-turn','agent_run','succeeded','desiign','resume-task','resume-fixture',$1,'retry-a','acct-retry-a','claude',now(),
	  '{"effectiveAccount":{"accountId":"acct-retry-a","binding":"test-login"}}');
	 INSERT INTO message(id,session_id,execution_id,text)
	 VALUES ('prior-request','resume-fixture','prior-turn','Retained request from the first host');
	 INSERT INTO execution(id,kind,state,project_id,task_id,session_id,directed_by,model,data)
	 VALUES ('resume-run','agent_run','preparing','desiign','resume-task','resume-fixture',$1,'sonnet[1m]',
	  '{"dispatch":{"harness":"claude","projectId":"desiign","branch":true,"last":"retry-a","lastAccount":"acct-retry-a","lastBinding":"test-login","input":"Continue at /home/fixture/repo"}}');
	 UPDATE host_observation SET payload=payload || '{"platform":"darwin","hostPaths":[]}' WHERE id='retry-a';
	 UPDATE host_observation SET payload=payload || '{"platform":"linux","hostPaths":[]}' WHERE id='retry-b';
	 UPDATE session SET host_id='retry-a' WHERE id='resume-fixture';`, pgx.QueryExecModeSimpleProtocol, testOwnerEmail)
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	state := func() (st, detail string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(data->>'waitDetail', data->>'stopDetail','') FROM execution WHERE id=$1`, run).Scan(&st, &detail); err != nil {
			t.Fatal(err)
		}
		return st, detail
	}
	lifecycleSQL(t, e, `UPDATE execution SET data = data || jsonb_build_object('createdAt', $2::bigint) WHERE id=$1`, run, time.Now().UnixMilli())
	dispatch()
	st, detail := state()
	if st != "preparing" || !strings.Contains(detail, "retry-a:") || !strings.Contains(detail, "retry-b:") {
		t.Fatalf("a fresh refusal waits and names every host: %q %q", st, detail)
	}
	lifecycleSQL(t, e, `UPDATE execution SET data = data || jsonb_build_object('createdAt', $2::bigint) WHERE id=$1`, run, time.Now().Add(-staticRefusalLimit-time.Minute).UnixMilli())
	dispatch()
	if st, detail = state(); st != "failed" || !strings.Contains(detail, "every eligible host refuses this work") || !strings.Contains(detail, "does not have") {
		t.Fatalf("the run must end blocked with the refusal: %q %q", st, detail)
	}
}
