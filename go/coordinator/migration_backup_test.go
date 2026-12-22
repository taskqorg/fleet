package main

import (
	"strings"
	"testing"
)

func TestMigrationBackupReuseSafety(t *testing.T) {
	for _, c := range []struct {
		sql  string
		safe bool
	}{
		{"ALTER TABLE task ADD COLUMN priority int; CREATE INDEX task_priority ON task(priority);", true},
		{"CREATE TABLE replacement (id text PRIMARY KEY); ALTER TABLE task RENAME TO original_task;", true},
		{"-- DELETE FROM task;\nALTER TABLE task ADD COLUMN note text DEFAULT 'DROP TABLE task';", true},
		{"ALTER TABLE task DROP CONSTRAINT task_state_check; ALTER TABLE task ADD CONSTRAINT task_state_check CHECK (state IS NOT NULL);", true},
		{"ALTER TABLE task ADD COLUMN other int, DROP COLUMN notes;", false},
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE jsonb_typeof(definitions) = 'array';", true},
		{"CREATE FUNCTION jsonb_typeof(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN DELETE FROM task; RETURN ''; END $$; CREATE INDEX i ON execution (jsonb_typeof(harness));", false},
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE public.jsonb_typeof(definitions) = 'array';", false},
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE jsonb_typeof('[]') = 'array';", true},
		{"ALTER TABLE task ADD COLUMN note text DEFAULT jsonb_typeof('[]');", true},
		{"ALTER TABLE task ADD COLUMN note text DEFAULT purge_old_rows();", false},
		{"DELETE FROM task WHERE closed;", false},
		{"WITH d AS (DELETE FROM task RETURNING id) SELECT * FROM d;", false},
		{"TRUNCATE task;", false},
		{"DROP TABLE task;", false},
		{"MERGE INTO task USING stale ON task.id = stale.id WHEN MATCHED THEN DELETE;", false},
		{"DO $$ BEGIN DELETE FROM task; END $$;", false},
		{"SELECT cleanup_tasks();", false},
		{"", false},
		{"CREATE TABLE fresh (id text PRIMARY KEY, at timestamptz DEFAULT now()); INSERT INTO fresh SELECT id FROM task; UPDATE fresh SET at = NULL WHERE true;", true},
		{"CREATE TABLE IF NOT EXISTS fresh (id text PRIMARY KEY); DELETE FROM fresh WHERE true;", false},
		{"ALTER TABLE bot ADD COLUMN seen_at timestamptz; UPDATE bot SET seen_at = resumed_at WHERE paused;", true},
		{"ALTER TABLE bot ADD COLUMN IF NOT EXISTS seen_at timestamptz; UPDATE bot SET seen_at = resumed_at WHERE paused;", false},
		{"ALTER TABLE bot ADD COLUMN seen_at timestamptz; UPDATE bot SET seen_at = now(), paused = true WHERE paused;", false},
		{"ALTER TABLE bot RENAME COLUMN paused TO held; ALTER TABLE bot ADD COLUMN paused boolean; ALTER TABLE bot RENAME COLUMN held TO other; UPDATE bot SET paused = true WHERE true;", false},
		{"UPDATE problem SET phase = 'open' WHERE cause = 'x';", false},
		{"SELECT migration_save_changes('problem'); UPDATE problem SET phase = 'open' WHERE cause = 'x';", true},
		{"UPDATE problem SET phase = 'open' WHERE cause = 'x'; SELECT migration_save_changes('problem');", false},
		{"SELECT migration_save_changes('bot'); UPDATE problem SET phase = 'open' WHERE cause = 'x';", false},
		{"SELECT migration_save_changes('problem') WHERE false; UPDATE problem SET phase = 'open' WHERE cause = 'x';", false},
		{"SELECT migration_save_table('problem'); DELETE FROM problem WHERE cause = 'x';", false},
		{"SELECT migration_save_changes('activity'); WITH gone AS (DELETE FROM activity WHERE kind = 'x' RETURNING id) SELECT count(*) FROM gone;", true},
		{"SELECT migration_save_changes('problem'); UPDATE problem t SET phase_at = o.phase_at FROM fleet_saved.migration_row s, jsonb_populate_record(NULL::problem, s.old_row) o WHERE s.table_name = 'problem' AND t.id = o.id;", true},
		{"INSERT INTO system_setting (key, value) VALUES ('x', '1') ON CONFLICT (key) DO UPDATE SET value = '1';", false},
		{"INSERT INTO system_setting (key, value) VALUES ('x', '1') ON CONFLICT DO NOTHING;", true},
		{"SELECT migration_save_table('bot'); ALTER TABLE bot DROP COLUMN paused;", true},
		{"SELECT migration_save_changes('bot'); ALTER TABLE bot DROP COLUMN paused;", false},
		{"ALTER TABLE bot ALTER COLUMN paused TYPE text;", false},
		// A changed project moves entity_code rows as well, and saving the task's row does not keep those.
		{"SELECT migration_save_changes('task'); UPDATE task SET project_id = 'p' WHERE id = 'x';", false},
		{"SELECT migration_save_changes('task'); UPDATE task SET title = 'p' WHERE id = 'x';", true},
		{"CREATE TRIGGER t AFTER UPDATE ON problem FOR EACH ROW EXECUTE FUNCTION not_read_yet(); SELECT migration_save_changes('problem'); UPDATE problem SET phase = 'open' WHERE cause = 'x';", false},
		{"ALTER TABLE problem DISABLE TRIGGER USER;", false},
		{"SET LOCAL session_replication_role = replica;", false},
		// updated_at of the filled rows is existing data too.
		{"ALTER TABLE task ADD COLUMN n int; UPDATE task SET n = 1 WHERE true;", false},
		{"SELECT migration_save_changes('task'); ALTER TABLE task ADD COLUMN n int; UPDATE task SET n = 1 WHERE true;", true},
		// A foreign key added after the save, or through a chain of new tables, reaches rows nothing saved.
		{"SELECT migration_save_changes('bot'); ALTER TABLE problem ADD CONSTRAINT f FOREIGN KEY (owner) REFERENCES bot ON DELETE CASCADE; DELETE FROM bot WHERE true;", false},
		{"ALTER TABLE problem ADD CONSTRAINT f FOREIGN KEY (owner) REFERENCES bot ON DELETE CASCADE; SELECT migration_save_changes('bot'); DELETE FROM bot WHERE true;", true},
		{"CREATE TABLE a (id text PRIMARY KEY); CREATE TABLE b (id text PRIMARY KEY, a text REFERENCES a ON DELETE CASCADE); ALTER TABLE problem ADD COLUMN b text REFERENCES b ON DELETE CASCADE; DELETE FROM a WHERE true;", false},
		{"CREATE TEMP TABLE problem (id text); DELETE FROM public.problem WHERE true;", false},
		{"CREATE TABLE other.problem (id text); DELETE FROM problem WHERE true;", false},
		{"CREATE TABLE a (id text); DROP TABLE a; DROP TABLE a;", false},
		{"SELECT migration_save_changes('problem'); DROP TRIGGER migration_save_delete ON problem; DELETE FROM problem WHERE true;", false},
		{"CREATE OR REPLACE FUNCTION migration_save_changes(source regclass) RETURNS void LANGUAGE sql AS 'SELECT 1'; SELECT migration_save_changes('problem'); DELETE FROM problem WHERE true;", false},
		{"ALTER FUNCTION migration_save_changes(regclass) RENAME TO other;", false},
		{"SELECT * INTO leak FROM fleet_saved.migration_row;", false},
		{"SELECT migration_save_changes('bot'); CREATE TABLE a (id text PRIMARY KEY); ALTER TABLE a RENAME TO b; ALTER TABLE problem RENAME TO a; ALTER TABLE a ADD CONSTRAINT f FOREIGN KEY (owner) REFERENCES bot ON DELETE CASCADE; DELETE FROM bot WHERE true;", false},
		{"INSERT INTO fleet_saved.migration_row SELECT 'x', 'problem', '{}', '{}';", false},
		{"GRANT SELECT ON fleet_saved.migration_row TO fleet_app;", false},
		{"GRANT USAGE ON SCHEMA fleet_saved TO fleet_app;", false},
		{"CREATE VIEW saved AS SELECT * FROM fleet_saved.migration_row;", false},
		{"-- fleet: full-copy drops the largest table\nALTER TABLE task ADD COLUMN priority int;", false},
	} {
		if got := migrationReusesBackup(c.sql); got != c.safe {
			t.Errorf("reuse safety of %q = %t, want %t", c.sql, got, c.safe)
		}
	}
}

func TestPinnedIndexBackupPrerequisites(t *testing.T) {
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	var applied []string
	for _, m := range ms {
		if m.id == pinnedIndexMigrationID {
			break
		}
		applied = append(applied, m.id)
	}
	for _, c := range []struct {
		name         string
		applied      []string
		typed, reuse bool
	}{
		{"typed with no earlier pending migration", applied, true, true},
		{"live binding not established", applied, false, false},
		{"earlier pending DDL", applied[:len(applied)-1], true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ids, err := migrationIDs("2", strings.Join(c.applied, "\n"), c.typed)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(ids, pinnedIndexMigrationID+" reuse-safe\n") != c.reuse {
				t.Fatalf("want pinned index reuse=%t", c.reuse)
			}
		})
	}
}
