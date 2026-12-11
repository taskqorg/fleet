package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const backupRoot = "/backup/fleet"

type backupMode int

const (
	backupSkip backupMode = iota
	backupMayReuse
	backupFresh
)

func stagedMigrates(staged string) (backupMode, error) {
	applied, err := exec.Command("runuser", "-u", "postgres", "--", "psql", "-XAtc",
		"SELECT coalesce(to_jsonb(m)->>'id', to_jsonb(m)->>'version') FROM schema_migration m", "-d", "fleet").Output()
	if err != nil {
		return backupFresh, err
	}
	cmd := exec.Command(filepath.Join(staged, "fleet-coordinator"), "migrations")
	cmd.Env = append(os.Environ(), "FLEET_MIGRATION_BACKUP=2", "FLEET_APPLIED_MIGRATIONS="+string(applied))
	out, err := cmd.Output()
	if err != nil {
		return backupFresh, err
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
		return backupFresh, errors.New("the staged coordinator lists no migration")
	}
	mode := backupSkip
	for _, line := range strings.Split(carried, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) > 2 || (len(fields) == 2 && fields[1] != "reuse-safe") {
			return backupFresh, errors.New("invalid staged migration metadata")
		}
		if have[fields[0]] {
			continue
		}
		if len(fields) == 1 {
			return backupFresh, nil
		}
		mode = backupMayReuse
	}
	return mode, nil
}

func (u *updater) prepareDatabase(ver, staged string) error {
	mode, err := u.migrates(staged)
	if err != nil {
		log.Printf("%s: migration comparison failed, taking a full pre-deploy dump: %v", ver, err)
		mode = backupFresh
	}
	switch mode {
	case backupSkip:
		log.Printf("%s: no new migration, no pre-deploy dump", ver)
		return nil
	case backupMayReuse:
		path := recentVerifiedDump(u.backupDir, u.now())
		if path != "" {
			log.Printf("%s: migration relies on verified dump %s", ver, path)
			return u.backupReport("pre-deploy-reuse", "ok", "release="+ver+" archive="+path)
		}
	}
	file := filepath.Join(u.backupDir, "pre-deploy", "fleet-pre-"+ver+".dump")
	return u.dumpCmd(ver, file)
}

func preDeployVersion(name string) string {
	ver, ok := strings.CutPrefix(name, "fleet-pre-")
	if !ok || !strings.HasSuffix(ver, ".dump") {
		return ""
	}
	ver = strings.TrimSuffix(strings.TrimSuffix(ver, ".dump"), "-without-event")
	if !verRe.MatchString(ver) {
		return ""
	}
	return ver
}

// Bind a proof to the exact snapshot. Replacing or modifying the archive invalidates the proof.
func archiveIdentity(info fs.FileInfo) string {
	return fmt.Sprintf("%d %d %s\n", info.Sys().(*syscall.Stat_t).Ino, info.Size(),
		info.ModTime().UTC().Format("2006-01-02 15:04:05.000000000 -0700"))
}

func recentVerifiedDump(root string, now time.Time) string {
	var newest string
	var at time.Time
	for _, dir := range []string{"daily", "pre-deploy"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("read verified backups: %v", err)
			}
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if dir == "daily" {
				if _, err := time.Parse("fleet-20060102.dump", name); err != nil {
					continue
				}
			} else if preDeployVersion(name) == "" || strings.HasSuffix(name, "-without-event.dump") {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				continue
			}
			snapshot := info.ModTime()
			if snapshot.After(now) || now.Sub(snapshot) > 24*time.Hour || !snapshot.After(at) {
				continue
			}
			path := filepath.Join(dir, name)
			marker := filepath.Join(root, path+".verified")
			proof, err := os.Lstat(marker)
			if err != nil || !proof.Mode().IsRegular() || proof.Size() != int64(len(archiveIdentity(info))) ||
				proof.ModTime().Before(snapshot) || proof.ModTime().After(now) {
				continue
			}
			f, err := os.OpenFile(marker, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				continue
			}
			identity := archiveIdentity(info)
			data, err := io.ReadAll(io.LimitReader(f, int64(len(identity)+1)))
			f.Close()
			if current, statErr := os.Lstat(filepath.Join(root, path)); err == nil && string(data) == identity &&
				statErr == nil && current.Mode().IsRegular() && archiveIdentity(current) == identity {
				newest, at = path, snapshot
			}
		}
	}
	return newest
}

func reportBackup(job, status, detail string) error {
	cmd := exec.Command("runuser", "-u", "fleet", "--", "/bin/bash", "-c", fleetBackupScript, "_", "--receipt", "", job, status, detail)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func pgDump(ver, file string) (err error) {
	detail := "release=" + ver + " archive=pre-deploy/" + filepath.Base(file)
	defer func() {
		status := "ok"
		if err != nil {
			status = "failed"
		}
		err = errors.Join(err, reportBackup("pre-deploy-backup", status, detail))
	}()
	dir := filepath.Dir(file)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	f, err := os.CreateTemp(dir, ".fleet-pre-*.dump")
	if err != nil {
		return err
	}
	defer f.Close()
	defer os.Remove(f.Name())
	started := time.Now()
	cmd := exec.Command("runuser", "-u", "postgres", "--", "nice", "-n", "19", "ionice", "-c", "3", "pg_dump",
		"--no-password", "-Fc", "--compress=lz4", "--lock-wait-timeout=1s", "-d", "fleet")
	cmd.Stdout, cmd.Stderr = f, os.Stderr
	log.Printf("%s: starting pre-deploy dump %s", ver, filepath.Base(file))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_dump: %w", err)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Chtimes(f.Name(), started, started); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("pg_dump produced an empty archive")
	}
	detail += " bytes=" + strconv.FormatInt(info.Size(), 10)
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	restore := exec.Command("runuser", "-u", "fleet", "--", "nice", "-n", "19", "ionice", "-c", "3",
		"/bin/bash", "-c", restorePostgresScript, "_", "-", strconv.FormatInt(info.Size(), 10))
	restore.Stdin, restore.Stderr = f, os.Stderr
	out, err := restore.Output()
	if err != nil {
		return errors.Join(fmt.Errorf("pre-deploy restore: %w", err), reportBackup("pre-deploy-restore", "failed", detail))
	}
	proof := strings.TrimSpace(string(out))
	proofReportErr := reportBackup("pre-deploy-restore", "ok", "release="+ver+" archive=pre-deploy/"+filepath.Base(file)+" "+proof)
	marker, err := os.CreateTemp(dir, ".verified-*")
	if err != nil {
		return err
	}
	defer os.Remove(marker.Name())
	_, writeErr := marker.WriteString(archiveIdentity(info))
	if err := errors.Join(writeErr, marker.Sync(), marker.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), file); err != nil {
		return err
	}
	if err := os.Rename(marker.Name(), file+".verified"); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return err
	}
	log.Printf("%s: completed pre-deploy dump %s %s", ver, filepath.Base(file), proof)
	return proofReportErr
}

// Count restore points by release, even if a legacy release left both dump variants.
func pruneDumps(dir string, st *State) (int64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var versions []string
	keep := map[string]bool{}
	for _, entry := range entries {
		if ver := preDeployVersion(entry.Name()); ver != "" && entry.Type().IsRegular() {
			if _, refused := st.Refused[ver]; !refused && !keep[ver] {
				keep[ver] = true
				versions = append(versions, ver)
			}
		}
	}
	sort.Slice(versions, func(i, j int) bool { return newer(versions[i], versions[j]) })
	for _, ver := range versions[min(2, len(versions)):] {
		delete(keep, ver)
	}
	var freed int64
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if ver := preDeployVersion(strings.TrimSuffix(name, ".verified")); ver == "" || keep[ver] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Nlink == 1 {
			freed += stat.Blocks * 512
		}
	}
	return freed, errors.Join(errs...)
}
