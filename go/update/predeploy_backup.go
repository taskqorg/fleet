package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	indexTyped := "0"
	if !slices.Contains(strings.Fields(string(applied)), "20261125T2050Z_execution_pinned") {
		// The coordinator repeats this shape check under the index build lock
		// and resolves the statement inside the PostgreSQL catalog.
		out, err := exec.Command("runuser", "-u", "fleet", "--", "psql", "-XqAtc", `
SET search_path = pg_catalog, pg_temp;
SELECT count(*) = 2
FROM pg_catalog.pg_attribute
WHERE attrelid = pg_catalog.to_regclass('public.execution') AND NOT attisdropped
  AND ((attname = 'definitions' AND atttypid = 'pg_catalog.jsonb'::pg_catalog.regtype)
    OR (attname = 'started_at' AND atttypid = 'pg_catalog.timestamptz'::pg_catalog.regtype))
`, "-d", "fleet").Output()
		if err == nil && strings.TrimSpace(string(out)) == "t" {
			indexTyped = "1"
		}
	}
	cmd.Env = append(os.Environ(), "FLEET_MIGRATION_BACKUP=2", "FLEET_APPLIED_MIGRATIONS="+string(applied),
		"FLEET_BACKUP_PINNED_INDEX_TYPED="+indexTyped)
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
		path := recentVerifiedDump(u.backupDir, ver, u.now())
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

func recentVerifiedDump(root, candidate string, now time.Time) string {
	var newest string
	var at time.Time
	for _, dir := range []string{"daily", "pre-deploy"} {
		repository, err := openCheckedDir(filepath.Join(root, dir))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("read verified backups: %v", err)
			}
			continue
		}
		defer repository.Close()
		entries, err := fs.ReadDir(repository.FS(), ".")
		if err != nil {
			log.Printf("read verified backups: %v", err)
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
			} else if preDeployVersion(name) != candidate {
				if _, err := repository.Lstat(name + ".pending"); !errors.Is(err, fs.ErrNotExist) {
					continue // a different pending release may be superseded and its archive pruned
				}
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
			marker := name + ".verified"
			proof, err := repository.Lstat(marker)
			if err != nil || !proof.Mode().IsRegular() || proof.Size() != int64(len(archiveIdentity(info))) ||
				proof.ModTime().Before(snapshot) || proof.ModTime().After(now) {
				continue
			}
			f, err := repository.OpenFile(marker, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if err != nil {
				continue
			}
			identity := archiveIdentity(info)
			data, err := io.ReadAll(io.LimitReader(f, int64(len(identity)+1)))
			f.Close()
			if current, statErr := repository.Lstat(name); err == nil && string(data) == identity &&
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

func markPredeployArchive(root *os.Root, name string) error {
	marker, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parent, err := root.Open(".")
	if err != nil {
		return errors.Join(err, marker.Close())
	}
	defer parent.Close()
	return errors.Join(marker.Close(), parent.Sync())
}

// pgDump publishes the pre-deploy archive as soon as pg_dump completes. Its isolated restore check (about 25 min of
// CPU for a 6.5 GB archive on PDS18, 2026-12-15) runs after the deploy in its own unit and adds the .verified proof.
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
	root, err := openCheckedDir(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(file)
	temp := ".dump-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	defer root.Remove(temp)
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
	if err := root.Chtimes(temp, started, started); err != nil {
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
	if err := markPredeployArchive(root, name+".pending"); err != nil {
		return err
	}
	parent, err := root.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	if err := parent.Sync(); err != nil {
		return err
	}
	log.Printf("%s: completed pre-deploy dump %s bytes=%d in %s; restore check runs after the deploy", ver, name, info.Size(),
		time.Since(started).Round(time.Second))
	if err := startPredeployProof(ver, file); err != nil {
		// The deploy does not wait for the proof; a check that cannot start is reported, not fatal.
		log.Printf("%s: pre-deploy restore check not started: %v", ver, err)
		return reportBackup("pre-deploy-restore", "failed", "release="+ver+" archive=pre-deploy/"+name+" not_started")
	}
	return nil
}

// startPredeployProof runs the restore check in its own transient unit, off the deploy's critical path.
var startPredeployProof = func(ver, file string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	unit := "fleet-predeploy-restore-" + strings.ReplaceAll(ver, ".", "-")
	return exec.Command("systemd-run", "--no-block", "--collect", "--quiet", "--unit", unit,
		"--property=Type=oneshot", self, "prove-predeploy", file).Run()
}

// provePredeployDump restores a published pre-deploy archive in a scratch cluster and adds its .verified proof.
// It waits for the nightly backup lock so it never runs beside the nightly dump or restore drill.
func provePredeployDump(file string) (err error) {
	ver, name := preDeployVersion(filepath.Base(file)), filepath.Base(file)
	if ver == "" || filepath.Dir(file) != filepath.Join(backupRoot, "pre-deploy") {
		return errors.New("prove-predeploy takes a pre-deploy archive under " + backupRoot + "/pre-deploy")
	}
	detail := "release=" + ver + " archive=pre-deploy/" + name
	lock, err := os.OpenFile("/var/lib/fleet-update/postgres-backup.lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	root, err := openCheckedDir(filepath.Dir(file))
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.Join(err, errors.New("pre-deploy archive is not a non-empty regular file"))
	}
	restore := exec.Command("runuser", "-u", "fleet", "--", "nice", "-n", "19", "ionice", "-c", "2", "-n", "7",
		"/bin/bash", "-c", restorePostgresScript, "_", "-", strconv.FormatInt(info.Size(), 10))
	restore.Stdin, restore.Stderr = f, os.Stderr
	restoreStarted := time.Now()
	out, err := restore.Output()
	log.Printf("%s: pre-deploy restore check took %s", ver, time.Since(restoreStarted).Round(time.Second))
	if err != nil {
		return errors.Join(fmt.Errorf("pre-deploy restore: %w", err), reportBackup("pre-deploy-restore", "failed", detail))
	}
	proof := strings.TrimSpace(string(out))
	proofReportErr := reportBackup("pre-deploy-restore", "ok", detail+" "+proof)
	// Prove only the archive that was restored: retention may have pruned or replaced it meanwhile.
	if current, err := root.Lstat(name); err != nil || archiveIdentity(current) != archiveIdentity(info) {
		log.Printf("%s: pre-deploy archive changed during its restore check; no proof written", ver)
		return proofReportErr
	}
	tempProof := ".verified-" + rand.Text()
	marker, err := root.OpenFile(tempProof, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tempProof)
	_, writeErr := marker.WriteString(archiveIdentity(info))
	if err := errors.Join(writeErr, marker.Sync(), marker.Close()); err != nil {
		return err
	}
	if err := root.Rename(tempProof, name+".verified"); err != nil {
		return err
	}
	parent, err := root.Open(".")
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return err
	}
	log.Printf("%s: pre-deploy restore check passed %s %s", ver, name, proof)
	return proofReportErr
}

// Count restore points by release, even if a legacy release left both dump variants.
func pruneDumps(dir string, st *State, healthy ...string) (int64, error) {
	root, err := openCheckedDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var latestHealthy string
	for _, version := range healthy {
		if _, refused := st.Refused[version]; refused {
			continue
		}
		for _, marker := range []string{".pending", ".unknown"} {
			if err := root.Remove("fleet-pre-" + version + ".dump" + marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return 0, err
			}
		}
		if newer(version, latestHealthy) {
			latestHealthy = version
		}
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	pending := map[string]bool{}
	unknown := map[string]bool{}
	for _, entry := range entries {
		if archive, ok := strings.CutSuffix(entry.Name(), ".pending"); ok {
			pending[preDeployVersion(archive)] = true
		}
		if archive, ok := strings.CutSuffix(entry.Name(), ".unknown"); ok {
			unknown[preDeployVersion(archive)] = true
		}
	}
	for _, entry := range entries {
		ver := preDeployVersion(entry.Name())
		if _, refused := st.Refused[ver]; ver == "" || refused || pending[ver] || unknown[ver] || !entry.Type().IsRegular() {
			continue
		}
		name := "fleet-pre-" + ver + ".dump"
		if latestHealthy == "" {
			if err := markPredeployArchive(root, name+".unknown"); err != nil {
				return 0, err
			}
			unknown[ver] = true
		} else if newer(ver, latestHealthy) {
			// A legacy writer can leave a dump for a version that never activated.
			if err := markPredeployArchive(root, name+".pending"); err != nil {
				return 0, err
			}
			pending[ver] = true
		}
	}
	var versions []string
	keep := map[string]bool{}
	for _, entry := range entries {
		if ver := preDeployVersion(entry.Name()); ver != "" && entry.Type().IsRegular() {
			if _, refused := st.Refused[ver]; !refused && !keep[ver] && !pending[ver] && !unknown[ver] {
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
		ver := preDeployVersion(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, ".verified"), ".pending"), ".unknown"))
		if ver == "" || keep[ver] {
			continue
		}
		if _, refused := st.Refused[ver]; !refused {
			if pending[ver] && (latestHealthy == "" || newer(ver, latestHealthy)) {
				continue
			}
			if unknown[ver] && (len(versions) < 2 || !newer(versions[1], ver)) {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := root.Remove(name); err != nil {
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
