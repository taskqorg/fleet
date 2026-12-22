package main

import (
	"context"
	"log"
	"time"
)

// Rows that migrations saved (migrations/README.md, "Existing data") are kept for 7 days. The database function holds
// that limit: this role cannot read or delete the table itself.
func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "migration-saved-rows", time.Hour, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				n, err := q.db().MigrationSavedRowPrune(q.ctx())
				if n > 0 {
					log.Printf("migration saved rows: removed %d older than 7 days", n)
				}
				return err
			})
		})
	})
}
