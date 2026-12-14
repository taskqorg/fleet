package main

import (
	"context"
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
		!strings.Contains(note, "168h0m0s") || !strings.Contains(note, lastEvent.UTC().Format(time.RFC3339)) {
		t.Fatalf("quiet watch: state=%s reason=%s note=%q", state, reason, note)
	}
	if state, phase, _, _, wake, marked := read(noisy); state != "open" || phase != "working" || wake != "watch-expired" || !marked {
		t.Fatalf("noisy watch: state=%s phase=%s wake=%s marked=%v", state, phase, wake, marked)
	}
	if state, phase, _, _, _, marked := read(young); state != "open" || phase != "watching" || marked {
		t.Fatalf("watch inside its term: state=%s phase=%s marked=%v", state, phase, marked)
	}

	// The noisy wake is durable and once: a second watchdog pass changes nothing.
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	var wakes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE id=$1 AND wake_reason='watch-expired' AND phase='working'`, noisy).Scan(&wakes); err != nil || wakes != 1 {
		t.Fatalf("noisy wake: %d (%v)", wakes, err)
	}

	// The noisy Problem does not sit in watching again without an open fix task.
	h := e.ownerHeaders()
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": noisy, "phase": "watching"}, h); status != 409 {
		t.Fatalf("watching without a fix task: status=%d (%v)", status, body)
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": noisy, "phase": "snoozed"}, h); status != 409 {
		t.Fatalf("snoozing a noisy Problem without a fix task: status=%d (%v)", status, body)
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

// Requirement: fleet-system-management.md, Watching: the term and the seven-day recent-event floor are separate. A
// shorter term does not close a Problem with an event in the last seven days; an event inside a shorter term still
// ends it noisy. Risk: a one-hour term closes a Problem that failed two hours ago.
func TestProblemWatchShortTerm(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	t.Setenv("FLEET_PROBLEMS_WATCH_TTL_MS", "3600000")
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
	watch := func(id, entered, seen string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-$2::interval, seen_at=now()-$3::interval WHERE id=$1`, id, entered, seen)
	}
	old, inside, floor, young := raise("problem:test:short-old"), raise("problem:test:short-inside"), raise("problem:test:short-floor"), raise("problem:test:short-young")
	watch(old, "3 hours", "8 days")
	watch(inside, "3 hours", "30 minutes")
	watch(floor, "3 hours", "2 days")
	watch(young, "30 minutes", "8 days")
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	got := func(id string) string {
		var sp string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state||'/'||phase FROM problem WHERE id=$1`, id).Scan(&sp); err != nil {
			t.Fatal(err)
		}
		return sp
	}
	for id, want := range map[string]string{old: "closed/watching", inside: "open/working", floor: "open/watching", young: "open/watching"} {
		if g := got(id); g != want {
			t.Errorf("short term %s: %s, want %s", id, g, want)
		}
	}
	// The floor passes: the same Problem now closes.
	lifecycleSQL(t, e, `UPDATE problem SET seen_at=now()-interval '8 days' WHERE id=$1`, floor)
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	if g := got(floor); g != "closed/watching" {
		t.Errorf("after the floor: %s", g)
	}
}

// Requirement: fleet-system-management.md, Watching: for a watch that exists at install the term starts at install.
// Risk: the 24-hour terms of existing watches end at once and close or wake them on the first pass.
func TestProblemWatchRolloutRestartsTerm(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	var id string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
		id, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:rollout", Text: "Invented"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '3 days', seen_at=now()-interval '9 days' WHERE id=$1`, id)
	raw, err := os.ReadFile("migrations/20261213T2112Z_problem_quiet_watch.sql")
	if err != nil {
		t.Fatal(err)
	}
	var upd string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "UPDATE problem SET phase_at") {
			upd = l
		}
	}
	if upd == "" {
		t.Fatal("the migration restarts no watch term")
	}
	lifecycleSQL(t, e, upd)
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	var state, phase string
	var age float64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase, extract(epoch FROM now()-phase_at) FROM problem WHERE id=$1`, id).Scan(&state, &phase, &age); err != nil {
		t.Fatal(err)
	}
	if state != "open" || phase != "watching" || age > 60 {
		t.Fatalf("existing watch after install: %s %s phase age %.0fs", state, phase, age)
	}
}

// Requirement: fleet-error-tracking.md, Alerts become problems: the bugsink-resolved pass records the issue's last
// event (valid last_seen) as seen_at and the read time; the watch term closes a quiet Bugsink problem only after a
// valid read since the term ended, in either pass order; a late-observed event keeps it open; the reopen pass
// separates a late-observed event from a recurrence and bounds both by event time. Risk: events never reach seen_at
// (P-925), or an unread issue reads quiet and closes.
func TestBugsinkProblemWatchTerm(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	issue := "0f1e2d3c-4b5a-4968-8776-bbbbbbbbbbbb"
	cause := bugsinkCause + issue
	var id string
	open := func() {
		t.Helper()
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
	}
	open()
	answer, readErr := bugsinkIssue{}, error(nil)
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) { return answer, readErr }
	at := func(d time.Duration) *time.Time { return new(time.Now().Add(d).Truncate(time.Microsecond)) }
	row := func() (state, phase, reason, note string, reopened int) {
		t.Helper()
		var r *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, phase, close_reason, text, reopened FROM problem WHERE id=$1`, id).
			Scan(&state, &phase, &r, &note, &reopened); err != nil {
			t.Fatal(err)
		}
		return state, phase, deref(r), note, reopened
	}
	resolved := func() {
		t.Helper()
		_ = bugsinkResolvedPass(e.ctx, e.app)
	}
	watchdog := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		t.Helper()
		if err := bugsinkReopenPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	day := 24 * time.Hour
	watching := func(seen string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '8 days', seen_at=now()-$2::interval, opened_at=now()-interval '9 days',
			watch_noisy_at=NULL, event_observed_at=NULL WHERE id=$1`, id, seen)
	}

	// Phase new: a dormant issue closes nothing; the problem is triaged first.
	lifecycleSQL(t, e, `UPDATE problem SET seen_at=now()-interval '9 days', opened_at=now()-interval '9 days' WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	resolved()
	reopen()
	if state, phase, _, _, _ := row(); state != "open" || phase != "new" {
		t.Fatalf("dormant issue in phase new: %s %s", state, phase)
	}

	// Pass order 1 (resolved, then watchdog) and order 2 (watchdog, resolved, watchdog): quiet closes only after a read.
	watching("9 days")
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	resolved()
	watchdog()
	if state, _, reason, _, _ := row(); state != "closed" || reason != "quiet-watch" {
		t.Fatalf("order resolved, watchdog: %s %s", state, reason)
	}
	lifecycleSQL(t, e, `UPDATE problem SET state='open', closed_at=NULL, close_reason=NULL WHERE id=$1`, id)
	watching("9 days")
	watchdog() // no valid read since the term ended: it keeps watching
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("watchdog before any read: %s %s", state, phase)
	}
	resolved()
	watchdog()
	if state, _, reason, _, _ := row(); state != "closed" || reason != "quiet-watch" {
		t.Fatalf("order watchdog, resolved, watchdog: %s %s", state, reason)
	}

	// An unreadable issue is unknown: it cannot prove quiet.
	lifecycleSQL(t, e, `UPDATE problem SET state='open', closed_at=NULL, close_reason=NULL WHERE id=$1`, id)
	watching("9 days")
	readErr = errors.New("bugsink unavailable")
	resolved()
	watchdog()
	readErr = nil
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("unreadable issue: %s %s", state, phase)
	}
	// An absent last_seen is unknown too.
	answer = bugsinkIssue{}
	resolved()
	watchdog()
	if state, phase, _, _, _ := row(); state != "open" || phase != "watching" {
		t.Fatalf("issue without last_seen: %s %s", state, phase)
	}

	// Late event capture: recorded seen_at is old, the read shows an event inside the floor: the term ends noisy.
	answer = bugsinkIssue{LastSeen: at(-time.Hour)}
	resolved()
	watchdog()
	if state, phase, _, _, _ := row(); state != "open" || phase != "working" {
		t.Fatalf("late-observed event before the close: %s %s", state, phase)
	}

	// Reopen: a recurrence after the close, a late-observed event before it, and the event-time window.
	for _, c := range []struct {
		name         string
		closedAgo    string
		lastSeen     time.Duration
		want, wantTx string
	}{
		{"recurrence", "1 hour", -time.Minute, "open", "after the close"},
		{"late event", "1 hour", -3 * day, "open", "before the close"},
		{"quiet issue", "1 hour", -8 * day, "closed", ""},
		{"event after the window", "10 days", -day, "closed", ""},
		{"poll after the cutoff, event inside the window", "10 days", -4 * day, "open", "after the close"},
	} {
		lifecycleSQL(t, e, `UPDATE problem SET state='closed', phase='watching', close_reason='quiet-watch', closed_at=now()-$2::interval, reopened=0 WHERE id=$1`, id, c.closedAgo)
		answer = bugsinkIssue{LastSeen: at(c.lastSeen)}
		reopen()
		reopen()
		state, _, _, text, reopened := row()
		if state != c.want || (state == "open" && (reopened != 1 || !strings.Contains(text, c.wantTx))) {
			t.Errorf("%s: %s reopened=%d text=%q", c.name, state, reopened, text)
		}
	}

	// Phase working: dormancy still closes it as cleared.
	lifecycleSQL(t, e, `UPDATE problem SET state='open', closed_at=NULL, close_reason=NULL, phase='working', phase_at=now() WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
	resolved()
	if state, _, reason, _, _ := row(); state != "closed" || reason != "cleared" {
		t.Fatalf("dormant issue in phase working: %s %s", state, reason)
	}
}

// Requirement: fleet-error-tracking.md, Alerts become problems: a NEW alert makes no read and opens no problem; the
// pending pass opens it only on valid evidence of at least bugsinkOpenPerDay events a day; unknown evidence, an
// unreadable issue and an unmapped project wait; a repeated NEW makes no second hold, read or problem, also across the
// reopen boundary; REGRESSED and UNMUTED open at once. Risk: every one-event issue becomes an open Problem (55 of 207
// unresolved fleet-* issues had at most three events on 2026-12-13).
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
			"errors": doc{"bugsink": []string{"threshold-coordinator"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Bugsink threshold fixture."}},
	}}, e.ownerHeaders(), &created)
	answers := map[string]bugsinkIssue{}
	reads := map[string]int{}
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	bugsinkIssueRead = func(_ context.Context, _ *App, _, issue string) (bugsinkIssue, error) {
		reads[issue]++
		is, ok := answers[issue]
		if !ok {
			return bugsinkIssue{}, errors.New("bugsink unavailable")
		}
		return is, nil
	}
	project := "threshold-coordinator"
	alert := func(issue, reason string) {
		t.Helper()
		if status, body := e.callJSON(t, "POST", "/api/bugsink/alert/invented-secret",
			doc{"id": issue, "project_name": project, "alert_reason": reason, "title": "Invented error"}, nil); status != 200 {
			t.Fatalf("alert %s: status=%d (%v)", reason, status, body)
		}
	}
	state := func(issue string) string {
		t.Helper()
		var open, total, pending int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM problem WHERE cause=$1), (SELECT count(*) FROM bugsink_pending WHERE issue=$2)`, bugsinkCause+issue, issue).Scan(&open, &total, &pending); err != nil {
			t.Fatal(err)
		}
		if total > 1 {
			t.Fatalf("issue %s has %d problems", issue, total)
		}
		return map[bool]string{true: "open", false: "none"}[open > 0] + "/" + map[bool]string{true: "pending", false: "none"}[pending > 0]
	}
	pass := func() {
		t.Helper()
		_ = bugsinkPendingPass(e.ctx, e.app)
	}
	at := func(d time.Duration) *time.Time { return new(time.Now().Add(d)) }
	day := 24 * time.Hour
	const rare, burst, slow, resolved, quiet, back, unknown, unread = "0f1e2d3c-4b5a-4968-8776-000000000001", "0f1e2d3c-4b5a-4968-8776-000000000002",
		"0f1e2d3c-4b5a-4968-8776-000000000003", "0f1e2d3c-4b5a-4968-8776-000000000004", "0f1e2d3c-4b5a-4968-8776-000000000005",
		"0f1e2d3c-4b5a-4968-8776-000000000006", "0f1e2d3c-4b5a-4968-8776-000000000007", "0f1e2d3c-4b5a-4968-8776-000000000008"
	for _, issue := range []string{rare, burst, slow, resolved, quiet, unknown, unread} {
		alert(issue, "NEW")
		alert(issue, "NEW") // a retried delivery
		if got := state(issue); got != "none/pending" || reads[issue] != 0 {
			t.Fatalf("new alert %s: %s, %d reads", issue, got, reads[issue])
		}
	}
	answers[rare] = bugsinkIssue{Events: bugsinkOpenPerDay - 1, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	answers[burst] = bugsinkIssue{Events: bugsinkOpenPerDay, FirstSeen: at(-time.Hour), LastSeen: at(-time.Minute)}
	answers[slow] = bugsinkIssue{Events: 4*bugsinkOpenPerDay - 1, FirstSeen: at(-4 * day), LastSeen: at(-time.Minute)}
	answers[resolved] = bugsinkIssue{Resolved: true, Events: 100}
	answers[quiet] = bugsinkIssue{Events: 100, FirstSeen: at(-9 * day), LastSeen: at(-8 * day)}
	answers[unknown] = bugsinkIssue{Events: 0, LastSeen: at(-time.Minute)} // no first_seen, no count: no valid evidence
	// unread has no answer: the read fails.
	pass()
	for issue, want := range map[string]string{rare: "none/pending", burst: "open/none", slow: "none/pending", resolved: "none/none", quiet: "none/none",
		unknown: "none/pending", unread: "none/pending"} {
		if got := state(issue); got != want {
			t.Errorf("after the pass %s: %s, want %s", issue, got, want)
		}
	}
	// A retry makes one read per pending issue: the waiting ones are read again, the dropped ones never.
	before := reads[rare]
	pass()
	if reads[rare] != before+1 || reads[burst] != 1 || reads[resolved] != 1 {
		t.Errorf("reads after a second pass: rare %d (was %d), burst %d, resolved %d", reads[rare], before, reads[burst], reads[resolved])
	}
	// The problem carries the issue's own last event, not the poll time (the event clock of the watch term).
	var seenAgo float64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT extract(epoch FROM now()-seen_at) FROM problem WHERE cause=$1 AND state='open'`, bugsinkCause+burst).Scan(&seenAgo); err != nil || seenAgo < 50 {
		t.Fatalf("opened problem seen_at is %.0fs old, want the issue's last event (about 60s): %v", seenAgo, err)
	}
	// The slow issue passes the threshold later; the unreadable one is readable later; a regression never waits.
	answers[slow] = bugsinkIssue{Events: 4 * bugsinkOpenPerDay, FirstSeen: at(-4*day + time.Hour), LastSeen: at(-time.Minute)}
	answers[unread] = bugsinkIssue{Events: 3 * bugsinkOpenPerDay, FirstSeen: at(-day), LastSeen: at(-time.Minute)}
	pass()
	if a, b := state(slow), state(unread); a != "open/none" || b != "open/none" {
		t.Fatalf("slow and unread issues at the threshold: %s %s", a, b)
	}
	alert(rare, "REGRESSED")
	alert(back, "REGRESSED")
	if a, b := state(rare), state(back); a != "open/none" || b != "open/none" {
		t.Fatalf("regressions: %s %s", a, b)
	}
	alert(unknown, "UNMUTED")
	if got := state(unknown); got != "open/none" {
		t.Fatalf("unmute: %s", got)
	}

	// A REGRESSED alert inside the window of a quiet-watch close is the same occurrence: the row reopens, none is added.
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', phase='watching', close_reason='quiet-watch', closed_at=now()-interval '3 days' WHERE cause=$1`, bugsinkCause+burst)
	alert(burst, "REGRESSED")
	var rows, reopened int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), max(reopened) FROM problem WHERE cause=$1`, bugsinkCause+burst).Scan(&rows, &reopened); err != nil || rows != 1 || reopened != 1 {
		t.Fatalf("regression after a quiet-watch close: %d rows, reopened=%d (%v)", rows, reopened, err)
	}

	// A repeated NEW across the reopen boundary: the closed quiet-watch row is the reopen pass's, so the alert holds
	// nothing, reads nothing and opens nothing; once the row leaves the window the alert holds the issue again.
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', phase='watching', close_reason='quiet-watch', closed_at=now()-interval '2 days' WHERE cause=$1`, bugsinkCause+burst)
	n := reads[burst]
	alert(burst, "NEW")
	if got := state(burst); got != "none/none" || reads[burst] != n {
		t.Fatalf("NEW inside the reopen window: %s, %d reads (was %d)", got, reads[burst], n)
	}
	lifecycleSQL(t, e, `UPDATE problem SET closed_at=now()-interval '20 days' WHERE cause=$1`, bugsinkCause+burst)
	alert(burst, "NEW")
	if got := state(burst); got != "none/pending" {
		t.Fatalf("NEW after the reopen window: %s", got)
	}
}
