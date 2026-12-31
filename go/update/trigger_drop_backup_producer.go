package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"fleet/obs"
	"fleet/updatedrain"
)

const triggerDropQualificationName = "qualification.json"
const triggerDropQualificationJob = "guarded-trigger-drop-backup"

var exportedTriggerDropSnapshot = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{8}-[1-9][0-9]*$`)

type triggerDropQualification struct {
	ID         string
	Updater    string
	SnapshotAt time.Time
	RestoredAt time.Time
	Socket     string
	Port       string
	Database   string
	Backup     triggerDropBackup
	Restore    string
}

type triggerDropSnapshot struct {
	Source triggerDropBackupSource
	At     time.Time
}

// This operator-only command prepares evidence. It never writes the exact-pair
// proof that authorizes a pending migration and never replaces an existing slot.
func prepareTriggerDropBackup() error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return errors.New("guarded backup qualification requires the existing PDS18 root operator")
	}
	unlock, ok, err := lock(postgresBackupLock)
	if err != nil {
		return err
	}
	if !ok {
		return updatedrain.ErrBusy
	}
	defer unlock()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return qualifyTriggerDropBackup(ctx, backupRoot, captureTriggerDropSnapshot, restoreTriggerDropArchive, reportBackup)
}

func restoreTriggerDropArchive(ctx context.Context, archive io.Reader, size int64) ([]byte, error) {
	restore := postgresRestoreCommand(ctx, "/usr/sbin/runuser", archive, size)
	restore.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null"}
	gracefulBackupCancel(restore)
	return restore.Output()
}

func qualifyTriggerDropBackup(
	ctx context.Context, backupDir string,
	capture func(context.Context, io.Writer) (triggerDropSnapshot, error),
	restore func(context.Context, io.Reader, int64) ([]byte, error),
	report func(job, status, detail string) error,
) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, err := openTriggerDropBackupParent(backupDir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Mkdir(triggerDropBackupSlot, 0o700); err != nil {
		return fmt.Errorf("guarded backup slot must be absent: %w", err)
	}
	slot, slotInfo, err := openTriggerDropBackupSlot(parent)
	if err != nil {
		return err
	}
	defer slot.Close()
	qualification := triggerDropQualification{
		ID: rand.Text(), Updater: version, Socket: updatedrain.TriggerDropDatabaseSocket,
		Port: updatedrain.TriggerDropDatabasePort, Database: updatedrain.TriggerDropDatabase,
	}
	phase := "capture"
	defer func() {
		status := "ok"
		if result != nil {
			status = "failed"
		}
		detail := "archive=" + triggerDropBackupDir + "/" + triggerDropBackupName +
			" qualification=" + qualification.ID + " phase=" + phase
		result = errors.Join(result, report(triggerDropQualificationJob, status, detail))
	}()
	archive, err := slot.OpenFile(triggerDropBackupName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer archive.Close()
	captured := sha256.New()
	snapshot, err := capture(ctx, io.MultiWriter(archive, captured))
	if err != nil {
		return err
	}
	qualification.SnapshotAt = snapshot.At
	if err := slot.Chtimes(triggerDropBackupName, qualification.SnapshotAt, qualification.SnapshotAt); err != nil {
		return err
	}
	if err := archive.Sync(); err != nil {
		return err
	}
	info, err := archive.Stat()
	if err != nil || info.Size() == 0 {
		return errors.New("guarded backup archive is missing or empty")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}

	phase = "restore"
	restored := sha256.New()
	proof, err := restore(ctx, io.TeeReader(archive, restored), info.Size())
	if err != nil {
		return fmt.Errorf("guarded backup isolated restore: %w", err)
	}
	digest := fmt.Sprintf("%x", captured.Sum(nil))
	if digest != fmt.Sprintf("%x", restored.Sum(nil)) || strings.TrimSpace(string(proof)) == "" {
		return errors.New("guarded restore did not consume the captured archive")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	qualification.RestoredAt, qualification.Restore = time.Now().UTC(), strings.TrimSpace(string(proof))
	qualification.Backup = triggerDropBackup{
		Source: snapshot.Source, SnapshotAt: qualification.SnapshotAt, Identity: archiveIdentity(info),
		Device: uint64(info.Sys().(*syscall.Stat_t).Dev), ChangedAt: triggerDropArchiveChangeTime(info), SHA256: digest,
		OriginEvidence: qualification.ID + "#capture", RestoreEvidence: qualification.ID + "#restore",
	}
	phase = "publish"
	current, err := parent.Lstat(triggerDropBackupSlot)
	after, statErr := slot.Lstat(triggerDropBackupName)
	if err != nil || !os.SameFile(slotInfo, current) || statErr != nil || !os.SameFile(info, after) ||
		!qualification.Backup.matchesArchive(after) {
		return errors.New("guarded backup identity changed during qualification")
	}
	if err := writeIdentity(slot, info, triggerDropBackupName+".verified"); err != nil {
		return err
	}
	if err := writeTriggerDropQualification(slot, qualification); err != nil {
		return err
	}
	if err := errors.Join(syncDir(slot), syncDir(parent)); err != nil {
		return err
	}
	phase = "qualified"
	fmt.Printf("guarded backup qualification %s is ready for independent review\n", qualification.ID)
	return nil
}

func qualifiedTriggerDropBackup(root *os.Root, backup triggerDropBackup, now time.Time) bool {
	file, err := root.OpenFile(triggerDropQualificationName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !trustedTriggerDropBackupFile(info) || info.Size() == 0 || info.Size() > 16*1024 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(file, 16*1024+1))
	var qualification triggerDropQualification
	if err != nil || len(data) > 16*1024 || json.Unmarshal(data, &qualification) != nil {
		return false
	}
	return qualification.ID != "" && qualification.Updater != "" && qualification.Backup == backup &&
		qualification.SnapshotAt.Equal(backup.SnapshotAt) && !qualification.RestoredAt.Before(backup.SnapshotAt) &&
		!qualification.RestoredAt.After(now) && strings.TrimSpace(qualification.Restore) != "" &&
		backup.OriginEvidence == qualification.ID+"#capture" && backup.RestoreEvidence == qualification.ID+"#restore" &&
		qualification.Socket == updatedrain.TriggerDropDatabaseSocket && qualification.Port == updatedrain.TriggerDropDatabasePort &&
		qualification.Database == updatedrain.TriggerDropDatabase
}

func writeTriggerDropQualification(slot *os.Root, qualification triggerDropQualification) error {
	report, err := slot.OpenFile(".qualification.tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer slot.Remove(".qualification.tmp")
	err = json.NewEncoder(report).Encode(qualification)
	if err := errors.Join(err, report.Sync(), report.Close()); err != nil {
		return err
	}
	return slot.Rename(".qualification.tmp", triggerDropQualificationName)
}

// psql keeps one read-only transaction open. pg_dump must import the snapshot
// exported by that same connection or fail before this archive can qualify.
func captureTriggerDropSnapshot(ctx context.Context, archive io.Writer) (triggerDropSnapshot, error) {
	connect := []string{"-h", updatedrain.TriggerDropDatabaseSocket, "-p", updatedrain.TriggerDropDatabasePort,
		"-U", "postgres", "-d", updatedrain.TriggerDropDatabase}
	return withTriggerDropBackupPeer(ctx, func() (triggerDropSnapshot, error) {
		return captureTriggerDropSnapshotFrom(ctx, archive, connect,
			func(ctx context.Context, args ...string) *obs.Cmd {
				return triggerDropPostgres(ctx, append([]string{"/usr/bin/psql"}, args...)...)
			},
			func(ctx context.Context, args ...string) *obs.Cmd {
				return triggerDropPostgres(ctx, append([]string{"/usr/bin/nice", "-n", "19", "/usr/bin/ionice", "-c", "3",
					"/usr/bin/pg_dump"}, args...)...)
			})
	})
}

func captureTriggerDropSnapshotFrom(ctx context.Context, archive io.Writer, connect []string,
	psql, pgDump func(context.Context, ...string) *obs.Cmd,
) (triggerDropSnapshot, error) {
	var none triggerDropSnapshot
	snapshotCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	exporter := psql(snapshotCtx, append([]string{"-XwqAt", "-v", "ON_ERROR_STOP=1", "-F", "\t"}, connect...)...)
	exporter.Stderr = os.Stderr
	in, err := exporter.StdinPipe()
	if err != nil {
		return none, err
	}
	defer in.Close()
	out, err := exporter.StdoutPipe()
	if err != nil {
		return none, err
	}
	if err := exporter.Start(); err != nil {
		return none, err
	}
	waited := false
	defer func() {
		if !waited {
			_ = in.Close()
			cancel()
			_ = exporter.Wait()
		}
	}()
	query := "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\n" +
		"SELECT system_identifier, pg_catalog.current_setting('data_directory'), " +
		"pg_catalog.to_char(pg_catalog.statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), " +
		"pg_catalog.pg_export_snapshot() " +
		"FROM pg_catalog.pg_control_system() WHERE pg_catalog.current_database() = 'fleet' " +
		"AND pg_catalog.inet_server_addr() IS NULL AND NOT pg_catalog.pg_is_in_recovery();\n" +
		"\\echo snapshot-ready\n"
	// A missing reply must not hold the shared backup lock indefinitely.
	timer := time.AfterFunc(5*time.Second, cancel)
	defer timer.Stop()
	if _, err := io.WriteString(in, query); err != nil {
		return none, err
	}
	rows := bufio.NewScanner(out)
	if !rows.Scan() {
		return none, errors.New("local PostgreSQL did not report an exported snapshot")
	}
	line := rows.Text()
	tab := strings.LastIndexByte(line, '\t')
	if tab < 0 || !exportedTriggerDropSnapshot.MatchString(line[tab+1:]) || !rows.Scan() ||
		rows.Text() != "snapshot-ready" || !timer.Stop() {
		return none, errors.New("local PostgreSQL returned an invalid exported snapshot")
	}
	identity, fields, ok := strings.Cut(line[:tab], "\t")
	dir, utc, hasTime := strings.Cut(fields, "\t")
	at, err := time.Parse(time.RFC3339Nano, utc)
	if !ok || !hasTime || err != nil || !strings.HasSuffix(utc, "Z") {
		return none, errors.New("local PostgreSQL did not report the snapshot UTC")
	}
	source, err := parseTriggerDropBackupSource(identity + "\t" + dir)
	if err != nil {
		return none, err
	}
	dump := pgDump(ctx, append([]string{"--no-password", "-Fc", "--compress=lz4", "--lock-wait-timeout=1s",
		"--snapshot=" + line[tab+1:]}, connect...)...)
	dump.Stdout, dump.Stderr = archive, os.Stderr
	if err := dump.Run(); err != nil {
		return none, fmt.Errorf("guarded backup snapshot dump: %w", err)
	}
	commitTimer := time.AfterFunc(5*time.Second, cancel)
	defer commitTimer.Stop()
	_, writeErr := io.WriteString(in, "COMMIT;\n")
	closeErr := in.Close()
	if rows.Scan() {
		return none, errors.New("unexpected output from the snapshot transaction")
	}
	waitErr := exporter.Wait()
	waited = true
	if err := errors.Join(writeErr, closeErr, rows.Err(), waitErr, snapshotCtx.Err()); err != nil {
		return none, fmt.Errorf("guarded backup snapshot transaction: %w", err)
	}
	return triggerDropSnapshot{Source: source, At: at}, nil
}

func triggerDropPostgres(ctx context.Context, args ...string) *obs.Cmd {
	env := []string{"-u", "postgres", "--", "/usr/bin/env", "-i",
		"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null", "PGCONNECT_TIMEOUT=3"}
	cmd := obs.CommandContext(ctx, "/usr/sbin/runuser", append(env, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	gracefulBackupCancel(cmd)
	return cmd
}

func gracefulBackupCancel(cmd *obs.Cmd) {
	// runuser forwards TERM to the child, allowing the restore's cleanup trap to run.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
}
