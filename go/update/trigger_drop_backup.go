package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/obs"
	"fleet/updatedrain"
)

// The protected qualification slot is separate from ordinary backup selection and rotation.
const triggerDropBackupParent = "pre-deploy"
const triggerDropBackupSlot = "guarded-trigger-drop"
const triggerDropBackupDir = triggerDropBackupParent + "/" + triggerDropBackupSlot
const triggerDropBackupName = "fleet.dump"

type triggerDropBackupSource struct {
	SystemID      int64
	DataDirectory string // kernel device and inode of the source data directory
}

type triggerDropBackup struct {
	Source          triggerDropBackupSource
	SnapshotAt      time.Time
	Identity        string // archiveIdentity of the exact restored file
	Device          uint64
	ChangedAt       time.Time // inode change time, which survives a reboot
	SHA256          string
	OriginEvidence  string
	RestoreEvidence string
}

// Keep the original listener peer available to check against the fixed endpoint
// after the client finishes. Snapshot import ties the dump to the exporter's transaction.
func withTriggerDropBackupPeer[T any](ctx context.Context, run func() (T, error)) (T, error) {
	var empty T
	socket := filepath.Join(updatedrain.TriggerDropDatabaseSocket, ".s.PGSQL."+updatedrain.TriggerDropDatabasePort)
	dialer := net.Dialer{Timeout: time.Second}
	peer, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return empty, err
	}
	defer peer.Close()
	if err := updatedrain.CheckProductionTriggerDropPeer(ctx, peer); err != nil {
		return empty, err
	}
	source, err := run()
	if err != nil {
		return empty, err
	}
	if err := updatedrain.CheckProductionTriggerDropPeer(ctx, peer); err != nil {
		return empty, fmt.Errorf("guarded backup PostgreSQL peer changed: %w", err)
	}
	return source, nil
}

// The privileged updater reads the already-allowed postgres peer. The
// coordinator independently checks its actual connection inside the migration.
func readTriggerDropBackupSource() (triggerDropBackupSource, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	cmd := obs.CommandContext(ctx, "/usr/sbin/runuser", "-u", "postgres", "--", "/usr/bin/env", "-i",
		"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null",
		"/usr/bin/psql", "-XwAt", "-v", "ON_ERROR_STOP=1", "-F", "\t",
		"-h", updatedrain.TriggerDropDatabaseSocket, "-p", updatedrain.TriggerDropDatabasePort,
		"-U", "postgres", "-d", updatedrain.TriggerDropDatabase,
		"-c", "SELECT system_identifier, pg_catalog.current_setting('data_directory') FROM pg_catalog.pg_control_system() WHERE pg_catalog.current_database() = 'fleet' AND pg_catalog.inet_server_addr() IS NULL AND NOT pg_catalog.pg_is_in_recovery()")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	return withTriggerDropBackupPeer(ctx, func() (triggerDropBackupSource, error) {
		out, err := cmd.Output()
		if err != nil {
			return triggerDropBackupSource{}, err
		}
		return parseTriggerDropBackupSource(strings.TrimSuffix(string(out), "\n"))
	})
}

func parseTriggerDropBackupSource(line string) (triggerDropBackupSource, error) {
	var source triggerDropBackupSource
	id, dir, ok := strings.Cut(line, "\t")
	systemID, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || systemID == 0 || !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\r\n\t") {
		return source, errors.New("invalid local PostgreSQL source identity")
	}
	dataDirectory, err := triggerDropDataDirectory(dir)
	if err != nil {
		return source, errors.New("cannot identify the local PostgreSQL data directory")
	}
	return triggerDropBackupSource{systemID, dataDirectory}, nil
}

func triggerDropDataDirectory(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("PostgreSQL data directory is not a directory")
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func (u *updater) triggerDropRestoreExpiry(backup triggerDropBackup, verifyBytes bool) (time.Time, error) {
	noProof := errors.New("trigger drop requires the exact source-qualified, restore-tested PostgreSQL archive")
	if backup.Identity == "" || backup.ChangedAt.IsZero() || !fullHex(backup.SHA256, 64) || backup.Source.SystemID == 0 ||
		backup.Source.DataDirectory == "" || backup.OriginEvidence == "" || backup.RestoreEvidence == "" {
		return time.Time{}, noProof
	}
	parent, err := openTriggerDropBackupParent(u.backupDir)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", noProof, err)
	}
	defer parent.Close()
	root, slot, err := openTriggerDropBackupSlot(parent)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", noProof, err)
	}
	defer root.Close()
	now := u.now()
	expires := backup.SnapshotAt.Add(24 * time.Hour)
	if backup.SnapshotAt.IsZero() || backup.SnapshotAt.After(now) || !now.Before(expires) ||
		!qualifiedTriggerDropBackup(root, backup, now) {
		return time.Time{}, noProof
	}
	archive, err := root.OpenFile(triggerDropBackupName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", noProof, err)
	}
	defer archive.Close()
	before, err := archive.Stat()
	if err != nil || !backup.matchesArchive(before) || before.ModTime().After(now) {
		return time.Time{}, noProof
	}
	if verifyBytes {
		digest := sha256.New()
		if _, err := io.Copy(digest, archive); err != nil {
			return time.Time{}, fmt.Errorf("%w: %v", noProof, err)
		}
		if fmt.Sprintf("%x", digest.Sum(nil)) != backup.SHA256 {
			return time.Time{}, noProof
		}
	}
	mark, err := root.Lstat(triggerDropBackupName + ".verified")
	now = u.now()
	if err != nil || !trustedTriggerDropBackupFile(mark) || mark.ModTime().Before(before.ModTime()) ||
		mark.ModTime().After(now) || !now.Before(expires) || !holdsIdentity(root, triggerDropBackupName, ".verified") {
		return time.Time{}, noProof
	}
	after, err := root.Lstat(triggerDropBackupName)
	if err != nil || !backup.matchesArchive(after) || !os.SameFile(before, after) {
		return time.Time{}, noProof
	}
	if current, err := parent.Lstat(triggerDropBackupSlot); err != nil || !privateTriggerDropBackupDir(current) || !os.SameFile(slot, current) {
		return time.Time{}, noProof
	}
	return expires, nil
}

func openTriggerDropBackupParent(backupDir string) (*os.Root, error) {
	parent, err := openCheckedDir(filepath.Join(backupDir, triggerDropBackupParent))
	if err != nil {
		return nil, err
	}
	info, err := parent.Stat(".")
	if err != nil || !privateTriggerDropBackupDir(info) {
		parent.Close()
		return nil, errors.New("guarded backup parent is not a private updater directory")
	}
	return parent, nil
}

func openTriggerDropBackupSlot(parent *os.Root) (*os.Root, os.FileInfo, error) {
	before, err := parent.Lstat(triggerDropBackupSlot)
	if err != nil || !privateTriggerDropBackupDir(before) {
		return nil, nil, errors.New("guarded backup slot is not private and updater-owned")
	}
	slot, err := parent.OpenRoot(triggerDropBackupSlot)
	if err != nil {
		return nil, nil, err
	}
	if info, err := slot.Stat("."); err != nil || !os.SameFile(before, info) {
		slot.Close()
		return nil, nil, errors.New("guarded backup slot changed while opening")
	}
	return slot, before, nil
}

func privateTriggerDropBackupDir(info os.FileInfo) bool {
	return info.IsDir() && info.Mode().Perm() == 0o700 &&
		info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func trustedTriggerDropBackupFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0 &&
		info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func (backup triggerDropBackup) matchesArchive(info os.FileInfo) bool {
	return trustedTriggerDropBackupFile(info) && info.Size() > 0 && archiveIdentity(info) == backup.Identity &&
		uint64(info.Sys().(*syscall.Stat_t).Dev) == backup.Device && triggerDropArchiveChangeTime(info).Equal(backup.ChangedAt)
}
