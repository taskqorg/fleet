package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// journalLines: journalctl -o json lines for entries at the given epoch milliseconds.
func journalLines(entries ...[2]any) string {
	var b strings.Builder
	for _, e := range entries {
		line, _ := json.Marshal(map[string]any{"__REALTIME_TIMESTAMP": fmt.Sprint(e[0].(int64) * 1000), "MESSAGE": e[1]})
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// fakeJournal replaces the journal source for one test and records the windows asked for.
func fakeJournal(t *testing.T, source func(from, to time.Time) (string, error)) *int {
	t.Helper()
	original, calls := hostReadJournal, new(int)
	hostReadJournal = func(_ context.Context, from, to time.Time, read func(io.Reader) error) error {
		*calls++
		text, err := source(from, to)
		if err != nil {
			return err
		}
		return read(strings.NewReader(text))
	}
	t.Cleanup(func() { hostReadJournal = original })
	return calls
}

// Requirement (fleet-agent-changes.md 6.4): the journal pattern and the query matcher come from fixed lists in code.
// Risk: a free string would let an agent probe the log by guessing.
func TestHostReadFixedLists(t *testing.T) {
	var schema struct {
		Properties struct {
			Pattern struct{ Enum []string } `json:"pattern"`
			Recipe  struct{ Enum []string } `json:"recipe"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(contract.Operations["host_read"].InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, p := range hostReadPatterns {
		ids = append(ids, p.id)
	}
	if !slices.Equal(schema.Properties.Pattern.Enum, ids) || !slices.Equal(schema.Properties.Recipe.Enum, []string{hostReadJournalCounts, hostReadDBActivity}) {
		t.Fatalf("contract enums %v %v, code patterns %v", schema.Properties.Pattern.Enum, schema.Properties.Recipe.Enum, ids)
	}
	spec, err := os.ReadFile("../../docs/designs/fleet-agent-changes.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range hostReadPatterns {
		if !strings.Contains(string(spec), "| `"+p.id+"` | `"+p.literal+"` |") {
			t.Errorf("the specification does not list pattern %s", p.id)
		}
	}
	queries, err := os.ReadFile("db/task_stalls.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range hostReadMatchers {
		if !strings.Contains(string(queries), "`"+m.prefix) || !strings.Contains(string(spec), "| `"+m.id+"` |") {
			t.Errorf("matcher %s: no typed query starts with %q, or the specification does not list it", m.id, m.prefix)
		}
	}

	e := openTestCoordinator(t, false)
	calls := fakeJournal(t, func(time.Time, time.Time) (string, error) { return "", nil })
	from := nowMs() - 60_000
	for _, pattern := range []any{"context deadline exceeded", "deadline", ".*", "", nil, "Context-Deadline-Exceeded"} {
		body := doc{"recipe": "journal-counts", "from": from}
		if pattern != nil {
			body["pattern"] = pattern
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/host_read", body, e.ownerHeaders()); code != 400 {
			t.Errorf("pattern %v = %d %v, want 400", pattern, code, reply)
		}
	}
	for _, body := range []doc{{"recipe": "journal"}, {"recipe": "db-activity", "pattern": "context-deadline-exceeded"}, {"recipe": "db-activity", "from": from},
		{"recipe": "db-activity", "query": "WorkStallsView"}, {"recipe": "journal-counts", "pattern": "context-deadline-exceeded", "from": from, "grep": "x"}} {
		if code, reply := e.callJSON(t, "POST", "/api/ops/host_read", body, e.ownerHeaders()); code != 400 {
			t.Errorf("%v = %d %v, want 400", body, code, reply)
		}
	}
	if *calls != 0 {
		t.Fatalf("a refused request read the journal %d times", *calls)
	}
}

// Requirement: the window is at most 24 hours and never in the future. Risk: an unbounded journal read.
func TestHostReadWindowLimits(t *testing.T) {
	e := openTestCoordinator(t, false)
	calls := fakeJournal(t, func(from, _ time.Time) (string, error) {
		return journalLines([2]any{from.UnixMilli() + 1, "line"}), nil
	})
	now := nowMs()
	hour := int64(3_600_000)
	ask := func(body doc) int {
		body["recipe"], body["pattern"] = "journal-counts", "context-deadline-exceeded"
		code, _ := e.callJSON(t, "POST", "/api/ops/host_read", body, e.ownerHeaders())
		return code
	}
	for name, body := range map[string]doc{
		"no from":          {},
		"future to":        {"from": now - hour, "to": now + 60_000},
		"future window":    {"from": now + hour},
		"from equals to":   {"from": now - hour, "to": now - hour},
		"from after to":    {"from": now - hour, "to": now - 2*hour},
		"over 24 h":        {"from": now - 25*hour, "to": now - hour + 1},
		"over 24 h to now": {"from": now - 24*hour - 60_000},
		"overflowing span": {"from": -9_000_000_000_000_000_000, "to": now - hour},
		"zero from":        {"from": 0, "to": now - hour},
	} {
		if code := ask(body); code != 400 {
			t.Errorf("%s = %d, want 400", name, code)
		}
	}
	if *calls != 0 {
		t.Fatalf("a refused window read the journal %d times", *calls)
	}
	for name, body := range map[string]doc{
		"exactly 24 h": {"from": now - 25*hour, "to": now - hour},
		"to now":       {"from": now - hour},
	} {
		if code := ask(body); code != 200 {
			t.Errorf("%s = %d, want 200", name, code)
		}
	}
}

// Requirement: the reply is counts and the covered window, never log text. Risk: a log line with a credential or a
// person's data reaches an agent's context.
func TestHostReadJournalCountsWithoutText(t *testing.T) {
	e := openTestCoordinator(t, false)
	const bucket = int64(600_000)
	base := (nowMs()/bucket - 12) * bucket // a bucket boundary two hours ago
	from, to := base+60_000, base+3*bucket+60_000
	const secret = "token=INVENTED-SECRET-VALUE"
	hit := "ops: context deadline exceeded " + secret
	bytesHit := []int{}
	for _, c := range []byte("\xff context deadline exceeded") {
		bytesHit = append(bytesHit, int(c))
	}
	fakeJournal(t, func(time.Time, time.Time) (string, error) {
		return journalLines(
			[2]any{from - 1, hit},                                         // before the window: journalctl answers whole seconds
			[2]any{from + 5, "started " + secret},                         // bucket 0
			[2]any{from + 10, hit},                                        // bucket 0
			[2]any{base + bucket + 1, hit},                                // bucket 1
			[2]any{base + bucket + 2, bytesHit},                           // bucket 1, not UTF-8
			[2]any{base + bucket + 3, nil},                                // bucket 1, too large to print
			[2]any{base + 3*bucket + 59_000, "Context Deadline Exceeded"}, // bucket 3: the match is exact
			[2]any{to + 1, hit},                                           // after the window
		), nil
	})
	code, raw := e.post(t, "/api/ops/host_read", jsonBytes(doc{"recipe": "journal-counts", "pattern": "context-deadline-exceeded", "from": from, "to": to}), e.ownerHeaders())
	if code != 200 {
		t.Fatalf("host_read = %d %s", code, raw)
	}
	for _, text := range []string{secret, "INVENTED", "deadline exceeded", "started", "ops:"} {
		if strings.Contains(raw, text) {
			t.Fatalf("the reply carries log or pattern text %q: %s", text, raw)
		}
	}
	var out contract.HostReadReply
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out.State != "ok" || out.Journal == nil || out.Activity != nil || out.Reason != nil {
		t.Fatalf("reply %s: %v", raw, err)
	}
	j := out.Journal
	want := []contract.HostReadJournalBucket{{Start: base, Lines: 2, Matches: 1}, {Start: base + bucket, Lines: 3, Matches: 2},
		{Start: base + 2*bucket}, {Start: base + 3*bucket, Lines: 1}}
	if j.Pattern != "context-deadline-exceeded" || j.From != from || j.To != to || j.FirstAt != from+5 || j.LastAt != base+3*bucket+59_000 ||
		j.Lines != 6 || j.Matches != 3 || j.BucketMs != bucket || !slices.Equal(j.Buckets, want) {
		t.Fatalf("journal counts %+v", *j)
	}
	// The other pattern counts its own literal over the same lines.
	fakeJournal(t, func(time.Time, time.Time) (string, error) {
		return journalLines([2]any{from + 1, `ERROR: could not obtain lock on row in relation "managed_account" (SQLSTATE 55P03)`}, [2]any{from + 2, hit}), nil
	})
	e.opInto(t, "host_read", doc{"recipe": "journal-counts", "pattern": "managed-account-row-lock", "from": from, "to": to}, e.ownerHeaders(), &out)
	if out.Journal == nil || out.Journal.Lines != 2 || out.Journal.Matches != 1 {
		t.Fatalf("second pattern %+v", out.Journal)
	}
}

// Requirement: where the journal cannot be read the reply says unavailable with the reason. Risk: zero counts read as
// proof that an error did not happen.
func TestHostReadUnavailableIsNotZero(t *testing.T) {
	e := openTestCoordinator(t, false)
	from := nowMs() - 3_600_000
	ask := func() (contract.HostReadReply, string) {
		t.Helper()
		code, raw := e.post(t, "/api/ops/host_read", jsonBytes(doc{"recipe": "journal-counts", "pattern": "context-deadline-exceeded", "from": from}), e.ownerHeaders())
		var out contract.HostReadReply
		if err := json.Unmarshal([]byte(raw), &out); code != 200 || err != nil {
			t.Fatalf("host_read = %d %s: %v", code, raw, err)
		}
		return out, raw
	}
	unavailable := func(name string) {
		t.Helper()
		out, raw := ask()
		if out.State != "unavailable" || out.Reason == nil || *out.Reason == "" || out.Journal != nil ||
			strings.Contains(raw, `"matches"`) || strings.Contains(raw, `"lines"`) {
			t.Fatalf("%s: %s", name, raw)
		}
	}
	if runtime.GOOS != "linux" {
		unavailable("the real source on " + runtime.GOOS)
	}
	fakeJournal(t, func(time.Time, time.Time) (string, error) {
		return "", hostReadUnavailable("journalctl is not installed")
	})
	unavailable("no journalctl")
	fakeJournal(t, func(time.Time, time.Time) (string, error) { return "", nil })
	unavailable("an empty journal")
	fakeJournal(t, func(time.Time, time.Time) (string, error) {
		return journalLines([2]any{from - 5_000, "before the window"}), nil
	})
	unavailable("no line inside the window")
	fakeJournal(t, func(time.Time, time.Time) (string, error) { return "Hint: you are not seeing messages\n", nil })
	unavailable("output that is not journal entries")

	for cgroup, want := range map[string][]string{
		"0::/user.slice/user-1005.slice/user@1005.service/app.slice/fleet.service\n": {"_UID=1005", "_SYSTEMD_USER_UNIT=fleet.service"},
		"0::/user.slice/user-1005.slice/user@1005.service/app.slice/fleet.service/w": {"_UID=1005", "_SYSTEMD_USER_UNIT=fleet.service"},
		"0::/system.slice/fleet-coordinator.service\n":                               {"_SYSTEMD_UNIT=fleet-coordinator.service"},
		"0::/user.slice/user-1005.slice/session-3.scope\n":                           nil,
		"0::/user.slice/user-1005.slice/user@1005.service/init.scope\n":              nil,
		"": nil,
	} {
		if got, ok := ownJournalMatch(cgroup, 1005); !slices.Equal(got, want) || ok != (want != nil) {
			t.Errorf("ownJournalMatch(%q) = %v %v, want %v", cgroup, got, ok, want)
		}
	}
}

// Requirement: the owner and runs of project fleet may call it, nobody else, and every admitted call is audited.
// Risk: another project's agent reads counts of Fleet's own host, or a read leaves no record.
func TestHostReadAuthorityAndAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	from := nowMs() - 60_000
	fakeJournal(t, func(from, _ time.Time) (string, error) {
		return journalLines([2]any{from.UnixMilli() + 1, "line"}), nil
	})
	body := doc{"recipe": "journal-counts", "pattern": "context-deadline-exceeded", "from": from}
	person := func(email string) map[string]string {
		h := e.ownerHeaders()
		h["X-Fleet-Person"] = email
		return h
	}
	audited := func() (n int, actor, behalf, project, value string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(actor),''), coalesce(max(on_behalf_of),''), coalesce(max(project_id),''),
			coalesce(max(value::text),'') FROM audit_log WHERE target = 'coordinator:host-read' AND field = 'journal-counts'`).Scan(&n, &actor, &behalf, &project, &value); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, email := range []string{"member@trial.test", "outsider@trial.test"} {
		if code, reply := e.callJSON(t, "POST", "/api/ops/host_read", body, person(email)); code != 403 {
			t.Fatalf("%s = %d %v, want 403", email, code, reply)
		}
	}
	if n, _, _, _, _ := audited(); n != 0 {
		t.Fatalf("%d audit rows after refused calls", n)
	}
	var out contract.HostReadReply
	e.opInto(t, "host_read", body, e.ownerHeaders(), &out)
	if n, actor, behalf, project, value := audited(); out.State != "ok" || n != 1 || actor != testOwnerEmail || behalf != "" || project != "fleet" ||
		!strings.Contains(value, "context-deadline-exceeded") || strings.Contains(value, "deadline exceeded") {
		t.Fatalf("owner call: state %s, audit %d %q %q %q %s", out.State, n, actor, behalf, project, value)
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE target = 'coordinator:host-read'`)

	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,directed_by,started_at) VALUES
		('host-read-fleet','agent_run','running','fleet',$1,now()),
		('host-read-other','agent_run','running','desiign',$1,now()),
		('host-read-member','agent_run','running','fleet','member@trial.test',now())`, testOwnerEmail)
	agent := func(execution string, p *Person) (any, int) {
		t.Helper()
		q := &Request{app: e.app, r: httptest.NewRequest("POST", "/api/hosts/agent-tools", nil).WithContext(e.ctx), person: p, agent: "execution:" + execution}
		got, err := e.app.runOp(q, "host_read", jsonBytes(body), nil)
		if err == nil {
			return got, 200
		}
		status, _, _ := errorAnswer(err)
		return got, status
	}
	owner := &Person{Email: testOwnerEmail, Owner: true}
	member := &Person{Email: "member@trial.test", Roles: []string{"operator"}, Grants: []personGrant{{"project", "desiign"}}}
	// A run of another project is refused even when the owner directs it; so is a fleet run whose director does not
	// see project fleet, and an execution that does not exist.
	for name, status := range map[string]int{"other project": second(agent("host-read-other", owner)), "director without the project": second(agent("host-read-member", member)),
		"unknown execution": second(agent("host-read-none", owner))} {
		if status != 403 {
			t.Errorf("%s = %d, want 403", name, status)
		}
	}
	if n, _, _, _, _ := audited(); n != 0 {
		t.Fatalf("%d audit rows after refused agent calls", n)
	}
	// A viewer director sees project fleet: the run may call host_read although the operation is not a read.
	viewer := &Person{Email: "member@trial.test", Roles: []string{"viewer"}, Grants: []personGrant{{"project", "fleet"}}}
	lifecycleSQL(t, e, "UPDATE person SET roles=ARRAY['viewer'] WHERE email='member@trial.test'")
	lifecycleSQL(t, e, "INSERT INTO person_grant(email,object_kind,object_id) VALUES ('member@trial.test','project','fleet')")
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,directed_by,started_at) VALUES ('host-read-viewer','agent_run','running','fleet','member@trial.test',now())`)
	e.app.store.authMu.Lock()
	e.app.store.authPeople = nil // the cached access of the member predates the new role and grant
	e.app.store.authMu.Unlock()
	if status := second(agent("host-read-viewer", viewer)); status != 200 {
		t.Errorf("run directed by a viewer = %d, want 200", status)
	}
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE target = 'coordinator:host-read'`)
	got, status := agent("host-read-fleet", owner)
	reply, _ := got.(contract.HostReadReply)
	if n, actor, behalf, project, _ := audited(); status != 200 || reply.State != "ok" || n != 1 || actor != "execution:host-read-fleet" || behalf != testOwnerEmail || project != "fleet" {
		t.Fatalf("fleet run: %d %+v, audit %d %q %q %q", status, got, n, actor, behalf, project)
	}
	// An outside agent connection carries a project scope: not the owner, not a run.
	scoped := &Request{app: e.app, r: httptest.NewRequest("POST", "/api/agent-hub", nil).WithContext(e.ctx), person: owner, hubProject: "fleet"}
	if _, err := e.app.runOp(scoped, "host_read", jsonBytes(body), nil); err == nil {
		t.Fatal("an outside agent connection was admitted")
	} else if status, _, _ := errorAnswer(err); status != 403 {
		t.Fatalf("outside agent connection = %d, want 403", status)
	}
	// The operation is not among the outside connection's tools.
	if slices.ContainsFunc(hubSummaryReads, func(r struct{ name, focus string }) bool { return r.name == "host_read" }) {
		t.Fatal("host_read is offered to outside agent connections")
	}
}

func second(_ any, status int) int { return status }

// Requirement: the activity sample counts the coordinator role's sessions and, per fixed matcher, the active queries
// and the oldest one's age, without query text. Risk: a slow query cannot be proven or disproven without a monitor role.
func TestHostReadDBActivity(t *testing.T) {
	e := openTestCoordinator(t, false)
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
		if out.Activity.Matchers[0].Active == 1 && out.Activity.ActiveSessions >= 2 && out.Activity.Matchers[0].OldestAgeSeconds > 0.2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the running query was not counted: %s", raw)
		}
		time.Sleep(50 * time.Millisecond)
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
}
