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
		parts, _, _, err := triggerChanges(q, row, target, q.peopleSnapshot().person(testOwnerEmail), time.Now(), false)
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

// An unavailable target grant must preserve the cursor and leave a bot-actionable Problem.
func TestTriggerWaitsForTargetPermission(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	session := newID()
	lifecycleSQL(t, e, "INSERT INTO session(id, project_id, directed_by) VALUES($1,'desiign','outsider@trial.test')", session)
	id := newID()
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": id, "baseRevision": 0, "sessionId": session,
		"presetId": "focus-changes"}, h, &saved)
	var before int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT change_cursor FROM trigger WHERE id=$1", id).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var result contract.TriggerRunReply
	e.opInto(t, "trigger_run", doc{"id": id}, h, &result)
	var observed struct {
		cursor int64
		err    string
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT change_cursor, last_error FROM trigger WHERE id=$1", id).
		Scan(&observed.cursor, &observed.err); err != nil {
		t.Fatal(err)
	}
	if result.Sent || observed.cursor != before || observed.err != triggerPermissionWait {
		t.Fatalf("trigger sent=%t, cursor=%d (was %d), reason=%q", result.Sent, observed.cursor, before, observed.err)
	}
	var published time.Time
	if err := triggerMonitorProblems(e.ctx, e.app, &published); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		"SELECT text FROM problem WHERE cause=$1 AND project_id='desiign' AND state='open'", "problem:trigger:overdue:"+id).
		Scan(&detail); err != nil || !strings.Contains(detail, triggerPermissionWait) {
		t.Fatalf("permission Problem = %q (%v)", detail, err)
	}
	lifecycleSQL(t, e, "INSERT INTO person_grant (email,object_kind,object_id) VALUES('outsider@trial.test','project','desiign')")
	lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"focus":{"projectIds":["desiign","hello-world"]}}' WHERE id=$1`, session)
	e.opInto(t, "trigger_run", doc{"id": id}, h, &result)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT change_cursor, last_error FROM trigger WHERE id=$1", id).
		Scan(&observed.cursor, &observed.err); err != nil || result.Sent || observed.cursor != before || observed.err != triggerPermissionWait {
		t.Fatalf("focus grant loss sent=%t, cursor=%d (was %d), reason=%q, error=%v", result.Sent, observed.cursor, before, observed.err, err)
	}
}

func TestScheduledTriggerRechecksAuthorGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, recipient, author = "desiign", "member@trial.test", "outsider@trial.test"
	session, id := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,payload)
		VALUES($1,$2,$3,jsonb_build_object('focus',jsonb_build_object('projectIds',ARRAY[$2::text])))`, session, project, recipient)
	lifecycleSQL(t, e, "INSERT INTO person_grant (email,object_kind,object_id) VALUES($1,'project',$2)", author, project)
	h := e.ownerHeaders()
	h["X-Fleet-Person"] = author
	args := doc{"id": id, "baseRevision": 0, "sessionId": session,
		"settings": doc{"name": "Invented wake", "text": "Inspect the project", "when": "every", "everyMs": 60000, "enabled": true, "ifChanged": []string{"task"}}}
	privateGrant := func(add bool) {
		t.Helper()
		if add {
			lifecycleSQL(t, e, "INSERT INTO person_grant (email,object_kind,object_id) VALUES($1,'project','hello-world') ON CONFLICT DO NOTHING", recipient)
		} else {
			lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1 AND object_kind='project' AND object_id='hello-world'", recipient)
		}
	}
	privateGrant(false)
	privateGrant(true)
	if status, _ := e.callJSON(t, "POST", "/api/ops/trigger_save", args, h); status != 403 {
		t.Fatalf("saving a broader scheduled trigger returned %d", status)
	}
	privateGrant(false)
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", args, h, &saved)
	privateGrant(true)
	sibling := newID()
	e.opInto(t, "trigger_save", doc{"id": sibling, "baseRevision": 0, "sessionId": session, "presetId": "focus-changes"},
		e.ownerHeaders(), &saved)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		trg, err := q.db().TriggerGet(q.ctx(), id)
		if err != nil {
			return err
		}
		target, err := triggerTargetOfRow(q, trg)
		if err != nil {
			return err
		}
		other, err := q.db().TriggerGet(q.ctx(), sibling)
		if err != nil {
			return err
		}
		_, sources, err := triggerTargetChanges(q, other, target)
		if err != nil {
			return err
		}
		if len(sources) != 0 {
			t.Errorf("the broader trigger was included in a sibling's cursor scan: %v", sources)
		}
		sent, err := triggerCheck(q, trg, target, time.Now().Add(time.Minute), false)
		if sent {
			t.Error("scheduled trigger sent after its target gained broader access")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT last_error,(SELECT count(*) FROM execution WHERE session_id=$2)
		FROM trigger WHERE id=$1`, id, session).Scan(&reason, &count); err != nil || reason != triggerPermissionWait || count != 0 {
		t.Fatalf("trigger wait = %q, executions = %d, error = %v", reason, count, err)
	}
}

func TestProjectlessPMWakeRetainsTriggerAuthor(t *testing.T) {
	e := openTestCoordinator(t, false)
	const author = "agents@trial.test"
	session, active := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,directed_by) VALUES($1,$2)`, session, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,session_id,directed_by)
		VALUES($1,'agent_run','running',$2,$3)`, active, session, testOwnerEmail)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		person, err := resolvePersonLive(q, author)
		if err != nil {
			return err
		}
		q.person = person
		reply, err := agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &session, Text: ptr("Invented PM change"),
			RequestId: ptr("trigger:private-pm")}, "trigger", "invented-trigger", &botWakeProvenance{Cause: "needs_you"}, nil)
		if err == nil && (reply.queued == nil || reply.queued.AuthoritySender != author || reply.queued.SentBy != "Fleet") {
			t.Fatalf("queued wake lost its author or display sender: %+v", reply.queued)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1 AND object_kind='*'", author)
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", active)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return agentPromoteOnly(q, session) }); err != nil {
		t.Fatal(err)
	}
	var state, reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(payload->>'error','') FROM queued_message
		WHERE session_id=$1 AND request_id='trigger:private-pm'`, session).Scan(&state, &reason); err != nil ||
		state != "queued" || reason != errTaskMessagePermission.Error() {
		t.Fatalf("after revocation the private wake is %q, reason %q (%v)", state, reason, err)
	}
	private := newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,directed_by,director_access_revoked_at)
		VALUES($1,'member@trial.test',now())`, private)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,request_id,text,state,sent_by,source,created_at,payload)
		VALUES($1,$2,'trigger:revoked-private','Invented wake','queued','Fleet','trigger',now(),
			'{"authoritySender":"member@trial.test"}')`, newID(), private)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return agentPromoteOnly(q, private) }); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,coalesce(payload->>'error','') FROM queued_message
		WHERE session_id=$1 AND request_id='trigger:revoked-private'`, private).Scan(&state, &reason); err != nil ||
		state != "queued" || reason != errTaskMessagePermission.Error() {
		t.Fatalf("the revoked private session wake is %q, reason %q (%v)", state, reason, err)
	}

}
