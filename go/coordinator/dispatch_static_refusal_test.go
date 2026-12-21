package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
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
	detail := hostRefusalDetail(cs, cs[0].Skipped)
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
	if staticRefusal([]*candidate{excluded}) || staticRefusal([]*candidate{avoided}) {
		t.Fatal("no eligible route, or a retry avoiding its only host, is not a static refusal")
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

// T-FLT-1141 item 5: a start already placed on a host that then refuses the work statically (the brief names a path
// the host lacks) names the refusal while it waits and ends blocked after staticRefusalLimit, never preparing forever.
// A pinned start and a replaceable (unpinned, managed-subscription) start take the same path.
func TestPlacedStartStaticRefusalEndsBlocked(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		t.Run(map[bool]string{true: "pinned", false: "replaceable"}[pinned], func(t *testing.T) { placedStartStaticRefusal(t, pinned) })
	}
}

func placedStartStaticRefusal(t *testing.T, pinned bool) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	h := e.ownerHeaders()
	e.app.hostID = "windows"
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "static-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{"id": fleetReviewProject, "name": "Fleet", "roles": doc{"worker": "coding-worker"},
			"contextFiles": []string{"rules.md"}, "subscriptions": []string{"codex-a"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented static refusal fixture."}},
	}}, h, &project)
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, "windows")}
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
		HostId: "windows", Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: ptr(0.0)},
	}, headers); code != 200 {
		t.Fatalf("poll: %d %v", code, body)
	}
	binding := doc{"hostId": "windows", "binding": "codex-a-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
	 VALUES ('codex-a','codex-a','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{"bindings": []doc{binding}}))
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": fleetReviewProject, "requestId": "static-run", "profileId": "codex-researcher",
		"text": "Invented run over /home/fixture/repo/notes.md."}, h, &session)
	run, _ := jsonText(session.ExecutionId)
	if run == "" {
		t.Fatal("no execution returned")
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	state := func() (st, host, detail string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(host_id,''),
		 coalesce(nullif(data->>'waitDetail',''), data->>'stopDetail','') FROM execution WHERE id=$1`, run).Scan(&st, &host, &detail); err != nil {
			t.Fatal(err)
		}
		return st, host, detail
	}
	dispatch()
	if st, host, _ := state(); st != "preparing" || host != "windows" {
		t.Fatalf("the run must be placed before the host lists its paths: %q on %q", st, host)
	}
	if pinned {
		lifecycleSQL(t, e, `UPDATE execution SET data = jsonb_set(data, '{dispatch,host}', '"windows"') WHERE id=$1`, run)
	}
	// The host now reports what it has: the named path is not there.
	lifecycleSQL(t, e, `UPDATE host_observation SET payload=payload || '{"hostPaths":[]}' WHERE id='windows'`)
	lifecycleSQL(t, e, `UPDATE execution SET data = data || jsonb_build_object('createdAt', $2::bigint) WHERE id=$1`, run, time.Now().UnixMilli())
	dispatch()
	if st, host, detail := state(); st != "preparing" || host != "windows" || !strings.Contains(detail, "does not have") {
		t.Fatalf("a fresh static refusal waits and names the host's refusal: %q %q", st, detail)
	}
	lifecycleSQL(t, e, `UPDATE execution SET data = data || jsonb_build_object('createdAt', $2::bigint) WHERE id=$1`, run, time.Now().Add(-staticRefusalLimit-time.Minute).UnixMilli())
	dispatch()
	if st, _, detail := state(); st != "failed" || !strings.Contains(detail, "every eligible host refuses this work") || !strings.Contains(detail, "does not have") {
		t.Fatalf("the placed run must end blocked with the refusal: %q %q", st, detail)
	}
	var pending int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start' AND status='pending'`, run).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending start commands = %d, %v", pending, err)
	}
}
