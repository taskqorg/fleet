package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type capacityPhase string

const (
	capacityCompiler capacityPhase = "compiler"
	capacityBrowser  capacityPhase = "browser"
	capacityTests    capacityPhase = "tests"
	capacityLight    capacityPhase = "light"
)

// capacitySnapshot records headroom after all existing charges, at the narrowest
// ancestor. Current is inclusive, so do not sum child and parent usage.
type capacitySnapshot struct {
	At        time.Time
	Free      uint64
	LimitedBy string
}

func readPhaseBytes(dir, key string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		return 0, err
	}
	raw := strings.TrimSpace(string(data))
	if key != "memory.current" && raw == "max" {
		return ^uint64(0), nil
	}
	return strconv.ParseUint(raw, 10, 63)
}

// observeCapacity reads the executor-verified work slice and its ancestors. The
// caller supplies the host's available memory.
func observeCapacity(root, slice string, hostFree uint64, at time.Time) (capacitySnapshot, error) {
	root, slice = filepath.Clean(root), filepath.Clean(slice)
	if !filepath.IsAbs(root) || root == "/" || !strings.HasPrefix(slice, root+"/") || filepath.Base(slice) != workerSlice {
		return capacitySnapshot{}, errors.New("unknown Fleet work slice")
	}
	s := capacitySnapshot{At: at, Free: hostFree, LimitedBy: "host"}
	for dir := slice; dir != root; dir = filepath.Dir(dir) {
		limit := ^uint64(0)
		for _, key := range []string{"memory.high", "memory.max"} {
			v, err := readPhaseBytes(dir, key)
			if err != nil {
				return capacitySnapshot{}, err
			}
			limit = min(limit, v)
		}
		if limit == ^uint64(0) {
			continue
		}
		charged, err := readPhaseBytes(dir, "memory.current")
		if err != nil {
			return capacitySnapshot{}, err
		}
		if free := limit - min(charged, limit); free < s.Free {
			s.Free, s.LimitedBy = free, filepath.Base(dir)
		}
	}
	return s, nil
}

// inactiveFile is the page cache of a cgroup that the kernel takes back first, in bytes.
func inactiveFile(dir string) (uint64, bool) {
	stat, _ := os.ReadFile(filepath.Join(dir, "memory.stat"))
	for row := range strings.SplitSeq(string(stat), "\n") {
		if v, ok := strings.CutPrefix(row, "inactive_file "); ok {
			n, err := strconv.ParseUint(v, 10, 63)
			return n, err == nil
		}
	}
	return 0, false
}

// cgroupHeadroom is what a cgroup can still take below its limit. Its inactive page cache counts as free: at the limit
// the kernel drops it before it kills. MemAvailable counts the host's cache the same way.
func cgroupHeadroom(dir string, limit float64) (float64, bool) {
	charged, err := readPhaseBytes(dir, "memory.current")
	if err != nil {
		return 0, false
	}
	cache, _ := inactiveFile(dir)
	return max(0, limit-float64(charged-min(cache, charged))), true
}

// workBudgetLine is the shadow reading at a scoped worker launch
// (docs/contracts/execution-and-dispatch.md, shared phase admission). It reserves
// and delays nothing. The slice's inactive file cache is reported beside the
// headroom, which counts it as used.
func workBudgetLine(root, slice, execution string, hostFree float64, hostOK bool) string {
	line := "shadow work budget: execution=" + execution
	if !hostOK || hostFree < 0 {
		return line + " unknown: host memory unavailable"
	}
	s, err := observeCapacity(root, slice, uint64(hostFree), time.Now())
	if err != nil {
		return line + " unknown: " + err.Error()
	}
	inactive := "unknown"
	if n, ok := inactiveFile(slice); ok {
		inactive = strconv.FormatUint(n, 10)
	}
	return fmt.Sprintf("%s freeBytes=%d limitedBy=%s sliceInactiveFileBytes=%s", line, s.Free, s.LimitedBy, inactive)
}

// phaseLease is bound to a single phase generation. Done must close on confirmed
// exit, cancellation before dispatch or a proven non-start, never on timeout
// alone.
type phaseLease struct {
	ID     string
	Done   <-chan struct{}
	Demand uint64
}

// phaseGate admits heavy phases against one work slice. Its one caller is the Go
// compile and link wrapper (runGoPhase); no production path gives it a demand, so
// nothing waits for memory there.
type phaseGate struct {
	mu   sync.Mutex
	live map[string]phaseLease
}

type phaseSample struct {
	capacitySnapshot
	// Charged is a lower bound on the bytes each live phase is already charged in
	// this same sample. A phase without its own meter is absent.
	Charged map[string]uint64
	// Sparse history allows one heavy phase when a fresh upper bound
	// on its demand fits. No reliable limit or current reading gives no fit.
	Sparse bool
}

// Try reads capacity inside the admission fence. A refusal reserves nothing.
// The caller retries after a release or a fresh observation, never by starting
// another Fleet execution. Keep separate gates for separate work slices.
func (g *phaseGate) Try(phase capacityPhase, request phaseLease, now func() time.Time, maxAge time.Duration, observe func() (phaseSample, error)) (bool, error) {
	if phase == capacityLight {
		return true, nil
	}
	if phase != capacityCompiler && phase != capacityBrowser && phase != capacityTests {
		return false, errors.New("unknown phase")
	}
	if request.ID == "" || request.Done == nil || request.Demand == 0 {
		return false, errors.New("missing phase identity, lifetime or memory requirement")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, l := range g.live {
		select {
		case <-l.Done:
			delete(g.live, id)
		default:
		}
	}
	if _, ok := g.live[request.ID]; ok {
		return false, errors.New("duplicate active phase")
	}
	s, err := observe()
	if err != nil {
		return false, err
	}
	if age := now().Sub(s.At); maxAge <= 0 || s.At.IsZero() || age < 0 || age > maxAge {
		return false, errors.New("work slice memory observation not fresh")
	}
	select {
	case <-request.Done:
		return false, errors.New("phase ended before admission")
	default:
	}
	if s.Sparse && len(g.live) > 0 {
		return false, nil
	}
	remaining := s.Free
	for id, l := range g.live {
		// Only the uncharged part of each reservation competes with memory.current.
		pending := l.Demand - min(l.Demand, s.Charged[id])
		remaining -= min(remaining, pending)
	}
	if request.Demand > remaining {
		if len(g.live) == 0 {
			return false, fmt.Errorf("%s available %d bytes, need %d", s.LimitedBy, remaining, request.Demand)
		}
		return false, nil
	}
	if g.live == nil {
		g.live = make(map[string]phaseLease)
	}
	g.live[request.ID] = request
	return true, nil
}

// goPhaseRecord is one line of a run's Go phase log. The wrapper writes one before
// the tool starts and one after it ends; a phase with no second line died with its
// wrapper.
type goPhaseRecord struct {
	ID   string  `json:"id"`
	Tool string  `json:"tool"`
	Free *uint64 `json:"freeBytes,omitempty"` // headroom at start; absent is unknown
	End  string  `json:"end,omitempty"`       // "ok", "failed" or "signal"
	Peak uint64  `json:"peakBytes,omitempty"` // the tool's peak resident memory
}

// goPhaseLog is the run's phase log in its TMPDIR, "" outside a run.
func goPhaseLog() string {
	root, execution := os.Getenv(runOwnerKey), os.Getenv(runMarkerKey)
	if root == "" || execution == "" {
		return ""
	}
	return filepath.Join(runTempDir(root, execution), "go-phases.jsonl")
}

// goPhaseSummary is the run's line for the executor log, "" when it has no phase.
// The run writes the file, so only counts and numbers leave it. A phase "would
// refuse" when its peak was over the headroom at its start.
func goPhaseSummary(execution, path string) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	var compiles, links, compilePeak, linkPeak, refused, unknown, failed, signalled uint64
	open := map[string]*uint64{}
	// ponytail: the first 8 MiB, some 30000 phases; stream further if a run ever logs more.
	lines := bufio.NewScanner(io.LimitReader(f, 8<<20))
	for lines.Scan() {
		var r goPhaseRecord
		if json.Unmarshal(lines.Bytes(), &r) != nil || r.Tool != "compile" && r.Tool != "link" {
			continue
		}
		if r.End == "" {
			open[r.ID] = r.Free
			continue
		}
		free, ok := open[r.ID]
		if !ok {
			continue
		}
		delete(open, r.ID)
		if r.Tool == "compile" {
			compiles, compilePeak = compiles+1, max(compilePeak, r.Peak)
		} else {
			links, linkPeak = links+1, max(linkPeak, r.Peak)
		}
		switch {
		case free == nil:
			unknown++
		case r.Peak > *free:
			refused++
		}
		switch r.End {
		case "failed":
			failed++
		case "signal":
			signalled++
		}
	}
	if compiles+links+uint64(len(open)) == 0 {
		return ""
	}
	return fmt.Sprintf("shadow go phases: execution=%s compile=%d compilePeakBytes=%d link=%d linkPeakBytes=%d wouldRefuse=%d unknownHeadroom=%d failed=%d signalled=%d unfinished=%d",
		execution, compiles, compilePeak, links, linkPeak, refused, unknown, failed, signalled, len(open))
}

// The run's cleanup usually happens in its own worker process, whose stderr is a
// file in the worker directory that nothing forwards. The cleanup leaves the line
// in that directory, and the executor logs it when it removes the directory.
const goPhaseSummaryName = "go-phases.summary"

func keepGoPhaseSummary(workerDir, execution, log string) {
	if line := goPhaseSummary(execution, log); line != "" {
		// A run without a worker directory (a review run) keeps none.
		_ = os.WriteFile(filepath.Join(workerDir, goPhaseSummaryName), []byte(line+"\n"), 0o600)
	}
}

func logGoPhaseSummary(workerDir, execution string) {
	b, err := os.ReadFile(filepath.Join(workerDir, goPhaseSummaryName))
	line, _, _ := strings.Cut(string(b), "\n")
	if err == nil && strings.HasPrefix(line, "shadow go phases: execution="+execution+" ") {
		fmt.Fprintln(os.Stderr, line)
	}
}
