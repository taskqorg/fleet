package main

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Run on a disposable cgroup-v2 systemd user manager:
// FLEET_TEST_RUN_SCOPE=1 go test ./executor -run '^TestWorkerScopeOOM$' -v
func TestWorkerScopeOOM(t *testing.T) {
	if fifo := os.Getenv("FLEET_TEST_SCOPE_ALLOCATE"); fifo != "" {
		gate, err := os.Open(fifo)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Close()
		if _, err := io.ReadFull(gate, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		memory := make([]byte, 128<<20)
		rand.Read(memory)
		runtime.KeepAlive(memory)
		return
	}
	if os.Getenv("FLEET_TEST_RUN_SCOPE") != "1" {
		t.Skip("requires a disposable systemd user manager with the cgroup v2 memory controller")
	}
	e, root := scriptExecutor(t)
	e.scopeWorkers = true
	newHeldPoll(t, e)
	if err := e.exchange(); err != nil {
		t.Fatalf("poll before OOM: %v", err)
	}
	spawn := func(execution string, allocate bool) (*live, *os.File) {
		t.Helper()
		dir := filepath.Join(root, execution)
		if err := os.MkdirAll(filepath.Join(dir, "output"), 0o700); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(root, execution+".fifo")
		if err := unix.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		gate, err := os.OpenFile(fifo, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gate.Close() })
		cmd := "/bin/cat"
		args := []string{cmd, fifo}
		var env []string
		if allocate {
			cmd = exe()
			args = []string{cmd, "-test.run=^TestWorkerScopeOOM$"}
			env = []string{"FLEET_TEST_SCOPE_ALLOCATE=" + fifo}
		}
		command := typedCommand(M{"kind": "script", "id": execution, "executionId": execution, "sessionId": execution, "payload": M{}})
		if err := e.launch(execution, execution, execution); err != nil {
			t.Fatal(err)
		}
		wdir := workerDirFor(root, execution)
		t.Cleanup(func() {
			_, _ = workerSystemctl(context.Background(), wdir, "stop")
			resetWorkerScope(context.Background(), wdir)
		})
		l, err := e.spawnWorker(command, workerSpec{
			Kind: "script", CommandId: execution, Execution: execution, Session: execution,
			DataDir: root, Dir: dir, Work: dir, Root: dir, CmdPath: cmd, CmdArgs: args, CmdDir: dir, CmdEnv: env, InitialSeq: 2,
		}, nil)
		if err != nil || l.worker.noStartReply {
			log, _ := os.ReadFile(filepath.Join(wdir, "worker.stderr"))
			t.Fatalf("start %s: %v, stderr: %s", execution, err, log)
		}
		e.live[execution] = l
		return l, gate
	}
	victim, gate := spawn("victim", true)
	survivor, _ := spawn("survivor", false)
	for _, l := range []*live{victim, survivor} {
		scope := workerScope(l.worker.dir)
		pid, err := os.ReadFile(filepath.Join(l.worker.dir, "worker.pid"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{strings.TrimSpace(string(pid)), strconv.Itoa(l.group)} {
			cgroup, err := os.ReadFile("/proc/" + p + "/cgroup")
			if err != nil || !strings.Contains(string(cgroup), "/"+workerSlice+"/"+scope+"\n") {
				t.Fatalf("PID %s: cgroup = %q, error = %v", p, cgroup, err)
			}
			t.Logf("%s PID %s in %s", l.commandID(), p, strings.TrimSpace(string(cgroup)))
		}
	}
	poller, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || strings.Contains(string(poller), "/"+workerSlice+"/") {
		t.Fatalf("poller cgroup = %q, error = %v", poller, err)
	}
	t.Logf("poller in %s", strings.TrimSpace(string(poller)))

	// Constrain only the disposable victim scope. Neither the work slice nor
	// any other run gets a limit from this fixture.
	limit := exec.Command("/usr/bin/systemctl", "--user", "set-property", "--runtime",
		workerScope(victim.worker.dir), "MemoryMax=64M", "MemorySwapMax=0")
	systemdUserEnv(limit)
	if out, err := limit.CombinedOutput(); err != nil {
		t.Fatalf("limit fixture: %v: %s", err, out)
	}
	cgroup, err := os.ReadFile("/proc/" + strconv.Itoa(victim.group) + "/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	controlDir := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(cgroup), "0::"))
	if max, err := os.ReadFile(filepath.Join(controlDir, "memory.max")); err != nil || strings.TrimSpace(string(max)) != "67108864" {
		t.Fatalf("victim memory.max = %q, error = %v", max, err)
	}
	if group, err := os.ReadFile(filepath.Join(controlDir, "memory.oom.group")); err != nil || strings.TrimSpace(string(group)) != "1" {
		t.Fatalf("victim memory.oom.group = %q, error = %v", group, err)
	}
	if _, err := gate.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	settle(t, e, "victim")
	var status, reason string
	if err := e.db.QueryRow(`SELECT json_extract(body,'$.status'), COALESCE(json_extract(body,'$.error'),'')
		FROM outbox WHERE route='/api/hosts/receipts' AND json_extract(body,'$.commandId')='victim'`).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || reason != "out of memory" {
		t.Fatalf("victim receipt = %q, %q", status, reason)
	}
	if _, err := e.pollWait(t.Context(), 0); err != nil {
		t.Fatalf("poll after OOM: %v", err)
	}
	if resp, err := workerCall(survivor.worker.sock, workerControlReq{Action: "ping"}); err != nil || !resp.Ok {
		t.Fatalf("survivor ping = %+v, %v", resp, err)
	}
	t.Log("victim failed out of memory, poll succeeded, sibling worker answered ping")
}
