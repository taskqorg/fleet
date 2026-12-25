// Package projectdb reads a project's own PostgreSQL database with the credential of an access grant. It is not Fleet's
// database: its statements follow the grant's tables, so they are written here and not in the coordinator's queries.
package projectdb

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Tables logs in at 127.0.0.1:5432 through dial (a forward of the server's OS user, as the gateway uses) and tests the right
// to read each given relation of schema public; refused names those the server refuses by privilege. A table that no longer exists is not
// refused. given nil: tables are those the user can read now.
func Tables(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), user, password, database string, given []string) (tables, refused []string, err error) {
	cfg, err := pgx.ParseConfig("postgres://127.0.0.1:5432/?sslmode=disable")
	if err != nil {
		return nil, nil, err
	}
	cfg.User, cfg.Password, cfg.Database = user, password, database
	cfg.DialFunc = dial
	cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	db, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("log in to database %s as %s: %w", database, user, err)
	}
	defer db.Close(ctx)
	if given == nil {
		rows, err := db.Query(ctx, `SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace
			AND relkind IN ('r', 'p', 'v', 'm', 'f') AND has_any_column_privilege(oid, 'SELECT') ORDER BY 1`)
		if err != nil {
			return nil, nil, err
		}
		tables, err = pgx.AppendRows([]string{}, rows, pgx.RowTo[string])
		return tables, nil, err
	}
	for _, table := range given {
		// The plan checks the right and reads no row: an unreachable foreign table or an empty materialized view is no refusal.
		_, err := db.Exec(ctx, "EXPLAIN SELECT 1 FROM "+pgx.Identifier{"public", table}.Sanitize())
		var pgErr *pgconn.PgError
		switch {
		case errors.As(err, &pgErr) && pgErr.Code == "42501":
			refused = append(refused, table)
		case errors.As(err, &pgErr) && pgErr.Code == "42P01":
		case err != nil:
			return nil, nil, fmt.Errorf("read table %s: %w", table, err)
		}
	}
	return given, refused, nil
}
