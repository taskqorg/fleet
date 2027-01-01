package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/errtrack"
	"fleet/obs"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

// POST /api/hosts/poll (SL5). Decoupled from GLOBAL: heartbeat writes and readiness checks run under "host:"+hostID
// when host state/stores changed, >= 30s elapsed, or an active capture staging report needs its own timestamp. Global
// dispatch/promote/reconcile/problem sweeps run asynchronously
// in the single-flight background dispatcher. Supports ?wait=<duration> (clamped 0..25s) long-polling woken immediately
// via per-host broadcast channels when commands are queued.

const (
	hostHeartbeatFlushMs = 30000
	hostLoadStaleMs      = 2 * 60 * 1000
	maxHostPollWait      = 25 * time.Second
	startAccountRetry    = time.Second
)

type hostLoadObservation struct {
	Load1            *float64                   `json:"load1,omitempty"`
	Cpus             *int64                     `json:"cpus,omitempty"`
	MemFree          *float64                   `json:"memFree,omitempty"`
	MemTotal         *float64                   `json:"memTotal,omitempty"`
	MemSampleAt      int64                      `json:"memSampleAt,omitempty"`
	MemPressureAt    int64                      `json:"memPressureAt,omitempty"`
	MemTimeUncertain bool                       `json:"memTimeUncertain,omitempty"`
	FutureMemPollAt  int64                      `json:"futureMemPollAt,omitempty"`
	MemorySomeAvg10  *float64                   `json:"memorySomeAvg10,omitempty"`
	SwapUsed         *float64                   `json:"swapUsed,omitempty"`
	SwapTotal        *float64                   `json:"swapTotal,omitempty"`
	MemCompressed    *float64                   `json:"memCompressed,omitempty"`
	TmpUsed          *float64                   `json:"tmpUsed,omitempty"`
	TmpTotal         *float64                   `json:"tmpTotal,omitempty"`
	TopCpu           []contract.HostCPUConsumer `json:"topCpu,omitempty"`
	Top              []contract.HostConsumer    `json:"top,omitempty"` // largest first; from a heartbeat span: pid 0
	DiskFree         *float64                   `json:"diskFree,omitempty"`
	DiskTotal        *float64                   `json:"diskTotal,omitempty"`
	DiskSampleAt     int64                      `json:"diskSampleAt,omitempty"`
	UpdatedAt        int64                      `json:"updatedAt,omitempty"`
}

func hostLoadFromContract(l *contract.HostLoad, now int64) *hostLoadObservation {
	if l == nil {
		return nil
	}
	var memAt, pressureAt int64
	if l.MemFree != nil && l.MemTotal != nil {
		memAt = deref64(l.MemSampleAt)
		pressureAt = memAt
		if pressureAt <= 0 {
			pressureAt = now
		}
	}
	return &hostLoadObservation{
		Load1:            l.Load1,
		Cpus:             l.Cpus,
		MemFree:          l.MemFree,
		MemTotal:         l.MemTotal,
		MemSampleAt:      memAt,
		MemPressureAt:    pressureAt,
		MemTimeUncertain: memAt > now,
		MemorySomeAvg10:  l.MemorySomeAvg10,
		SwapUsed:         l.SwapUsed,
		SwapTotal:        l.SwapTotal,
		MemCompressed:    l.MemCompressed,
		TmpUsed:          l.TmpUsed,
		TmpTotal:         l.TmpTotal,
		Top:              l.Top,
		TopCpu:           l.TopCpu,
		DiskFree:         l.DiskFree, DiskTotal: l.DiskTotal, DiskSampleAt: now,
		UpdatedAt: now,
	}
}

// hostOverloaded: the host itself refuses new work now, before any reservation for a run.
func hostOverloaded(hostID string, load *hostLoadObservation, now int64, n admissionNumbers) bool {
	if !usableHostLoad(load, now) {
		return false
	}
	if (load.DiskSampleAt == 0 || now-load.DiskSampleAt < hostLoadStaleMs) && placementDiskRefusal(hostID, load.DiskFree, load.DiskTotal) != "" {
		return true
	}
	hasMemory := load.MemFree != nil && load.MemTotal != nil && *load.MemTotal > 0
	return hasMemory && n.memory(load, 0, 0) != nil || len(n.pressures(load, now)) > 0
}

func (n admissionNumbers) pressures(load *hostLoadObservation, now int64) (out []hostRefusal) {
	if !usableHostLoad(load, now) {
		return nil
	}
	if load.Cpus != nil && *load.Cpus > 0 && load.Load1 != nil && *load.Load1 > n.LoadPerCpu*float64(*load.Cpus) {
		out = append(out, hostRefusal{Check: "load", Text: fmt.Sprintf("one-minute load %.2f exceeds %g × %d CPUs", *load.Load1, n.LoadPerCpu, *load.Cpus),
			Value: load.Load1, Limit: ptr(n.LoadPerCpu * float64(*load.Cpus))})
	}
	if load.placementObservationStale(now) {
		return out
	}
	if v := load.MemorySomeAvg10; v != nil && *v >= n.MemoryPressure && *v <= 100 {
		out = append(out, hostRefusal{Check: "pressure", Text: fmt.Sprintf("memory PSI some avg10 %.2f%%", *v), Value: v, Limit: &n.MemoryPressure})
	}
	return out
}

func usableHostLoad(load *hostLoadObservation, now int64) bool {
	return load != nil && load.UpdatedAt > 0 && load.UpdatedAt <= now && now-load.UpdatedAt < hostLoadStaleMs
}

func (n admissionNumbers) memory(load *hostLoadObservation, assigned, candidate float64) *hostRefusal {
	free, total := *load.MemFree, *load.MemTotal
	floor := max(n.FreeMemoryShare*total, n.FreeMemoryGiB*gib)
	remaining := free - assigned - candidate
	if remaining < floor {
		// Rounded apart, so a shortage of a few megabytes never reads as two equal figures.
		text := fmt.Sprintf("%.1f"+memoryShortWords+"%.1f GB", math.Floor(max(0, free-assigned)/gib*10)/10, math.Ceil((candidate+floor)/gib*10)/10)
		if assigned > 0 {
			text += fmt.Sprintf(" (%.1f GB more is kept for runs that just started)", assigned/gib)
		}
		return &hostRefusal{Check: "memory", Value: &remaining, Limit: &floor, Text: text}
	}
	return nil
}

// gb: bytes as whole gigabytes (GiB), at least one decimal below 10 GB so small hosts do not read 0.
func gb(b float64) string {
	g := b / (1 << 30)
	if g < 10 {
		return strconv.FormatFloat(math.Round(g*10)/10, 'f', -1, 64)
	}
	return strconv.FormatFloat(math.Round(g), 'f', 0, 64)
}

// parseHostTop: the heartbeat's fleet.top attribute ("command:MB,...", a trailing * marks a Fleet process) as
// consumers with pid 0; entries that do not parse are skipped.
func parseHostTop(raw string) []contract.HostConsumer {
	var out []contract.HostConsumer
	for _, e := range strings.Split(raw, ",") {
		e = strings.TrimSpace(e)
		fleet := strings.HasSuffix(e, "*")
		e = strings.TrimSuffix(e, "*")
		i := strings.LastIndexByte(e, ':')
		if i <= 0 {
			continue
		}
		mb, err := strconv.ParseFloat(e[i+1:], 64)
		if err != nil || mb < 0 {
			continue
		}
		c := contract.HostConsumer{Command: e[:i], MemBytes: mb * (1 << 20)}
		if fleet {
			c.Fleet = ptr(true)
		}
		out = append(out, c)
	}
	return out
}

type hostHeartbeat struct {
	lastSeenAt      int64
	activePolls     int
	lastPersistedAt int64
	stateSig        string
	storesSig       string
	outboxSig       string
	load            *hostLoadObservation
	overloaded      bool
	// Poll health (host_poll_health.go): pollClean, no failure is recorded in the database; pollProblem, its
	// needs-you problem is open; pollFailures is the sequence number of its last failed poll (pollFailureSeq, never
	// reused after a cache clear), so a success does not mark clean over a later failure.
	pollClean    bool
	pollProblem  bool
	pollFailures uint64
	pollRecorded *pollRecord // the failure last written, so a repeat within a minute needs no transaction
}

type hostWakeEntry struct {
	mu             sync.Mutex
	ch             chan struct{}
	observationMu  sync.Mutex
	lastStoreProbe string // telemetry deduplication, under mu
}

func (e *hostWakeEntry) current() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch == nil {
		e.ch = make(chan struct{})
	}
	return e.ch
}

func (e *hostWakeEntry) wake() {
	e.mu.Lock()
	if e.ch != nil {
		close(e.ch)
	}
	e.ch = make(chan struct{})
	e.mu.Unlock()
}

func init() {
	hostRouteObserved(contract.RoutePoll, pollObserved, func(q *Request, b *contract.PollRequest) (contract.PollReply, error) {
		return q.app.pollOnce(q, b, nowMs())
	})
	hostRoute(contract.RoutePollStartup, startupPoll)
}

// startupPoll checks the live host record even when authentication was cached. A startup probe
// leaves the command queue, host observations, and ordinary poll errors to the normal poll.
func startupPoll(q *Request, b *contract.StartupPollRequest) (contract.PollReply, error) {
	host := hostOf(q)
	if b.HostId != host {
		return contract.PollReply{}, fail(403, "Host rejected")
	}
	err := q.app.store.Read(q.ctx(), nil, func(rq *Request) error {
		h, err := hostRecordByID(rq, host)
		if err == nil && (h == nil || h.removed()) {
			return fail(410, "host-removed")
		}
		return err
	})
	if err != nil {
		return contract.PollReply{}, err
	}
	return contract.PollReply{Commands: []contract.Command{}, AutoUpdate: ptr(autoUpdateOf(q.host))}, nil
}

func (a *App) hostWakeEntryFor(hostID string) *hostWakeEntry {
	a.ensureRuntime()
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	e := a.hostWake[hostID]
	if e == nil {
		e = &hostWakeEntry{ch: make(chan struct{})}
		a.hostWake[hostID] = e
	}
	return e
}

func (a *App) hostWakeChan(hostID string) <-chan struct{} {
	return a.hostWakeEntryFor(hostID).current()
}

func (a *App) wakeHost(hostID string) {
	if hostID == "" {
		return
	}
	a.hostWakeEntryFor(hostID).wake()
}

func (a *App) wakeAllHosts() {
	a.ensureRuntime()
	a.pollMu.Lock()
	entries := make([]*hostWakeEntry, 0, len(a.hostWake))
	for _, e := range a.hostWake {
		entries = append(entries, e)
	}
	a.pollMu.Unlock()
	for _, e := range entries {
		e.wake()
	}
}

func (a *App) enterHostPoll(hostID string) {
	a.ensureRuntime()
	now := nowMs()
	a.pollMu.Lock()
	hb := a.heartbeatOf(hostID)
	hb.activePolls++
	if now > hb.lastSeenAt {
		hb.lastSeenAt = now
	}
	a.pollMu.Unlock()
}

func (a *App) exitHostPoll(hostID string) {
	a.ensureRuntime()
	now := nowMs()
	a.pollMu.Lock()
	if hb := a.heartbeats[hostID]; hb != nil {
		if hb.activePolls > 0 {
			hb.activePolls--
		}
		if now > hb.lastSeenAt {
			hb.lastSeenAt = now
		}
	}
	a.pollMu.Unlock()
}

func (a *App) heartbeatNeedsFlush(hostID, stateSig, storesSig, outboxSig string, now int64) (flushObs, flushStores, stateChanged bool) {
	a.ensureRuntime()
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	hb := a.heartbeats[hostID]
	if hb == nil || hb.lastPersistedAt == 0 {
		return true, true, true
	}
	if hb.stateSig != stateSig {
		stateChanged = true
		flushObs = true
	}
	if hb.storesSig != storesSig {
		flushStores = true
	}
	if hb.outboxSig != outboxSig {
		flushObs = true
	}
	if now-hb.lastPersistedAt >= hostHeartbeatFlushMs {
		flushObs = true
		flushStores = true
	}
	if !flushObs && now > hb.lastSeenAt {
		hb.lastSeenAt = now
	}
	return flushObs, flushStores, stateChanged
}

func (a *App) commitHostHeartbeat(hostID, stateSig, storesSig, outboxSig string, persistedAt int64) {
	a.ensureRuntime()
	a.pollMu.Lock()
	hb := a.heartbeatOf(hostID)
	hb.lastPersistedAt = persistedAt
	hb.stateSig = stateSig
	hb.storesSig = storesSig
	hb.outboxSig = outboxSig
	if persistedAt > hb.lastSeenAt {
		hb.lastSeenAt = persistedAt
	}
	a.pollMu.Unlock()
}

// pollOutboxSignature detects changes in queued execution evidence without
// treating row ages, retries or the observation counter as state changes.
func pollOutboxSignature(outbox *contract.OutboxSnapshot) string {
	if outbox == nil || outbox.Executions == nil {
		return ""
	}
	type pendingExecution struct {
		ID             string
		TerminalQueued bool
		Close          *contract.ProcessCloseObservation
	}
	pending := make([]pendingExecution, 0, len(outbox.Executions))
	for _, execution := range outbox.Executions {
		if execution.Depth > 0 || execution.TerminalQueued {
			pending = append(pending, pendingExecution{execution.ExecutionId, execution.TerminalQueued, execution.Close})
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })
	return canonical(pending)
}

func (a *App) clearHostCache(hostID string) {
	if hostID == "" {
		return
	}
	a.ensureRuntime()
	a.pollMu.Lock()
	delete(a.heartbeats, hostID)
	e := a.hostWake[hostID]
	a.pollMu.Unlock()
	if e != nil {
		e.wake()
	}
}

func (a *App) effectiveHostSeen(hostID string, dbSeen float64) float64 {
	if a == nil {
		return dbSeen
	}
	a.ensureRuntime()
	a.pollMu.Lock()
	hb := a.heartbeats[hostID]
	var cached float64
	if hb != nil {
		if hb.activePolls > 0 {
			cached = float64(nowMs())
		} else {
			cached = float64(hb.lastSeenAt)
		}
	}
	a.pollMu.Unlock()
	if cached > dbSeen {
		return cached
	}
	return dbSeen
}

func (a *App) recordHostLoad(hostID string, load *hostLoadObservation, onlyIfNewer bool) (changed bool) {
	if a == nil || hostID == "" || load == nil {
		return false
	}
	a.ensureRuntime()
	a.pollMu.Lock()
	hb := a.heartbeatOf(hostID)
	prevKnown := hb.load != nil
	prevOverloaded := hb.overloaded
	cp := *load
	var futureMemPollAt int64
	if prevKnown {
		futureMemPollAt = hb.load.FutureMemPollAt
	}
	if !onlyIfNewer && cp.MemSampleAt > 0 {
		if cp.MemTimeUncertain {
			futureMemPollAt = cp.MemSampleAt
		} else if cp.MemSampleAt == futureMemPollAt {
			cp.MemTimeUncertain = true
		}
	}
	if hb.load != nil {
		previous := hb.load
		previousMemAt := previous.MemPressureAt
		if onlyIfNewer && previous.UpdatedAt >= cp.UpdatedAt {
			if cp.MemSampleAt <= 0 || cp.MemTimeUncertain ||
				previous.UpdatedAt-cp.MemSampleAt >= hostLoadStaleMs ||
				(!previous.MemTimeUncertain && cp.MemSampleAt <= previousMemAt) {
				a.pollMu.Unlock()
				return false
			}
			cp = *previous
			cp.setMemory(load)
		} else if cp.MemPressureAt > 0 && previousMemAt > cp.MemPressureAt && !previous.MemTimeUncertain &&
			cp.UpdatedAt-previousMemAt < hostLoadStaleMs {
			cp.setMemory(previous)
		} else if cp.MemSampleAt == previous.MemSampleAt && previous.MemTimeUncertain {
			cp.MemTimeUncertain = true
		}
		if onlyIfNewer && hb.load.DiskTotal != nil && cp.UpdatedAt-hb.load.DiskSampleAt < hostLoadStaleMs {
			// The post-sweep poll is authoritative for placement. The
			// independent heartbeat may have sampled before the sweep.
			cp.DiskFree, cp.DiskTotal, cp.DiskSampleAt = hb.load.DiskFree, hb.load.DiskTotal, hb.load.DiskSampleAt
		} else if cp.DiskFree == nil && !onlyIfNewer && hb.load.DiskTotal == nil && cp.UpdatedAt-hb.load.UpdatedAt < hostLoadStaleMs {
			cp.DiskFree = hb.load.DiskFree
		}
	}
	cp.FutureMemPollAt = futureMemPollAt
	memoryAdvanced := cp.MemFree != nil && cp.MemTotal != nil && cp.MemSampleAt > 0 &&
		(!prevKnown || cp.MemSampleAt != hb.load.MemSampleAt)
	observationRecovered := hb.load.placementObservationStale(cp.UpdatedAt) && !cp.placementObservationStale(cp.UpdatedAt)
	inForce := placementMemory{numbers: a.admission.Load()}
	overloaded := hostOverloaded(hostID, &cp, cp.UpdatedAt, inForce.admission())
	hb.load = &cp
	hb.overloaded = overloaded
	a.pollMu.Unlock()
	if memoryAdvanced && pipelineEvery <= 0 {
		a.wakeDispatch()
	}
	return observationRecovered || (!prevKnown && overloaded) || (prevKnown && prevOverloaded != overloaded)
}

func (load *hostLoadObservation) setMemory(from *hostLoadObservation) {
	load.MemFree, load.MemTotal = from.MemFree, from.MemTotal
	load.MemSampleAt, load.MemTimeUncertain = from.MemSampleAt, from.MemTimeUncertain
	load.MemPressureAt = from.MemPressureAt
	load.MemorySomeAvg10 = from.MemorySomeAvg10
}

func (a *App) effectiveHostLoad(hostID string, dbLoad *hostLoadObservation) *hostLoadObservation {
	if a == nil {
		return dbLoad
	}
	a.ensureRuntime()
	a.pollMu.Lock()
	var cached *hostLoadObservation
	if hb := a.heartbeats[hostID]; hb != nil && hb.load != nil {
		cp := *hb.load
		cached = &cp
	}
	a.pollMu.Unlock()
	if cached == nil {
		return dbLoad
	}
	if dbLoad == nil || cached.UpdatedAt >= dbLoad.UpdatedAt {
		// The heartbeat's top list is short (command:MB, pid 0); the poll's full entries name pid, user and age.
		if dbLoad != nil && len(dbLoad.Top) > 0 && cached.UpdatedAt-dbLoad.UpdatedAt < hostLoadStaleMs {
			cached.Top = dbLoad.Top
		}
		return cached
	}
	return dbLoad
}

func parsePollWait(r *http.Request) time.Duration {
	if r == nil {
		return 0
	}
	q := r.URL.Query()
	var d time.Duration
	if raw := q.Get("wait"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			d = parsed
		} else if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
			d = time.Duration(ms) * time.Millisecond
		}
	} else if rawMs := q.Get("waitMs"); rawMs != "" {
		if ms, err := strconv.ParseInt(rawMs, 10, 64); err == nil {
			d = time.Duration(ms) * time.Millisecond
		}
	}
	if d <= 0 {
		return 0
	}
	if d > maxHostPollWait {
		return maxHostPollWait
	}
	return d
}

// pollReportOnly: ?report=1 marks the executor's heartbeat poll, whose reply is dropped.
func pollReportOnly(r *http.Request) bool {
	return r != nil && r.URL.Query().Get("report") == "1"
}

// hostProblem: one problem of a host observation.
type hostProblem struct {
	Kind     string  `json:"kind"`
	Route    string  `json:"route"`
	Status   int64   `json:"status"`
	Location *string `json:"location"`
	Detail   string  `json:"detail"`
}

// hostProblems: the problems a host reports (at most 20, texts cut).
func hostProblems(list []contract.EdgeProblem) []hostProblem {
	var out []hostProblem
	cut := func(t string, n int) string {
		if r := []rune(t); len(r) > n {
			return string(r[:n])
		}
		return t
	}
	for _, p := range list {
		if p.Kind != contract.ProblemKindBrowserProductionUnready && (p.Kind != contract.ProblemKindEdgeRedirect || p.Status == 0) {
			continue
		}
		var loc *string
		if p.Location != nil {
			l := cut(*p.Location, 500)
			loc = &l
		}
		out = append(out, hostProblem{Kind: string(p.Kind), Route: cut(p.Route, 200), Status: int64(p.Status), Location: loc, Detail: cut(p.Detail, 500)})
		if len(out) == 20 {
			break
		}
	}
	return out
}

var rolloutStartKinds = []string{"start", "script", "delivery-step", string(contract.CommandKindHostProjectCleanup), string(contract.CommandKindPublishing), string(contract.CommandKindPrepareCheckout)}

func (a *App) pollReadyCommands(ctx context.Context, host string, caps []string, executorVersion string) ([]contract.Command, bool, error) {
	pt := pollTraceFrom(ctx)
	var pipelinePending bool
	var hasPending bool
	var removed bool
	pt.enter(ctx, "commands_read")
	readStart := time.Now()
	var readBegun time.Time
	err := a.store.Read(ctx, nil, func(rq *Request) error {
		readBegun = time.Now()
		if h, err := hostRecordByID(rq, host); err != nil {
			return err
		} else if h != nil && h.removed() {
			removed = true
			return nil
		}
		n, err := rq.db().CommandsPendingCount(rq.ctx(), db.CommandsPendingCountParams{Kinds: pipelineDispatchKinds, HostID: &host})
		if err != nil {
			return err
		}
		hasPending, pipelinePending = n.N > 0, n.Pipeline
		return nil
	})
	if pt != nil {
		readDone := time.Now()
		pt.commandsReadCalled = true
		pt.commandsReadDur += readDone.Sub(readStart)
		if readBegun.IsZero() {
			pt.commandsReadAdmission += readDone.Sub(readStart)
		} else {
			pt.commandsReadAdmission += readBegun.Sub(readStart)
			pt.commandsReadBegun = true
			pt.commandsReadWork += readDone.Sub(readBegun)
		}
	}
	if err != nil {
		return nil, false, err
	}
	if removed {
		return nil, false, fail(410, "host-removed")
	}
	if pt != nil {
		pt.commandsPendingSet = true
		pt.commandsPending = pt.commandsPending || hasPending
	}
	if !hasPending {
		return []contract.Command{}, false, nil
	}
	out := []contract.Command{}
	var batch pollCommandBatch
	var hostDoc hostRecord // none yet: no holder
	locks := []string{"host:" + host}
	if pipelinePending {
		locks = append([]string{GLOBAL, DISPATCH}, locks...)
	}
	writeCtx := ctx
	if pt != nil {
		pt.enter(ctx, "commands_write")
		pt.commandsWriteCalled = true
		pt.commandsWriteGlobalLock = pt.commandsWriteGlobalLock || pipelinePending
		writeCtx = context.WithValue(ctx, storeWriteTimingKey{}, &pt.commandsWriteTiming)
	}
	writeStart := time.Now()
	err = a.store.Write(writeCtx, nil, locks, func(wq *Request) error {
		h, err := hostRecordByID(wq, host)
		if err != nil {
			return err
		}
		if h != nil && h.removed() {
			return fail(410, "host-removed")
		}
		if h != nil {
			hostDoc = *h
		}
		pending, err := wq.db().HostPollPending(wq.ctx(), db.HostPollPendingParams{HostID: host})
		if err != nil {
			return err
		}
		out = []contract.Command{}
		batch = pollCommandBatch{prepared: map[string]pollPreparedEntry{}}
		prepared := batch.prepared
		afterCommit(wq, func() { pollPrepared.keep(host, prepared, time.Now()) })
		incompatible := hostDoc.intermittent() && olderVersion(executorVersion, intermittentExecutorFloor())
		drains := map[string]string{}
		for _, row := range pending {
			cv := pollCommandOf(row, host)
			if cv.Kind == string(contract.CommandKindHostProjectCleanup) && !contract.HasCapability(caps, string(contract.CapabilityHostProjectCleanupV1)) ||
				row.Dehydrate && !contract.HasCapability(caps, string(contract.CapabilityWorktreeDehydrateV1)) {
				continue
			}
			if row.ProjectID != "" {
				state, ok := drains[row.ProjectID]
				if !ok {
					drain, err := loadHostProjectDrain(wq, row.ProjectID, host)
					if err != nil {
						return err
					}
					state, drains[row.ProjectID] = drain.State, drain.State
				}
				if state == "cleaning" && cv.Kind != string(contract.CommandKindHostProjectCleanup) ||
					(state == "removed" || state == "failed") && cv.Kind != string(contract.CommandKindPrepareCheckout) {
					continue
				}
			}
			// A committed handout can still be pending because the reply never reached the executor.
			if incompatible && inList(rolloutStartKinds, cv.Kind) {
				continue
			}
			c := cv.gate()
			// A command waits for an executor that honours it (contract.MissingCapability), also if this host went back a release.
			needs := pollCommandStartNeeds(row)
			if _, missing := contract.MissingCapability(caps, needs); missing && !cv.firstStart() {
				continue
			}
			if cv.Kind == string(contract.CommandKindPrepareCheckout) && !contract.HasCapability(caps, string(contract.CapabilityPrepareCheckoutV1)) {
				continue
			}
			if cv.Kind == string(contract.CommandKindLocalUsage) && !contract.HasCapability(caps, string(contract.CapabilityLocalUsageV1)) {
				continue
			}
			if cv.Kind == string(contract.CommandKindAccountInspect) {
				cmd, err := commandGet(wq, cv.ID)
				if err != nil {
					return err
				}
				payload, _ := jsonAs[contract.AccountInspectPayload](cmd.Payload)
				if deref(payload.Mode) == contract.AccountProvisionLoginMode {
					allowed, err := harnessAllowed(wq, host, "codex")
					if err != nil {
						return err
					}
					if !allowed || !contract.HasCapability(caps, string(contract.CapabilityCodexHomeProvisionV1)) {
						if err := a.refusePollCommand(wq, c, "refused: protected Codex home preparation is unavailable"); err != nil {
							return err
						}
						if !isTrue(cmd.HandedOut) {
							if _, err := executionTransition(wq, cmd.ExecutionID, executionEvent{To: "failed", Problem: ptr("Protected Codex home preparation is unavailable")}); err != nil {
								return err
							}
						}
						continue
					}
				}
			}
			var permit *contract.DesignCapturePermit
			var captureTicket *contract.HeavyCommandTicket
			if cv.Kind == "script" && host == contract.DesignCaptureHost {
				cmd, err := commandGet(wq, cv.ID)
				if err != nil {
					return err
				}
				if capture, ok := captureCommandPayload(cmd); ok {
					locked, err := wq.db().HostPollLockExecution(wq.ctx(), cmd.ExecutionID)
					if err != nil {
						return err
					}
					if !locked {
						continue
					}
					status, err := commandStatus(wq, cmd.ID)
					if err != nil {
						return err
					}
					if status != "pending" {
						continue
					}
					request := capture.DesignCapture.Request
					expired := capturePermitExpired(capture, time.Now())
					if expired {
						if err := stopDesignerCapture(wq, request.Execution, "design-capture-permit-expired"); err != nil {
							return err
						}
						continue
					}
					if !contract.HasCapability(caps, contract.DesignCaptureCapability) {
						continue
					}
					scope, err := designCaptureAuthority(wq, request.Execution, "")
					if err != nil {
						_, outcome := pollCommandRefusal(err)
						var refused *HTTPError
						if outcome != pollStopsCommand && (!errors.As(err, &refused) || refused.Code != 409) {
							return err
						}
					}
					if err != nil || scope != request.DesignCaptureScope {
						if err := stopDesignerCapture(wq, request.Execution, "design-capture-authority-changed"); err != nil {
							return err
						}
						continue
					}
					origin, err := getExecution(wq, request.Execution)
					if err != nil {
						return err
					}
					originHost := capture.DesignCapture.OriginHost
					if originHost == "" || deref(origin.HostID) != originHost {
						if err := stopDesignerCapture(wq, request.Execution, "design-capture-origin-changed"); err != nil {
							return err
						}
						continue
					}
					if err := requireDesignCaptureOrigin(wq, originHost, request.Execution); err != nil {
						var refused *HTTPError
						if !errors.As(err, &refused) || refused.Code != 403 {
							return err
						}
						// A short outage or rolling update may recover before the original permit expires.
						continue
					}
					current, err := loadDesignCaptureInstallation()
					var base *Artifact
					if err == nil {
						base, err = designCaptureBase(wq, current, false)
					}
					producer, runtime := capture.DesignCapture.Producer, capture.DesignCapture.Runtime
					if err != nil || len(capture.Inputs) != 3 || capture.Inputs[0].ArtifactId != base.ID ||
						producer != current.Producer || runtime != current.Runtime || capture.DesignCapture.LaunchSHA256 != current.LaunchSHA256 {
						if err := stopDesignerCapture(wq, request.Execution, "design-capture-installation-changed"); err != nil {
							return err
						}
						continue
					}
					if !isTrue(cmd.HandedOut) {
						ready, err := prepareCaptureAdmission(wq, &cmd, &capture, caps)
						if err != nil {
							return err
						}
						if !ready {
							continue
						}
					}
					captureTicket = capture.HeavyTicket
					if captureTicket != nil && !contract.HasCapability(caps, contract.DesignCaptureAdmissionCapability) {
						continue
					}
					p, err := capturePermit(capture.DesignCapture, capture.PermitExpiresAt)
					if err != nil {
						continue
					}
					permit = &p
				}
			}
			// Each command is prepared under its own savepoint: one command that cannot be handed off is stopped with
			// its reason, and the rest of the poll goes on (2026-11-17: one stored run failed every poll for 2.5 h).
			if err := exec(wq, "SAVEPOINT poll_command"); err != nil {
				return err
			}
			fresh, err := a.pollReadyCommand(wq, hostDoc, cv, &batch, caps, permit != nil, needs)
			if err != nil {
				reason, outcome := pollCommandRefusal(err)
				if outcome == pollFails {
					return err // a deadlock, a lost connection, the request leaving: the whole poll fails and is retried
				}
				// Its writes roll back; its afterCommit/afterRollback hooks (a publish, a pipeline write guard) stay, and are idempotent.
				if err := exec(wq, "ROLLBACK TO SAVEPOINT poll_command"); err != nil {
					return err
				}
				if err := exec(wq, "RELEASE SAVEPOINT poll_command"); err != nil {
					return err
				}
				if outcome == pollRetriesCommand {
					// It stays pending for the next poll. A failure that keeps coming is a bug: one log line and one
					// Bugsink event (its issue reaches Needs you) per command and error class, not one per poll.
					if pollCommandWaits.note(cv.ID, errorClass(err)) {
						log.Printf("host %s command %s waits: %v", host, cv.ID, err)
						cerr, kind := err, cv.Kind
						capture := func() {
							errtrack.Capture(cerr, map[string]string{"route": "POST /api/hosts/poll", "host": host, "command": kind})
						}
						afterCommit(wq, capture)
						afterRollback(wq, capture)
					}
					continue
				}
				pollCommandWaits.forget(cv.ID)
				if err := a.refusePollCommand(wq, c, reason); err != nil {
					return err
				}
				log.Printf("host %s command %s stopped: %s", host, cv.ID, reason)
				if !strings.HasPrefix(reason, "refused:") {
					cerr, kind := err, cv.Kind
					afterCommit(wq, func() { // once, for the attempt that committed the stop
						errtrack.Capture(cerr, map[string]string{"route": "POST /api/hosts/poll", "host": host, "command": kind})
					})
				}
				continue
			}
			if err := exec(wq, "RELEASE SAVEPOINT poll_command"); err != nil {
				return err
			}
			pollCommandWaits.forget(cv.ID) // prepared: no longer waiting on an error
			if fresh != nil {
				if permit != nil {
					fresh = withCapturePermit(fresh, *permit, captureTicket)
				}
				out = append(out, *fresh)
			}
		}
		return nil
	})
	if pt != nil {
		pt.commandsWriteDur += time.Since(writeStart)
	}
	return out, batch.retryAccount, err
}

var stopWithheldKinds = []string{"start", "input", "script", "steer", "delivery-step"}

// pollCommandView: the fields of a pending command the poll's gates read (HostPollPending).
type pollCommandView struct {
	ID          string
	Kind        string
	ExecutionID string
	HostID      string
	Status      string
	HandedOut   *bool
	ProjectID   json.RawMessage // its payload's projectId
}

func (cv pollCommandView) firstStart() bool {
	return cv.Kind == "start" && cv.HandedOut != nil && !*cv.HandedOut
}

func pollCommandOf(row db.HostPollPendingRow, host string) pollCommandView {
	return pollCommandView{ID: row.ID, Kind: row.Kind, ExecutionID: deref(row.ExecutionID), HostID: host, Status: row.Status,
		HandedOut: row.HandedOut, ProjectID: row.PayloadProjectID}
}

// gate: the command record the gates read (agentReady, handoffPipelineCommand, refusePollCommand), without its
// payload: a pipeline handoff that writes the payload reads it itself.
func (cv pollCommandView) gate() pollGateCommand {
	return pollGateCommand{ID: cv.ID, Kind: cv.Kind, ExecutionID: cv.ExecutionID, HostID: cv.HostID, Status: cv.Status}
}

type pollGateCommand struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	ExecutionID string `json:"executionId,omitempty"`
	HostID      string `json:"hostId"`
	Status      string `json:"status"`
}

// pollPreparedEntry: a command as a poll handed it out, at the stored revision it was read at.
type pollPreparedEntry struct {
	revision string
	cmd      contract.Command
	sent     int // poll replies that carried it at this revision
}

type pollCommandBatch struct {
	prepared     map[string]pollPreparedEntry
	retryAccount bool
}

// pollPrepared: per host, the reply of each pending command the last committed poll handed out. A host gets a pending
// command again on every poll until its receipt (its reply may have been lost); a command whose stored row did not
// change since (HostPollCommandRevision) is answered from here, not read and decoded again (a start is ~100 KB: about
// 85 ms a command a poll under -race, 2026-11-21). Each poll replaces its host's entries, so only pending ones stay; a
// host that has not polled for pollPreparedIdle (gone, removed, replaced) loses its entries at another host's poll.
var pollPrepared = &preparedCommands{m: map[string]preparedHost{}}

const pollPreparedIdle = 10 * time.Minute

type preparedCommands struct {
	mu sync.Mutex
	m  map[string]preparedHost
}

type preparedHost struct {
	at      time.Time
	entries map[string]pollPreparedEntry
}

func (p *preparedCommands) get(host, id, revision string) (contract.Command, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.m[host].entries[id]
	return e.cmd, ok && e.revision == revision
}

// keep makes entries host's prepared commands (after the poll that read them committed, at now).
func (p *preparedCommands) keep(host string, entries map[string]pollPreparedEntry, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for h, x := range p.m {
		if now.Sub(x.at) > pollPreparedIdle {
			delete(p.m, h)
		}
	}
	if len(entries) == 0 {
		delete(p.m, host)
		return
	}
	for id, e := range entries {
		if old, ok := p.m[host].entries[id]; ok && old.revision == e.revision {
			e.sent = old.sent
			entries[id] = e
		}
	}
	p.m[host] = preparedHost{now, entries}
}

// pollPromptSends: how often a poll answers at once with the same pending teardown, in case a reply was lost. After that
// it ends no held poll: it goes along with other work, or when the hold is over. Only a teardown can wait like this: a
// draining executor drops a start or a stop without a receipt, and must get it at once after its restart.
const pollPromptSends = 3

// prompt: whether out has a command that a held poll answers at once.
func (p *preparedCommands) prompt(host string, out []contract.Command) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(out, func(c contract.Command) bool {
		return c.Kind() != string(contract.CommandKindTeardown) || p.m[host].entries[c.Id()].sent < pollPromptSends
	})
}

// sent counts the commands of a poll's reply.
func (p *preparedCommands) sent(host string, out []contract.Command) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range out {
		if e, ok := p.m[host].entries[c.Id()]; ok {
			e.sent++
			p.m[host].entries[c.Id()] = e
		}
	}
}

// pollExecutionView: the fields of a command's execution the poll reads.
type pollExecutionView struct {
	PausedBeforeHandoff bool            `json:"pausedBeforeHandoff"`
	BrowserRequired     *bool           `json:"browserRequired"`
	CheckoutPreparation bool            `json:"checkoutPreparation"`
	AutomaticStop       string          `json:"automaticStop"`
	State               string          `json:"state"`
	StopRequested       *bool           `json:"stopRequested"`
	TaskStopRequested   *bool           `json:"taskStopRequested"`
	ProjectID           json.RawMessage `json:"projectId"`
	DirectedBy          json.RawMessage `json:"directedBy"`
}

const handoutPermissionWait = "Waiting for current project and message authority to hand out the command."
const handoutAccountWaitPrefix = "Waiting for the account row lock on account "

type handoutAccountLock struct{ id string }

func (e *handoutAccountLock) Error() string {
	return handoutAccountWaitPrefix + e.id + "."
}

// Skip a writer without discarding the shared lock that fences a successful grant check.
func accountForStartHandout(q *Request, id string) (db.ManagedAccount, error) {
	row, err := q.db().AccountRowForHandout(q.ctx(), id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, err
	}
	row, err = q.db().AccountRowOf(q.ctx(), id)
	if err == nil {
		if row.TombstonedAt == nil {
			return row, &handoutAccountLock{id: id}
		}
		err = pgx.ErrNoRows
	}
	return row, err
}

func setStartHandoutWait(q *Request, cv pollCommandView, reason, detail string) error {
	if !cv.firstStart() {
		return nil
	}
	return q.db().HostPollStartWait(q.ctx(), db.HostPollStartWaitParams{
		ID: cv.ExecutionID, CommandID: cv.ID, Reason: strPtr(reason), Detail: strPtr(detail),
	})
}

// Check authority before first delivery. A committed handout can already be in flight.
func commandHandoutAuthority(q *Request, cv pollCommandView, e agentExecution, kind string) (bool, error) {
	if cv.HandedOut == nil || *cv.HandedOut || kind != "agent_run" ||
		(cv.Kind != "start" && cv.Kind != "steer") {
		return true, nil
	}
	if e.ProjectID == "" && e.SessionID != "" {
		allowed, err := q.db().PrivateSessionHandoutGranted(q.ctx(), e.SessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil || !allowed {
			return allowed, err
		}
	}
	director := firstString(e.TakenFrom, e.DirectedBy)
	if director != "" {
		p, err := resolvePersonLive(q, director)
		if err != nil || !mayWriteProject(p) || e.ProjectID != "" && !mayAccessProjectID(p, e.ProjectID) {
			return false, err
		}
		if cv.Kind == "start" {
			allowed, err := preparedSubscriptionAllowed(q, p, e.ProjectID, e.EffectiveAccount)
			if err != nil || !allowed {
				return allowed, err
			}
		}
	}
	email, boundProject := e.MessageSender, e.MessageSenderProject
	if cv.Kind == "steer" {
		messages, err := queuedMessages(q, db.QueuedMessagesParams{SteerCommandID: &cv.ID})
		if err != nil || len(messages) == 0 {
			return err == nil, err
		}
		m := messages[0]
		email, boundProject = taskMessageAuthor(agentSession{TaskID: e.TaskID}, m), m.SenderProject
	}
	if email == "" {
		if cv.Kind == "steer" {
			scoped, err := issuedTasklessBugsink(q, e)
			return !scoped && err == nil, err
		}
		return true, nil
	}
	if boundProject != "" && boundProject != e.ProjectID {
		return false, nil
	}
	sender, err := taskMessageSender(q, email, boundProject)
	if err != nil {
		return false, err
	}
	return mayDirectIssuedRun(q, sender, e)
}

// The selected subscription is a live grant until the first handout commits.
func preparedSubscriptionAllowed(q *Request, director *Person, project string, effective json.RawMessage) (bool, error) {
	var binding resolvedAccount
	if json.Unmarshal(effective, &binding) != nil || binding.AccountID == "" {
		return true, nil
	}
	row, err := accountForStartHandout(q, binding.AccountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	account, err := accountRecOf(row)
	if err != nil {
		return false, err
	}
	if account.Intake == "paused" {
		return false, nil
	}
	if links, err := activeQuotaLinksWithTrace(q, nil); err != nil {
		return false, err
	} else if root := links.aliases[account.ID]; root != "" && root != account.ID { // the group's pause applies to every login
		if rootRow, err := accountForStartHandout(q, root); err == nil && deref(rootRow.Intake) == "paused" {
			return false, nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
	}
	return account.Holder == binding.Holder &&
		(binding.Loan != "" || account.Holder == director.Email || fullAccess(director) || project != "" && inList(takeProjectsOf(account.Take), project)), nil
}

func pollCommandStartNeeds(row db.HostPollPendingRow) contract.StartNeeds {
	readOnly, _ := jsonBool(row.ReadOnly)
	branch, branchGiven := jsonBool(row.Branch)
	start := row.Kind == "start"
	return contract.StartNeeds{
		CodexNoNativeTools: contract.RunsWithoutCheckout("codex", row.CodexConfig),
		ReadOnly:           start && readOnly, Branchless: branchGiven && !branch && !isNull(row.PayloadProjectID),
		WorkspaceKey: row.WorkspaceKey != "", Attachments: row.HasAttachments, ReviewBundle: row.ReviewBundle,
		RetentionTeardown: row.RetentionTeardown, ReleaseWorkspace: row.ReleaseWorkspace,
		AntigravitySandboxWrite: start && !readOnly && antigravityNeedsSandboxWrite(row.AntigravityConfig),
		VerifyCheckoutOrigin:    start && row.VerifyCheckoutOrigin,
	}
}

// Starts created before the browser flag was recorded still follow the task and
// site-target policy. Lookup errors withhold the command for retry.
func legacyStartNeedsBrowser(q *Request, row db.Execution) (bool, error) {
	s, err := sessionByID(q, deref(row.SessionID))
	if err != nil && !errors.Is(err, errNotFound) {
		return false, err
	}
	if s.SiteTargetID != "" {
		return true, nil
	}
	if reviewSkipsTaskBrowserNeed(s.ReviewChoice, s.Role, s.Access, s.Branch, s.ReviewHead, s.ReviewRecovery != nil) {
		return false, nil
	}
	if deref(row.TaskID) == "" {
		return false, nil
	}
	task, err := taskLoad(q, *row.TaskID)
	if err != nil {
		return false, err
	}
	var sites *contract.AgentSiteAccess
	if projectID := deref(task.ProjectID); projectID != "" {
		settings, err := projectSettingsByID(q, projectID)
		if err != nil {
			return false, err
		}
		sites, _ = jsonAs[*contract.AgentSiteAccess](settings["agentSiteAccess"])
		sites = ambientSiteAccess(projectID, sites)
	}
	return taskBrowserNeed(task, sites), nil
}

// pollReadyCommand returns the stored command after its handout checks, or nil while it is not ready.
func (a *App) pollReadyCommand(wq *Request, hostDoc hostRecord, cv pollCommandView, batch *pollCommandBatch, caps []string, fixedCapture bool, needs contract.StartNeeds) (*contract.Command, error) {
	ok, err := agentReady(wq, cv.Kind, cv.ExecutionID)
	if err != nil || !ok {
		return nil, err
	}
	var automaticDeadline time.Time
	if cv.Kind == "start" {
		if !isTrue(cv.HandedOut) {
			if blocked, err := taskStartBlocked(wq, cv.ExecutionID); err != nil || blocked {
				return nil, err
			}
			// The dispatch pass takes this start back (replaceUnhandedStart).
			if _, err := noticeStartWaits(wq, cv.ExecutionID); taskTurnStopped(err) {
				return nil, nil
			} else if err != nil {
				return nil, err
			}
		}
		allowed, deadline, err := taskAutomaticStartAllowed(wq, cv.ExecutionID)
		if err != nil || !allowed {
			return nil, err
		}
		automaticDeadline = deadline
	}
	if inList(stopWithheldKinds, cv.Kind) || cv.Kind == string(contract.CommandKindPublishing) {
		// This row lock is shared with stop. A committed poll may have
		// reached the executor even when its HTTP response is lost.
		locked, err := wq.db().HostPollLockExecution(wq.ctx(), cv.ExecutionID)
		if err != nil {
			return nil, err
		}
		if !locked {
			// A busy row is retried. A missing row still goes through
			// the poll's permanent 404 refusal and retires its command.
			_, err := getExecution(wq, cv.ExecutionID)
			return nil, err
		}
		// The command as it is under the lock (a stop may have settled it, a writer changed it).
		status, err := commandStatus(wq, cv.ID)
		if err != nil {
			return nil, err
		}
		if status == "" {
			return nil, errNotFound
		}
		rows, err := wq.db().HostPollPending(wq.ctx(), db.HostPollPendingParams{HostID: cv.HostID, ID: &cv.ID})
		if err != nil || len(rows) == 0 {
			return nil, err // no longer pending here
		}
		cv = pollCommandOf(rows[0], cv.HostID)
		needs = pollCommandStartNeeds(rows[0])
	}
	row, err := wq.db().ExecutionByID(wq.ctx(), cv.ExecutionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if cv.Kind == "steer" && executionEnds(string(row.State)) {
		return nil, nil // the run ended while the poll was taking the execution fence
	}
	e, err := executionRawOf(row) // open: the handoff gate may rewrite it
	if err != nil {
		return nil, err
	}
	ev := agentView[pollExecutionView](e)
	if cv.Kind == "start" && !isTrue(cv.HandedOut) && ev.PausedBeforeHandoff {
		return nil, nil // Pause followed by Resume still requires a new placement.
	}
	if capability, missing := contract.MissingCapability(caps, needs); missing {
		return nil, setStartHandoutWait(wq, cv, handoffStall, "The host lacks executor capability "+string(capability)+".")
	}
	if cv.firstStart() {
		// A start no host has taken reads the project as it is now: when the project changed since the run froze it, the
		// start goes back to the queue (start_project.go, T-FLT-1132). The row lock above is stop's, taken for "start".
		run, err := executionGetAs[dispatchExecution](wq, cv.ExecutionID)
		if err != nil {
			return nil, err
		}
		if back, err := takeBackStaleStart(wq, &run); err != nil || back {
			if back {
				wakeDispatchAfter(wq)
			}
			return nil, err
		}
	}
	if cv.Kind == "start" && !browserStartCapable(caps) {
		required := isTrue(ev.BrowserRequired)
		if ev.BrowserRequired == nil {
			required, err = legacyStartNeedsBrowser(wq, row)
			if err != nil {
				return nil, err
			}
		}
		if required {
			return nil, setStartHandoutWait(wq, cv, handoffStall, "The task needs a host with browser and agent-site-access-v1.")
		}
	}
	if isTrue(ev.StopRequested) && (fixedCapture || cv.Kind == "steer" && ev.AutomaticStop == nativeInactivity) {
		return nil, nil
	}
	// A previously handed-out start may already be in flight. Stop it on its
	// owning host, while withholding further delivery of work after the stop.
	if ev.TaskStopRequested != nil && *ev.TaskStopRequested && inList(stopWithheldKinds, cv.Kind) {
		return nil, nil
	}
	// Held-host trust: work that carries project content goes only to a host whose holder may see the project.
	checkoutWork := ev.CheckoutPreparation
	if k := cv.Kind; k == "start" || k == "script" || k == "delivery-step" || k == string(contract.CommandKindPublishing) || checkoutWork {
		project, _ := nonNil(rawAny(ev.ProjectID), rawAny(cv.ProjectID)).(string)
		director, _ := rawAny(ev.DirectedBy).(string)
		allowed, err := holderMayRun(wq, hostDoc.holder(), project, director)
		if err != nil {
			return nil, err
		}
		if !allowed {
			if checkoutWork {
				// A delivered response and a lost response both leave the
				// command pending until a receipt arrives.
				locked, err := wq.db().HostPollLockExecution(wq.ctx(), cv.ExecutionID)
				if err != nil || !locked {
					return nil, err
				}
				status, err := commandStatus(wq, cv.ID)
				if err != nil || status != "pending" {
					return nil, err
				}
				if err := stopPipelineCommand(wq, cv.gate(), checkoutHolderRevoked); err != nil {
					return nil, err
				}
				_, err = executionTransition(wq, cv.ExecutionID, executionEvent{To: "failed", Problem: ptr(checkoutHolderRevoked)})
				return nil, err
			}
			return nil, setStartHandoutWait(wq, cv, handoffStall, "The host holder lacks access to the project.")
		}
	}
	if cv.Kind == "steer" && cv.HandedOut != nil && !*cv.HandedOut && row.BotID != nil {
		messages, err := queuedMessages(wq, db.QueuedMessagesParams{SteerCommandID: &cv.ID})
		if err != nil || len(messages) == 0 {
			return nil, err
		}
		m := messages[0]
		m.Source = recordedBotMessageSource(m.Source, m.TraceActor)
		refusal := botTurnAutomation(wq, *row.BotID, m.TriggerID, m.Source, m.BotWake, m.CreatedAt)
		if errors.Is(refusal, errBotAutomationsPaused) {
			if err := stopPipelineCommand(wq, cv.gate(), refusal.Error()); err != nil {
				return nil, err
			}
			m.State, m.SteerCommandID, m.ExecutionID, m.Error = "queued", "", "", refusal.Error()
			return nil, queuedMessagePut(wq, &m)
		}
		if refusal != nil {
			return nil, refusal
		}
	}
	if cv.Kind == "start" && !isTrue(cv.HandedOut) && row.BotID != nil {
		run := agentView[agentExecution](e)
		refusal := botExecutionAutomation(wq, *row.BotID, run.ID, run.CreatedAt)
		switch {
		case discardBotTurn(refusal):
			if err := stopPipelineCommand(wq, cv.gate(), refusal.Error()); err != nil {
				return nil, err
			}
			run.State, run.StopDetail = "cancelled", refusal.Error()
			wakeDispatchAfter(wq)
			return nil, executionPut(wq, &run)
		case errors.Is(refusal, errBotAutomationsPaused):
			if deref(row.WaitReason) == botPausedWaitReason {
				return nil, nil
			}
			wakeDispatchAfter(wq)
			return nil, wq.db().DispWaitReason(wq.ctx(), db.DispWaitReasonParams{
				ID: run.ID, WaitReason: ptr(botPausedWaitReason), WaitDetail: ptr(refusal.Error()),
			})
		case refusal != nil:
			return nil, refusal
		case deref(row.WaitReason) == botPausedWaitReason:
			busy, err := wq.db().BotTurnPlaced(wq.ctx(), db.BotTurnPlacedParams{SessionID: row.SessionID, ID: row.ID})
			if err != nil || busy {
				return nil, err
			}
			if err := wq.db().DispWaitReason(wq.ctx(), db.DispWaitReasonParams{ID: run.ID, WaitDetail: ptr("")}); err != nil {
				return nil, err
			}
		}
	}
	if cv.HandedOut != nil && !*cv.HandedOut && (cv.Kind == "start" || cv.Kind == "steer") {
		allowed, err := commandHandoutAuthority(wq, cv, agentView[agentExecution](e), string(row.Kind))
		var busy *handoutAccountLock
		if errors.As(err, &busy) {
			batch.retryAccount = true
			if rawText(e["waitDetail"]) != busy.Error() {
				afterCommit(wq, func() { log.Printf("host %s command %s waits: %s", cv.HostID, cv.ID, busy) })
			}
			return nil, setStartHandoutWait(wq, cv, handoffStall, busy.Error())
		}
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, setStartHandoutWait(wq, cv, "permission", handoutPermissionWait)
		}
	}
	if ok, err := handoffPipelineCommand(wq, e, cv.gate()); err != nil || !ok {
		return nil, err
	}
	if !automaticDeadline.IsZero() && !time.Now().Before(automaticDeadline) {
		return nil, nil
	}
	if cv.Kind == string(contract.CommandKindPublishing) {
		c, err := commandGet(wq, cv.ID)
		if err != nil {
			return nil, err
		}
		p, ok := jsonAs[contract.PublishingCommandPayload](c.Payload)
		if !ok {
			return nil, fail(410, "stored publishing command has an invalid payload")
		}
		if (p.Action == "request_merge" && !contract.HasCapability(caps, string(contract.CapabilityPublishingMergeAdmissionV1)) &&
			!projectpublisher.Required(contract.RepoRef{Provider: p.Provider, Host: p.Host, Slug: p.Repo})) ||
			(p.Action == projectpublisher.ClosePR && !contract.HasCapability(caps, string(contract.CapabilityPublishingClosePrV2))) ||
			(p.Action == projectpublisher.ClosePR && isTrue(p.KeepBranch) && !contract.HasCapability(caps, string(contract.CapabilityPublishingClosePrKeepBranchV1))) ||
			(strings.HasPrefix(p.RequestId, publishingHygienePrefix) && !contract.HasCapability(caps, string(contract.CapabilityPublishingHygieneV1))) {
			return nil, nil
		}
		if p.Action == projectpublisher.ClosePR {
			person := wq.peopleSnapshot().person(rawText(ev.DirectedBy))
			allowed, err := mayRetirePublishingBranch(wq, person, p)
			if err != nil {
				return nil, err
			}
			if !allowed {
				return nil, fail(403, "Publishing close operator grant expired")
			}
		}
	}
	clearWait := cv.firstStart() && (deref(row.WaitReason) == handoffStall || rawText(e["waitDetail"]) == handoutPermissionWait)
	if cv.HandedOut != nil && !*cv.HandedOut {
		if clearWait {
			if err := setStartHandoutWait(wq, cv, "", ""); err != nil {
				return nil, err
			}
		}
		if err := wq.db().CommandHandOut(wq.ctx(), cv.ID); err != nil {
			return nil, err
		}
	}
	revision, err := wq.db().HostPollCommandRevision(wq.ctx(), cv.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	cmd, ok := pollPrepared.get(cv.HostID, cv.ID, revision)
	if !ok {
		out, err := commandRawByID(wq, cv.ID)
		if err != nil {
			return nil, err
		}
		if err := startWithRunToken(wq, out); err != nil {
			return nil, err
		}
		delete(out, "handedOut") // coordinator-only delivery fence, keep executor replays byte-identical
		if cmd, err = asT[contract.Command](out); err != nil {
			return nil, fail(410, "command does not match the host protocol: "+err.Error()) // stopped with the reason
		}
	}
	if batch.prepared != nil {
		batch.prepared[cv.ID] = pollPreparedEntry{revision: revision, cmd: cmd}
	}
	if !contract.HasCapability(caps, string(contract.CapabilityAgentSiteAccessV1)) {
		return fenceLegacySiteCommand(wq, cmd, rawText(cv.ProjectID))
	}
	return &cmd, nil
}

// pollCommandRefusal: what a command's failed preparation does. The command's own lasting failure (an authorization
// refusal, a stored row that is gone) stops it with the reason; anything else (a conflict, a race, a busy
// dependency, a database or other error) leaves it pending for the next poll; a serialization failure, a deadlock, a
// lost connection or the request leaving fail the poll as before (and are retried).
func pollCommandRefusal(err error) (string, pollCommandOutcome) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", pollFails
	}
	var he *HTTPError
	if errors.As(err, &he) {
		switch he.Code {
		case 403:
			return "refused: " + he.Msg, pollStopsCommand // an authorization refusal: never handed over, never widened
		case 404, 410:
			return "handoff failed: " + he.Msg, pollStopsCommand // a stored row that is gone, or does not fit contract.Command
		}
		return "", pollRetriesCommand // a conflict, a race or a busy dependency: the next poll tries again
	}
	code := pgCode(err)
	switch {
	// Class 40 (serialization, deadlock), 08 (connection) and 57 (operator intervention, statement timeout) fail the
	// poll for its retry; a lost connection without a code fails the savepoint rollback, and with it the poll.
	case strings.HasPrefix(code, "40") || strings.HasPrefix(code, "08") || strings.HasPrefix(code, "57"):
		return "", pollFails
	}
	// Any other database error may be the coordinator's (a statement or schema bug after a deploy): the command waits,
	// never destroyed for it.
	return "", pollRetriesCommand
}

// commandWaits: the error class each waiting command was last reported with (pollCommandWaits), so a command that keeps
// failing is logged and sent to Bugsink once per class, not once per poll. An entry goes when its command prepares or
// is stopped; the map holds at most commandWaitsCap entries (when full it starts over, which only repeats reports).
type commandWaits struct {
	mu sync.Mutex
	m  map[string]string
}

const commandWaitsCap = 4096

var pollCommandWaits = &commandWaits{m: map[string]string{}}

// note records that command id waits on class; true when that is new (report it).
func (w *commandWaits) note(id, class string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m[id] == class {
		return false
	}
	if _, ok := w.m[id]; !ok && len(w.m) >= commandWaitsCap {
		w.m = map[string]string{}
	}
	w.m[id] = class
	return true
}

func (w *commandWaits) forget(id string) {
	w.mu.Lock()
	delete(w.m, id)
	w.mu.Unlock()
}

// errorClass: a stable class of err (its HTTP status and reason code, or its SQLSTATE), never its text.
func errorClass(err error) string {
	var he *HTTPError
	if errors.As(err, &he) {
		r, _ := he.extraReason()
		return fmt.Sprintf("http_%d:%s", he.Code, r)
	}
	if code := pgCode(err); code != "" {
		return "sqlstate_" + code
	}
	// Digits (ids, times, revisions) do not make a new class; the cap bounds the rest.
	m := []rune(errorDigits.ReplaceAllString(err.Error(), "#"))
	if len(m) > 120 {
		m = m[:120]
	}
	return "go:" + string(m)
}

var errorDigits = regexp.MustCompile(`[0-9]+`)

type pollCommandOutcome int

const (
	pollFails pollCommandOutcome = iota
	pollRetriesCommand
	pollStopsCommand
)

// refusePollCommand settles a command that will never be handed off: it is stopped with its reason. A pipeline's start
// or script whose plan entry is still prepared (the handoff gate is the only way to a host, so no host has seen it)
// also ends its execution, cancelled with the reason, so the step does not wait on a command that cannot come. A
// command that may have reached a host already (a redelivery, any other kind) leaves its execution to its receipts and
// the lost-host sweep.
func (a *App) refusePollCommand(wq *Request, c pollGateCommand, reason string) error {
	if err := stopPipelineCommand(wq, c, reason); err != nil {
		return err
	}
	cmd := agentView[agentCommand](c)
	if !pipelineDispatchKind(cmd.Kind) {
		return nil
	}
	e, err := executionRawMaybe(wq, cmd.ExecutionID)
	if err != nil || e == nil {
		return err
	}
	native := agentView[pipelineRefused](e)
	if native.PipelineRunID == "" || executionEnds(native.State) || native.State == "running" {
		return nil
	}
	run, err := getRun(wq, native.PipelineRunID)
	if pipelineFormatUnsupported(err) || err == nil && run == nil {
		return nil // no run to read: nothing proves the command never went out
	}
	if err != nil {
		return err
	}
	index := pipelineStepIndex(run, native.PipelineStepID)
	if index < 0 {
		return nil
	}
	if d := run.entry(index).Dispatch; d == nil || d.Phase != contract.PipelineDispatchPhasePrepared || deref(d.CommandId) != cmd.ID {
		return nil
	}
	state := "cancelled"
	if strings.HasPrefix(reason, "refused: ") && fleetReviewStep(run, run.def(index)) {
		if err := raiseReviewerProblem(wq, run.project(), run.ID, firstString(run.DeliveryID, run.TaskID), reason); err != nil {
			return err
		}
		state = "failed"
		e["error"] = jsonBytes(pipelineStepError{Code: "reviewer-setup", Message: reason})
	}
	now := nowMs()
	ex := e
	ex["state"], ex["stopDetail"], ex["finishedAt"], ex["updatedAt"] = jsonBytes(state), jsonBytes(reason), jsonBytes(now), jsonBytes(now)
	delete(ex, "waitReason")
	delete(ex, "waitDetail")
	if err := executionPutRaw(wq, ex); err != nil {
		return err
	}
	// The dispatch pass runs the pipeline engine's sweeps: the step sees its native execution end.
	afterCommit(wq, func() {
		a.wakeDispatch()
	})
	return wq.db().HostPollClearWaitReason(wq.ctx(), native.ID)
}

// pipelineRefused: the fields of a refused command's execution refusePollCommand reads.
type pipelineRefused struct {
	ID             string `json:"id"`
	State          string `json:"state"`
	PipelineRunID  string `json:"pipelineRunId"`
	PipelineStepID string `json:"pipelineStepId"`
}

// pollObserved runs one host poll, its body's decoding included, and records its health: a failure the host cannot
// report (it gets no reply to report with) is recorded here, and the next success clears it (host_poll_health.go). The
// host is seen before its body is read: a host whose every poll fails still shows as polling (with pollError).
func pollObserved(q *Request, run func() (any, error)) (any, error) {
	a, host := q.app, hostOf(q)
	pt := pollTraceFrom(q.ctx())
	a.enterHostPoll(host)
	defer a.exitHostPoll(host)
	pt.enter(q.ctx(), "decode")
	out, err := run()
	if err != nil && q.ctx().Err() != nil {
		// The host left (a restart mid long-poll): whatever error that surfaced as, it is not a failure to record.
	} else if err != nil {
		a.notePollFailure(q.ctx(), host, q.host.Holder, err)
	} else {
		pt.enter(q.ctx(), "poll_health")
		a.notePollSuccess(q.ctx(), host)
	}
	return out, err
}

func reportsCaptureStage(b *contract.PollRequest) bool {
	return b.Platform == contract.PlatformLinux && deref(b.Version) != "" &&
		slices.ContainsFunc(b.Capabilities, func(capability string) bool {
			execution, ok := contract.DesignCaptureStageExecution(capability)
			return ok && slices.Contains(b.ActiveExecutions, execution)
		})
}

func updateDrainCause(host string) string { return "problem:host-update-drain:" + host }

func observeUpdateDrainProblem(q *Request, host, detail string) error {
	cause := updateDrainCause(host)
	if detail == "" {
		return problemClose(q, cause)
	}
	return problemRaise(q, "direct", Problem{
		Cause: cause, RefreshText: true,
		Text: "Executor update blocked on " + host + ". " + detail,
		Data: map[string]string{"hostId": host},
	})
}

func observeAntigravitySandboxProblem(q *Request, host string, probe *contract.AntigravitySandboxProbe) error {
	const kind = antigravitySandboxWrite
	cause := antigravitySandboxWriteCause(host)
	if probe.Passed() {
		return problemClose(q, cause)
	}
	if !probe.Failed() {
		return nil
	}
	detail := strings.TrimSpace(deref(probe.Detail))
	if detail == "" {
		detail = "The sandbox probe failed"
	}
	if chars := []rune(detail); len(chars) > 500 {
		detail = string(chars[:500])
	}
	return problemRaise(q, kind, Problem{
		Cause: cause, Rule: kind, RefreshText: true, RefreshData: true,
		Text: host + " cannot complete the Antigravity sandbox write probe. " + detail,
		Data: struct {
			HostID    string           `json:"hostId"`
			CheckedAt int64            `json:"checkedAt"`
			Readiness readinessFinding `json:"readiness"`
		}{
			HostID:    host,
			CheckedAt: probe.CheckedAtMs(),
			Readiness: readinessFinding{
				ID:     cause,
				Title:  "Antigravity sandbox write failed",
				Scope:  host + " · Antigravity",
				Actor:  "Host administrator",
				Remedy: detail,
				Href:   "/hosts/" + host,
				Label:  "Open " + host,
			},
		},
	})
}

func (a *App) observeHostPoll(q *Request, b *contract.PollRequest, now int64) (*string, uint64, error) {
	ctx := q.ctx()
	httpSpan := obs.From(ctx)
	pt := pollTraceFrom(ctx)
	pt.enter(ctx, "observe_prepare")
	host := hostOf(q)
	entry := a.hostWakeEntryFor(host)
	probe := storePollProbe(b)
	reported := false
	if probe == "" || entry.markStoreProbeArrival(probe) {
		for _, report := range b.Stores {
			if storeIDPattern.MatchString(report.Id) {
				recordStoreReport(ctx, host, report, probe, now)
				reported = true
			}
		}
	}
	open := q.obj() // the open parts (stores, update) as the host's plain JSON
	stores := rawAny(open.Stores)
	obs := hostPollObservation{ID: host, Holder: q.host.Holder}
	// The registration is the one authenticated before reading the poll body.
	obs.Registration = &q.host.Registration
	obs.Version, obs.Drain = b.Version, b.Drain
	obs.ExecutorStartedAt = valueOr(b.ExecutorStartedAt)
	obs.AntigravitySandboxProbe = b.AntigravitySandboxProbe
	if b.Readiness != nil {
		obs.Readiness = &b.Readiness
	}
	// The executor sends its proof only while it matches the current CLI, login and sandbox flag, or reports
	// not-measured/unknown while probing. The kept prior probe below is history, not the host's current state.
	obs.AntigravitySandboxProbeCurrent = b.AntigravitySandboxProbe != nil && (b.AntigravitySandboxProbe.CheckedAtMs() > 0 || b.AntigravitySandboxProbe.Measuring() || b.AntigravitySandboxProbe.Unknown())
	siteAccessSupported := contract.HasCapability(b.Capabilities, string(contract.CapabilityAgentSiteAccessV1))
	if siteAccessSupported {
		obs.BrowserTargets = sanitizeBrowserTargets(b.BrowserTargets, b.ActiveExecutions, now)
	}
	if b.Platform.Valid() {
		obs.Platform = string(b.Platform)
	}
	if b.Capabilities != nil {
		obs.Capabilities = &b.Capabilities
	}
	if b.HarnessVersions != nil {
		obs.HarnessVersions = &b.HarnessVersions
	}
	if b.ToolVersions != nil {
		obs.ToolVersions = &b.ToolVersions
	}
	if b.GitConnections != nil {
		obs.GitConnections = &b.GitConnections
	}
	if b.ProjectRoots != nil {
		obs.ProjectRoots = &b.ProjectRoots
	}
	if b.HostPaths != nil {
		obs.HostPaths = &b.HostPaths
	}
	if b.ForgeLogins != nil {
		obs.ForgeLogins = &b.ForgeLogins
	}
	for _, attempt := range b.AttemptObservations {
		if !idOK(attempt.ExecutionId) || !attempt.State.Valid() || (attempt.State == contract.AttemptProbeStateSettled && !idOK(attempt.CommandId)) {
			continue
		}
		if obs.AttemptObservations == nil {
			obs.AttemptObservations = map[string]contract.AttemptObservation{}
		}
		obs.AttemptObservations[attempt.ExecutionId] = attempt
	}
	if b.ActiveExecutions != nil {
		active := slices.Clone(b.ActiveExecutions)
		sort.Strings(active)
		obs.ActiveExecutions = &active
	}
	ps := hostProblems(b.Problems)
	isBrowserProblem := func(p hostProblem) bool { return p.Kind == string(contract.ProblemKindBrowserProductionUnready) }
	browserProblem := slices.ContainsFunc(ps, isBrowserProblem)
	if b.BrowserProductionReady == nil || !*b.BrowserProductionReady || browserProblem {
		granted, err := productionBrowserGranted(q, contract.ProductionBrowserProject)
		switch {
		case err == nil && !granted:
			ps = slices.DeleteFunc(ps, isBrowserProblem)
		case granted && !browserProblem:
			ps = append(ps, hostProblem{Kind: string(contract.ProblemKindBrowserProductionUnready), Detail: "Waiting for a production browser readiness check"})
		}
	}
	if b.Version != nil {
		v := *b.Version
		// N-1 is served without a flag; N-2 and older show version-behind (work still runs), unless the executor has not
		// changed since (release pacing).
		if rel := ownRelease(); versionBehind(v, rel) {
			ps = append(ps, hostProblem{Kind: string(contract.ProblemKindVersionBehind), Detail: "executor " + v + ", coordinator serves " + rel.Previous + " and newer"})
		}
	}
	// Release pacing (update_pacing.go): the target this poll offers, decided once for the observation and the reply.
	offered, offeredRel := healthyRelease()
	pace := paceUpdate(offered, offeredRel, b.Version)
	obs.Pacing = pace.view
	obs.Problems = ps
	if b.Platform == contract.PlatformDarwin {
		obs.UpdateDrainBlocker = b.UpdateDrainBlocker
	}
	upd := rawAny(open.Update)
	if host != "" && host == pds18Host() {
		upd = mergeUpdate(upd) // PDS18: the coordinator side's result from fleet-update joins the executor's
	}
	updResult, hasUpd := decodeUpdate(upd)
	if hasUpd {
		obs.Update = upd
	}

	stateSig := hostStateSignature(obs)
	storesSig := canonical(stores)
	outboxSig := pollOutboxSignature(b.Outbox)
	// Keep the cache check, SQL write and commit callback in order for this
	// host. The transaction releases its host lock before the callback runs.
	pt.enter(q.ctx(), "observe_lock")
	lockStart := time.Now()
	entry.observationMu.Lock()
	if pt != nil {
		pt.observeLockReached = true
		pt.observeLockDur = time.Since(lockStart)
	}
	defer entry.observationMu.Unlock()
	flushObs, flushStores, stateChanged := a.heartbeatNeedsFlush(host, stateSig, storesSig, outboxSig, now)
	if flushStores && !reported && probe != "" {
		recordStoreReport(ctx, host, b.Stores[0], probe, now)
		reported = true
	}
	settlement := "debounced"
	if reported {
		defer func() { httpSpan.Set("fleet.store_settlement", settlement) }()
	}
	loadObs := hostLoadFromContract(b.Load, now)
	if loadObs != nil {
		if a.recordHostLoad(host, loadObs, false) {
			flushObs = true
			stateChanged = true
		}
		obs.Load = a.effectiveHostLoad(host, loadObs)
	}
	// Store changes persist with host observations without triggering global state-change work.
	obs.Stores = stores
	obs.Outbox = b.Outbox
	flushObs = flushObs || flushStores
	// Capture admission uses the persisted report's timestamp. An unchanged
	// capture refresh must not postpone the ordinary host/store heartbeat.
	captureRefresh := !flushObs && reportsCaptureStage(b)
	flushObs = flushObs || captureRefresh

	var flushGen uint64
	if pt != nil {
		pt.observeFlushSet = true
		pt.observeFlush = flushObs || flushStores
		pt.observeFlushStores = flushStores
	}
	if flushObs || flushStores {
		obs.LastSeenAt = now
		writeCtx := ctx
		if pt != nil {
			pt.enter(ctx, "observe_write")
			pt.observeWriteCalled = true
			writeCtx = context.WithValue(ctx, storeWriteTimingKey{}, &pt.observeWriteTiming)
		}
		writeStart := time.Now()
		err := a.store.Write(writeCtx, nil, []string{"host:" + host}, func(wq *Request) error {
			storeUpdated := false
			if flushObs {
				type previousPoll struct {
					Update             json.RawMessage                     `json:"update"`
					PollError          json.RawMessage                     `json:"pollError"`
					BrowserTargets     []contract.BrowserTargetObservation `json:"browserTargets"`
					LastCommandPollAt  int64                               `json:"lastCommandPollAt"`
					LastActivityListAt int64                               `json:"lastActivityListAt"`
					OnlineSince        int64                               `json:"onlineSince"`
					ReadinessSince     int64                               `json:"readinessSince"`
					ExecutorStartedAt  int64                               `json:"executorStartedAt"`

					AppRouteMissingSince int64 `json:"appRouteMissingSince"`

					Version      *string `json:"version"`
					VersionSince int64   `json:"versionSince"`

					UpdateDrainBlocker      *string                           `json:"updateDrainBlocker"`
					AntigravitySandboxProbe *contract.AntigravitySandboxProbe `json:"antigravitySandboxProbe"`
				}
				var prev *previousPoll
				var prevSeenMs int64
				if r, err := wq.db().HostObservationOf(wq.ctx(), host); err == nil {
					if r.LastSeenAt != nil {
						prevSeenMs = r.LastSeenAt.UnixMilli()
					}
					if prevSeenMs > now {
						if flushStores {
							afterCommit(wq, func() { settlement = "superseded" })
						}
						return nil // older polls cannot overwrite a newer observation
					}
					// For equal timestamps, the host lock orders the writes.
					var p previousPoll
					if err := lenientDecode(r.Payload, &p); err != nil {
						return err
					}
					prev = &p
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if flushStores {
					var err error
					storeUpdated, err = storesObserve(wq, host, stores, probe)
					if err != nil {
						return err
					}
				}
				var prevUpdate any
				row := obs
				if prev != nil {
					row.LastCommandPollAt = prev.LastCommandPollAt
					row.LastActivityListAt = prev.LastActivityListAt
				}
				if !pollReportOnly(q.r) {
					row.LastCommandPollAt = now
				}
				if b.ActiveExecutions != nil {
					row.LastActivityListAt = now
				}
				if prev == nil || prev.OnlineSince == 0 || (prevSeenMs > 0 && now-prevSeenMs >= hostStaleMs) {
					row.OnlineSince = now
				} else {
					row.OnlineSince = prev.OnlineSince
				}
				// A short gap still changes OnlineSince. Only a restart or sustained absence expires full readiness.
				row.ReadinessSince = now
				if prev != nil {
					restarted := prev.ExecutorStartedAt > 0 && row.ExecutorStartedAt > 0 &&
						prev.ExecutorStartedAt != row.ExecutorStartedAt
					// During rollout older executors only identify a restart when their version changes.
					if (prev.ExecutorStartedAt == 0 || row.ExecutorStartedAt == 0) && prev.Version != nil && row.Version != nil {
						restarted = *prev.Version != *row.Version
					}
					if !restarted && prevSeenMs > 0 && now-prevSeenMs < defaultHostOfflineRunLimit.Milliseconds() {
						row.ReadinessSince = prev.ReadinessSince
						if row.ReadinessSince == 0 {
							row.ReadinessSince = prev.OnlineSince
						}
					}
				}
				if prev != nil {
					row.VersionSince = prev.VersionSince
					if prev.Version != nil && b.Version != nil && *prev.Version != *b.Version {
						row.VersionSince = now
					}
				}
				// Gaining or losing the route changes the capabilities, so both ends of a gap are written at once.
				if host == projectpublisher.Executor && !(publishingAppExecutorReady(b.Capabilities) && publishingAppLoginAvailable(obs.ForgeLogins)) {
					row.AppRouteMissingSince = now
					if prev != nil && prev.AppRouteMissingSince != 0 {
						row.AppRouteMissingSince = prev.AppRouteMissingSince
					}
				}
				var priorProbe *contract.AntigravitySandboxProbe
				if prev != nil {
					priorProbe = prev.AntigravitySandboxProbe
					if siteAccessSupported {
						row.BrowserTargets = mergeBrowserTargets(prev.BrowserTargets, row.BrowserTargets, b.ActiveExecutions, now)
					}
					prevUpdate = rawAny(prev.Update)
					// A recorded poll failure stays until a successful poll clears it (host_poll_health.go).
					if !isNull(prev.PollError) {
						row.PollError = prev.PollError
					}
				}
				if row.UpdateDrainBlocker != nil && (prev == nil || prev.UpdateDrainBlocker == nil || *prev.UpdateDrainBlocker != *row.UpdateDrainBlocker) {
					if err := observeUpdateDrainProblem(wq, host, *row.UpdateDrainBlocker); err != nil {
						return err
					}
				}
				if siteAccessSupported {
					if err := retainSiteProof(wq, host, row.BrowserTargets); err != nil {
						return err
					}
				}
				probe := row.AntigravitySandboxProbe
				switch {
				case probe == nil:
					row.AntigravitySandboxProbe = priorProbe
				case probe.Measuring() || probe.Unknown():
					if probe.HasLegacyFailure() && !priorProbe.HasLegacyFailure() {
						if err := problemClose(wq, antigravitySandboxWriteCause(host)); err != nil {
							return err
						}
					}
					// Measuring/unknown raises no Problem and does not clear a prior confirmed failure Problem.
					if priorProbe != nil && (priorProbe.Measuring() || priorProbe.Unknown()) && priorProbe.SinceMs() > 0 && (probe.SinceMs() == 0 || priorProbe.SinceMs() < probe.SinceMs()) {
						since := priorProbe.SinceMs()
						cp := *probe
						cp.Since = &since
						row.AntigravitySandboxProbe = &cp
					}
				case probe.CheckedAtMs() <= 0 || (priorProbe != nil && !priorProbe.Measuring() && !priorProbe.Unknown() && probe.CheckedAtMs() <= priorProbe.CheckedAtMs()):
					if priorProbe != nil && !priorProbe.Measuring() && !priorProbe.Unknown() {
						row.AntigravitySandboxProbe = priorProbe
					}
				default:
					if err := observeAntigravitySandboxProblem(wq, host, probe); err != nil {
						return err
					}
				}
				// Look at update question only when the update result changes.
				if hasUpd && js(prevUpdate) != js(upd) {
					if err := updateQuestion(wq, host, q.host.Holder, updResult); err != nil {
						return err
					}
				}
				// The update history (host_updates.go): a row per changed result, compared with the host's newest row, so
				// the first flush after a coordinator start records a host's current result once.
				if hasUpd {
					if err := hostUpdateRecord(wq, host, q.host.Holder, obs.Platform, b.Version, b.HarnessVersions, updResult); err != nil {
						return err
					}
				}
				if err := wq.db().HostObservationPut(wq.ctx(), db.HostObservationPutParams{
					ID:         row.ID,
					Holder:     &row.Holder,
					LastSeenAt: floatMsPtr(float64(row.LastSeenAt)),
					Payload:    jsonBytes(row.hostPollObservationPayload),
				}); err != nil {
					return err
				}
			}
			afterCommit(wq, func() {
				if flushStores {
					settlement = "unchanged"
					if storeUpdated {
						settlement = "committed"
					}
				}
				if !captureRefresh {
					a.commitHostHeartbeat(host, stateSig, storesSig, outboxSig, now)
				}
				if stateChanged {
					flushGen = a.triggerDispatch()
				}
			})
			return nil
		})
		if pt != nil {
			pt.observeWriteDur += time.Since(writeStart)
		}
		if err != nil {
			if flushStores {
				settlement = "failed"
			}
			return nil, 0, err
		}
	}
	return pace.target, flushGen, nil
}

func storePollProbe(b *contract.PollRequest) string {
	if len(b.Stores) != 1 || !storeIDPattern.MatchString(b.Stores[0].Id) {
		return ""
	}
	var trace string
	if json.Unmarshal(b.StoreProbeTrace, &trace) != nil || !obs.ValidTraceID(trace) {
		return ""
	}
	return trace
}

// Record a changed probe before waiting for observation admission, independently of the heartbeat cache.
func (e *hostWakeEntry) markStoreProbeArrival(trace string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	changed := e.lastStoreProbe != trace
	e.lastStoreProbe = trace
	return changed
}

func recordStoreReport(ctx context.Context, host string, report contract.StoreReport, trace string, now int64) {
	_, span := obs.StartAt(ctx, "store.report", obs.KindCheck, time.UnixMilli(now))
	span.Set("fleet.store_key", obs.StoreKey(report.Id))
	span.Set("fleet.store_host", host)
	span.Set("fleet.store_report_reachable", strconv.FormatBool(report.Reachable))
	if trace != "" {
		span.Set("fleet.store_probe_trace", trace)
	}
	span.End(nil)
}

func (a *App) pollOnce(q *Request, b *contract.PollRequest, now int64) (contract.PollReply, error) {
	pt := pollTraceFrom(q.ctx())
	host := hostOf(q)
	var loginPoll int64
	if b.AccountLoginPoll != nil {
		loginPoll = *b.AccountLoginPoll
	}
	target, flushGen, err := a.observeHostPoll(q, b, now)
	if err != nil {
		return contract.PollReply{}, err
	}
	pt.enter(q.ctx(), "diagnosis")
	if err := recordDiagnosis(q, host, b.Diagnosis, time.UnixMilli(now)); err != nil {
		return contract.PollReply{}, err
	}
	ctx := q.ctx()
	wait := parsePollWait(q.r)
	out := []contract.Command{}
	var attemptTargets []contract.AttemptProbeTarget
	if b.ActiveExecutions == nil {
		attemptTargets, err = attemptProbeTargets(q, host, time.UnixMilli(now))
		if err != nil {
			log.Printf("executor %s attempt probe selection failed: %v", host, err)
		}
	}
	var loginCodes []contract.AccountLoginDelivery
	if pollReportOnly(q.r) {
		// Report-only replies carry observation requests. Commands and login codes stay with the command loop.
		reply := contract.PollReply{Commands: out, AttemptProbeTargets: attemptTargets, Target: target, AutoUpdate: ptr(autoUpdateOf(q.host))}
		if pollWantsDiagnosis(q, host) {
			reply.Diagnose = ptr(true)
		}
		return reply, nil
	}
	a.observeLoginPoll(host, loginPoll, b.ActiveAccountLogins)
	if wait == 0 {
		target := flushGen
		if cur := a.currentDispatchReqGen(); cur > target {
			target = cur
		}
		if target > 0 || !a.dispatchLoopStarted.Load() {
			pt.enter(ctx, "dispatch_wait")
			waitStart := time.Now()
			if pt != nil {
				pt.dispatchWaitCalled = true
				pt.dispatchFlushGen = flushGen
				pt.dispatchTargetGen = target
				pt.dispatchDoneBeforeGen = a.currentDispatchDoneGen()
			}
			err := a.waitDispatchCaughtUp(ctx, target)
			if pt != nil {
				pt.dispatchDoneAfterGen = a.currentDispatchDoneGen()
				pt.dispatchWaitDur = time.Since(waitStart)
			}
			if err != nil {
				return contract.PollReply{}, err
			}
		}
		out, _, err = a.pollReadyCommands(ctx, host, b.Capabilities, deref(b.Version))
		if err != nil {
			return contract.PollReply{}, err
		}
	} else {
		deadline := time.NewTimer(wait)
		defer deadline.Stop()
		for {
			wakeCh := a.hostWakeChan(host)
			var retryAccount bool
			out, retryAccount, err = a.pollReadyCommands(ctx, host, b.Capabilities, deref(b.Version))
			if err != nil {
				return contract.PollReply{}, err
			}
			loginCodes = a.takeLoginCodes(host, loginPoll, b.ActiveAccountLogins)
			if pollPrepared.prompt(host, out) || len(loginCodes) > 0 || pollWantsDiagnosis(q, host) {
				break
			}
			pt.enter(ctx, "long_poll_wait")
			waitStart := time.Now()
			var retry <-chan time.Time
			if retryAccount {
				retry = time.After(startAccountRetry)
			}
			select {
			case <-ctx.Done():
				if pt != nil {
					pt.longPollWaitCalled = true
					pt.longPollCycles++
					pt.longPollWaitDur += time.Since(waitStart)
				}
				return contract.PollReply{}, ctx.Err()
			case <-a.stoppedCh():
				if pt != nil {
					pt.longPollWaitCalled = true
					pt.longPollCycles++
					pt.longPollWaitDur += time.Since(waitStart)
				}
				out = []contract.Command{}
				goto replyNow
			case <-deadline.C:
				if pt != nil {
					pt.longPollWaitCalled = true
					pt.longPollCycles++
					pt.longPollWaitDur += time.Since(waitStart)
				}
				out, _, err = a.pollReadyCommands(ctx, host, b.Capabilities, deref(b.Version))
				if err != nil {
					return contract.PollReply{}, err
				}
				goto replyNow
			case <-retry:
			case <-wakeCh:
			}
			if pt != nil {
				pt.longPollWaitCalled = true
				pt.longPollCycles++
				pt.longPollWaitDur += time.Since(waitStart)
			}
		}
	}
replyNow:
	pt.enter(ctx, "reply")
	pollPrepared.sent(host, out)
	if len(loginCodes) == 0 && ctx.Err() == nil {
		loginCodes = a.takeLoginCodes(host, loginPoll, b.ActiveAccountLogins)
	}
	readinessTargets, readinessSynced := a.cachedReadinessTargets(host)
	reply := contract.PollReply{Commands: out, AttemptProbeTargets: attemptTargets, AccountLoginCodes: loginCodes, ReadinessTargets: readinessTargets, Target: target, AutoUpdate: ptr(autoUpdateOf(q.host))}
	if readinessSynced {
		reply.ReadinessTargetsSynced = ptr(true)
	}
	if pollWantsDiagnosis(q, host) {
		reply.Diagnose = ptr(true)
	}
	return reply, nil
}

func (a *App) invalidateEnvCache() {
	if a == nil {
		return
	}
	a.ensureRuntime()
	a.envCacheGen.Add(1)
	a.envMu.Lock()
	a.envCacheOK = false
	a.envCacheData = nil
	a.readinessTargets = nil
	a.envMu.Unlock()
}

func invalidateEnvCacheOnCommit(q *Request) {
	if q == nil || q.app == nil || q.tx == nil {
		return
	}
	afterCommit(q, func() {
		q.app.invalidateEnvCache()
		q.app.wakeDispatch() // a saved project: waiting work is placed again or names its blocker (T-FLT-1132)
	})
}

func (a *App) projectEnvironmentsCached(q *Request) (map[string][]string, error) {
	a.ensureRuntime()
	a.envMu.RLock()
	if a.envCacheOK {
		out := make(map[string][]string, len(a.envCacheData))
		for k, v := range a.envCacheData {
			out[k] = append([]string{}, v...)
		}
		a.envMu.RUnlock()
		return out, nil
	}
	a.envMu.RUnlock()

	gen := a.envCacheGen.Load()
	envs, err := projectEnvironments(q)
	if err != nil {
		return nil, err
	}
	a.envMu.Lock()
	if a.envCacheGen.Load() == gen {
		copyMap := make(map[string][]string, len(envs))
		for k, v := range envs {
			copyMap[k] = append([]string{}, v...)
		}
		a.envCacheData = copyMap
		a.envCacheOK = true
	}
	a.envMu.Unlock()
	return envs, nil
}

// projectEnvironments reads current effective bundles, never shipped seed files.
func projectEnvironments(q *Request) (map[string][]string, error) {
	envs := map[string][]string{}
	ids, err := projectIDs(q)
	if err != nil {
		return nil, err
	}
	for _, p := range ids {
		d, err := projectContext(q, p)
		if err != nil {
			return nil, err
		}
		st, _, err := projectSettings(d)
		if err != nil {
			return nil, err
		}
		hs := []string{}
		for _, x := range agentView[struct {
			Environments []struct {
				HostID json.RawMessage `json:"hostId"`
			} `json:"environments"`
		}](st).Environments {
			id, _ := jsonString(x.HostID)
			hs = append(hs, id)
		}
		envs[p] = hs
	}
	return envs, nil
}

// hostPollObservationPayload holds the payload fields of a host observation (host_observation.payload).
type hostPollObservationPayload struct {
	Registration        *string                                `json:"registration,omitempty"`
	Outbox              *contract.OutboxSnapshot               `json:"outbox,omitempty"`
	BrowserTargets      []contract.BrowserTargetObservation    `json:"browserTargets,omitempty"`
	Platform            string                                 `json:"platform,omitempty"`
	Capabilities        *[]string                              `json:"capabilities,omitempty"`
	HarnessVersions     *[]contract.HarnessVersion             `json:"harnessVersions,omitempty"`
	ToolVersions        *[]contract.ToolVersion                `json:"toolVersions,omitempty"`
	GitConnections      *[]string                              `json:"gitConnections,omitempty"`
	ProjectRoots        *[]string                              `json:"projectRoots,omitempty"`
	HostPaths           *[]string                              `json:"hostPaths,omitempty"`
	ForgeLogins         *[]contract.ForgeLogin                 `json:"forgeLogins,omitempty"`
	AttemptObservations map[string]contract.AttemptObservation `json:"attemptObservations,omitempty"`
	LastCommandPollAt   int64                                  `json:"lastCommandPollAt,omitempty"`
	LastActivityListAt  int64                                  `json:"lastActivityListAt,omitempty"`
	ActiveExecutions    *[]string                              `json:"activeExecutions,omitempty"`
	Version             *string                                `json:"version,omitempty"`
	Problems            []hostProblem                          `json:"problems,omitempty"`
	Update              any                                    `json:"update,omitempty"`
	Stores              any                                    `json:"stores"`
	Load                *hostLoadObservation                   `json:"load,omitempty"`
	OnlineSince         int64                                  `json:"onlineSince,omitempty"`
	ReadinessSince      int64                                  `json:"readinessSince,omitempty"`
	ExecutorStartedAt   int64                                  `json:"executorStartedAt,omitempty"`
	// VersionSince: when the host first reported its present version after another one, 0 while no change was seen.
	VersionSince int64 `json:"versionSince,omitempty"`
	// AppRouteMissingSince: since when every report of the App publisher has lacked its route (publisher host only).
	AppRouteMissingSince int64                      `json:"appRouteMissingSince,omitempty"`
	Drain                *contract.DrainReport      `json:"drain,omitempty"`
	Pacing               *contract.HostUpdatePacing `json:"pacing,omitempty"`
	PollError            json.RawMessage            `json:"pollError,omitempty"`

	UpdateDrainBlocker      *string                           `json:"updateDrainBlocker,omitempty"`
	AntigravitySandboxProbe *contract.AntigravitySandboxProbe `json:"antigravitySandboxProbe,omitempty"`
	// AntigravitySandboxProbeCurrent: the host's last poll carried the probe.
	AntigravitySandboxProbeCurrent bool                           `json:"antigravitySandboxProbeCurrent,omitempty"`
	Readiness                      *[]contract.HostReadinessEntry `json:"readiness,omitempty"`
}

// hostStateSignature: what makes a report a new state of the host. The time a readiness check last ran is left out: a
// check that only ran again is written with the next heartbeat and wakes no dispatch.
func hostStateSignature(obs hostPollObservation) string {
	if obs.Readiness != nil {
		entries := slices.Clone(*obs.Readiness)
		for i := range entries {
			entries[i].CheckedAt = nil
		}
		obs.Readiness = &entries
	}
	return canonical(obs)
}

// hostPollObservation: what a poll observes of its host (the host-observation record): its platform, capabilities,
// versions, problems, update and stores; a recorded poll failure stays on it.
type hostPollObservation struct {
	ID         string `json:"id"`
	Holder     string `json:"holder"`
	LastSeenAt int64  `json:"lastSeenAt,omitempty"`
	hostPollObservationPayload
}

// pollOpen: the open parts of a poll body (stores, update) as the host's plain JSON.
type pollOpen struct {
	Stores json.RawMessage `json:"stores"`
	Update json.RawMessage `json:"update"`
}

func (q *Request) obj() pollOpen {
	var b pollOpen
	if q.body != nil {
		decode(q.body, &b)
	}
	return b
}
