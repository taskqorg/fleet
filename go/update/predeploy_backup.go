package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/obs"
	"fleet/updatedrain"
)

const backupRoot = "/backup/fleet"

type backupMode int

const (
	backupSkip backupMode = iota
	backupMayReuse
	backupFresh
)

const guardedTriggerDrop = updatedrain.TriggerDropMigrationID

type databasePlan struct {
	mode               backupMode
	triggerDrop        bool
	triggerDropApplied bool
}

func stagedMigrates(staged string) (databasePlan, error) {
	applied, err := obs.Command("runuser", "-u", "postgres", "--", "psql", "-XAtc",
		"SELECT coalesce(to_jsonb(m)->>'id', to_jsonb(m)->>'version') FROM schema_migration m", "-d", "fleet").Output()
	if err != nil {
		return databasePlan{}, err
	}
	appliedIDs := strings.Fields(string(applied))
	plan := databasePlan{triggerDropApplied: slices.Contains(appliedIDs, guardedTriggerDrop)}
	cmd := obs.Command(filepath.Join(staged, "fleet-coordinator"), "migrations")
	indexTyped := "0"
	if !slices.Contains(appliedIDs, "20261125T2050Z_execution_pinned") {
		// The coordinator repeats this shape check under the index build lock
		// and resolves the statement inside the PostgreSQL catalog.
		out, err := obs.Command("runuser", "-u", "fleet", "--", "psql", "-XqAtc", `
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
		return plan, err
	}
	plan.mode, err = migrationBackup(string(out), string(applied))
	plan.triggerDrop = !plan.triggerDropApplied && slices.Contains(strings.Fields(string(out)), guardedTriggerDrop)
	return plan, err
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
			mode = backupFresh
		} else if mode != backupFresh {
			mode = backupMayReuse
		}
	}
	return mode, nil
}

func (u *updater) prepareDatabase(ver string, mode backupMode) error {
	switch mode {
	case backupSkip:
		log.Printf("%s: no new migration, no pre-deploy dump", ver)
		return nil
	case backupMayReuse:
		if path := recentVerifiedDump(u.backupDir, ver, u.now()); path != "" {
			log.Printf("%s: migration relies on verified dump %s", ver, path)
			return u.backupReport("pre-deploy-reuse", "ok", "release="+ver+" archive="+path)
		}
		if path := recentDump(u.backupDir, ver, u.now(), unprovedMark); path != "" {
			log.Printf("%s: a retry keeps the dump taken for this release: %s", ver, path)
			return u.backupReport("pre-deploy-reuse", "ok", "release="+ver+" archive="+path)
		}
		log.Printf("%s: no verified dump under 24 hours old, taking a full pre-deploy dump", ver)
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
	return recentDump(root, candidate, now, ".verified")
}

// recentDump names the newest full dump under 24 hours old whose mark holds its identity. An unproved dump counts only
// for the release it was taken for.
func recentDump(root, candidate string, now time.Time, mark string) string {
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
			if mark == unprovedMark && (dir == "daily" || preDeployVersion(name) != candidate) {
				continue
			}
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
			proof, err := repository.Lstat(name + mark)
			if err != nil || proof.ModTime().Before(snapshot) || proof.ModTime().After(now) {
				continue
			}
			if holdsIdentity(repository, name, mark) {
				newest, at = path, snapshot
			}
		}
	}
	return newest
}

// holdsIdentity: the mark beside the archive was written for exactly this file.
func holdsIdentity(root *os.Root, name, mark string) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := root.OpenFile(name+mark, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if stat, err := f.Stat(); err != nil || !stat.Mode().IsRegular() {
		return false
	}
	identity := archiveIdentity(info)
	data, err := io.ReadAll(io.LimitReader(f, int64(len(identity)+1)))
	current, statErr := root.Lstat(name)
	return err == nil && string(data) == identity && statErr == nil && current.Mode().IsRegular() && archiveIdentity(current) == identity
}

// writeIdentity puts the mark with the archive's identity in place in one rename.
func writeIdentity(root *os.Root, info fs.FileInfo, name string) error {
	temp := ".mark-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.WriteString(archiveIdentity(info))
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return root.Rename(temp, name)
}

func syncDir(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func reportBackup(job, status, detail string) error {
	cmd := obs.Command("runuser", "-u", "fleet", "--", "/bin/bash", "-c", fleetBackupScript, "_", "--receipt", "", job, status, detail)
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

// pgDump takes the full dump before the migration. Its restore check runs after the install (provePredeployDumps): until
// then unprovedMark says that the check is owed, and the dump does not count as verified.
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
	cmd := obs.Command("runuser", "-u", "postgres", "--", "nice", "-n", "19", "ionice", "-c", "3", "pg_dump",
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
	if err := removeMarks(root, name, owedMark, overdueMark, provingMark); err != nil { // of an earlier dump for the same release
		return err
	}
	// The marks come before the archive, so an interruption cannot leave an archive whose check nobody owes.
	if err := markPredeployArchive(root, name+".pending"); err != nil {
		return err
	}
	if err := writeIdentity(root, info, name+unprovedMark); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	if err := syncDir(root); err != nil {
		return err
	}
	log.Printf("%s: completed pre-deploy dump %s in %s, restore check after the install", ver, name, time.Since(started).Round(time.Second))
	return nil
}

// A pre-deploy dump whose restore check is still owed, and one whose check has begun.
const unprovedMark, provingMark = ".unproved", ".proving"

// owedProofs lists the dumps whose release is installed and healthy (pruneDumps took .pending away) and whose check has
// not run or was interrupted.
func owedProofs(root *os.Root) ([]string, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, entry := range entries {
		have[entry.Name()] = true
	}
	var owed []string
	for _, entry := range entries {
		name := entry.Name()
		if preDeployVersion(name) != "" && (have[name+provingMark] || have[name+unprovedMark] && !have[name+".pending"] && !have[name+".unknown"]) {
			owed = append(owed, name)
		}
	}
	return owed, nil
}

// The time a check became owed, and that its missing result was reported.
const owedMark, overdueMark = ".owed", ".overdue"

// proofLimit is how long after the install a check may stay without a result. A check takes 10 to 15 minutes, the slowest
// one took 30 (2026-12-15), and it can first wait for the nightly dump and the nightly proof: about 50 minutes in all.
// Several dumps are checked one after another, so a long queue can report the last ones early; their ok follows.
const proofLimit = 90 * time.Minute

// watchPredeployProofs runs in every pds18 pass, outside the unit that does the check: it starts that unit while a check is
// owed, and reports a check without a result after proofLimit as failed, whatever stopped it. The marks are files, so a
// reboot does not restart the clock. A check that passes later reports ok, which closes the Problem.
func watchPredeployProofs(dir string, now time.Time, start func() error, report func(job, status, detail string) error) error {
	root, err := openCheckedDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	owed, err := owedProofs(root)
	if err != nil || len(owed) == 0 {
		return err
	}
	errs := []error{start()}
	for _, name := range owed {
		if err := markPredeployArchive(root, name+owedMark); err != nil {
			errs = append(errs, err)
			continue
		}
		since, err := root.Lstat(name + owedMark)
		if err != nil || now.Sub(since.ModTime()) <= proofLimit {
			continue // no mark: the check has just finished
		}
		if _, err := root.Lstat(name + overdueMark); err == nil {
			continue
		}
		detail := "release=" + preDeployVersion(name) + " archive=pre-deploy/" + name
		if err := report("pre-deploy-restore", "failed", detail+" reason=no_result_"+strconv.Itoa(int(proofLimit.Minutes()))+"_minutes_after_the_install"); err != nil {
			errs = append(errs, err)
			continue // the next pass reports it
		}
		if holdsIdentity(root, name, ".verified") { // it passed at this very moment, and its ok may be the older report
			errs = append(errs, report("pre-deploy-restore", "ok", detail))
		}
		errs = append(errs, markPredeployArchive(root, name+overdueMark))
	}
	return errors.Join(errs...)
}

func startPredeployProof() error {
	return obs.Command("systemctl", "start", "--no-block", predeployProofUnit+".service").Run()
}

// removeMarks ignores the marks that are not there.
func removeMarks(root *os.Root, name string, marks ...string) error {
	var errs []error
	for _, mark := range marks {
		if err := root.Remove(name + mark); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// provePredeployDumps restores each owed dump once and reports the result as pre-deploy-restore: a failure opens the
// backup Problem. An interrupted check is reported as failed and not repeated, so a check that brings the host down does
// not run again. Only a passed check writes .verified.
func provePredeployDumps(dir, lockFile string, restore func(*os.File, int64) (string, error), report func(job, status, detail string) error) error {
	// The nightly dump and its restore proof hold the same lock: one restore at a time.
	l, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	root, err := openCheckedDir(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	owed, err := owedProofs(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range owed {
		detail := "release=" + preDeployVersion(name) + " archive=pre-deploy/" + name
		var proof string
		var failure error
		if _, err := root.Lstat(name + provingMark); err == nil {
			// The mark also stays when only the report failed.
			if !holdsIdentity(root, name, ".verified") {
				failure = errors.New("interrupted or not reported")
			}
		} else {
			if err := errors.Join(root.Rename(name+unprovedMark, name+provingMark), syncDir(root)); err != nil {
				errs = append(errs, err)
				continue
			}
			proof, failure = proveDump(root, name, restore)
		}
		status := "ok"
		if failure != nil {
			status, proof = "failed", "reason="+strings.Join(strings.Fields(failure.Error()), "_")
			errs = append(errs, fmt.Errorf("restore check of %s: %w", name, failure))
		}
		log.Printf("restore check of %s: %s %s", name, status, proof)
		if err := report("pre-deploy-restore", status, strings.TrimSpace(detail+" "+proof)); err != nil {
			errs = append(errs, err)
			continue // the next run reports it
		}
		errs = append(errs, removeMarks(root, name, owedMark, overdueMark, provingMark))
	}
	return errors.Join(errs...)
}

func proveDump(root *os.Root, name string, restore func(*os.File, int64) (string, error)) (string, error) {
	if !holdsIdentity(root, name, provingMark) {
		return "", errors.New("the archive changed after the dump")
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	proof, err := restore(f, info.Size())
	if err != nil {
		return "", err
	}
	if !holdsIdentity(root, name, provingMark) {
		return "", errors.New("the archive changed during the check")
	}
	if err := errors.Join(writeIdentity(root, info, name+".verified"), syncDir(root)); err != nil {
		return "", errors.Join(err, root.Remove(name+".verified"))
	}
	return strings.TrimSpace(proof), nil
}

func restoreDump(f *os.File, size int64) (string, error) {
	out, err := postgresRestoreCommand(context.Background(), "runuser", f, size).Output()
	return string(out), err
}

func postgresRestoreCommand(ctx context.Context, runuser string, archive io.Reader, size int64) *obs.Cmd {
	cmd := obs.CommandContext(ctx, runuser, "-u", "fleet", "--", "nice", "-n", "19", "ionice", "-c", "2", "-n", "7", // best-effort: the idle class starved this restore (about 30 min on 2026-12-15)
		"/bin/bash", "-c", restorePostgresScript, "_", "-", strconv.FormatInt(size, 10))
	cmd.Stdin, cmd.Stderr = archive, os.Stderr
	return cmd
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
	// A dump whose check is owed or running, and whether to keep it for that: always while the check reads it, else until its
	// missing result was reported.
	awaited := map[string]bool{}
	for _, entry := range entries {
		if archive, ok := strings.CutSuffix(entry.Name(), unprovedMark); ok {
			_, err := root.Lstat(archive + overdueMark)
			awaited[preDeployVersion(archive)] = errors.Is(err, fs.ErrNotExist)
		}
		if archive, ok := strings.CutSuffix(entry.Name(), provingMark); ok {
			awaited[preDeployVersion(archive)] = true
		}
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
			if _, installed := awaited[ver]; installed {
				continue // its release was healthy: .unknown would hide the check that is owed
			}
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
	// Two restore points stay. While the newest is unproved, the second one is the newest verified, as in the nightly
	// rotation: archives that failed their check must not push out the last good one.
	verified := func(ver string) bool { return holdsIdentity(root, "fleet-pre-"+ver+".dump", ".verified") }
	if len(versions) > 2 && !verified(versions[0]) {
		if i := slices.IndexFunc(versions, verified); i > 1 {
			good := versions[i]
			versions = slices.Insert(slices.Delete(versions, i, i+1), 1, good)
		}
	}
	for _, ver := range versions[min(2, len(versions)):] {
		if !awaited[ver] {
			delete(keep, ver)
		}
	}
	var freed int64
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		archive := name
		for _, mark := range []string{".verified", ".pending", ".unknown", unprovedMark, provingMark, owedMark, overdueMark} {
			archive = strings.TrimSuffix(archive, mark)
		}
		ver := preDeployVersion(archive)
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
		if errors.Is(err, fs.ErrNotExist) {
			continue // the restore check moved its mark
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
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
