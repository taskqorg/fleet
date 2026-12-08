package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner
// Each cause has one open Problem. A repeat counts, a cleared cause closes, and a cause back within a day reopens
// its row, and the bot whose duty names the problem owns it. Risk: anomalies reach Needs you as investigate/dismiss
// questions nobody answers (34 on prod, 2026-11-26), or a returning cause loses its owner's work.
func TestProblemLifecycle(t *testing.T) {
	sockDir, port, _ := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	cloneTestDB(t, name)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, fmt.Sprintf("postgresql://fleet@/%s?host=%s&port=%d", name, sockDir, port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, sql := range []string{
		"SET LOCAL fleet.project_ids = '*'",
		`INSERT INTO bot(id, project_id, director, revision, memory_revision, paused, avatar_glow) VALUES ('hal', 'fleet', 'owner@x', 1, 0, false, '')`,
		`INSERT INTO bot_revision(bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, created_at, duty)
		 VALUES ('hal', 1, 'HAL0', '', 'pm', '', '', '', '', false, now(), '{"problems":{"system":true,"projects":["fleet"]}}')`,
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	q := &Request{tx: tx, peopleView: &peopleSnapshot{}}
	get := func(cause string) db.Problem {
		t.Helper()
		p, err := q.db().ProblemOpenGet(ctx, cause)
		if err != nil {
			t.Fatalf("open problem %s: %v", cause, err)
		}
		return p
	}

	id, err := problemRaiseID(q, "direct", Problem{Cause: "problem:bugsink:1", Text: "A new error"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := problemRaiseID(q, "direct", Problem{Cause: "problem:bugsink:1", Text: "A new error"}); err != nil {
		t.Fatal(err)
	}
	p := get("problem:bugsink:1")
	if p.ID != id || p.Count != 2 || p.OwnerBotID == nil || *p.OwnerBotID != "hal" || p.Phase != "new" {
		t.Fatalf("raised twice: %+v", p)
	}
	var questions int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM question").Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("a problem asked %d questions (%v)", questions, err)
	}

	if err := q.db().ProblemUpdate(ctx, db.ProblemUpdateParams{ID: id, Phase: ptr("working"), Work: ptr("T-FLT-9")}); err != nil {
		t.Fatal(err)
	}
	if err := problemClose(q, "problem:bugsink:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.db().ProblemOpenGet(ctx, "problem:bugsink:1"); err == nil {
		t.Fatal("closed problem still open")
	}
	again, err := problemRaiseID(q, "direct", Problem{Cause: "problem:bugsink:1", Text: "It regressed"})
	if err != nil {
		t.Fatal(err)
	}
	p = get("problem:bugsink:1")
	if again != id || p.Reopened != 1 || p.Work != "T-FLT-9" || p.Phase != "new" || p.Text != "It regressed" {
		t.Fatalf("reopened: %+v", p)
	}

	// A sync source: a cause absent for problemCleanRuns passes closes.
	sync := []Problem{{Cause: "problem:delivery:ui:p50", Text: "Delivery got slower", ProjectID: "fleet"}}
	if err := problemsSync(q, "delivery", sync); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < problemCleanRuns; i++ {
		if err := problemsSync(q, "delivery", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.db().ProblemOpenGet(ctx, "problem:delivery:ui:p50"); err == nil {
		t.Fatal("a cause absent for the clean runs stayed open")
	}

	// A set source: an absent cause closes at once.
	if err := problemsSet(q, "", "^host:", []Problem{{Cause: "host:windows:offline", Text: "Work is waiting"}}); err != nil {
		t.Fatal(err)
	}
	get("host:windows:offline")
	if err := problemsSet(q, "", "^host:", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := q.db().ProblemOpenGet(ctx, "host:windows:offline"); err == nil {
		t.Fatal("an absent set cause stayed open")
	}

	// The watchdog: HAL0 owns a new problem an hour old and has not run since: one problem without an owner and one
	// only-you question; a run of HAL0 closes both.
	if _, err := tx.Exec(ctx, "UPDATE problem SET opened_at = now() - interval '1 hour' WHERE cause = 'problem:bugsink:1'"); err != nil {
		t.Fatal(err)
	}
	if err := problemsWatch(q); err != nil {
		t.Fatal(err)
	}
	down := get("duty:hal:down")
	if down.OwnerBotID != nil || down.QuestionID == nil || down.Phase != "escalated" {
		t.Fatalf("duty down: %+v", down)
	}
	if err := problemsWatch(q); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM question WHERE state = 'open'").Scan(&questions); err != nil || questions != 1 {
		t.Fatalf("watchdog asked %d open questions, want 1 (%v)", questions, err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO execution(id, kind, state, bot_id, started_at) VALUES ('hal-run', 'agent_run', 'running', 'hal', now())"); err != nil {
		t.Fatal(err)
	}
	if err := problemsWatch(q); err != nil {
		t.Fatal(err)
	}
	if _, err := q.db().ProblemOpenGet(ctx, "duty:hal:down"); err == nil {
		t.Fatal("duty down stayed open after the bot ran")
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM question WHERE state = 'open'").Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("watchdog question still open: %d (%v)", questions, err)
	}

	// A source with its own tally (agent gaps): the count is the source's, not one per raise; seenAt is its last one.
	last := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	for range 3 {
		if _, err := problemRaiseID(q, "agent-gaps", Problem{Cause: "gap:sandbox-write", Text: "Sandbox blocks writes", Count: 626, SeenAt: &last}); err != nil {
			t.Fatal(err)
		}
	}
	g := get("gap:sandbox-write")
	if g.Count != 626 || !g.SeenAt.Equal(last) {
		t.Fatalf("tally: count %d seen %v, want 626 at %v", g.Count, g.SeenAt, last)
	}
	// An open problem its duty owner has never seen is pending.
	rows, err := q.db().ProblemsLockWakeBatch(ctx, db.ProblemsLockWakeBatchParams{Bot: "hal", BatchAt: tstz(time.Now())})
	if err != nil || !slices.ContainsFunc(rows, func(p db.ProblemsLockWakeBatchRow) bool { return p.ID == g.ID }) {
		t.Fatalf("problem %s missing from pending batch (%v)", g.ID, err)
	}

	// The run-rate breaker: 25 runs in the last hour against no usual pauses the bot and raises one problem without an
	// owner; after the cool time the bot resumes on probation; a person's question is never asked.
	if _, err := tx.Exec(ctx, "UPDATE execution SET started_at = now() - interval '2 days' WHERE bot_id = 'hal'"); err != nil {
		t.Fatal(err)
	}
	for i := range 25 {
		if _, err := tx.Exec(ctx, "INSERT INTO execution(id, kind, state, bot_id, started_at) VALUES ($1, 'agent_run', 'succeeded', 'hal', now() - interval '10 minutes')", fmt.Sprintf("burst-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	if err := botBreaker(q, now); err != nil {
		t.Fatal(err)
	}
	var paused bool
	if err := tx.QueryRow(ctx, "SELECT paused FROM bot WHERE id = 'hal'").Scan(&paused); err != nil || !paused {
		t.Fatalf("bot paused %v (%v), want paused", paused, err)
	}
	burst := get("burst:hal")
	if burst.OwnerBotID != nil || burst.QuestionID != nil {
		t.Fatalf("burst problem: %+v", burst)
	}
	if err := botBreaker(q, now.Add(31*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT paused FROM bot WHERE id = 'hal'").Scan(&paused); err != nil || paused {
		t.Fatalf("bot paused %v after the cool time (%v), want resumed on probation", paused, err)
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM question WHERE state = 'open'").Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("the breaker asked %d questions (%v)", questions, err)
	}
	// On probation only runs since the resume count: the burst it paused for does not pause it again.
	if err := botBreaker(q, now.Add(32*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT paused FROM bot WHERE id = 'hal'").Scan(&paused); err != nil || paused {
		t.Fatalf("bot paused again on probation by the old burst (%v)", err)
	}

	// Whatever closes a problem withdraws the question it asked: a stale "HAL0 is not working" never stays in Needs you.
	esc, err := problemRaiseID(q, "direct", Problem{Cause: "problem:asked", Text: "Needs the owner"})
	if err != nil {
		t.Fatal(err)
	}
	fleet := "fleet"
	qid, err := askQuestionAs(q, questionAsk{Kind: "operator_decision", Text: "Only you can do this", AskedBy: &fleet})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.db().ProblemUpdate(ctx, db.ProblemUpdateParams{ID: esc, Phase: ptr("escalated"), QuestionID: &qid}); err != nil {
		t.Fatal(err)
	}
	if err := problemClose(q, "problem:asked"); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := tx.QueryRow(ctx, "SELECT state::text FROM question WHERE id = $1", qid).Scan(&state); err != nil || state != "withdrawn" {
		t.Fatalf("question of a closed problem: %s (%v), want withdrawn", state, err)
	}
}

// Requirement: a machine identity's change never asks a holder to acknowledge it (OR-71); site-agents' row has no
// Access common name, only a name that is not an e-mail (live 2026-11-26: Q-ALL-1437..1439 from hosts_update).
func TestMachineIdentity(t *testing.T) {
	for _, c := range []struct {
		p    Person
		want bool
	}{{Person{Email: "site-agents"}, true}, {Person{Email: "x@y.z", AccessCommonName: "abc"}, true}, {Person{Email: "x@y.z"}, false}} {
		if got := c.p.machine(); got != c.want {
			t.Errorf("%+v: machine %v, want %v", c.p, got, c.want)
		}
	}
}

// Snooze keeps an observed cause open without duty wakes. Expiry and a critical regression independently restore it.
func TestProblemSnoozeAndSeverity(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const source = "snooze-fixture"
	const cause = "problem:test:snooze"
	p := Problem{Cause: cause, Text: "Fixture", Unowned: true}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		if err := problemRaise(q, source, Problem{Cause: "problem:test:info", Text: "Fixture", Severity: contract.ProblemSeverityInfo}); err != nil {
			return err
		}
		return problemsSync(q, source, []Problem{p})
	})
	get := func() contract.ProblemRow {
		t.Helper()
		var out contract.ProblemGetReply
		e.opInto(t, "problem_get", doc{"cause": cause}, h, &out)
		return out.Problem
	}
	id := get().Id
	snooze := func(until *string) contract.ProblemRow {
		t.Helper()
		args := doc{"id": id, "phase": "snoozed"}
		if until != nil {
			args["snoozedUntil"] = *until
		}
		var out contract.ProblemUpdateReply
		e.opInto(t, "problem_update", args, h, &out)
		return out.Problem
	}
	list := func(args doc) []contract.ProblemRow {
		t.Helper()
		var out contract.ProblemsListReply
		e.opInto(t, "problems_list", args, h, &out)
		return out.Problems
	}

	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second).Format(time.RFC3339)
	snoozed := snooze(&future)
	if snoozed.State != "open" || snoozed.Phase != "snoozed" || snoozed.Severity != "normal" || deref(snoozed.SnoozedUntil) != future {
		t.Fatalf("snoozed Problem: %+v", snoozed)
	}
	var auditCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM audit_log WHERE target=$1 AND field IN ('phase','snoozedUntil')", "problem:"+snoozed.Code).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("snooze audit count = %d, err = %v", auditCount, err)
	}
	p.Data = map[string]string{"observation": "refreshed"}
	write(func(q *Request) error { return problemsSync(q, source, []Problem{p}) })
	refreshed := get()
	if refreshed.Id != id || refreshed.Phase != "snoozed" || refreshed.SeenAt == snoozed.SeenAt ||
		!strings.Contains(string(refreshed.Data), `"refreshed"`) {
		t.Fatalf("refreshed snooze: %+v", refreshed)
	}
	var wake *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT wake_reason FROM problem WHERE id=$1", id).Scan(&wake); err != nil || wake != nil {
		t.Fatalf("snooze wake = %v, err = %v", wake, err)
	}
	visible := list(doc{"minSeverity": "normal"})
	if len(visible) != 1 || visible[0].Id != id {
		t.Fatalf("normal minimum and default snooze inclusion: %+v", visible)
	}
	if rows := list(doc{"minSeverity": "normal", "includeSnoozed": false}); len(rows) != 0 {
		t.Fatalf("snoozed Problem was visible through the exclusion filter: %+v", rows)
	}
	var updated contract.ProblemUpdateReply
	unsnooze := doc{"id": id, "phase": "new"}
	e.opInto(t, "problem_update", unsnooze, h, &updated)
	if got := updated.Problem; got.Id != id || got.Phase != "new" || got.SnoozedUntil != nil {
		t.Fatalf("manual unsnooze: %+v", got)
	}
	e.opInto(t, "problem_update", unsnooze, h, &updated)
	e.opInto(t, "problem_update", doc{"id": id, "phase": "working"}, h, &updated)
	if status, _ := e.callJSON(t, "POST", "/api/ops/problem_update", unsnooze, h); status != 409 {
		t.Fatalf("resetting a working Problem returned %d", status)
	}

	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	snooze(&past)
	write(problemsWatch)
	if expired := get(); expired.Phase != "new" || expired.SnoozedUntil != nil {
		t.Fatalf("expired snooze: %+v", expired)
	}
	for _, tc := range []struct {
		name     string
		producer func(*Request, Problem) error
	}{
		{"raise", func(q *Request, p Problem) error { return problemRaise(q, source, p) }},
		{"sync", func(q *Request, p Problem) error { return problemsSync(q, source, []Problem{p}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.Severity = contract.ProblemSeverityNormal
			write(func(q *Request) error { return tc.producer(q, p) })
			snooze(&future)
			p.Severity = contract.ProblemSeverityCritical
			write(func(q *Request) error { return tc.producer(q, p) })
			got := get()
			if got.Id != id || got.Phase != "new" || got.Severity != "critical" || got.SnoozedUntil != nil {
				t.Fatalf("critical regression: %+v", got)
			}
		})
	}
	indefinite := snooze(nil)
	if indefinite.SnoozedUntil != nil {
		t.Fatalf("indefinite snooze: %+v", indefinite)
	}
	write(func(q *Request) error {
		if err := problemsSync(q, source, []Problem{p}); err != nil {
			return err
		}
		return problemsWatch(q)
	})
	if muted := get(); muted.Phase != "snoozed" || muted.QuestionId != nil {
		t.Fatalf("unchanged critical snooze: %+v", muted)
	}
	write(func(q *Request) error {
		for range problemCleanRuns {
			if err := problemsSync(q, source, nil); err != nil {
				return err
			}
		}
		return nil
	})
	var out contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": id}, h, &out)
	if out.Problem.State != "closed" || deref(out.Problem.CloseReason) != "cleared" {
		t.Fatalf("cleared snooze: %+v", out.Problem)
	}
}

// A critical SLA question reaches the owner once while open and is withdrawn when its cause clears.
func TestProblemCriticalSLA(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const owned = "problem:test:critical-owned"
	const unowned = "problem:test:critical-unowned"
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		for _, p := range []Problem{
			{Cause: owned, Text: "Owned critical", Severity: contract.ProblemSeverityCritical, Owner: "fixture-duty"},
			{Cause: unowned, Text: "Unowned critical", Severity: contract.ProblemSeverityCritical, Unowned: true},
		} {
			if err := problemRaise(q, "fixture", p); err != nil {
				return err
			}
		}
		return problemsWatch(q)
	})
	get := func(cause string) contract.ProblemRow {
		t.Helper()
		var out contract.ProblemGetReply
		e.opInto(t, "problem_get", doc{"cause": cause}, h, &out)
		return out.Problem
	}
	unownedProblem := get(unowned)
	if unownedProblem.Phase != "escalated" || unownedProblem.QuestionId == nil || get(owned).QuestionId != nil {
		t.Fatalf("immediate escalation applies only to the unowned Problem: %+v", unownedProblem)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, "UPDATE problem SET phase_at=now()-interval '16 minutes' WHERE cause=$1", owned); err != nil {
		t.Fatal(err)
	}
	write(problemsWatch)
	ownedProblem := get(owned)
	if ownedProblem.Phase != "escalated" || ownedProblem.QuestionId == nil {
		t.Fatalf("aged critical Problem did not escalate: %+v", ownedProblem)
	}
	write(problemsWatch)
	if got := get(unowned); deref(got.QuestionId) != deref(unownedProblem.QuestionId) {
		t.Fatalf("watchdog duplicated an open escalation: %+v", got)
	}
	write(func(q *Request) error {
		row, data, person, err := telegramPrivateDecision(q, *ownedProblem.QuestionId, false)
		if err != nil {
			return err
		}
		if deref(row.AddressedTo) != testOwnerEmail || person == nil || person.Email != testOwnerEmail || data.Escalation != "only-you" {
			return fmt.Errorf("critical escalation missing addressed Telegram route: %s, %s", deref(row.AddressedTo), data.Escalation)
		}
		return problemClose(q, owned)
	})
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM question WHERE id=$1", *ownedProblem.QuestionId).Scan(&state); err != nil || state != "withdrawn" {
		t.Fatalf("cleared critical escalation = %q, err = %v", state, err)
	}
}
