package main

import (
	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Reuse requires a known non-destructive shape. Opaque statements, callbacks,
// destructive DDL and older binaries must fall back to a fresh snapshot.
func migrationReusesBackup(sql string) bool {
	tree, err := pgquery.Parse(sql)
	if err != nil || len(tree.Stmts) == 0 {
		return false
	}
	for _, raw := range tree.Stmts {
		// Defaults and constraints can call routines that mutate data.
		walk := protorange.Options{}
		safe := true
		if err := walk.Range(raw.Stmt.ProtoReflect(), func(path protopath.Values) error {
			if message, ok := path.Index(-1).Value.Interface().(protoreflect.Message); ok {
				if node, ok := message.Interface().(*pg.Node); ok {
					if call := node.GetFuncCall(); call != nil && !backupSafeFunction(call.Funcname) {
						safe = false
					}
				}
			}
			return nil
		}, nil); err != nil || !safe {
			return false
		}
		switch stmt := raw.Stmt.Node.(type) {
		case *pg.Node_CreateStmt, *pg.Node_IndexStmt, *pg.Node_ViewStmt, *pg.Node_RenameStmt,
			*pg.Node_CreateFunctionStmt, *pg.Node_CreateTrigStmt, *pg.Node_CommentStmt, *pg.Node_GrantStmt:
		case *pg.Node_AlterTableStmt:
			for _, node := range stmt.AlterTableStmt.Cmds {
				switch node.GetAlterTableCmd().GetSubtype() {
				case pg.AlterTableType_AT_AddColumn, pg.AlterTableType_AT_AddConstraint,
					pg.AlterTableType_AT_ColumnDefault, pg.AlterTableType_AT_SetNotNull, pg.AlterTableType_AT_DropNotNull,
					pg.AlterTableType_AT_DropConstraint:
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

func backupSafeFunction(name []*pg.Node) bool {
	// Partial indexes use this PostgreSQL built-in to test a JSON value's type.
	if len(name) == 2 && name[0].GetString_().GetSval() == "pg_catalog" {
		name = name[1:]
	}
	return len(name) == 1 && name[0].GetString_().GetSval() == "jsonb_typeof"
}
