package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

// Risk: a parent that was busy or stalled answers every waiting child wake in a model turn of its own, each re-reading
// its whole thread (2026-11-30, C-FLT-592: 131 wakes of 12 children drained as 131 turns, 3-12 hours late).
func TestWaitingNoticesStartOneTurn(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, trace := obs.Start(e.ctx, "fixture.dispatch", obs.KindPass)
	spans := map[string]*obs.Span{}
	obs.SetSink(func(s *obs.Span) {
		if s.TraceID == trace.TraceID {
			spans[s.Name] = s
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	if err := e.app.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		parent := agentSession{ID: "fold-parent"}
		child := agentSession{ID: "fold-child", CreatedBySessionID: parent.ID}
		for _, s := range []*agentSession{&parent, &child} {
			if err := sessionPut(q, s); err != nil {
				return err
			}
		}
		at := nowMs()
		queue := func(id, requestID, source, text string) {
			t.Helper()
			at++
			m := agentQueued{ID: id, SessionID: parent.ID, RequestID: requestID, Text: text, State: "queued", CreatedAt: at, SentBy: "Fleet", Source: source}
			if err := queuedMessagePut(q, &m); err != nil {
				t.Fatal(err)
			}
		}
		row := func(id string) agentQueued {
			t.Helper()
			ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &parent.ID})
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range ms {
				if m.ID == id {
					return m
				}
			}
			t.Fatalf("no queued message %s", id)
			return agentQueued{}
		}
		for _, id := range []string{"child-run-1", "child-run-2", "child-run-3"} {
			x := agentExecution{ID: id, ExecutionID: id, SessionID: child.ID, State: "succeeded", CreatedAt: nowMs()}
			if err := executionPut(q, &x); err != nil {
				return err
			}
		}
		queue("w1", "wake:child-run-1", "wake", `Fleet: your session fold-child finished execution child-run-1: failed. worker_done blocked: no key. Read it with execution_status {sessionId:"fold-child"}.`)
		queue("t1", "trigger:tr:1", "trigger", "check the board")
		queue("w2", "wake:child-run-2", "wake", "second finish")
		queue("t2", "trigger:tr:2", "trigger", "check the board")
		queue("p1", "person-1", "", "a person's question")
		queue("w3", "wake:child-run-3", "wake", "a finish after the question")

		// turn: the next promotion starts one more turn; its sent message, found by request id.
		turns := 0
		turn := func(requestID string, left int, started ...string) string {
			t.Helper()
			runs, err := agentExecutions(q, parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range runs {
				if runs[i].State != "succeeded" {
					runs[i].State = "succeeded"
					if err := executionPut(q, &runs[i]); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := agentPromoteOnly(q, parent.ID); err != nil {
				t.Fatal(err)
			}
			turns++
			if runs, err = agentExecutions(q, parent.ID); err != nil || len(runs) != turns {
				t.Fatalf("promotion %d starts one turn, got %d in all (%v): %s", turns, len(runs), err, row(started[0]).Error)
			}
			sent, err := messagesBySession(q, parent.ID, &requestID)
			if err != nil || len(sent) != 1 {
				t.Fatalf("one sent message %s, got %d (%v)", requestID, len(sent), err)
			}
			waiting := 0
			for _, id := range []string{"w1", "t1", "w2", "t2", "p1", "w3"} {
				if m := row(id); m.State == "queued" {
					waiting++
				} else if m.State != "started" || slices.Contains(started, id) && m.ExecutionID != sent[0].ExecutionID {
					t.Fatalf("%s is consumed by its turn, got %s %s", id, m.State, m.ExecutionID)
				}
			}
			if waiting != left {
				t.Fatalf("after %v, %d messages wait, want %d", started, waiting, left)
			}
			return sent[0].Text
		}
		text := turn("fold:w1", 4, "w1", "w2")
		for _, want := range []string{"2 notices", "Entries: 1.", "1. second finish", "\n   - child-run-1: failed. worker_done blocked: no key."} {
			if !strings.Contains(text, want) {
				t.Fatalf("the turn's text lacks %q:\n%s", want, text)
			}
		}
		if strings.Count(text, "Fleet: your session") != 0 {
			t.Fatalf("a child's earlier finish is its result line only:\n%s", text)
		}
		// A repeated send of a folded notice finds its queue row: its run, no conflict, no second delivery.
		again, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &parent.ID, RequestId: ptr("wake:child-run-1"), Text: ptr(row("w1").Text)}, "wake")
		if err != nil || again.execution == nil || again.execution.ID != row("w1").ExecutionID {
			t.Fatalf("a repeated wake answers its run: %v %v", again, err)
		}
		// A trigger message keeps its own turn, text and request id: its readers match them (watch.sql).
		for i, id := range []string{"t1", "t2"} {
			if text := turn("trigger:tr:"+id[1:], 3-i, id); text != "check the board" {
				t.Fatalf("a trigger message keeps its text, got %q", text)
			}
		}
		// A person's message is its own turn, and the wake sent after it does not run before it.
		if text := turn("person-1", 1, "p1"); text != "a person's question" {
			t.Fatalf("a person's message keeps its text, got %q", text)
		}
		if text := turn("wake:child-run-3", 0, "w3"); text != "a finish after the question" {
			t.Fatalf("a single wake keeps its text and request id, got %q", text)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := dispatchStep(ctx, "dispatch.place", func(ctx context.Context) error { return e.app.dispatchRun(ctx, "") }); err != nil {
		t.Fatal(err)
	}
	for child, parent := range map[string]string{
		"dispatch.queued-ids":         "dispatch.place",
		"dispatch.context-read":       "dispatch.place",
		"dispatch.execution-pre-read": "dispatch.place",
		"promote.agent-enqueue":       "promote.enqueue",
	} {
		s, p := spans[child], spans[parent]
		if s == nil || p == nil || s.ParentSpanID != p.SpanID || s.Outcome != obs.OK || len(s.Attrs) != 0 || !obs.Valid(s) {
			t.Fatalf("expected a complete timing span %s under %s, got %+v", child, parent, s)
		}
	}
}

// Risk: a turn that cannot start takes every joined wake with it, and none is tried again.
func TestFailedFoldKeepsJoinedWakes(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		// A profile that is not in the store: the turn cannot start (refreshProfile).
		parent := agentSession{ID: "fold-fails", AgentConfig: []byte(`{"harness":"codex"}`)}
		if err := sessionPut(q, &parent); err != nil {
			return err
		}
		for i, id := range []string{"f1", "f2"} {
			m := agentQueued{ID: id, SessionID: parent.ID, RequestID: "wake:gone-" + id, Text: id, State: "queued", CreatedAt: nowMs() + int64(i), SentBy: "Fleet", Source: "wake"}
			if err := queuedMessagePut(q, &m); err != nil {
				return err
			}
		}
		if err := agentPromoteOnly(q, parent.ID); err != nil {
			return err
		}
		ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &parent.ID})
		if err != nil || len(ms) != 2 {
			t.Fatalf("two queue rows, got %d (%v)", len(ms), err)
		}
		if ms[0].State != "queued" || ms[0].Error == "" {
			t.Fatalf("the oldest wake takes the error and waits, got %s %q", ms[0].State, ms[0].Error)
		}
		if ms[1].State != "queued" || ms[1].Error != "" || ms[1].ExecutionID != "" {
			t.Fatalf("the joined wake stays queued and untouched, got %s %q %s", ms[1].State, ms[1].Error, ms[1].ExecutionID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Risk: a joined wake the dispatch pass found terminal (its board ended) is sent anyway, or a wake of a purged
// execution is shown as a child session's entry.
func TestFoldCancelsTerminalJoinedWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		parent := agentSession{ID: "fold-terminal"}
		if err := sessionPut(q, &parent); err != nil {
			return err
		}
		for i, id := range []string{"c1", "c2", "c3"} {
			m := agentQueued{ID: id, SessionID: parent.ID, RequestID: "wake:gone-" + id, Text: "finish " + id + "\nsecond line", State: "queued", CreatedAt: nowMs() + int64(i), SentBy: "Fleet", Source: "wake"}
			if err := queuedMessagePut(q, &m); err != nil {
				return err
			}
		}
		// A person's message whose steer is unsettled, and a wake sent after it: the wake does not run before it.
		for i, m := range []agentQueued{
			{ID: "s1", RequestID: "person-steer", Text: "a steered question", State: "steering"},
			{ID: "c4", RequestID: "wake:gone-c4", Text: "finish c4", State: "queued", SentBy: "Fleet", Source: "wake"},
		} {
			m.SessionID, m.CreatedAt = parent.ID, nowMs()+10+int64(i)
			if err := queuedMessagePut(q, &m); err != nil {
				return err
			}
		}
		q.wakeTerminal = map[string]bool{"c2": true} // as the dispatch pass reads it before the locks
		defer func() { q.wakeTerminal = nil }()
		if err := agentPromoteOnly(q, parent.ID); err != nil {
			return err
		}
		ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &parent.ID})
		if err != nil || len(ms) != 5 {
			t.Fatalf("five queue rows, got %d (%v)", len(ms), err)
		}
		if ms[0].State != "started" || ms[1].State != "cancelled" || ms[2].State != "started" || ms[1].ExecutionID != "" {
			t.Fatalf("the terminal wake is cancelled, the others start: %s %s %s", ms[0].State, ms[1].State, ms[2].State)
		}
		if ms[3].State != "steering" || ms[4].State != "queued" {
			t.Fatalf("a wake sent after an unsettled steer waits behind it: %s %s", ms[3].State, ms[4].State)
		}
		sent, err := messagesBySession(q, parent.ID, ptr("fold:c1"))
		if err != nil || len(sent) != 1 {
			t.Fatalf("one sent message, got %d (%v)", len(sent), err)
		}
		text := sent[0].Text
		for _, want := range []string{"2 notices", "Entries: 2.", "an entry each: 2.", "1. finish c1\n   second line", "2. finish c3"} {
			if !strings.Contains(text, want) {
				t.Fatalf("the turn's text lacks %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "finish c2") {
			t.Fatalf("a cancelled wake is not sent:\n%s", text)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The pipeline ends after dispatch has observed that its conversation is live.
func TestPipelineEndCancelsQueuedReceiptCorrection(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pipeline, session, correction = "ended-pipeline", "pipeline-session", "late-receipt-correction"
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state) VALUES($1,'pipeline_run','succeeded')`, pipeline)
	lifecycleSQL(t, e, `INSERT INTO session(id,pipeline_run_id) VALUES($1,$2)`, session, pipeline)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		m := agentQueued{ID: correction, SessionID: session, RequestID: lateStartReceiptWake + "child",
			Text: "Corrected receipt", State: "queued", SentBy: "Fleet", Source: "wake"}
		if foldable(m) {
			t.Fatal("a correction must keep its own request identity")
		}
		if err := queuedMessagePut(q, &m); err != nil {
			return err
		}
		if _, err := q.db().BoardCancelQueuedBoardWakesForPipelineRun(q.ctx(), pipeline); err != nil {
			return err
		}
		q.wakeTerminal = map[string]bool{correction: false}
		return agentPromoteOnly(q, session)
	}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM queued_message WHERE id=$1`, correction).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("pipeline termination left the correction in %q: %v", state, err)
	}
}
