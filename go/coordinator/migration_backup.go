package main

import (
	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// Reuse requires a known non-destructive shape. Opaque statements, callbacks,
// destructive DDL and older binaries must fall back to a fresh snapshot.
func migrationReusesBackup(sql string) bool {
	tree, err := pgquery.Parse(sql)
	if err != nil || len(tree.Stmts) == 0 {
		return false
	}
	for _, raw := range tree.Stmts {
		switch stmt := raw.Stmt.Node.(type) {
		case *pg.Node_CreateStmt, *pg.Node_IndexStmt, *pg.Node_ViewStmt, *pg.Node_RenameStmt,
			*pg.Node_CreateFunctionStmt, *pg.Node_CreateTrigStmt, *pg.Node_CommentStmt, *pg.Node_GrantStmt:
		case *pg.Node_AlterTableStmt:
			for _, node := range stmt.AlterTableStmt.Cmds {
				switch node.GetAlterTableCmd().GetSubtype() {
				case pg.AlterTableType_AT_AddColumn, pg.AlterTableType_AT_AddConstraint,
					pg.AlterTableType_AT_ColumnDefault, pg.AlterTableType_AT_SetNotNull, pg.AlterTableType_AT_DropNotNull:
				default:
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
