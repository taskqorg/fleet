package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: one trigger pass wakes the owner bot on several problems at once, in one batch conversation, whatever
// their order. Risk: HAL0's pass over its 48 unstarted problems failed every 15 s with "advisory lock order violation:
// cannot acquire session:<b> after session:<a>" and the watchdog raised HAL0 down (prod, 2026-11-26).
func TestTriggerWakesOwnerOnManyProblems(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var saved struct {
		Bot struct {
			Id string `json:"id"`
		} `json:"bot"`
	}
	const bot = "11111111-2222-4333-8444-555555555555"
	e.opInto(t, "bot_settings_save", map[string]any{"botId": bot, "projectId": "specq", "baseRevision": 0,
		"settings": map[string]any{"name": "HAL0", "purpose": "ops", "profileId": "pm", "instructions": "x", "soul": "y",
			"duty": map[string]any{"problems": map[string]any{"system": true, "projects": []string{"specq"}}}}}, h, &saved)
	var trig map[string]any
	e.opInto(t, "trigger_save", map[string]any{"id": "22222222-3333-4444-8555-666666666666", "baseRevision": 0, "botId": bot, "presetId": "needs-you"}, h, &trig)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for i := range 6 {
			if err := problemRaise(q, "direct", Problem{Cause: "problem:test:" + string(rune('a'+i)), Text: "Something failed."}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := triggerPass(e.ctx, e.app, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("trigger pass: %v", err)
	}
	// One batch, one conversation: the six problems are one message in the bot's problems conversation.
	var n, woken int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM session WHERE bot_id = $1 AND subject = 'problems'", bot).Scan(&n); err != nil || n != 1 {
		t.Fatalf("problems conversations %d, want 1 (%v)", n, err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ps, err := q.db().ProblemsList(q.ctx(), db.ProblemsListParams{State: ptr("open"), Lim: 100})
		for _, p := range ps {
			if p.WokenAt != nil {
				woken++
				if p.QuietWakes != 1 {
					t.Errorf("first wake counted %d times for %s", p.QuietWakes, p.ID)
				}
			}
		}
		return err
	}); err != nil || woken != 6 {
		t.Fatalf("woken problems %d, want 6 (%v)", woken, err)
	}
	var msgs int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message m JOIN session s ON s.id = m.session_id WHERE s.bot_id = $1 AND s.subject = 'problems'", bot).Scan(&msgs); err != nil {
		t.Fatal(err)
	}
	// Idempotent: a pass with nothing new for the bot sends nothing more.
	if err := triggerPass(e.ctx, e.app, time.Now().Add(90*time.Second)); err != nil {
		t.Fatalf("repeat pass: %v", err)
	}
	var again int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM message m JOIN session s ON s.id = m.session_id WHERE s.bot_id = $1 AND s.subject = 'problems'", bot).Scan(&again); err != nil || again != msgs {
		t.Fatalf("a pass with no news sent %d messages, had %d (%v)", again, msgs, err)
	}

	// T-FLT-223. An owner-authored update is quiet, including when its row is reconsidered
	// on the next pass. A different row must still receive its reopen wake.
	const quietCause, reopenedCause, externalCause = "problem:test:f", "problem:test:e", "problem:test:d"
	ctx := e.ctx
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	problem := func(cause string) (p db.Problem) {
		t.Helper()
		if err := e.app.store.Read(ctx, nil, func(q *Request) error {
			var err error
			p, err = q.db().ProblemOpenGet(ctx, cause)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var run string
	if err := e.ownerStore.pool.QueryRow(ctx, "SELECT m.execution_id FROM message m JOIN session s ON s.id=m.session_id WHERE s.bot_id=$1 AND s.subject='problems'", bot).Scan(&run); err != nil {
		t.Fatal(err)
	}
	update := func(cause, phase, actor string) {
		t.Helper()
		id := problem(cause).ID
		write(func(q *Request) error {
			if actor != "" {
				q.agent = "execution:" + actor
			} else {
				q.person = q.peopleSnapshot().person(testOwnerEmail)
			}
			_, err := problemUpdateOp(q, &contract.ProblemUpdateRequest{Id: id, Phase: ptr(contract.ProblemSetPhase(phase))})
			return err
		})
	}
	next := time.Now().Add(90 * time.Second)
	pass := func() {
		t.Helper()
		next = next.Add(30 * time.Second)
		if err := triggerPass(ctx, e.app, next); err != nil {
			t.Fatal(err)
		}
	}
	readBatches := func(want int) (latest, liveRun string) {
		t.Helper()
		rows, err := e.ownerStore.pool.Query(ctx, "SELECT m.text, m.execution_id FROM message m JOIN session s ON s.id=m.session_id WHERE s.bot_id=$1 AND s.subject='problems' ORDER BY m.seq DESC", bot)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			if n == 0 {
				if err := rows.Scan(&latest, &liveRun); err != nil {
					t.Fatal(err)
				}
			}
			n++
		}
		if n != want || rows.Err() != nil {
			t.Fatalf("batches %d, want %d (%v)", n, want, rows.Err())
		}
		return latest, liveRun
	}
	finish := func(id string) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(ctx, "UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
	}
	quiet, reopened, external := problem(quietCause), problem(reopenedCause), problem(externalCause)
	update(quietCause, "working", run)
	finish(run)
	pass()
	readBatches(1)
	unchanged := problem(quietCause)
	if unchanged.QuietWakes != 0 || !unchanged.WokenAt.Equal(*quiet.WokenAt) {
		t.Fatalf("owner update changed wake accounting: %+v", unchanged)
	}

	write(func(q *Request) error {
		if err := problemClose(q, reopenedCause); err != nil {
			return err
		}
		if err := problemRaise(q, "direct", Problem{Cause: reopenedCause, Text: "It returned"}); err != nil {
			return err
		}
		// References in problem text are not themselves batch items.
		return problemRaise(q, "direct", Problem{Cause: "problem:test:new", Text: "Related to " + problemCode(quiet.Seq)})
	})
	update(reopenedCause, "working", run)
	update(externalCause, "watching", "")
	pass()
	batch, run := readBatches(2)
	if !strings.Contains(batch, "problem back "+problemCode(reopened.Seq)) ||
		!strings.Contains(batch, "problem watching "+problemCode(external.Seq)) {
		t.Fatalf("lost a reopen or external update: %s", batch)
	}
	if got := problem(quietCause); got.QuietWakes != 0 || !got.WokenAt.Equal(*quiet.WokenAt) {
		t.Fatalf("reference to the owner's problem changed its accounting: %+v", got)
	}
	if got := problem(reopenedCause); got.QuietWakes != 1 || got.WokenAt == nil {
		t.Fatalf("reopened problem counted the wrong number of wakes: %+v", got)
	}

	// The problems conversation is busy. Retain the new item while the owner
	// changes its phase, then send exactly one batch when the turn ends.
	const busyCause = "problem:test:busy"
	if _, err := e.ownerStore.pool.Exec(ctx, "UPDATE problem SET quiet_wakes=2 WHERE id=$1", external.ID); err != nil {
		t.Fatal(err)
	}
	write(func(q *Request) error {
		if err := problemClose(q, externalCause); err != nil {
			return err
		}
		if err := problemRaise(q, "direct", Problem{Cause: externalCause, Text: "Another recurrence"}); err != nil {
			return err
		}
		return problemRaise(q, "direct", Problem{Cause: busyCause, Text: "Keep the first wake"})
	})
	update(busyCause, "working", run)
	pass()
	readBatches(2)
	busy := problem(busyCause)
	if busy.WokenAt != nil || busy.QuietWakes != 0 {
		t.Fatalf("busy batch was accounted before delivery: %+v", busy)
	}
	if got := problem(externalCause); got.QuietWakes != 2 || got.Phase == "stuck" {
		t.Fatalf("stuck accounting changed before delivery: %+v", got)
	}
	var queued int
	if err := e.ownerStore.pool.QueryRow(ctx, "SELECT count(*) FROM queued_message m JOIN session s ON s.id=m.session_id WHERE s.bot_id=$1 AND s.subject='problems' AND m.state='queued'", bot).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("busy conversation had %d queued batches (%v)", queued, err)
	}
	finish(run)
	pass()
	batch, run = readBatches(3)
	if !strings.Contains(batch, "new problem "+problemCode(busy.Seq)) || !strings.Contains(batch, "phase working") {
		t.Fatalf("the first wake lost the current phase: %s", batch)
	}
	if got := problem(externalCause); got.QuietWakes != 3 || got.Phase != "stuck" {
		t.Fatalf("third delivered wake did not mark the problem stuck: %+v", got)
	}
	finish(run)
	pass()
	readBatches(3)

	// A focus watch the bot's agent starts in one of those conversations (pm-watch) sees only the tasks it works: a
	// change of another task of the project wakes nobody there.
	var sid string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM session WHERE bot_id = $1 AND subject = 'problems' LIMIT 1", bot).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "trigger_save", map[string]any{"id": "33333333-4444-4555-8666-777777777777", "baseRevision": 0, "sessionId": sid, "presetId": "focus-changes"}, h, &trig)
	if _, err := e.ownerStore.pool.Exec(e.ctx, "SET fleet.project_ids = '*'; INSERT INTO task(id, title, project_id) VALUES ('t-other', 'other work', 'specq'); UPDATE task SET state = 'in_progress' WHERE id = 't-other'"); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := q.db().TriggerGet(q.ctx(), "33333333-4444-4555-8666-777777777777")
		if err != nil {
			return err
		}
		row.ChangeCursor = 0
		target, err := triggerTargetOfRow(q, row)
		if err != nil {
			return err
		}
		parts, _, _, err := triggerChanges(q, row, target, time.Now())
		for _, p := range parts {
			if strings.Contains(p.Text, "t-other") || strings.Contains(p.Text, "other work") {
				t.Errorf("a problem conversation sees another task: %+v", p)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
