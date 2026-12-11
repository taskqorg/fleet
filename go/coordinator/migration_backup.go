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
					if call := node.GetFuncCall(); call != nil && !backupSafeIndexFunction(raw.Stmt.GetIndexStmt(), call) {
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

func backupSafeIndexFunction(index *pg.IndexStmt, call *pg.FuncCall) bool {
	// execution.definitions is a known jsonb column. An untyped or unrelated
	// argument could resolve to a different overload of the same function.
	relation := index.GetRelation()
	if relation.GetRelname() != "execution" || (relation.GetSchemaname() != "" && relation.GetSchemaname() != "public") ||
		len(call.Args) != 1 {
		return false
	}
	fields := call.Args[0].GetColumnRef().GetFields()
	if len(fields) != 1 || fields[0].GetString_().GetSval() != "definitions" {
		return false
	}
	name := call.Funcname
	if len(name) == 2 && name[0].GetString_().GetSval() == "pg_catalog" {
		name = name[1:]
	}
	return len(name) == 1 && name[0].GetString_().GetSval() == "jsonb_typeof"
}
