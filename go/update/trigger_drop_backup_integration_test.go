package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func guardedArchiveProducer(t *testing.T) {
	if os.Getenv("FLEET_TEST_TRIGGER_DROP_ORIGIN") != "1" {
		t.Skip("run explicitly in the Linux check-scratch PostgreSQL fixture")
	}
	// Verify the runner's own socket and data directories before any database writes.
	tmp, err := filepath.EvalSymlinks(os.Getenv("TMPDIR"))
	if err != nil || !filepath.IsAbs(tmp) || os.Geteuid() == 0 || os.Getenv("FLEET_CHECK_SCRATCH") != "1" {
		t.Fatal("guarded archive check requires unprivileged check-scratch")
	}
	scratchSocket := os.Getenv("FLEET_CHECK_SOCKET_DIR")
	scratchTarget, err := filepath.EvalSymlinks(scratchSocket)
	socketDir := filepath.Join(scratchSocket, "pg")
	if err != nil || scratchTarget != tmp || !strings.HasPrefix(scratchSocket, "/proc/") ||
		os.Getenv("PGHOST") != socketDir || os.Getenv("PGPORT") != "54339" {
		t.Fatal("guarded archive check requires the check-scratch socket")
	}
	info, err := os.Lstat(filepath.Join(socketDir, ".s.PGSQL.54339"))
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatal("guarded archive check requires the fixture's owned Unix listener")
	}

	psqlPath, err := exec.LookPath("psql")
	if err != nil || !filepath.IsAbs(psqlPath) {
		t.Fatal("check-scratch psql is missing")
	}
	dumpPath, err := exec.LookPath("pg_dump")
	if err != nil || !filepath.IsAbs(dumpPath) {
		t.Fatal("check-scratch pg_dump is missing")
	}
	env := []string{"PATH=" + filepath.Dir(psqlPath) + ":/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null",
		"PGCONNECT_TIMEOUT=3", "TMPDIR=" + tmp}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	connect := []string{"-h", socketDir, "-p", "54339", "-U", "postgres", "-d", "fleet"}
	psql := func(ctx context.Context, args ...string) *obs.Cmd {
		command := obs.CommandContext(ctx, psqlPath, args...)
		command.Env = env
		return command
	}
	execSQL := func(database string, sql string) string {
		t.Helper()
		args := append([]string{"-XwqAt", "-v", "ON_ERROR_STOP=1"}, connect[:len(connect)-1]...)
		command := psql(ctx, append(args, database, "-c", sql)...)
		command.Stderr = os.Stderr
		out, err := command.Output()
		if err != nil {
			t.Fatalf("fixture SQL: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	execSQL("postgres", "CREATE DATABASE fleet")
	execSQL("fleet", `
		CREATE TABLE public.schema_migration (id text PRIMARY KEY);
		INSERT INTO public.schema_migration VALUES ('synthetic');
		CREATE TABLE public.task (id int PRIMARY KEY);
		INSERT INTO public.task VALUES (1);
		CREATE TABLE public.execution (id int PRIMARY KEY);
		INSERT INTO public.execution VALUES (10);
	`)
	capture := func(ctx context.Context, archive io.Writer) (triggerDropSnapshot, error) {
		return captureTriggerDropSnapshotFrom(ctx, archive, connect, psql, func(ctx context.Context, args ...string) *obs.Cmd {
			// The production exporter has returned, but the dump has not started.
			// This committed row must not appear in the restored snapshot.
			execSQL("fleet", "INSERT INTO public.task VALUES (2)")
			command := obs.CommandContext(ctx, dumpPath, args...)
			command.Env = env
			return command
		})
	}
	restore := func(ctx context.Context, archive io.Reader, size int64) ([]byte, error) {
		command := obs.CommandContext(ctx, "/bin/bash", "-c", restorePostgresScript, "_", "-", strconv.FormatInt(size, 10), scratchSocket)
		command.Env, command.Stdin = env, archive
		gracefulBackupCancel(command)
		return command.Output()
	}
	newRoot := func() string {
		t.Helper()
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, triggerDropBackupParent), 0o700); err != nil {
			t.Fatal(err)
		}
		return root
	}
	var status, detail string
	report := func(job, result, evidence string) error {
		if job != triggerDropQualificationJob {
			t.Fatalf("unexpected qualification audit job %q", job)
		}
		status, detail = result, evidence
		return nil
	}
	root := newRoot()
	if err := qualifyTriggerDropBackup(ctx, root, capture, restore, report); err != nil {
		t.Fatal(err)
	}
	slot := filepath.Join(root, triggerDropBackupDir)
	var receipt triggerDropQualification
	record, err := os.ReadFile(filepath.Join(slot, triggerDropQualificationName))
	if err != nil || json.Unmarshal(record, &receipt) != nil {
		t.Fatal("missing typed qualification")
	}
	if status != "ok" || !strings.Contains(detail, "qualification="+receipt.ID+" phase=qualified") {
		t.Fatalf("unexpected qualified audit status %q %q", status, detail)
	}
	sourceTasks := execSQL("fleet", "SELECT count(*) FROM public.task")
	if !strings.Contains(receipt.Restore, " tables=3 schema_migration_rows=1 task_rows=1 execution_rows=1") || sourceTasks != "2" {
		t.Fatalf("restore does not match the pre-insert exported snapshot: source task rows=%q, restore=%q", sourceTasks, receipt.Restore)
	}
	expectedSystemID := execSQL("fleet", "SELECT system_identifier FROM pg_catalog.pg_control_system()")
	pgData, err := os.Stat(filepath.Join(tmp, "pg"))
	if err != nil {
		t.Fatal(err)
	}
	pgStat := pgData.Sys().(*syscall.Stat_t)
	if strconv.FormatInt(receipt.Backup.Source.SystemID, 10) != expectedSystemID ||
		receipt.Backup.Source.DataDirectory != strconv.FormatUint(uint64(pgStat.Dev), 10)+":"+strconv.FormatUint(pgStat.Ino, 10) {
		t.Fatalf("wrong source identity: %+v", receipt.Backup.Source)
	}
	u := &updater{backupDir: root, now: time.Now}
	expiry, err := u.triggerDropRestoreExpiry(receipt.Backup, true)
	if err != nil || !expiry.Equal(receipt.SnapshotAt.Add(24*time.Hour)) {
		t.Fatalf("captured file and typed receipt did not verify: expiry=%v, err=%v", expiry, err)
	}
	t.Logf("exported snapshot: source task rows=%s, restored %s; archive SHA-256=%s", sourceTasks, receipt.Restore, receipt.Backup.SHA256)
	t.Logf("synthetic typed receipt: %s", strings.TrimSpace(string(record)))
	connection, err := pgx.Connect(ctx, "host="+socketDir+" port=54339 user=postgres dbname=fleet sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(context.Background())
	checkQualifiedFirstStart(t, root, receipt.Backup, connection.PgConn().PID())
	if err := qualifyTriggerDropBackup(ctx, root, capture, restore, report); err == nil ||
		!strings.Contains(err.Error(), "slot must be absent") {
		t.Fatalf("existing slot was not refused: %v", err)
	}
	var retained triggerDropQualification
	if !readJSON(filepath.Join(slot, triggerDropQualificationName), &retained) || retained != receipt {
		t.Fatal("existing qualification changed after a refused retry")
	}

	// Replay only this synthetic archive into a private second slot and stop the
	// real restore reader early. Neither a marker nor a receipt can count it.
	copyArchive := func(_ context.Context, archive io.Writer) (snapshot triggerDropSnapshot, result error) {
		original, err := os.Open(filepath.Join(slot, triggerDropBackupName))
		if err != nil {
			return snapshot, err
		}
		defer func() { result = errors.Join(result, original.Close()) }()
		_, err = io.Copy(archive, original)
		return triggerDropSnapshot{Source: receipt.Backup.Source, At: receipt.SnapshotAt}, err
	}
	negativeRoot := newRoot()
	truncated := func(ctx context.Context, archive io.Reader, size int64) ([]byte, error) {
		return restore(ctx, io.LimitReader(archive, 32), size)
	}
	if err := qualifyTriggerDropBackup(ctx, negativeRoot, copyArchive, truncated, report); err == nil ||
		!strings.Contains(err.Error(), "isolated restore") || status != "failed" {
		t.Fatalf("truncated archive passed qualification: status=%q, err=%v", status, err)
	}
	requireNoReceipt := func(root string) {
		t.Helper()
		for _, file := range []string{triggerDropBackupName + ".verified", triggerDropQualificationName} {
			if _, err := os.Lstat(filepath.Join(root, triggerDropBackupDir, file)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed producer left proven artifact %s: %v", file, err)
			}
		}
	}
	requireNoReceipt(negativeRoot)

	cancelledRoot := newRoot()
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	cancelledRestore := func(ctx context.Context, archive io.Reader, size int64) ([]byte, error) {
		proof, err := restore(ctx, archive, size)
		stop()
		return proof, err
	}
	if err := qualifyTriggerDropBackup(cancelled, cancelledRoot, copyArchive, cancelledRestore, report); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation before publishing left the producer qualified: %v", err)
	}
	requireNoReceipt(cancelledRoot)
	// A rewrite that preserves inode, length and mtime still changes the
	// kernel change time. First-start verification uses that metadata.
	archivePath := filepath.Join(slot, triggerDropBackupName)
	archive, err := os.OpenFile(archivePath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteAt([]byte{0}, 0)
	if err := errors.Join(err, archive.Close(), os.Chtimes(archivePath, receipt.SnapshotAt, receipt.SnapshotAt)); err != nil {
		t.Fatal(err)
	}
	if _, err := u.triggerDropRestoreExpiry(receipt.Backup, false); err == nil {
		t.Fatal("a rewritten archive with preserved mtime satisfied the receipt")
	}
	restores, err := filepath.Glob(filepath.Join(tmp, "fleet-pg-restore.*"))
	if err != nil || len(restores) != 0 {
		t.Fatalf("private restore cleanup unconfirmed: %v, err=%v", restores, err)
	}
	t.Log("existing slot, truncated input and cancellation refused; private restore scratch removed")
}

func checkQualifiedFirstStart(t *testing.T, backupRoot string, backup triggerDropBackup, backendPID uint32) {
	t.Helper()
	const candidate, rollback = "1.261111.0", "1.261110.9"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.u.backupDir, f.u.cacheDir = backupRoot, t.TempDir()
	f.u.triggerDropBackupSource = func() (triggerDropBackupSource, error) { return backup.Source, nil }
	releases := f.p.r
	commit := strings.Repeat("a", 40)
	for _, ver := range []string{candidate, rollback} {
		if err := releases.Mkdir(ver, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(executable, filepath.Join(f.root, ver, "fleet-coordinator")); err != nil {
			t.Fatal(err)
		}
	}
	manifest := triggerDropManifest{Version: candidate, Commit: commit, GuardedTriggerDrop: true, CheckedWith: []string{rollback}}
	if err := writeJSON(filepath.Join(f.root, rollback, "release.json"), triggerDropManifest{Version: rollback, Commit: commit}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(relink(releases, "current", candidate), relink(releases, "previous", rollback)); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := hashCoordinator(file)
	if err != nil {
		t.Fatal(err)
	}
	proof := triggerDropProof{
		Candidate: triggerDropIdentity{candidate, commit, digest},
		Rollback:  triggerDropIdentity{rollback, commit, digest},
		Evidence:  "synthetic exact pair", EvidenceSHA256: strings.Repeat("b", 64), Backup: backup,
	}
	f.u.triggerDropProof = func() (triggerDropProof, error) { return proof, nil }
	guard := triggerDropGuard{manifest: manifest}
	switched := triggerDropRollback{Candidate: proof.Candidate, Rollback: proof.Rollback, ProofSeal: proof.seal()}
	if err := f.u.saveTriggerDropRollback(switched); err != nil {
		t.Fatal(err)
	}
	approve := func(connectionPID uint32) error {
		_, err := f.u.approveTriggerDropStart(f.p, guard, candidate, os.Getpid(), connectionPID)
		return err
	}
	if err := approve(backendPID); err != nil {
		t.Fatalf("first-start exact pair with the real fixture receipt: %v", err)
	}
	if err := approve(uint32(os.Getpid())); err == nil || !strings.Contains(err.Error(), "connection does not match the backup source") {
		t.Fatalf("first start accepted a backend outside the backup data directory: %v", err)
	}
	proof.Evidence = "replacement exact-pair evidence"
	if err := approve(backendPID); err == nil || !strings.Contains(err.Error(), "checked switch receipt") {
		t.Fatalf("first start accepted a different exact-pair seal: %v", err)
	}
	t.Log("first-start helper accepted the fixture PostgreSQL backend and sealed exact pair, and refused a foreign working directory and a changed proof")
}
