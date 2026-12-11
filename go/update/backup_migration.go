package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type backupMode int

const (
	backupSkip backupMode = iota
	backupReusable
	backupFull
)

// stagedMigrates compares the staged coordinator's IDs with schema_migration IDs or legacy version numbers.
func stagedMigrates(staged string) (backupMode, error) {
	applied, err := exec.Command("runuser", "-u", "postgres", "--", "psql", "-d", "fleet", "-Atc",
		"SELECT coalesce(to_jsonb(m)->>'id', to_jsonb(m)->>'version') FROM schema_migration m").Output()
	if err != nil {
		return backupFull, err
	}
	cmd := exec.Command(filepath.Join(staged, "fleet-coordinator"), "migrations")
	cmd.Env = append(os.Environ(), "FLEET_MIGRATION_BACKUP=1", "FLEET_APPLIED_MIGRATIONS="+string(applied))
	out, err := cmd.Output()
	if err != nil {
		return backupFull, err
	}
	return migrationBackup(string(out), string(applied))
}

func migrationBackup(carried, applied string) (backupMode, error) {
	have := map[string]bool{}
	for _, id := range strings.Fields(applied) {
		have[id] = true
	}
	carried = strings.TrimSpace(carried)
	if carried == "" {
		return backupFull, errors.New("the staged coordinator lists no migration")
	}
	mode := backupSkip
	for _, line := range strings.Split(carried, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) > 2 {
			return backupFull, errors.New("invalid staged migration metadata")
		}
		reusable := len(fields) == 2 && fields[1] == "backup-reuse"
		if len(fields) == 2 && !reusable && fields[1] != "event-independent" {
			return backupFull, errors.New("invalid staged migration metadata")
		}
		if have[fields[0]] {
			continue
		}
		if reusable {
			mode = max(mode, backupReusable)
		} else {
			mode = backupFull
		}
	}
	return mode, nil
}

func (u *updater) backupBeforeInstall(state *State, ver, staged string) error {
	mode, err := u.migrates(staged)
	if err != nil {
		log.Printf("%s: migration comparison failed, taking a full pre-deploy dump: %v", ver, err)
		mode = backupFull
	}
	switch mode {
	case backupSkip:
		log.Printf("%s: no new migration, no pre-deploy dump", ver)
		return nil
	case backupReusable:
		eligible := func(archiveVersion string) bool {
			if state.Refused[archiveVersion] != "" {
				return false
			}
			last := state.Last
			return last == nil || last.Version != archiveVersion || last.Version == ver ||
				(last.State != "pending" && last.State != "error")
		}
		if archive := newestVerifiedArchive(u.backupDir, u.now(), eligible); archive.path != "" {
			recoveryPoint := archive.info.ModTime().UTC().Format(time.RFC3339)
			log.Printf("%s: relying on verified dump %s from %s", ver, archive.path, recoveryPoint)
			if u.backupDir == fleetBackupDir {
				detail := fmt.Sprintf("release=%s relying_on=%s recovery_point=%s", ver, archive.path, recoveryPoint)
				return reportAsFleet("pre-deploy-reuse", "ok", detail)
			}
			return nil
		}
	}
	file := filepath.Join(u.backupDir, "pre-deploy", "fleet-pre-"+ver+".dump")
	err = u.dumpCmd(ver, file)
	if u.backupDir == fleetBackupDir {
		status := backupStatus(err)
		detail := filepath.Base(file)
		if info, statErr := os.Stat(file); err == nil && statErr == nil {
			detail += fmt.Sprintf(" bytes=%d", info.Size())
		}
		err = errors.Join(err, reportAsFleet("pre-deploy", status, detail))
	}
	if err != nil {
		return fmt.Errorf("pre-deploy backup: %w", err)
	}
	return nil
}

// pgDump runs pg_dump as postgres and publishes a complete private full archive.
func pgDump(ver, file string) error {
	started := time.Now()
	dir, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(file)
	tmp := name + ".tmp"
	if err := dir.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	log.Printf("%s: starting pre-deploy dump %s", ver, name)
	c := exec.Command("runuser", "-u", "postgres", "--", "nice", "-n", "19", "ionice", "-c", "3", "pg_dump",
		"--no-password", "-Fc", "--compress=lz4", "--lock-wait-timeout=1s", "-d", "fleet")
	var stderr bytes.Buffer
	c.Stdout, c.Stderr = f, &stderr
	err = c.Run()
	if err == nil {
		err = dir.Chtimes(tmp, started, started)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = dir.Rename(tmp, name)
	}
	if err != nil {
		return fmt.Errorf("%w %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	log.Printf("%s: completed pre-deploy dump %s", ver, name)
	return nil
}

func preDeployVersion(name string) string {
	if !strings.HasPrefix(name, "fleet-pre-") || !strings.HasSuffix(name, ".dump") {
		return ""
	}
	ver := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(name, "fleet-pre-"), ".dump"), "-without-event")
	if !verRe.MatchString(ver) {
		return ""
	}
	return ver
}

// The last two completed migration releases may sit behind many code-only releases.
func pruneDumps(root, current, pending, replaced string, refused map[string]string) (int64, error) {
	dir := filepath.Join(root, "pre-deploy")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil || !verRe.MatchString(current) {
		return 0, err
	}
	var versions []string
	for _, entry := range entries {
		ver := preDeployVersion(entry.Name())
		if entry.Type().IsRegular() && ver != "" && ver != pending && ver != replaced && refused[ver] == "" && !newer(ver, current) && !slices.Contains(versions, ver) {
			versions = append(versions, ver)
		}
	}
	slices.SortFunc(versions, func(a, b string) int {
		if a == b {
			return 0
		}
		if newer(a, b) {
			return -1
		}
		return 1
	})
	keep := versions[:min(2, len(versions))]
	var freed int64
	for _, entry := range entries {
		name := entry.Name()
		ver := preDeployVersion(name)
		if !entry.Type().IsRegular() || ver == "" || (ver != replaced && refused[ver] == "" && (ver == pending || slices.Contains(keep, ver))) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return freed, err
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return freed, err
		}
		if info.Sys().(*syscall.Stat_t).Nlink == 1 {
			freed += allocatedBytes(info)
		}
		if root == fleetBackupDir {
			if err := asFleetBackup("revoke-backup-proof", name); err != nil {
				return freed, err
			}
		}
	}
	return freed, nil
}
