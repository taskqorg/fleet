package main

import "testing"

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
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE public.jsonb_typeof(definitions) = 'array';", false},
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE jsonb_typeof('[]') = 'array';", false},
		{"ALTER TABLE task ADD COLUMN note text DEFAULT jsonb_typeof('[]');", false},
		{"ALTER TABLE task ADD COLUMN note text DEFAULT purge_old_rows();", false},
		{"DELETE FROM task WHERE closed;", false},
		{"WITH d AS (DELETE FROM task RETURNING id) SELECT * FROM d;", false},
		{"TRUNCATE task;", false},
		{"DROP TABLE task;", false},
		{"MERGE INTO task USING stale ON task.id = stale.id WHEN MATCHED THEN DELETE;", false},
		{"DO $$ BEGIN DELETE FROM task; END $$;", false},
		{"SELECT cleanup_tasks();", false},
	} {
		if got := migrationReusesBackup(c.sql); got != c.safe {
			t.Errorf("reuse safety of %q = %t, want %t", c.sql, got, c.safe)
		}
	}
}
