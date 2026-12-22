package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// errStatus: the HTTP status err answers with, 0 for none.
func errStatus(err error) int {
	if err == nil {
		return 0
	}
	code, _, _ := errorAnswer(err)
	return code
}

// Requirement: the activity sample counts the coordinator role's sessions and, per fixed matcher, the active queries
// and the oldest one's age, without query text. Risk: a slow query cannot be proven or disproven without a monitor role.
func checkHostReadDBActivity(t *testing.T, e *testCoordEnv) {
	var out contract.HostReadReply
	e.opInto(t, "host_read", doc{"recipe": "db-activity"}, e.ownerHeaders(), &out)
	if out.State != "ok" || out.Activity == nil || out.Journal != nil || len(out.Activity.Matchers) != 1 ||
		out.Activity.Matchers[0] != (contract.HostReadActivityMatcher{Id: "work-stalls-view"}) || out.Activity.SampledAt <= 0 {
		t.Fatalf("idle sample %+v %+v", out, out.Activity)
	}
	// Two sessions of the coordinator's role: one runs a query that starts as the typed query does, one another query.
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{}, 2)
	for _, sql := range []string{"-- name: WorkStallsView :many\nSELECT pg_sleep(60) /* INVENTED-QUERY-TEXT */", "-- name: OtherQuery :many\nSELECT pg_sleep(60)"} {
		go func() {
			_, _ = e.appStore.pool.Exec(ctx, sql)
			done <- struct{}{}
		}()
	}
	t.Cleanup(func() { cancel(); <-done; <-done })
	deadline := time.Now().Add(10 * time.Second)
	var raw string
	for {
		var code int
		code, raw = e.post(t, "/api/ops/host_read", jsonBytes(doc{"recipe": "db-activity"}), e.ownerHeaders())
		if err := json.Unmarshal([]byte(raw), &out); code != 200 || err != nil || out.Activity == nil {
			t.Fatalf("host_read = %d %s: %v", code, raw, err)
		}
		if out.Activity.Matchers[0].Active == 1 && out.Activity.ActiveSessions >= 2 && out.Activity.Matchers[0].OldestAgeSeconds > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the running query was not counted: %s", raw)
		}
		time.Sleep(5 * time.Millisecond) // no signal reaches the test when a query becomes active: poll pg_stat_activity through the operation
	}
	if out.Activity.Sessions < out.Activity.ActiveSessions || out.Activity.Matchers[0].OldestAgeSeconds > 60 {
		t.Fatalf("sample %s", raw)
	}
	for _, text := range []string{"INVENTED", "pg_sleep", "WorkStallsView", "SELECT"} {
		if strings.Contains(raw, text) {
			t.Fatalf("the reply carries query text %q: %s", text, raw)
		}
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target = 'coordinator:host-read' AND field = 'db-activity' AND actor = $1`, testOwnerEmail).Scan(&n); err != nil || n < 2 {
		t.Fatalf("db-activity audit rows %d: %v", n, err)
	}
	// A run is admitted by its execution row's project: the read the pure TestHostReadAuthority cannot make.
	run, other := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id) VALUES ($1,'agent_run','running','fleet'),($2,'agent_run','running',NULL)`, run, other)
	for _, tc := range []struct {
		name, execution string
		want            int
	}{{"a run of project fleet", run, 0}, {"a run of no project", other, 403}, {"an unknown execution", newID(), 403}} {
		q := &Request{app: e.app, r: httptest.NewRequest("POST", "/api/ops/host_read", nil).WithContext(e.ctx), person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + tc.execution}
		if got := errStatus(hostReadAuthority(q)); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}
