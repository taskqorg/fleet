package main

import (
	_ "embed"
	"os"
	"os/exec"
)

//go:embed backup-postgres.sh
var backupPostgresScript string

//go:embed restore-postgres.sh
var restorePostgresScript string

const (
	postgresBackupUnit = "fleet-postgres-backup"
	predeployProofUnit = "fleet-pre-deploy-restore"
	postgresBackupLock = "/var/lib/fleet-update/postgres-backup.lock"
)

func installPostgresBackup() {
	installPostgresJob(postgresBackupUnit, "PostgreSQL dump", "backup-postgres", "03:30:00", true)
	installPostgresJob("fleet-postgres-restore-proof", "PostgreSQL restore proof", "prove-postgres-backup", "05:15:00", false)
	installPostgresJob(predeployProofUnit, "pre-deploy dump restore check", "prove-pre-deploy-backup", "", false)
}

// installPostgresJob installs the service and, with a schedule, its timer.
func installPostgresJob(unit, description, subcommand, schedule string, firstRun bool) {
	service := "/etc/systemd/system/" + unit + ".service"
	limit := ""
	if schedule == "" {
		limit = "TimeoutStartSec=3h\n" // a hung check would keep the lock from the nightly dump
	}
	loadTrigger(&trigger{
		file: service,
		body: []byte(`[Unit]
Description=Fleet ` + description + `
After=postgresql.service

[Service]
Type=oneshot
ExecStart=/opt/fleet/update/fleet-update ` + subcommand + `
WorkingDirectory=/
UMask=0077
Nice=19
IOSchedulingClass=idle
` + limit),
		load: []step{{argv: []string{"systemctl", "daemon-reload"}}},
	})
	if schedule == "" || !exists(service) {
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
		file: "/etc/systemd/system/" + unit + ".timer",
		body: []byte(`[Unit]
Description=Fleet ` + description + `

[Timer]
OnCalendar=*-*-* ` + schedule + ` UTC
Persistent=true

[Install]
WantedBy=timers.target
`),
		load: steps,
	})
}

func backupPostgres(mode string) error {
	cmd := exec.Command("/bin/bash", "-c", backupPostgresScript, "fleet-postgres-backup", backupRoot, restorePostgresScript, mode, fleetBackupScript, postgresBackupLock)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
