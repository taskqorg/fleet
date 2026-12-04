package main

import (
	"regexp"
	"slices"
	"strconv"
	"testing"
)

// lastNumberedMigration: schema.sql's numbered sections end here; later migrations are files in migrations/
// (migrations/README.md).
const lastNumberedMigration = 122

func timestampedMigrationStart(t *testing.T, ms []migration) int {
	t.Helper()
	i := slices.IndexFunc(ms, func(m migration) bool { return migrationFileName.MatchString(m.id + ".sql") })
	if i < 0 {
		t.Fatal("no timestamped migrations")
	}
	return i
}

// Requirement: each migration runs once (migrate). Risk: two branches each add the next number, both pass CI alone, and
// after both merge one section is skipped on every database that applied the other. Files have no number to share, so
// schema.sql takes no new section, and a file's name is its id.
func TestMigrationIDsUnique(t *testing.T) {
	last := 0
	for _, m := range regexp.MustCompile(`(?m)^-- migration (\d+)`).FindAllStringSubmatch(schemaSQL, -1) {
		n, _ := strconv.Atoi(m[1])
		if n <= last {
			t.Fatalf("migration %d follows %d in schema.sql: write it as a file in migrations/ (migrations/README.md)", n, last)
		}
		if n > lastNumberedMigration {
			t.Fatalf("migration %d in schema.sql: new migrations are files, migrations/<yyyymmdd>T<hhmm>Z_<slug>.sql (migrations/README.md)", n)
		}
		last = n
	}
	// migrations() refuses a repeated id, so the coordinator does not start on one.
	if _, err := migrations(); err != nil {
		t.Fatal(err)
	}
}
