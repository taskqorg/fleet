package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: fleet-error-tracking.md, Alerts become problems: the bugsink-reopen pass reopens a problem closed as
// fixed, or as a duplicate of a closed problem, while Bugsink reports its issue unresolved with an event after the
// close, once per close; a muted, resolved, missing or quiet issue reopens nothing, and a reopen keeps its owner,
// paused or not. Risk: Bugsink alerts only after a resolve or a mute, so an issue closed in Fleet but never resolved
// in Bugsink fails unseen (P-1678, FLEET-COORDINATOR-59).
func TestBugsinkPassReopensUnresolvedIssue(t *testing.T) {
	type fixture struct {
		e       *testCoordEnv
		issue   string
		cause   string
		id      string
		closed  time.Time
		answer  *bugsinkIssue
		ownerOf func() (string, string, int)
	}
	setup := func(t *testing.T, reason string) *fixture {
		t.Helper()
		e := openTestCoordinator(t, false)
		f := &fixture{e: e, issue: "0f1e2d3c-4b5a-4968-8776-aaaaaaaaaaaa"}
		f.cause = bugsinkCause + f.issue
		lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('invented-duty','hello-world',$1,1)`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
			VALUES ('invented-duty',1,'invented-duty','Duty','pm','','','{"problems":{"system":true}}'::jsonb)`)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if _, err := bugsinkProblem(q, f.issue, "fleet-coordinator", "NEW", "Invented error"); err != nil {
				return err
			}
			p, err := q.db().ProblemOpenGet(q.ctx(), f.cause)
			if err != nil {
				return err
			}
			f.id = p.ID
			if reason == "" {
				return nil // the subtest closes it
			}
			return problemsCloseIDs(q, []string{p.ID}, reason)
		}); err != nil {
			t.Fatal(err)
		}
		if reason != "" {
			f.closed = time.Now().Add(-time.Hour).Truncate(time.Microsecond)
			lifecycleSQL(t, e, `UPDATE problem SET closed_at=$2 WHERE id=$1`, f.id, f.closed)
		}
		f.ownerOf = func() (string, string, int) {
			t.Helper()
			var state, text string
			var owner *string
			var reopened int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, text, owner_bot_id, reopened FROM problem WHERE id=$1`, f.id).Scan(&state, &text, &owner, &reopened); err != nil {
				t.Fatal(err)
			}
			return state + "|" + deref(owner), text, reopened
		}
		keyed, read := bugsinkKeyed, bugsinkIssueRead
		t.Cleanup(func() { bugsinkKeyed, bugsinkIssueRead = keyed, read })
		bugsinkKeyed = func(context.Context, *App) (bool, error) { return true, nil }
		bugsinkIssueRead = func(_ context.Context, _ *App, _, issue string) (bugsinkIssue, error) {
			if issue != f.issue {
				t.Fatalf("read issue %s", issue)
			}
			return *f.answer, nil
		}
		return f
	}
	pass := func(t *testing.T, f *fixture) {
		t.Helper()
		if err := bugsinkResolvedPass(f.e.ctx, f.e.app); err != nil {
			t.Fatal(err)
		}
		if err := bugsinkReopenPass(f.e.ctx, f.e.app); err != nil {
			t.Fatal(err)
		}
	}
	at := func(d time.Duration) *time.Time { return new(time.Now().Add(d)) }

	t.Run("reopens once per close", func(t *testing.T) {
		f := setup(t, "fixed")
		f.answer = &bugsinkIssue{LastSeen: at(-time.Minute)}
		pass(t, f)
		state, text, reopened := f.ownerOf()
		if state != "open|invented-duty" || reopened != 1 || !strings.Contains(text, "closed here as fixed") || !strings.Contains(text, "still unresolved") {
			t.Fatalf("after pass: %s %q reopened=%d", state, text, reopened)
		}
		// Held again: a recent event keeps it open, and a second pass counts nothing more.
		pass(t, f)
		if state, _, reopened := f.ownerOf(); state != "open|invented-duty" || reopened != 1 {
			t.Fatalf("second pass: %s reopened=%d", state, reopened)
		}
		// Closed again after that event: the same event never reopens it twice.
		if err := f.e.appStore.Write(f.e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return problemsCloseIDs(q, []string{f.id}, "fixed")
		}); err != nil {
			t.Fatal(err)
		}
		pass(t, f)
		if state, _, reopened := f.ownerOf(); state != "closed|invented-duty" || reopened != 1 {
			t.Fatalf("same event after second close: %s reopened=%d", state, reopened)
		}
	})

	// A watch that closed quiet reopens on the issue's next event, as a fixed close does.
	t.Run("quiet watch reopens on a later event", func(t *testing.T) {
		f := setup(t, "quiet-watch")
		f.answer = &bugsinkIssue{LastSeen: at(-time.Minute)}
		pass(t, f)
		if state, text, reopened := f.ownerOf(); state != "open|invented-duty" || reopened != 1 || !strings.Contains(text, "closed here as quiet-watch") {
			t.Fatalf("quiet watch: %s %q reopened=%d", state, text, reopened)
		}
	})

	// duplicate closes f's problem as a duplicate of an invented canonical problem in state canonical.
	duplicate := func(t *testing.T, f *fixture, canonical string) {
		t.Helper()
		var seq int64
		if err := f.e.ownerStore.pool.QueryRow(f.e.ctx, `INSERT INTO problem (id,cause,source,text,state,closed_at,close_reason)
			VALUES ($1,'problem:invented-canonical','direct','Invented canonical',$2,CASE WHEN $2='closed' THEN now() END,
			CASE WHEN $2='closed' THEN 'fixed' END) RETURNING seq`, newID(), canonical).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, f.e, `UPDATE problem SET note=$2 WHERE id=$1`, f.id, "Duplicate of "+problemCode(seq))
	}

	t.Run("duplicate of a closed problem reopens", func(t *testing.T) {
		f := setup(t, "duplicate")
		duplicate(t, f, "closed")
		f.answer = &bugsinkIssue{LastSeen: at(-time.Minute)}
		pass(t, f)
		if state, text, _ := f.ownerOf(); state != "open|invented-duty" || !strings.Contains(text, "as duplicate") {
			t.Fatalf("duplicate: %s %q", state, text)
		}
	})

	t.Run("duplicate of an open problem stays closed", func(t *testing.T) {
		f := setup(t, "duplicate")
		duplicate(t, f, "open")
		f.answer = &bugsinkIssue{LastSeen: at(-time.Minute)}
		pass(t, f)
		if state, _, reopened := f.ownerOf(); state != "closed|invented-duty" || reopened != 0 {
			t.Fatalf("duplicate of an open problem: %s reopened=%d", state, reopened)
		}
	})

	// The duplicate rule reads the note problem_update writes; closing through the op ties it to problemCode and that
	// note, so a change to either fails here instead of silently ending duplicate reopens.
	t.Run("duplicate closed through problem_update reopens", func(t *testing.T) {
		f := setup(t, "")
		h := f.e.ownerHeaders()
		if err := f.e.appStore.Write(f.e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return problemRaise(q, "direct", Problem{Cause: "problem:invented-canonical", Text: "Invented canonical"})
		}); err != nil {
			t.Fatal(err)
		}
		var canonical contract.ProblemGetReply
		f.e.opInto(t, "problem_get", doc{"cause": "problem:invented-canonical"}, h, &canonical)
		var out contract.ProblemUpdateReply
		f.e.opInto(t, "problem_update", doc{"id": canonical.Problem.Id, "close": "fixed"}, h, &out)
		f.e.opInto(t, "problem_update", doc{"id": f.id, "close": "duplicate", "duplicateOf": canonical.Problem.Code}, h, &out)
		if deref(out.Problem.CloseReason) != "duplicate" {
			t.Fatalf("close: %+v", out.Problem)
		}
		f.answer = &bugsinkIssue{LastSeen: at(time.Minute)} // an event after the op's close
		pass(t, f)
		if state, text, reopened := f.ownerOf(); state != "open|invented-duty" || reopened != 1 || !strings.Contains(text, "as duplicate") {
			t.Fatalf("duplicate via problem_update: %s %q reopened=%d", state, text, reopened)
		}
	})

	t.Run("paused owner is kept", func(t *testing.T) {
		f := setup(t, "fixed")
		lifecycleSQL(t, f.e, `UPDATE bot SET paused=true WHERE id='invented-duty'`)
		f.answer = &bugsinkIssue{LastSeen: at(-time.Minute)}
		pass(t, f)
		if state, _, _ := f.ownerOf(); state != "open|invented-duty" {
			t.Fatalf("paused owner: %s", state)
		}
	})

	for name, c := range map[string]struct {
		reason string
		answer bugsinkIssue
	}{
		"muted":                       {"fixed", bugsinkIssue{Muted: true}},
		"resolved":                    {"fixed", bugsinkIssue{Resolved: true}},
		"missing":                     {"fixed", bugsinkIssue{Missing: true}},
		"no event after":              {"fixed", bugsinkIssue{LastSeen: at(-2 * time.Hour)}},
		"no last_seen":                {"fixed", bugsinkIssue{}},
		"cleared by Bugsink":          {"cleared", bugsinkIssue{LastSeen: at(-time.Minute)}},
		"quiet watch, no event after": {"quiet-watch", bugsinkIssue{LastSeen: at(-2 * time.Hour)}},
	} {
		t.Run("stays closed: "+name, func(t *testing.T) {
			f := setup(t, c.reason)
			f.answer = &c.answer
			pass(t, f)
			if state, _, reopened := f.ownerOf(); state != "closed|invented-duty" || reopened != 0 {
				t.Fatalf("%s: %s reopened=%d", name, state, reopened)
			}
		})
	}
}

// An event within the reopen window of the close reopens the row; one past it is a new occurrence.
func TestBugsinkFailsWithinReopenWindow(t *testing.T) {
	closed := time.Now().Add(-7*24*time.Hour - 10*time.Minute)
	for name, c := range map[string]struct {
		last time.Time
		want bool
	}{
		"inside":      {closed.Add(6 * 24 * time.Hour), true},
		"at 7 days":   {closed.Add(bugsinkQuiet), true},
		"past 7 days": {closed.Add(bugsinkQuiet + 10*time.Minute), false},
		"before":      {closed.Add(-time.Minute), false},
	} {
		is := bugsinkIssue{LastSeen: &c.last}
		if got := is.failsWithin(closed, bugsinkQuiet); got != c.want {
			t.Fatalf("%s: %v", name, got)
		}
	}
}
