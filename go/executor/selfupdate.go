package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
)

// Self-update (docs/designs/fleet-self-update.md, sections 4 and 5): the executor's version, release defaults for its
// environment, and <data dir>/update/update.json, the file fleet-update reads.

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

const defaultCoordinatorURL = "https://fleet.ufobe.com"

// envOr: the environment value, else the release default.
func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func defaultDataDir() string {
	home, _ := os.UserHomeDir()
	return dataDirIn(home)
}

// dataDirIn is the executor's default data folder under a home folder.
func dataDirIn(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Fleet", "executor")
	}
	return filepath.Join(home, ".local", "state", "fleet", "executor")
}

func defaultSecretFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "fleet", "host-secret")
}

// releaseDefaults: config/executor-defaults.json of the running release, read once.
var releaseDefaults = sync.OnceValue(func() (d struct {
	StoreEndpointHosts []string `json:"storeEndpointHosts"`
}) {
	exe, err := os.Executable()
	if err != nil {
		return d
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "config", "executor-defaults.json")); err == nil {
		json.Unmarshal(b, &d)
	}
	return d
})

// storeEndpointHosts: FLEET_STORE_ENDPOINT_HOSTS (comma-separated), else the release default.
func storeEndpointHosts() []string {
	if v := os.Getenv("FLEET_STORE_ENDPOINT_HOSTS"); v != "" {
		return strings.Split(v, ",")
	}
	return releaseDefaults().StoreEndpointHosts
}

// updateSignal is update.json (contracts/host-files.schema.json, the type fleet-update reads); written only when a value
// other than at changes, durably (temp file, then rename).
type updateSignal = contract.UpdateSignal

// lastSignal is the update.json content last written. signalMu guards it and nothing else: no file call ever runs
// under signalMu, so the poll, which reads lastSignal under it, never waits on a slow or hung disk.
var lastSignal *updateSignal
var signalMu sync.Mutex

// writeUpdateSignal: one writer at a time (signalWriteCall in the poll path; tests call it directly and in sequence).
func writeUpdateSignal(root string, s updateSignal) error {
	signalMu.Lock()
	l := lastSignal
	signalMu.Unlock()
	if l != nil && l.HostId == s.HostId && l.AutoUpdate == s.AutoUpdate && l.Running == s.Running && l.PollOk == s.PollOk && sameStr(l.PollError, s.PollError) && sameStr(l.RestartTarget, s.RestartTarget) &&
		(l.Target == nil) == (s.Target == nil) && (l.Target == nil || *l.Target == *s.Target) {
		return nil
	}
	s.At = time.Now().UTC().Format(time.RFC3339)
	if err := writeSignalFile(root, s); err != nil {
		return err
	}
	signalMu.Lock()
	lastSignal = &s
	signalMu.Unlock()
	return nil
}

func writeSignalFile(root string, s updateSignal) error {
	dir := filepath.Join(root, "update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(s)
	tmp := filepath.Join(dir, "update.json.tmp-"+strconv.Itoa(os.Getpid()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, "update.json"))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// pollSignal classifies one poll answer: pollOk on 200; pollError "network" for a connection error, timeout or an edge
// redirect, "http-<status>" otherwise.
func pollSignal(a answer) (ok bool, perr string) {
	switch {
	case a.kind == answerOK:
		return true, ""
	case a.status == 0 || a.kind == answerEdge && a.status >= 300 && a.status < 400:
		return false, "network"
	}
	return false, "http-" + strconv.Itoa(a.status)
}

// pollFields: pollSignal as the pollOk and pollError fields of update.json (pollError absent on success).
func pollFields(a answer) (bool, *string) {
	ok, perr := pollSignal(a)
	if perr == "" {
		return ok, nil
	}
	return ok, &perr
}

// localUpdateState: <data dir>/update/update-state.json (written by fleet-update), empty when unavailable.
func localUpdateState(root string) contract.UpdateStateFile {
	var st struct {
		Last               *contract.UpdateResult `json:"last"`
		FirstExecutorProbe json.RawMessage        `json:"firstExecutorProbe"`
	}
	b, err := os.ReadFile(filepath.Join(root, "update", "update-state.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return contract.UpdateStateFile{}
	}
	out := contract.UpdateStateFile{Last: st.Last}
	var probe contract.ExecutorProbeEvidence
	if json.Unmarshal(st.FirstExecutorProbe, &probe) == nil && probe.Outcome.Valid() {
		out.FirstExecutorProbe = &probe
	}
	return out
}

func commandPollOutcome(a answer) string {
	switch {
	case a.kind == answerOK:
		return "ok"
	case a.timeout:
		return "timeout"
	case a.status == 0:
		return "transport-error"
	case a.kind == answerEdge:
		return "edge"
	case a.kind == answerRetry:
		return "retryable-http"
	default:
		return "refused"
	}
}

// selftest: no network; an in-memory journal opens and the harness table is loaded.
func selftest([]string) error {
	db, err := openJournal(":memory:")
	if err != nil {
		return err
	}
	db.Close()
	if len(Harnesses) == 0 {
		return errors.New("no harnesses loaded")
	}
	fmt.Printf("fleet-executor %s: selftest ok\n", version)
	return nil
}

func sameStr(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func (e *executor) drainedExecTarget() string {
	if e.readinessWork != nil || !e.updateDrain.CanSelfExec() {
		return ""
	}
	return selfExecTarget()
}

// updateIdle reads one journal snapshot, including terminal receipts which
// still need delivery. The process loop reaps orphaned launches during drain.
// Best-effort telemetry cannot hold the drain, nor can a row with a server
// error or timeout of its own (last_individual_retry) or the rows behind it in
// its execution: the next executor sends them.
func (e *executor) updateIdle(ctx context.Context) (string, error) {
	var blocker string
	err := e.db.QueryRowContext(ctx, `WITH work AS MATERIALIZED (SELECT rowid AS id, route, body, last_individual_retry AS retry FROM outbox WHERE route<>?)
		SELECT COALESCE(
			(SELECT `+commandDrainLabel+` FROM commands c WHERE c.terminal=0 LIMIT 1),
			(SELECT 'launch ' || execution FROM launches LIMIT 1),
			(SELECT 'outbox delivery ' || o.id || ' to ' || o.route FROM work o WHERE NOT EXISTS(SELECT 1 FROM work f WHERE f.retry<>'' AND (f.id=o.id
				OR f.id<o.id AND CASE WHEN json_valid(f.body) AND json_valid(o.body) THEN json_extract(f.body,'$.executionId')=json_extract(o.body,'$.executionId') END)) LIMIT 1),
			(`+transferDrainBlocker+`), '')`, spansRoute).Scan(&blocker)
	return blocker, err
}

const commandDrainLabel = `COALESCE(json_extract(c.body,'$.kind'), 'open') || ' command ' || c.id`
const transferDrainBlocker = `SELECT 'required ' || kind || ' transfer ' || id FROM transfers
	WHERE state IN ('queued','running') AND COALESCE(json_extract(body,'$.required'),1)=1 LIMIT 1`

// activateIdle is readiness for in-place replacement of the poller. Runs live in detached workers, and the next
// poller reattaches each launch whose worker holds its lock (reconcileProcesses), so a running turn does not hold the
// update. What a restart would lose still holds it: an open command with no launch (it is still being prepared), a
// launch without its command or without a live worker (the process loop reaps or finishes it first), and a required
// transfer that exists at the check. Outbox rows are durable and the next poller delivers them; so is a transfer a
// run queues between the check and the replacement, which resumes from its journal row. The lock probe runs on the
// drain goroutine and holds a free lock for an instant; a start is inside Gate.active until its worker has the lock.
func (e *executor) activateIdle(ctx context.Context) (string, error) {
	var blocker string
	if err := e.db.QueryRowContext(ctx, `SELECT COALESCE(
			(SELECT `+commandDrainLabel+` FROM commands c WHERE c.terminal=0
				AND NOT EXISTS(SELECT 1 FROM launches l WHERE l.execution=json_extract(c.body,'$.executionId')) LIMIT 1),
			(SELECT 'launch ' || l.execution || ' (command missing)' FROM launches l
				WHERE NOT EXISTS(SELECT 1 FROM commands c WHERE c.id=l.command) LIMIT 1),
			(`+transferDrainBlocker+`), '')`).Scan(&blocker); err != nil || blocker != "" {
		return blocker, err
	}
	rs, err := e.db.QueryContext(ctx, "SELECT execution FROM launches")
	if err != nil {
		return "", err
	}
	var executions []string
	for rs.Next() {
		var x string
		if err := rs.Scan(&x); err != nil {
			rs.Close()
			return "", err
		}
		executions = append(executions, x)
	}
	if err := rs.Close(); err != nil {
		return "", err
	}
	if err := rs.Err(); err != nil {
		return "", err
	}
	for _, x := range executions {
		if alive, _ := workerLockAlive(workerDirFor(e.root, x)); !alive {
			return "launch " + x + " (worker unconfirmed)", nil
		}
	}
	return "", nil
}

type drainLaunchProblem struct {
	execution string
	detail    string
}

// Both sockets serialize attempts through the same gate. A launch must
// be abandoned before the grace starts and still abandoned at expiry.
func (e *executor) observeLaunchDrain(ctx context.Context) func(context.Context, bool) {
	// Leave time for the updater's two-second drain acknowledgement deadline.
	sample, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	start, err := e.drainingOrphans(sample)
	return func(ctx context.Context, expired bool) {
		e.finishLaunchDrain(ctx, start, err, expired)
	}
}

func (e *executor) drainingOrphans(ctx context.Context) ([]orphanedLaunch, error) {
	launches, err := e.orphanedLaunches(ctx, e.db)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(launches, func(l orphanedLaunch) bool {
		alive, err := workerLockAlive(workerDirFor(e.root, l.execution))
		return alive || err != nil && !errors.Is(err, os.ErrNotExist)
	}), nil
}

func (e *executor) finishLaunchDrain(ctx context.Context, start []orphanedLaunch, startErr error, expired bool) {
	if !expired {
		e.drainLaunchAttempts = nil
		e.drainLaunchProblems.Store(&[]drainLaunchProblem{})
		return
	}
	launches, err := e.drainingOrphans(ctx)
	if startErr != nil || err != nil {
		e.drainLaunchAttempts = nil
		return
	}
	started := make(map[string]bool, len(start))
	for _, l := range start {
		started[l.execution] = true
	}
	slices.SortFunc(launches, func(a, b orphanedLaunch) int { return strings.Compare(a.execution, b.execution) })
	const attempts = 3
	next := make(map[string]int)
	var problems []drainLaunchProblem
	for _, launch := range launches {
		if !started[launch.execution] {
			continue
		}
		n := min(attempts, e.drainLaunchAttempts[launch.execution]+1)
		next[launch.execution] = n
		if n == attempts {
			detail := fmt.Sprintf("Launch %s still blocks the executor update after three drain timeouts. %s", launch.execution, e.launchDrainDetail(ctx, launch))
			problems = append(problems, drainLaunchProblem{execution: launch.execution, detail: detail})
		}
	}
	e.drainLaunchAttempts = next
	if len(problems) == 0 {
		e.drainLaunchProblems.Store(nil)
	} else {
		e.drainLaunchProblems.Store(&problems)
	}
}

func (e *executor) launchDrainDetail(ctx context.Context, l orphanedLaunch) string {
	wdir := workerDirFor(e.root, l.execution)
	type recordedProcess struct {
		pid   int
		id    string
		group bool
	}
	recorded := make(map[recordedProcess]bool)
	owned, ownedErr := workerPIDLines(filepath.Join(wdir, "owned.jsonl"))
	mcp, mcpErr := workerPIDLines(filepath.Join(wdir, "mcp_groups.jsonl"))
	incomplete := (ownedErr != nil && !errors.Is(ownedErr, os.ErrNotExist)) ||
		(mcpErr != nil && !errors.Is(mcpErr, os.ErrNotExist))
	for pid, id := range owned {
		recorded[recordedProcess{pid, id, false}] = true
	}
	for pid, id := range mcp {
		recorded[recordedProcess{pid, id, true}] = true
	}
	rows, err := e.db.QueryContext(ctx, `SELECT pid, identity, 0 FROM owned WHERE execution=?
		UNION ALL SELECT pid, identity, 1 FROM mcp_groups WHERE execution=?`, l.execution, l.execution)
	if err != nil {
		incomplete = true
	} else {
		for rows.Next() {
			var p recordedProcess
			if err := rows.Scan(&p.pid, &p.id, &p.group); err != nil {
				incomplete = true
				continue
			}
			recorded[p] = true
		}
		if err := rows.Close(); err != nil || rows.Err() != nil {
			incomplete = true
		}
	}
	// Finish reading the journal before checking processes. Share one fallback
	// snapshot across all unresolved identities and keep that scan off SQLite.
	snapshot := sync.OnceValues(processes)
	blocked := make(map[int]bool)
	var groupReused bool
	for p := range recorded {
		if p.pid == l.group && !p.group && !groupReused {
			groupReused = processGroupReused(l.group, p.id)
		}
		if p.pid > 0 && (p.id == "" || !goneWithSnapshot(p.pid, p.id, snapshot) || p.group && !errors.Is(syscall.Kill(-p.pid, 0), syscall.ESRCH)) {
			blocked[p.pid] = true
		}
	}
	pids := make([]int, 0, len(blocked))
	for pid := range blocked {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	var detail string
	if l.group > 0 && !groupReused && !errors.Is(syscall.Kill(-l.group, 0), syscall.ESRCH) {
		detail = fmt.Sprintf("Process group %d remains unresolved. ", l.group)
	}
	if len(pids) == 0 {
		if incomplete {
			return detail + "Recorded PID details unavailable."
		}
		return detail + "No recorded PID could be confirmed as blocking."
	}
	if incomplete {
		detail += "Some recorded PID details are unavailable. "
	}
	return detail + fmt.Sprintf("Unresolved PIDs %v.", pids)
}

func (e *executor) updateDrainBlocker(ctx context.Context, db *sql.DB) *string {
	if db == nil {
		return nil
	}
	detail := ""
	ctx, cancel := context.WithTimeout(ctx, journalReadTimeout)
	defer cancel()
	if reports := e.drainLaunchProblems.Load(); reports == nil {
		// After a poller restart the timeout count is unknown. An orphan
		// still present must not clear the previous poller's Problem.
		var orphan bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM launches l LEFT JOIN commands c ON c.id=l.command
			WHERE c.id IS NULL OR c.terminal=1)`).Scan(&orphan); err != nil || orphan {
			return nil
		}
	} else if len(*reports) > 0 {
		launches, err := e.orphanedLaunches(ctx, db)
		if err != nil {
			return nil
		}
		remaining := make(map[string]bool, len(launches))
		for _, l := range launches {
			remaining[l.execution] = true
		}
		var details []string
		for _, report := range *reports {
			if remaining[report.execution] {
				details = append(details, report.detail)
			}
		}
		detail = strings.Join(details, "\n")
	}
	return &detail
}
