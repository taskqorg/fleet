package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/errtrack"
	"fleet/phaseadmission"
)

// workSliceReading is the headroom of the work slice this process runs in.
func workSliceReading() (capacitySnapshot, error) {
	const root = "/sys/fs/cgroup"
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return capacitySnapshot{}, err
	}
	at := time.Now()
	free, total, ok := memory()
	if !ok || free < 0 {
		return capacitySnapshot{}, fmt.Errorf("host memory unavailable")
	}
	_, path, _ := strings.Cut(string(b), "0::")
	before, _, found := strings.Cut(path, "/"+workerSlice+"/")
	if !found {
		return capacitySnapshot{}, fmt.Errorf("not in %s", workerSlice)
	}
	s, err := observeCapacity(root, filepath.Join(root, before, workerSlice), uint64(free), at)
	if err == nil && total > 0 {
		s.Ceiling = min(s.Ceiling, uint64(total))
	}
	return s, err
}

// Only anonymous bytes in an exclusive ticket scope are credited. File cache
// can already contribute to MemAvailable. Direct sibling scopes are disjoint.
func (e *executor) heavyCommandSample(scopes map[phaseadmission.Ticket]string) (phaseadmission.Sample, error) {
	at := time.Now()
	type charge struct {
		info  os.FileInfo
		bytes uint64
	}
	before := make(map[phaseadmission.Ticket]charge)
	owners := make(map[string]int)
	for ticket, scope := range scopes {
		if filepath.Dir(scope) != e.workerSlicePath {
			continue
		}
		owners[scope]++
		info, bytes := heavyScopeAnon(scope)
		if info != nil {
			before[ticket] = charge{info, bytes}
		}
	}
	// observeCapacity already applies the actual work slice and its ancestors.
	// Use host MemAvailable here, without the reporter's reclaim-adjusted cgroup.
	free, total, ok := physicalMemory()
	if !ok || free < 0 || total <= 0 {
		return phaseadmission.Sample{}, fmt.Errorf("host memory unavailable")
	}
	s, err := observeCapacity("/sys/fs/cgroup", e.workerSlicePath, uint64(free), at)
	s.Ceiling = min(s.Ceiling, uint64(total))
	out := phaseadmission.Sample{At: s.At, Free: s.Free, Ceiling: s.Ceiling, LimitedBy: s.LimitedBy, LimitPath: s.LimitPath, Charged: make(map[phaseadmission.Ticket]uint64)}
	for ticket, entry := range before {
		scope := scopes[ticket]
		if owners[scope] != 1 {
			continue
		}
		info, bytes := heavyScopeAnon(scope)
		if info != nil && os.SameFile(info, entry.info) {
			out.Charged[ticket] = min(entry.bytes, bytes)
		}
	}
	return out, err
}

func heavyScopeAnon(scope string) (os.FileInfo, uint64) {
	info, err := os.Stat(scope)
	if err != nil {
		return nil, 0
	}
	stat, err := os.ReadFile(filepath.Join(scope, "memory.stat"))
	if err != nil {
		return nil, 0
	}
	for row := range strings.SplitSeq(string(stat), "\n") {
		if value, ok := strings.CutPrefix(row, "anon "); ok {
			bytes, err := strconv.ParseUint(value, 10, 63)
			if err == nil {
				return info, bytes
			}
		}
	}
	return nil, 0
}

// runGoPhase runs one compile or link that holds the host's Go tool lock. The lock
// is the cross-process reservation: the kernel drops it when the last holder of the
// descriptor exits, however it dies. With a demand, the tool starts only once the
// demand fits the headroom. The tool runs as a child so that its end and its peak
// memory are seen. Without a writable log and without a demand it is exec'd as before.
func runGoPhase(args []string, lock int, demand uint64, logPath string, reading func() (capacitySnapshot, error), poll time.Duration) error {
	if demand > 0 {
		gate, request := new(phaseGate), phaseLease{ID: strconv.Itoa(os.Getpid()), Done: make(chan struct{}), Demand: demand}
		for {
			// A refusal and an unknown reading both wait: neither admits.
			ok, _ := gate.Try(capacityCompiler, request, time.Now, time.Second, func() (phaseSample, error) {
				s, err := reading()
				return phaseSample{capacitySnapshot: s, Sparse: true}, err
			})
			if ok {
				break
			}
			time.Sleep(poll)
		}
	}
	var log *os.File
	if logPath != "" {
		log, _ = os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	}
	if log == nil {
		return syscall.Exec(args[0], args, os.Environ())
	}
	defer log.Close()
	record := goPhaseRecord{ID: fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano()), Tool: filepath.Base(args[0])}
	if s, err := reading(); err == nil {
		record.Free = &s.Free
	}
	write := func() {
		if b, err := json.Marshal(record); err == nil {
			_, _ = log.Write(append(b, '\n'))
		}
	}
	write()

	// Pdeathsig follows the starting thread: the tool dies with this wrapper.
	runtime.LockOSThread()
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	lockFile := os.NewFile(uintptr(lock), "go-tool.lock")
	defer runtime.KeepAlive(lockFile) // no finalizer may close the descriptor early
	child, err := os.StartProcess(args[0], args, &os.ProcAttr{
		// The tool holds the lock too, as it did when the wrapper exec'd it.
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr, lockFile},
		Sys:   &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL},
	})
	if err != nil {
		return err
	}
	errtrack.Go("executor.go-tool-signals", func() {
		for sig := range signals {
			_ = child.Signal(sig)
		}
	})
	state, err := child.Wait()
	if err != nil {
		return err
	}
	status := state.Sys().(syscall.WaitStatus)
	record.Free, record.End = nil, "ok"
	if usage, ok := state.SysUsage().(*syscall.Rusage); ok {
		record.Peak = uint64(usage.Maxrss) << 10
	}
	switch {
	case status.Signaled():
		record.End = "signal"
	case status.ExitStatus() != 0:
		record.End = "failed"
	}
	write()
	// The caller must see the tool's own end: cmd/go prints nothing of ours.
	if status.Signaled() {
		signal.Reset(status.Signal())
		_ = syscall.Kill(os.Getpid(), status.Signal())
		time.Sleep(time.Second)
		os.Exit(128 + int(status.Signal()))
	}
	if code := status.ExitStatus(); code != 0 {
		os.Exit(code)
	}
	return nil
}
