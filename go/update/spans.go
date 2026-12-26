// The updater's spans (docs/designs/fleet-telemetry.md, "Programs and doors"): one trace per run, one span per step.
package main

import (
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"fleet/obs"
)

// spanBatchDir: where a root run leaves its spans; the coordinator reads them (go/coordinator/span_files.go).
const spanBatchDir = "/var/lib/fleet-update/spans"

// spanDestination sets where this run's spans go and returns what finishes them. A run as the executor's user appends to
// the executor's staged file, which the executor sends; a root run on PDS18 writes a batch file.
func spanDestination(command string) (done func()) {
	spool := filepath.Join(executorDataDir(), "spans")
	root := command == "pds18" || command == "backup-postgres" || command == "prove-postgres-backup" ||
		command == "prove-pre-deploy-backup" || command == "install-local" && os.Geteuid() == 0
	if root {
		batch := obs.BatchFiles(spanBatchDir)
		obs.SetSink(batch.Add)
		return func() {
			if err := batch.Write(); err != nil {
				log.Print("fleet-update: spans not kept: ", err)
			}
		}
	}
	// The executor's host id stamps the spans; without its file there is no executor to send them.
	if host, err := os.ReadFile(filepath.Join(spool, "host-id")); err == nil {
		obs.HostID = string(host)
		obs.SetSink(obs.Spool(spool))
	}
	return func() {}
}

// step is one step of a run.
func stepSpan(name, release string, fn func() error) error {
	_, s := obs.Start(context.Background(), "update."+name, obs.KindInternal)
	if release != "" {
		s.Set("fleet.release", release)
	}
	err := fn()
	s.End(err)
	return err
}

// recordFreed reports what a prune of the updater removed, in the host.cleanup span the executor's cleaners write; the
// host page adds them up (docs/designs/fleet-host-cleanup.md#freed-and-kept).
func recordFreed(bytes int64) {
	if bytes <= 0 {
		return
	}
	_, s := obs.Start(context.Background(), "host.cleanup", obs.KindCheck)
	s.Set("fleet.cleanup.trigger", "update")
	s.Set("fleet.cleanup.bytes", strconv.FormatInt(bytes, 10))
	s.End(nil)
}

// rootSize: the bytes of the files under path in r; what cannot be read counts as nothing.
func rootSize(r *os.Root, path string) int64 {
	var n int64
	_ = fs.WalkDir(r.FS(), path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
