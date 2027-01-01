package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/harnessrelease"
	"fleet/obs"
	"fleet/updatedrain"
)

var shutdown atomic.Bool

type executor struct {
	heavyJournalPath string // host-owned admission journal, read once at startup

	updateDrain   updatedrain.Gate
	stopCtx       context.Context
	db            *sql.DB
	sweeping      atomic.Bool
	snapshot      hostSnapshot // host facts for the poll, refreshed off it
	platform      string       // platform(), read once at startup
	obsDB         *sql.DB      // the host report's own journal reader: a WAL read never waits behind e.db's transaction
	cleanupDB     *sql.DB      // historical sweep reads share neither the writer nor the report's connections
	attemptProbe  attemptProbe
	lastSendMs    atomic.Int64 // last command poll sent, in the watchdog’s monotonic clock
	reporting     atomic.Bool  // one report-only poll at a time across both heartbeat loops
	hostRemoved   atomic.Bool  // the heartbeat saw 410 host-removed; the command loop runs the removal shutdown
	ex            execer       // db, or the open transaction
	root          string
	url           string
	token         string
	host          string
	live          map[string]*live
	sessions      string
	harnessCache  map[string]M
	storeCfg      *storeFile
	declared      []string
	storeMu       sync.Mutex // the heartbeat and the command loop both build polls
	storeAt       time.Time
	storeLast     []contract.StoreReport
	browserHealth productionBrowserHealth
	browserLaunch localBrowserHealth
	readyCommands map[string]*pendingReadiness
	readinessWork *readinessWork
	siteHealth    siteAccessHealth
	lastInventory atomic.Pointer[contract.DiagnosisInventory]
	startedAt     int64 // UTC microseconds, stable for this process image, including after an in-place exec
	firstPollSent atomic.Bool
	cleanupMu     sync.Mutex // guards sweep checks against accepting a command
	urgent        urgentTier // escalation of the urgent sweep while pressure lasts (host_volume.go)
	diskPressured bool       // the load sampler's alone (refreshHostLoad, one at a time)
	loadSampling  bool       // guarded by loadMu
	loadMu        sync.Mutex
	loadMemAt     time.Time
	loadMemFree   float64
	loadCPU       hostCPUSampler
	loadActivity  hostMemoryActivity
	loadPressure  contract.HostLoad // swap, compressor, tmpfs and top consumers, sampled with memory
	loadMemTotal  float64
	loadMemOK     bool

	workerSlicePath       string
	workerScopeProperties []string
	workerScopeReadiness  *contract.HostReadinessEntry
	workerGoToolExec      string
	workerGoToolLock      string

	storeProbeTrace json.RawMessage // paired with storeLast for the normal poll

	antigravityWrite   antigravityWriteCache
	antigravityQuotaMu sync.Mutex
	readinessCache     hostReadinessCache

	accountLogins    sync.Map // AccountLoginAttempt -> *runningAccountLogin
	accountLoginPoll atomic.Int64
	loginStartedAt   int64                // last login timestamp allocated by the process loop
	nativeBun        nativeBunPreparation // owned by the command loop

	drainLaunchAttempts map[string]int // only the serialized drain result callback writes this
	drainLaunchProblems atomic.Pointer[[]drainLaunchProblem]
}

// inTx runs fn with every journal write of the executor inside one transaction.
func (e *executor) inTx(fn func() error) error {
	if e.ex != nil && e.ex != e.db {
		return fn()
	}
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	prev := e.ex
	if prev == nil {
		prev = e.db
	}
	e.ex = tx
	defer func() { e.ex = prev }()
	if err := fn(); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (e *executor) baseCtx() context.Context {
	if e.stopCtx != nil {
		return e.stopCtx
	}
	return context.Background()
}

// tickEvery: the process loop period while the coordinator holds the poll (README, Side effects: observe()).
const tickEvery = 100 * time.Millisecond

// tickFailed: a process-loop failure during the held poll; the main loop treats it as fatal, like its own tick.
type tickFailed struct{ error }

func (t tickFailed) Unwrap() error { return t.error }

const longPollWait = 25 * time.Second

// exchange keeps command order and the single owner of live/process/journal state. Slow preparation must not
// stop host liveness; extra polls leave returned commands pending for the next exchange, never execute them twice.
// exchangeQuiet: how long exchange failures stay unlogged; a coordinator restart behind its held socket takes less.
const exchangeQuiet = 30 * time.Second

var errHostRemoved = errors.New("host removed")
var errSelfExec = errors.New("executor self-exec ready")
var errStartupPollUnsupported = errors.New("coordinator has no startup poll route")

// The generated envelope owns wire fields. Raw command bodies retain all journal identity fields,
// including extensions from older coordinators, until the internal command runner is migrated.
type pollReply struct {
	contract.PollReply
	bodies []M
}

func decodePoll(raw json.RawMessage) (*pollReply, error) {
	// A command that does not fit its contract type fails the whole reply (nothing runs or is acknowledged); the
	// coordinator stops such a command instead of sending it. A kind this executor does not know keeps its JSON (Raw).
	var reply pollReply
	if err := json.Unmarshal(raw, &reply.PollReply); err != nil {
		return nil, err
	}
	var journal struct {
		Commands []M `json:"commands"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber() // Match the existing journal encoding, including large integers and numeric spelling.
	if err := decoder.Decode(&journal); err != nil {
		return nil, err
	}
	reply.bodies = journal.Commands
	return &reply, nil
}

// reproject: `executor reproject`: one JSON line per stored record on stdin, {executionId, harness, timestamp, record}, in
// seq order; one projection per line on stdout. Needs no data dir, lock or journal.
func reproject() error {
	if NewBlocks == nil {
		return errors.New("reproject: no block projection built")
	}
	state := map[string]Blocks{}
	out := bufio.NewWriter(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<30)
	for in.Scan() {
		if strings.TrimSpace(in.Text()) == "" {
			continue
		}
		if _, err := dec(in.Text()); err != nil {
			return err
		}
		// A field of another type reads as absent; the record is the open native record, decoded as the journal does.
		line := typedRaw[struct {
			ExecutionId string    `json:"executionId"`
			Harness     *string   `json:"harness"`
			Timestamp   uint64    `json:"timestamp"`
			Record      jsonValue `json:"record"`
		}](in.Bytes())
		ex := line.ExecutionId
		b := state[ex]
		if b == nil {
			b = NewBlocks()
			state[ex] = b
		}
		h := "codex"
		if line.Harness != nil {
			h = *line.Harness
		}
		rec, _ := line.Record.V.(M)
		if rec == nil {
			rec = M{}
		}
		fmt.Fprintln(out, enc(b.Project(h, rec, line.Timestamp)))
	}
	if err := in.Err(); err != nil {
		return err
	}
	return out.Flush()
}

func runExecutor() error {
	baseEnv := captureBaseEnv(harnessrelease.Tools.Env)
	if err := useManagedTools(); err != nil {
		return err
	}
	root := envOr("FLEET_DATA_DIR", defaultDataDir())
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return err
	}
	startLog(root)
	snapshot := computeInstallSet() // one snapshot for every launch, worker and code server of this executor
	installGuard = &snapshot
	if err := ensureInstallPaths(); err != nil {
		fmt.Fprintln(os.Stderr, "trusted install folders:", err) // a Linux shell is refused until they exist
	}
	lock, err := os.OpenFile(filepath.Join(root, "executor.lock"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("executor already running")
	}
	journal := filepath.Join(root, "journal.sqlite")
	db, err := openJournal(journal)
	if err != nil {
		return err
	}
	defer db.Close()
	url := envOr("FLEET_COORDINATOR_URL", defaultCoordinatorURL)
	host := os.Getenv("FLEET_HOST_ID")
	secretFile := envOr("FLEET_HOST_SECRET_FILE", defaultSecretFile())
	if host == "" {
		return errors.New("FLEET_HOST_ID required")
	}
	// The host's own secret, from a private file; the coordinator derives the host from it.
	token, err := hostSecret(secretFile)
	if err != nil {
		return err
	}
	sessions := os.Getenv("FLEET_SESSIONS_ROOT")
	if sessions == "" {
		sessions = filepath.Join(root, "sessions")
	}
	gitReads.url, gitReads.hostToken = url, token
	logStatus(db, host)
	e := &executor{db: db, ex: db, root: root, url: url, token: token, host: host, live: map[string]*live{}, sessions: sessions, harnessCache: map[string]M{}, storeCfg: storeConfig(), startedAt: logStarted.UnixMicro()}
	e.heavyJournalPath = os.Getenv("FLEET_HEAVY_COMMAND_JOURNAL")
	if runtime.GOOS == "linux" {
		e.initWorkerScope()
	}
	if err := requeueUnauthorized(db); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, "spool"), 0o755); err != nil {
		return err
	}
	// Artifact transfers run on their own goroutines; the Access token for store tunnels from FLEET_CF_ACCESS_FILE.
	transfers := newTransferClient(url, token, host, accessToken(accessFile()))
	if err := spawnTransfers(journal, transfers, func(_ *transferClient, db *sql.DB, body M, response any) {
		// A remote store answers "verifying" until the store's host checks the copy; the bytes are uploaded either way.
		answer := transferAnswerOf(response)
		file := typed[transferFile](body)
		if st := answer.State; body["previews"] == true && (st == "stored" || st == "verifying") {
			buildPreviews(db, body, response)
		}
		if body["spool"] == true && file.Path != nil {
			os.Remove(*file.Path)
		}
	}); err != nil {
		return err
	}
	if e.storeCfg != nil {
		if r := storeRegistration(e.storeCfg, host); r != nil {
			if err := queueTo(db, contract.RouteStores, *r); err != nil {
				return err
			}
		}
	}
	odb, err := openJournal(journal)
	if err != nil {
		return err
	}
	if r, err := openJournalReader(journal); err == nil {
		defer r.Close()
		e.obsDB = r
	} else {
		fmt.Fprintf(os.Stderr, "executor: report reader unavailable, the report reads the main journal handle: %v\n", err)
	}
	if r, err := openJournalReader(journal); err == nil {
		defer r.Close()
		e.cleanupDB = r
	} else {
		fmt.Fprintf(os.Stderr, "executor: cleanup journal reader unavailable: %v\n", err)
	}
	// The release paths are read once here, before any poll: the poll never makes the first read.
	releaseHarnesses()
	releaseTools()
	e.platform = platform()
	stopCtx, cancelStop := context.WithCancel(context.Background())
	defer cancelStop()
	if startTelemetry(root, odb, host) {
		errtrack.Go("telemetry.go-profile", func() { obs.RunGoProfiles(stopCtx) })
	}
	spawnOutbox(odb, url, token, host)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(sessions, 0o700); err != nil {
		return err
	}
	e.stopCtx = stopCtx
	defer e.stopLocalBrowserProbe()
	defer e.stopReadinessWork()
	firstReport := e.startSnapshot(stopCtx)
	e.heartbeat(stopCtx, 10*time.Second, heartbeatAfter, pollStallAfter)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	errtrack.Go("signals", func() { <-sig; shutdown.Store(true); cancelStop() })
	reconciled := make(chan struct{})
	startupPoll := make(chan error, 1)
	errtrack.Go("poll.startup", func() { startupPoll <- e.pollStartup(reconciled) })
	// The command loop still owns the journal and process state. Only the
	// authenticated, command-free startup exchange and store reports can run during recovery.
	cancelStoreReport, reconcileErr := e.reconcileWithStoreReports(stopCtx, storeReportEvery)
	defer cancelStoreReport()
	close(reconciled)
	if reconcileErr != nil {
		cancelStop()
	}
	startupErr := <-startupPoll
	if reconcileErr != nil {
		return reconcileErr
	}
	if errors.Is(startupErr, errHostRemoved) || e.hostRemoved.Load() {
		e.stopRemovedHost()
		return nil
	}
	if version != "dev" {
		if runtime.GOOS == "darwin" {
			e.updateDrain.ObserveAttempt = e.observeLaunchDrain
		}
		if err := updatedrain.Listen(stopCtx, "executor", &e.updateDrain, e.updateIdle, e.activateIdle); err != nil {
			fmt.Fprintln(os.Stderr, "executor: update drain listener:", err)
		}
	}
	e.startSweep() // after reconcile: the journal's launches are the runs that may still need their session directory
	e.startHeavyCommandReconciliation(stopCtx)
	status("working", "")
	<-firstReport.Done()
	cancelStoreReport()
	var failingSince time.Time
	for {
		if shutdown.Load() {
			// Detached run-workers survive SIGTERM/SIGINT and reattach on restart.
			status("done", "")
			return nil
		}
		if e.hostRemoved.Load() {
			e.stopRemovedHost()
			return nil
		}
		if err := e.tick(); err != nil {
			status("error", "")
			return err
		}
		if nextExe := e.drainedExecTarget(); nextExe != "" {
			e.stopLocalBrowserProbe()
			baseEnv.restore()
			_ = odb.Close()
			_ = db.Close()
			_ = lock.Close()
			if err := unix.Exec(nextExe, os.Args, os.Environ()); err != nil {
				status("error", "")
				return err
			}
		}
		err := e.exchange()
		if errors.Is(err, errSelfExec) {
			continue
		}
		var failed tickFailed
		if errors.As(err, &failed) {
			status("error", "")
			return failed.error
		}
		if errors.Is(err, errHostRemoved) || e.hostRemoved.Load() {
			// The owner removed this host (fleet-system-management.md, Hosts): stop polling and exit 0, so the unit's
			// Restart=on-failure does not start it again.
			e.stopRemovedHost()
			return nil
		} else if err != nil {
			if shutdown.Load() {
				continue
			}
			// A redirected poll is already signalled once by the edge state; other failures log here.
			var r redirected
			if !errors.As(err, &r) {
				// A coordinator restart is a few seconds of refused or reset polls: retried silently, logged once it lasts.
				if failingSince.IsZero() {
					failingSince = time.Now()
				}
				if time.Since(failingSince) >= exchangeQuiet {
					fmt.Fprintf(os.Stderr, "executor exchange failed for %s; retained journal, retry pending: %v\n", time.Since(failingSince).Round(time.Second), err)
					status("error", "")
				}
			} else {
				failingSince = time.Time{}
				status("blocked", "auth") // edge login page or host token not accepted
			}
		} else {
			failingSince = time.Time{}
			status("working", "")
		}
		time.Sleep(tickEvery)
	}
}

func (e *executor) stopRemovedHost() {
	fmt.Fprintln(os.Stderr, "executor: this host was removed from Fleet; stopping its runs")
	for _, l := range e.live {
		_ = workerStop(l.worker.sock, "")
	}
	status("done", "")
}

const storeReportEvery = 30 * time.Second

// Reports continue after reconcile returns, until the ordinary loop takes over.
func (e *executor) reconcileWithStoreReports(ctx context.Context, every time.Duration) (context.CancelFunc, error) {
	reportCtx, stop := context.WithCancel(ctx)
	errtrack.Go("stores.startup", func() {
		e.reportStoresUntil(reportCtx, every)
	})
	_, span := obs.Start(ctx, "host.startup.reconcile", obs.KindCheck)
	err := e.reconcile()
	span.End(err)
	return stop, err
}

// reportStoresUntil sends store reachability and capacity reports on /api/hosts/stores/report
// while startup reconciliation runs. An older coordinator answers 404 and the goroutine stops without error.
func (e *executor) reportStoresUntil(ctx context.Context, every time.Duration) {
	if e.storeCfg == nil {
		return
	}
	route := contract.RouteStoresReport.Path
	send := func() bool {
		if edgeWait(route) {
			return true
		}
		a := sendWithClient(ctx, outboxClient, e.url, e.token, route, route, contract.StoreReportRequest{
			HostId: e.host,
			Stores: storeReportWithReachability(e.storeCfg, storeBucketReachable(e.storeCfg)),
		})
		if a.status == 404 || (a.status == 410 && strings.Contains(a.text, "host-removed")) {
			return false
		}
		return true
	}
	if !send() {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !send() {
				return
			}
		}
	}
}

// One startup poll may be in flight. A failed attempt can retry while the
// journal is recovering. Each request has the short poll timeout.
func (e *executor) pollStartup(reconciled <-chan struct{}) error {
	ctx := e.baseCtx()
	route := contract.RoutePollStartup.Path
	body := contract.StartupPollRequest{HostId: e.host}
	for {
		if !edgeWait(route) {
			_, _, err := e.sendCommandPoll(ctx, route, 0, body, true)
			switch {
			case err == nil || errors.Is(err, errHostRemoved):
				return err
			case errors.Is(err, errStartupPollUnsupported):
				// An older coordinator still gets the first ordinary poll without a hold.
				e.firstPollSent.Store(false)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-reconciled:
			return nil
		case <-time.After(time.Second):
		}
	}
}

// poll owns the store-report cache and update signal; command execution never runs in this goroutine.
func (e *executor) poll() (*pollReply, error) {
	return e.pollWait(e.baseCtx(), 0)
}

// activeExecutions returns the sorted, deduplicated execution IDs currently open in the journal or still holding
// an undelivered status receipt in the outbox. Reading SQLite avoids racing with the main goroutine's e.live map.
func (e *executor) activeExecutions(parent context.Context) []string {
	out := []string{}
	db := e.pollDB()
	if db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, journalReadTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx,
		`SELECT DISTINCT json_extract(body,'$.executionId') FROM commands WHERE terminal=0
		 UNION
		 SELECT DISTINCT json_extract(body,'$.executionId') FROM outbox WHERE route=?`,
		contract.RouteReceipts.Path,
	)
	if err != nil {
		return e.staleActive(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			return e.staleActive(err)
		}
		if id.Valid && id.String != "" {
			out = append(out, id.String)
		}
	}
	if err := rows.Err(); err != nil {
		return e.staleActive(err)
	}
	sort.Strings(out)
	return out
}

// commandHeartbeatEvery: how often a short report-only poll runs while a command holds the command loop.
const commandHeartbeatEvery = time.Second

// journalReadTimeout bounds every journal read of the host report: a blocked journal costs the report a field, never the report.
var journalReadTimeout = 3 * time.Second

// sweepOffPoll runs the low-disk sweep on its own goroutine so the filesystem work stays off the poll.
func (e *executor) sweepOffPoll(gen int64, tier int) {
	errtrack.Go("disk.sweep", func() {
		for !e.sweeping.CompareAndSwap(false, true) { // another sweep runs: wait for it, the episode needs its own
			urgentMu.Lock()
			current := gen == urgentGen
			urgentMu.Unlock()
			if !current {
				return
			}
			time.Sleep(time.Second)
		}
		defer e.sweeping.Store(false)
		_, turn := obs.Start(e.baseCtx(), "pass.disk-sweep", obs.KindPass)
		roots := e.sessionSweepRoots()
		c := e.sweepLocal(roots, os.Getenv("FLEET_TMP_SWEEP") == "owned", tier)
		if e.baseCtx().Err() == nil {
			c.add(e.sweepWorktreeRegistrations(roots, e.knownRepositories(e.baseCtx())))
		}
		c.record("disk-pressure")
		turn.End(nil)
		finishUrgentSweep(gen)
	})
}

// pollDB: the only journal handle the poll path may use. nil (no reader) omits the field it feeds; the writer e.db is
// never a fallback, because a wait on it is exactly the stall this handle exists to prevent.
func (e *executor) pollDB() *sql.DB { return e.obsDB }

// staleActive answers a failed read with nil: unknown, never a cached list or an empty one. The coordinator reads nil
// activeExecutions as "not reported" (an old list sent under a fresh heartbeat would look current).
func (e *executor) staleActive(err error) []string {
	fmt.Fprintf(os.Stderr, "executor: active executions unavailable, reporting unknown: %v\n", err)
	return nil
}

const (
	hostLoadMemTTL = 15 * time.Second
	hostLoadStale  = 2 * time.Minute
)

// refreshHostLoad samples memory, pressure and the work disk off the poll (poll_sample.go). One runs at a time, so
// loadCPU and diskPressured belong to it alone.
func (e *executor) refreshHostLoad() {
	stop := slowProbe("host load")
	defer stop()
	free, total, ok := memory()
	var p contract.HostLoad
	hostPressure(&p, &e.loadCPU)
	e.loadActivity.placement(&p)
	if e.root != "" {
		p.DiskFree, p.DiskTotal = e.placementDisk(func() (*float64, *float64) { return readHostVolume(e.root) }, e.sweepOffPoll)
	}
	e.loadMu.Lock()
	e.loadMemFree, e.loadMemTotal, e.loadMemOK, e.loadPressure = free, total, ok, p
	e.loadMemAt, e.loadSampling = time.Now(), false
	e.loadMu.Unlock()
}

func (e *executor) sampleHostLoad() *contract.HostLoad {
	cpus := int64(runtime.NumCPU())
	out := &contract.HostLoad{Cpus: &cpus}
	if l, ok := load1(); ok && l >= 0 {
		out.Load1 = &l
	}
	e.loadMu.Lock()
	if !e.loadSampling && (e.loadMemAt.IsZero() || time.Since(e.loadMemAt) >= hostLoadMemTTL) {
		e.loadSampling = true
		errtrack.Go("host-load.sample", e.refreshHostLoad)
	}
	if e.loadMemAt.IsZero() || time.Since(e.loadMemAt) > hostLoadStale {
		e.loadMu.Unlock()
		return out // memory, pressure and disk unknown: the sampler has not answered recently
	}
	free, total, ok := e.loadMemFree, e.loadMemTotal, e.loadMemOK
	memAt := e.loadMemAt.UnixMilli()
	load1 := out.Load1
	*out = e.loadPressure
	out.Cpus, out.Load1 = &cpus, load1
	e.loadMu.Unlock()
	if ok && total > 0 && free >= 0 {
		out.MemFree = &free
		out.MemTotal = &total
		out.MemSampleAt = &memAt
	}
	return out
}

func (e *executor) pollWait(ctx context.Context, wait time.Duration) (*pollReply, error) {
	reply, _, err := e.pollWaitSignal(ctx, wait, true)
	return reply, err
}

func (e *executor) pollWaitSignal(ctx context.Context, wait time.Duration, flush bool) (*pollReply, *updateSignal, error) {
	// Host facts come from the snapshot (host_snapshot.go): this function and what it calls never touch a file or
	// start a process (TestHostKeepsAnswering). A field without a recent answer is omitted (unknown).
	s := &e.snapshot
	v := version
	_, offset := time.Now().Zone() // seconds east of UTC: the coordinator's daily update window is in local time
	offsetMinutes := int64(offset / 60)
	browserReady, browserProblems := e.productionBrowserStatus()
	attemptObservations := e.attemptProbe.read(ctx, e)
	active := e.activeExecutions(ctx)
	harnessVersions, _ := fresh(s, &s.versions)
	caps, capsKnown := fresh(s, &s.caps)
	antigravityProof, _ := fresh(s, &s.antigravity)
	platformID := contract.Platform(e.platform)
	if capsKnown {
		caps = slices.Clone(caps)
		// A slow snapshot refresh must not keep an expired launch proof on the wire.
		if (browserReady == nil || !*browserReady) && !e.localBrowserProofFresh() {
			caps = slices.DeleteFunc(caps, func(c string) bool { return c == contract.ToolCapability("browser") })
		}
		if antigravityProof.Passed() {
			caps = append(caps, string(contract.CapabilityAntigravitySandboxWriteV1))
		}
		if platformID == contract.PlatformLinux {
			stages, _ := captureStageCall.run(pollProbeBound+journalReadTimeout, func() []string {
				return e.captureStageCapabilities(e.pollDB(), active, captureStageReady)
			})
			caps = append(caps, stages...)
		}
		if e.host == contract.DesignCaptureHost && captureBrokerReadyBounded() {
			caps = append(caps, contract.DesignCaptureCapability)
			if e.workerSlicePath != "" && filepath.IsAbs(e.heavyJournalPath) && captureAdmissionReadyBounded() {
				caps = append(caps, contract.DesignCaptureAdmissionCapability)
			}
		}
	}
	browserTargets := e.projectSiteStatus(active)
	stores, _ := fresh(s, &s.stores)
	roots, _ := fresh(s, &s.roots)
	hostPaths, _ := fresh(s, &s.hostPaths)
	tools, _ := fresh(s, &s.tools)
	readiness, _ := fresh(s, &s.readiness)
	if e.workerScopeReadiness != nil {
		readiness = append([]contract.HostReadinessEntry{*e.workerScopeReadiness}, readiness...)
	}
	gitConns, _ := fresh(s, &s.gitConns)
	load, _ := fresh(s, &s.load)
	update, _ := fresh(s, &s.update)
	loginPoll := e.accountLoginPoll.Add(1)
	body := contract.PollRequest{ExecutorStartedAt: &e.startedAt, AccountLoginPoll: &loginPoll, UtcOffsetMinutes: &offsetMinutes, HostId: e.host, Platform: platformID, Capabilities: caps, BrowserProductionReady: browserReady, BrowserTargets: browserTargets, Stores: stores.reports, StoreProbeTrace: stores.trace,
		Problems: append(browserProblems, edgeProblems(pollRoute)...), ProjectRoots: roots, HostPaths: hostPaths, ForgeLogins: forgeLoginReport(), Version: &v, HarnessVersions: harnessVersions, ToolVersions: tools, AntigravitySandboxProbe: antigravityProof, Readiness: readiness,
		GitConnections: gitConns, ActiveExecutions: active, AttemptObservations: attemptObservations, ActiveAccountLogins: e.activeAccountLogins(), Load: load}
	if db := e.pollDB(); db != nil {
		readCtx, cancel := context.WithTimeout(ctx, journalReadTimeout)
		snapshot, err := outboxSnapshot(readCtx, db)
		cancel()
		if err == nil {
			body.Outbox = snapshot
		} else {
			fmt.Fprintf(os.Stderr, "executor: outbox observation unavailable: %v\n", err)
		}
	}
	body.Update = update.Last
	if runtime.GOOS == "darwin" {
		body.UpdateDrainBlocker = e.updateDrainBlocker(ctx, e.pollDB())
	}

	if diagnoseNext.Swap(false) {
		if db := e.pollDB(); db != nil {
			readCtx, cancel := context.WithTimeout(ctx, journalReadTimeout)
			d, ok := diagnosisCall.run(journalReadTimeout, func() *contract.HostDiagnosis {
				d, err := diagnosisChecked(readCtx, db)
				if err != nil {
					fmt.Fprintf(os.Stderr, "executor: diagnosis unavailable: %v\n", err)
					return nil
				}
				return d
			})
			cancel()
			if ok {
				body.Diagnosis = d
			}
		}
		if body.Diagnosis == nil {
			diagnoseNext.Store(true)
		}
	}
	if body.Diagnosis != nil {
		body.Diagnosis.Inventory = e.lastInventory.Load()
		body.Diagnosis.FirstExecutorProbe = update.FirstExecutorProbe
	}
	return e.sendCommandPoll(ctx, pollRoute, wait, body, flush)
}

func (e *executor) sendCommandPoll(ctx context.Context, route string, wait time.Duration, payload any, flush bool) (*pollReply, *updateSignal, error) {
	var a answer
	var pollOutcome string
	keepalive := ctx.Value(keepaliveKey{}) != nil
	first := !keepalive && e.firstPollSent.CompareAndSwap(false, true)
	if first {
		// A full coordinator hold can outlast the updater's probe window.
		wait = 0
	}
	if first && e.startedAt != 0 {
		traceID, _, _ := obs.ParseTraceparent(obs.Traceparent(ctx))
		e.logFirstPollAsync("send", traceID, "", 0)
		defer func() {
			e.logFirstPollAsync("outcome", traceID, pollOutcome, a.status)
		}()
	}
	if !keepalive {
		e.lastSendMs.Store(monoMs())
	}
	if keepalive {
		// Report only: the coordinator hands out nothing to a poll whose reply is dropped.
		a = sendWithClient(ctx, outboxClient, e.url, e.token, route+"?report=1", route, payload)
	} else if wait > 0 {
		a = sendPoll(ctx, e.url, e.token, route+"?wait="+wait.String(), payload)
	} else {
		a = sendWithClient(ctx, outboxClient, e.url, e.token, route, route, payload)
	}
	pollOutcome = commandPollOutcome(a)
	startup := route == contract.RoutePollStartup.Path
	if startup && a.status == 404 {
		pollOutcome = "unsupported"
		return nil, nil, errStartupPollUnsupported
	}
	if a.status == 410 && strings.Contains(a.text, "host-removed") {
		pollOutcome = "host-removed"
		return nil, nil, errHostRemoved
	}
	if err := ctx.Err(); err != nil && a.kind == answerRetry {
		pollOutcome = "cancelled"
		// The exchange cancelled its own heartbeat poll (or the executor stops): not a poll failure for update.json.
		return nil, nil, err
	}
	if a.kind != answerOK {
		pollsOKSince.Store(0)
	} else {
		pollsOKSince.CompareAndSwap(0, nowMs())
	}
	signalMu.Lock()
	sig := updateSignal{HostId: e.host, Running: version, AutoUpdate: "on"}
	if e.startedAt != 0 {
		sig.ExecutorStartedAt = &e.startedAt
	}
	if lastSignal != nil {
		sig.Target, sig.AutoUpdate = lastSignal.Target, lastSignal.AutoUpdate
	}
	sig.PollOk, sig.PollError = pollFields(a)
	var reply *pollReply
	if a.kind == answerOK {
		var err error
		reply, err = decodePoll(a.value)
		if err == nil && startup && (reply.Commands == nil || len(reply.Commands) != 0) {
			err = errors.New("startup poll reply must contain an empty command list")
		}
		if err != nil {
			pollOutcome = "invalid-reply"
			a.kind, a.text = answerRetry, "invalid poll reply: "+err.Error()
			sig.PollOk, sig.PollError = pollFields(a)
		} else {
			sig.Target = reply.Target
			if !startup {
				e.attemptProbe.setTargets(reply.AttemptProbeTargets)
			}
			if reply.Diagnose != nil && *reply.Diagnose {
				diagnoseNext.Store(true) // host_diagnose: the next poll carries the report
			}
			if reply.AutoUpdate != nil {
				sig.AutoUpdate = *reply.AutoUpdate
			}
			if reply.ReadinessTargetsSynced != nil && *reply.ReadinessTargetsSynced {
				e.readinessCache.setTargets(reply.ReadinessTargets)
			} else if len(reply.ReadinessTargets) > 0 {
				e.readinessCache.setTargets(reply.ReadinessTargets)
			}
		}
	}
	signalMu.Unlock()
	var signalErr error
	if flush {
		signalErr = writeUpdateSignalBounded(e.root, sig)
	}
	if signalErr != nil {
		fmt.Fprintln(os.Stderr, "executor: update.json:", signalErr)
		if startup {
			pollOutcome = "signal-write-failed"
			return nil, nil, signalErr
		}
	}
	if reply != nil {
		e.deliverLoginCodes(reply.AccountLoginCodes)
		reply.AccountLoginCodes = nil
	}
	_, err := answerValue(a)
	if flush {
		return reply, nil, err
	}
	return reply, &sig, err
}

// heldPoll waits for the command poll (immediate on startup) while this goroutine keeps ticking, so a process exit, its output,
// a script deadline, update drain, and resource samples never wait up to longPollWait for the answer. A tick failure
// cancels the poll, waits for its goroutine and drops any reply: the executor stops, and commands without a receipt
// stay pending on the coordinator (host_poll.go selects status 'pending') for delivery again.
func (e *executor) heldPoll() (*pollReply, error) {
	ctx, cancel := context.WithCancel(e.baseCtx())
	defer cancel()
	type answered struct {
		reply *pollReply
		sig   *updateSignal
		err   error
	}
	got := make(chan answered, 1)
	errtrack.Go("poll.held", func() {
		reply, sig, err := e.pollWaitSignal(ctx, longPollWait, false)
		got <- answered{reply, sig, err}
	})
	beat := time.NewTicker(tickEvery)
	defer beat.Stop()
	for {
		select {
		case a := <-got:
			if a.sig != nil {
				if err := writeUpdateSignalBounded(e.root, *a.sig); err != nil {
					fmt.Fprintln(os.Stderr, "executor: update.json:", err)
				}
			}
			return a.reply, a.err
		case <-beat.C:
			if err := e.tick(); err != nil {
				cancel()
				<-got
				return nil, tickFailed{err}
			}
			if e.drainedExecTarget() != "" {
				cancel()
				<-got
				return nil, errSelfExec
			}
		}
	}
}

func (e *executor) tick() error {
	if err := e.advanceReadiness(); err != nil {
		return err
	}
	if err := e.tickProcesses(); err != nil {
		return err
	}
	if e.updateDrain.Draining() {
		return e.reapOrphanedLaunches()
	}
	return nil
}

func (e *executor) tickProcesses() error {
	if err := e.finishAccountLogins(); err != nil {
		return err
	}
	for execution, l := range e.live {
		done, err := e.tickOne(execution, l)
		if err != nil {
			return err
		}
		if done {
			// OOM is confirmed independently of any escaped processes. Its
			// receipt is queued now, so retire the failed scope even if the
			// launch fence must stay for later cleanup.
			if l.workerExit != nil && l.workerExit.OOMKilled {
				resetWorkerScope(e.baseCtx(), l.worker.dir)
			}
			// A terminal command can still need process reconciliation. Keep its
			// launch fence and identities for startup cleanup or drain-time reaping.
			retainScript := personalScriptJob(l.command) && (l.cleanupUnknown ||
				(l.workerExit != nil && scriptExitUnconfirmed(l.workerExit)))
			if !retainScript && (l.workerExit == nil || !l.workerExit.ProcessesUnresolved) {
				if err := e.release(execution); err != nil {
					return err
				}
				removeWorkerDir(e.root, execution)
			}
			delete(e.live, execution)
		}
	}
	return nil
}

func (e *executor) exchange() (err error) {
	// Retain the edge backoff for both ordinary polls and liveness polls.
	if edgeWait(pollRoute) {
		return nil
	}
	reply, err := e.heldPoll()
	if err != nil {
		return err
	}
	beatCtx, cancelBeat := context.WithCancel(e.baseCtx())
	stop, done := make(chan struct{}), make(chan struct{})
	var removed atomic.Bool
	errtrack.Go("poll.heartbeat", func() {
		defer close(done)
		beat := time.NewTicker(commandHeartbeatEvery)
		defer beat.Stop()
		for {
			select {
			case <-stop:
				return
			case <-beat.C:
				if edgeWait(pollRoute) {
					continue
				}
				if e.sendHeartbeatPoll(beatCtx) {
					removed.Store(true)
					cancelBeat()
					return
				}
			}
		}
	})
	defer func() {
		cancelBeat()
		close(stop)
		<-done
		if err == nil && removed.Load() {
			err = errHostRemoved
		}
	}()

	for index := range reply.Commands {
		if removed.Load() {
			return errHostRemoved
		}
		// Keep processes responsive between commands, including during update drain.
		if err := e.tickProcesses(); err != nil {
			return err
		}
		if err := e.runOrFail(reply.bodies[index]); err != nil {
			return err
		}
	}
	return e.finishNativeBunPreparation(beatCtx)
}

// runOrFail runs one command. A command that errors before its run is live fails, and a start or input says why:
// without the reason an execution failed with no problem and no preparation.failed event.
func (e *executor) runOrFail(m M) error {
	if err := e.baseCtx().Err(); err != nil {
		e.recordUnadmittedCommand(obs.HTTPDecision(0, err))
		return nil
	}
	newWork := true
	kind, _ := str(m["kind"])
	switch contract.CommandKind(kind) {
	case contract.CommandKindStop, contract.CommandKindSteer, contract.CommandKindArtifactVerify, contract.CommandKindArtifactCopy, contract.CommandKindTeardown:
		newWork = false
	}
	if !e.updateDrain.Enter(newWork) {
		e.recordUnadmittedCommand(obs.NewDecision(obs.DecisionRefused, obs.ReasonUnavailable))
		return nil // unreceipted commands remain pending on the coordinator
	}
	defer e.updateDrain.Leave()
	return e.settleCommandError(m, e.run(m))
}

// The executor made a decision before validating any of the command's identities.
func (e *executor) recordUnadmittedCommand(decision obs.Decision) {
	_, span := obs.Start(e.baseCtx(), "command.admission", obs.KindCheck)
	span.RecordDecision(decision)
	span.End(nil)
}

func (e *executor) settleCommandError(m M, err error) error {
	if err == nil {
		return nil
	}
	var recovery tickFailed
	if errors.As(err, &recovery) {
		return err
	}
	c := typedCommand(m)
	id, idErr := idOf(c, "id")
	if idErr == nil && errors.Is(err, errInvalidIdentity) {
		// Refused before the journal took it: only a receipt ends it, or every poll hands it out again.
		execution, _ := str(m["executionId"])
		reason := "refused: " + err.Error()
		return queueTo(e.ex, contract.RouteReceipts, contract.Receipt{HostId: e.host, CommandId: id, ExecutionId: execution,
			Status: contract.ReceiptStatusFailed, Artifacts: []string{}, Error: &reason})
	}
	execution, _ := idOf(c, "executionId")
	if _, isLive := e.live[execution]; isLive {
		return nil
	}
	b, ok := e.commandBody(id, true)
	if !ok || b != captureJournalBody(m, c) {
		return nil
	}
	if k := commandKind(b); k == contract.CommandKindStart || k == contract.CommandKindInput {
		// A fresh seq: the failure may follow events of this command that took the low ones.
		if err := e.event(c, uint64(nowMs()), contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "executor error before the harness started: " + err.Error()}); err != nil {
			return err
		}
	}
	return e.finish(c, "failed", "")
}
