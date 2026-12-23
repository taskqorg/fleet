package main

import (
	"context"
	"errors"
	"os"
	"time"

	"fleet/coordinator/db"
)

// threadBlockIndexes: event_blocks_one holds the row-security columns too, so a count of one-block events reads the
// index alone; the few events with more blocks are read for their number.
var threadBlockIndexes = []struct{ name, on string }{
	{"event_blocks_one", "ON event(execution_id) INCLUDE (project_id, session_id, tombstoned_at) WHERE NOT delta AND " + eventBlockCount + " = 1"},
	{"event_blocks_many", "ON event(execution_id) WHERE NOT delta AND " + eventBlockCount + " > 1"},
}

// eventBlockCount is written as ThreadTotal (queries/threads.sql) writes it: the planner matches the index by it.
const eventBlockCount = "jsonb_array_length(coalesce(payload->'data'->'fleetNormalized'->'blocks','[]'::jsonb))"

// The block counts of events are stored in two partial indexes, which PostgreSQL keeps exact on every write. They are
// built after start, concurrently: the build reads every event's payload (minutes on production) and must not hold
// event writes or a release's start. Until then thread totals are right and slow.
func init() {
	onStart(func(ctx context.Context, _ *App) {
		url := os.Getenv("FLEET_MIGRATION_DATABASE_URL")
		if url == "" {
			url = os.Getenv("FLEET_DATABASE_URL")
		}
		if url == "" {
			return
		}
		untilDone(ctx, "thread-block-indexes", time.Minute, func(ctx context.Context) error { return buildThreadBlockIndexes(ctx, url) })
	})
}

// buildThreadBlockIndexes builds the missing indexes as the owner role, one builder at a time. A build a restart
// interrupted left an invalid index: it is dropped and built again.
func buildThreadBlockIndexes(ctx context.Context, url string) error {
	conn, err := connectMigration(ctx, url)
	if err != nil {
		return err
	}
	defer closeMigration(conn) // releases the session lock
	d := db.New(conn)
	// Only tried: a session waiting for the lock holds a snapshot the other builder's concurrent build waits for.
	locked, err := d.ThreadBlockIndexLock(ctx)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("another coordinator is building them")
	}
	// The migration connection bounds its statements; a concurrent build takes minutes and waits for older transactions.
	if err := d.ThreadBlockIndexTimeouts(ctx); err != nil {
		return err
	}
	for _, index := range threadBlockIndexes {
		valid, err := d.ThreadBlockIndexValid(ctx, index.name)
		if err != nil {
			return err
		}
		if valid {
			continue
		}
		// DROP and CREATE INDEX CONCURRENTLY run outside a transaction, each alone.
		if _, err := conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+index.name); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "CREATE INDEX CONCURRENTLY "+index.name+" "+index.on); err != nil {
			return err
		}
	}
	return nil
}
