package main

import (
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
		for _, id := range []string{"child-run-1", "child-run-2"} {
			x := agentExecution{ID: id, ExecutionID: id, SessionID: child.ID, State: "succeeded", CreatedAt: nowMs()}
			if err := executionPut(q, &x); err != nil {
				return err
			}
		}
		queue("w1", "wake:child-run-1", "wake", "first finish")
		queue("t1", "trigger:tr:1", "trigger", "check the board")
		queue("p1", "person-1", "", "a person's question")
		queue("w2", "wake:child-run-2", "wake", "second finish")
		queue("t2", "trigger:tr:2", "trigger", "check the board")

		if err := agentPromoteOnly(q, parent.ID); err != nil {
			return err
		}
		runs, err := agentExecutions(q, parent.ID)
		if err != nil || len(runs) != 1 {
			t.Fatalf("the waiting notices start one turn, got %d (%v): %s", len(runs), err, row("w1").Error)
		}
		for _, id := range []string{"w1", "t1", "w2", "t2"} {
			if m := row(id); m.State != "started" || m.ExecutionID != runs[0].ID {
				t.Fatalf("%s is consumed by the one turn, got %s %s", id, m.State, m.ExecutionID)
			}
		}
		if m := row("p1"); m.State != "queued" {
			t.Fatalf("a person's message waits for a turn of its own, got %s", m.State)
		}
		sent, err := messagesBySession(q, parent.ID, nil)
		if err != nil || len(sent) != 1 {
			t.Fatalf("one sent message, got %d (%v)", len(sent), err)
		}
		text := sent[0].Text
		for _, want := range []string{"4 notices", "1. second finish", "child-run-1", "2. check the board (sent 2 times)"} {
			if !strings.Contains(text, want) {
				t.Fatalf("the turn's text lacks %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "first finish") || strings.Contains(text, "a person's question") {
			t.Fatalf("a child's earlier finish is named by id only, and a person's text stays out:\n%s", text)
		}
		// A repeated send of a folded notice finds its queue row: no conflict, no second delivery.
		if _, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &parent.ID, RequestId: ptr("wake:child-run-1"), Text: ptr("first finish")}, "wake"); err != nil {
			t.Fatalf("a repeated wake: %v", err)
		}
		if ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &parent.ID}); err != nil || len(ms) != 5 {
			t.Fatalf("a repeated wake adds no message, got %d (%v)", len(ms), err)
		}

		runs[0].State = "succeeded"
		if err := executionPut(q, &runs[0]); err != nil {
			return err
		}
		if err := agentPromoteOnly(q, parent.ID); err != nil {
			return err
		}
		sent, err = messagesBySession(q, parent.ID, ptr("person-1"))
		if err != nil || len(sent) != 1 || sent[0].Text != "a person's question" {
			t.Fatalf("the person's message starts its own turn with its own text, got %v (%v)", sent, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
