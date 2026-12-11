package main

import (
	"context"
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

var lastSignal *updateSignal
var signalMu sync.Mutex

func writeUpdateSignal(root string, s updateSignal) error {
	if l := lastSignal; l != nil && l.HostId == s.HostId && l.AutoUpdate == s.AutoUpdate && l.Running == s.Running && l.PollOk == s.PollOk && sameStr(l.PollError, s.PollError) && sameStr(l.RestartTarget, s.RestartTarget) &&
		(l.Target == nil) == (s.Target == nil) && (l.Target == nil || *l.Target == *s.Target) {
		return nil
	}
	s.At = time.Now().UTC().Format(time.RFC3339)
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
		return err
	}
	lastSignal = &s
	return nil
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
	if !e.updateDrain.CanSelfExec() {
		return ""
	}
	return selfExecTarget()
}

// updateIdle reads one journal snapshot, including terminal receipts which
// still need delivery. The process loop reaps orphaned launches during drain.
// Best-effort telemetry cannot hold the drain.
func (e *executor) updateIdle(ctx context.Context) (bool, error) {
	var busy bool
	err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands WHERE terminal=0)
		OR EXISTS(SELECT 1 FROM launches)
		OR EXISTS(SELECT 1 FROM outbox WHERE route<>?)
		OR EXISTS(SELECT 1 FROM transfers WHERE state IN ('queued','running') AND COALESCE(json_extract(body,'$.required'),1)=1)`, contract.RouteSpans.Path).Scan(&busy)
	return !busy, err
}

// activateIdle is readiness for in-place replacement of the poller. Runs live in detached workers, and the next
// poller reattaches each launch whose worker holds its lock (reconcileProcesses), so a running turn does not hold the
// update. What a restart would lose still holds it: an open command with no launch (it is still being prepared), a
// launch without its command or without a live worker (the process loop reaps or finishes it first), and a required
// transfer that exists at the check. Outbox rows are durable and the next poller delivers them; so is a transfer a
// run queues between the check and the replacement, which resumes from its journal row. The lock probe runs on the
// drain goroutine and holds a free lock for an instant; a start is inside Gate.active until its worker has the lock.
func (e *executor) activateIdle(ctx context.Context) (bool, error) {
	var busy bool
	if err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands c WHERE c.terminal=0
			AND NOT EXISTS(SELECT 1 FROM launches l WHERE l.execution=json_extract(c.body,'$.executionId')))
		OR EXISTS(SELECT 1 FROM launches l WHERE NOT EXISTS(SELECT 1 FROM commands c WHERE c.id=l.command))
		OR EXISTS(SELECT 1 FROM transfers WHERE state IN ('queued','running') AND COALESCE(json_extract(body,'$.required'),1)=1)`).Scan(&busy); err != nil || busy {
		return false, err
	}
	rs, err := e.db.QueryContext(ctx, "SELECT execution FROM launches")
	if err != nil {
		return false, err
	}
	var executions []string
	for rs.Next() {
		var x string
		if err := rs.Scan(&x); err != nil {
			rs.Close()
			return false, err
		}
		executions = append(executions, x)
	}
	if err := rs.Close(); err != nil {
		return false, err
	}
	for _, x := range executions {
		if alive, _ := workerLockAlive(workerDirFor(e.root, x)); !alive {
			return false, nil
		}
	}
	return true, nil
}

type drainLaunchProblem struct {
	execution string
	detail    string
}

// Count completed grace periods, not readiness checks or ordinary work.
// Both sockets serialize their result callbacks through the same gate.
func (e *executor) observeLaunchDrain(ctx context.Context, expired bool) {
	if !expired {
		e.drainLaunchAttempts = nil
		e.drainLaunchProblem.Store(&drainLaunchProblem{})
		return
	}
	launches, err := e.orphanedLaunches()
	if err != nil {
		e.drainLaunchAttempts = nil
		return
	}
	slices.SortFunc(launches, func(a, b orphanedLaunch) int { return strings.Compare(a.execution, b.execution) })
	const attempts = 3
	next := make(map[string]int)
	var problem *drainLaunchProblem
	for _, launch := range launches {
		if alive, _ := workerLockAlive(workerDirFor(e.root, launch.execution)); alive {
			continue
		}
		n := min(attempts, e.drainLaunchAttempts[launch.execution]+1)
		next[launch.execution] = n
		if n == attempts && problem == nil {
			detail, err := e.launchDrainDetail(ctx, launch)
			if err != nil {
				return
			}
			problem = &drainLaunchProblem{execution: launch.execution, detail: detail}
		}
	}
	e.drainLaunchAttempts = next
	e.drainLaunchProblem.Store(problem)
}

func (e *executor) launchDrainDetail(ctx context.Context, l orphanedLaunch) (string, error) {
	wdir := workerDirFor(e.root, l.execution)
	type recordedProcess struct {
		pid   int
		id    string
		group bool
	}
	recorded := make(map[recordedProcess]bool)
	for pid, id := range readWorkerPIDLines(filepath.Join(wdir, "owned.jsonl")) {
		recorded[recordedProcess{pid, id, false}] = true
	}
	for pid, id := range readWorkerPIDLines(filepath.Join(wdir, "mcp_groups.jsonl")) {
		recorded[recordedProcess{pid, id, true}] = true
	}
	rows, err := e.db.QueryContext(ctx, `SELECT pid, identity, 0 FROM owned WHERE execution=?
		UNION ALL SELECT pid, identity, 1 FROM mcp_groups WHERE execution=?`, l.execution, l.execution)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var p recordedProcess
		if err := rows.Scan(&p.pid, &p.id, &p.group); err != nil {
			return "", err
		}
		recorded[p] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	// Finish reading the journal before checking processes. Share one fallback
	// snapshot across all unresolved identities and keep that scan off SQLite.
	snapshot := sync.OnceValues(processes)
	blocked := make(map[int]bool)
	for p := range recorded {
		if p.pid > 0 && (p.id == "" || !goneWithSnapshot(p.pid, p.id, snapshot) || p.group && !errors.Is(syscall.Kill(-p.pid, 0), syscall.ESRCH)) {
			blocked[p.pid] = true
		}
	}
	pids := make([]int, 0, len(blocked))
	for pid := range blocked {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	detail := fmt.Sprintf("Launch %s still blocks the executor update after three drain timeouts.", l.execution)
	if l.group > 0 && !errors.Is(syscall.Kill(-l.group, 0), syscall.ESRCH) {
		detail += fmt.Sprintf(" Process group %d remains unresolved.", l.group)
	}
	if len(pids) == 0 {
		return detail + " No recorded PID could be confirmed as blocking.", nil
	}
	return detail + fmt.Sprintf(" Unresolved PIDs %v.", pids), nil
}

func (e *executor) updateDrainBlocker(ctx context.Context) *string {
	detail := ""
	if p := e.drainLaunchProblem.Load(); p == nil {
		// After a poller restart the timeout count is unknown. An orphan
		// still present must not clear the previous poller's Problem.
		var orphan bool
		if err := e.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM launches l LEFT JOIN commands c ON c.id=l.command
			WHERE c.id IS NULL OR c.terminal=1)`).Scan(&orphan); err != nil || orphan {
			return nil
		}
	} else if p.execution != "" {
		var exists bool
		if err := e.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM launches WHERE execution=?)", p.execution).Scan(&exists); err != nil {
			return nil
		}
		if exists {
			detail = p.detail
		}
	}
	return &detail
}
