package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// An old global marker cannot skip the next drill. A failed proof must retain older dumps.
func TestNightlyPostgresProofRepeats(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("runuser", "#!/bin/sh\nshift 3\nexec \"$@\"\n")
	write(".restore-tested", "old-global-marker\n")
	write("weekly/fleet-20261206.dump", "old")
	write("daily/fleet-20261208.dump", "old")
	write("daily/fleet-20261209.dump", "good")
	write("daily/fleet-20261210.dump", "good")
	run := func(wantDay string) ([]byte, error) {
		restore := `[ "${1##*/}" = "$EXPECTED_ARCHIVE" ] && [ "$(cat -- "$1")" = good ] || exit 5
printf 'bytes=4 tables=3 schema_migration_rows=1 task_rows=2 execution_rows=3\n'`
		cmd := exec.Command("bash", "-c", backupPostgresScript, "postgres-proof", dir, restore, "prove",
			backupReceiptScript+"\nbackup_receipt \"$@\"", filepath.Join(dir, "lock"))
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "EXPECTED_ARCHIVE=fleet-"+wantDay+".dump")
		return cmd.CombinedOutput()
	}
	out, err := run("20261210")
	if err != nil || !strings.Contains(string(out), "task_rows=2") {
		t.Fatalf("first proof: %v\n%s", err, out)
	}
	if exists(filepath.Join(dir, "weekly/fleet-20261206.dump")) || exists(filepath.Join(dir, "daily/fleet-20261208.dump")) {
		t.Fatal("old daily or weekly archive was retained after a good proof")
	}
	if got := recentVerifiedDump(dir, time.Now().Add(time.Second)); got != "daily/fleet-20261210.dump" {
		t.Fatalf("the install path rejected the nightly proof: %q", got)
	}
	if out, err := run("20261209"); err == nil || exists(filepath.Join(dir, "daily/fleet-20261210.dump.verified")) {
		t.Fatalf("a failed repeat left its previous verification active: %v %s", err, out)
	}
	write("daily/fleet-20261211.dump", "broken")
	if out, err := run("20261211"); err == nil {
		t.Fatalf("broken newest dump was proved: %s", out)
	}
	if !exists(filepath.Join(dir, "daily/fleet-20261209.dump")) || exists(filepath.Join(dir, "daily/fleet-20261211.dump.verified")) {
		t.Fatal("failed proof pruned older daily archive or wrote a successful marker")
	}
	write("daily/fleet-20261211.dump", "good")
	if out, err := run("20261211"); err != nil || !strings.Contains(string(out), "task_rows=2") {
		t.Fatalf("second proof: %v\n%s", err, out)
	}
	if exists(filepath.Join(dir, "daily/fleet-20261209.dump")) || !exists(filepath.Join(dir, "daily/fleet-20261211.dump.verified")) {
		t.Fatal("subsequent proof did not validate the new nightly dump and rotate")
	}
}
