package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFleetBackupDatedMirrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	rclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("requires rclone")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "backup", "fleet")
	bucket := filepath.Join(dir, "bucket")
	write := func(name, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	read := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q, err %v, want %q", path, got, err, want)
		}
	}

	today := time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC)
	mirror := func(daysAgo int) string {
		return filepath.Join(root, today.AddDate(0, 0, -daysAgo).Format("2006-01-02"), "garage", "fleet")
	}
	for day := 1; day <= 5; day++ {
		write(filepath.Join(mirror(day), "shared name"), "same")
	}
	write(filepath.Join(mirror(1), "changed"), "old")
	write(filepath.Join(mirror(1), "removed"), "keep in yesterday")
	write(filepath.Join(bucket, "shared name"), "same")
	write(filepath.Join(bucket, "changed"), "new")
	write(filepath.Join(bucket, "nested", "added"), "new object")
	unrelated := filepath.Join(dir, "backup", "postgres", "keep")
	write(unrelated, "other backup")
	write(filepath.Join(root, "pre-deploy", "keep"), "other Fleet backup")

	write(filepath.Join(dir, "clickhouse.env"), "CLICKHOUSE_USER=invented\nCLICKHOUSE_PASSWORD=invented\n")
	write(filepath.Join(dir, "backup-garage.env"), "")
	write(filepath.Join(dir, "curl"), "#!/bin/sh\ncat >/dev/null\n")
	write(filepath.Join(dir, "date"), "#!/bin/sh\nprintf '%s\\n' "+today.Format("2006-01-02")+"\n")
	// Simulate a transfer failing after a staged inode has been written.
	wrapper := filepath.Join(dir, "rclone")
	write(wrapper, "#!/bin/sh\nprintf partial > \"$3/partial\"\nexit 1\n")
	run := func() ([]byte, error) {
		cmd := exec.Command("bash", "-c", fleetBackupScript, "fleet-backup", root, dir, bucket)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+filepath.Dir(rclone)+":"+os.Getenv("PATH"))
		return cmd.CombinedOutput()
	}
	if out, err := run(); err == nil {
		t.Fatalf("transfer error accepted: %s", out)
	}
	stat(mirror(5))
	if _, err := os.Stat(mirror(0)); !os.IsNotExist(err) {
		t.Fatalf("failed mirror visible: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(root, ".garage.*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("failed stage left behind: %v, %v", matches, err)
	}
	if err := os.Remove(wrapper); err != nil {
		t.Fatal(err)
	}
	out, err := run()
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, out)
	}
	for _, field := range []string{"object=reused status=match", "object=new status=match", "free_lowest_sample_bytes=", "garage_additional_bytes=", "pruned_days=4", "pruned_allocated_bytes="} {
		if !strings.Contains(string(out), field) {
			t.Errorf("missing %q in %s", field, out)
		}
	}
	if !os.SameFile(stat(filepath.Join(mirror(1), "shared name")), stat(filepath.Join(mirror(0), "shared name"))) {
		t.Error("unchanged object did not share its inode")
	}
	read(filepath.Join(mirror(1), "changed"), "old")
	read(filepath.Join(mirror(0), "changed"), "new")
	read(filepath.Join(mirror(1), "removed"), "keep in yesterday")
	read(filepath.Join(mirror(0), "nested", "added"), "new object")
	// Two dated trees stay by default; the four older ones go.
	for _, path := range []string{mirror(5), mirror(4), mirror(3), mirror(2), filepath.Join(mirror(0), "removed")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected removal of %s: %v", path, err)
		}
	}
	for day := 0; day < 2; day++ {
		stat(mirror(day))
	}
	read(unrelated, "other backup")
	read(filepath.Join(root, "pre-deploy", "keep"), "other Fleet backup")
}
