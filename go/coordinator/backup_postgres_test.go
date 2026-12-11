package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Restore outcomes are retained even when a delayed spool is read out of order.
func TestBackupProofReporting(t *testing.T) {
	e := openTestCoordinator(t, false)
	dir := t.TempDir()
	report := func(name, status string, open bool) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(status+"\ninvented restore outcome\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ingestBackupReports(e.ctx, e.app, dir); err != nil {
			t.Fatal(err)
		}
		var active bool
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem
		    WHERE cause = 'problem:backup:postgres-restore:failed' AND state = 'open')`).Scan(&active)
		if err != nil || active != open {
			t.Fatalf("restore Problem open=%v, want %v (%v)", active, open, err)
		}
	}
	report("1796979155000000000.postgres-restore.1.report", "ok", false)
	report("1796979154000000000.postgres-restore.2.report", "error", false)
	report("1796979156000000000.postgres-restore.3.report", "error", true)
	report("1796979157000000000.postgres-restore.4.report", "ok", false)
	var retained int
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log
	    WHERE target = 'backup:pds18' AND field = 'postgres-restore'`).Scan(&retained)
	if err != nil || retained != 4 {
		t.Fatalf("retained restore proofs=%d, want 4 (%v)", retained, err)
	}
}
