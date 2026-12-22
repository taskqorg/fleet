package main

import (
	"context"
	"encoding/json"
	"errors"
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

// errStatus: the HTTP status err answers with, 0 for none.
func errStatus(err error) int {
	if err == nil {
		return 0
	}
	code, _, _ := errorAnswer(err)
	return code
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

	from := nowMs() - 60_000
	for _, pattern := range []any{"context deadline exceeded", "deadline", ".*", "", nil, "Context-Deadline-Exceeded"} {
		r := contract.HostReadRequest{Recipe: hostReadJournalCounts, From: &from}
		if pattern != nil {
			r.Pattern = ptr(pattern.(string))
		}
		if _, _, _, err := hostReadArgs(&r, nowMs()); errStatus(err) != 400 {
			t.Errorf("pattern %v = %v, want 400", pattern, err)
		}
	}
	for _, r := range []contract.HostReadRequest{{Recipe: "journal"}, {Recipe: hostReadDBActivity, Pattern: ptr("context-deadline-exceeded")},
		{Recipe: hostReadDBActivity, From: &from}} {
		if _, _, _, err := hostReadArgs(&r, nowMs()); errStatus(err) != 400 {
			t.Errorf("%+v = %v, want 400", r, err)
		}
	}
}

// Requirement: the window is at most 24 hours and never in the future. Risk: an unbounded journal read.
func TestHostReadWindowLimits(t *testing.T) {
	now := nowMs()
	hour := int64(3_600_000)
	ask := func(from, to *int64) error {
		_, _, _, err := hostReadArgs(&contract.HostReadRequest{Recipe: hostReadJournalCounts, Pattern: ptr("context-deadline-exceeded"), From: from, To: to}, now)
		return err
	}
	for _, tc := range []struct {
		name     string
		from, to *int64
		want     int
	}{
		{"no from", nil, nil, 400},
		{"future to", ptr(now - hour), ptr(now + 60_000), 400},
		{"future window", ptr(now + hour), nil, 400},
		{"from equals to", ptr(now - hour), ptr(now - hour), 400},
		{"from after to", ptr(now - hour), ptr(now - 2*hour), 400},
		{"over 24 h", ptr(now - 25*hour), ptr(now - hour + 1), 400},
		{"over 24 h to now", ptr(now - 24*hour - 60_000), nil, 400},
		{"overflowing span", ptr(int64(-9_000_000_000_000_000_000)), ptr(now - hour), 400},
		{"zero from", ptr(int64(0)), ptr(now - hour), 400},
		{"exactly 24 h", ptr(now - 25*hour), ptr(now - hour), 0},
		{"to now", ptr(now - hour), nil, 0},
	} {
		if got := errStatus(ask(tc.from, tc.to)); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Requirement: the reply is counts and the covered window, never log text. Risk: a log line with a credential or a
// person's data reaches an agent's context.
func TestHostReadJournalCountsWithoutText(t *testing.T) {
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
	journal, err := hostReadJournalCount(t.Context(), "context-deadline-exceeded", hostReadPatterns[0].literal, from, to)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(jsonBytes(contract.HostReadReply{Recipe: hostReadJournalCounts, State: "ok", Journal: journal}))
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
	if second, err := hostReadJournalCount(t.Context(), "managed-account-row-lock", hostReadPatterns[1].literal, from, to); err != nil || second.Lines != 2 || second.Matches != 1 {
		t.Fatalf("second pattern %+v: %v", second, err)
	}
}

// Requirement: where the journal cannot be read the reply says unavailable with the reason. Risk: zero counts read as
// proof that an error did not happen.
func TestHostReadUnavailableIsNotZero(t *testing.T) {
	from := nowMs() - 3_600_000
	// hostRead turns this error into state unavailable with its text as the reason, and drops any count.
	unavailable := func(name string) {
		t.Helper()
		journal, err := hostReadJournalCount(t.Context(), "context-deadline-exceeded", hostReadPatterns[0].literal, from, nowMs())
		var reason hostReadUnavailable
		if !errors.As(err, &reason) || reason == "" || journal != nil {
			t.Fatalf("%s: %+v, %v", name, journal, err)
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

// Requirement: the owner and runs of project fleet may call it, nobody else. The runs' project is read from the
// database: checkHostReadDBActivity covers that read and the audit row of an admitted call.
// Risk: another project's agent reads counts of Fleet's own host.
func TestHostReadAuthority(t *testing.T) {
	owner := &Person{Email: testOwnerEmail, Owner: true}
	member := &Person{Email: "member@trial.test", Roles: []string{"operator"}, Grants: []personGrant{{"project", "desiign"}}}
	scoped := &Person{Email: testOwnerEmail, Owner: true, ProjectScope: []string{"fleet"}}
	for _, tc := range []struct {
		name   string
		person *Person
		agent  string
		want   int
	}{
		{"owner", owner, "", 0},
		{"no person", nil, "", 403},
		{"member", member, "", 403},
		{"project-scoped connection", scoped, "", 403},
		{"agent that is not a run", owner, "bot:invented", 403},
		{"run directed by someone without project fleet", member, "execution:invented", 403},
	} {
		q := &Request{r: httptest.NewRequest("POST", "/api/ops/host_read", nil), person: tc.person, agent: tc.agent}
		if got := errStatus(hostReadAuthority(q)); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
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
