package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func backupStatus(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

func reportAsFleet(kind, status, detail string) error {
	if err := asFleetBackup("backup-report", kind, status, detail); err != nil {
		return spoolBackupReport(backupReportFallback, kind, status, detail)
	}
	return nil
}

// The coordinator only reads completed reports. Keep them until its transaction commits.
func writeBackupReport(kind, status, detail string) error {
	switch kind {
	case "postgres", "postgres-restore", "pre-deploy", "pre-deploy-restore", "pre-deploy-prune", "pre-deploy-reuse", "garage", "garage-restore":
	default:
		return errors.New("unknown backup report kind")
	}
	if status != "ok" && status != "error" {
		return errors.New("unknown backup report status")
	}
	dir := filepath.Join(fleetBackupDir, ".reports")
	if err := spoolBackupReport(dir, kind, status, detail); err != nil {
		if fallback := spoolBackupReport(backupReportFallback, kind, status, detail); fallback != nil {
			return errors.Join(err, fallback)
		}
		fmt.Fprintf(os.Stderr, "backup report retained in runtime spool: %v\n", err)
	}
	return nil
}

const backupReportFallback = "/run/fleet-backup-reports"

func prepareBackupReportFallback() error {
	return makeBackupReportDir(backupReportFallback)
}

func makeBackupReportDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	return giveBackupReportToFleet(func(uid, gid int) error { return os.Chown(dir, uid, gid) })
}

func giveBackupReportToFleet(chown func(int, int) error) error {
	if os.Geteuid() != 0 {
		return nil
	}
	account, err := user.Lookup("fleet")
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return err
	}
	return chown(uid, -1)
}

func spoolBackupReport(dir, kind, status, detail string) error {
	if err := makeBackupReportDir(dir); err != nil {
		return err
	}
	pattern := fmt.Sprintf(".%019d.%s.*", time.Now().UnixNano(), kind)
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = giveBackupReportToFleet(file.Chown)
	if err == nil {
		_, err = fmt.Fprintf(file, "%s\n%s\n", status, detail)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, strings.TrimPrefix(filepath.Base(file.Name()), ".")+".report"))
}

func rejectedBackupProofs(root, name string) []string {
	paths := []string{filepath.Join(root, ".proofs", name+".rejected")}
	if root == fleetBackupDir {
		paths = append(paths, filepath.Join(backupReportFallback, name+".rejected"))
	}
	return paths
}

func changeBackupProof(name, identity string, rejected bool) error {
	if name != filepath.Base(name) || !strings.HasSuffix(name, ".dump") || len(identity) > 192 {
		return errors.New("invalid backup proof")
	}
	dir := filepath.Join(fleetBackupDir, ".proofs")
	path := filepath.Join(dir, name)
	remove := func(file string) error {
		if err := os.Remove(file); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	rejections := rejectedBackupProofs(fleetBackupDir, name)
	if rejected {
		// Invalidate the old qualification before allocating space.
		revokeErr := remove(path)
		primaryErr := os.MkdirAll(dir, 0o700)
		if primaryErr == nil {
			primaryErr = writeJSON(rejections[0], true, 0o600)
		}
		if primaryErr == nil {
			return revokeErr
		}
		if fallbackErr := writeJSON(rejections[1], true, 0o600); fallbackErr != nil {
			return errors.Join(revokeErr, primaryErr, fallbackErr)
		}
		return revokeErr
	}
	if identity == "" {
		if err := remove(path); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := writeJSON(path, identity, 0o600); err != nil {
			return err
		}
	}
	return errors.Join(remove(rejections[0]), remove(rejections[1]))
}
