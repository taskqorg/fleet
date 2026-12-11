package main

import (
	"strings"
	"testing"
)

// fleet-update decides the pre-deploy dump from these ids (fleet-self-update.md, step 8): every numbered section of
// schema.sql and every file of migrations/, in apply order.
func TestMigrationIDs(t *testing.T) {
	out, err := migrationIDs(false, "")
	if err != nil {
		t.Fatal(err)
	}
	ids := strings.Split(out, "\n")
	if len(ids) < 100 || ids[0] != "1" {
		t.Fatalf("migration ids = %.80q", out)
	}
}

// The migration command recognizes existing additive SQL and cannot advertise
// a directly deleting migration as eligible for reuse, even if it is marked.
func TestMigrationBackupClassification(t *testing.T) {
	if !migrationBackupReusable("ALTER TABLE task ADD COLUMN IF NOT EXISTS event_at timestamptz;") {
		t.Fatal("a simple additive migration needs no marker")
	}
	if !migrationBackupReusable("ALTER TABLE task ADD COLUMN ready boolean DEFAULT false NOT NULL;") {
		t.Fatal("a constant default on an added column needs no marker")
	}
	if !migrationBackupReusable("ALTER TABLE task ADD COLUMN settings jsonb NOT NULL DEFAULT '{}'::jsonb;") {
		t.Fatal("a literal default cast to jsonb needs no marker")
	}
	if migrationBackupReusable("ALTER TABLE task ADD COLUMN value custom.type DEFAULT 'x'::custom.type;") {
		t.Fatal("a user-defined cast needs explicit review")
	}
	if migrationBackupReusable("ALTER TABLE task ADD COLUMN value integer DEFAULT call_user_function();") {
		t.Fatal("an opaque default needs explicit review")
	}
	if migrationBackupReusable("-- fleet: backup-reuse\nMERGE INTO task USING x ON task.id=x.id WHEN MATCHED THEN DELETE;") {
		t.Fatal("a deleting MERGE cannot reuse a dump")
	}
	if migrationBackupReusable("ALTER TABLE task DROP COLUMN event_at;") {
		t.Fatal("a column drop needs a fresh dump")
	}
}
