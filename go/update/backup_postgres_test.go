package main

import (
	"errors"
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
	// The timer repeats the proof that the dump started: nothing is restored again.
	if out, err := run("none"); err != nil || !strings.Contains(string(out), "already_verified") {
		t.Fatalf("a proved dump was restored again: %v\n%s", err, out)
	}
	write("daily/fleet-20261210.dump", "good") // another file under the same name needs its own proof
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

// Requirement: the restore check of a pre-deploy dump runs after its release is healthy, once, and only a passed check
// makes the dump verified; a failed or interrupted one is reported, which opens the backup Problem.
func TestLateRestoreCheck(t *testing.T) {
	const version = "1.261111.7"
	name := "fleet-pre-" + version + ".dump"
	for _, c := range []struct {
		name, mark, report string
		pending, verified  bool
		restoreErr         error
	}{
		{name: "release not healthy yet", mark: unprovedMark, pending: true},
		{name: "passes", mark: unprovedMark, report: "ok rows=1", verified: true},
		{name: "fails", mark: unprovedMark, report: "failed reason=broken_archive", restoreErr: errors.New("broken archive")},
		{name: "interrupted", mark: provingMark, report: "failed reason=interrupted_or_not_reported"},
		{name: "an older release's dump without a mark"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			info, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if c.mark != "" {
				if err := writeIdentity(root, info, name+c.mark); err != nil {
					t.Fatal(err)
				}
			}
			if c.pending {
				if err := markPredeployArchive(root, name+".pending"); err != nil {
					t.Fatal(err)
				}
			}
			var reports []string
			// The second run must find nothing left to do.
			for range 2 {
				err = errors.Join(err, provePredeployDumps(dir, filepath.Join(t.TempDir(), "lock"),
					func(*os.File, int64) (string, error) { return "rows=1\n", c.restoreErr },
					func(job, status, detail string) error {
						reports = append(reports, job+" "+status+strings.TrimPrefix(detail, "release="+version+" archive=pre-deploy/"+name))
						return nil
					}))
			}
			want := ""
			if c.report != "" {
				want = "pre-deploy-restore " + c.report
			}
			if got := strings.Join(reports, "; "); got != want || (err != nil) != strings.HasPrefix(c.report, "failed") {
				t.Fatalf("reports %q, want %q (%v)", got, want, err)
			}
			if exists(filepath.Join(dir, name+provingMark)) || exists(filepath.Join(dir, name+unprovedMark)) != c.pending {
				t.Fatal("the mark does not say what is still owed")
			}
			backups := filepath.Dir(dir)
			if err := os.Rename(dir, filepath.Join(backups, "pre-deploy")); err != nil {
				t.Fatal(err)
			}
			if got := recentVerifiedDump(backups, "", time.Now().Add(time.Second)); (got != "") != c.verified {
				t.Fatalf("verified dump %q, want one: %t", got, c.verified)
			}
		})
	}
}

// Requirement: a check without a result is reported once as failed proofLimit after the install, also when its unit cannot
// start or was killed, and a check that passes later reports ok. Risk: the dump of a data-deleting release is never
// checked and nobody hears of it.
func TestMissingRestoreCheckIsReported(t *testing.T) {
	const name = "fleet-pre-1.261111.7.dump"
	for _, mark := range []string{unprovedMark, provingMark} {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := root.WriteFile(name, []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := root.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeIdentity(root, info, name+mark); err != nil {
			t.Fatal(err)
		}
		var reports []string
		var reportErr error
		report := func(_, status, _ string) error {
			reports = append(reports, status)
			return reportErr
		}
		pass := func(after time.Duration) {
			watchPredeployProofs(dir, time.Now().Add(after), func() error { return errors.New("the unit cannot start") }, report)
		}
		expect := func(when, want string) {
			t.Helper()
			if got := strings.Join(reports, " "); got != want {
				t.Fatalf("%s %s: reports %q, want %q", mark, when, got, want)
			}
		}
		pass(0)
		if _, err := pruneDumps(dir, &State{}); err != nil { // no release has a health mark for a moment
			t.Fatal(err)
		}
		pass(proofLimit - time.Minute)
		expect("before the limit", "")
		reportErr = errors.New("spool full")
		pass(proofLimit + time.Minute)
		reportErr = nil
		pass(proofLimit + time.Minute)
		pass(proofLimit + 2*time.Minute)
		expect("after the limit", "failed failed") // the first report did not arrive
		if mark == provingMark {
			continue
		}
		if err := provePredeployDumps(dir, filepath.Join(t.TempDir(), "lock"), func(*os.File, int64) (string, error) { return "", nil }, report); err != nil {
			t.Fatal(err)
		}
		pass(2 * proofLimit)
		expect("after a late check", "failed failed ok")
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
