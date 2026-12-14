package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: fleet-system-management.md, Watching: a watch has a term of seven days from entry. A Problem with no
// event in the term closes as quiet-watch with a note naming the term and the last event. One with an event in the
// term returns to working with a wake and cannot return to watching until an open fix task is linked. Risk: a watch
// that never ends holds an open Problem nobody acts on (the 84 watching Bugsink Problems of 2026-12-13).
func TestProblemWatchTerm(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	raise := func(cause string) string {
		t.Helper()
		var id string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
			id, err = problemRaiseID(q, "direct", Problem{Cause: cause, Text: "Invented"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	watch := func(id string, entered, seen time.Duration) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()+$2::interval, seen_at=now()+$3::interval WHERE id=$1`,
			id, entered.String(), seen.String())
	}
	read := func(id string) (state, phase, reason, note, wake string, noisy bool) {
		t.Helper()
		var r, w *string
		var n *time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase, close_reason, note, wake_reason, watch_noisy_at FROM problem WHERE id=$1`, id).
			Scan(&state, &phase, &r, &note, &w, &n); err != nil {
			t.Fatal(err)
		}
		return state, phase, deref(r), note, deref(w), n != nil
	}
	day := 24 * time.Hour
	quiet, noisy, young := raise("problem:test:watch-quiet"), raise("problem:test:watch-noisy"), raise("problem:test:watch-young")
	watch(quiet, -8*day, -9*day)
	watch(noisy, -8*day, -day)
	watch(young, -6*day, -9*day)
	var lastEvent time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT seen_at FROM problem WHERE id=$1`, quiet).Scan(&lastEvent); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	if state, _, reason, note, _, _ := read(quiet); state != "closed" || reason != "quiet-watch" ||
		!strings.Contains(note, "168h") || !strings.Contains(note, lastEvent.UTC().Format(time.RFC3339)) {
		t.Fatalf("quiet watch: state=%s reason=%s note=%q", state, reason, note)
	}
	if state, phase, _, _, wake, marked := read(noisy); state != "open" || phase != "working" || wake != "watch-expired" || !marked {
		t.Fatalf("noisy watch: state=%s phase=%s wake=%s marked=%v", state, phase, wake, marked)
	}
	if state, phase, _, _, _, marked := read(young); state != "open" || phase != "watching" || marked {
		t.Fatalf("watch inside its term: state=%s phase=%s marked=%v", state, phase, marked)
	}

	// The noisy Problem does not sit in watching again without an open fix task.
	h := e.ownerHeaders()
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": noisy, "phase": "watching"}, h); status != 409 {
		t.Fatalf("watching without a fix task: status=%d (%v)", status, body)
	}
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, directed_by) VALUES ('t-watch-done', 'fleet', 'Done fix', 'completed', $1),
		('t-watch-open', 'fleet', 'Open fix', 'paused', $1)`, testOwnerEmail)
	code := func(id string) (c string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, id).Scan(&c); err != nil || c == "" {
			t.Fatalf("task code %s: %q (%v)", id, c, err)
		}
		return c
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": noisy, "phase": "watching", "work": code("t-watch-done")}, h); status != 409 {
		t.Fatalf("watching with a completed task: status=%d (%v)", status, body)
	}
	var out contract.ProblemUpdateReply
	e.opInto(t, "problem_update", doc{"id": noisy, "phase": "watching", "work": code("t-watch-done") + " · " + strings.ToLower(code("t-watch-open"))}, h, &out)
	if _, phase, _, _, _, marked := read(noisy); phase != "watching" || marked {
		t.Fatalf("watching with an open fix task: phase=%s marked=%v", phase, marked)
	}
}

// Requirement: fleet-error-tracking.md, Alerts become problems: the bugsink-resolved pass records the issue's last
// event as the problem's seen_at; dormancy closes nothing in phase new or watching; the watch term closes a quiet
// watching problem as quiet-watch and the reopen pass reopens it only for an event after the close. Risk: Bugsink
// events never reach seen_at, so a failing issue looks quiet (P-925) or a quiet one never closes.
func TestBugsinkProblemWatchTerm(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	issue := "0f1e2d3c-4b5a-4968-8776-bbbbbbbbbbbb"
	cause := bugsinkCause + issue
	var id string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if _, err := bugsinkProblem(q, issue, "fleet-coordinator", "NEW", "Invented error"); err != nil {
			return err
		}
		p, err := q.db().ProblemOpenGet(q.ctx(), cause)
		id = p.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	answer := bugsinkIssue{}
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) { return answer, nil }
	at := func(d time.Duration) *time.Time { return new(time.Now().Add(d).Truncate(time.Microsecond)) }
	row := func() (state, phase, reason string, seen time.Time, reopened int) {
		t.Helper()
		var r *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase, close_reason, seen_at, reopened FROM problem WHERE id=$1`, id).
			Scan(&state, &phase, &r, &seen, &reopened); err != nil {
			t.Fatal(err)
		}
		return state, phase, deref(r), seen, reopened
	}
	passes := func() {
		t.Helper()
		if err := bugsinkResolvedPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
			t.Fatal(err)
		}
		if err := bugsinkReopenPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour

	// Phase new: a dormant issue closes nothing; the problem is triaged first.
	lifecycleSQL(t, e, `UPDATE problem SET seen_at=now()-interval '9 days', opened_at=now()-interval '9 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	passes()
	if state, phase, _, _, _ := row(); state != "open" || phase != "new" {
		t.Fatalf("dormant issue in phase new: %s %s", state, phase)
	}

	// Watching with an event inside the term: the event becomes seen_at and the term ends noisy, not closed.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-time.Hour)}
	passes()
	if state, phase, _, seen, _ := row(); state != "open" || phase != "working" || !seen.Equal(*answer.LastSeen) {
		t.Fatalf("watch with a Bugsink event: %s %s seen=%s want %s", state, phase, seen, *answer.LastSeen)
	}

	// Watching and quiet for the term: closed as quiet-watch by the term, not as cleared by dormancy.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '8 days', watch_noisy_at=NULL WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-9 * day)}
	passes()
	if state, _, reason, _, reopened := row(); state != "closed" || reason != "quiet-watch" || reopened != 0 {
		t.Fatalf("quiet watch: %s %s reopened=%d", state, reason, reopened)
	}
	// Still unresolved and still quiet: it stays closed, pass after pass.
	passes()
	if state, _, _, _, reopened := row(); state != "closed" || reopened != 0 {
		t.Fatalf("quiet issue after the close: %s reopened=%d", state, reopened)
	}
	// An event after the close reopens it once.
	answer = bugsinkIssue{LastSeen: at(time.Minute)}
	passes()
	passes()
	if state, _, _, _, reopened := row(); state != "open" || reopened != 1 {
		t.Fatalf("event after the quiet close: %s reopened=%d", state, reopened)
	}

	// Phase working: dormancy still closes it as cleared.
	lifecycleSQL(t, e, `UPDATE problem SET phase='working', phase_at=now() WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	passes()
	if state, _, reason, _, _ := row(); state != "closed" || reason != "cleared" {
		t.Fatalf("dormant issue in phase working: %s %s", state, reason)
	}
}

// Requirement: fleet-system-management.md, Watching (table): the term is configurable; at install the term of an
// existing watch starts, so none closes at install; an event within 7 days of a quiet-watch close reopens the same
// row and a later one opens a new row. Risk: the rollout closes every old watch at once; a recurrence is lost.
func TestProblemWatchTermRolloutTermAndReopen(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	raise := func(cause string) string {
		t.Helper()
		var id string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
			id, err = problemRaiseID(q, "direct", Problem{Cause: cause, Text: "Invented"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	watchPass := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id string) (s, phase string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase FROM problem WHERE id=$1`, id).Scan(&s, &phase); err != nil {
			t.Fatal(err)
		}
		return s, phase
	}

	// Rollout: existing watches, long quiet, run through the install statement; the pass then closes none.
	old, oldNoisy := raise("problem:test:rollout-old"), raise("problem:test:rollout-noisy")
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '30 days', seen_at=now()-interval '30 days' WHERE id=$1`, old)
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '30 days', seen_at=now()-interval '1 day' WHERE id=$1`, oldNoisy)
	migration, err := os.ReadFile("migrations/20261213T2112Z_problem_quiet_watch.sql")
	if err != nil {
		t.Fatal(err)
	}
	install := string(migration[strings.Index(string(migration), "UPDATE problem SET phase_at"):])
	lifecycleSQL(t, e, install[:strings.Index(install, ";")])
	watchPass()
	for _, id := range []string{old, oldNoisy} {
		if s, p := state(id); s != "open" || p != "watching" {
			t.Fatalf("existing watch at install: %s %s", s, p)
		}
	}

	// A delayed pass: an event soon after entry still makes the term noisy, however late the pass runs.
	late := raise("problem:test:late-pass")
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '20 days', seen_at=now()-interval '19 days' WHERE id=$1`, late)
	watchPass()
	if s, p := state(late); s != "open" || p != "working" {
		t.Fatalf("event soon after entry, late pass: %s %s", s, p)
	}

	// A shorter configured term: one hour.
	t.Setenv("FLEET_PROBLEMS_WATCH_TTL_MS", "3600000")
	shortQuiet, shortNoisy, shortYoung := raise("problem:test:short-quiet"), raise("problem:test:short-noisy"), raise("problem:test:short-young")
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '2 hours', seen_at=now()-interval '3 hours' WHERE id=$1`, shortQuiet)
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '2 hours', seen_at=now()-interval '10 minutes' WHERE id=$1`, shortNoisy)
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '10 minutes', seen_at=now()-interval '3 hours' WHERE id=$1`, shortYoung)
	watchPass()
	if s, _ := state(shortQuiet); s != "closed" {
		t.Fatalf("quiet at a one hour term: %s", s)
	}
	if s, p := state(shortNoisy); s != "open" || p != "working" {
		t.Fatalf("noisy at a one hour term: %s %s", s, p)
	}
	if s, p := state(shortYoung); s != "open" || p != "watching" {
		t.Fatalf("inside a one hour term: %s %s", s, p)
	}

	// Recurrence: within 7 days of the quiet-watch close the same row reopens; later a new row opens.
	if got := raise("problem:test:short-quiet"); got != shortQuiet {
		t.Fatalf("recurrence inside 7 days opened %s, want the same row %s", got, shortQuiet)
	}
	if s, _ := state(shortQuiet); s != "open" {
		t.Fatalf("reopened row: %s", s)
	}
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', close_reason='quiet-watch', closed_at=now()-interval '6 days' WHERE id=$1`, shortQuiet)
	if got := raise("problem:test:short-quiet"); got != shortQuiet {
		t.Fatalf("recurrence at 6 days opened %s, want %s", got, shortQuiet)
	}
	// A reopened quiet-watch row with linked work returns to new, not to watching.
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', close_reason='quiet-watch', closed_at=now()-interval '2 days', phase='watching', work='T-X-1' WHERE id=$1`, shortQuiet)
	raise("problem:test:short-quiet")
	if _, p := state(shortQuiet); p != "new" {
		t.Fatalf("reopened quiet-watch row with work: phase %s", p)
	}
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', close_reason='quiet-watch', closed_at=now()-interval '8 days' WHERE id=$1`, shortQuiet)
	if got := raise("problem:test:short-quiet"); got == shortQuiet {
		t.Fatalf("recurrence after 8 days reopened the old row")
	}
}

// Requirement: fleet-system-management.md, Watching (table), fleet-error-tracking.md: for a Bugsink watch the event
// time is the issue's last_seen written into seen_at, and an unknown or stale observation cannot prove quietness,
// whichever of the term pass and the Bugsink read runs first. Risk: a failing issue closes as quiet (P-925).
func TestBugsinkProblemWatchTermPassOrder(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	var answer bugsinkIssue
	bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) { return answer, nil }
	open := func(issue string) string {
		t.Helper()
		var id string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if _, err := bugsinkProblem(q, issue, "fleet-coordinator", "NEW", "Invented error"); err != nil {
				return err
			}
			p, err := q.db().ProblemOpenGet(q.ctx(), bugsinkCause+issue)
			id = p.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '9 days' WHERE id=$1`, id)
		return id
	}
	termPass := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
			t.Fatal(err)
		}
	}
	readPass := func() {
		t.Helper()
		if err := bugsinkResolvedPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id string) (state, phase, reason string) {
		t.Helper()
		var r *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase, close_reason FROM problem WHERE id=$1`, id).Scan(&state, &phase, &r); err != nil {
			t.Fatal(err)
		}
		return state, phase, deref(r)
	}
	last := func(d time.Duration) *time.Time { return new(time.Now().Add(d).Truncate(time.Microsecond)) }

	// Noisy issue, term pass first: the unread seen_at is stale, nothing is decided; the read then makes it noisy.
	noisy := open("0f1e2d3c-4b5a-4968-8776-cccccccccc01")
	answer = bugsinkIssue{LastSeen: last(-time.Hour)}
	termPass()
	if s, p, _ := row(noisy); s != "open" || p != "watching" {
		t.Fatalf("noisy, term pass before read: %s %s", s, p)
	}
	readPass()
	termPass()
	if s, p, _ := row(noisy); s != "open" || p != "working" {
		t.Fatalf("noisy, term pass after read: %s %s", s, p)
	}

	// Quiet issue, term pass first: no observation, so it is not closed; after the read it closes as quiet-watch.
	quiet := open("0f1e2d3c-4b5a-4968-8776-cccccccccc02")
	answer = bugsinkIssue{LastSeen: last(-9 * 24 * time.Hour)}
	termPass()
	if s, p, _ := row(quiet); s != "open" || p != "watching" {
		t.Fatalf("quiet, term pass before read: %s %s", s, p)
	}
	readPass()
	termPass()
	if s, _, r := row(quiet); s != "closed" || r != "quiet-watch" {
		t.Fatalf("quiet, term pass after read: %s %s", s, r)
	}

	// A read without last_seen is no observation: the watch is not closed on it.
	unknown := open("0f1e2d3c-4b5a-4968-8776-cccccccccc04")
	answer = bugsinkIssue{}
	readPass()
	termPass()
	if s, p, _ := row(unknown); s != "open" || p != "watching" {
		t.Fatalf("quiet on a read without last_seen: %s %s", s, p)
	}

	// A stale observation (older than an hour) does not prove quietness.
	stale := open("0f1e2d3c-4b5a-4968-8776-cccccccccc03")
	lifecycleSQL(t, e, `UPDATE problem SET watch_observed_at=now()-interval '2 hours' WHERE id=$1`, stale)
	termPass()
	if s, p, _ := row(stale); s != "open" || p != "watching" {
		t.Fatalf("quiet with a stale observation: %s %s", s, p)
	}
}
