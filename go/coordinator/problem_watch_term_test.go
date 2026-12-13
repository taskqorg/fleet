package main

import (
	"context"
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
	lifecycleSQL(t, e, `UPDATE problem SET phase='watching', phase_at=now()-interval '7 days 1 hour', seen_at=now()-interval '8 days', watch_noisy_at=NULL WHERE id=$1`, id)
	answer = bugsinkIssue{LastSeen: at(-8 * day)}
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
			"errors": doc{"bugsink": []string{"threshold-coordinator"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Bugsink threshold fixture."}},
	}}, e.ownerHeaders(), &created)
	answers := map[string]bugsinkIssue{}
	keyed, read := bugsinkKeyed, bugsinkIssueRead
	t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
	bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
	bugsinkIssueRead = func(_ context.Context, _ *App, _, issue string) (bugsinkIssue, error) {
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
}
