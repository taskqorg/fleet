package main

// Route health (docs/designs/fleet-route-health.md): one derived state per route (host, agent kind, account, project)
// replaces the separate host marks. Run outcomes and route tests feed routeNext; the row in route_health is the derived
// value. This file is the model (states, transitions), the run inputs, the placement skip and the read; routetest.go
// runs the tests and owns the Problem.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	RouteHealthy = "healthy"
	RouteSuspect = "suspect" // one failed run: it takes work while its test runs
	RouteDown    = "down"    // skipped by placement until a test or a run proves it

	// routeTestEvery: how often a route that stays down is tested (the executor's readiness interval).
	routeTestEvery = 10 * time.Minute
	// routeFallSoon: a route that fails this soon after a passing test goes to the duty bot with both facts, and no
	// test opens it again before this time has passed.
	routeFallSoon = 30 * time.Minute

	routeByRun  = "run"
	routeByTest = "test"

	routeTestPassed  = "pass"
	routeTestFailed  = "fail"
	routeTestUnknown = "unknown"

	routeCauseLost = "abandoned"
)

// routeEvent is one observation of a route: a run that failed before its agent started (Failure), a run that
// succeeded (Proof, begun at Began), or the verdict of a route test (Test).
type routeEvent struct {
	Failure, Proof bool
	Test           string
	Began          time.Time
	Cause          string // registered cause of a failure
	Detail         string // the real cause in words
	Fault          string // what failed and on what: routes of a host with one fault share a Problem
	NoCheckout     bool   // the run needed no fetched checkout (contract.RunsWithoutCheckout, or it only reads)
	NoLogin        bool   // the run did not publish, so its host needed no forge login
}

// checkoutCause: a route cause that a run without a checkout does not meet. It is neither refused by it nor evidence
// that it is repaired; a run that only reads may start on the local copy and needs no forge login, so it is no evidence
// either.
func checkoutCause(cause string) bool {
	return cause == "host-checkout" || cause == "host-setting" || cause == "host-remote" || cause == "host-forge-login"
}

// causeNotMet: a route cause that this kind of run does not meet. A run that does not publish reads its repository with
// the host's connection key or Fleet's token, never with the forge login.
func causeNotMet(cause string, noCheckout, noLogin bool) bool {
	return noCheckout && checkoutCause(cause) || noLogin && cause == "host-forge-login"
}

// routeNext applies one event to a route's row. An event that proves nothing changes nothing.
func routeNext(s db.RouteHealth, ev routeEvent, now time.Time) db.RouteHealth {
	if s.State == "" {
		s.State, s.Since = RouteHealthy, now
	}
	if ev.Proof && s.State != RouteHealthy && causeNotMet(s.LastCause, ev.NoCheckout, ev.NoLogin) {
		return s
	}
	to := func(state string) {
		if s.State != state {
			s.Since = now
		}
		s.State = state
	}
	due := func(in time.Duration) { t := now.Add(in); s.NextCheckAt = &t }
	healthy := func(by string) {
		to(RouteHealthy)
		s.ProvenBy, s.Failures, s.TestFailures, s.UnknownTests = by, 0, 0, 0
		s.NextCheckAt, s.HeldUntil, s.ProblemCause, s.Fault, s.TestExecutionID = nil, nil, "", "", ""
	}
	switch {
	case ev.Proof:
		if s.State != RouteHealthy && ev.Began.Before(s.Since) {
			return s // a run that began before the fall says nothing about the route now
		}
		s.LastSuccessAt, s.PassedAt, s.LastCause, s.Detail = &now, nil, "", ""
		healthy(routeByRun)
	case ev.Failure:
		same := s.State != RouteHealthy && s.LastCause == ev.Cause
		if same {
			s.Failures++
		} else {
			s.Failures = 1
		}
		s.LastCause, s.Detail = ev.Cause, ev.Detail
		s.TestExecutionID = "" // a test queued before this failure cannot answer it
		switch {
		case s.State == RouteDown:
			due(0)
			return s
		case s.PassedAt != nil && now.Sub(*s.PassedAt) < routeFallSoon: // it fell soon after a passing test: no flipping
			to(RouteDown)
			held := now.Add(routeFallSoon)
			s.HeldUntil, s.Fault = &held, "fell after a passing test: "+ev.Cause+" "+ev.Detail
		case same:
			to(RouteDown)
		default:
			to(RouteSuspect)
		}
		due(0)
	case ev.Test != "":
		s.TestExecutionID = ""
		if s.State == RouteHealthy {
			return s
		}
		switch ev.Test {
		case routeTestPassed:
			s.TestedAt, s.PassedAt, s.UnknownTests, s.TestFailures = &now, &now, 0, 0
			if s.HeldUntil != nil && now.Before(*s.HeldUntil) {
				due(routeTestEvery)
				return s
			}
			healthy(routeByTest)
		case routeTestFailed:
			s.TestedAt, s.PassedAt, s.UnknownTests = &now, nil, 0
			s.TestFailures++
			s.LastCause, s.Detail = ev.Cause, ev.Detail
			if s.HeldUntil == nil {
				s.Fault = ev.Fault
			}
			to(RouteDown)
			if s.TestFailures == 1 {
				due(0) // the one safe repair, then the test again
			} else {
				due(routeTestEvery)
			}
		default: // no verdict: the pause grows, so a test that cannot answer never repeats without end (T-FLT-1293)
			s.UnknownTests++
			due(max(routeTestEvery, recheckPause(int(s.UnknownTests))))
		}
	}
	return s
}

// routeRunEvent: what a run says about its route. A confirmed success proves it, a pre-agent host fault is a failure. Any
// other run says nothing: an agent that only started can still be lost, and one that ended without a result worked.
func routeRunEvent(e db.Execution) routeEvent {
	switch {
	case e.Observation != db.ObservationConfirmed: // an unconfirmed (abandoned) outcome is not claimed: the restored one is read later
	case e.State == db.ExecutionStateSucceeded && e.StartedAt != nil:
		return routeEvent{Proof: true, Began: *e.StartedAt}
	case e.State == db.ExecutionStateSucceeded:
		return routeEvent{Proof: true, Began: time.Now()}
	case e.State == db.ExecutionStateFailed:
		// The problem text must name a host fault: invalid input, a busy session or a forge permission denial also carry the
		// generic "preparation" cause.
		if kind := hostFaultKind(deref(e.Problem)); kind != "" {
			return routeEvent{Failure: true, Cause: kind, Detail: compactProblemDetail(deref(e.Problem), 180)}
		}
	}
	return routeEvent{}
}

// routeObserveRun folds the outcome of an agent run into its route; any other execution is ignored. The receipt and the
// event batch both call it, and the seen table makes a repeated call a no-op.
func routeObserveRun(q *Request, e db.Execution) error {
	if e.Kind != db.ExecutionKindAgentRun || e.HostID == nil {
		return nil
	}
	ev := routeRunEvent(e)
	// Placement itself waits on the grant the refusal names (hostLacksBrowserGrant): it says nothing about the route.
	if !ev.Proof && !ev.Failure || deref(e.Problem) == browserGrantRefusal && projectNeedsBrowserGrant(deref(e.ProjectID), agentView[runSettings](projectSettingsOf(q, deref(e.ProjectID)))) {
		return nil
	}
	var data struct {
		AgentConfig json.RawMessage `json:"agentConfig"`
	}
	ev.NoCheckout = json.Unmarshal(e.Data, &data) == nil && contract.RunsWithoutCheckout(deref(e.Harness), data.AgentConfig)
	if ev.Proof && !ev.NoCheckout {
		start, err := q.db().AccountAuthCommand(q.ctx(), db.AccountAuthCommandParams{ExecutionID: &e.ID, HostID: e.HostID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var command struct {
			Payload struct {
				ReadOnly bool `json:"readOnly"`
				Project  struct {
					Execution struct {
						Forge bool `json:"forge"`
					} `json:"execution"`
				} `json:"project"`
			} `json:"payload"`
		}
		read := err == nil && json.Unmarshal(start.Payload, &command) == nil
		ev.NoCheckout, ev.NoLogin = read && command.Payload.ReadOnly, read && !command.Payload.Project.Execution.Forge
	}
	return routeObserve(q, deref(e.HostID), deref(e.Harness), deref(e.AccountID), deref(e.ProjectID), e.ID, ev)
}

// routeObserve folds one run input into the route's row in the caller's transaction. It is idempotent per seen key and
// serialized per route by the row lock.
func routeObserve(q *Request, host, agentKind, account, project, seen string, ev routeEvent) error {
	key := normalizeOutcomeKey(host, agentKind, account, project)
	if key.Host == "" {
		return nil // no host ran it: no route
	}
	if seen != "" {
		if n, err := q.db().RouteHealthSeen(q.ctx(), db.RouteHealthSeenParams{ExecutionID: seen, ProjectID: key.Project}); err != nil || n == 0 {
			return err
		}
	}
	if err := q.db().RouteHealthEnsure(q.ctx(), db.RouteHealthEnsureParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project}); err != nil {
		return err
	}
	row, err := q.db().RouteHealthLock(q.ctx(), db.RouteHealthLockParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // a deleted project's route
	}
	if err != nil {
		return err
	}
	next := routeNext(row, ev, time.Now())
	if next.State != RouteHealthy && q.app != nil {
		afterCommit(q, q.app.wakeRouteTest) // the test runs at once
	}
	return routePut(q, row.State, next)
}

// routePut stores a route's row; every state change writes an audit entry.
func routePut(q *Request, was string, r db.RouteHealth) error {
	if err := q.db().RouteHealthPut(q.ctx(), db.RouteHealthPutParams{HostID: r.HostID, AgentKind: r.AgentKind, AccountID: r.AccountID, ProjectID: r.ProjectID,
		State: r.State, LastCause: r.LastCause, Failures: r.Failures, LastSuccessAt: tsOf(r.LastSuccessAt), Since: tstz(r.Since), NextCheckAt: tsOf(r.NextCheckAt),
		Detail: r.Detail, Fault: r.Fault, ProvenBy: r.ProvenBy, TestedAt: tsOf(r.TestedAt), PassedAt: tsOf(r.PassedAt), HeldUntil: tsOf(r.HeldUntil),
		TestExecutionID: r.TestExecutionID, TestFailures: r.TestFailures, UnknownTests: r.UnknownTests, ProblemCause: r.ProblemCause}); err != nil {
		return err
	}
	if was == r.State {
		return nil
	}
	return audit(q, fmt.Sprintf("route:%s/%s/%s/%s", r.HostID, r.AgentKind, r.AccountID, r.ProjectID), "state", was, r.State,
		auditExtra{ProjectID: strPtr(r.ProjectID), Reason: r.LastCause})
}

// routeKey names a route in placement: the same four parts the outcomes are classified by.
type routeKey struct{ host, kind, account, project string }

// routeStates reads every stored route; a route with no row is healthy.
func routeStates(q *Request) (map[routeKey]db.RouteHealth, error) {
	rows, err := q.db().RouteHealthList(q.ctx())
	out := make(map[routeKey]db.RouteHealth, len(rows))
	for _, r := range rows {
		out[routeKey{r.HostID, r.AgentKind, r.AccountID, r.ProjectID}] = r
	}
	return out, err
}

// routeSkip: the refusal a down route gives its candidate. A suspect route takes work while its test runs.
func routeSkip(s db.RouteHealth, k routeKey) (RefusalCode, string, string) {
	if s.State != RouteDown {
		return "", "", ""
	}
	return RefusalRouteDown, fmt.Sprintf("%s is down for %s (%s)", k.host, k.kind, s.LastCause), "route:" + k.host + ":down"
}

func routeHealthList(q *Request, _ *contract.RouteHealthListRequest) (contract.RouteHealthListReply, error) {
	out := contract.RouteHealthListReply{Routes: []contract.RouteHealthRow{}, ServerNow: nowMs()}
	rows, err := q.db().RouteHealthList(q.ctx())
	if err != nil {
		return out, err
	}
	var sight routeSeen // a healthy row asks nothing of it
	if slices.ContainsFunc(rows, func(r db.RouteHealth) bool { return r.State != RouteHealthy }) {
		if sight, err = routeSight(q); err != nil {
			return out, err
		}
	}
	return memoReads(q, func(q *Request) (contract.RouteHealthListReply, error) {
		for _, r := range rows {
			row, err := sight.row(q, r)
			if err != nil {
				return out, err
			}
			out.Routes = append(out.Routes, row)
		}
		return out, nil
	})
}

func init() { op("route_health_list", routeHealthList) }
