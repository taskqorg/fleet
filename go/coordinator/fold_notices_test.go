package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Risk: a parent that was busy or stalled answers every waiting child wake in a model turn of its own, each re-reading
// its whole thread (2026-11-30, C-FLT-592: 131 wakes of 12 children drained as 131 turns, 3-12 hours late).
func TestWaitingNoticesStartOneTurn(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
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
		queue("w1", "wake:child-run-1", "wake", "first finish")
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
		for _, want := range []string{"2 notices", "(1)", "1. second finish", "child-run-1 (state succeeded)"} {
			if !strings.Contains(text, want) {
				t.Fatalf("the turn's text lacks %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "first finish") {
			t.Fatalf("a child's earlier finish is named by id only:\n%s", text)
		}
		// A repeated send of a folded notice finds its queue row: its run, no conflict, no second delivery.
		again, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &parent.ID, RequestId: ptr("wake:child-run-1"), Text: ptr("first finish")}, "wake")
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
}
