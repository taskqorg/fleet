package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/executor/supervise"
)

const workerSlice = "fleetwork.slice"
const workerCPUWeight = "--property=CPUWeight=100"

type workerScopeSettings struct {
	SlicePath  string
	Properties []string
	Gaps       []string
}

// Probe under the same user manager and slice as a worker. The root controller
// list alone says nothing about delegation to a worker scope.
func (e *executor) initWorkerScope() {
	dir := filepath.Join(e.root, fmt.Sprintf("scope-probe-%d", os.Getpid()))
	cmd := newCmd(exe(), e.root)
	cmd.Args = append(cmd.Args, "worker-scope-probe", dir)
	passEnv(cmd, "FLEET_WORKER_MEMORY_MAX")
	scopeWorkerCommand(cmd, dir, workerCPUWeight)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, os.Stderr
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: workerControlTimeout})
	if err == nil {
		err = proc.Wait()
	}
	var settings workerScopeSettings
	if err == nil {
		err = json.Unmarshal([]byte(out.String()), &settings)
	}
	if err == nil {
		e.workerSlicePath = settings.SlicePath
		e.workerScopeProperties = settings.Properties
	} else {
		settings.Gaps = []string{"Group OOM isolation unavailable. Workers use detached launches."}
		fmt.Fprintln(os.Stderr, "worker scope readiness probe:", err)
	}
	if len(settings.Gaps) > 0 {
		detail := strings.Join(settings.Gaps, ", ")
		e.workerScopeReadiness = &contract.HostReadinessEntry{
			Check: contract.ReadinessCheckWorkerScope, State: contract.ReadinessProbeStateFailed, Detail: &detail, CheckedAt: new(nowMs()),
		}
		fmt.Fprintln(os.Stderr, "worker scope readiness:", detail)
	}
}

func workerScopeProbe(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("worker-scope-probe requires a scope name input")
	}
	scope, err := verifyWorkerScope(args[0])
	if err != nil {
		return err
	}
	settings := workerScopeSettings{SlicePath: filepath.Dir(scope)}
	for _, control := range []struct{ file, property string }{
		{"cpu.weight", workerCPUWeight}, {"memory.swap.max", "--property=MemorySwapMax=0"}, {"memory.max", ""},
	} {
		if cgroupValue(scope, control.file) == "" {
			settings.Gaps = append(settings.Gaps, control.file+" unavailable")
		} else if control.property != "" {
			settings.Properties = append(settings.Properties, control.property)
		}
	}
	if cgroupValue(scope, "memory.max") != "" {
		raw := os.Getenv("FLEET_WORKER_MEMORY_MAX")
		limit := memoryBytes(raw)
		if limit == 0 {
			if raw != "" {
				settings.Gaps = append(settings.Gaps, "FLEET_WORKER_MEMORY_MAX requires a positive byte count")
			}
			for _, file := range []string{"memory.max", "memory.high"} {
				if budget := memoryBytes(cgroupValue(settings.SlicePath, file)); budget > 0 && (limit == 0 || budget < limit) {
					limit = budget
				}
			}
		}
		if limit > 0 {
			settings.Properties = append(settings.Properties, fmt.Sprintf("--property=MemoryMax=%d", limit))
		}
	}
	return json.NewEncoder(os.Stdout).Encode(settings)
}

func cgroupValue(group, file string) string {
	b, _ := os.ReadFile(filepath.Join(group, file))
	return strings.TrimSpace(string(b))
}

func memoryBytes(value string) uint64 {
	bytes, err := strconv.ParseUint(value, 10, 63)
	if err != nil {
		return 0
	}
	return bytes
}

type workerScopeMemory struct {
	Peak        uint64 `json:"peakBytes,omitempty"`
	Limit       uint64 `json:"limitBytes,omitempty"`
	SampledPeak uint64 `json:"sampledPeakBytes,omitempty"`
}

func workerGoProcs() string {
	n, err := strconv.Atoi(os.Getenv("FLEET_WORKER_GOMAXPROCS"))
	if err != nil || n < 1 {
		n = 8
	}
	return strconv.Itoa(min(runtime.NumCPU(), n))
}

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
		if cgroupValue(scope, "memory.oom.group") == "1" {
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
func workerScopeExit(ctx context.Context, dir string) (pending, oom, settled bool, memory workerScopeMemory) {
	out, err := workerSystemctl(ctx, dir, "show", "--property=ActiveState,Result,MemoryPeak,MemoryMax")
	if err != nil {
		return false, false, false, memory
	}
	var state, result string
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ActiveState":
			state = value
		case "Result":
			result = value
		case "MemoryPeak":
			memory.Peak = memoryBytes(value)
		case "MemoryMax":
			memory.Limit = memoryBytes(value)
		}
	}
	switch state {
	case "failed":
		oom := result == "oom-kill"
		return false, oom, oom, memory
	case "inactive":
		return false, false, result == "success", memory
	case "deactivating":
		return true, false, false, memory
	case "active", "activating":
		return stopWorkerScope(ctx, dir) == nil, false, false, memory
	default:
		return false, false, false, memory
	}
}

func resetWorkerScope(ctx context.Context, dir string) {
	// A failed transient unit retains Result until its finished receipt is durable.
	_, _ = workerSystemctl(ctx, dir, "reset-failed")
}
