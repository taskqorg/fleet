package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"fleet/coordinator/db"
)

// indexFS holds the DDL of the indexes built outside the migrations: one file per index, named after it, its statements
// split at a semicolon that ends a line. Each runs alone, as CONCURRENTLY requires.
//
//go:embed indexes
var indexFS embed.FS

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
	files, err := fs.Glob(indexFS, "indexes/*.sql")
	if err != nil {
		return err
	}
	for _, file := range files {
		valid, err := d.ThreadBlockIndexValid(ctx, strings.TrimSuffix(path.Base(file), ".sql"))
		if err != nil {
			return err
		}
		if valid {
			continue
		}
		ddl, err := indexFS.ReadFile(file)
		if err != nil {
			return err
		}
		for _, statement := range strings.SplitAfter(string(ddl), ";\n") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err := conn.Exec(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}
