package main

import (
	_ "embed"
	"os"

	"fleet/obs"
)

//go:embed backup-postgres.sh
var backupPostgresScript string

//go:embed restore-postgres.sh
var restorePostgresScript string

const (
	postgresBackupUnit = "fleet-postgres-backup"
	postgresProofUnit  = "fleet-postgres-restore-proof"
	predeployProofUnit = "fleet-pre-deploy-restore"
	postgresBackupLock = "/var/lib/fleet-update/postgres-backup.lock"
)

func installPostgresBackup() {
	// A finished dump starts its restore proof, so a verified dump under 24 hours old is missing for the time of the dump
	// and the proof only. Both end before fleet-backup.service (ClickHouse and Garage, 03:33 UTC, 2 to 3 hours) loads the
	// disk. The proof's own timer is the second chance after that job: a proved dump is not restored again.
	installPostgresJob(postgresBackupUnit, "PostgreSQL dump", "backup-postgres", "02:30:00", postgresProofUnit)
	installPostgresJob(postgresProofUnit, "PostgreSQL restore proof", "prove-postgres-backup", "08:15:00", "")
	installPostgresJob(predeployProofUnit, "pre-deploy dump restore check", "prove-pre-deploy-backup", "", "")
}

// installPostgresJob installs the service and, with a schedule, its timer. A job with a next unit starts it on success, and
// runs once when it is installed.
func installPostgresJob(unit, description, subcommand, schedule, next string) {
	service := "/etc/systemd/system/" + unit + ".service"
	limit, onSuccess := "", ""
	if next != "" {
		onSuccess = "OnSuccess=" + next + ".service\n"
	}
	if schedule == "" {
		limit = "TimeoutStartSec=3h\n" // a hung check would keep the lock from the nightly dump
	}
	loadTrigger(&trigger{
		file: service,
		body: []byte(`[Unit]
Description=Fleet ` + description + `
After=postgresql.service
` + onSuccess + `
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
	if next != "" {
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
	cmd := obs.Command("/bin/bash", "-c", backupPostgresScript, "fleet-postgres-backup", backupRoot, restorePostgresScript, mode, fleetBackupScript, postgresBackupLock)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
