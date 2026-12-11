package main

import (
	"crypto/sha256"
	"fmt"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const pinnedIndexMigrationID = "20261125T2050Z_execution_pinned"

func shippedPinnedIndex(sql string) bool {
	// Only the immutable, shipped statement can use the live jsonb type check.
	// A general exception for this function's spelling could admit an overload.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(sql))) ==
		"a96abcc904bd5469641afce3a8ca50ba8addc26784f4771b1f82e1482c827596"
}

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
					if node.GetFuncCall() != nil {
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
