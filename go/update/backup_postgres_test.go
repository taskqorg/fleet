package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Own test O8: no backup counts as good without its restore proof, and retention keeps the last good one.
func TestBackup(t *testing.T) {
	t.Run("files", emptyBackupKeepsTheLastGoodTree)
	t.Run("nightly proof", nightlyDumpNeedsItsProof)
	t.Run("nightly rotation", lastVerifiedDumpOutlivesFailedProofs)
	t.Run("pre-deploy proof", predeployDumpNeedsItsProof)
	t.Run("missing check", missingRestoreCheckIsReported)
	t.Run("pre-deploy rotation", lastVerifiedPredeployDumpStays)
	t.Run("restore point", installedMigrationKeepsItsDump)
	t.Run("before a migration", migrationNeedsUsableDump)
	t.Run("manual trigger drop", manualTriggerDropNeedsAppliedLedger)
	t.Run("manual coordinator rollback", manualCoordinatorRollback)
	t.Run("guarded previous ledger", guardedPreviousNeedsAppliedLedger)
	t.Run("guarded restore expiry stays inside the backup root", guardedRestoreExpiryUsesBackupRoot)
}

func guardedRestoreExpiryUsesBackupRoot(t *testing.T) {
	const ver = "1.261111.7"
	for _, name := range []string{"daily/fleet-20261231.dump", "pre-deploy/fleet-pre-" + ver + ".dump"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			archive := filepath.Join(dir, name)
			started := time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC)
			now := started.Add(time.Hour)
			u := &updater{backupDir: dir, now: func() time.Time { return now }}
			if err := os.Mkdir(filepath.Dir(archive), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(archive, []byte("isolated archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(archive, started, started); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(archive)
			if err != nil {
				t.Fatal(err)
			}
			mark := archive + ".verified"
			if err := os.WriteFile(mark, []byte(archiveIdentity(info)), 0o600); err != nil {
				t.Fatal(err)
			}
			at := started.Add(time.Minute)
			if err := os.Chtimes(mark, at, at); err != nil {
				t.Fatal(err)
			}
			want := started.Add(24 * time.Hour)
			if expiry, err := u.triggerDropRestoreExpiry(ver); err != nil || !expiry.Equal(want) {
				t.Fatalf("expiry %s, want %s: %v", expiry, want, err)
			}
			now = want.Add(time.Millisecond)
			if _, err := u.triggerDropRestoreExpiry(ver); err == nil {
				t.Fatal("expired restore proof accepted")
			}
			now = started.Add(time.Hour)
			if err := os.Remove(mark); err != nil {
				t.Fatal(err)
			}
			if _, err := u.triggerDropRestoreExpiry(ver); err == nil {
				t.Fatal("withdrawn restore proof accepted")
			}
		})
	}
}

// An old global marker cannot skip the next drill. A failed proof must retain older dumps.
func nightlyDumpNeedsItsProof(t *testing.T) {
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
func predeployDumpNeedsItsProof(t *testing.T) {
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
func missingRestoreCheckIsReported(t *testing.T) {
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

func lastVerifiedDumpOutlivesFailedProofs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "backup")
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
	run := func(mode, day string) ([]byte, error) {
		cmd := exec.Command("bash", "-c", backupPostgresScript, "postgres-backup", root, "exit 5", mode,
			fleetBackupScript, filepath.Join(dir, "lock"), filepath.Join(dir, "receipts"))
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FIXTURE_DAY="+day)
		return cmd.CombinedOutput()
	}
	for _, day := range []string{"20261211", "20261212", "20261213"} {
		if out, err := run("dump", day); err != nil {
			t.Fatalf("nightly dump: %v\n%s", err, out)
		}
		if out, err := run("prove", day); err == nil {
			t.Fatalf("invalid dump passed: %s", out)
		}
	}
	dumps, err := filepath.Glob(filepath.Join(root, "daily/*.dump"))
	if err != nil || len(dumps) != 2 || dumps[0] != good || filepath.Base(dumps[1]) != "fleet-20261213.dump" ||
		exists(filepath.Join(root, "weekly/fleet-20261206.dump")) {
		t.Fatalf("rotation lost the last verified dump or retained extra copies: %v, %v", dumps, err)
	}
}

func manualTriggerDropNeedsAppliedLedger(t *testing.T) {
	t.Run("ledger client ignores caller connection settings", func(t *testing.T) {
		t.Setenv("PGHOSTADDR", "192.0.2.5")
		t.Setenv("PGSERVICE", "invented")
		t.Setenv("PGSERVICEFILE", "/invented/service")
		t.Setenv("PGOPTIONS", "-c search_path=invented")
		t.Setenv("PGPASSFILE", "/invented/pass")
		cmd := manualTriggerDropCommand(context.Background())
		if cmd.Err != nil {
			t.Fatal(cmd.Err)
		}
		wantArgs := []string{"/usr/bin/psql", "-XwAt", "-v", "ON_ERROR_STOP=1",
			"-h", "/var/run/postgresql", "-p", "5432", "-U", "fleet", "-d", "fleet",
			"-c", "SELECT EXISTS (SELECT FROM public.schema_migration WHERE id = '" + guardedTriggerDrop + "')"}
		if cmd.Path != "/usr/bin/psql" || !slices.Equal(cmd.Args, wantArgs) {
			t.Fatalf("unexpected client command %q %v", cmd.Path, cmd.Args)
		}
		if !slices.Equal(cmd.Env, []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null"}) {
			t.Fatalf("unexpected client environment %v", cmd.Env)
		}
	})
	for _, c := range []struct {
		name, result, wantError string
		queryErr                error
	}{
		{name: "applied", result: "t\n"},
		{name: "pending", result: "f\n", wantError: "requires the PDS18 updater"},
		{name: "unknown", result: "t\nf\n", wantError: "cannot establish"},
		{name: "read failed", result: "t\n", queryErr: errors.New("ledger unavailable"), wantError: "ledger unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := requireAppliedTriggerDrop(func() ([]byte, error) {
				return []byte(c.result), c.queryErr
			})
			if c.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantError) {
				t.Fatalf("expected %q, got %v", c.wantError, err)
			}
		})
	}
}

// The recovery script and the updater must use the same directory lock.
// The service command is a fixture, so neither invocation can touch units.
func manualRollbackLocksReleases(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Linux recovery path uses flock")
	}
	root := t.TempDir()
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for link, target := range map[string]string{"current": "1.261111.0", "previous": "1.261110.9"} {
		if err := r.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	stubs := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubs, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func() ([]byte, error) {
		cmd := exec.Command("sh", "../../deploy/install-release.sh", "--rollback")
		cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "FLEET_RELEASES="+root)
		return cmd.CombinedOutput()
	}
	expectLinks := func(current, previous string) {
		t.Helper()
		for link, want := range map[string]string{"current": current, "previous": previous} {
			if got, err := r.Readlink(link); err != nil || got != want {
				t.Fatalf("%s=%q, want %q: %v", link, got, want, err)
			}
		}
	}
	unlock, ok, err := lockReleases(r)
	if err != nil || !ok {
		t.Fatalf("cannot take test release lock: %v", err)
	}
	out, err := run()
	unlock()
	if err == nil || !strings.Contains(string(out), "another Fleet installer is active") {
		t.Fatalf("manual rollback did not report the held lock: %v, %s", err, out)
	}
	expectLinks("1.261111.0", "1.261110.9")
	if out, err = run(); err != nil {
		t.Fatalf("manual rollback after unlock: %v, %s", err, out)
	}
	expectLinks("1.261110.9", "1.261111.0")
}

// Exercise the recovery script with a disposable releases root, peer verifier and service commands.
func manualCoordinatorRollback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the coordinator rollback uses the Linux releases lock")
	}
	installer, err := os.ReadFile("../../deploy/install-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	statusScript, err := os.ReadFile("../../deploy/status.sh")
	if err != nil {
		t.Fatal(err)
	}
	const current, previous = "1.261231.2", "1.261231.1"
	for _, c := range []struct {
		name, manifest, verifierExit string
		wantSwitch                   bool
	}{
		{name: "ordinary with no updater", wantSwitch: true, manifest: `{"version":"` + previous + `"}`},
		{name: "guarded applied", wantSwitch: true, manifest: `{"version":"` + previous + `","guardedTriggerDrop":true}`, verifierExit: "0"},
		{name: "guarded pending", manifest: `{"version":"` + previous + `","guardedTriggerDrop":true}`, verifierExit: "1"},
		{name: "guarded unreadable", manifest: `{"version":"` + previous + `","guardedTriggerDrop":true}`, verifierExit: "2"},
		{name: "guarded no verifier", manifest: `{"version":"` + previous + `","guardedTriggerDrop":true}`},
		{name: "invalid manifest", manifest: `{"version":"` + previous + `","guardedTriggerDrop":"true"}`},
		{name: "missing manifest"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			releases := filepath.Join(home, "releases")
			target := filepath.Join(releases, previous)
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if c.manifest != "" {
				write(filepath.Join(target, "release.json"), c.manifest)
			}
			for link, version := range map[string]string{"current": current, "previous": previous} {
				if err := os.Symlink(version, filepath.Join(releases, link)); err != nil {
					t.Fatal(err)
				}
			}
			script := filepath.Join(home, "installer")
			verifier := filepath.Join(home, "verifier")
			asFleet := filepath.Join(home, "runuser")
			for _, fixedPath := range []string{"/home/fleet/releases", "/opt/fleet/update/fleet-update", "/usr/sbin/runuser"} {
				if strings.Count(string(installer), fixedPath) != 1 {
					t.Fatalf("expected exactly one production path %q in installer", fixedPath)
				}
			}
			write(script, strings.NewReplacer(
				"/home/fleet/releases", releases,
				"/opt/fleet/update/fleet-update", verifier,
				"/usr/sbin/runuser", asFleet,
			).Replace(string(installer)))
			write(filepath.Join(home, "status.sh"), string(statusScript))
			write(asFleet, `#!/bin/sh
[ "$1 $2 $3" = '-u fleet --' ] || exit 64
shift 3
exec "$@"
`)
			write(filepath.Join(home, "systemctl"), `#!/bin/sh
printf '%s\n' "$*" >> "$TEST_SERVICES"
case "$2 $3" in 'cat fleet.service'|'restart fleet.service') exit 0;; esac
exit 1
`)
			write(filepath.Join(home, "curl"), "#!/bin/sh\nexit 0\n")
			if c.verifierExit != "" {
				write(verifier, `#!/bin/sh
[ "$1" = verify-guarded-rollback ] && [ "$2" = "$TEST_PREVIOUS" ] || exit 64
[ "$(readlink "$FLEET_RELEASES/current")" = "$TEST_CURRENT" ] || exit 65
[ "$(readlink "$FLEET_RELEASES/previous")" = "$TEST_PREVIOUS" ] || exit 66
if flock -n "$FLEET_RELEASES" true; then exit 67; fi
printf '%s\n' "$2" > "$TEST_CHECKED"
exit `+c.verifierExit+"\n")
			}
			services, checked := filepath.Join(home, "services"), filepath.Join(home, "checked")
			cmd := exec.Command("sh", script, "--rollback")
			cmd.Env = append(os.Environ(), "PATH="+home+":"+os.Getenv("PATH"), "FLEET_RELEASES="+releases,
				"TEST_SERVICES="+services, "TEST_CHECKED="+checked, "TEST_PREVIOUS="+previous, "TEST_CURRENT="+current)
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.wantSwitch {
				t.Fatalf("rollback result: %v\n%s", err, out)
			}
			wantCurrent, wantPrevious := current, previous
			if c.wantSwitch {
				wantCurrent, wantPrevious = previous, current
				log, err := os.ReadFile(services)
				if err != nil || !strings.Contains(string(log), "--user restart fleet.service") {
					t.Fatalf("coordinator fixture not restarted: %v\n%s", err, log)
				}
			} else if _, err := os.Stat(services); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused rollback touched service commands: %v", err)
			}
			for link, want := range map[string]string{"current": wantCurrent, "previous": wantPrevious} {
				got, err := os.Readlink(filepath.Join(releases, link))
				if err != nil || got != want {
					t.Fatalf("%s=%q, want %q: %v", link, got, want, err)
				}
			}
			if c.verifierExit != "" {
				if data, err := os.ReadFile(checked); err != nil || strings.TrimSpace(string(data)) != previous {
					t.Fatalf("previous was not verified under lock: %v, %q", err, data)
				}
			}
		})
	}
}

func guardedPreviousNeedsAppliedLedger(t *testing.T) {
	releases := t.TempDir()
	root, err := os.OpenRoot(releases)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const previous = "1.261231.1"
	if err := root.Mkdir(previous, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(previous+"/release.json", []byte(`{"version":"`+previous+`","guardedTriggerDrop":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(previous, "previous"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, target, reply string
		readError           error
		wantRead, wantAllow bool
	}{
		{name: "applied", target: previous, reply: "t\n", wantRead: true, wantAllow: true},
		{name: "pending", target: previous, reply: "f\n", wantRead: true},
		{name: "missing ledger", target: previous, readError: errors.New("missing ledger"), wantRead: true},
		{name: "invalid reply", target: previous, reply: "unknown", wantRead: true},
		{name: "wrong previous", target: "1.261231.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			called := false
			err := verifyGuardedRollback(root, c.target, func() ([]byte, error) {
				called = true
				return []byte(c.reply), c.readError
			})
			if called != c.wantRead || (err == nil) != c.wantAllow {
				t.Fatalf("ledger read=%t, allowed=%t: %v", called, err == nil, err)
			}
		})
	}
}
