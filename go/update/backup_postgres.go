package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

//go:embed backup-postgres.sh
var backupPostgresScript string

//go:embed restore-postgres.sh
var restorePostgresScript string

const (
	fleetBackupDir   = "/backup/fleet"
	backupUpdater    = "/opt/fleet/update/fleet-update"
	postgresDumpUnit = "fleet-postgres-backup"
)

func installPostgresBackup() {
	const runtimeSpool = "/etc/tmpfiles.d/fleet-backup-reports.conf"
	loadTrigger(&trigger{
		file: runtimeSpool,
		body: []byte("d " + backupReportFallback + " 0700 fleet - -\n"),
		load: []step{{argv: []string{"systemd-tmpfiles", "--create", runtimeSpool}}},
	})
	installBackupTimer(postgresDumpUnit, "Fleet nightly PostgreSQL dump", "backup-postgres", "03:30:00", "postgresql.service", true)
	installBackupTimer("fleet-postgres-restore", "Fleet PostgreSQL restore proof", "prove-postgres", "05:05:00", postgresDumpUnit+".service", false)
}

func installBackupTimer(unit, description, action, clock, after string, firstRun bool) {
	const units = "/etc/systemd/system/"
	service := units + unit + ".service"
	loadTrigger(&trigger{
		file: service,
		body: fmt.Appendf(nil, `[Unit]
Description=%s
After=%s

[Service]
Type=oneshot
ExecStart=%s %s
WorkingDirectory=/
UMask=0077
Nice=19
IOSchedulingClass=idle
`, description, after, backupUpdater, action),
		load: []step{{argv: []string{"systemctl", "daemon-reload"}}},
	})
	if !exists(service) {
		return
	}
	steps := []step{
		{argv: []string{"systemctl", "daemon-reload"}},
		{argv: []string{"systemctl", "enable", unit + ".timer"}},
		{argv: []string{"systemctl", "restart", unit + ".timer"}},
	}
	if firstRun {
		steps = append(steps, step{argv: []string{"systemctl", "start", "--no-block", unit + ".service"}})
	}
	loadTrigger(&trigger{
		file: units + unit + ".timer",
		body: fmt.Appendf(nil, `[Unit]
Description=%s

[Timer]
OnCalendar=*-*-* %s UTC
Persistent=true

[Install]
WantedBy=timers.target
`, description, clock),
		load: steps,
	})
}

type postgresArchive struct {
	path string
	info os.FileInfo
}

func allocatedBytes(info os.FileInfo) int64 {
	return int64(info.Sys().(*syscall.Stat_t).Blocks) * 512
}

func (a postgresArchive) identity() string {
	st := a.info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d %d %d %d", st.Dev, st.Ino, a.info.Size(), a.info.ModTime().UnixNano())
}

// After a reboot a previously recorded runtime rejection may be gone. Require
// a completed proof from this boot before using an archive for an install.
func backupProofBoot() (string, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(boot))
	if id == "" {
		return "", errors.New("missing PostgreSQL proof boot identity")
	}
	return id, nil
}

func (a postgresArchive) qualification(boot string) string {
	return boot + " " + a.identity()
}

func newestVerifiedArchive(root string, now time.Time, eligible func(string) bool) postgresArchive {
	best := newestArchiveIn(root, "daily", now, true, nil)
	pre := newestArchiveIn(root, "pre-deploy", now, true, eligible)
	if pre.path != "" && (best.path == "" || pre.info.ModTime().After(best.info.ModTime())) {
		return pre
	}
	return best
}

func newestArchiveIn(root, dir string, now time.Time, verified bool, eligible func(string) bool) postgresArchive {
	var best postgresArchive
	var boot string
	if verified {
		var err error
		boot, err = backupProofBoot()
		if err != nil {
			return best
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return best
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		switch dir {
		case "daily":
			if _, err := time.Parse("fleet-20060102.dump", name); err != nil {
				continue
			}
		case "pre-deploy":
			ver := preDeployVersion(name)
			if ver == "" || strings.HasSuffix(name, "-without-event.dump") || (eligible != nil && !eligible(ver)) {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil || info.Size() <= 0 || info.ModTime().After(now) ||
			(best.path != "" && !info.ModTime().After(best.info.ModTime())) {
			continue
		}
		a := postgresArchive{filepath.Join(root, dir, name), info}
		if verified {
			if now.Sub(info.ModTime()) > 24*time.Hour {
				continue
			}
			marker := filepath.Join(root, ".proofs", name)
			if slices.ContainsFunc(rejectedBackupProofs(root, name), func(path string) bool {
				_, err := os.Lstat(path)
				return !errors.Is(err, os.ErrNotExist)
			}) {
				continue
			}
			// Only a small regular file written by the proof runner qualifies.
			st, err := os.Lstat(marker)
			if err != nil || !st.Mode().IsRegular() || st.Size() > 192 {
				continue
			}
			var proof string
			if !readJSON(marker, &proof) || proof != a.qualification(boot) {
				continue
			}
		}
		best = a
	}
	return best
}

func backupPostgres() error {
	cmd := exec.Command("/bin/bash", "-c", backupPostgresScript, "fleet-postgres-backup", fleetBackupDir)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	fmt.Print(string(out))
	return errors.Join(err, reportAsFleet("postgres", backupStatus(err), strings.TrimSpace(string(out))))
}

func provePostgres() error {
	now := time.Now()
	daily := newestArchiveIn(fleetBackupDir, "daily", now, false, nil)
	err := reportPostgresProof("postgres-restore", daily, now)
	pre := newestArchiveIn(fleetBackupDir, "pre-deploy", now, false, nil)
	if pre.path != "" && now.Sub(pre.info.ModTime()) <= 24*time.Hour {
		err = errors.Join(err, reportPostgresProof("pre-deploy-restore", pre, now))
	}
	return err
}

func reportPostgresProof(kind string, archive postgresArchive, now time.Time) error {
	detail, err := restorePostgresArchive(archive, now)
	if err != nil {
		// A failed recurring proof revokes an earlier qualification of this archive.
		if archive.path != "" {
			if current, statErr := os.Lstat(archive.path); statErr == nil && os.SameFile(current, archive.info) {
				err = errors.Join(err, asFleetBackup("reject-backup-proof", filepath.Base(archive.path)))
			}
		}
	}
	fmt.Println(detail)
	return errors.Join(err, reportAsFleet(kind, backupStatus(err), detail))
}

func restorePostgresArchive(archive postgresArchive, now time.Time) (string, error) {
	if archive.path == "" || now.Sub(archive.info.ModTime()) > 24*time.Hour {
		return "No full PostgreSQL archive from the past 24 hours", errors.New("missing fresh archive")
	}
	detail := fmt.Sprintf("%s bytes=%d", archive.path, archive.info.Size())
	file, err := os.Open(archive.path)
	if err != nil {
		return detail + " reason=archive_open_failed", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || (postgresArchive{archive.path, info}).identity() != archive.identity() {
		return detail + " reason=archive_changed", errors.New("archive changed before restoring")
	}
	cmd := exec.Command("runuser", "-u", "fleet", "--", "/bin/bash", "-c", restorePostgresScript, "fleet-postgres-restore")
	cmd.Stdin, cmd.Stderr = file, os.Stderr
	counts, err := cmd.Output()
	if err != nil {
		return detail + " reason=restore_or_counts_failed", err
	}
	detail += " " + strings.TrimSpace(string(counts))
	info, err = os.Lstat(archive.path)
	if err != nil || !info.Mode().IsRegular() || (postgresArchive{archive.path, info}).identity() != archive.identity() {
		return detail + " reason=archive_changed", errors.New("archive changed while restoring")
	}
	boot, err := backupProofBoot()
	if err != nil {
		return detail + " reason=boot_identity_unavailable", err
	}
	if err := asFleetBackup("record-backup-proof", filepath.Base(archive.path), archive.qualification(boot)); err != nil {
		return detail + " reason=proof_write_failed", err
	}
	return detail, nil
}

func asFleetBackup(args ...string) error {
	cmd := exec.Command("runuser", append([]string{"-u", "fleet", "--", backupUpdater}, args...)...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
