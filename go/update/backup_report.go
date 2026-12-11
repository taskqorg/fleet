package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return asFleetBackup("backup-report", kind, status, detail)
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	pattern := fmt.Sprintf(".%019d.%s.*", time.Now().UnixNano(), kind)
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = fmt.Fprintf(file, "%s\n%s\n", status, detail)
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

func changeBackupProof(name, identity string) error {
	if name != filepath.Base(name) || !strings.HasSuffix(name, ".dump") || len(identity) > 128 {
		return errors.New("invalid backup proof")
	}
	dir := filepath.Join(fleetBackupDir, ".proofs")
	path := filepath.Join(dir, name)
	if identity == "" {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(path, identity, 0o600)
}
