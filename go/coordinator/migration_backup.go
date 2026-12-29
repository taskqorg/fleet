package main

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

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

// The one check of what a migration can lose. CI refuses a new migration with findings (TestMigrationLint), and
// `fleet-coordinator migrations` tells fleet-update with the same result whether the release needs a full copy.
// Rules for authors: migrations/README.md, "Existing data".

// fullCopyDeclared: the migration asks for a full copy of the database before it runs, with the reason.
var fullCopyDeclared = regexp.MustCompile(`(?m)^-- fleet: full-copy \S.*$`)

// migrationReusesBackup: nothing this migration changes is lost without a fresh copy of the database. Anything the
// check does not understand needs one.
func migrationReusesBackup(sql string) bool {
	findings, err := migrationDataFindings(sql)
	return err == nil && len(findings) == 0 && !fullCopyDeclared.MatchString(sql)
}

const (
	saveChangesFunction = "migration_save_changes"
	saveTableFunction   = "migration_save_table"
)

// harmlessFunctions: PostgreSQL functions that change no stored value (nextval only moves a sequence on). An unknown
// call is a finding, so add a function here only after reading its manual page. An overload in the repository would
// take the call, so a name that schema/ or the migration defines does not count.
var harmlessFunctions = nameSet(`abs array_agg array_length btrim cardinality ceil char_length concat concat_ws convert_to count date_trunc decode
	digest encode extract first_value floor format gen_random_uuid greatest hashtext jsonb_agg jsonb_array_elements
	jsonb_array_elements_text jsonb_array_length jsonb_build_array jsonb_build_object jsonb_each jsonb_each_text
	jsonb_object_agg jsonb_object_keys jsonb_populate_record jsonb_set jsonb_strip_nulls jsonb_typeof lag
	last_value lead left length lower ltrim make_interval max md5 min nextval now octet_length pg_input_is_valid
	rank regexp_match regexp_matches regexp_replace regexp_split_to_table replace right round row_number rtrim
	sha256 split_part starts_with string_agg string_to_array strpos substr substring sum timezone to_char
	to_jsonb to_timestamp trim_scale trunc unnest upper`)

// analyzeFilledTable: the one body of a DO block the check knows. It changes planner statistics only.
var analyzeFilledTable = regexp.MustCompile(`^ BEGIN IF EXISTS \(SELECT 1 FROM \w+\) THEN ANALYZE \w+ \(\w+\); END IF; END $`)

// harmlessSettings: planner and memory settings a migration may SET LOCAL.
var harmlessSettings = nameSet("enable_nestloop enable_seqscan jit maintenance_work_mem work_mem")

func nameSet(names string) map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Fields(names) {
		out[name] = true
	}
	return out
}

// reviewedTriggers: the trigger functions read once and found harmless, each with the digest of the text that was read
// (its body and the bodies of the writing functions it calls). Harmless means that firing one loses nothing: it writes
// only its own row, appends, or recomputes a value derived from rows that stay. A new trigger function, or a reviewed
// one whose text changed, is unknown until someone reads it and records the digest the check prints.
//
// touch_updated_at replaces the old updated_at of the row it stamps, and lifecycle queries read that value: rewritesOwnRow.
//
// Not harmless, so left out:
//   - fleet_entity_code: a changed project_id or code rewrites entity_code.
//   - resource_align_totals_owner: a changed execution.project_id rewrites execution_totals.
var reviewedTriggers = map[string]string{
	"assign_question_class":            "c991cf215022db78", // own row: class, derived from kind and data, and addressed_to, derived from class
	"execution_problem_payload_write":  "56469843d6b6da9d", // keeps execution_problem_payload; derived from the execution's kind, problem and data
	"execution_spend_on_conn":          "3e20c5147d3e82b2", // marks execution_spend rows stale; derived from executions, totals and prices
	"execution_spend_on_exec_del":      "ee52c0ec5e7391dd", // removes the execution_spend rows of deleted runs; derived
	"execution_spend_on_exec_ins":      "c326dc27cfb261af", // recomputes execution_spend; derived
	"execution_spend_on_exec_upd":      "954beac0e44eed15", // recomputes execution_spend; derived
	"execution_spend_on_price":         "457233e0fbf10a3a", // marks execution_spend rows stale; derived
	"execution_spend_on_totals_del":    "b48d5ad7eabc8679", // recomputes execution_spend; derived
	"execution_spend_on_totals_ins":    "82964304694b4aaf", // recomputes execution_spend; derived
	"execution_spend_on_totals_upd":    "4a6bdfc2a22b9b18", // recomputes execution_spend; derived
	"execution_workspace_write":        "f6f63e49bdb962fd", // keeps execution_workspace; derived from the execution's dispatch key
	"fleet_activity":                   "4c111970697eeea9", // appends to activity
	"fleet_append_only":                "ccfc6466358cd12d", // only refuses
	"fleet_artifact_change":            "dcbb59fb9d741681", // appends to change and wake_outbox
	"fleet_change":                     "04663d57b8f37944", // appends state, cause and owner snapshots to change and signals wake_outbox
	"fleet_execution_created":          "71b9c8b3e956a8ac", // keeps the run's execution_created row; derived from data
	"fleet_execution_wait":             "615a521b731ea254", // own row: wait_since; appends to wake_outbox
	"fleet_experiment_record":          "0fd6ff82e781e021", // own row: fills an empty decision or launched_at
	"fleet_identity_assign":            "207c2ccdbd5b55a0", // adds an identity_colour row
	"fleet_inherit_app":                "a3cb7c9b392e288b", // own new row
	"fleet_inherit_tombstone":          "ede3a6cf2ffc6aaa", // own new row
	"fleet_lab_trial_execution":        "c54517c4234b782f", // recomputes lab_trial from the run; derived
	"fleet_limit_reading_latest":       "04a5facd326f08f8", // recomputes limit_reading_latest from event; derived
	"fleet_quota_reading_latest":       "5a503de11f6ff2fd", // recomputes quota_reading_latest from event; derived
	"fleet_live_execution_hour_dirty":  "31cc15d9590b8cd6", // appends invalidations of derived hourly counts
	"fleet_note_append_only":           "1554387552f7eb4a", // only refuses
	"fleet_resource_summary_change":    "63c037405859913f", // appends to change and wake_outbox
	"fleet_session_director_immutable": "571d827df1dde9a2", // only refuses
	"fleet_session_summary_event":      "8319a6ace4dede6d", // recomputes session_summary; derived
	"fleet_session_summary_execution":  "f74cfa62134afd19", // recomputes session_summary; derived
	"fleet_session_summary_message":    "e0a1b5e9e996d291", // recomputes session_summary; derived
	"fleet_session_summary_question":   "4f1d741a88cdc21d", // recomputes session_summary; derived
	"fleet_session_summary_session":    "859a870c24f55246", // recomputes session_summary; derived
	"fleet_task_derived_touch":         "ec9e021cb1e00e9d", // recomputes task_derived; derived
	"fleet_task_span":                  "8393b7d72a562b1f", // appends to wake_outbox
	"fleet_task_state_at":              "a03ee8c17d9327cd", // own row: state_at, only with a new state
	"inventory_transcript_ref_sync":    "4e7ffc4880b9819f", // refreshes transcript lookup references; derived
	"resource_capture_execution":       "4fa56e1d8d18c5ac", // queues resource_work
	"resource_capture_metadata":        "33b4f59828e7e123", // queues resource_metadata_repair
	"resource_capture_totals":          "2a15bab71aa4ddbc", // queues resource_work
	"resource_work_pending_copy":       "620c14e96e3fffac", // copies first_pending_at to resource_work_scope; derived
	"resource_work_scope_stamp":        "fc244c86c3629674", // own new row
	"task_site_release_retain":         "6001276a795fce15", // adds a task_site_release row
	"touch_updated_at":                 "4a934b46a0d813ef", // own row: updated_at
}

// rewritesOwnRow: reviewed trigger functions that overwrite a value of the updated row itself. They lose nothing only when
// the row is saved, also when the statement fills nothing but new columns.
var rewritesOwnRow = nameSet("touch_updated_at")

// savedSchema holds the saved rows (migrationLedgerDDL).
const savedSchema = "fleet_saved"

// sqlFunction is one definition of a function, from schema/functions.sql or from the migration itself.
type sqlFunction struct {
	body     string
	volatile bool // only a volatile function can write; PostgreSQL refuses a write statement in the others
}

type sqlTrigger struct {
	function string
	events   int32           // the TRIGGER_TYPE_* bits
	columns  map[string]bool // UPDATE OF columns; empty for every update
}

// The event bits of pg_trigger.h.
const (
	triggerInsert = 1 << 2
	triggerDelete = 1 << 3
	triggerUpdate = 1 << 4
)

type sqlDefinitions struct {
	functions map[string][]sqlFunction
	triggers  map[string][]sqlTrigger
	views     map[string]bool
}

var sqlViewName = regexp.MustCompile(`(?i)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:public\.)?"?(\w+)`)

// repositoryDefinitions: the functions and triggers of schema/, and the name of every view a migration ever made.
var repositoryDefinitions = sync.OnceValues(func() (*sqlDefinitions, error) {
	d := &sqlDefinitions{functions: map[string][]sqlFunction{}, triggers: map[string][]sqlTrigger{}, views: map[string]bool{}}
	for _, name := range []string{"functions.sql", "triggers.sql"} {
		b, err := schemaFS.ReadFile("schema/" + name)
		if err != nil {
			return nil, err
		}
		tree, err := pgquery.Parse(string(b))
		if err != nil {
			return nil, fmt.Errorf("schema/%s: %w", name, err)
		}
		for _, raw := range tree.Stmts {
			switch stmt := raw.Stmt.Node.(type) {
			case *pg.Node_CreateFunctionStmt:
				name, f := functionDefinition(stmt.CreateFunctionStmt)
				d.functions[name] = append(d.functions[name], f)
			case *pg.Node_CreateTrigStmt:
				table, trigger := triggerDefinition(stmt.CreateTrigStmt)
				d.triggers[table] = append(d.triggers[table], trigger)
			}
		}
	}
	for _, m := range sqlViewName.FindAllStringSubmatch(migrationsText(), -1) {
		d.views[strings.ToLower(m[1])] = true
	}
	return d, nil
})

func functionDefinition(stmt *pg.CreateFunctionStmt) (string, sqlFunction) {
	f := sqlFunction{volatile: true}
	for _, option := range stmt.Options {
		def := option.GetDefElem()
		switch def.GetDefname() {
		case "volatility":
			f.volatile = def.GetArg().GetString_().GetSval() == "volatile"
		case "as":
			for _, item := range def.GetArg().GetList().GetItems() {
				f.body += item.GetString_().GetSval()
			}
		}
	}
	return lastName(stmt.Funcname), f
}

func triggerDefinition(stmt *pg.CreateTrigStmt) (string, sqlTrigger) {
	trigger := sqlTrigger{function: lastName(stmt.Funcname), events: stmt.Events, columns: map[string]bool{}}
	for _, column := range stmt.Columns {
		trigger.columns[column.GetString_().GetSval()] = true
	}
	return stmt.Relation.GetRelname(), trigger
}

func lastName(names []*pg.Node) string {
	if len(names) == 0 {
		return ""
	}
	return names[len(names)-1].GetString_().GetSval()
}

// writes: the volatile functions of this repository that name's bodies mention, itself included.
func (d *sqlDefinitions) writes(name string, seen map[string]bool) {
	if seen[name] {
		return
	}
	seen[name] = true
	for _, f := range d.functions[name] {
		for _, call := range sqlCall.FindAllStringSubmatch(f.body, -1) {
			callee := strings.ToLower(call[1])
			if slices.ContainsFunc(d.functions[callee], func(f sqlFunction) bool { return f.volatile }) {
				d.writes(callee, seen)
			}
		}
	}
}

var (
	sqlCall = regexp.MustCompile(`(\w+)\s*\(`)
	// sequenceWrite: what PostgreSQL still lets a function that is not volatile change.
	sequenceWrite = regexp.MustCompile(`(?i)\b(setval|lo_\w+|dblink\w*)\s*\(`)
)

// digest identifies the text a review of a trigger function covers.
func (d *sqlDefinitions) digest(name string) string {
	seen := map[string]bool{}
	d.writes(name, seen)
	h := sha256.New()
	for _, name := range sortedNames(seen) {
		for _, f := range d.functions[name] {
			fmt.Fprintf(h, "%s\n%s\n", name, f.body)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}

func sortedNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// readsOnly: a function of this repository that cannot write: every definition is IMMUTABLE or STABLE, and none calls
// one that is not.
func (d *sqlDefinitions) readsOnly(name string) bool {
	defs := d.functions[name]
	seen := map[string]bool{}
	d.writes(name, seen)
	return len(defs) > 0 && len(seen) == 1 && !slices.ContainsFunc(defs, func(f sqlFunction) bool {
		return f.volatile || sequenceWrite.MatchString(f.body)
	})
}

// migrationData follows one migration statement by statement.
type migrationData struct {
	*sqlDefinitions
	created    map[string]bool // tables this migration created: their rows are its own
	added      map[string]bool // table.column this migration added
	savedRows  map[string]bool // migration_save_changes ran
	savedTable map[string]bool // migration_save_table ran
	renamed    map[string]bool // the name, or a column of it, no longer means what schema/ says
	changed    map[string]bool // rows were changed
	findings   []string
	statement  int
}

func (m *migrationData) find(format string, args ...any) {
	finding := fmt.Sprintf("statement %d: ", m.statement) + fmt.Sprintf(format, args...)
	if !slices.Contains(m.findings, finding) {
		m.findings = append(m.findings, finding)
	}
}

// migrationDataFindings lists what keeps a migration from being safe without a full copy: existing data it changes
// without saving, and everything the check does not understand.
func migrationDataFindings(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, err
	}
	if len(tree.Stmts) == 0 {
		return []string{"the migration has no statement"}, nil
	}
	repository, err := repositoryDefinitions()
	if err != nil {
		return nil, err
	}
	m := &migrationData{sqlDefinitions: &sqlDefinitions{functions: map[string][]sqlFunction{}, triggers: map[string][]sqlTrigger{}, views: repository.views},
		created: map[string]bool{}, added: map[string]bool{}, savedRows: map[string]bool{}, savedTable: map[string]bool{},
		renamed: map[string]bool{}, changed: map[string]bool{}}
	for name, defs := range repository.functions {
		m.functions[name] = defs
	}
	for table, triggers := range repository.triggers {
		m.triggers[table] = slices.Clone(triggers)
	}
	for i, raw := range tree.Stmts {
		m.statement = i + 1
		if err := m.check(raw.Stmt); err != nil {
			return nil, err
		}
	}
	return m.findings, nil
}

func (m *migrationData) check(node *pg.Node) error {
	if save, table := saveCall(node.GetSelectStmt()); save != "" {
		if save == saveChangesFunction {
			m.savedRows[table] = true
		} else {
			m.savedTable[table] = true
		}
		return nil
	}
	if stmt := node.GetCreateFunctionStmt(); stmt != nil {
		// Defining a function runs nothing. A call may reach this definition or an overload in schema/, so both count.
		name, f := functionDefinition(stmt)
		m.savingObject(name)
		if !slices.Contains(m.functions[name], f) {
			m.functions[name] = append(slices.Clone(m.functions[name]), f)
		}
		return nil
	}
	// Row changes and calls count wherever they stand: in a CTE, a default, an index expression or a constraint.
	reads := node.GetSelectStmt() != nil || node.GetInsertStmt() != nil || node.GetUpdateStmt() != nil
	walk := protorange.Options{Stable: true}
	if err := walk.Range(node.ProtoReflect(), func(path protopath.Values) error {
		if message, ok := path.Index(-1).Value.Interface().(protoreflect.Message); ok {
			switch message := message.Interface().(type) {
			case *pg.Node:
				m.checkNode(message)
			case *pg.RangeVar:
				m.checkRelation(message, reads)
			}
		}
		return nil
	}, nil); err != nil {
		return err
	}
	// protorange visits the fields of node, not node itself.
	m.checkNode(node)
	m.checkStatement(node)
	return nil
}

// saveCall recognises only the bare `SELECT migration_save_changes('table');`: a call with a condition may save nothing.
func saveCall(stmt *pg.SelectStmt) (function, table string) {
	if stmt == nil || len(stmt.TargetList) != 1 || len(stmt.FromClause) > 0 || stmt.WhereClause != nil || stmt.WithClause != nil ||
		stmt.LimitCount != nil || stmt.LimitOffset != nil || stmt.HavingClause != nil || stmt.IntoClause != nil ||
		len(stmt.GroupClause) > 0 || stmt.Op != pg.SetOperation_SETOP_NONE {
		return "", ""
	}
	call := stmt.TargetList[0].GetResTarget().GetVal().GetFuncCall()
	name := lastName(call.GetFuncname())
	if (name != saveChangesFunction && name != saveTableFunction) || len(call.GetArgs()) != 1 {
		return "", ""
	}
	table = strings.TrimPrefix(call.Args[0].GetAConst().GetSval().GetSval(), "public.")
	if table == "" {
		return "", ""
	}
	return name, table
}

// checkRelation: the check follows tables by their name in public. A temporary table or another schema could give the same
// name to a second table, and the saved rows are only read.
func (m *migrationData) checkRelation(relation *pg.RangeVar, reads bool) {
	switch schema := relation.Schemaname; {
	case relation.Relpersistence == "t":
		m.find("uses the temporary table %s, which the check cannot tell from a table of public", relation.Relname)
	case schema == "" || schema == "public" || schema == "pg_catalog" || schema == "information_schema":
	case schema == savedSchema && reads:
	default:
		m.find("uses %s.%s, which the check does not follow", schema, relation.Relname)
	}
}

// savingObject refuses to touch what saves the rows: the migration_save* functions and triggers.
func (m *migrationData) savingObject(name string) {
	if strings.HasPrefix(name, "migration_save") {
		m.find("changes %s, which saves the rows of a migration", name)
	}
}

func (m *migrationData) checkNode(node *pg.Node) {
	switch n := node.Node.(type) {
	case *pg.Node_SelectStmt:
		if n.SelectStmt.IntoClause != nil {
			m.find("the check does not know SELECT INTO: use CREATE TABLE and INSERT")
		}
	case *pg.Node_FuncCall:
		name := lastName(n.FuncCall.Funcname)
		schema := ""
		if len(n.FuncCall.Funcname) > 1 {
			schema = n.FuncCall.Funcname[0].GetString_().GetSval()
		}
		switch {
		case name == saveChangesFunction || name == saveTableFunction:
			m.find("write the call on its own: SELECT %s('<table>');", name)
		case harmlessFunctions[name] && len(m.functions[name]) == 0 && (schema == "" || schema == "pg_catalog"):
		case m.readsOnly(name) && (schema == "" || schema == "public"):
		default:
			m.find("calls %s, and the check does not know what it writes", name)
		}
	case *pg.Node_UpdateStmt:
		m.update(n.UpdateStmt.Relation, n.UpdateStmt.TargetList)
	case *pg.Node_DeleteStmt:
		table, own := m.rows(n.DeleteStmt.Relation)
		if !own && !m.savedRows[table] {
			m.find("deletes rows of %s without saving them: put SELECT %s('%s'); before it", table, saveChangesFunction, table)
		}
		m.fires(table, true, triggerDelete, nil)
		if !own {
			// The delete can cascade through foreign keys (ON DELETE CASCADE or SET NULL), so the triggers of every table
			// count. No such key sets a column that an UPDATE OF trigger outside reviewedTriggers watches.
			for _, other := range sortedNames(tablesOf(m.triggers)) {
				m.fires(other, true, triggerDelete, nil)
				m.fires(other, true, triggerUpdate, nil)
			}
		}
	case *pg.Node_InsertStmt:
		table, _ := m.rows(n.InsertStmt.Relation)
		m.fires(table, true, triggerInsert, nil)
		if conflict := n.InsertStmt.OnConflictClause; conflict.GetAction() == pg.OnConflictAction_ONCONFLICT_UPDATE {
			m.update(n.InsertStmt.Relation, conflict.TargetList)
		}
	case *pg.Node_MergeStmt:
		m.find("MERGE is not followed by the check: write INSERT, UPDATE and DELETE")
	}
}

// rows names the table whose rows a statement changes, and whether this migration created it.
func (m *migrationData) rows(relation *pg.RangeVar) (table string, own bool) {
	table = relation.GetRelname()
	if (relation.GetSchemaname() != "" && relation.GetSchemaname() != "public") || m.views[table] || m.renamed[table] {
		m.find("changes rows of %s, which the check cannot follow (a view, another schema or a name changed in this migration)", table)
	}
	m.changed[table] = true
	return table, m.created[table]
}

func (m *migrationData) update(relation *pg.RangeVar, targets []*pg.Node) {
	table, own := m.rows(relation)
	columns, overwritten := map[string]bool{}, map[string]bool{}
	for _, target := range targets {
		column := target.GetResTarget().GetName()
		columns[column] = true
		if !own && !m.savedRows[table] && !m.added[table+"."+column] {
			overwritten[column] = true
		}
	}
	if len(overwritten) > 0 {
		m.find("overwrites %s (%s) without saving the old rows: put SELECT %s('%s'); before it", table, strings.Join(sortedNames(overwritten), ", "), saveChangesFunction, table)
	}
	m.fires(table, own || m.savedRows[table], triggerUpdate, columns)
}

func tablesOf(triggers map[string][]sqlTrigger) map[string]bool {
	out := map[string]bool{}
	for table := range triggers {
		out[table] = true
	}
	return out
}

// fires checks the triggers a row change runs; kept: the old row is saved, or there was none. A table created here has only
// the triggers this migration gave it.
func (m *migrationData) fires(table string, kept bool, event int32, columns map[string]bool) {
	for _, trigger := range m.triggers[table] {
		if trigger.events&event == 0 {
			continue
		}
		if event == triggerUpdate && len(trigger.columns) > 0 {
			hit := false
			for column := range columns {
				hit = hit || trigger.columns[column]
			}
			if !hit {
				continue
			}
		}
		if reviewed, digest := reviewedTriggers[trigger.function], m.digest(trigger.function); reviewed != digest {
			m.find("fires trigger function %s of %s, which is not reviewed: read what it writes, then record it in reviewedTriggers (migration_backup.go) with digest %s, or declare a full copy", trigger.function, table, digest)
		} else if !kept && rewritesOwnRow[trigger.function] {
			m.find("fires %s, which overwrites a value of the changed row of %s: put SELECT %s('%s'); before it", trigger.function, table, saveChangesFunction, table)
		}
	}
}

func (m *migrationData) checkStatement(node *pg.Node) {
	switch n := node.Node.(type) {
	case *pg.Node_SelectStmt, *pg.Node_InsertStmt, *pg.Node_UpdateStmt, *pg.Node_DeleteStmt, *pg.Node_MergeStmt,
		*pg.Node_IndexStmt, *pg.Node_ViewStmt, *pg.Node_CommentStmt, *pg.Node_CreateEnumStmt, *pg.Node_AlterEnumStmt,
		*pg.Node_CreateSeqStmt, *pg.Node_CreatePolicyStmt, *pg.Node_AlterPolicyStmt, *pg.Node_CreateStatsStmt, *pg.Node_LockStmt:
	case *pg.Node_CreateStmt:
		table := n.CreateStmt.Relation.GetRelname()
		if !n.CreateStmt.IfNotExists {
			m.created[table] = true
			delete(m.triggers, table)
		}
	case *pg.Node_GrantStmt:
		switch n.GrantStmt.Objtype {
		case pg.ObjectType_OBJECT_TABLE, pg.ObjectType_OBJECT_SEQUENCE, pg.ObjectType_OBJECT_FUNCTION:
			if n.GrantStmt.Targtype == pg.GrantTargetType_ACL_TARGET_OBJECT {
				return
			}
		}
		m.find("grants more than named tables, sequences or functions")
	case *pg.Node_CreateTrigStmt:
		table, trigger := triggerDefinition(n.CreateTrigStmt)
		m.savingObject(n.CreateTrigStmt.Trigname)
		m.triggers[table] = append(m.triggers[table], trigger)
	case *pg.Node_RenameStmt:
		m.savingObject(n.RenameStmt.Newname)
		m.savingObject(n.RenameStmt.Subname)
		m.savingObject(lastName(n.RenameStmt.Object.GetObjectWithArgs().GetObjname()))
		switch n.RenameStmt.RenameType {
		case pg.ObjectType_OBJECT_TABLE, pg.ObjectType_OBJECT_VIEW:
			for _, name := range []string{n.RenameStmt.Newname, n.RenameStmt.Relation.GetRelname()} {
				m.renamed[name] = true
				delete(m.created, name)
				delete(m.savedRows, name)
				delete(m.savedTable, name)
			}
		case pg.ObjectType_OBJECT_COLUMN:
			m.renamed[n.RenameStmt.Relation.GetRelname()] = true
		}
	case *pg.Node_VariableSetStmt:
		if set := n.VariableSetStmt; !set.IsLocal || !harmlessSettings[set.Name] {
			m.find("sets %s, and the check does not know its effect", set.Name)
		}
	case *pg.Node_DoStmt:
		if args := n.DoStmt.Args; len(args) != 1 || !analyzeFilledTable.MatchString(args[0].GetDefElem().GetArg().GetString_().GetSval()) {
			m.find("DO runs code the check does not read: only an ANALYZE that skips an empty table is known")
		}
	case *pg.Node_VacuumStmt:
		if n.VacuumStmt.IsVacuumcmd {
			m.find("VACUUM is not a statement the check knows")
		}
	case *pg.Node_DropStmt:
		m.drop(n.DropStmt)
	case *pg.Node_AlterTableStmt:
		m.alter(n.AlterTableStmt)
	default:
		name := strings.TrimPrefix(fmt.Sprintf("%T", n), "*pg_query.Node_")
		m.find("%s is not a statement the check knows", name)
	}
}

func (m *migrationData) drop(stmt *pg.DropStmt) {
	cascade := stmt.Behavior == pg.DropBehavior_DROP_CASCADE
	for _, object := range stmt.Objects {
		names := object.GetList().GetItems()
		if call := object.GetObjectWithArgs(); call != nil {
			names = call.Objname
		}
		m.savingObject(lastName(names))
		switch stmt.RemoveType {
		case pg.ObjectType_OBJECT_TABLE:
			table := lastName(names)
			if len(names) > 1 && names[0].GetString_().GetSval() != "public" {
				m.find("drops a table outside public")
			}
			m.losesTable(table, "drops "+table)
			delete(m.created, table)
			delete(m.savedRows, table)
			delete(m.savedTable, table)
		case pg.ObjectType_OBJECT_INDEX, pg.ObjectType_OBJECT_VIEW, pg.ObjectType_OBJECT_POLICY:
		case pg.ObjectType_OBJECT_TRIGGER:
			// schema/ no longer lists the trigger, so its effect on an earlier statement went unchecked.
			if len(names) > 1 && m.changed[lastName(names[:len(names)-1])] {
				m.find("drops a trigger after changing rows of its table: drop it first")
			}
		case pg.ObjectType_OBJECT_FUNCTION, pg.ObjectType_OBJECT_TYPE:
			if cascade {
				m.find("DROP ... CASCADE of a function or type can drop columns")
			}
		default:
			m.find("dropping %s is not known to the check", strings.ToLower(strings.TrimPrefix(stmt.RemoveType.String(), "OBJECT_")))
		}
	}
}

// losesTable: the statement removes values without changing rows, so only a copy of the whole table keeps them.
func (m *migrationData) losesTable(table, what string) {
	if m.renamed[table] || (!m.created[table] && !m.savedTable[table]) {
		m.find("%s without saving the rows: put SELECT %s('%s'); before it, or declare a full copy when the table is large", what, saveTableFunction, table)
	}
}

func (m *migrationData) alter(stmt *pg.AlterTableStmt) {
	table := stmt.Relation.GetRelname()
	for _, node := range stmt.Cmds {
		cmd := node.GetAlterTableCmd()
		if !m.created[table] {
			// A new foreign key with an action carries a later change on to rows that were there before: of a table created
			// here, however long the chain, or of a table saved before the key existed.
			for _, node := range append(cmd.GetDef().GetColumnDef().GetConstraints(), cmd.GetDef()) {
				key := node.GetConstraint()
				if key.GetPktable() != nil && (strings.ContainsAny(key.FkDelAction, "cnd") || strings.ContainsAny(key.FkUpdAction, "cnd")) {
					clear(m.created)
					clear(m.savedRows)
				}
			}
		}
		switch cmd.GetSubtype() {
		case pg.AlterTableType_AT_AddColumn:
			if !cmd.MissingOk && !m.renamed[table] {
				m.added[table+"."+cmd.GetDef().GetColumnDef().GetColname()] = true
			}
		case pg.AlterTableType_AT_AddConstraint, pg.AlterTableType_AT_ValidateConstraint, pg.AlterTableType_AT_DropConstraint,
			pg.AlterTableType_AT_ColumnDefault, pg.AlterTableType_AT_SetNotNull, pg.AlterTableType_AT_DropNotNull,
			pg.AlterTableType_AT_SetStatistics, pg.AlterTableType_AT_SetOptions, pg.AlterTableType_AT_SetStorage, pg.AlterTableType_AT_SetCompression,
			pg.AlterTableType_AT_SetRelOptions, pg.AlterTableType_AT_ResetRelOptions, pg.AlterTableType_AT_ReplicaIdentity,
			pg.AlterTableType_AT_EnableRowSecurity, pg.AlterTableType_AT_ForceRowSecurity:
		case pg.AlterTableType_AT_DropColumn:
			if !m.added[table+"."+cmd.Name] {
				m.losesTable(table, "drops "+table+"."+cmd.Name)
			}
		case pg.AlterTableType_AT_AlterColumnType:
			m.losesTable(table, "changes the type of "+table+"."+cmd.Name)
		default:
			m.find("ALTER TABLE %s is not known to the check", strings.TrimPrefix(cmd.GetSubtype().String(), "AT_"))
		}
	}
}
