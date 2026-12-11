package main

import (
	"errors"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Reuse is automatic for simple additive DDL. Other safe changes require a
// declaration, with direct deletions checked here as well as in migration lint.
func migrationBackupReusable(sql string) bool {
	tree, err := pgquery.Parse(sql)
	if err != nil || len(tree.Stmts) == 0 {
		return false
	}
	declared := strings.HasPrefix(sql, "-- fleet: backup-reuse\n")
	for _, stmt := range tree.Stmts {
		if !declared {
			if !migrationAddsDataOnly(stmt.Stmt) {
				return false
			}
			continue
		}
		err := (protorange.Options{}).Range(stmt.ProtoReflect(), func(path protopath.Values) error {
			if message, ok := path.Index(-1).Value.Interface().(protoreflect.Message); ok {
				if node, ok := message.Interface().(*pg.Node); ok && migrationDeletesData(node) {
					return errors.New("data-deleting migration")
				}
			}
			return nil
		}, nil)
		if err != nil {
			return false
		}
	}
	return true
}

func migrationAddsDataOnly(node *pg.Node) bool {
	switch stmt := node.Node.(type) {
	case *pg.Node_CreateStmt:
		return true
	case *pg.Node_IndexStmt:
		return stmt.IndexStmt.WhereClause == nil && stmt.IndexStmt.ExcludeOpNames == nil &&
			simpleIndexColumns(stmt.IndexStmt.IndexParams)
	case *pg.Node_AlterTableStmt:
		for _, command := range stmt.AlterTableStmt.Cmds {
			alter := command.GetAlterTableCmd()
			if alter == nil || alter.Subtype != pg.AlterTableType_AT_AddColumn {
				return false
			}
			column := alter.Def.GetColumnDef()
			if column == nil || (column.RawDefault != nil && !literalBackupDefault(column.RawDefault)) {
				return false
			}
			for _, item := range column.Constraints {
				constraint := item.GetConstraint()
				if constraint == nil {
					return false
				}
				switch constraint.Contype {
				case pg.ConstrType_CONSTR_DEFAULT:
					if !literalBackupDefault(constraint.RawExpr) {
						return false
					}
				case pg.ConstrType_CONSTR_NULL, pg.ConstrType_CONSTR_NOTNULL:
				default:
					return false
				}
			}
		}
		return true
	}
	return false
}

// Constant casts to built-in types cannot run user migration functions.
func literalBackupDefault(expr *pg.Node) bool {
	if expr.GetAConst() != nil {
		return true
	}
	cast := expr.GetTypeCast()
	if cast == nil || !literalBackupDefault(cast.Arg) {
		return false
	}
	names := cast.TypeName.GetNames()
	if len(names) == 2 && names[0].GetString_().GetSval() == "pg_catalog" {
		names = names[1:]
	}
	if len(names) != 1 {
		return false
	}
	switch names[0].GetString_().GetSval() {
	case "bool", "int2", "int4", "int8", "numeric", "float4", "float8", "text", "varchar",
		"json", "jsonb", "uuid", "date", "time", "timetz", "timestamp", "timestamptz", "interval", "bytea":
		return true
	}
	return false
}

func simpleIndexColumns(columns []*pg.Node) bool {
	for _, column := range columns {
		index := column.GetIndexElem()
		if index == nil || index.Name == "" || index.Expr != nil {
			return false
		}
	}
	return true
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
	case *pg.Node_MergeWhenClause:
		return stmt.MergeWhenClause.CommandType == pg.CmdType_CMD_DELETE
	case *pg.Node_AlterTableCmd:
		return stmt.AlterTableCmd.Subtype == pg.AlterTableType_AT_DropColumn
	}
	return false
}
