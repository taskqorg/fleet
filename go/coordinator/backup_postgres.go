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
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const postgresBackupCause = "problem:backup:missing"

func init() {
	onStart(func(ctx context.Context, a *App) {
		host, _ := os.Hostname()
		if short, _, _ := strings.Cut(host, "."); short != "pds18" {
			return
		}
		account, err := user.Current()
		if err != nil || account.Username != "fleet" {
			return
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
			return errors.Join(freshnessErr, ingestBackupReports(ctx, a, "/backup/fleet/.reports"))
		})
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

var backupReportName = regexp.MustCompile(`^([0-9]{19})\.(postgres|postgres-restore|pre-deploy|pre-deploy-restore|pre-deploy-prune|pre-deploy-reuse|garage|garage-restore)\.[0-9]+\.report$`)

type backupReport struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Detail string    `json:"detail"`
}

func ingestBackupReports(ctx context.Context, a *App, dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		match := backupReportName.FindStringSubmatch(entry.Name())
		if match == nil || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := ingestBackupReport(ctx, a, path, match[1], match[2]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func ingestBackupReport(ctx context.Context, a *App, path, timestamp, kind string) error {
	at, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return err
	}
	bytes, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	status, detail, _ := strings.Cut(string(bytes), "\n")
	if status != "ok" && status != "error" {
		return fmt.Errorf("invalid backup report %s", filepath.Base(path))
	}
	report := backupReport{filepath.Base(path), time.Unix(0, at).UTC(), status, strings.TrimSpace(detail)}
	cause := "problem:backup:" + kind + ":failed"
	err = a.store.Write(ctx, nil, []string{"backup:" + kind}, func(q *Request) error {
		seen, err := q.db().AuditBackupReported(q.ctx(), db.AuditBackupReportedParams{Kind: kind, ReportID: report.ID})
		if err != nil || seen {
			return err
		}
		if err := audit(q, "backup:pds18", kind, nil, report, auditExtra{}); err != nil {
			return err
		}
		if status == "ok" {
			return problemClose(q, cause)
		}
		return problemRaise(q, "backup-reports", Problem{
			Cause: cause, Text: fmt.Sprintf("PDS18 %s failed. %s", kind, report.Detail),
			Severity: contract.ProblemSeverityCritical, RefreshText: true,
		})
	})
	if err != nil {
		return err
	}
	return os.Remove(path)
}
