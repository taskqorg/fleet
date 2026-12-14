package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestSessionViewQueuePositionOrder(t *testing.T) {
	e := openTestCoordinator(t, false)
	base := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		setupSQL  string
		wantOrder map[string]any // id -> expected int position or nil
	}{
		{
			name: "person ahead of earlier fleet trigger wake",
			setupSQL: `
				INSERT INTO queued_message (id, project_id, session_id, request_id, text, state, sent_by, source, created_at)
				VALUES
					('qm-trigger', 'a', $1, 'req-1', 'wake', 'queued', 'Fleet', 'trigger', $2),
					('qm-person',  'a', $1, 'req-2', 'hi',   'queued', 'owner@example.com', 'chat', $3);
			`,
			wantOrder: map[string]any{"qm-person": float64(1), "qm-trigger": float64(2)},
		},
		{
			name: "earlier created_at ahead of lower seq in same priority group",
			setupSQL: `
				INSERT INTO queued_message (id, project_id, session_id, request_id, text, state, sent_by, source, created_at)
				VALUES
					('qm-later-ts',   'a', $1, 'req-1', 'second', 'queued', 'owner@example.com', 'chat', $3),
					('qm-earlier-ts', 'a', $1, 'req-2', 'first',  'queued', 'owner@example.com', 'chat', $2);
			`,
			wantOrder: map[string]any{"qm-earlier-ts": float64(1), "qm-later-ts": float64(2)},
		},
		{
			name: "non-queued rows get null position and do not shift queued positions",
			setupSQL: `
				INSERT INTO queued_message (id, project_id, session_id, request_id, text, state, sent_by, source, created_at)
				VALUES
					('qm-done',    'a', $1, 'req-1', 'done',   'started',   'owner@example.com', 'chat', $2),
					('qm-cancel',  'a', $1, 'req-2', 'cancel', 'cancelled', 'owner@example.com', 'chat', $2),
					('qm-queued1', 'a', $1, 'req-3', 'q1',     'queued',    'owner@example.com', 'chat', $3);
			`,
			wantOrder: map[string]any{"qm-done": nil, "qm-cancel": nil, "qm-queued1": float64(1)},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sid := "sess-qpos-" + string(rune('a'+i))
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if _, err := q.tx.Exec(q.ctx(), `INSERT INTO session (id, project_id, title) VALUES ($1, 'a', 'Queue Order')`, sid); err != nil {
					return err
				}
				_, err := q.tx.Exec(q.ctx(), tc.setupSQL, sid, base, base.Add(time.Second))
				return err
			}); err != nil {
				t.Fatalf("seed %s: %v", tc.name, err)
			}
			var view sessionQueues
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				var err error
				view, err = sessionView(q, sid)
				return err
			}); err != nil {
				t.Fatalf("sessionView: %v", err)
			}
			if len(view.Queued) != len(tc.wantOrder) {
				t.Fatalf("queued count = %d, want %d", len(view.Queued), len(tc.wantOrder))
			}
			for _, item := range view.Queued {
				var id string
				_ = json.Unmarshal(item["id"], &id)
				var pos any
				_ = json.Unmarshal(item["position"], &pos)
				if want := tc.wantOrder[id]; pos != want {
					t.Fatalf("row %s: position = %#v, want %#v", id, pos, want)
				}
			}
		})
	}
}

func TestFocusSetPreservesSessionColumnsAndPayload(t *testing.T) {
	e := openTestCoordinator(t, false)
	sid := "sess-focus-lock"
	tid := "task-focus-attached"
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), `INSERT INTO task (id, project_id, title, state) VALUES ($1, 'a', 'Attached Task', 'in_progress')`, tid); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(),
			`INSERT INTO session (id, project_id, task_id, title, directed_by, payload) VALUES ($1, 'a', $2, 'Keep Title', $3, '{"nativeSessionId":"nat-1"}'::jsonb)`,
			sid, tid, testOwnerEmail)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Verify opLocks routes focus_set onto session:<id> (off GLOBAL) and falls back on empty sessionId.
	if got := opLocks["focus_set"](json.RawMessage(`{"sessionId":"` + sid + `"}`)); got != "session:"+sid {
		t.Fatalf("opLocks[focus_set] = %q, want %q", got, "session:"+sid)
	}
	if got := opLocks["focus_set"](json.RawMessage(`{}`)); got != "" {
		t.Fatalf("opLocks[focus_set] empty = %q, want empty", got)
	}

	var reply contract.FocusSetReply
	e.opInto(t, "focus_set", map[string]any{"sessionId": sid, "projectIds": "*"}, e.ownerHeaders(), &reply)
	if reply.SessionId != sid || string(reply.Focus.ProjectIds) != `"*"` {
		t.Fatalf("focus_set reply = %+v", reply)
	}

	var taskID, title, nativeID, focus string
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		return q.tx.QueryRow(q.ctx(),
			`SELECT coalesce(task_id,''), coalesce(title,''), coalesce(payload->>'nativeSessionId',''), coalesce(payload->'focus'->>'projectIds','') FROM session WHERE id=$1`,
			sid).Scan(&taskID, &title, &nativeID, &focus)
	}); err != nil {
		t.Fatalf("readback: %v", err)
	}
	if taskID != tid || title != "Keep Title" || nativeID != "nat-1" {
		t.Fatalf("focus_set clobbered session fields: task_id=%q title=%q nativeSessionId=%q", taskID, title, nativeID)
	}
}

func TestSessionsByStartRequestUsesPartialIndexes(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `
		INSERT INTO session (id, project_id, payload)
		SELECT 'sr-filler-' || i, 'a', jsonb_build_object('startRequest', 'req-filler-' || i, 'pad', repeat('x', 400))
		FROM generate_series(1, 2000) i;
		INSERT INTO session (id, project_id, payload)
		VALUES
			('sr-direct', 'a', '{"startRequest":"req-direct-1"}'::jsonb),
			('sr-alias',  'a', '{"startRequest":"req-other","startAliases":["req-alias-1","req-alias-2"]}'::jsonb);
		ANALYZE session;
	`)

	cases := []struct {
		name    string
		req     string
		wantIDs []string
	}{
		{name: "direct startRequest match", req: "req-direct-1", wantIDs: []string{"sr-direct"}},
		{name: "alias startAliases match", req: "req-alias-2", wantIDs: []string{"sr-alias"}},
		{name: "no match", req: "req-missing", wantIDs: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rows []db.Session
			var plan []string
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				var err error
				rows, err = q.db().SessionsByStartRequest(q.ctx(), tc.req)
				if err != nil {
					return err
				}
				rs, err := q.tx.Query(q.ctx(), `EXPLAIN SELECT * FROM session
					WHERE start_request = $1::text
					   OR (has_start_aliases AND payload->'startAliases' @> jsonb_build_array($1::text))
					ORDER BY seq`, tc.req)
				if err != nil {
					return err
				}
				defer rs.Close()
				for rs.Next() {
					var line string
					if err := rs.Scan(&line); err != nil {
						return err
					}
					plan = append(plan, line)
				}
				return rs.Err()
			}); err != nil {
				t.Fatalf("query/explain: %v", err)
			}
			if len(rows) != len(tc.wantIDs) {
				t.Fatalf("rows = %d, want %d", len(rows), len(tc.wantIDs))
			}
			for i, want := range tc.wantIDs {
				if rows[i].ID != want {
					t.Fatalf("row[%d].ID = %q, want %q", i, rows[i].ID, want)
				}
			}
			joined := strings.Join(plan, "\n")
			if strings.Contains(joined, "Seq Scan on session") {
				t.Fatalf("expected index plan without Seq Scan:\n%s", joined)
			}
			if !strings.Contains(joined, "session_start_request") || !strings.Contains(joined, "session_has_start_aliases") {
				t.Fatalf("expected both partial indexes in plan:\n%s", joined)
			}
		})
	}
}
