// Package projectdb reads a project's own PostgreSQL database with the credential of an access grant. It is not Fleet's
// database: its statements follow the grant's tables, so they are written here and not in the coordinator's queries.
package projectdb

import (
	"context"
	"fmt"
	"net"

	"github.com/jackc/pgx/v5"
)

// Tables logs in at 127.0.0.1:5432 through dial (a forward of the server's OS user, as the gateway uses) and asks whether the
// user may read each given relation of schema public; refused names those the server refuses by privilege. A table that no longer exists is not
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
	// The server's privilege catalog answers, so only a lost right is a refusal: nothing is planned or read.
	rows, err := db.Query(ctx, `SELECT relname::text, has_schema_privilege(relnamespace, 'USAGE') AND has_any_column_privilege(oid, 'SELECT')
		FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p', 'v', 'm', 'f')
		AND ($1::text[] IS NULL OR relname = ANY($1)) ORDER BY 1`, given)
	if err != nil {
		return nil, nil, err
	}
	tables = []string{}
	var table string
	var readable bool
	_, err = pgx.ForEachRow(rows, []any{&table, &readable}, func() error {
		switch {
		case given == nil && readable:
			tables = append(tables, table)
		case given != nil && !readable:
			refused = append(refused, table)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if given != nil {
		tables = given
	}
	return tables, refused, nil
}
