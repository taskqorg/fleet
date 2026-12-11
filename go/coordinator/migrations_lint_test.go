package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Requirement: migration SQL obeys the runner's transaction and visibility rules.
// Risk: a file breaks startup or writes every row under the runner's full RLS scope.
func TestMigrationLint(t *testing.T) {
	// Released migrations are immutable. Each exception matches one exact finding.
	exceptions := map[string]bool{
		"20261125T1958Z_bot_conversation_activity: statement 3: use plain SQL so the migration can be linted": true,
		"20261125T2144Z_bot_run_into_execution: statement 17: DELETE needs an explicit WHERE clause":          true,
		"20261125T2144Z_drop_work_item_threads: statement 2: use plain SQL so the migration can be linted":    true,
		"20261125T2145Z_telegram_dm_conversation: statement 2: use plain SQL so the migration can be linted":  true,
		"20261126T1537Z_problem: statement 9: use plain SQL so the migration can be linted":                   true,
	}
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[timestampedMigrationStart(t, ms):] {
		findings, err := lintMigration(m.body)
		if err != nil {
			t.Errorf("migrations/%s.sql: %v", m.id, err)
			continue
		}
		for _, finding := range findings {
			key := m.id + ": " + finding
			if exceptions[key] {
				delete(exceptions, key)
				continue
			}
			t.Errorf("migrations/%s.sql: %s", m.id, finding)
		}
	}
	if len(exceptions) > 0 {
		t.Errorf("stale migration lint exceptions: %v", slices.Sorted(maps.Keys(exceptions)))
	}
}

func TestMigrationLintStatements(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		want string
	}{
		{"transaction control", "COMMIT;", "let the migration runner manage the transaction"},
		{"concurrent create", "CREATE UNIQUE INDEX\nCONCURRENTLY i ON x(id);", "CREATE INDEX CONCURRENTLY cannot run inside the migration transaction"},
		{"concurrent drop", "DROP INDEX CONCURRENTLY IF EXISTS i;", "DROP INDEX CONCURRENTLY cannot run inside the migration transaction"},
		{"concurrent reindex", "REINDEX TABLE CONCURRENTLY x;", "omit the CONCURRENTLY option from REINDEX inside a migration"},
		{"vacuum", "VACUUM (ANALYZE) x;", "VACUUM cannot run inside the migration transaction"},
		{"opaque block", "DO $$ BEGIN DELETE FROM x; END $$;", "use plain SQL so the migration can be linted"},
		{"unscoped update", "UPDATE x SET value = (SELECT value FROM y WHERE id = 1);", "UPDATE needs an explicit WHERE clause"},
		{"unscoped CTE", "WITH d AS (DELETE FROM x RETURNING id) SELECT * FROM d WHERE id = 1;", "DELETE needs an explicit WHERE clause"},
		{"truncate", "TRUNCATE x;", "replace TRUNCATE with DELETE and an explicit WHERE clause"},
		{"transactional DDL", "ALTER TABLE x ADD COLUMN y int; CREATE INDEX i ON x(y); REINDEX TABLE x; ANALYZE x;", ""},
		{"reusable additive migration", "-- fleet: backup-reuse\nALTER TABLE x ADD COLUMN y int;", ""},
		{"reusable deleting CTE", "-- fleet: backup-reuse\nWITH d AS (DELETE FROM x WHERE id = 1 RETURNING id) SELECT * FROM d;", "a data-deleting migration cannot declare backup-reuse"},
		{"reusable drop column", "-- fleet: backup-reuse\nALTER TABLE x DROP COLUMN y;", "a data-deleting migration cannot declare backup-reuse"},
		{"scoped CTE", "WITH d AS (DELETE FROM x WHERE id = 1 RETURNING id) SELECT * FROM d;", ""},
		{"literal and comment", "/* COMMIT; */ UPDATE x SET value = $$DELETE FROM x;$$ WHERE id = 1;", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []string
			if tc.want != "" {
				want = []string{"statement 1: " + tc.want}
			}
			got, err := lintMigration(tc.sql)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("lintMigration(%q) = %q, %v; want %q", tc.sql, got, err, want)
			}
		})
	}
	if _, err := lintMigration("ALTER TABLE ;"); err == nil {
		t.Fatal("malformed SQL passed migration lint")
	}
}

func lintMigration(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, err
	}
	reuse := strings.HasPrefix(sql, "-- fleet: backup-reuse\n")
	var findings []string
	for i, stmt := range tree.Stmts {
		walk := protorange.Options{Stable: true}
		err := walk.Range(stmt.ProtoReflect(), func(path protopath.Values) error {
			if message, ok := path.Index(-1).Value.Interface().(protoreflect.Message); ok {
				node, ok := message.Interface().(*pg.Node)
				if !ok {
					return nil
				}
				finding := migrationLintFinding(node)
				if finding == "" && reuse && migrationDeletesData(node) {
					finding = "a data-deleting migration cannot declare backup-reuse"
				}
				if finding != "" {
					findings = append(findings, fmt.Sprintf("statement %d: %s", i+1, finding))
				}
			}
			return nil
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	return findings, nil
}

func migrationLintFinding(node *pg.Node) string {
	switch stmt := node.Node.(type) {
	case *pg.Node_TransactionStmt:
		return "let the migration runner manage the transaction"
	case *pg.Node_IndexStmt:
		if stmt.IndexStmt.Concurrent {
			return "CREATE INDEX CONCURRENTLY cannot run inside the migration transaction"
		}
	case *pg.Node_DropStmt:
		if stmt.DropStmt.Concurrent {
			return "DROP INDEX CONCURRENTLY cannot run inside the migration transaction"
		}
	case *pg.Node_ReindexStmt:
		for _, option := range stmt.ReindexStmt.Params {
			if option.GetDefElem().GetDefname() == "concurrently" {
				return "omit the CONCURRENTLY option from REINDEX inside a migration"
			}
		}
	case *pg.Node_VacuumStmt:
		if stmt.VacuumStmt.IsVacuumcmd {
			return "VACUUM cannot run inside the migration transaction"
		}
	case *pg.Node_DoStmt:
		return "use plain SQL so the migration can be linted"
	case *pg.Node_UpdateStmt:
		if stmt.UpdateStmt.WhereClause == nil {
			return "UPDATE needs an explicit WHERE clause"
		}
	case *pg.Node_DeleteStmt:
		if stmt.DeleteStmt.WhereClause == nil {
			return "DELETE needs an explicit WHERE clause"
		}
	case *pg.Node_TruncateStmt:
		return "replace TRUNCATE with DELETE and an explicit WHERE clause"
	}
	return ""
}

// Direct deletion can be detected statically. Review of the declaration also
// covers indirect effects such as functions, triggers and cascades.
func migrationDeletesData(node *pg.Node) bool {
	switch stmt := node.Node.(type) {
	case *pg.Node_DeleteStmt, *pg.Node_TruncateStmt:
		return true
	case *pg.Node_DropStmt:
		switch stmt.DropStmt.RemoveType {
		case pg.ObjectType_OBJECT_TABLE, pg.ObjectType_OBJECT_SCHEMA, pg.ObjectType_OBJECT_MATVIEW,
			pg.ObjectType_OBJECT_FOREIGN_TABLE:
			return true
		}
	case *pg.Node_AlterTableCmd:
		return stmt.AlterTableCmd.Subtype == pg.AlterTableType_AT_DropColumn
	}
	return false
}
