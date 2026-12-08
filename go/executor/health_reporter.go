package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// The service-only reporter uses its own journal, the executor heartbeat and the normal
// telemetry outbox. It never starts command polling or project processes.
func runHealthReporter(args []string) error {
	if len(args) != 0 {
		return errors.New("usage: executor health-reporter")
	}
	host := os.Getenv("FLEET_HOST_ID")
	root := os.Getenv("FLEET_DATA_DIR")
	if host == "" || root == "" {
		return errors.New("health-reporter requires FLEET_HOST_ID and a dedicated FLEET_DATA_DIR")
	}
	token, err := hostSecret(envOr("FLEET_HOST_SECRET_FILE", defaultSecretFile()))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(root, "executor.lock"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("Fleet is already using the reporter's data directory")
	}
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	startTelemetry(root, db, host)
	spawnOutbox(db, envOr("FLEET_COORDINATOR_URL", defaultCoordinatorURL), token, host)
	<-ctx.Done()
	return nil
}
