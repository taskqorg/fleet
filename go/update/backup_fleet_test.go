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
	spool := filepath.Join(dir, "receipts")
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
	for day := 2; day <= 6; day++ {
		write(filepath.Join(mirror(day), "shared name"), "same")
	}
	write(filepath.Join(mirror(2), "changed"), "old")
	write(filepath.Join(mirror(2), "removed-dir", "removed"), "keep in yesterday")
	write(filepath.Join(bucket, "shared name"), "same")
	write(filepath.Join(bucket, "empty"), "")
	write(filepath.Join(root, today.AddDate(0, 0, -1).Format("2006-01-02"), "clickhouse", "chunk"), "yesterday")
	write(filepath.Join(bucket, "changed"), "new")
	added := filepath.Join("nested\nname", "#added, \"quoted\"\r")
	write(filepath.Join(bucket, added), "new object")
	unrelated := filepath.Join(dir, "backup", "postgres", "keep")
	write(unrelated, "other backup")
	write(filepath.Join(root, "pre-deploy", "keep"), "other Fleet backup")

	write(filepath.Join(dir, "clickhouse.env"), "CLICKHOUSE_USER=invented\nCLICKHOUSE_PASSWORD=invented\n")
	write(filepath.Join(dir, "backup-garage.env"), "")
	write(filepath.Join(dir, "curl"), "#!/bin/sh\ncat >/dev/null\nprintf 'invented-id\\tBACKUP_CREATED\\n'\n")
	write(filepath.Join(dir, "date"), "#!/bin/sh\nprintf '%s\\n' "+today.Format("2006-01-02")+"\n")
	// Simulate a transfer failing after a staged inode has been written.
	wrapper := filepath.Join(dir, "rclone")
	write(wrapper, "#!/bin/sh\n[ \"$1\" = sync ] || exec \"$TEST_RCLONE\" \"$@\"\nprintf partial > \"$3/partial\"\nexit 1\n")
	run := func(mode string) ([]byte, error) {
		cmd := exec.Command("bash", "-c", fleetBackupScript, "fleet-backup", root, dir, bucket, spool)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+filepath.Dir(rclone)+":"+os.Getenv("PATH"), "TEST_RCLONE="+rclone, "BACKUP_TEST_MODE="+mode)
		return cmd.CombinedOutput()
	}
	if out, err := run(""); err == nil {
		t.Fatalf("transfer error accepted: %s", out)
	}
	stat(mirror(6))
	if _, err := os.Stat(mirror(0)); !os.IsNotExist(err) {
		t.Fatalf("failed mirror visible: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(root, ".garage.*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("failed stage left behind: %v, %v", matches, err)
	}
	// A successful transfer that omitted a nonempty source object still fails proof.
	write(wrapper, "#!/bin/sh\n[ \"$1\" != sync ] || exit 0\nexec \"$TEST_RCLONE\" \"$@\"\n")
	if out, err := run(""); err == nil || !strings.Contains(string(out), "missing") {
		t.Fatalf("incomplete tree passed proof: %v\n%s", err, out)
	}
	stat(mirror(6))
	if err := os.Remove(wrapper); err != nil {
		t.Fatal(err)
	}
	// The proof itself must be reported even if publication fails afterward.
	write(mirror(0), "publication obstacle")
	if out, err := run(""); err == nil || !strings.Contains(string(out), "garage_restore status=match") {
		t.Fatalf("publication failure lost the proof: %v\n%s", err, out)
	}
	if err := os.Remove(mirror(0)); err != nil {
		t.Fatal(err)
	}
	write(wrapper, `#!/bin/sh
set -eu
"$TEST_RCLONE" "$@"
if [ "$1" = lsf ] && [ "$BACKUP_TEST_MODE" = late ]; then
    printf later > "$2/late-before-sync"
fi
if [ "$1" = sync ]; then
    case "$BACKUP_TEST_MODE" in
        late) printf later > "$2/late" ;;
        vanished) unlink "$2/changed"; unlink "$3/changed" ;;
        unreadable) chmod 000 "$3/changed" ;;
        corrupt) printf bad > "$3/changed" ;;
    esac
fi
`)
	failedProofs := 0
	for _, failure := range []struct{ mode, evidence string }{
		{"vanished", "reason=inventory_mismatch"},
		{"unreadable", "permission denied"},
		{"corrupt", "differ"},
	} {
		if failure.mode == "unreadable" && os.Geteuid() == 0 {
			t.Log("unreadable-file case requires an unprivileged process")
			continue
		}
		if out, err := run(failure.mode); err == nil || !strings.Contains(string(out), failure.evidence) {
			t.Fatalf("%s object did not fail proof: %v\n%s", failure.mode, err, out)
		}
		failedProofs++
		stat(mirror(6))
		if _, err := os.Stat(mirror(0)); !os.IsNotExist(err) {
			t.Fatalf("%s object allowed publication: %v", failure.mode, err)
		}
		if failure.mode == "vanished" {
			write(filepath.Join(bucket, "changed"), "new")
		}
	}
	out, err := run("late")
	if err != nil {
		t.Fatalf("an object added after sync should wait for the next backup: %v\n%s", err, out)
	}
	for _, field := range []string{"garage_restore status=match tree=2026-12-10/garage/fleet objects=3 bytes=17", "free_lowest_sample_bytes=", "garage_additional_bytes=", "pruned_days=4", "pruned_allocated_bytes=", "clickhouse_pruned_allocated_bytes="} {
		if !strings.Contains(string(out), field) {
			t.Errorf("missing %q in %s", field, out)
		}
	}
	if !os.SameFile(stat(filepath.Join(mirror(2), "shared name")), stat(filepath.Join(mirror(0), "shared name"))) {
		t.Error("unchanged object did not share its inode")
	}
	read(filepath.Join(mirror(2), "changed"), "old")
	read(filepath.Join(mirror(0), "changed"), "new")
	read(filepath.Join(mirror(2), "removed-dir", "removed"), "keep in yesterday")
	read(filepath.Join(mirror(0), added), "new object")
	// Two dated trees stay by default; the four older ones go.
	for _, path := range []string{mirror(6), mirror(5), mirror(4), mirror(3), filepath.Join(mirror(0), "removed-dir", "removed"), filepath.Join(mirror(0), "late"), filepath.Join(mirror(0), "late-before-sync"), filepath.Join(root, "2026-12-09", "clickhouse")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected removal of %s: %v", path, err)
		}
	}
	stat(mirror(0))
	stat(mirror(2))

	// The next scheduled day captures both additions, while the earlier tree stays fixed.
	write(filepath.Join(dir, "date"), "#!/bin/sh\necho 2026-12-11\n")
	if out, err := run(""); err != nil || !strings.Contains(string(out), "tree=2026-12-11/garage/fleet objects=5 bytes=27") {
		t.Fatalf("next day did not prove both late additions: %v\n%s", err, out)
	}
	read(filepath.Join(mirror(-1), "late"), "later")
	read(filepath.Join(mirror(-1), "late-before-sync"), "later")
	stat(mirror(0))

	// Recover from the dated tree with both the bucket and its predecessor absent.
	if err := os.RemoveAll(bucket); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(mirror(2)); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(dir, "restored")
	if out, err := exec.Command(rclone, "copy", mirror(0), restored).CombinedOutput(); err != nil {
		t.Fatalf("independent restore: %v\n%s", err, out)
	}
	read(filepath.Join(restored, "shared name"), "same")
	read(filepath.Join(restored, "changed"), "new")
	read(filepath.Join(restored, added), "new object")
	read(filepath.Join(restored, "empty"), "")
	// The incomplete day cannot displace the preceding completed mirror.
	stat(filepath.Join(root, "2026-12-09"))
	read(unrelated, "other backup")
	proofs, err := filepath.Glob(filepath.Join(spool, "*.receipt"))
	if err != nil || len(proofs) != 9+2*failedProofs {
		t.Fatalf("expected proof and backup receipts for the failures and successful run: %v %v", proofs, err)
	}
	var nextProof, nextBackup bool
	for _, receipt := range proofs {
		body, err := os.ReadFile(receipt)
		if err != nil {
			t.Fatal(err)
		}
		nextProof = nextProof || string(body) == "garage-restore\tok\ttree=2026-12-11/garage/fleet objects=5 bytes=27\n"
		nextBackup = nextBackup || strings.HasPrefix(string(body), "fleet-backup\tok\tday=2026-12-11 ")
	}
	if !nextProof || !nextBackup {
		t.Fatal("expected same-day proof and enclosing success receipts")
	}
	read(filepath.Join(root, "pre-deploy", "keep"), "other Fleet backup")
}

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

// A coordinator outage can outlast the runtime directory. Keep the receipt on disk
// when writable, and keep reporting on the runtime filesystem during disk failure.
func TestBackupReceiptUsesDurableSpoolWithFallback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	fallback := filepath.Join(dir, "runtime", "receipts")
	home := filepath.Join(dir, "home")
	send := func(home, fallback, failSyncDir string) {
		t.Helper()
		cmd := exec.Command("bash", "-c", fleetBackupScript, "fleet-backup", "--receipt", "",
			"postgres-restore", "failed", "restore archive=fixture", fallback)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+dir+":"+os.Getenv("PATH"), "FAIL_SYNC_DIR="+failSyncDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("receipt write: %v\n%s", err, out)
		}
	}
	verify := func(dir string) string {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(dir, "*.receipt"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("receipt in %s: %v, %v", dir, matches, err)
		}
		data, err := os.ReadFile(matches[0])
		if err != nil || string(data) != "postgres-restore\tfailed\trestore archive=fixture\n" {
			t.Fatalf("unexpected receipt: %q, %v", data, err)
		}
		return filepath.Base(matches[0])
	}
	send(home, fallback, "")
	verify(filepath.Join(home, "data", "backup-receipts"))
	if _, err := os.Stat(fallback); !os.IsNotExist(err) {
		t.Fatalf("durable write should leave the volatile fallback unused: %v", err)
	}
	unavailable := filepath.Join(dir, "unavailable")
	if err := os.WriteFile(unavailable, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	send(unavailable, fallback, "")
	verify(fallback)
	verify(filepath.Join(home, "data", "backup-receipts"))

	// A failed directory sync can leave a visible durable copy as well as the
	// fallback copy. Fleet must see one receipt identity across both spools.
	syncStub := "#!/bin/sh\nif [ \"$2\" = \"$FAIL_SYNC_DIR\" ]; then exit 1; fi\nexec /usr/bin/sync \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "sync"), []byte(syncStub), 0o700); err != nil {
		t.Fatal(err)
	}
	secondHome := filepath.Join(dir, "second-home")
	secondDurable := filepath.Join(secondHome, "data", "backup-receipts")
	secondFallback := filepath.Join(dir, "second-runtime", "receipts")
	send(secondHome, secondFallback, secondDurable)
	if durable, fallback := verify(secondDurable), verify(secondFallback); durable != fallback {
		t.Fatalf("one job produced two receipt identities: %s and %s", durable, fallback)
	}

}

// A mismatch still fails the proof; the log gains aggregate counts only, no object keys.
func TestFleetBackupMismatchReportsAggregateDiagnostics(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the PDS18 backup uses GNU filesystem tools")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "backup")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// "secret-gone" leaves the source after the inventory; "secret-skipped" stays listed but is not read.
	stub := `#!/bin/sh
case "$1" in
lsf) if [ -e "$STUB_STATE" ]; then printf 'secret-skipped\nsecret-kept\n'; else : > "$STUB_STATE"; printf 'secret-gone\nsecret-kept\nsecret-skipped\n'; fi ;;
sync) printf kept > "$3/secret-kept" ;;
check) while [ $# -gt 0 ]; do [ "$1" = --match ] && m=$2; shift; done; echo secret-kept > "$m" ;;
*) exit 2 ;;
esac
`
	for name, body := range map[string]string{
		"date":              "#!/bin/sh\necho 2026-12-10\n",
		"clickhouse.env":    "CLICKHOUSE_USER=invented\nCLICKHOUSE_PASSWORD=invented\n",
		"backup-garage.env": "",
		"curl":              "#!/bin/sh\ncat >/dev/null\nprintf 'invented-id\\tBACKUP_CREATED\\n'\n",
		"rclone":            stub,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", fleetBackupScript, "fleet-backup", root, dir, "invented:bucket", filepath.Join(dir, "receipts"))
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "STUB_STATE="+filepath.Join(dir, "listed"))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "reason=inventory_mismatch") {
		t.Fatalf("mismatch accepted: %v\n%s", err, out)
	}
	want := "diagnostics inventory=3 tree_files=1 matched=1 inventory_not_matched=2 matched_not_inventory=0 fresh_listing=ok not_matched_absent_from_source=1 not_matched_still_listed=1"
	if !strings.Contains(string(out), want) {
		t.Fatalf("missing %q in %s", want, out)
	}
	if strings.Contains(string(out), "secret-") {
		t.Fatalf("object key in log: %s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "2026-12-10", "garage", "fleet")); !os.IsNotExist(err) {
		t.Fatalf("mismatch published a tree: %v", err)
	}
}
