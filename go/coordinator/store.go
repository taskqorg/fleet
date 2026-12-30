package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store: read and write pools of the coordinator role with the operator scope '*' as a startup option.
// A transaction of a person other than the owner sets fleet.project_ids and fleet.person for itself (SET LOCAL).
type Store struct {
	pool             *pgxpool.Pool
	readPool         *pgxpool.Pool
	backgroundPool   *pgxpool.Pool
	meter            *statementMeter
	app              *App
	globalQueue      transactionQueue
	dispatchQueue    transactionQueue
	globalDBWait     transactionQueue
	dispatchDBWait   transactionQueue
	pairedRetryQueue transactionQueue
	workStallQueue   transactionQueue
	balanceQueue     transactionQueue // balance_view: one read slot at a time, see heavyReadQueue
	runnersQueue     transactionQueue // executions_runners: likewise
	listSpendQueue   transactionQueue // list_spend: likewise
	runnerSpendMu    sync.Mutex
	runnerSpendReads map[string]runnerSpendRead
	authMu           sync.Mutex
	authWrites       int
	authGeneration   uint64
	authPeople       map[string]*Person
	authHosts        map[string]authHost
	lockObserver     executionLockObserver

	workStallResults map[workStallsKey]*workStallsObservation // accessed only while holding workStallQueue
}

// Scope: nil is the coordinator's own '*' scope (the owner, hosts).
type Scope struct{ ProjectIDs, Person string }

// actorKey: the context value naming the agent execution of a call (execution:<id>); every transaction of that call sets
// fleet.actor from it, which fleet_change() records as change.actor (docs/designs/fleet-pm-agent.md §1).
type actorKey struct{}

// showDeletedKey: the context value of an executor-internal host call (true); its transactions set fleet.deleted=on
// (migration 67), so the stop and teardown of deleted work are still delivered and their results land.
type showDeletedKey struct{}

// deletedHostRoutes: the host routes that see deleted rows. Every other host route (agent tools, project operations,
// child runs, artifact reads and transfers) reads as everyone does: a late upload of deleted work gets 404 and the
// executor sets it aside.
var deletedHostRoutes = map[string]bool{"/api/hosts/poll": true, "/api/hosts/receipts": true, "/api/hosts/events": true, "/api/hosts/spans": true}

// Canonical advisory-lock hierarchy. Within any transaction, requested locks are sorted and deduplicated by (rank, key),
// and dynamic lock acquisition rejects any lock ordered before or equal to a lock already held in the transaction:
//
//	GLOBAL < DISPATCH < project:*, publishing:* < bot:* < task:* < bot-subject:*, session-subject:* < session:* < experiment:* < execution:* < host:* < usageKey:* < person-setting:* < budget:* < problems:* < board:*
const (
	GLOBAL   = "fleet:write"
	DISPATCH = "dispatch"
	NOLOCK   = "-"
)

func lockRank(key string) (int, error) {
	switch {
	case key == GLOBAL:
		return 0, nil
	case key == DISPATCH:
		return 1, nil
	case strings.HasPrefix(key, "project:") && len(key) > len("project:"):
		return 2, nil
	case strings.HasPrefix(key, "publishing:") && len(key) > len("publishing:"):
		return 2, nil
	case strings.HasPrefix(key, "bot:") && len(key) > len("bot:"):
		return 3, nil
	case strings.HasPrefix(key, "task:") && len(key) > len("task:"):
		return 4, nil
	case strings.HasPrefix(key, "bot-subject:") && len(key) > len("bot-subject:"):
		// The one conversation per bot and subject (botConversation): taken before the session it creates.
		return 5, nil
	case strings.HasPrefix(key, "session-subject:") && len(key) > len("session-subject:"):
		// The one open conversation per agent and subject (sessionStart): taken before the session it creates.
		return 5, nil
	case strings.HasPrefix(key, "session:") && len(key) > len("session:"):
		return 6, nil
	case strings.HasPrefix(key, "experiment:") && len(key) > len("experiment:"):
		return 7, nil
	case strings.HasPrefix(key, "execution:") && len(key) > len("execution:"):
		return 8, nil
	case strings.HasPrefix(key, "host:") && len(key) > len("host:"):
		return 9, nil
	case strings.HasPrefix(key, "usageKey:") && len(key) > len("usageKey:"):
		return 10, nil
	case strings.HasPrefix(key, "person-setting:") && len(key) > len("person-setting:"):
		return 11, nil
	case strings.HasPrefix(key, "budget:") && len(key) > len("budget:"):
		return 12, nil
	case strings.HasPrefix(key, "problems:") && len(key) > len("problems:"):
		return 13, nil
	case strings.HasPrefix(key, "board:") && len(key) > len("board:"):
		return 14, nil
	case strings.HasPrefix(key, "token-calls:") && len(key) > len("token-calls:"):
		return 15, nil
	case strings.HasPrefix(key, "agent-conn:") && len(key) > len("agent-conn:"):
		return 16, nil
	default:
		return -1, fmt.Errorf("unknown advisory lock scope %q", key)
	}
}

func sortLocks(keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	type ranked struct {
		rank int
		key  string
	}
	seen := make(map[string]struct{}, len(keys))
	items := make([]ranked, 0, len(keys))
	for _, k := range keys {
		if k == "" || k == NOLOCK {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		r, err := lockRank(k)
		if err != nil {
			return nil, err
		}
		seen[k] = struct{}{}
		items = append(items, ranked{rank: r, key: k})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].key < items[j].key
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.key
	}
	return out, nil
}

type txLockState struct {
	mu              sync.Mutex
	write           bool
	held            map[string]bool
	deliveryDB      *obs.Span // nil outside the delivery pass
	hasMax          bool
	maxRank         int
	maxKey          string
	globalHeldAt    time.Time
	globalCaller    string
	globalWait      time.Duration
	globalExecution string
	dispatchHeldAt  time.Time
	dispatchCaller  string

	workStallSignalReads int
	workStallSignalRead  time.Duration
}

var (
	globalHoldLogThreshold = time.Second
	logGlobalHold          = func(ctx context.Context, caller, target string, held, wait time.Duration, err error) {
		route, _ := ctx.Value(writeRouteKey{}).(string)
		actor, _ := ctx.Value(actorKey{}).(string)
		execution := firstString(strings.TrimPrefix(actor, "execution:"), target)
		if span := obs.From(ctx); execution == "" && span != nil {
			execution = firstString(deref(span.ExecutionID), span.Attrs["fleet.execution.id"])
		}
		if execution == "" {
			execution = obs.RunOf(ctx).ExecutionID
		}
		result := ""
		if err != nil {
			result = fmt.Sprintf(" (err=%v)", err)
		}
		auditPhase := ""
		if phase, ok := ctx.Value(taskLifecycleAuditPhaseKey{}).(taskLifecycleAuditPhase); ok {
			if name := phase.label(); name != "" {
				auditPhase = " audit_phase=" + name
			}
		}
		var stallTiming string
		if hold, ok := workStallHoldFrom(ctx); ok {
			stallTiming = hold.logSuffix()
		}
		log.Printf("store: GLOBAL lock held %s by %s%s route=%q execution_id=%q lock_wait=%s%s%s",
			held.Round(time.Millisecond), caller, result, route, execution, wait.Round(time.Millisecond), auditPhase, stallTiming)
	}
	dispatchHoldLogThreshold = time.Second
	logDispatchHold          = func(caller string, held time.Duration, err error) {
		if err != nil {
			log.Printf("store: DISPATCH lock held %s by %s (err=%v)", held.Round(time.Millisecond), caller, err)
			return
		}
		log.Printf("store: DISPATCH lock held %s by %s", held.Round(time.Millisecond), caller)
	}
)

func recordLockHeld(st *txLockState, ctx context.Context, k string, started time.Time) {
	if k == GLOBAL && st.globalHeldAt.IsZero() {
		st.globalHeldAt = time.Now()
		st.globalCaller = globalLockCaller(ctx)
		st.globalWait += st.globalHeldAt.Sub(started)
	}
	if k == DISPATCH && st.dispatchHeldAt.IsZero() {
		st.dispatchHeldAt = time.Now()
		st.dispatchCaller = globalLockCaller(ctx)
	}
}

func globalLockCaller(ctx context.Context) string {
	if label := writeOperation(ctx); label != "" && label != "unknown" {
		return label
	}
	var pcs [16]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function != "" && !isStoreLockFrame(f.Function) {
			name := f.Function
			if idx := strings.LastIndex(name, "/"); idx >= 0 {
				name = name[idx+1:]
			}
			return name
		}
		if !more {
			break
		}
	}
	return "unknown"
}

func isStoreLockFrame(fn string) bool {
	if strings.HasPrefix(fn, "github.com/jackc/pgx/") {
		return true
	}
	if idx := strings.LastIndex(fn, "/"); idx >= 0 {
		fn = fn[idx+1:]
	}
	if _, sym, ok := strings.Cut(fn, "."); ok {
		fn = sym
	}
	return strings.HasPrefix(fn, "acquireTxLocks") ||
		strings.HasPrefix(fn, "(*Store).once") ||
		strings.HasPrefix(fn, "(*Store).txLocks") ||
		strings.HasPrefix(fn, "(*Store).run") ||
		strings.HasPrefix(fn, "(*Store).write") ||
		strings.HasPrefix(fn, "(*Store).Write") ||
		strings.HasPrefix(fn, "kitLock")
}

var txLockStates sync.Map // pgx.Tx -> *txLockState

// acquireTxLocks acquires keys in canonical sorted order within tx using 64-bit hashtextextended($1, 0),
// skipping already-held keys and failing explicitly on any out-of-order re-locking attempt.
func acquireTxLocks(ctx context.Context, tx pgx.Tx, keys ...string) error {
	return acquireTxLocksWait(ctx, tx, false, 0, keys...)
}

var errAdvisoryBusy = errors.New("advisory lock busy")

type advisoryBusyError string

func (e advisoryBusyError) Error() string { return fmt.Sprintf("%s: %q", errAdvisoryBusy, string(e)) }
func (e advisoryBusyError) Unwrap() error { return errAdvisoryBusy }

// Only an admission miss before the callback can wait on one key and re-enter, even for a single-attempt write.
type writeAdmissionBusy struct{ advisoryBusyError }

// advisoryTryBusyError signals that a companion try-lock was busy after waiting on another lock.
// Callers must roll back the transaction immediately so the waited lock is released before retrying.
type advisoryTryBusyError string

func (e advisoryTryBusyError) Error() string {
	return fmt.Sprintf("%s: %q", errAdvisoryBusy, string(e))
}
func (e advisoryTryBusyError) Unwrap() error { return errAdvisoryBusy }

func tryAdvisoryLock(ctx context.Context, tx pgx.Tx, key string) (bool, error) {
	return db.New(tx).TryAdvisoryXactLock(ctx, key)
}

func acquireTxLocksMode(ctx context.Context, tx pgx.Tx, noWait bool, keys ...string) error {
	return acquireTxLocksWait(ctx, tx, noWait, 0, keys...)
}

func acquireTxLocksTimeout(ctx context.Context, tx pgx.Tx, timeout time.Duration, keys ...string) error {
	return acquireTxLocksWait(ctx, tx, false, timeout, keys...)
}

func acquireTxLocksWait(ctx context.Context, tx pgx.Tx, noWait bool, timeout time.Duration, keys ...string) error {
	sorted, err := sortLocks(keys)
	if err != nil {
		return err
	}
	if len(sorted) == 0 {
		return nil
	}
	v, ok := txLockStates.Load(tx)
	if !ok {
		return errors.New("acquireTxLocks: transaction has no registered lock state")
	}
	st := v.(*txLockState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.write {
		return fmt.Errorf("advisory lock %q cannot be acquired inside a read-only transaction", sorted[0])
	}
	pending := make([]string, 0, len(sorted))
	for _, k := range sorted {
		if !st.held[k] {
			pending = append(pending, k)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	firstRank, _ := lockRank(pending[0])
	if st.hasMax && (firstRank < st.maxRank || (firstRank == st.maxRank && pending[0] <= st.maxKey)) {
		return fmt.Errorf("advisory lock order violation: cannot acquire %q after %q", pending[0], st.maxKey)
	}
	if !noWait && timeout > 0 {
		ms := max(timeout.Milliseconds(), 1)
		if err := db.New(tx).TxSetLockTimeout(ctx, fmt.Sprintf("%dms", ms)); err != nil {
			return err
		}
	}
	for _, k := range pending {
		start := time.Now()
		if noWait {
			held, err := tryAdvisoryLock(ctx, tx, k)
			if err != nil {
				return err
			}
			if !held {
				return advisoryBusyError(k)
			}
		} else {
			timing, _ := ctx.Value(storeWriteTimingKey{}).(*storeWriteTiming)
			lock := db.New(tx).AdvisoryXactLock
			var err error
			if timing != nil && timing.lockObserver != nil && strings.HasPrefix(k, "execution:") {
				err = timing.observeExecutionLock(ctx, tx, k, start, lock)
			} else {
				err = lock(ctx, k)
			}
			if timing != nil {
				timing.writeLock += time.Since(start)
			}
			if err != nil {
				if timeout > 0 && pgCode(err) == "55P03" {
					return advisoryBusyError(k)
				}
				return err
			}
		}
		r, _ := lockRank(k)
		st.held[k] = true
		recordLockHeld(st, ctx, k, start)
		st.maxRank = r
		st.maxKey = k
		st.hasMax = true
	}
	if !noWait && timeout > 0 {
		if err := db.New(tx).TxResetLockTimeout(ctx); err != nil {
			return err
		}
	}
	return nil
}

// acquireTxLocksWaitOneTryRest acquires all keys without ever holding one lock while waiting on another.
// It waits up to timeout on waitKey (holding no other newly requested lock), resets lock_timeout, and then
// non-blockingly try-locks every remaining key. If a companion try-lock is busy it returns advisoryTryBusyError
// so the caller can roll back the transaction immediately and retry without creating any hold-and-wait cycle.
func acquireTxLocksWaitOneTryRest(ctx context.Context, tx pgx.Tx, timeout time.Duration, waitKey string, keys ...string) error {
	sorted, err := sortLocks(keys)
	if err != nil {
		return err
	}
	if len(sorted) == 0 {
		return nil
	}
	if len(sorted) == 1 || !slices.Contains(sorted, waitKey) {
		return acquireTxLocksTimeout(ctx, tx, timeout, sorted...)
	}
	v, ok := txLockStates.Load(tx)
	if !ok {
		return errors.New("acquireTxLocks: transaction has no registered lock state")
	}
	st := v.(*txLockState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.write {
		return fmt.Errorf("advisory lock %q cannot be acquired inside a read-only transaction", sorted[0])
	}
	pending := make([]string, 0, len(sorted))
	for _, k := range sorted {
		if !st.held[k] {
			pending = append(pending, k)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	firstRank, _ := lockRank(pending[0])
	if st.hasMax && (firstRank < st.maxRank || (firstRank == st.maxRank && pending[0] <= st.maxKey)) {
		return fmt.Errorf("advisory lock order violation: cannot acquire %q after %q", pending[0], st.maxKey)
	}
	waitPending := slices.Contains(pending, waitKey)
	if waitPending {
		ms := max(timeout.Milliseconds(), 1)
		if err := db.New(tx).TxSetLockTimeout(ctx, fmt.Sprintf("%dms", ms)); err != nil {
			return err
		}
		timing, _ := ctx.Value(storeWriteTimingKey{}).(*storeWriteTiming)
		start := time.Now()
		err := db.New(tx).AdvisoryXactLock(ctx, waitKey)
		if timing != nil {
			timing.writeLock += time.Since(start)
		}
		if err != nil {
			if pgCode(err) == "55P03" {
				return advisoryBusyError(waitKey)
			}
			return err
		}
		if err := db.New(tx).TxResetLockTimeout(ctx); err != nil {
			return err
		}
		st.held[waitKey] = true
		recordLockHeld(st, ctx, waitKey, start)
	}
	for _, k := range pending {
		if k == waitKey {
			continue
		}
		start := time.Now()
		held, err := tryAdvisoryLock(ctx, tx, k)
		if err != nil {
			return err
		}
		if !held {
			return advisoryTryBusyError(k)
		}
		st.held[k] = true
		recordLockHeld(st, ctx, k, start)
	}
	last := pending[len(pending)-1]
	lastRank, _ := lockRank(last)
	st.maxRank = lastRank
	st.maxKey = last
	st.hasMax = true
	return nil
}

// acquireNewObjectLock takes the lock of an object this transaction has just created (a new session's id): nobody
// else can know the key before the commit, so it cannot deadlock and skips the order check. A later acquire of it in
// the transaction is a no-op; the order of the other locks is unchanged.
func acquireNewObjectLock(q *Request, key string) error {
	if _, err := lockRank(key); err != nil {
		return err
	}
	v, ok := txLockStates.Load(q.tx)
	if !ok {
		return errors.New("acquireNewObjectLock: transaction has no registered lock state")
	}
	st := v.(*txLockState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.held[key] {
		return nil
	}
	held, err := tryAdvisoryLock(q.ctx(), q.tx, key)
	if err != nil {
		return err
	}
	if !held {
		return advisoryBusyError(key)
	}
	st.held[key] = true
	return nil
}

func acquireTxLock(q *Request, keys ...string) error {
	return acquireTxLocks(q.ctx(), q.tx, keys...)
}

func txHasLock(tx pgx.Tx, key string) bool {
	if tx == nil {
		return false
	}
	v, ok := txLockStates.Load(tx)
	if !ok {
		return false
	}
	st := v.(*txLockState)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.held[key]
}

func canAcquireTxLock(tx pgx.Tx, key string) bool {
	if tx == nil {
		return false
	}
	r, err := lockRank(key)
	if err != nil {
		return false
	}
	v, ok := txLockStates.Load(tx)
	if !ok {
		return false
	}
	st := v.(*txLockState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.write {
		return false
	}
	if st.held[key] {
		return true
	}
	return !st.hasMax || r > st.maxRank || (r == st.maxRank && key > st.maxKey)
}

func (e *HTTPError) Error() string   { return e.Msg }
func (e *HTTPError) Is(t error) bool { return e.kind != nil && t == e.kind }

func fail(code int, msg string) error {
	var at [1]uintptr
	runtime.Callers(2, at[:])
	return &HTTPError{Code: code, Msg: msg, at: at[0]}
}

// refusalReason: a short code of why Fleet refused, for a record: the error's own code, else the file, line and function
// that refused. It never holds the message, which may quote what the caller sent.
func refusalReason(err error) string {
	var coded *codedError
	if errors.As(err, &coded) {
		return coded.code
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		return obs.Classify(err)
	}
	if reason, _ := he.extraReason(); reason != "" || he.deliveryReason != "" || he.at == 0 {
		return firstString(he.deliveryReason, reason)
	}
	frame, _ := runtime.CallersFrames([]uintptr{he.at}).Next()
	if strings.HasSuffix(frame.Function, ".init") { // an error of the package itself, such as errNotFound: its message is fixed
		return strings.ReplaceAll(strings.ToLower(he.Msg), " ", "-")
	}
	return fmt.Sprintf("%s:%d %s", filepath.Base(frame.File), frame.Line, frame.Function[strings.LastIndex(frame.Function, "/")+1:])
}

var errNotFound = fail(404, "Not found")

func openStore(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 16
	// Check even recently used connections so pgx can discard a dead backend before application SQL starts.
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return true }
	// JIT compiles a plan to machine code when its estimated cost is high. Coordinator statements are short indexed
	// lookups whose estimates can still be large (FORCE RLS filters, LIMIT over big tables): measured on 1m-history data,
	// the processor's candidate selection ran in 1.2 ms and then spent 124 ms compiling, on every call. Off for every
	// connection of all Store pools; heavy analytics belong to ClickHouse.
	// Appended, so options given in the connection URL still apply.
	cfg.ConnConfig.RuntimeParams["options"] = strings.TrimSpace(cfg.ConnConfig.RuntimeParams["options"] + " -c fleet.project_ids=* -c jit=off")
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = dbTimeoutMillis("FLEET_DB_STATEMENT_TIMEOUT_MS", 120000)
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = dbTimeoutMillis("FLEET_DB_IDLE_TX_TIMEOUT_MS", 30000)
	acquireTimeout := dbTimeout("FLEET_DB_ACQUIRE_TIMEOUT_MS", 5000)
	meter := newStatementMeter()
	cfg.ConnConfig.Tracer = &dbPoolTracer{name: "write", timeout: acquireTimeout, meter: meter}
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	readCfg := cfg.Copy()
	readCfg.ConnConfig.Tracer = &dbPoolTracer{name: "read", timeout: acquireTimeout, meter: meter}
	r, err := pgxpool.NewWithConfig(ctx, readCfg)
	if err != nil {
		p.Close()
		return nil, err
	}
	backgroundCfg := readCfg.Copy()
	backgroundCfg.MaxConns = 4
	backgroundCfg.ConnConfig.Tracer = &dbPoolTracer{name: "background-read", timeout: acquireTimeout, meter: meter}
	background, err := pgxpool.NewWithConfig(ctx, backgroundCfg)
	if err != nil {
		r.Close()
		p.Close()
		return nil, err
	}
	observerCfg := readCfg.ConnConfig.Copy()
	observerCfg.Tracer = nil
	observerCfg.RuntimeParams["statement_timeout"] = strconv.FormatInt(executionLockSampleTimeout.Milliseconds(), 10)
	return &Store{pool: p, readPool: r, backgroundPool: background, meter: meter, lockObserver: executionLockObserver{config: observerCfg}}, nil
}

func (s *Store) Close() {
	if s.backgroundPool != nil {
		s.backgroundPool.Close()
	}
	if s.readPool != nil {
		s.readPool.Close()
	}
	if s.pool != nil {
		s.pool.Close()
	}
}

func retryable(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (pe.Code == "40001" || pe.Code == "40P01")
}

// Callers opt in for synchronous writes and own the accumulated timings.
type storeWriteTimingKey struct{}

type storeWriteTiming struct {
	writeAdmission, writeLock, writeWork, writeSettlement          time.Duration
	writeBackoff, endHooks                                         time.Duration
	writeAttempts, writeBegun, writeCommitted, writeRetries, hooks int
	lockObserver                                                   *executionLockObserver
	lockObservations                                               []executionLockObservation
}

// txLocks runs fn in a transaction holding sorted locks. Every production write to person, person_grant,
// project initial_member or host holds GLOBAL, so authWrites/authGeneration fencing and authPeople/authHosts
// invalidation apply only to writes holding GLOBAL; scoped writes (host polls, messages, receipts, tasks) leave
// the auth cache and shared stream generations untouched.
func (s *Store) txLocks(ctx context.Context, sc *Scope, write bool, locks []string, retry bool, fn func(pgx.Tx) error) error {
	var sorted []string
	var timing *storeWriteTiming
	if write {
		timing, _ = ctx.Value(storeWriteTimingKey{}).(*storeWriteTiming)
		var err error
		sorted, err = sortLocks(locks)
		if err != nil {
			return err
		}
		if slices.Contains(sorted, GLOBAL) {
			s.authMu.Lock()
			s.authWrites++
			s.authGeneration++
			s.authPeople = nil
			s.authHosts = nil
			s.authMu.Unlock()
			defer func() {
				s.authMu.Lock()
				s.authGeneration++
				s.authPeople = nil
				s.authHosts = nil
				s.authWrites--
				s.authMu.Unlock()
			}()
		}
	}
	tryLocks := len(sorted) > 0 && (sorted[0] == GLOBAL || sorted[0] == DISPATCH)
	paired := len(sorted) > 1 && sorted[0] == GLOBAL && sorted[1] == DISPATCH
	pairReentry := false
	var stallBranch workStallBranch
	if paired {
		stallBranch = workStallBranchFrom(ctx)
	}
	for attempt := 0; ; attempt++ {
		var releasePair, releaseGlobal, releaseDispatch func()
		var globalWait, dispatchWait time.Duration
		var dispatchQueued bool
		var err error
		if pairReentry {
			var waited time.Duration
			releasePair, waited, _, err = s.pairedRetryQueue.enter(ctx, "tx.queue-wait.paired-retry")
			if timing != nil {
				timing.writeAdmission += waited
			}
			pairReentry = false
		}
		if err == nil && slices.Contains(sorted, GLOBAL) {
			releaseGlobal, globalWait, _, err = s.globalQueue.enter(ctx, "tx.queue-wait.global")
		}
		if err == nil && slices.Contains(sorted, DISPATCH) {
			releaseDispatch, dispatchWait, _, err = s.dispatchQueue.admit(ctx, "tx.queue-wait.dispatch", releaseGlobal != nil)
			if err == nil && releaseDispatch == nil {
				dispatchQueued = true
				err = writeAdmissionBusy{advisoryBusyError(DISPATCH)}
			}
		}
		release := func() {
			if releaseDispatch != nil {
				releaseDispatch()
			}
			if releaseGlobal != nil {
				releaseGlobal()
			}
			if releasePair != nil {
				releasePair()
			}
		}
		if timing != nil {
			timing.writeAdmission += globalWait + dispatchWait
		}
		if err != nil {
			release()
		} else {
			err = s.once(ctx, sc, write, sorted, tryLocks, timing, globalWait, stallBranch, release, func(tx pgx.Tx) error {
				if releasePair != nil {
					releasePair()
					releasePair = nil
				}
				return fn(tx)
			})
		}
		var busy writeAdmissionBusy
		if errors.As(err, &busy) {
			// The probe has settled and released its local slots. Wait for the busy
			// lock alone, then acquire the original set in order before writing.
			waitCtx := ctx
			start := time.Now()
			key := string(busy.advisoryBusyError)
			if timing != nil {
				// The empty transaction contributes admission time, never a committed write.
				waitCtx = context.WithValue(ctx, storeWriteTimingKey{}, (*storeWriteTiming)(nil))
			}
			switch key {
			case GLOBAL:
				err = s.waitSharedLock(waitCtx, key, &s.globalDBWait, "tx.queue-wait.advisory-global")
			case DISPATCH:
				if dispatchQueued {
					var turn func()
					turn, _, _, err = s.dispatchQueue.enter(waitCtx, "tx.queue-wait.dispatch")
					if err == nil {
						turn()
					}
				} else {
					err = s.waitSharedLock(waitCtx, key, &s.dispatchDBWait, "tx.queue-wait.advisory-dispatch")
				}
			default:
				err = s.txLocks(waitCtx, nil, true, []string{key}, retry, func(pgx.Tx) error { return nil })
			}
			if timing != nil {
				timing.writeAdmission += time.Since(start)
			}
			if err == nil {
				pairReentry = paired && (key == GLOBAL || key == DISPATCH)
				continue
			}
		}
		if err == nil || !retry || !retryable(err) {
			return err
		}
		var start time.Time
		if timing != nil {
			timing.writeRetries++
			start = time.Now()
		}
		delay := time.NewTimer(time.Duration(rand.Float64() * float64(min(200, 5<<min(attempt, 6))) * float64(time.Millisecond)))
		var cancelErr error
		select {
		case <-ctx.Done():
			delay.Stop()
			cancelErr = ctx.Err()
		case <-delay.C:
		}
		if timing != nil {
			timing.writeBackoff += time.Since(start)
		}
		if cancelErr != nil {
			return cancelErr
		}
	}
}

// A shared lock miss waits in its own lane. Only its head checks out a connection,
// and no write or paired-retry admission is occupied while PostgreSQL blocks it.
func (s *Store) waitSharedLock(ctx context.Context, key string, queue *transactionQueue, spanName string) error {
	release, _, _, err := queue.enter(ctx, spanName)
	if err != nil {
		return err
	}
	return s.once(ctx, nil, true, []string{key}, false, nil, 0, "", release, func(pgx.Tx) error { return nil })
}

func (s *Store) once(ctx context.Context, sc *Scope, write bool, sortedLocks []string, tryLocks bool, timing *storeWriteTiming, globalWait time.Duration, stallBranch workStallBranch, release func(), fn func(pgx.Tx) error) error {
	// A panic still rolls back through BeginTxFunc before releasing local admission.
	defer func() {
		if release != nil {
			release()
		}
	}()
	opts := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	if !write {
		opts = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	}
	var t pgx.Tx
	label := writeOperation(ctx)
	var active *string
	var backend executionLockBackend
	endOperation := func() {
		if active != nil {
			// The pool can reuse this backend as soon as pgx settles.
			s.lockObserver.active.CompareAndDelete(backend, active)
			active = nil
		}
	}
	defer endOperation()
	pool := s.pool
	if !write && s.readPool != nil {
		pool = s.readPool
		if s.backgroundPool != nil && ctx.Value(backgroundReadKey{}) == true {
			pool = s.backgroundPool
		}
	}
	ctx, deliveryDB := deliverySpan(ctx, "db")
	_, begin := deliverySpan(ctx, "db-begin")
	// BeginTxFunc enters its callback only after the pool returns a connection
	// and PostgreSQL acknowledges BEGIN.
	switch pool {
	case s.backgroundPool:
		begin.Set("fleet.pool", "background-read")
	case s.readPool:
		begin.Set("fleet.pool", "read")
	default:
		begin.Set("fleet.pool", "write")
	}
	var admissionStart, workEnd time.Time
	var stallCallbackEnd time.Time
	if timing != nil {
		timing.writeAttempts++
		admissionStart = time.Now()
	}
	watchAdmission := telegramWatchAdmission(ctx, sortedLocks)
	var watchWork *obs.Span
	var watchCommitStart time.Time
	var spendAdmission *obs.Span
	var spendTiming *spendReadAdmission
	txCtx := ctx
	if !write && ctx.Value(dbPoolOperationKey{}) == "spend_summary" && obs.From(ctx) != nil {
		txCtx, spendAdmission = obs.Start(ctx, "spend_summary.admission", obs.KindInternal)
		spendTiming = &spendReadAdmission{}
		txCtx = context.WithValue(txCtx, spendAdmissionKey{}, spendTiming)
	}
	err := pgx.BeginTxFunc(txCtx, pool, opts, func(tx pgx.Tx) error {
		if spendTiming != nil && !spendTiming.checkoutEnd.IsZero() {
			_, span := obs.StartAt(txCtx, "spend_summary.begin", obs.KindInternal, spendTiming.checkoutEnd)
			span.End(nil)
		}
		if timing != nil {
			workStart, lockBefore := time.Now(), timing.writeLock
			timing.writeBegun++
			timing.writeAdmission += workStart.Sub(admissionStart)
			defer func() {
				workEnd = time.Now()
				timing.writeWork += workEnd.Sub(workStart) - (timing.writeLock - lockBefore)
			}()
		}
		begin.End(nil)
		t = tx
		if write {
			backend = executionLockBackendOf(tx.Conn())
			if backend.address != "" {
				active = &label
				s.lockObserver.active.Store(backend, active)
			}
		}
		state := &txLockState{write: write, held: map[string]bool{}, globalWait: globalWait, deliveryDB: deliveryDB}
		txLockStates.Store(tx, state)
		q := db.New(tx)
		// A read transaction holds the snapshot of its first statement. That statement also takes the transaction's copy
		// of pg_stat_activity, so the copy is as old as the snapshot and the stream horizon (stream.go, since) lists
		// every xid of another database that was running then. A later copy missed one that ended in between.
		// Background reads leave the copy to the shared feed (runFeed). Live indices and stored-result reads only read
		// retained facts and never ask for a stream horizon, so their transactions can skip the backend activity scan.
		scoped := false
		opName, _ := ctx.Value(dbPoolOperationKey{}).(string)
		if !write && opName != liveIndicesOperation && opName != resultBytesRoute {
			var err error
			if sc != nil {
				var scope *obs.Span
				if spendAdmission != nil {
					_, scope = obs.Start(txCtx, "spend_summary.rls-setup", obs.KindInternal)
				}
				err = q.TxSetScopeFirstRead(ctx, db.TxSetScopeFirstReadParams{ProjectIds: sc.ProjectIDs, Person: sc.Person})
				scope.End(err)
				scoped = true
			} else if ctx.Value(backgroundTxKey{}) == nil {
				err = q.StreamActivityCopy(ctx)
			}
			if err != nil {
				return err
			}
		}
		if a, _ := ctx.Value(actorKey{}).(string); a != "" {
			if err := q.TxSetActor(ctx, a); err != nil {
				return err
			}
		}
		if sc != nil && !scoped {
			var scope *obs.Span
			if spendAdmission != nil {
				_, scope = obs.Start(txCtx, "spend_summary.rls-setup", obs.KindInternal)
			}
			err := q.TxSetScope(ctx, db.TxSetScopeParams{ProjectIds: sc.ProjectIDs, Person: sc.Person})
			scope.End(err)
			if err != nil {
				return err
			}
		}
		if show, _ := ctx.Value(showDeletedKey{}).(bool); show {
			if err := q.TxShowDeleted(ctx, "on"); err != nil {
				return err
			}
		}
		if write && len(sortedLocks) > 0 {
			// Keep lock admission separate from transaction work and preserve the shared-lock span names.
			var name string
			switch sortedLocks[0] {
			case GLOBAL:
				name = "tx.lock-wait.global"
			case DISPATCH:
				name = "tx.lock-wait.dispatch"
			default:
				if ctx.Value(phaseKey{}) != nil && obs.From(ctx) != nil {
					name = "tx.lock-wait.entity"
				}
			}
			var span *obs.Span
			if name != "" {
				_, span = obs.Start(ctx, name, obs.KindInternal)
			}
			endAdmission := phase(ctx, "write.lock-admission")
			err := acquireTxLocksMode(ctx, tx, tryLocks, sortedLocks...)
			endAdmission()
			var busy advisoryBusyError
			if tryLocks && errors.As(err, &busy) {
				if span != nil {
					span.Outcome = obs.Refused
				}
				span.End(nil)
				return writeAdmissionBusy{busy}
			}
			span.End(err)
			if err != nil {
				return err
			}
		}
		if watchAdmission != nil {
			watchAdmission.End(nil)
			_, watchWork = obs.Start(ctx, "telegram.watch.tx-work", obs.KindCheck)
		}
		spendAdmission.End(nil)
		cbErr := fn(tx)
		if stallBranch != "" {
			stallCallbackEnd = time.Now()
		}
		if watchWork != nil && cbErr == nil {
			watchCommitStart = time.Now()
		}
		return cbErr
	})
	settledAt := time.Now()
	release()
	release = nil
	spendAdmission.End(err)
	endOperation()
	if !watchCommitStart.IsZero() {
		telegramWatchRecordCtx(ctx, telegramWatchTxCommit, watchCommitStart, err)
	}
	if timing != nil {
		if workEnd.IsZero() {
			timing.writeAdmission += time.Since(admissionStart)
		} else {
			timing.writeSettlement += time.Since(workEnd)
		}
		if err == nil {
			timing.writeCommitted++
		}
	}
	watchAdmission.End(err)
	watchWork.End(err)
	begin.End(err)
	deliveryDB.End(err)
	if t != nil {
		if v, ok := txLockStates.LoadAndDelete(t); ok {
			st := v.(*txLockState)
			st.mu.Lock()
			globalAt, globalCaller, globalWait, globalExecution := st.globalHeldAt, st.globalCaller, st.globalWait, st.globalExecution
			dispatchAt, dispatchCaller := st.dispatchHeldAt, st.dispatchCaller
			signalReads, signalRead := st.workStallSignalReads, st.workStallSignalRead
			st.mu.Unlock()
			if !globalAt.IsZero() {
				recordTaskLifecycleGlobalHold(ctx, globalAt, settledAt, err)
				if held := settledAt.Sub(globalAt); held > globalHoldLogThreshold {
					logCtx := ctx
					if stallBranch != "" {
						hold := measureWorkStallHold(stallBranch, globalAt, dispatchAt, stallCallbackEnd, settledAt, signalReads, signalRead)
						logCtx = context.WithValue(ctx, workStallHoldKey{}, hold)
					}
					logGlobalHold(logCtx, globalCaller, globalExecution, held, globalWait, err)
				}
			}
			if !dispatchAt.IsZero() {
				if held := settledAt.Sub(dispatchAt); held > dispatchHoldLogThreshold {
					logDispatchHold(dispatchCaller, held, err)
				}
			}
		}
	}
	if hooks, _ := endHooks.LoadAndDelete(t); hooks != nil {
		callbacks := *hooks.(*[]func(bool))
		var start time.Time
		if timing != nil {
			start = time.Now()
		}
		for _, h := range callbacks {
			h(err == nil)
		}
		if timing != nil {
			timing.endHooks += time.Since(start)
			timing.hooks += len(callbacks)
		}
	}
	if t == nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fail(http.StatusServiceUnavailable, "Database transaction admission timed out")
	}
	return err
}

// endHooks: effects outside the database (files) registered by onEnd, keyed by their transaction.
var endHooks sync.Map

// onEnd runs fn when tx has ended, in the caller's goroutine: committed true only after a confirmed commit. A retried
// attempt ends with committed false before the next attempt runs.
func onEnd(tx pgx.Tx, fn func(committed bool)) {
	v, _ := endHooks.LoadOrStore(tx, &[]func(bool){})
	hooks := v.(*[]func(bool))
	*hooks = append(*hooks, fn)
}

// migrateLocked runs a step under GLOBAL, so concurrent starts apply it once.
func migrateLocked(ctx context.Context, conn *pgx.Conn, isolation pgx.TxIsoLevel, fn func(q *db.Queries, tx pgx.Tx) error) error {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: isolation})
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationCancelTimeout)
		defer cancel()
		_ = tx.Rollback(cleanupCtx)
	}()
	q := db.New(tx)
	if err := q.AdvisoryXactLock(ctx, GLOBAL); err != nil {
		return err
	}
	if err := fn(q, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// unscoped runs fn with the transaction's row scope widened to '*' and restores the person's scope after it:
// the coordinator's own host and account choice inside a person's request sees every row,
// and filters in code (people-access §2).
func unscoped[T any](q *Request, fn func() (T, error)) (T, error) {
	return unscopedFrom(q, func() (db.TxScopeRow, error) { return q.db().TxScope(q.ctx()) }, fn)
}

// unscopedFrom can reuse the saved scope when each step starts in the same transaction scope.
func unscopedFrom[T any](q *Request, savedScope func() (db.TxScopeRow, error), fn func() (T, error)) (T, error) {
	var zero T
	if q.tx == nil || q.person == nil || requestDatabaseScope(q) == nil {
		return fn()
	}
	was, err := savedScope()
	if err != nil {
		return zero, err
	}
	if err := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: "*", Person: ""}); err != nil {
		return zero, err
	}
	out, err := fn()
	if rerr := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: was.ProjectIds, Person: was.Person}); rerr != nil && err == nil {
		err = rerr
	}
	return out, err
}

// Helpers of connections, pipelines and Lab: background requests, transactions, typed rows.

// runningApp: the running coordinator, set at start (background work and snapshot publishing need the store).
var runningApp *App

func labDir() string { return envDir("FLEET_LAB_DIRECTORY", "config/lab") }

func ownerEmailOf(a *App) string {
	for _, p := range a.peopleSnapshot().list() {
		if p.Owner {
			return p.Email
		}
	}
	return "owner"
}

// director: the request person, else the owner (timers, hosts).
func directorOf(q *Request) string {
	if q.person != nil {
		return q.person.Email
	}
	return ownerEmailOf(q.app)
}

// backgroundRequest: a request value for background work (no person: the coordinator's own scope).
func backgroundRequest(ctx context.Context, a *App, tx pgx.Tx) *Request {
	hr, _ := http.NewRequestWithContext(ctx, "POST", "/", nil)
	return &Request{r: hr, tx: tx, app: a}
}

// scopedRequest: a request value for non-HTTP callers acting under p's scope (stream, uploads).
func scopedRequest(ctx context.Context, a *App, p *Person) *Request {
	q := backgroundRequest(ctx, a, nil)
	q.person = p
	return q
}

// askRow inserts one question; returns its id. data is a struct of the question's data fields (nil: none).
func askRow(q *Request, kind, text string, projectID any, options any, askedBy string, data any) (string, error) {
	id := newID()
	var opts []byte
	if options != nil {
		opts = jsonBytes(options)
	}
	d := []byte("{}")
	if data != nil {
		d = jsonBytes(data)
	}
	var project *string
	if p, ok := projectID.(string); ok {
		project = &p
	}
	err := q.db().QuestionAsk(q.ctx(), db.QuestionAskParams{ID: id, Kind: db.QuestionKind(kind), ProjectID: project, Text: text, Options: opts, AskedBy: &askedBy, Data: d})
	return id, err
}

// executionTime accepts a time.Time directly or converts millisecond epochs via msTime.
func executionTime(v any) any {
	if t, ok := v.(time.Time); ok {
		return t.UTC()
	}
	return msTime(v)
}

// insertExecution inserts a typed execution row unless its id or request_id exists. v is the caller's record of it
// (executionNew names the fields read).
func insertExecution(q *Request, v any, from starter) (bool, error) {
	x, err := asT[executionNew](v)
	if err != nil {
		return false, err
	}
	parent := firstString(x.ParentExecutionID, x.PipelineStepID, x.PipelineRunID)
	if x.BotID == "" {
		if x.BotID, err = executionBotAttr(q, parent, x.SessionID); err != nil {
			return false, err
		}
	}
	data, traceErr := executionTraceData(q, parent, x.Data)
	if traceErr != nil {
		return false, traceErr
	}
	row := executionRow(x)
	row.Data = jsonBytes(data)
	return executionInsert(q, row, from)
}

// writeConnectionCost upserts the connection_cost total and measured duration of one tool_run.
func writeConnectionCost(q *Request, id string, cost any) error {
	if kind, err := lockExecutionForTotals(q, id); err != nil || kind == "" {
		return err
	}
	basis := "measured"
	var c []byte
	if cost == nil {
		basis = "unavailable"
	} else {
		c = jsonBytes(cost)
	}
	return q.db().ConnectionCostWrite(q.ctx(), db.ConnectionCostWriteParams{Cost: c, Basis: basis, ID: id})
}
