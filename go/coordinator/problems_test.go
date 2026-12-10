package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestWorkStallEvidenceAnswerRoute(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, bot, dutySession, dutyRun = "hello-world", "evidence-duty", "evidence-duty-session", "evidence-duty-run"
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, taskID, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, dutySession, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id)
		VALUES ($1,$2,'agent_run','running',$3,$4)`, dutyRun, project, dutySession, bot)
	problem := "invented-evidence-stall"
	lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, owner_bot_id, stall_stage, stall_since, data)
		VALUES ($1,$1,'test','test',$2,'Missing journal count',$3,'diagnosis',now(),
			jsonb_build_object('taskId',$4::text,'executionId',$5::text,'stallKind','idle'))`, problem, project, bot, taskID, run)

	duty := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
	duty.agent = "execution:" + dutyRun
	oldRequest := "Please post the exact count for one hour in the task conversation."
	out, err := e.app.runOp(duty, "problem_escalate", jsonBytes(doc{"id": problem, "kind": "only-you", "text": oldRequest}), nil)
	if err != nil {
		t.Fatal(err)
	}
	qid := out.(contract.ProblemEscalateReply).QuestionId
	var questionCode, questionText string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code,text FROM question WHERE id=$1`, qid).Scan(&questionCode, &questionText); err != nil {
		t.Fatal(err)
	}
	evidence := "Invented journal evidence for " + questionCode + ": 00:00–01:00 UTC, version 1.0, 30 starts, 0 timeouts."
	headers := e.ownerHeaders()
	var sent contract.MessageSendReply
	e.opInto(t, "message_send", doc{"sessionId": sid, "requestId": "invented-evidence-post", "text": evidence}, headers, &sent)

	answer := jsonBytes(doc{"questionId": qid, "answer": evidence})
	_, err = e.app.runOp(duty, "questions_answer", answer, nil)
	if refusal, ok := errors.AsType[*HTTPError](err); !ok || refusal.Code != 403 {
		t.Fatalf("delegated answer must be refused, got %v", err)
	}
	var state, wait, phase string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,t.wait_reason,p.phase FROM question q
		JOIN task t ON t.id=q.task_id JOIN problem p ON p.question_id=q.id WHERE q.id=$1`, qid).Scan(&state, &wait, &phase); err != nil {
		t.Fatal(err)
	}
	if state != "open" || wait != "question" || phase != "escalated" {
		t.Fatalf("conversation post or refused answer altered the wait: %s / %s / %s", state, wait, phase)
	}
	if !strings.Contains(questionText, "Open this question in Questions and use its Answer field") || !strings.Contains(questionText, oldRequest) {
		t.Errorf("escalation must identify the answer field and retain the evidence request, got %q", questionText)
	}

	e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": evidence}, headers, &contract.QuestionRow{})
	var recorded, by string
	var returnedToDuty, accepted bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,q.answer,q.answered_by,coalesce(t.wait_reason,''),
		p.phase='working' AND p.question_id IS NULL,t.accepted_at IS NOT NULL FROM question q
		JOIN task t ON t.id=q.task_id JOIN problem p ON p.id=$2 WHERE q.id=$1`, qid, problem).
		Scan(&state, &recorded, &by, &wait, &returnedToDuty, &accepted); err != nil {
		t.Fatal(err)
	}
	if state != "answered" || recorded != evidence || by != testOwnerEmail || wait == "question" || !returnedToDuty || accepted {
		t.Fatalf("answer readback: state=%s text=%q actor=%s wait=%q returned to duty=%t accepted=%t",
			state, recorded, by, wait, returnedToDuty, accepted)
	}
}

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
	if again != id || p.Reopened != 1 || p.Work != "T-FLT-9" || p.Phase != "working" || p.WakeReason != nil || p.Text != "It regressed" {
		t.Fatalf("reopened with work kept phase and skipped wake: %+v", p)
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
	if _, err := tx.Exec(ctx, "UPDATE problem SET phase = 'new', opened_at = now() - interval '1 hour' WHERE cause = 'problem:bugsink:1'"); err != nil {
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
	// A Problem raised while the breaker holds the duty bot waits unowned and is taken back on probation.
	if _, err := problemRaiseID(q, "direct", Problem{Cause: "problem:during-burst", Text: "Raised during the pause"}); err != nil {
		t.Fatal(err)
	}
	if during := get("problem:during-burst"); during.OwnerBotID != nil {
		t.Fatalf("Problem raised during the burst pause is owned by %q", *during.OwnerBotID)
	}
	if err := botBreaker(q, now.Add(31*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT paused FROM bot WHERE id = 'hal'").Scan(&paused); err != nil || paused {
		t.Fatalf("bot paused %v after the cool time (%v), want resumed on probation", paused, err)
	}
	if during := get("problem:during-burst"); deref(during.OwnerBotID) != "hal" {
		t.Fatalf("after the probation resume the Problem is owned by %q, want hal", deref(during.OwnerBotID))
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
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO bot (id, project_id, director, revision, paused) VALUES ('fixture-duty', 'fleet', $1, 1, false)`, testOwnerEmail); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
		 VALUES ('fixture-duty', 1, 'Fixture Duty', 'Ops', 'pm', '', '', '', 'UTC', true, '{"problems":{"system":true}}')`); err != nil {
		t.Fatal(err)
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

func TestTaskCreateDuplicateProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	create := func(title string) contract.TaskCreateReply {
		t.Helper()
		var task contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"projectId": "hello-world", "held": true, "title": title}, headers, &task)
		if task.Created == nil || !*task.Created {
			t.Fatalf("expected new held task: %+v", task)
		}
		return task
	}
	get := func(ref doc) contract.ProblemRow {
		t.Helper()
		var reply contract.ProblemGetReply
		e.opInto(t, "problem_get", ref, headers, &reply)
		return reply.Problem
	}
	cancel := func(id string) {
		t.Helper()
		var task contract.TaskDetail
		e.opInto(t, "task_cancel", doc{"taskId": id}, headers, &task)
		if task.State != contract.TaskStateCancelled {
			t.Fatalf("cancelled task state %s", task.State)
		}
	}

	old := create("Normalize this title")
	lifecycleSQL(t, e, "UPDATE task SET created_at = now() - interval '25 hours' WHERE id = $1", old.Id)
	first := create("Normalize this title")
	if len(first.SimilarOpenTasks) != 0 {
		t.Fatalf("old task matched: %+v", first.SimilarOpenTasks)
	}
	second := create("  NORMALIZE \t this   TITLE  ")
	if len(second.SimilarOpenTasks) != 1 || deref(second.SimilarOpenTasks[0].Code) != deref(first.Code) ||
		second.SimilarOpenTasks[0].State != contract.TaskStatePaused || deref(second.SimilarOpenTasks[0].CreatedBy) != testOwnerEmail ||
		second.SimilarOpenTasks[0].CreatedAt != first.CreatedAt {
		t.Fatalf("unexpected normalized title matches: %+v", second.SimilarOpenTasks)
	}
	cause := doc{"cause": taskDuplicatesCause + first.Id}
	p := get(cause)
	if p.Count != 2 || !strings.Contains(p.Text, "cancel the newer one if it is not needed") ||
		!strings.Contains(p.Text, "no agent run started") {
		t.Fatalf("first duplicate problem %+v", p)
	}
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,project_id,started_at)
		VALUES ($1,'agent_run','succeeded',$2,'hello-world',now())`, newID(), second.Id)
	third := create("Normalize this title")
	got := get(cause)
	if got.Id != p.Id || got.Count != 3 ||
		!strings.Contains(got.Text, deref(second.Code)+" (created by "+testOwnerEmail+", agent run started)") ||
		!strings.Contains(got.Text, deref(third.Code)) {
		t.Fatalf("expected the same problem with expanded evidence, got %+v", got)
	}
	cancel(first.Id)
	cancel(second.Id)
	if got := get(doc{"id": p.Id}); got.State != contract.ProblemStateClosed {
		t.Fatalf("expected automatic closure, got %+v", got)
	}
	fourth := create("Normalize this title")
	if len(fourth.SimilarOpenTasks) != 1 || deref(fourth.SimilarOpenTasks[0].Code) != deref(third.Code) {
		t.Fatalf("cancelled task matched: %+v", fourth.SimilarOpenTasks)
	}
	var closed contract.ProblemUpdateReply
	e.opInto(t, "problem_update", doc{"id": p.Id, "close": "fixed"}, headers, &closed)
	create("normalize this title")
	if got := get(doc{"id": p.Id}); got.State != contract.ProblemStateClosed || got.Count != 4 {
		t.Fatalf("person's closure was ignored: %+v", got)
	}
}

// A paused bot cannot act on a new Problem, so an unpaused bot of the same duty
// takes it, or it stays unowned for the owner; it never falls through to the
// system duty. The paused bot keeps its duty for everything else and the
// Problems it already owns (T-FLT-771). On resume, by a person or by the
// run-rate breaker, it takes the unowned ones its duty names.
func TestProblemOwnerFollowsBotPause(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", filepath.Join("..", "..", "config"))
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	bots := []string{newID(), newID()}
	slices.Sort(bots) // the first duty by id owns a tie
	project := newID()
	save := func(id string, duty doc) {
		t.Helper()
		var saved contract.BotSettingsSaveReply
		e.opInto(t, "bot_settings_save", doc{"botId": id, "projectId": "specq", "baseRevision": 0,
			"settings": doc{"name": id, "purpose": "Problem duty", "profileId": "pm", "duty": doc{"problems": duty}}}, owner, &saved)
	}
	for _, id := range bots {
		save(id, doc{"system": true})
	}
	projectBot := newID()
	save(projectBot, doc{"projects": []string{project}})
	write := func(f func(q *Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, f); err != nil {
			t.Fatal(err)
		}
	}
	raise := func(projectID string) string {
		t.Helper()
		var id string
		write(func(q *Request) error {
			var err error
			id, err = problemRaiseID(q, "direct", Problem{Cause: "problem:pause-routing:" + newID(), Text: "Needs an actor", ProjectID: projectID})
			return err
		})
		return id
	}
	ownerOf := func(id string) string {
		t.Helper()
		var bot *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT owner_bot_id FROM problem WHERE id=$1", id).Scan(&bot); err != nil {
			t.Fatal(err)
		}
		return deref(bot)
	}
	pause := func(bot string, paused bool) {
		t.Helper()
		var reply contract.BotPauseReply
		e.opInto(t, "bot_pause", doc{"botId": bot, "paused": paused}, owner, &reply)
	}

	first := raise("")
	if got := ownerOf(first); got != bots[0] {
		t.Fatalf("first duty bot does not own the Problem: %q", got)
	}
	pause(bots[0], true)
	second := raise("")
	if ownerOf(first) != bots[0] || ownerOf(second) != bots[1] {
		t.Fatalf("with %s paused: owners %q and %q, want it to keep the first and %s to get the second",
			bots[0], ownerOf(first), ownerOf(second), bots[1])
	}
	// A refresh of a Problem owned by the other bot does not move it to the paused one.
	moved := "task-recovery:" + newID() + ":result"
	write(func(q *Request) error {
		p := Problem{Cause: moved, Text: "Run failed", Data: map[string]string{"executionId": newID()}}
		if _, err := problemRaiseID(q, "task-recovery", p); err != nil {
			return err
		}
		open, err := q.db().ProblemOpenGet(q.ctx(), moved)
		if err != nil {
			return err
		}
		p.Text = "Run failed again"
		return refreshTaskRecoveryProblem(q, open, p)
	})
	var movedOwner *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT owner_bot_id FROM problem WHERE cause=$1 AND state='open'", moved).Scan(&movedOwner); err != nil {
		t.Fatal(err)
	} else if deref(movedOwner) != bots[1] {
		t.Fatalf("refreshed recovery Problem owned by %q, want it to stay with %s", deref(movedOwner), bots[1])
	}
	// Recovery checks, status and diagnostics still see the paused bot's duty.
	write(func(q *Request) error {
		duty, err := problemOwner(q, "")
		if err == nil && deref(duty) != bots[0] {
			t.Errorf("problemOwner while paused = %q, want %s", deref(duty), bots[0])
		}
		return err
	})
	pause(bots[1], true)
	third := raise("")
	if got := ownerOf(third); got != "" {
		t.Fatalf("with every duty bot paused, a new Problem is owned by %q", got)
	}
	pause(bots[0], false)
	if ownerOf(first) != bots[0] || ownerOf(second) != bots[1] || ownerOf(third) != bots[0] {
		t.Fatalf("after resume: owners %q, %q, %q; want %s, %s, %s",
			ownerOf(first), ownerOf(second), ownerOf(third), bots[0], bots[1], bots[0])
	}

	// A paused project duty leaves its new Problem unowned; the system duty bot does not take it.
	pause(projectBot, true)
	fourth := raise(project)
	if got := ownerOf(fourth); got != "" {
		t.Fatalf("with the project duty bot paused, its Problem is owned by %q", got)
	}
	// A task-recovery refresh after another failed run does not hand the unowned Problem to the paused bot.
	recovery := "task-recovery:" + newID() + ":result"
	write(func(q *Request) error {
		p := Problem{Cause: recovery, ProjectID: project, Text: "Run failed", Data: map[string]string{"executionId": newID()}}
		if _, err := problemRaiseID(q, "task-recovery", p); err != nil {
			return err
		}
		open, err := q.db().ProblemOpenGet(q.ctx(), recovery)
		if err != nil {
			return err
		}
		p.Text, p.Data = "Run failed again", map[string]string{"executionId": newID()}
		return refreshTaskRecoveryProblem(q, open, p)
	})
	var recoveryOwner *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT owner_bot_id FROM problem WHERE cause=$1 AND state='open'", recovery).Scan(&recoveryOwner); err != nil {
		t.Fatal(err)
	} else if recoveryOwner != nil {
		t.Fatalf("refreshed recovery Problem is owned by the paused bot %q", *recoveryOwner)
	}
	pause(projectBot, false)
	if got := ownerOf(fourth); got != projectBot {
		t.Fatalf("after resume the project Problem is owned by %q, want %s", got, projectBot)
	}

	// The breaker's own resume, once its burst Problem is gone, takes the unowned Problems back too.
	lifecycleSQL(t, e, `UPDATE bot SET paused=true, paused_by='fleet:burst', paused_at=now() WHERE id=$1`, projectBot)
	fifth := raise(project)
	if got := ownerOf(fifth); got != "" {
		t.Fatalf("with the project duty bot paused by the breaker, its Problem is owned by %q", got)
	}
	write(func(q *Request) error { return botBreaker(q, time.Now()) })
	if got := ownerOf(fifth); got != projectBot {
		t.Fatalf("after the breaker resume the Problem is owned by %q, want %s", got, projectBot)
	}
}

func TestProblemDutyActionsCount(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, bot, dutySession = "fleet", "duty-actions-bot", "duty-actions-session"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, created_at, duty)
		VALUES ($1,1,'HAL0','','pm','','','','',false,now(),'{"problems":{"system":true,"projects":["fleet"]}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, dutySession, project, bot)

	newBotRun := func() string {
		t.Helper()
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id, data)
			VALUES ($1,$2,'agent_run','running',$3,$4,'{"botContext":{"cause":"needs_you"}}'::jsonb)`, id, project, dutySession, bot)
		return id
	}
	settle := func(runID string) bool {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, runID)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return settleBotRun(q, runID)
		}); err != nil {
			t.Fatal(err)
		}
		var quiet bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (data->>'automationQuiet')::boolean FROM execution WHERE id=$1`, runID).Scan(&quiet); err != nil {
			t.Fatal(err)
		}
		return quiet
	}
	dutyReq := func(runID string) *Request {
		req := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
		req.agent = "execution:" + runID
		return req
	}
	raiseDigest := func(cause string) db.Problem {
		t.Helper()
		var p db.Problem
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			id, err := problemRaiseID(q, "digest-rules", Problem{Cause: cause, ProjectID: project, Text: "Digest rule fired"})
			if err != nil {
				return err
			}
			p, err = q.db().ProblemGet(q.ctx(), id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Digest wake text includes the problem:digest:* guidance line.
	pDigest := raiseDigest("problem:digest:flow-stall")
	var wakeLines []string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		wakeLines, _, err = problemWakeBatch(q, bot, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const wantDigestLine = "For problem:digest:* causes: link an existing task or create a held task in the Fleet project, then set watching or snooze with a reason."
	if !slices.Contains(wakeLines, wantDigestLine) {
		t.Fatalf("digest wake text missing guidance line: %q", wakeLines)
	}

	// 1. A run that only links work writes an audit row on problem:P-n and is not quiet.
	workRun := newBotRun()
	if _, err := e.app.runOp(dutyReq(workRun), "problem_update", jsonBytes(doc{"id": pDigest.ID, "work": "T-FLT-901"}), nil); err != nil {
		t.Fatal(err)
	}
	var auditCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM audit_log WHERE target=$1 AND field='work' AND actor=$2`,
		"problem:"+problemCode(pDigest.Seq), "execution:"+workRun).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("work audit rows = %d (%v), want 1", auditCount, err)
	}
	if settle(workRun) {
		t.Fatal("run that linked work was marked quiet")
	}

	// A phase change also writes an audit row and is not quiet.
	phaseRun := newBotRun()
	if _, err := e.app.runOp(dutyReq(phaseRun), "problem_update", jsonBytes(doc{"id": pDigest.ID, "phase": "working"}), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM audit_log WHERE target=$1 AND field='phase' AND actor=$2`,
		"problem:"+problemCode(pDigest.Seq), "execution:"+phaseRun).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("phase audit rows = %d (%v), want 1", auditCount, err)
	}
	if settle(phaseRun) {
		t.Fatal("run that changed phase was marked quiet")
	}

	// 2. A note-only run writes no audit row and is quiet.
	noteRun := newBotRun()
	if _, err := e.app.runOp(dutyReq(noteRun), "problem_update", jsonBytes(doc{"id": pDigest.ID, "note": "still observing"}), nil); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM audit_log WHERE actor=$1`, "execution:"+noteRun).Scan(&auditCount); err != nil || auditCount != 0 {
		t.Fatalf("note-only audit rows = %d (%v), want 0", auditCount, err)
	}
	if !settle(noteRun) {
		t.Fatal("note-only run was not marked quiet")
	}

	// 3. A snooze without a note on a digest Problem gives 400; with a note it succeeds.
	snoozeRun := newBotRun()
	for _, body := range []doc{
		{"id": pDigest.ID, "phase": "snoozed"},
		{"id": pDigest.ID, "phase": "snoozed", "note": "   "},
	} {
		_, err := e.app.runOp(dutyReq(snoozeRun), "problem_update", jsonBytes(body), nil)
		if refusal, ok := errors.AsType[*HTTPError](err); !ok || refusal.Code != 400 {
			t.Fatalf("bot snooze without note (%v): got %v, want 400", body, err)
		}
	}
	if _, err := e.app.runOp(dutyReq(snoozeRun), "problem_update", jsonBytes(doc{
		"id": pDigest.ID, "phase": "snoozed", "note": "held task T-FLT-901 tracks this",
	}), nil); err != nil {
		t.Fatalf("bot snooze with note failed: %v", err)
	}

	// 4. A digest Problem with work set shows as handled (not flagged silent by reader-watch).
	pHandled := raiseDigest("problem:digest:handled-work")
	handleRun := newBotRun()
	if _, err := e.app.runOp(dutyReq(handleRun), "problem_update", jsonBytes(doc{"id": pHandled.ID, "work": "T-FLT-902"}), nil); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, handleRun)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded' WHERE id=$1`, snoozeRun)
	lifecycleSQL(t, e, `UPDATE problem SET opened_at=now()-interval '2 hours', phase_at=now()-interval '2 hours' WHERE id=$1`, pHandled.ID)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := reconcileUnavailableReaders(q, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var silentCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, readerUnavailablePrefix+"silent").Scan(&silentCount); err != nil || silentCount != 0 {
		t.Fatalf("digest Problem with work set was flagged silent (%d, %v)", silentCount, err)
	}

	// 5. Three quiet wakes still give stuck.
	pStuck := raiseDigest("problem:digest:three-quiet-wakes")
	wakeRun := newBotRun()
	for i := 1; i <= 3; i++ {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return recordProblemWake(q, []string{pStuck.ID}, wakeRun, false)
		}); err != nil {
			t.Fatal(err)
		}
		var phase string
		var wakes int32
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT phase, quiet_wakes FROM problem WHERE id=$1`, pStuck.ID).Scan(&phase, &wakes); err != nil {
			t.Fatal(err)
		}
		wantPhase := "new"
		if i == 3 {
			wantPhase = "stuck"
		}
		if phase != wantPhase || int(wakes) != i {
			t.Fatalf("after wake %d: phase=%q quiet_wakes=%d, want phase=%q quiet_wakes=%d", i, phase, wakes, wantPhase, i)
		}
	}
}

func TestProblemReopenKeepsWorkAndTrackedClose(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	const botID = "hal0-stage3"
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, botID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you, duty)
		VALUES ($1, 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true, '{"problems":{"system":true,"projects":["fleet"]}}')`, botID)

	// Create an open task in fleet to link as work and read its trigger-assigned code.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, directed_by)
		VALUES ('t-stage3', 'fleet', 'Tracked work', 'paused', $1)`, testOwnerEmail)
	var taskCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id = 't-stage3'`).Scan(&taskCode); err != nil || taskCode == "" {
		t.Fatalf("read task code: %q (%v)", taskCode, err)
	}

	// 1. close: "tracked" is rejected without work, and succeeds when work is set.
	var pNoWorkID string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		pNoWorkID, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:tracked-no-work", Text: "Needs work"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": pNoWorkID, "close": "tracked"}, e.ownerHeaders()); status != 400 {
		t.Fatalf("close=tracked without work: status=%d want 400 (%v)", status, body)
	}
	var closedTracked contract.ProblemUpdateReply
	e.opInto(t, "problem_update", doc{"id": pNoWorkID, "work": taskCode, "close": "tracked"}, e.ownerHeaders(), &closedTracked)
	if closedTracked.Problem.State != contract.ProblemStateClosed || deref(closedTracked.Problem.CloseReason) != "tracked" || closedTracked.Problem.Work != taskCode {
		t.Fatalf("close=tracked with work: %+v", closedTracked.Problem)
	}

	// 2. Reopen with work + snoozed_until set (same severity, open task): keeps work, snoozed_until, phase=snoozed, and does NOT wake.
	snoozeUntil := time.Now().Add(6 * time.Hour).UTC().Truncate(time.Second)
	var pID string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		pID, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-d3", Text: "Initial", Severity: contract.ProblemSeverityNormal})
		if err != nil {
			return err
		}
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
			ID: pID, Phase: ptr("snoozed"), SnoozedUntil: tsOf(&snoozeUntil), Work: ptr(taskCode),
		}); err != nil {
			return err
		}
		return problemClose(q, "problem:test:reopen-d3")
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-d3", Text: "Returned same severity", Severity: contract.ProblemSeverityNormal})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var phase, work string
	var wakeReason *string
	var gotSnooze *time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT phase, work, wake_reason, snoozed_until FROM problem WHERE id = $1`, pID).
		Scan(&phase, &work, &wakeReason, &gotSnooze); err != nil {
		t.Fatal(err)
	}
	if phase != "snoozed" || work != taskCode || wakeReason != nil || gotSnooze == nil || !gotSnooze.Equal(snoozeUntil) {
		t.Fatalf("reopen same severity: phase=%q work=%q wake=%v snooze=%v want snoozed/%s/nil/%v", phase, work, wakeReason, gotSnooze, taskCode, snoozeUntil)
	}

	// 3. Reopen when severity gets worse (normal -> critical): keeps work and snoozed_until, wakes bot.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := problemClose(q, "problem:test:reopen-d3"); err != nil {
			return err
		}
		_, err := problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-d3", Text: "Escalated", Severity: contract.ProblemSeverityCritical})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT phase, work, wake_reason, snoozed_until FROM problem WHERE id = $1`, pID).
		Scan(&phase, &work, &wakeReason, &gotSnooze); err != nil {
		t.Fatal(err)
	}
	if phase != "new" || work != taskCode || deref(wakeReason) != "back" || gotSnooze == nil {
		t.Fatalf("reopen worse severity: phase=%q work=%q wake=%v snooze=%v", phase, work, wakeReason, gotSnooze)
	}

	// 4. Reopen when linked task closes: wakes bot even at same severity.
	lifecycleSQL(t, e, `UPDATE task SET state = 'completed', state_at = now() WHERE id = 't-stage3'`)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: pID, Phase: ptr("watching")}); err != nil {
			return err
		}
		if err := problemClose(q, "problem:test:reopen-d3"); err != nil {
			return err
		}
		_, err := problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-d3", Text: "Back after task closed", Severity: contract.ProblemSeverityCritical})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT phase, work, wake_reason FROM problem WHERE id = $1`, pID).
		Scan(&phase, &work, &wakeReason); err != nil {
		t.Fatal(err)
	}
	if phase != "new" || work != taskCode || deref(wakeReason) != "back" {
		t.Fatalf("reopen after linked task closed: phase=%q work=%q wake=%v", phase, work, wakeReason)
	}

	// 5. Reopen after close_reason='fixed' with an open linked task (case-insensitive task code): stays quiet while the linked task is open.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, directed_by)
		VALUES ('t-stage3-open', 'fleet', 'Open work', 'paused', $1)`, testOwnerEmail)
	var openTaskCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id = 't-stage3-open'`).Scan(&openTaskCode); err != nil || openTaskCode == "" {
		t.Fatalf("read open task code: %q (%v)", openTaskCode, err)
	}
	lowerOpenTaskCode := strings.ToLower(openTaskCode)
	var pFixedOpenTaskID string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		pFixedOpenTaskID, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-fixed-open-task", Text: "Broken"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var closedFixedOpen contract.ProblemUpdateReply
	e.opInto(t, "problem_update", doc{"id": pFixedOpenTaskID, "work": lowerOpenTaskCode, "phase": "watching"}, e.ownerHeaders(), &closedFixedOpen)
	e.opInto(t, "problem_update", doc{"id": pFixedOpenTaskID, "close": "fixed"}, e.ownerHeaders(), &closedFixedOpen)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-fixed-open-task", Text: "Returned while task open"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT phase, work, wake_reason FROM problem WHERE id = $1`, pFixedOpenTaskID).
		Scan(&phase, &work, &wakeReason); err != nil {
		t.Fatal(err)
	}
	if phase != "watching" || work != lowerOpenTaskCode || wakeReason != nil {
		t.Fatalf("reopen after fixed with open task: phase=%q work=%q wake=%v want watching/%s/nil", phase, work, wakeReason, lowerOpenTaskCode)
	}

	// 6. Reopen after close_reason='fixed' with non-task work (e.g. a landed PR URL): keeps work and wakes bot.
	var pFixedID string
	const fixPR = "https://github.com/taskqorg/fleet/pull/1412"
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		pFixedID, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-fixed", Text: "Broken"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var closedFixed contract.ProblemUpdateReply
	e.opInto(t, "problem_update", doc{"id": pFixedID, "work": fixPR, "phase": "watching"}, e.ownerHeaders(), &closedFixed)
	e.opInto(t, "problem_update", doc{"id": pFixedID, "close": "fixed"}, e.ownerHeaders(), &closedFixed)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := problemRaiseID(q, "direct", Problem{Cause: "problem:test:reopen-fixed", Text: "Regressed"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT phase, work, wake_reason FROM problem WHERE id = $1`, pFixedID).
		Scan(&phase, &work, &wakeReason); err != nil {
		t.Fatal(err)
	}
	if phase != "new" || work != fixPR || deref(wakeReason) != "back" {
		t.Fatalf("reopen after fixed regression: phase=%q work=%q wake=%v", phase, work, wakeReason)
	}
}
