package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Empty placeholders cannot qualify a restore or let retention remove the last good tree.
func TestFleetBackupRejectsEmptyRestore(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "backup")
	previous := filepath.Join(root, "2026-12-08", "garage", "fleet")
	if err := os.MkdirAll(previous, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "2026-12-09", "garage", "fleet"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"date":              "#!/bin/sh\necho 2026-12-10\n",
		"clickhouse.env":    "CLICKHOUSE_USER=invented\nCLICKHOUSE_PASSWORD=invented\n",
		"backup-garage.env": "",
		"curl":              "#!/bin/sh\ncat >/dev/null\nprintf 'invented-id\\tBACKUP_CREATED\\n'\n",
		"rclone":            "#!/bin/sh\ncase \"$1\" in\nlsf) echo empty ;;\nsync) touch \"$3/empty\" ;;\n*) exit 2 ;;\nesac\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", fleetBackupScript, "fleet-backup", root, dir, "invented:bucket", filepath.Join(dir, "receipts"))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "reason=no_nonempty_objects") {
		t.Fatalf("empty proof: %v\n%s", err, out)
	}
	if _, err := os.Stat(previous); err != nil {
		t.Fatalf("retention ran after empty proof: %v", err)
	}
	receipts, err := os.ReadDir(filepath.Join(dir, "receipts"))
	if err != nil || len(receipts) != 2 {
		t.Fatalf("expected proof and backup failure receipts: %v %v", receipts, err)
	}
}
