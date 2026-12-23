package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"fleet/executor/supervise"
)

const workerSlice = "fleetwork.slice"

func workerScope(dir string) string {
	return fmt.Sprintf("fleet-run-%x.scope", sha256.Sum256([]byte(dir)))
}

func systemdUserEnv(cmd *exec.Cmd) {
	setEnv(cmd, "XDG_RUNTIME_DIR", envOr("XDG_RUNTIME_DIR", fmt.Sprintf("/run/user/%d", os.Getuid())))
	passEnv(cmd, "DBUS_SESSION_BUS_ADDRESS")
}

func scopeWorkerCommand(cmd *exec.Cmd, dir string, properties ...string) {
	cmd.Path = "/usr/bin/systemd-run"
	scope := append([]string{cmd.Path, "--user", "--scope", "--quiet", "--no-ask-password",
		"--expand-environment=no", // systemd 259 expands ${…} in the arguments of --scope
		"--slice=" + workerSlice, "--unit=" + workerScope(dir),
		"--property=OOMPolicy=kill", "--property=MemoryAccounting=yes"}, properties...)
	cmd.Args = append(append(scope, "--"), cmd.Args...)
	systemdUserEnv(cmd)
}

func verifyWorkerScope(dir string) (string, error) {
	const cgroupRoot = "/sys/fs/cgroup"
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read worker cgroup: %w", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if !ok || !strings.HasSuffix(path, "/"+workerSlice+"/"+workerScope(dir)) {
			continue
		}
		scope := filepath.Join(cgroupRoot, path)
		group, err := os.ReadFile(filepath.Join(scope, "memory.oom.group"))
		if err == nil && strings.TrimSpace(string(group)) == "1" {
			return scope, nil
		}
		break
	}
	return "", fmt.Errorf("worker scope %s requires cgroup v2 group OOM killing", workerScope(dir))
}

func workerSystemctl(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := newCmd("/usr/bin/systemctl", "")
	cmd.Args = append(cmd.Args, "--user", "--no-ask-password")
	cmd.Args = append(cmd.Args, args...)
	cmd.Args = append(cmd.Args, "--", workerScope(dir))
	systemdUserEnv(cmd)
	var out strings.Builder
	cmd.Stdout = &out
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: workerControlTimeout})
	if err != nil {
		return "", err
	}
	select {
	case <-proc.Done():
	case <-ctx.Done():
		proc.Kill()
	}
	err = proc.Wait()
	return out.String(), err
}

func stopWorkerScope(ctx context.Context, dir string) error {
	_, err := workerSystemctl(ctx, dir, "stop", "--no-block")
	return err
}

// Systemd checks OOM counters before it marks an empty scope inactive or failed.
// Only read the result after that transition. A dead worker can leave descendants
// in the scope, so ask systemd to stop an active scope without waiting on its job.
func workerScopeExit(ctx context.Context, dir string) (pending, oom, settled bool) {
	out, err := workerSystemctl(ctx, dir, "show", "--property=ActiveState", "--property=Result")
	if err != nil {
		return false, false, false
	}
	var state, result string
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ActiveState":
			state = value
		case "Result":
			result = value
		}
	}
	switch state {
	case "failed":
		oom := result == "oom-kill"
		return false, oom, oom
	case "inactive":
		return false, false, result == "success"
	case "deactivating":
		return true, false, false
	case "active", "activating":
		return stopWorkerScope(ctx, dir) == nil, false, false
	default:
		return false, false, false
	}
}

func resetWorkerScope(ctx context.Context, dir string) {
	// A failed transient unit retains Result until its finished receipt is durable.
	_, _ = workerSystemctl(ctx, dir, "reset-failed")
}
