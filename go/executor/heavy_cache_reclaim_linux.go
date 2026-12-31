package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/errtrack"
	"golang.org/x/sys/unix"
)

const (
	reclaimCgroupRoot = "/sys/fs/cgroup"
	reclaimPortion    = 1 << 30
	reclaimInterval   = 10 * time.Second
)

func (e *executor) heavyCacheReclaim(journal string) func(context.Context, heavyMemoryRefusal) {
	if captureExecutorPlatform() != "linux" || journal == "" {
		return nil
	}
	var active sync.Mutex
	var next time.Time
	var minimumClean uint64
	stopped := false
	return func(ctx context.Context, refusal heavyMemoryRefusal) {
		if !active.TryLock() {
			return
		}
		if stopped || ctx.Err() != nil || time.Now().Before(next) || !time.Now().Before(refusal.freshUntil) {
			active.Unlock()
			return
		}
		errtrack.Go("heavy-command.cache-reclaim", func() {
			defer active.Unlock()
			result := reclaimExecutorCache(ctx, e.workerSlicePath, journal+".reclaim.lock", refusal, minimumClean)
			next = time.Now().Add(reclaimInterval)
			stopped = result.stop
			if result.requested > 0 {
				minimumClean = result.minimumClean
			}
			fmt.Fprintf(os.Stderr, "heavy command cache reclaim: request=%q generation=%d round=%d outcome=%s errno=%d requestedBytes=%d leafCurrentBefore=%s leafCurrentAfter=%s\n",
				refusal.ticket.ID, refusal.ticket.Generation, refusal.ticket.Round, result.outcome, result.errno, result.requested,
				reclaimReading(result.before), reclaimReading(result.after))
		})
	}
}

type cacheReclaimResult struct {
	outcome       string
	errno         syscall.Errno
	requested     uint64
	before, after *uint64
	minimumClean  uint64
	stop          bool
}

func reclaimReading(v *uint64) string {
	if v == nil {
		return "unknown"
	}
	return strconv.FormatUint(*v, 10)
}

func strictCgroupAncestor(ancestor, group string) bool {
	return filepath.Clean(ancestor) == ancestor && strings.HasPrefix(ancestor, reclaimCgroupRoot+"/") &&
		strings.HasPrefix(group, ancestor+"/")
}

func executorServiceCgroup() string {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if ok && filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Base(path) == "fleet-executor.service" {
			return reclaimCgroupRoot + path
		}
	}
	return ""
}

func reclaimExecutorCache(ctx context.Context, slice, lockPath string, refusal heavyMemoryRefusal, minimumClean uint64) cacheReclaimResult {
	skip := func(reason string) cacheReclaimResult { return cacheReclaimResult{outcome: reason} }
	stop := func(reason string) cacheReclaimResult { return cacheReclaimResult{outcome: reason, stop: true} }
	leaf := executorServiceCgroup()
	if leaf == "" {
		return stop("own-service-unconfirmed")
	}
	if !strictCgroupAncestor(refusal.boundary, leaf) || !strictCgroupAncestor(refusal.boundary, slice) {
		return skip("boundary-not-shared")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(leaf, &fs); err != nil || fs.Type != unix.CGROUP2_SUPER_MAGIC {
		return stop("cgroup-v2-unavailable")
	}
	group, err := os.OpenRoot(leaf)
	if err != nil {
		return stop("own-service-unavailable")
	}
	defer group.Close()
	if !verifiedReclaimLeaf(group) {
		return stop("own-leaf-unconfirmed")
	}
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return stop("host-lock-unavailable")
	}
	defer lock.Close()
	if info, err := lock.Stat(); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || owner(info) != os.Geteuid() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return stop("host-lock-unverified")
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return skip("host-reclaim-active")
		}
		return stop("host-lock-unavailable")
	}
	info, err := lock.Stat()
	if err != nil {
		return stop("host-lock-unavailable")
	}
	if info.Size() != 0 && time.Since(info.ModTime()) < reclaimInterval {
		return skip("host-reclaim-cooldown")
	}
	free, _, ok := physicalMemory()
	if !ok || free < 0 {
		return skip("host-memory-unavailable")
	}
	reading, err := observeCapacity(reclaimCgroupRoot, slice, uint64(free), time.Now())
	if err != nil || reading.LimitPath != refusal.boundary {
		return skip("boundary-changed")
	}
	deficit := refusal.deficit
	if reading.Free > refusal.free {
		deficit -= min(deficit, reading.Free-refusal.free)
	}
	inactive, clean, ok := readInactiveCache(group)
	if !ok {
		return stop("cache-counters-unavailable")
	}
	if clean < minimumClean {
		return skip("no-effect-cache-unchanged")
	}
	page := uint64(os.Getpagesize())
	amount := min(deficit, clean, reclaimPortion) / page * page
	if amount == 0 {
		return skip("no-clean-cache-or-deficit")
	}
	result := writeExecutorReclaim(ctx, group, lock, refusal.freshUntil, amount)
	if !result.stop && result.after != nil && *result.after >= *result.before {
		remaining, _, known := readInactiveCache(group)
		switch {
		case !known:
			result.outcome += "-effect-unknown"
			result.stop = true
		case remaining < inactive:
			result.outcome += "-cache-decreased-charge-unchanged"
		default:
			result.outcome += "-no-observed-effect"
			// A fresh refusal can rearm only after at least another portion of clean cache appears.
			result.minimumClean = clean + min(amount, ^uint64(0)-clean)
		}
	}
	return result
}

func verifiedReclaimLeaf(group *os.Root) bool {
	pids, err := group.ReadFile("cgroup.procs")
	if err != nil || !strings.Contains("\n"+string(pids), "\n"+strconv.Itoa(os.Getpid())+"\n") {
		return false
	}
	stat, err := group.ReadFile("cgroup.stat")
	values := memoryValues{}
	readMemoryValues(values, string(stat), []string{"nr_descendants"})
	descendants, ok := values["nr_descendants"]
	return err == nil && ok && descendants == 0
}

func readInactiveCache(group *os.Root) (inactive, clean uint64, ok bool) {
	raw, err := group.ReadFile("memory.stat")
	if err != nil {
		return 0, 0, false
	}
	return reclaimCleanInactive(string(raw))
}

func reclaimCleanInactive(stat string) (inactive, clean uint64, ok bool) {
	keys := []string{"inactive_file", "file_dirty", "file_writeback", "shmem"}
	values := memoryValues{}
	readMemoryValues(values, stat, keys)
	inactive = values["inactive_file"]
	clean = inactive
	for _, key := range keys[1:] {
		clean -= min(clean, values[key])
	}
	return inactive, clean, len(values) == len(keys)
}

func writeExecutorReclaim(ctx context.Context, group *os.Root, lock *os.File, until time.Time, amount uint64) cacheReclaimResult {
	current := func() (*uint64, error) {
		raw, err := group.ReadFile("memory.current")
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 63)
		return &n, err
	}
	before, err := current()
	if err != nil {
		return cacheReclaimResult{outcome: "leaf-charge-unavailable", stop: true}
	}
	control, err := group.OpenFile("memory.reclaim", os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		result := cacheReclaimResult{outcome: reclaimControlError(err), stop: true}
		errors.As(err, &result.errno)
		return result
	}
	defer control.Close()
	if ctx.Err() != nil || !time.Now().Before(until) || !verifiedReclaimLeaf(group) {
		return cacheReclaimResult{outcome: "refusal-or-leaf-no-longer-current"}
	}
	// Updating the separate lock file timestamps the attempt for the whole host.
	if _, err := lock.WriteAt([]byte{1}, 0); err != nil {
		return cacheReclaimResult{outcome: "host-lock-unavailable", stop: true}
	}
	payload := fmt.Sprintf("%d swappiness=0", amount)
	// A pollable kernfs descriptor can make os.File.Write retry EAGAIN.
	// Both EAGAIN and EINTR can arrive after reclaim has already made progress.
	n, err := unix.Write(int(control.Fd()), []byte(payload))
	result := cacheReclaimResult{outcome: "reclaimed", requested: amount, before: before}
	errors.As(err, &result.errno)
	after, readErr := current()
	if readErr == nil {
		result.after = after
	}
	switch {
	case errors.Is(err, unix.EAGAIN):
		result.outcome = "partial"
	case errors.Is(err, unix.EINTR):
		result.outcome = "interrupted"
	case err != nil:
		result.outcome, result.stop = reclaimControlError(err), true
		return result
	case n != len(payload):
		result.outcome, result.stop = "control-short-write", true
		return result
	}
	if readErr != nil {
		result.outcome += "-effect-unknown"
		result.stop = true
	}
	return result
}

func reclaimControlError(err error) string {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.EROFS):
		return "control-denied"
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
		return "control-unavailable"
	default:
		return "control-error"
	}
}
