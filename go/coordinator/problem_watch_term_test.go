package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

	// A recurrence 3 days after a quiet-watch close reopens the same row; 8 days after it opens a new one.
	reopen := func(id string, closedAgo time.Duration) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE problem SET closed_at=now()-$2::interval WHERE id=$1`, id, closedAgo.String())
		var again string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
			again, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:watch-quiet", Text: "Invented"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if closedAgo < 7*day && again != id || closedAgo > 7*day && again == id {
			t.Fatalf("recurrence %s after the close: same row=%v", closedAgo, again == id)
		}
		if closedAgo > 7*day {
			lifecycleSQL(t, e, `UPDATE problem SET state='closed', closed_at=now(), close_reason='cleared' WHERE id=$1`, again)
		}
	}
	reopen(quiet, 3*day)
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', closed_at=now(), close_reason='quiet-watch' WHERE id=$1`, quiet)
	reopen(quiet, 8*day)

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

// Requirement: fleet-system-management.md, Watching: the bugsink-resolved pass records the issue's last
// event as the problem's seen_at and the read time; dormancy closes nothing in phase watching; the watch term closes a quiet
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

	// Watching with an event inside the term: the event becomes seen_at and the term ends noisy, not closed.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '9 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-time.Hour)}
	passes()
	if state, phase, _, seen, _ := row(); state != "open" || phase != "working" || !seen.Equal(*answer.LastSeen) {
		t.Fatalf("watch with a Bugsink event: %s %s seen=%s want %s", state, phase, seen, *answer.LastSeen)
	}

	// Watching and quiet for the term, the term pass first: with no read after the term ended the watch stays open,
	// a stale read cannot prove quietness.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '8 days', seen_read_at=now()-interval '9 days', watch_noisy_at=NULL WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-9 * day)}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("quiet Bugsink watch with a stale read: %s %s", state, phase)
	}
	// Then the Bugsink read, then the term pass: closed as quiet-watch, not as cleared by dormancy.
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

	// Read first, term pass second (the other order) closes the same way.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '8 days', seen_read_at=NULL WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-9 * day)}
	if err := bugsinkResolvedPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	if state, _, reason, _, _ := row(); state != "closed" || reason != "quiet-watch" {
		t.Fatalf("read then term pass: %s %s", state, reason)
	}
	lifecycleSQL(t, e, `UPDATE problem SET state='open', closed_at=NULL, close_reason=NULL WHERE id=$1`, id)

	watchPass := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
			t.Fatal(err)
		}
	}
	// A read without last_seen is no observation: it stamps nothing and the watch stays.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-interval '9 days', seen_read_at=NULL WHERE id=$1`, id)
	answer = bugsinkIssue{}
	if err := bugsinkResolvedPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	watchPass()
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("watch after a read without last_seen: %s %s", state, phase)
	}
	// An event in the term with only a stale read: the noisy move waits for a read after the term ended.
	lifecycleSQL(t, e, `UPDATE problem SET seen_at=now()-interval '1 day', seen_read_at=now()-interval '9 days' WHERE id=$1`, id)
	watchPass()
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("noisy Bugsink watch with a stale read: %s %s", state, phase)
	}
	lifecycleSQL(t, e, `UPDATE problem SET seen_at=now()-interval '9 days', seen_read_at=now() WHERE id=$1`, id)
	lifecycleSQL(t, e, `UPDATE problem SET phase='working', phase_at=now() WHERE id=$1`, id)

	// Phase working: dormancy still closes it as cleared.
	lifecycleSQL(t, e, `UPDATE problem SET phase='working', phase_at=now() WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	passes()
	if state, _, reason, _, _ := row(); state != "closed" || reason != "cleared" {
		t.Fatalf("dormant issue in phase working: %s %s", state, reason)
	}

	// An event 1 day after a quiet-watch close, polled 8 days after it, still reopens the same row.
	lifecycleSQL(t, e, `UPDATE problem SET close_reason='quiet-watch', closed_at=now()-interval '8 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-7 * day)}
	if err := bugsinkReopenPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if state, _, _, _, reopened := row(); state != "open" || reopened < 1 {
		t.Fatalf("event detected late: %s reopened=%d", state, reopened)
	}
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', close_reason='quiet-watch', closed_at=now()-interval '8 days' WHERE id=$1`, id)

	// An event later than 7 days after a quiet-watch close is a new occurrence, not a reopen.
	lifecycleSQL(t, e, `UPDATE problem SET close_reason='quiet-watch', closed_at=now()-interval '8 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-time.Minute)}
	if err := bugsinkReopenPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var rows, open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), count(*) FILTER (WHERE state='open') FROM problem WHERE cause=$1`, cause).Scan(&rows, &open); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || open != 1 {
		t.Fatalf("event 8 days after a quiet close: rows=%d open=%d", rows, open)
	}
}

// Requirement: fleet-system-management.md, Watching: a shorter configured term applies, the owner bot is woken once
// for a noisy watch, and the install restarts the term of existing watches so none closes at install. Risk: the 7-day
// default closes watches that entered under the 24-hour default the moment it ships.
func TestProblemWatchTermConfiguredAndInstall(t *testing.T) {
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
	status := func(id string) (state, phase string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase FROM problem WHERE id=$1`, id).Scan(&state, &phase); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Existing watches entered 6 and 40 days ago, one quiet since: the install migration restarts their term.
	old, older := raise("problem:test:install-old"), raise("problem:test:install-older")
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '6 days', seen_at=now()-interval '30 days' WHERE id=$1`, old)
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '40 days', seen_at=now()-interval '30 days' WHERE id=$1`, older)
	m, err := os.ReadFile("migrations/20261214T0415Z_problem_quiet_watch.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range strings.Split(string(m), ";\n") {
		if strings.Contains(stmt, "UPDATE problem SET phase_at") {
			lifecycleSQL(t, e, stmt)
		}
	}
	watchPass()
	for _, id := range []string{old, older} {
		if state, phase := status(id); state != "open" || phase != "watching" {
			t.Fatalf("existing watch after install: %s %s", state, phase)
		}
	}
	// A shorter configured term closes the quiet watch after it, and wakes a noisy one once.
	t.Setenv("FLEET_PROBLEMS_WATCH_TTL_MS", "3600000")
	noisy := raise("problem:test:short-noisy")
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '2 hours', seen_at=now()-interval '10 minutes' WHERE id=$1`, noisy)
	lifecycleSQL(t, e, `UPDATE problem SET phase_at=now()-interval '2 hours' WHERE id=$1`, old)
	watchPass()
	if state, phase := status(old); state != "closed" || phase != "watching" {
		t.Fatalf("quiet watch past a 1 hour term: %s %s", state, phase)
	}
	if state, phase := status(noisy); state != "open" || phase != "working" {
		t.Fatalf("noisy watch past a 1 hour term: %s %s", state, phase)
	}
	var wakes int
	lifecycleSQL(t, e, `UPDATE problem SET wake_reason=wake_reason WHERE id=$1`, noisy)
	watchPass()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE id=$1 AND wake_reason='watch-expired'`, noisy).Scan(&wakes); err != nil || wakes != 1 {
		t.Fatalf("wake after a second pass: %d (%v)", wakes, err)
	}
}

// Requirement: fleet-system-management.md, Watching, noisy at term end: an event inside the term makes the watch noisy
// however late the watchdog first checks it, and the close note names the configured term exactly. Risk: a late
// watchdog pass closes a noisy watch as quiet.
func TestProblemWatchTermLatePass(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	t.Setenv("FLEET_PROBLEMS_WATCH_TTL_MS", "20000")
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
	late, quiet := raise("problem:test:late-noisy"), raise("problem:test:late-quiet")
	// Entered 3 hours ago; an event 30 minutes in (so 2.5 hours ago, past a 20 s term's end); none for the other.
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '3 hours', seen_at=now()-interval '150 minutes' WHERE id=$1`, late)
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '3 hours', seen_at=now()-interval '4 hours' WHERE id=$1`, quiet)
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	var phase, state, note string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT phase FROM problem WHERE id=$1`, late).Scan(&phase); err != nil || phase != "working" {
		t.Fatalf("late noisy watch: phase=%s (%v)", phase, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, note FROM problem WHERE id=$1`, quiet).Scan(&state, &note); err != nil || state != "closed" || !strings.Contains(note, "20s") {
		t.Fatalf("late quiet watch: state=%s note=%q (%v)", state, note, err)
	}
}

// Requirement: fleet-error-tracking.md, Alerts become problems: with the bugsink connection, a NEW alert opens no
// problem until the issue averages bugsinkOpenPerDay events a day; a resolved, muted, missing or quiet issue is
// dropped; a regression opens at once. Risk: every one-event issue becomes an open Problem (55 of 207 unresolved
// fleet-* issues had at most three events on 2026-12-13).
func TestBugsinkOpenThreshold(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	secret := filepath.Join(t.TempDir(), "alert-secret")
	if err := os.WriteFile(secret, []byte("invented-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_BUGSINK_ALERT_SECRET_FILE", secret)
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"id": "threshold-errors", "requestId": "threshold-errors", "content": doc{
		"settings": doc{"id": "threshold-errors", "name": "threshold-errors", "contextFiles": []string{"rules.md"},
			"errors": doc{"bugsink": []string{"threshold-coordinator"}, "ignore": []string{"ignored-thing"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Bugsink threshold fixture."}},
	}}, e.ownerHeaders(), &created)
	answers := map[string]bugsinkIssue{}
	errs := map[string]bool{}
	during := map[string]func(){}
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	bugsinkIssueRead = func(_ context.Context, _ *App, _, issue string) (bugsinkIssue, error) {
		if errs[issue] {
			return bugsinkIssue{}, errors.New("bugsink outage")
		}
		if during != nil && during[issue] != nil {
			during[issue]()
		}
		is, ok := answers[issue]
		if !ok {
			t.Fatalf("read issue %s", issue)
		}
		return is, nil
	}
	alert := func(issue, reason string) {
		t.Helper()
		if status, body := e.callJSON(t, "POST", "/api/bugsink/alert/invented-secret",
			doc{"id": issue, "project_name": "threshold-coordinator", "alert_reason": reason, "title": "Invented error"}, nil); status != 200 {
			t.Fatalf("alert %s: status=%d (%v)", reason, status, body)
		}
	}
	state := func(issue string) string {
		t.Helper()
		var open, pending int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM bugsink_pending WHERE issue=$2)`, bugsinkCause+issue, issue).Scan(&open, &pending); err != nil {
			t.Fatal(err)
		}
		return map[bool]string{true: "open", false: "none"}[open > 0] + "/" + map[bool]string{true: "pending", false: "none"}[pending > 0]
	}
	pass := func() {
		t.Helper()
		if err := bugsinkPendingPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	at := func(d time.Duration) *time.Time { return new(time.Now().Add(d)) }
	day := 24 * time.Hour
	const rare, burst, slow, resolved, quiet, back = "0f1e2d3c-4b5a-4968-8776-000000000001", "0f1e2d3c-4b5a-4968-8776-000000000002",
		"0f1e2d3c-4b5a-4968-8776-000000000003", "0f1e2d3c-4b5a-4968-8776-000000000004", "0f1e2d3c-4b5a-4968-8776-000000000005",
		"0f1e2d3c-4b5a-4968-8776-000000000006"
	for _, issue := range []string{rare, burst, slow, resolved, quiet} {
		alert(issue, "NEW")
		if got := state(issue); got != "none/pending" {
			t.Fatalf("new alert %s: %s", issue, got)
		}
	}
	answers[rare] = bugsinkIssue{Events: bugsinkOpenPerDay - 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	answers[burst] = bugsinkIssue{Events: bugsinkOpenPerDay, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	answers[slow] = bugsinkIssue{Events: 4*bugsinkOpenPerDay - 1, FirstSeen: at(-4 * day), LastSeen: at(-time.Minute)}
	answers[resolved] = bugsinkIssue{Resolved: true, Events: 100}
	answers[quiet] = bugsinkIssue{Events: 100, FirstSeen: at(-9 * day), LastSeen: at(-8 * day)}
	pass()
	for issue, want := range map[string]string{rare: "none/pending", burst: "open/none", slow: "none/pending", resolved: "none/none", quiet: "none/none"} {
		if got := state(issue); got != want {
			t.Errorf("after the pass %s: %s, want %s", issue, got, want)
		}
	}
	// The slow issue passes the threshold later; a regression never waits.
	answers[slow] = bugsinkIssue{Events: 4 * bugsinkOpenPerDay, FirstSeen: at(-4*day + time.Hour), LastSeen: at(-time.Minute)}
	pass()
	if got := state(slow); got != "open/none" {
		t.Fatalf("slow issue at the threshold: %s", got)
	}
	alert(rare, "REGRESSED")
	alert(back, "REGRESSED")
	if a, b := state(rare), state(back); a != "open/none" || b != "open/none" {
		t.Fatalf("regressions: %s %s", a, b)
	}

	// Non-terminal rows stay: read failure, no evidence of a rate (missing first_seen or count).
	const outage, noFirst, noCount, noSeen, ignored = "0f1e2d3c-4b5a-4968-8776-000000000007",
		"0f1e2d3c-4b5a-4968-8776-000000000008", "0f1e2d3c-4b5a-4968-8776-000000000009", "0f1e2d3c-4b5a-4968-8776-00000000000a",
		"0f1e2d3c-4b5a-4968-8776-00000000000d"
	for _, issue := range []string{outage, noFirst, noCount, noSeen} {
		alert(issue, "NEW")
	}
	errs[outage] = true
	answers[noFirst] = bugsinkIssue{Events: 1000, LastSeen: at(-time.Minute)}
	answers[noCount] = bugsinkIssue{FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	// Never closed: last_seen is not needed to open.
	answers[noSeen] = bugsinkIssue{Events: bugsinkOpenPerDay, FirstSeen: at(-time.Hour)}
	if err := bugsinkPendingPass(e.ctx, e.app); err == nil { // a read error is reported and deletes nothing
		t.Fatal("outage not reported")
	}
	for issue, want := range map[string]string{outage: "none/pending", noFirst: "none/pending", noCount: "none/pending", noSeen: "open/none"} {
		if got := state(issue); got != want {
			t.Errorf("non-terminal %s: %s, want %s", issue, got, want)
		}
	}
	// Old pending rows never expire by age alone.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE bugsink_pending SET alerted_at = now() - interval '30 days'`); err != nil {
		t.Fatal(err)
	}
	delete(errs, outage)
	answers[outage] = bugsinkIssue{Events: 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	pass()
	if got := state(outage); got != "none/pending" {
		t.Fatalf("old row below the threshold: %s", got)
	}
	// A cause closed before: missing last_seen keeps the row; a later event opens it; a replayed NEW after a fixed
	// close opens nothing until a later event.
	closeCause := func(issue string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemClose(q, bugsinkCause+issue) }); err != nil {
			t.Fatal(err)
		}
	}
	closeCause(burst)
	alert(burst, "NEW") // replay
	if got := state(burst); got != "none/pending" {
		t.Fatalf("replayed NEW after a close: %s", got)
	}
	answers[burst] = bugsinkIssue{Events: 100, FirstSeen: at(-time.Hour), LastSeen: at(-time.Hour)} // before the close
	pass()
	if got := state(burst); got != "none/pending" {
		t.Fatalf("event before the close: %s", got)
	}
	answers[burst] = bugsinkIssue{Events: 100, FirstSeen: at(-time.Hour)} // no last_seen, closed cause
	pass()
	if got := state(burst); got != "none/pending" {
		t.Fatalf("closed cause, missing last_seen: %s", got)
	}
	answers[burst] = bugsinkIssue{Events: 100, FirstSeen: at(-time.Hour), LastSeen: at(time.Minute)}
	pass()
	if got := state(burst); got != "open/none" {
		t.Fatalf("closed cause, later event: %s", got)
	}
	// Terminal outcomes the pass must reach whatever the rate: muted, Bugsink's own 404, an ignored title below the
	// threshold, a cause that is already open below the threshold.
	const muted, gone, ignoredLow, openLow, unmuted, newIgnored, newOpen = "0f1e2d3c-4b5a-4968-8776-000000000010",
		"0f1e2d3c-4b5a-4968-8776-000000000011", "0f1e2d3c-4b5a-4968-8776-000000000012", "0f1e2d3c-4b5a-4968-8776-000000000013",
		"0f1e2d3c-4b5a-4968-8776-000000000014", "0f1e2d3c-4b5a-4968-8776-000000000015", "0f1e2d3c-4b5a-4968-8776-000000000016"
	for _, issue := range []string{muted, gone, ignoredLow, openLow, unmuted} {
		alert(issue, "NEW")
	}
	answers[muted] = bugsinkIssue{Muted: true}
	answers[gone] = bugsinkIssue{Missing: true}
	answers[ignoredLow] = bugsinkIssue{Events: 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute), Title: "ignored-thing"}
	answers[openLow] = bugsinkIssue{Events: 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	answers[unmuted] = bugsinkIssue{Events: 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return bugsinkPendTestRaise(q, openLow)
	}); err != nil {
		t.Fatal(err)
	}
	pass()
	for issue, want := range map[string]string{muted: "none/none", gone: "none/none", ignoredLow: "none/none", openLow: "open/none", unmuted: "none/pending"} {
		if got := state(issue); got != want {
			t.Errorf("terminal %s: %s, want %s", issue, got, want)
		}
	}
	alert(unmuted, "UNMUTED")
	if got := state(unmuted); got != "open/none" {
		t.Fatalf("unmute: %s", got)
	}
	// NEW for an ignored title or an open cause holds nothing.
	if status, _ := e.callJSON(t, "POST", "/api/bugsink/alert/invented-secret",
		doc{"id": newIgnored, "project_name": "threshold-coordinator", "alert_reason": "NEW", "title": "an ignored-thing"}, nil); status != 200 {
		t.Fatal("ignored alert")
	}
	alert(unmuted, "NEW")
	if a, b := state(newIgnored), state(unmuted); a != "none/none" || b != "open/none" {
		t.Fatalf("NEW ignored/open: %s %s", a, b)
	}
	// An observation of an earlier row never deletes its replacement: a regression took the row and a replayed NEW
	// queued a new one while issue_get was in flight.
	const raced = "0f1e2d3c-4b5a-4968-8776-000000000017"
	alert(raced, "NEW")
	answers[raced] = bugsinkIssue{Resolved: true}
	during[raced] = func() {
		delete(during, raced)
		if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE bugsink_pending SET alerted_at = alerted_at + interval '1 second' WHERE issue=$1`, raced); err != nil {
			t.Error(err)
		}
	}
	pass()
	if got := state(raced); got != "none/pending" {
		t.Fatalf("replaced row: %s", got)
	}
	// A title that matches errors.ignore by the time the pass reads it is dropped, not opened.
	alert(ignored, "NEW")
	answers[ignored] = bugsinkIssue{Events: 100, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute), Title: "an ignored-thing"}
	pass()
	if got := state(ignored); got != "none/none" {
		t.Fatalf("ignored title: %s", got)
	}
}

// Requirement: fleet-error-tracking.md, Alerts become problems: the shared decoder never rejects an answer because
// first_seen or digested_event_count is malformed; the last_seen observation survives and no rate is read.
func TestBugsinkIssueStateMalformedThreshold(t *testing.T) {
	// An invalid last_seen on an issue neither resolved nor muted is an error (the row stays); a resolved one is closed.
	if _, err := issueState(contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":false,"last_seen":"x"}`)}, "x"); err == nil {
		t.Error("invalid last_seen accepted")
	}
	if is, err := issueState(contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":true,"last_seen":"x"}`)}, "x"); err != nil || !is.closed() {
		t.Errorf("resolved: %+v %v", is, err)
	}
	if is, err := issueState(contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":false,"is_muted":true,"last_seen":123}`)}, "x"); err != nil || !is.closed() {
		t.Errorf("muted, numeric last_seen: %+v %v", is, err)
	}
	if _, err := issueState(contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":false,"last_seen":123}`)}, "x"); err == nil {
		t.Error("numeric last_seen accepted")
	}
	for _, body := range []string{
		`{"is_resolved":false,"last_seen":"2026-12-10T00:00:00Z","first_seen":5,"digested_event_count":"many"}`,
		`{"is_resolved":false,"last_seen":"2026-12-10T00:00:00Z","first_seen":"not a time","digested_event_count":9}`,
		`{"is_resolved":false,"last_seen":"2026-12-10T00:00:00Z","first_seen":"2026-12-09T00:00:00Z","digested_event_count":{}}`,
	} {
		is, err := issueState(contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(body)}, "x")
		if err != nil || is.LastSeen == nil {
			t.Fatalf("%s: %+v %v", body, is, err)
		}
		if is.perDay(time.Now()) != 0 {
			t.Errorf("%s: a rate from malformed fields", body)
		}
	}
}

// bugsinkPendTestRaise opens the cause's problem as a pass elsewhere (the reopen step) would.
func bugsinkPendTestRaise(q *Request, issue string) error {
	_, err := bugsinkProblem(q, issue, "threshold-coordinator", "NEW", "x")
	return err
}
