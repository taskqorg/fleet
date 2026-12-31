// Spans of the programs on the coordinator's machine that do not post them (docs/designs/fleet-telemetry.md, "Programs
// and doors"): the gateway's spool, which the coordinator drains, and the batch files of fleet-update, which runs as root,
// so the coordinator only reads them.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// updateSpanDir: where fleet-update leaves the spans of its root runs on PDS18 (go/update, spanBatchDir).
var updateSpanDir = "/var/lib/fleet-update/spans"

// updateSpanFiles remembers the batch files already stored; the store's batch keys cover a restart.
var updateSpanFiles = map[string]bool{}

// drainSpanFiles stores what waits in the two places; a file the store does not take stays for the next minute. Only the
// one minute pass calls it.
func drainSpanFiles() error {
	var errs []error
	if dir := gatewayDir(); dir != "" {
		errs = append(errs, drainSpool(filepath.Join(dir, "state", "spans")))
	}
	files, err := filepath.Glob(filepath.Join(updateSpanDir, "*.jsonl"))
	errs = append(errs, err)
	present := map[string]bool{}
	for _, f := range files {
		name := filepath.Base(f)
		if present[name] = updateSpanFiles[name]; present[name] {
			continue
		}
		if err := storeUpdateSpanFile(f, name, readProtectedUpdaterBatch); err != nil {
			errs = append(errs, err)
		} else {
			present[name] = true
		}
	}
	updateSpanFiles = present
	return errors.Join(errs...)
}

// drainSpool rotates a spool this user owns and stores what rotated out.
func drainSpool(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if lock := obs.LockSpool(dir); lock != nil {
		current := filepath.Join(dir, "current.jsonl")
		if st, err := os.Stat(current); err == nil && st.Size() > 0 {
			os.Rename(current, filepath.Join(dir, "pending-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".jsonl"))
		}
		lock.Close()
	}
	files, err := filepath.Glob(filepath.Join(dir, "pending-*.jsonl"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := storeSpanFile(f, "gateway:"+filepath.Base(f), "gateway", ""); err != nil {
			return err
		}
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

// storeSpanFile stores one file of span lines as a batch of this machine. Only spans of the file's own service that fit
// the table are taken, and none names a project.
func storeSpanFile(file, key, service, source string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return storeSpanLines(data, key, service, source)
}

func storeUpdateSpanFile(path, name string, readBatch updaterBatchReader) error {
	key := "fleet-update:" + name
	data, untrusted := readBatch(name)
	if data == nil {
		// Ordinary intake still carries diagnostic spans. It never supplies a source binding.
		reason := contract.UpdaterEvidenceReasonIntakeProtectedReadFailed
		if untrusted {
			reason = contract.UpdaterEvidenceReasonIntakeUntrustedFile
		}
		return storeSpanFile(path, key, "fleet-update", string(reason))
	}
	if _, reason := decodeUpdaterBatch(data); reason != "" {
		return storeSpanLines(data, key, "fleet-update", "intake_"+string(reason))
	}
	return storeSpanLines(data, key, "fleet-update", updaterBatchSource(name, data))
}

func storeSpanLines(data []byte, key, service, source string) error {
	var buf bytes.Buffer
	n := 0
	for _, line := range bytes.Split(data, []byte("\n")) {
		var s obs.Span
		if json.Unmarshal(line, &s) != nil || s.Service != service || !obs.Valid(&s) {
			continue
		}
		clearUpdaterEvidence(s.Attrs)
		if source != "" {
			// Keep only the coordinator's intake result, a binding or a finite failure code.
			if s.Attrs == nil {
				s.Attrs = make(map[string]string)
			}
			s.Attrs[updaterSource] = source
		}
		s.HostID = obs.HostID
		s.ProjectID, s.TaskID, s.ExecutionID, s.ExperimentID, s.AccountID = nil, nil, nil, nil, nil
		js, _ := json.Marshal(&s)
		buf.Write(js)
		buf.WriteByte('\n')
		n++
	}
	if n == 0 || spanWriter == nil {
		return nil
	}
	return spanWriter.AddBatch(key, n, buf.Bytes())
}
