package main

import (
	"slices"
	"testing"
)

func timestampedMigrationStart(t *testing.T, ms []migration) int {
	t.Helper()
	i := slices.IndexFunc(ms, func(m migration) bool { return migrationFileName.MatchString(m.id + ".sql") })
	if i < 0 {
		t.Fatal("no timestamped migrations")
	}
	return i
}
