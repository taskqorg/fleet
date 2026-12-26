package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkIdleJournal(b *testing.B) {
	db, err := openJournal(filepath.Join(b.TempDir(), "journal.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })

	b.Run("transfer", func(b *testing.B) {
		// Keep terminal rows to model a long-lived host with no runnable work.
		_, err := db.Exec(`WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n<100000)
			INSERT INTO transfers(id,kind,body,state,created_at)
			SELECT 'transfer-'||n,'upload',?,'done',n FROM rows`, enc(M{"padding": strings.Repeat("x", 1024)}))
		if err != nil {
			b.Fatal(err)
		}
		for b.Loop() {
			var id, kind, body string
			var attempts int64
			err := nextTransfer(db, "kind='verify'", 0).Scan(&id, &kind, &body, &attempts)
			if !errors.Is(err, sql.ErrNoRows) {
				b.Fatalf("idle transfer query = %v, want no rows", err)
			}
		}
	})

	b.Run("activeExecutions", func(b *testing.B) {
		_, err := db.Exec(`WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n<10000)
			INSERT INTO commands(id,body,terminal)
			SELECT 'command-'||n,?,1 FROM rows`, enc(M{"executionId": "finished", "padding": strings.Repeat("x", 12*1024)}))
		if err != nil {
			b.Fatal(err)
		}
		e := &executor{db: db}
		for b.Loop() {
			if len(e.activeExecutions(b.Context())) != 0 {
				b.Fatal("finished command reported as active")
			}
		}
	})

	// A day without the coordinator: one span batch a minute (62 KB measured on owner-mac, 2026-12-23). The outbox is
	// scanned every 100 ms and read for every poll.
	b.Run("spans of a day", func(b *testing.B) {
		body := enc(M{"batchId": "b", "spans": []M{{"name": strings.Repeat("x", 62_000)}}})
		_, err := db.Exec(`WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n<1440)
			INSERT INTO outbox(route,body) SELECT ?,? FROM rows`, spansRoute, body)
		if err != nil {
			b.Fatal(err)
		}
		b.Run("scan", func(b *testing.B) {
			for b.Loop() {
				noErr(b, scanOutbox(db, func(outboxRow) {}))
			}
		})
		b.Run("snapshot", func(b *testing.B) {
			for b.Loop() {
				if s, err := outboxSnapshot(b.Context(), db); err != nil || s.Depth != 1440 {
					b.Fatal(s, err)
				}
			}
		})
		b.Run("trim", func(b *testing.B) {
			for b.Loop() {
				noErr(b, queueSpanBatches(db, nil, spanOutboxBytes))
			}
		})
		b.Run("next", func(b *testing.B) {
			for b.Loop() {
				_, _, err := nextSpanBatch(db)
				noErr(b, err)
			}
		})
		b.Run("updateIdle", func(b *testing.B) {
			noErr(b, queue(db, "/r", M{"executionId": "x"}))
			e := &executor{db: db}
			for b.Loop() {
				_, err := e.updateIdle(b.Context())
				noErr(b, err)
			}
			_, err := db.Exec("DELETE FROM outbox WHERE route='/r'")
			noErr(b, err)
		})
	})
}
