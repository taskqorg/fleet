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
	"sync/atomic"

	"fleet/contract"
	"fleet/executor/supervise"
)

const workerSlice = "fleetwork.slice"

// workerSliceFolder is the cgroup folder of workerSlice once the startup probe found it. The heartbeat reads it.
var workerSliceFolder atomic.Pointer[string]

const workerCPUWeight = "--property=CPUWeight=100"

type workerScopeSettings struct {
	SlicePath        string
	SliceMemoryBytes uint64
	Properties       []string
	Gaps             []string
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
		workerSliceFolder.Store(&settings.SlicePath)
		e.workerScopeProperties = settings.Properties
		e.initWorkerGoTool(settings.SliceMemoryBytes)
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
	for _, file := range []string{"memory.max", "memory.high"} {
		if budget := memoryBytes(cgroupValue(settings.SlicePath, file)); budget > 0 && (settings.SliceMemoryBytes == 0 || budget < settings.SliceMemoryBytes) {
			settings.SliceMemoryBytes = budget
		}
	}
	if cgroupValue(scope, "memory.max") != "" {
		raw := os.Getenv("FLEET_WORKER_MEMORY_MAX")
		limit := memoryBytes(raw)
		if limit == 0 {
			if raw != "" {
				settings.Gaps = append(settings.Gaps, "FLEET_WORKER_MEMORY_MAX requires a positive byte count")
			}
			limit = settings.SliceMemoryBytes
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
	Peak        uint64                  `json:"peakBytes,omitempty"`
	Limit       uint64                  `json:"limitBytes,omitempty"`
	SampledPeak uint64                  `json:"sampledPeakBytes,omitempty"`
	ParentLimit uint64                  `json:"parentLimitBytes,omitempty"`
	OOMCause    contract.WorkerOOMCause `json:"oomCause,omitempty"`
}

func (m workerScopeMemory) contract() *contract.WorkerScopeMemory {
	if m.Peak == 0 && m.Limit == 0 && m.SampledPeak == 0 && m.ParentLimit == 0 && m.OOMCause == "" {
		return nil
	}
	out := &contract.WorkerScopeMemory{}
	if m.Peak > 0 {
		v := int64(m.Peak)
		out.PeakBytes = &v
	}
	if m.SampledPeak > 0 {
		v := int64(m.SampledPeak)
		out.SampledPeakBytes = &v
	}
	if m.Limit > 0 {
		v := int64(m.Limit)
		out.LimitBytes = &v
	}
	if m.ParentLimit > 0 {
		v := int64(m.ParentLimit)
		out.ParentLimitBytes = &v
	}
	if m.OOMCause != "" {
		cause := m.OOMCause
		out.OomCause = &cause
	}
	return out
}

type cgroupOOMEvents struct {
	oom     uint64
	oomKill uint64
}

func readCgroupOOMEvents(group string) (cgroupOOMEvents, bool) {
	b, err := os.ReadFile(filepath.Join(group, "memory.events.local"))
	if err != nil {
		return cgroupOOMEvents{}, false
	}
	var ev cgroupOOMEvents
	var hasOOM, hasKill bool
	for line := range strings.SplitSeq(string(b), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "oom":
			ev.oom, hasOOM = n, true
		case "oom_kill":
			ev.oomKill, hasKill = n, true
		}
	}
	return ev, hasOOM && hasKill
}

type ancestorOOMSnapshot struct {
	oom      map[string]uint64
	complete bool
}

func snapshotAncestorOOM(slicePath string) ancestorOOMSnapshot {
	return snapshotAncestorOOMUnder("/sys/fs/cgroup", slicePath)
}

func snapshotAncestorOOMUnder(cgroupRoot, slicePath string) ancestorOOMSnapshot {
	snap := ancestorOOMSnapshot{oom: map[string]uint64{}}
	if slicePath == "" || cgroupRoot == "" {
		return snap
	}
	root := filepath.Clean(cgroupRoot)
	dir := filepath.Clean(slicePath)
	prefix := root + string(filepath.Separator)
	if !strings.HasPrefix(dir, prefix) {
		return snap
	}
	complete := true
	for dir != root && strings.HasPrefix(dir, prefix) {
		ev, ok := readCgroupOOMEvents(dir)
		if !ok {
			complete = false
		} else {
			snap.oom[dir] = ev.oom
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	snap.complete = complete && len(snap.oom) > 0
	return snap
}

func detectAncestorOOM(slicePath string, before ancestorOOMSnapshot) (triggered bool, parentLimit uint64, complete bool) {
	return detectAncestorOOMUnder("/sys/fs/cgroup", slicePath, before)
}

func detectAncestorOOMUnder(cgroupRoot, slicePath string, before ancestorOOMSnapshot) (triggered bool, parentLimit uint64, complete bool) {
	if slicePath == "" || len(before.oom) == 0 {
		return false, 0, false
	}
	after := snapshotAncestorOOMUnder(cgroupRoot, slicePath)
	root := filepath.Clean(cgroupRoot)
	dir := filepath.Clean(slicePath)
	prefix := root + string(filepath.Separator)
	for dir != root && strings.HasPrefix(dir, prefix) {
		prev, hadPrev := before.oom[dir]
		curr, hasCurr := after.oom[dir]
		if hadPrev && hasCurr && curr > prev {
			triggered = true
			if parentLimit == 0 {
				parentLimit = memoryBytes(cgroupValue(dir, "memory.max"))
			}
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	complete = before.complete && after.complete
	return triggered, parentLimit, complete
}

func classifyWorkerOOM(scopeOOM uint64, scopeKillWithoutLocalOOM, limitUnlimited, ancestorOOM, ancestorsComplete bool) contract.WorkerOOMCause {
	if scopeOOM > 0 {
		return contract.WorkerOOMCauseScopeLimit
	}
	if scopeKillWithoutLocalOOM || limitUnlimited {
		if ancestorOOM {
			return contract.WorkerOOMCauseParentLimit
		}
		if ancestorsComplete {
			return contract.WorkerOOMCauseHostPressure
		}
	}
	return contract.WorkerOOMCauseUnknown
}

func sampleWorkerScope(l *live, slicePath string) {
	if !l.worker.scoped || slicePath == "" {
		return
	}
	scope := filepath.Join(slicePath, workerScope(l.worker.dir))
	l.worker.scopePeak = max(l.worker.scopePeak, memoryBytes(cgroupValue(scope, "memory.peak")))
	if ev, ok := readCgroupOOMEvents(scope); ok {
		l.worker.scopeOOM = max(l.worker.scopeOOM, ev.oom)
		if ev.oomKill > 0 && ev.oom == 0 {
			l.worker.scopeKillNoOOM = true
		}
	}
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
		proc.End(ctx.Err())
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
func workerScopeExit(ctx context.Context, dir string) (pending, oom, settled, limitUnlimited bool, memory workerScopeMemory) {
	out, err := workerSystemctl(ctx, dir, "show", "--property=ActiveState,Result,MemoryPeak,MemoryMax")
	if err != nil {
		return false, false, false, false, memory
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
			if value == "infinity" {
				limitUnlimited = true
			} else {
				memory.Limit = memoryBytes(value)
			}
		}
	}
	switch state {
	case "failed":
		oom := result == "oom-kill"
		return false, oom, oom, limitUnlimited, memory
	case "inactive":
		return false, false, result == "success", limitUnlimited, memory
	case "deactivating":
		return true, false, false, limitUnlimited, memory
	case "active", "activating":
		return stopWorkerScope(ctx, dir) == nil, false, false, limitUnlimited, memory
	default:
		return false, false, false, limitUnlimited, memory
	}
}

func resetWorkerScope(ctx context.Context, dir string) {
	// A failed transient unit retains Result until its finished receipt is durable.
	_, _ = workerSystemctl(ctx, dir, "reset-failed")
}
