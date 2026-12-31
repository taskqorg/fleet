package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

const (
	postgresBackupCause  = "problem:backup:missing"
	backupRunCausePrefix = "problem:backup-run:"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		account, production := productionAccount()
		if !production {
			return
		}
		if host := pds18Host(); host != "" {
			databaseHostDisk.Store(&nightlyDisk{host: host})
		}
		every(ctx, "postgres-backup", time.Minute, func(ctx context.Context) error {
			text := postgresBackupProblem("/backup/fleet/daily", time.Now())
			var problems []Problem
			if text != "" {
				problems = []Problem{{Cause: postgresBackupCause, Text: text, RefreshText: true, Severity: contract.ProblemSeverityCritical}}
			}
			freshnessErr := a.store.Write(ctx, nil, []string{"problems:postgres-backup"}, func(q *Request) error {
				return problemsSync(q, "postgres-backup", problems)
			})
			receiptsErr := a.importBackupReceipts(ctx, filepath.Join(account.HomeDir, "data", "backup-receipts"),
				fmt.Sprintf("/run/user/%d/fleet-backup-receipts", os.Getuid()))
			return errors.Join(freshnessErr, receiptsErr, a.readNightlyDisk(ctx, pds18Host(), "/backup/fleet"))
		})
	})
}

// productionAccount: the account of the coordinator that serves Fleet, user fleet on pds18; false for any other one.
func productionAccount() (*user.User, bool) {
	host, _ := os.Hostname()
	if short, _, _ := strings.Cut(host, "."); short != "pds18" {
		return nil, false
	}
	account, err := user.Current()
	return account, err == nil && account.Username == "fleet"
}

// readNightlyDisk sets the placement floor of this machine's host (placementDiskFloor) from the receipts of the nights whose
// backup is still kept under root. fleet-backup.sh owns that retention (FLEET_BACKUP_KEEP_DAYS, dated_garage_trees), so an
// odd night leaves the floor together with its backup.
func (a *App) readNightlyDisk(ctx context.Context, host, root string) error {
	if host == "" {
		return nil
	}
	return a.store.Read(ctx, nil, func(q *Request) error {
		nights, err := q.db().AuditBackupDiskTaken(q.ctx())
		if err != nil {
			return err
		}
		largest := &nightlyDisk{host: host}
		for _, night := range nights {
			if _, err := os.Stat(filepath.Join(root, night.Day, "garage", "fleet")); err == nil {
				largest.taken, largest.day = float64(night.Taken), night.Day
				break
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		databaseHostDisk.Store(largest)
		return nil
	})
}

func postgresBackupProblem(dir string, now time.Time) string {
	latest, err := latestPostgresDump(dir)
	switch {
	case err != nil:
		return fmt.Sprintf("pds18 nightly PostgreSQL backup freshness is unknown. %v", err)
	case latest.IsZero():
		return "pds18 has no completed nightly PostgreSQL dump in /backup/fleet/daily."
	case latest.After(now):
		return "pds18 nightly PostgreSQL backup freshness is unknown. The newest dump has a future timestamp."
	case now.Sub(latest) > 26*time.Hour:
		return fmt.Sprintf("pds18 nightly PostgreSQL dump is older than 26 hours. Last completed %s.", latest.UTC().Format(time.RFC3339))
	default:
		return ""
	}
}

func latestPostgresDump(dir string) (time.Time, error) {
	var latest time.Time
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return latest, nil
	}
	if err != nil {
		return latest, err
	}
	for _, entry := range entries {
		if _, err := time.Parse("fleet-20060102.dump", entry.Name()); err != nil || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // retention removed an older dump after ReadDir
		}
		if err != nil {
			return latest, err
		}
		if info.Size() > 0 && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest, nil
}

var backupReceiptName = regexp.MustCompile(`^([0-9]+)-[A-Za-z0-9]{8}\.receipt$`)

func (a *App) importBackupReceipts(ctx context.Context, dirs ...string) error {
	type receipt struct {
		root         *os.Root
		name, micros string
	}
	var receipts []receipt
	var errs []error
	for _, dir := range dirs {
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a previous updater or the first run has not created the spool
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		defer root.Close()
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if m := backupStepName.FindStringSubmatch(name); m != nil && entry.Type().IsRegular() {
				if err := importBackupStep(ctx, root, name); err != nil {
					errs = append(errs, fmt.Errorf("backup step %s: %w", name, err))
				}
				continue
			}
			match := backupReceiptName.FindStringSubmatch(name)
			if match != nil && entry.Type().IsRegular() {
				receipts = append(receipts, receipt{root, name, match[1]})
			}
		}
	}
	// Preserve report order across the durable spool and the runtime fallback.
	sort.Slice(receipts, func(i, j int) bool { return receipts[i].name < receipts[j].name })
	for _, r := range receipts {
		if err := a.importBackupReceipt(ctx, r.root, r.name, r.micros); err != nil {
			errs = append(errs, fmt.Errorf("backup receipt %s: %w", r.name, err))
		}
	}
	return errors.Join(errs...)
}

// A stage of the nightly backup (fleet-backup.sh step): name, status and its start and end in Unix microseconds.
var backupStepName = regexp.MustCompile(`^([0-9]+)-[A-Za-z0-9]{8}\.step$`)
var backupStage = regexp.MustCompile(`^[a-z_]{1,40}$`)

// importBackupStep records the stage as one span of service fleet-backup, the script's own span door: it is bash.
func importBackupStep(ctx context.Context, root *os.Root, name string) error {
	content, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSuffix(string(content), "\n"), "\t")
	if len(fields) == 3 && backupStage.MatchString(fields[0]) {
		from, until, _ := strings.Cut(fields[2], " ")
		start, err1 := strconv.ParseInt(from, 10, 64)
		end, err2 := strconv.ParseInt(until, 10, 64)
		if err1 == nil && err2 == nil && end >= start {
			_, span := obs.StartAt(context.WithoutCancel(ctx), "backup."+fields[0], obs.KindInternal, time.UnixMicro(start))
			span.Service, span.DurationNs = "fleet-backup", uint64(end-start)*1000
			if fields[1] != "ok" {
				span.Fail("internal")
			}
			span.EndReading()
		}
	}
	return root.Remove(name) // a malformed stage is not a result: nothing to repeat
}

func (a *App) importBackupReceipt(ctx context.Context, root *os.Root, name, micros string) error {
	at, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return err
	}
	content, err := root.ReadFile(name)
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSuffix(string(content), "\n"), "\t")
	if len(fields) != 3 || (fields[1] != "ok" && fields[1] != "failed") || strings.ContainsAny(fields[2], "\r\n") {
		return errors.New("invalid backup receipt")
	}
	job, status, detail := fields[0], fields[1], fields[2]
	switch job {
	case "postgres-backup", "postgres-restore", "postgres-retention", "pre-deploy-backup", "pre-deploy-restore",
		"pre-deploy-reuse", "pre-deploy-retention", "fleet-backup", "garage-restore", "guarded-trigger-drop-backup":
	default:
		return errors.New("unknown backup job")
	}
	target := "backup:" + strings.TrimSuffix(name, filepath.Ext(name))
	source := "backup-run:" + job
	err = a.store.Write(ctx, nil, []string{"problems:" + source}, func(q *Request) error {
		previous, err := q.db().AuditLatestOfTargets(q.ctx(), []string{target})
		if err != nil || len(previous) != 0 {
			return err // a committed receipt may remain on disk if acknowledgement failed
		}
		record := struct {
			At     time.Time `json:"at"`
			Status string    `json:"status"`
			Detail string    `json:"detail"`
		}{time.UnixMicro(at).UTC(), status, detail}
		if err := audit(q, target, job, nil, record, auditExtra{}); err != nil {
			return err
		}
		var problems []Problem
		if status == "failed" {
			problems = []Problem{{Cause: "problem:" + source, Severity: contract.ProblemSeverityCritical, RefreshText: true,
				Text: fmt.Sprintf("pds18 %s failed at %s. %s", job, record.At.Format(time.RFC3339), detail)}}
		}
		return problemsSync(q, source, problems)
	})
	if err != nil {
		return err
	}
	return root.Remove(name)
}
