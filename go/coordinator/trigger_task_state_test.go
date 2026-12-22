package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Requirement: a task change wakes a trigger only when it changed the task's state, pause or wait; an edit that kept the
// state (title, link, dependency) does not. Risk (2026-11-26): 23 of HAL0's 55 task wakes repeated "task X now
// in_progress" for edits that changed nothing it watches.
func TestTaskWatchStateOnlyStateChanges(t *testing.T) {
	sockDir, port, _ := ensureTestPostgres(t)
	name := fmt.Sprintf("fleet_go_test_%d_%d", os.Getpid(), testDBSeq.Add(1))
	cloneTestDB(t, name)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, fmt.Sprintf("postgresql://fleet@/%s?host=%s&port=%d", name, sockDir, port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "SET fleet.project_ids = '*'"); err != nil {
		t.Fatal(err)
	}
	seqsAfter := func(sql string) []int64 {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(ctx, "SELECT seq FROM change WHERE kind='task' AND id='t1' AND xid=pg_current_xact_id()")
		if err != nil {
			t.Fatal(err)
		}
		seqs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return seqs
	}
	q := db.New(conn)
	// A write can also produce derived rows for the same task in the same transaction.
	for _, c := range []struct {
		sql        string
		want       int
		needsStart bool
	}{
		{"INSERT INTO task(id, title) VALUES ('t1', 'one')", 1, false},
		{"UPDATE task SET title='two' WHERE id='t1'", 0, false},
		{"UPDATE task SET wait_reason='worker start refused' WHERE id='t1'", 1, true},
		{"UPDATE task SET state='in_progress', wait_reason=NULL WHERE id='t1'", 1, false},
		{"UPDATE task SET title='three' WHERE id='t1'", 0, false},
	} {
		changed := 0
		for _, seq := range seqsAfter(c.sql) {
			r, err := q.TaskWatchState(ctx, db.TaskWatchStateParams{Seq: seq, ID: "t1"})
			if err != nil {
				t.Fatal(err)
			}
			if r.StateChanged {
				changed++
			}
			if r.NeedsStart != c.needsStart {
				t.Errorf("%s: needsStart %v, want %v", c.sql, r.NeedsStart, c.needsStart)
			}
		}
		if changed != c.want {
			t.Errorf("%s: %d state changes, want %d", c.sql, changed, c.want)
		}
	}
}

// Requirement: a task entering in_progress, or queued when Fleet starts it itself, wakes nobody; a queued task that
// needs a start and every other state (a new one included) does.
func TestTaskStateWakes(t *testing.T) {
	for _, c := range []struct {
		state      string
		needsStart bool
		want       bool
	}{
		{"queued", false, false}, {"queued", true, true}, {"in_progress", false, false}, {"in_progress", true, false},
		{"waiting", false, true}, {"held", false, true}, {"paused", false, true}, {"completed", false, true},
		{"failed", false, true}, {"cancelled", false, true}, {"new_state", false, true},
	} {
		if got := taskStateWakes(c.state, c.needsStart); got != c.want {
			t.Errorf("taskStateWakes(%q, %v) = %v, want %v", c.state, c.needsStart, got, c.want)
		}
	}
}

// T-FLT-822: backlog pages can show a historical wait long after the task
// closes. Neither an already delivered wait nor a later superseded wait
// should wake the target, even after the PM's debounce window. The PM bot is the target: a PM session reaches the
// same focus pass and differs only in the send, which the live check covers.
func TestFocusPassSkipsTerminalTaskWaits(t *testing.T) {
	for _, target := range []string{"botId"} {
		t.Run(target, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			owner := e.ownerHeaders()
			targetID := newID()
			if target == "sessionId" {
				var session contract.SessionStartReply
				e.opInto(t, "session_start", doc{"projectId": "specq", "profileId": "pm", "requestId": newID()}, owner, &session)
				targetID = session.SessionId
			} else {
				var bot contract.BotSettingsSaveReply
				e.opInto(t, "bot_settings_save", doc{"botId": targetID, "projectId": "specq", "baseRevision": 0,
					"settings": doc{"name": "Focus watcher", "purpose": "Check focus changes", "profileId": "pm"}}, owner, &bot)
			}
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES
				('closing','specq','Closing','in_progress'), ('other','specq','Other','in_progress')`)
			id := newID()
			var saved contract.TriggerSaveReply
			e.opInto(t, "trigger_save", doc{"id": id, target: targetID, "baseRevision": 0,
				"settings": doc{"name": "Focus changes", "when": "every", "everyMs": 120000, "enabled": true,
					"ifChanged": []string{"task", "question", "execution"}}}, owner, &saved)
			cursor := func() int64 {
				t.Helper()
				var seq int64
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT change_cursor FROM trigger WHERE id=$1", id).Scan(&seq); err != nil {
					t.Fatal(err)
				}
				return seq
			}
			readWakes := func() []string {
				t.Helper()
				rows, err := e.ownerStore.pool.Query(e.ctx, `
					SELECT text FROM message WHERE payload->>'triggerId' = $1
					UNION ALL
					SELECT text FROM queued_message WHERE payload->>'triggerId' = $1 AND state = 'queued'`, id)
				if err != nil {
					t.Fatal(err)
				}
				lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					t.Fatal(err)
				}
				return lines
			}
			next := time.Now().Add(3 * time.Minute)
			pass := func() {
				t.Helper()
				if err := triggerPass(e.ctx, e.app, next); err != nil {
					t.Fatal(err)
				}
				next = next.Add(3 * time.Minute)
			}
			start := cursor()
			lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='first wait' WHERE id='closing'`)
			pass()
			first := readWakes()
			if len(first) != 1 || !strings.Contains(first[0], "task closing now waiting") {
				t.Fatalf("fresh wait receipts = %q", first)
			}

			fillPage := func() {
				t.Helper()
				lifecycleSQL(t, e, `INSERT INTO change(kind,id,project_id,op)
					SELECT 'activity', n::text, 'specq', 'I' FROM generate_series(1,499) n`)
			}
			fillPage()
			lifecycleSQL(t, e, `UPDATE task SET wait_reason='second wait' WHERE id='closing'`)
			fillPage()
			lifecycleSQL(t, e, `UPDATE task SET state='completed', wait_reason=NULL WHERE id='closing'`)
			lifecycleSQL(t, e, `INSERT INTO question(id,task_id,project_id,kind,state,text,asked_by)
				VALUES ('still-open','closing','specq','operator_decision','open','A distinct question',$1)`, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,project_id,kind,state,observation,problem)
				VALUES ('failed-run','closing','specq','agent_run','failed','confirmed','A distinct failure')`)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='fresh unrelated wait' WHERE id='other'`)

			// Force the retained receipt and both historical rows to be reconsidered,
			// as when a shared scan or a retry begins at an earlier cursor.
			lifecycleSQL(t, e, `UPDATE trigger SET change_cursor=$2 WHERE id=$1`, id, start)
			last := start
			for page := 1; page <= 2; page++ {
				pass()
				if got := readWakes(); len(got) != 1 {
					t.Fatalf("stale page %d woke the target: %q", page, got)
				}
				consumed := cursor()
				if consumed == last {
					t.Fatalf("cursor stalled at %d on stale page %d", last, page)
				}
				last = consumed
			}
			pass()
			wakes := readWakes()
			if len(wakes) != 3 {
				t.Fatalf("expected the original wait and two new subject wakes, got %q", wakes)
			}
			for _, line := range wakes {
				if strings.Contains(line, "task closing now completed") {
					if strings.Contains(line, "task closing now waiting") ||
						!strings.Contains(line, "question still-open on task closing") ||
						!strings.Contains(line, "execution failed-run failed") {
						t.Fatalf("completion subject lost or included stale signals: %q", line)
					}
				}
			}
			all := strings.Join(wakes, "\n")
			for _, signal := range []string{"task closing now completed", "task other now waiting"} {
				if !strings.Contains(all, signal) {
					t.Errorf("missing %q in %q", signal, wakes)
				}
			}
		})
	}
}
