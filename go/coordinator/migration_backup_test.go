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
		{"CREATE INDEX execution_pinned ON execution (started_at) WHERE jsonb_typeof(definitions) = 'array';", false},
		{"ALTER TABLE execution RENAME COLUMN definitions TO original_definitions; ALTER TABLE execution ADD COLUMN definitions text; CREATE INDEX execution_pinned ON execution (started_at) WHERE jsonb_typeof(definitions) = 'array';", false},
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
