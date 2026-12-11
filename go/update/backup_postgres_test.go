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
			fleetBackupScript, filepath.Join(dir, "lock"), filepath.Join(dir, "receipts"))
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
	if got := recentVerifiedDump(dir, "", time.Now().Add(time.Second)); got != "daily/fleet-20261210.dump" {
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

func TestNightlyRetentionWhenRestoresFail(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "backup")
	spool := filepath.Join(dir, "receipts")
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
	write("date", "#!/bin/sh\nif [ \"$2\" = +%Y%m%d ]; then echo \"$FIXTURE_DAY\"; else exec /bin/date \"$@\"; fi\n")
	write("pg_dump", "#!/bin/sh\nprintf broken\n")
	write("backup/weekly/fleet-20261206.dump", "weekly")
	write("backup/daily/fleet-20261210.dump", "last good")
	good := filepath.Join(root, "daily/fleet-20261210.dump")
	info, err := os.Stat(good)
	if err != nil {
		t.Fatal(err)
	}
	write("backup/daily/fleet-20261210.dump.verified", archiveIdentity(info))
	run := func(root, spool, mode, day string) ([]byte, error) {
		cmd := exec.Command("bash", "-c", backupPostgresScript, "postgres-backup", root, "exit 5", mode,
			fleetBackupScript, filepath.Join(dir, "lock"), spool)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FIXTURE_DAY="+day)
		return cmd.CombinedOutput()
	}
	for _, day := range []string{"20261211", "20261212", "20261213"} {
		if out, err := run(root, spool, "dump", day); err != nil {
			t.Fatalf("nightly dump: %v\n%s", err, out)
		}
		if out, err := run(root, spool, "prove", day); err == nil {
			t.Fatalf("invalid dump passed: %s", out)
		}
	}
	dumps, err := filepath.Glob(filepath.Join(root, "daily/*.dump"))
	if err != nil || len(dumps) != 2 || dumps[0] != good || filepath.Base(dumps[1]) != "fleet-20261213.dump" ||
		exists(filepath.Join(root, "weekly/fleet-20261206.dump")) {
		t.Fatalf("rotation lost the last verified dump or retained extra copies: %v, %v", dumps, err)
	}
	// A path that cannot hold a directory simulates an unavailable backup volume.
	write("unavailable", "not a directory")
	if out, err := run(filepath.Join(dir, "unavailable"), spool, "dump", "20261214"); err == nil {
		t.Fatalf("unavailable backup volume accepted: %s", out)
	}
	receipts, err := filepath.Glob(filepath.Join(spool, "*.receipt"))
	if err != nil || len(receipts) != 10 {
		t.Fatalf("reports outside the backup volume: %v, %v", receipts, err)
	}
	last, err := os.ReadFile(receipts[len(receipts)-1])
	if err != nil || string(last) != "postgres-backup\tfailed\tsetup\n" {
		t.Fatalf("unavailable backup volume receipt: %q, %v", last, err)
	}
	// A completed dump must still rotate older copies when receipt writes fail.
	write("backup/weekly/fleet-20261206.dump", "weekly")
	if out, err := run(root, filepath.Join(dir, "unavailable"), "dump", "20261214"); err == nil ||
		!strings.Contains(string(out), "postgres-retention pruned_allocated_bytes=") {
		t.Fatalf("receipt failure interrupted retention or went unreported: %v\n%s", err, out)
	}
	dumps, err = filepath.Glob(filepath.Join(root, "daily/*.dump"))
	if err != nil || len(dumps) != 2 || dumps[0] != good || filepath.Base(dumps[1]) != "fleet-20261214.dump" ||
		exists(filepath.Join(root, "weekly/fleet-20261206.dump")) {
		t.Fatalf("receipt failure prevented rotation: %v, %v", dumps, err)
	}

}
