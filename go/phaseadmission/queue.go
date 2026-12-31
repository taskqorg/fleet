// Package phaseadmission contains the command admission protocol shared by
// Fleet's coordinator and executors.
package phaseadmission

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"
)

type Key struct {
	ID         string
	Generation uint64
}

type Demand struct {
	Bytes uint64
	// Unknown denotes an estimate with Bytes as a proven upper bound.
	Unknown bool
}

type Request struct {
	Key
	Execution    string
	OriginHost   string
	Continuation string
	Purpose      string `json:",omitempty"`
	// Capture is an internal fixed renderer child, owned by the designer's execution.
	Capture bool `json:",omitempty"`
	// BrowserReadiness is a passive run owned by the authenticated origin host.
	BrowserReadiness bool `json:",omitempty"`
	// Hosts are actual execution hosts. Each entry is the host's combined
	// upper bound for the complete bundle, including nested steps.
	Hosts map[string]Demand
}

func (e Entry) Parked() bool {
	return !e.Stop && (e.State == Waiting || e.State == Preparing || e.State == Aborting)
}

func (e Entry) blocksSweep(maxBypass uint64, now time.Time) bool {
	if e.Reason != string(Busy) || (!e.BrowserReadiness && e.Bypasses >= maxBypass) {
		return true
	}
	for _, answer := range e.Responses {
		if answer.Result != Busy {
			continue
		}
		limit := answer.ObservedAt.Add(HostSampleMaxAge)
		if answer.FreshUntil.IsZero() || answer.FreshUntil.After(limit) {
			answer.FreshUntil = limit
		}
		if answer.fresh(now) {
			return false
		}
	}
	return true
}

type State string

const (
	Waiting   State = "waiting"
	Preparing State = "preparing"
	Aborting  State = "aborting"
	Granted   State = "granted"
	Draining  State = "draining"
	Settled   State = "settled"
)

type Result string

const (
	Prepared   Result = "prepared"
	Busy       Result = "busy"
	Unmeasured Result = "unmeasured"
	Impossible Result = "impossible"
	Released   Result = "released"
)

type Ticket struct {
	Key
	Round uint64
}

type HostResult struct {
	Result     Result
	Condition  string
	ObservedAt time.Time
	FreshUntil time.Time
	Free       uint64
	Remaining  uint64
	LimitedBy  string
}

func (r HostResult) fresh(now time.Time) bool {
	return !r.ObservedAt.IsZero() && !r.ObservedAt.After(now) && r.FreshUntil.After(now)
}

// OriginLaunchRecorded is the authenticated origin's journal evidence after cleanup.
const OriginLaunchRecorded = "origin-launch-recorded"

type Entry struct {
	Request
	State                State
	QueuedAt             time.Time
	ChangedAt            time.Time
	Round                uint64
	TriedIn              uint64
	Bypasses             uint64
	Reason               string
	Responses            map[string]HostResult
	Released             map[string]bool
	ReleaseAt            map[string]time.Time `json:",omitempty"`
	OriginLaunchRecorded bool                 `json:",omitempty"`
	BrowserCallerAt      time.Time            `json:",omitzero"`
	Stop                 bool
	QuestionsZoomIssued  bool `json:",omitempty"`
}

// ClaimQuestionsZoom spends the single launch receipt on the current grant.
// The caller commits this mutation under the admission group fence.
func (q *Queue) ClaimQuestionsZoom(ticket Ticket, execution, host, purpose string) bool {
	e, err := q.entry(ticket.Key)
	if err != nil || e.Round != ticket.Round || e.State != Granted || e.Stop || e.QuestionsZoomIssued ||
		e.Execution != execution || e.OriginHost != host || e.Purpose != purpose {
		return false
	}
	e.QuestionsZoomIssued = true
	return true
}

func (e Entry) BrowserCallerLastSeen() time.Time {
	if e.BrowserCallerAt.IsZero() {
		return e.QueuedAt
	}
	return e.BrowserCallerAt
}

// KeepBrowserCaller is called only after the origin and request identity are
// verified. Lease renewal is not a queue transition or a new observation.
func (q *Queue) KeepBrowserCaller(key Key, now time.Time, ttl time.Duration) {
	e, err := q.entry(key)
	if err != nil || !e.BrowserReadiness || e.Stop || e.State == Settled {
		return
	}
	age := now.Sub(e.BrowserCallerLastSeen())
	if age < ttl && (age >= ttl/2 || e.State == Granted) {
		e.BrowserCallerAt = now
	}
}

// Queue is the durable coordinator state of one admission group. Its owner
// reads, mutates, and commits it under the same group fence before exposing a
// ticket or grant. Admission is disabled unless Enabled is explicitly set.
type Queue struct {
	Enabled   bool
	Draining  bool
	Revision  int64
	MaxBypass uint64
	Entries   []Entry
	Sweep     uint64
}

var ErrDisabled = errors.New("heavy command admission disabled")

func (q *Queue) Submit(r Request, now time.Time) error {
	if r.ID == "" || r.Generation == 0 || r.Execution == "" || r.Continuation == "" || len(r.Hosts) == 0 {
		return errors.New("incomplete heavy command request")
	}
	previous := uint64(0)
	for _, e := range q.Entries {
		if e.ID != r.ID {
			continue
		}
		if e.Key == r.Key {
			if !reflect.DeepEqual(e.Request, r) {
				return errors.New("heavy command identity reused with different binding")
			}
			return nil
		}
		if e.State != Settled {
			return errors.New("prior heavy command generation not reconciled")
		}
		previous = max(previous, e.Generation)
	}
	if !q.Enabled {
		return ErrDisabled
	}
	if r.Generation <= previous {
		return errors.New("stale heavy command generation")
	}
	for host, demand := range r.Hosts {
		if host == "" || demand.Bytes == 0 && !demand.Unknown {
			return errors.New("missing heavy command host or demand")
		}
	}
	r.Hosts = maps.Clone(r.Hosts)
	q.Entries = append(q.Entries, Entry{Request: r, State: Waiting, QueuedAt: now, ChangedAt: now})
	return nil
}

// Next offers the first eligible command. A sweep tries older commands before
// younger ones. The owner starts another sweep on an observation or a release.
// An unavailable measurement fences younger work until a fresh sweep.
func (q *Queue) Next(now time.Time) *Entry {
	if !q.Enabled {
		for _, e := range q.Entries {
			if q.Draining && e.State == Granted {
				continue
			}
			_ = q.Stop(e.Key, ErrDisabled.Error(), now)
		}
		return nil
	}
	for _, e := range q.Entries {
		if e.State == Preparing || e.State == Aborting {
			return nil
		}
	}
	if q.Sweep == 0 {
		q.Sweep = 1
	}
	for i := range q.Entries {
		e := &q.Entries[i]
		if e.State != Waiting {
			continue
		}
		if e.TriedIn == q.Sweep {
			if e.blocksSweep(q.MaxBypass, now) {
				return nil
			}
			continue
		}
		e.State, e.ChangedAt, e.TriedIn = Preparing, now, q.Sweep
		e.Round++
		e.Responses = make(map[string]HostResult, len(e.Hosts))
		e.Released = make(map[string]bool, len(e.Hosts))
		e.ReleaseAt = nil
		e.OriginLaunchRecorded = false
		e.Reason = ""
		return e
	}
	return nil
}

func (q *Queue) ObserveChange() { q.Sweep = max(q.Sweep, 1) + 1 }

// ResampleWaiting reopens an exhausted sweep on a participant's sampling tick.
// Let each eligible command in the current sweep have its turn first.
func (q *Queue) ResampleWaiting(host string, now time.Time) {
	if !q.Enabled {
		return
	}
	for _, e := range q.Entries {
		if e.State == Preparing || e.State == Aborting {
			return
		}
	}
	relevant := false
	for _, e := range q.Entries {
		if e.State != Waiting {
			continue
		}
		if e.TriedIn != q.Sweep || q.Sweep == 0 {
			return
		}
		_, participates := e.Hosts[host]
		if e.blocksSweep(q.MaxBypass, now) {
			if participates {
				q.ObserveChange()
			}
			return
		}
		relevant = relevant || participates
	}
	if relevant {
		q.ObserveChange()
	}
}

func (q *Queue) entry(key Key) (*Entry, error) {
	for i := range q.Entries {
		if q.Entries[i].Key == key {
			return &q.Entries[i], nil
		}
	}
	return nil, errors.New("unknown heavy command")
}

// Command returns a copy scoped to the original execution and host. Adapters
// resolve the caller's execution first and keep the continuation opaque.
func (q *Queue) Command(key Key, execution, host string) (Entry, bool) {
	return q.command(key, execution, host)
}

// RecoveryCommand reads a ticket after the coordinator authenticates the
// execution's current host. It grants no right to start or stop on that host.
func (q *Queue) RecoveryCommand(key Key, execution string) (Entry, bool) {
	return q.command(key, execution, "")
}

func (q *Queue) command(key Key, execution, host string) (Entry, bool) {
	e, err := q.entry(key)
	if err != nil || e.Execution != execution || host != "" && e.OriginHost != host {
		return Entry{}, false
	}
	copy := *e
	copy.Hosts = maps.Clone(e.Hosts)
	copy.Responses = maps.Clone(e.Responses)
	copy.Released = maps.Clone(e.Released)
	copy.ReleaseAt = maps.Clone(e.ReleaseAt)
	return copy, true
}

type HostWork struct {
	Ticket
	Action string
	Demand Demand
}

// Work sends only the local share of each operation to an actual participant.
// The reservation owner may replay the directive after a dropped reply.
func (q *Queue) Work(host string) []HostWork {
	var out []HostWork
	for _, e := range q.Entries {
		demand, participant := e.Hosts[host]
		if !participant || e.Released[host] {
			continue
		}
		var action string
		switch e.State {
		case Preparing:
			if _, reported := e.Responses[host]; q.Enabled && !reported {
				action = "prepare"
			}
		case Granted:
			if q.Enabled || q.Draining {
				action = "start"
			}
		case Aborting, Draining:
			action = "release"
		}
		if action != "" {
			out = append(out, HostWork{Ticket: Ticket{Key: e.Key, Round: e.Round}, Action: action, Demand: demand})
		}
	}
	return out
}

// Report receives an authenticated host's answer for exactly one bundle round.
// Prepared does not authorize even that host to start.
func (q *Queue) Report(t Ticket, host string, answer HostResult, now time.Time) error {
	e, err := q.entry(t.Key)
	if err != nil {
		return err
	}
	if _, ok := e.Hosts[host]; !ok || t.Round == 0 || t.Round > e.Round {
		return errors.New("answer outside the heavy command ticket")
	}
	if t.Round < e.Round {
		return nil // A later round was possible only after this one was cleaned up.
	}
	if answer.Result == Released {
		if e.Released[host] {
			return nil
		}
		if e.State != Aborting && e.State != Draining {
			return errors.New("unsolicited heavy command release")
		}
		e.Released[host] = true
		if e.ReleaseAt == nil {
			e.ReleaseAt = make(map[string]time.Time)
		}
		e.ReleaseAt[host] = now
		if host == e.OriginHost && answer.Condition == OriginLaunchRecorded {
			e.OriginLaunchRecorded = true
		}
		e.ChangedAt = now
		if len(e.Released) == len(e.Hosts) {
			if e.Stop || e.State == Draining {
				e.State = Settled
			} else {
				e.State = Waiting
			}
			if e.State == Settled {
				q.ObserveChange()
			}
		}
		return nil
	}
	if prior, ok := e.Responses[host]; ok {
		if prior != answer {
			return errors.New("conflicting heavy command host answer")
		}
		return nil
	}
	if e.State == Aborting {
		// A participant already preparing can report missing measurements during rollback.
		if !e.Stop && e.Reason == string(Busy) && answer.Result == Unmeasured {
			e.Responses[host], e.Reason, e.ChangedAt = answer, string(Unmeasured), now
		}
		return nil
	}
	if e.Released[host] {
		return nil // The rollback decision has already fenced the preparation.
	}
	if e.State != Preparing {
		return errors.New("heavy command round is not preparing")
	}
	switch answer.Result {
	case Prepared, Busy, Unmeasured, Impossible:
	default:
		return fmt.Errorf("invalid heavy command response %q", answer.Result)
	}
	e.Responses[host], e.ChangedAt = answer, now
	if answer.Result != Prepared || !q.Enabled {
		e.State, e.Reason = Aborting, string(answer.Result)
		e.Stop = answer.Result == Impossible || !q.Enabled
		if !q.Enabled {
			e.Reason = ErrDisabled.Error()
		}
		return nil
	}
	if len(e.Responses) == len(e.Hosts) {
		for _, prepared := range e.Responses {
			if !prepared.fresh(now) {
				e.State, e.Reason = Aborting, string(Unmeasured)
				return nil
			}
		}
		for i := range q.Entries {
			older := &q.Entries[i]
			if older == e {
				break
			}
			if older.State == Waiting && older.blocksSweep(q.MaxBypass, now) {
				e.State, e.Reason = Aborting, string(Unmeasured)
				return nil
			}
		}
		e.State = Granted
		for i := range q.Entries {
			older := &q.Entries[i]
			if older == e {
				break
			}
			if older.State == Waiting && !older.BrowserReadiness {
				older.Bypasses++
			}
		}
	}
	return nil
}

// Stop begins reconciliation for the exact request. A granted bundle may have
// started on any participant, even when no start acknowledgement arrived.
func (q *Queue) Stop(key Key, reason string, now time.Time) error {
	e, err := q.entry(key)
	if err != nil {
		return err
	}
	if e.State == Settled || e.Stop {
		return nil
	}
	e.Stop, e.ChangedAt, e.Reason = true, now, reason
	switch e.State {
	case Waiting:
		e.State = Settled
		q.ObserveChange()
	case Preparing:
		e.State = Aborting
	case Granted:
		e.State = Draining
	}
	return nil
}
