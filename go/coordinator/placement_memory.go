package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// admissionNumbers: the capacity numbers of placement, the same for every host. Host health keeps its own.
type admissionNumbers struct {
	FreeMemoryGiB   float64 // free memory that stays: FreeMemoryShare of the total, at least this
	FreeMemoryShare float64
	LoadPerCpu      float64 // one-minute load per CPU above which a host takes no new run
	MemoryPressure  float64 // memory pressure (some avg10, percent) from which it takes none
	PagingGiB       float64 // more free memory that stays while the host swaps
	// The free-memory reading already holds what running agents use. Placement adds only StartGiB for the candidate and
	// for each assigned run that started less than StartMinutes before the reading.
	StartGiB     float64
	StartMinutes float64
}

// defaultAdmission: Fleet's own numbers. The setting "capacity" replaces single ones (balance_capacity.go).
var defaultAdmission = admissionNumbers{FreeMemoryGiB: 3, FreeMemoryShare: 0.10, LoadPerCpu: 1.25, MemoryPressure: 5, PagingGiB: 1, StartGiB: 2, StartMinutes: 5}

const gib = 1 << 30

type placementMemory struct {
	assigned map[string][]db.DispAssignedMemoryRunsRow
	numbers  *admissionNumbers // nil: defaultAdmission
}

func (m *placementMemory) admission() admissionNumbers {
	if m.numbers == nil {
		return defaultAdmission
	}
	return *m.numbers
}

func (m *placementMemory) load(q *Request) error {
	rows, err := walkingIndex(q, func() ([]db.DispAssignedMemoryRunsRow, error) { return q.db().DispAssignedMemoryRuns(q.ctx()) })
	if err != nil {
		return err
	}
	m.assigned = make(map[string][]db.DispAssignedMemoryRunsRow)
	for _, row := range rows {
		m.assigned[row.HostID] = append(m.assigned[row.HostID], row)
	}
	stored, err := unscoped(q, func() ([]byte, error) {
		return q.db().PersonSettingPayload(q.ctx(), "person-setting:"+installationBalanceKey)
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	m.numbers = ptr(admissionOf(recOf(json.RawMessage(stored))[capacityField]))
	q.app.admission.Store(m.numbers) // for the flag at a host's poll, which reads no database
	return nil
}

func (m *placementMemory) reserved(host string, observedAt int64) (assigned, candidate float64) {
	n := m.admission()
	start := n.StartGiB * gib
	for _, run := range m.assigned[host] {
		if run.StartedAt == nil || observedAt == 0 || observedAt-run.StartedAt.UnixMilli() < int64(n.StartMinutes*60_000) {
			assigned += start
		}
	}
	return assigned, start
}

// hostRefusal: one check of a host's room that refused. A decision keeps all of them; the first is the route's reason.
// Memory and disk are in bytes. A figure that does not exist is absent.
type hostRefusal struct {
	code  RefusalCode
	cause string
	Check string   `json:"check"`
	Text  string   `json:"text"`
	Value *float64 `json:"value,omitempty"`
	Limit *float64 `json:"limit,omitempty"`
}

// wait applies memory reservations and active pressure to every placement route. The disk is asked before it
// (diskBudgetWait). A host that is full in an old reading refuses even the task approved for recovery.
func (m *placementMemory) wait(host string, load *hostLoadObservation, now, active, slots int64) (out []hostRefusal) {
	if !load.hasPlacementObservation() {
		return []hostRefusal{{Check: "reading", Text: host + " is waiting for its first load observation"}}
	}
	unknown, short := host+" cannot check memory reservations (free memory is unknown)", host+" cannot admit a new start ("
	if load.placementObservationStale(now) {
		unknown, short = host+" observation is stale and free memory is unknown", host+" cannot admit a new start using the stale observation ("
		if slots <= 0 {
			out = append(out, hostRefusal{Check: "slots", Text: host + " observation is stale and its concurrency limit is unknown"})
		} else if slotsFull(active, slots, nil, nil) {
			out = append(out, hostRefusal{Check: "slots", Text: fmt.Sprintf("%s observation is stale and its concurrency limit is reached (%d/%d active)", host, active, slots),
				Value: ptr(float64(active)), Limit: ptr(float64(slots))})
		}
	}
	assigned, candidate := m.reserved(host, load.memorySampleAt(now))
	if load.MemFree == nil || load.MemTotal == nil || *load.MemTotal <= 0 {
		out = append(out, hostRefusal{Check: "memory", Text: unknown})
	} else if r := m.admission().memory(load, assigned, candidate); r != nil {
		r.Text = short + r.Text + ")"
		out = append(out, *r)
	}
	for _, r := range m.admission().pressures(load, now) {
		r.Text = host + " is overloaded (" + r.Text + ")"
		out = append(out, r)
	}
	return out
}

// hostRoom says why the host has no room for one more: disk, then memory, load and pressure, then slots; empty when it
// has. The caller counts queued scripts when it spreads work, leaves the disk out for a run that may start on a full one,
// and names the task: the one approved for recovery may take one slot over the limit.
func (k *dispatchContext) hostRoom(host string, now, queued int64, skipDisk bool, taskID *string) (out []hostRefusal) {
	add := func(code RefusalCode, suffix string, refused ...hostRefusal) {
		for _, r := range refused {
			r.code, r.cause = code, "host:"+host+suffix
			out = append(out, r)
		}
	}
	h, load, active := k.hosts[host], k.loads[host], k.running[host]+queued
	if !skipDisk {
		add(RefusalHostDiskBudget, ":disk_budget", k.diskBudgetWait(host, now)...)
	}
	slots := hostConcurrencyLimit(h, load, now)
	add(RefusalHostOverloaded, ":overloaded", k.memory.wait(host, load, now, active, slots)...)
	if slotsFull(active, slots, h.RescueTaskID, taskID) && !slices.ContainsFunc(out, func(r hostRefusal) bool { return r.Check == "slots" }) {
		add(RefusalHostConcurrency, ":concurrency", hostRefusal{Check: "slots", Text: fmt.Sprintf("%s is at concurrency limit (%d/%d active)", host, active, slots),
			Value: ptr(float64(active)), Limit: ptr(float64(slots))})
	}
	return out
}

func (load *hostLoadObservation) placementObservationStale(now int64) bool {
	if !load.hasPlacementObservation() || !usableHostLoad(load, now) || load.MemTimeUncertain {
		return true
	}
	memAt := load.MemPressureAt
	if memAt == 0 {
		memAt = load.MemSampleAt
	}
	return memAt > now || memAt > 0 && now-memAt >= hostLoadStaleMs
}

func (load *hostLoadObservation) hasPlacementObservation() bool {
	return load != nil && (load.Cpus != nil || load.Load1 != nil || load.MemFree != nil || load.MemTotal != nil ||
		load.DiskFree != nil || load.DiskTotal != nil)
}

func (load *hostLoadObservation) memorySampleAt(now int64) int64 {
	if load.MemTimeUncertain || load.MemSampleAt > now {
		return 0
	}
	return load.MemSampleAt
}

// Above one runnable task per CPU, prefer another eligible host before reaching the overload gate.
func (load *hostLoadObservation) busy(now int64) bool {
	return usableHostLoad(load, now) && load.Cpus != nil && *load.Cpus > 0 && load.Load1 != nil && *load.Load1 > float64(*load.Cpus)
}

// oomRetry carries the failed host and its last fresh free-memory reading at receipt time.
type oomRetry struct {
	Host string  `json:"host"`
	Free float64 `json:"free"`
	// SameHost: a person asked for the replacement while only the failed host could take it.
	SameHost bool `json:"sameHost,omitempty"`
	// Replacement: this turn replaces a retry that was refused before any host got it. It gets no replacement itself.
	Replacement bool `json:"replacement,omitempty"`
}

// excludes: the failed host takes the retry only when SameHost says so.
func (r oomRetry) excludes(host string) bool { return host == r.Host && !r.SameHost }

func (r oomRetry) allows(host string, load *hostLoadObservation, now int64) bool {
	return !r.excludes(host) && !load.placementObservationStale(now) && load.MemFree != nil && *load.MemFree > r.Free
}

func (r oomRetry) refusal(host string, load *hostLoadObservation) hostRefusal {
	out := hostRefusal{code: RefusalHostOverloaded, cause: "host:" + host + ":overloaded", Check: "memory after out of memory",
		Text: host + " cannot provide a larger free-memory budget after the OOM"}
	if !r.excludes(host) && load != nil && load.MemFree != nil && *load.MemFree <= r.Free { // an old reading refuses by its age, not by its figure
		out.Value, out.Limit = load.MemFree, &r.Free
	}
	return out
}

func (r oomRetry) noRouteReason() string {
	where := "an eligible alternate"
	if r.SameHost {
		where = "an eligible host"
	}
	return fmt.Sprintf("The run ran out of memory on %s. Recovery needs %s with a fresh free-memory reading above %.2f GiB", r.Host, where, r.Free/gib)
}

func automaticOOMRetry(run *agentExecution, started bool) (*oomRetry, error) {
	if run == nil || run.Dispatch == nil || run.State != "failed" {
		return nil, nil
	}
	oom := run.Observation == "confirmed" && run.Error == contract.RunOutOfMemory
	if (oom && run.OOMRetryStarted) || (run.Dispatch.OOMRetry != nil && oom) {
		return nil, fail(409, "The automatic retry after running out of memory was already used")
	}
	if run.Dispatch.OOMRetry != nil && !started {
		return nil, fail(409, "The retry after running out of memory did not start, and it gets no further replacement: it was already replaced once, "+
			"or Fleet cannot prove that no host received it. Check the run on its host, then end the task with problem_recover fail or offer its result")
	}
	if !oom {
		return nil, nil
	}
	if run.OOMFree == nil || deref(run.HostID) == "" {
		return nil, fail(409, "The run ran out of memory and its host's free memory at failure is unknown")
	}
	return &oomRetry{Host: *run.HostID, Free: *run.OOMFree}, nil
}

func recordOOMRetry(q *Request, run *agentExecution) error {
	run.OOMRetryStarted = true
	return executionPutSettling(q, run, false)
}

func lastStartedTaskTurn(q *Request, taskID, sessionID *string) (*agentExecution, error) {
	id, err := q.db().TaskLastStartedTurn(q.ctx(), db.TaskLastStartedTurnParams{TaskID: taskID, SessionID: sessionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return executionMaybe(q, id)
}

// oomRetryRefused: placement ended this OOM retry before any host got it, and nothing has replaced it yet. The proof
// is stored: no host, no start command, and only routing decisions without a winner.
func oomRetryRefused(q *Request, run *agentExecution, started bool) (bool, error) {
	if started || run == nil || run.Dispatch == nil || run.Dispatch.OOMRetry == nil || run.Dispatch.OOMRetry.Replacement ||
		run.OOMRetryStarted || run.State != "failed" || run.Observation != "confirmed" || deref(run.HostID) != "" {
		return false, nil
	}
	return unscoped(q, func() (bool, error) { return q.db().DispRefusedBeforeHandOut(q.ctx(), &run.ID) })
}

// oomReplacementRoute admits the one replacement of a refused OOM retry only when placement would start it now, so
// unchanged conditions never spend it. The failed host is offered to a person's explicit retry when no other host can
// take the turn; it passes the same memory, freshness, load and access checks.
func oomReplacementRoute(q *Request, refused *agentExecution, person bool) (*oomRetry, error) {
	s, err := dispatchSessionByID(q, refused.SessionID)
	if err != nil {
		return nil, err
	}
	retry := *refused.Dispatch.OOMRetry
	retry.Replacement, retry.SameHost = true, false
	var refusals []*candidate
	found, err := unscoped(q, func() (bool, error) {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return false, err
		}
		if err := k.loadRunning(q); err != nil {
			return false, err
		}
		for _, sameHost := range []bool{false, true} {
			if sameHost && !person {
				break
			}
			e, err := executionGetAs[dispatchExecution](q, refused.ID)
			if err != nil {
				return false, err
			}
			if err := loadDispatchHomes(q, &e); err != nil {
				return false, err
			}
			retry.SameHost = sameHost
			spec, route := *e.Dispatch, retry
			spec.Host, spec.OOMRetry = s.row.HostID, &route
			e.Dispatch, e.AutomationSource = &spec, "builtin:wake"
			cs, err := q.app.executionCandidates(q, &e, k)
			if err != nil {
				return false, err
			}
			if best, _, _ := dispatchChoice(cs); best != nil {
				return true, nil
			}
			refusals = cs
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		retry.SameHost = person
		reason := "The retry was refused before any host got it, and no host can take it now. " + retry.noRouteReason() + ". Retry again after that changes"
		return nil, fail(409, reason+hostRefusalDetail(refusals, reason))
	}
	return &retry, nil
}

func taskRecoveryOOMSource(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, person bool) (*agentExecution, *oomRetry, error) {
	run, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, nil, err
	}
	return automaticOOMSource(q, run, t.ID, latest.StartedAt != nil, person)
}

func automaticOOMSource(q *Request, run *agentExecution, taskID string, started, person bool) (*agentExecution, *oomRetry, error) {
	if refused, err := oomRetryRefused(q, run, started); err != nil {
		return nil, nil, err
	} else if refused {
		retry, err := oomReplacementRoute(q, run, person)
		return run, retry, err
	}
	retry, err := automaticOOMRetry(run, started)
	if err != nil || retry != nil || run == nil || run.Dispatch == nil || started || run.State != "failed" {
		return run, retry, err
	}
	previous, err := lastStartedTaskTurn(q, &taskID, &run.SessionID)
	if err != nil {
		return nil, nil, err
	}
	retry, err = automaticOOMRetry(previous, true)
	return previous, retry, err
}
