package main

// Route health (docs/designs/fleet-route-health.md): one derived state per route (host, agent kind, account, project)
// replaces the separate host marks. Run outcomes feed routeObserve; the row in route_health is the derived value.
// This file is the model: states, transitions and the read. Placement, probes and diagnosis are later slices.

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	RouteHealthy    = "healthy"
	RouteSuspect    = "suspect"
	RouteDown       = "down"
	RouteRecovering = "recovering"

	// routeProbeEvery: the first probe is due when a route goes down, then this often (design: 10 minutes).
	routeProbeEvery = 10 * time.Minute
	// routeLastStep: recovering steps 1 (25%) and 2 (50%); one success at the last step makes the route healthy.
	routeLastStep = 2
)

// routeShare: the percent of normal work a route in this state and step takes.
func routeShare(state string, step int) int {
	switch state {
	case RouteSuspect:
		return 50
	case RouteDown:
		return 0
	case RouteRecovering:
		return 25 * step
	}
	return 100
}

// routeEvent is one observation of a route. Cause is set for a failure and empty for a success; Started says an
// outcome that is neither came from a real run that ended after the agent started; Probe says a probe run made it; Trial says
// it is the outcome of the one run placement admitted to a due down route (routeClaimTrial).
type routeEvent struct {
	Failure, Success, Started, Probe, Trial bool
	NoCheckout                              bool // the run used no checkout (contract.RunsWithoutCheckout)
	Cause                                   string
}

// routeState is the stored state of a route; no row is the zero value with State healthy.
type routeState struct {
	State         string
	Step          int
	Cause         string
	Failures      int
	LastSuccessAt *time.Time
	Since         time.Time
	NextCheckAt   *time.Time
}

// checkoutCause: a route cause that only a run with a checkout meets. A run without one is neither refused by it nor
// evidence that it is repaired.
func checkoutCause(cause string) bool { return cause == "host-checkout" || cause == "host-remote" }

// routeNext applies one event to a route state and reports the new state. It never counts an unknown outcome as a
// success: an event that is neither a failure, a success nor a started run changes nothing.
func routeNext(s routeState, ev routeEvent, now time.Time) routeState {
	if s.State == "" {
		s.State = RouteHealthy
	}
	if ev.NoCheckout && !ev.Failure && s.State != RouteHealthy && checkoutCause(s.Cause) {
		return s
	}
	moved := func(state string, step int) routeState {
		if s.State != state {
			s.Since = now
		}
		s.State, s.Step = state, step
		s.NextCheckAt = nil
		if state == RouteDown {
			s.NextCheckAt = &now // the first probe is due at once; later ones follow routeProbeEvery
		}
		return s
	}
	if s.State == RouteDown && (ev.Probe || ev.Trial) {
		// The check's outcome. Until the probe run exists (slice 4) the admitted trial run is the check: success leaves
		// down, anything else keeps it down and moves the next check on; a confirmed host failure names the cause.
		if ev.Success {
			s.LastSuccessAt, s.Cause, s.Failures = &now, "", 0
			return moved(RouteRecovering, 1)
		}
		if ev.Failure {
			if s.Cause == ev.Cause {
				s.Failures++
			} else {
				s.Cause, s.Failures = ev.Cause, 1
			}
		}
		next := now.Add(routeProbeEvery)
		s.NextCheckAt = &next
		return s
	}
	if s.State == RouteDown {
		return s // an ordinary run settles nothing on a down route: only the check does
	}
	switch {
	case ev.Failure:
		same := s.Cause == ev.Cause && s.State != RouteHealthy
		switch s.State {
		case RouteHealthy:
			s.Cause, s.Failures = ev.Cause, 1
			return moved(RouteSuspect, 0)
		case RouteSuspect:
			if same {
				s.Failures++
				return moved(RouteDown, 0)
			}
			s.Cause, s.Failures = ev.Cause, 1
			return s
		case RouteRecovering: // the cause is already confirmed: no second chance
			s.Cause, s.Failures = ev.Cause, s.Failures+1
			return moved(RouteDown, 0)
		}
	case ev.Success:
		switch s.State {
		case RouteRecovering:
			s.LastSuccessAt = &now
			if s.Step >= routeLastStep {
				s.Cause, s.Failures = "", 0
				return moved(RouteHealthy, 0)
			}
			return moved(RouteRecovering, s.Step+1)
		}
		s.LastSuccessAt, s.Cause, s.Failures = &now, "", 0
		return moved(RouteHealthy, 0)
	case ev.Started && s.State == RouteSuspect:
		// A real run that ran the agent and ended another way shows the route works: the streak ends.
		s.Cause, s.Failures = "", 0
		return moved(RouteHealthy, 0)
	}
	return s
}

// routeObserveRun folds the terminal outcome of an agent run into its route; any other execution or state is ignored.
// Both the receipt and the event batch call it, and the seen table makes the second call a no-op.
func routeObserveRun(q *Request, e db.Execution) error {
	if e.Kind != db.ExecutionKindAgentRun || e.HostID == nil ||
		(e.State != db.ExecutionStateSucceeded && e.State != db.ExecutionStateFailed && e.State != db.ExecutionStateCancelled) ||
		e.Observation != db.ObservationConfirmed { // an unconfirmed (abandoned) outcome is not claimed: the restored one is read later
		return nil
	}
	cause, _ := ClassifyRunOutcome(string(e.State), deref(e.Problem))
	// A failure input is a pre-agent host fault only: the problem text must name one (invalid input, a busy session or a
	// forge permission denial also carry the generic "preparation" cause), and the agent must not have started.
	if e.State == db.ExecutionStateFailed && e.StartedAt == nil {
		if kind := hostFaultKind(deref(e.Problem)); kind != "" {
			cause = kind
		}
	}
	ev := routeEvent{Success: e.State == db.ExecutionStateSucceeded,
		Failure: e.State == db.ExecutionStateFailed && e.StartedAt == nil && hostFaultKind(deref(e.Problem)) != "" &&
			// Placement itself waits on the grant the refusal names (hostLacksBrowserGrant): it says nothing about the route.
			!(deref(e.Problem) == browserGrantRefusal && projectNeedsBrowserGrant(deref(e.ProjectID), agentView[runSettings](projectSettingsOf(q, deref(e.ProjectID))))), Cause: cause,
		Started: e.StartedAt != nil}
	var data struct {
		AgentConfig json.RawMessage `json:"agentConfig"`
	}
	ev.NoCheckout = json.Unmarshal(e.Data, &data) == nil && contract.RunsWithoutCheckout(deref(e.Harness), data.AgentConfig)
	return routeObserve(q, deref(e.HostID), deref(e.Harness), deref(e.AccountID), deref(e.ProjectID), e.ID, ev)
}

// routeObserve folds one outcome into the route's row in the caller's transaction. It is idempotent per execution
// and serialized per route by the row lock. Every state change writes an audit entry.
func routeObserve(q *Request, host, agentKind, account, project, executionID string, ev routeEvent) error {
	key := normalizeOutcomeKey(host, agentKind, account, project)
	if key.Host == "" {
		return nil // no host ran it: no route
	}
	if executionID != "" {
		if n, err := q.db().RouteHealthSeen(q.ctx(), db.RouteHealthSeenParams{ExecutionID: executionID, ProjectID: key.Project}); err != nil || n == 0 {
			return err
		}
	}
	now := time.Now()
	if err := q.db().RouteHealthEnsure(q.ctx(), db.RouteHealthEnsureParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project}); err != nil {
		return err
	}
	row, err := q.db().RouteHealthLock(q.ctx(), db.RouteHealthLockParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project})
	if err != nil {
		return err
	}
	cur := routeState{State: row.State, Step: int(row.Step), Cause: row.LastCause, Failures: int(row.Failures),
		LastSuccessAt: row.LastSuccessAt, Since: row.Since, NextCheckAt: row.NextCheckAt}
	if cur.State == RouteDown {
		// Only the admitted trial settles a down route; any other outcome leaves the row, and its claim, as it is.
		claim := row.LastExecutionID
		ev.Trial = claim != "" && (executionID == claim || strings.HasPrefix(executionID, claim+":attempt:"))
		if !ev.Trial && !ev.Probe {
			return nil
		}
	}
	next := routeNext(cur, ev, now)
	ts := func(t *time.Time) pgtype.Timestamptz {
		if t == nil {
			return pgtype.Timestamptz{}
		}
		return pgtype.Timestamptz{Time: *t, Valid: true}
	}
	if err := q.db().RouteHealthPut(q.ctx(), db.RouteHealthPutParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project,
		State: next.State, Step: int32(next.Step), LastCause: next.Cause, Failures: int32(next.Failures), LastSuccessAt: ts(next.LastSuccessAt),
		Since: pgtype.Timestamptz{Time: next.Since, Valid: true}, NextCheckAt: ts(next.NextCheckAt), LastExecutionID: executionID}); err != nil {
		return err
	}
	if next.State != cur.State {
		return audit(q, fmt.Sprintf("route:%s/%s/%s/%s", key.Host, key.AgentKind, key.Account, key.Project), "state", cur.State, next.State,
			auditExtra{ProjectID: strPtr(key.Project), Reason: next.Cause})
	}
	return nil
}

// routeKey names a route in placement: the same four parts the outcomes are classified by.
type routeKey struct{ host, kind, account, project string }

// routeStates reads every stored route; a route with no row is healthy.
func routeStates(q *Request) (map[routeKey]routeState, error) {
	rows, err := q.db().RouteHealthList(q.ctx())
	out := make(map[routeKey]routeState, len(rows))
	for _, r := range rows {
		out[routeKey{r.HostID, r.AgentKind, r.AccountID, r.ProjectID}] = routeState{State: r.State, Step: int(r.Step), Cause: r.LastCause,
			Failures: int(r.Failures), LastSuccessAt: r.LastSuccessAt, Since: r.Since, NextCheckAt: r.NextCheckAt}
	}
	return out, err
}

// routeShareTurn: whether this work takes the route's turn at its share. The turn is a fixed function of the work and
// the route (a 0..99 hash against the share percent), so a pass repeated with nothing changed decides the same and the
// long-run fraction of work is the share. ponytail: stateless hash; a per-route counter if the spread proves uneven.
func routeShareTurn(s routeState, work string, k routeKey) bool {
	share := routeShare(s.State, s.Step)
	if share >= 100 {
		return true
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s", work, k.host, k.kind, k.account, k.project)
	return int(h.Sum32()%100) < share
}

// routeSkip: the refusal a route's state gives its candidate for this work, if any. A down route is skipped unless its
// next check is due (that run is the check, see routeNext); a share skip is lifted by the caller when it would leave
// nothing to run. continuation work keeps its home on a share, never on a down route.
func routeSkip(s routeState, work string, k routeKey, now time.Time, continuation bool) (RefusalCode, string, string) {
	switch s.State {
	case RouteDown:
		if s.NextCheckAt != nil && !now.Before(*s.NextCheckAt) {
			return "", "", ""
		}
		return RefusalRouteDown, fmt.Sprintf("%s is down for %s (%s)", k.host, k.kind, s.Cause), "route:" + k.host + ":down"
	case RouteSuspect, RouteRecovering:
		if !continuation && !routeShareTurn(s, work, k) {
			return RefusalRouteShare, fmt.Sprintf("%s is %s for %s: it takes %d%% of work", k.host, s.State, k.kind, routeShare(s.State, s.Step)), "route:" + k.host + ":share"
		}
	}
	return "", "", ""
}

func routeHealthList(q *Request, _ *contract.RouteHealthListRequest) (contract.RouteHealthListReply, error) {
	rows, err := q.db().RouteHealthList(q.ctx())
	out := contract.RouteHealthListReply{Routes: []contract.RouteHealthRow{}, ServerNow: nowMs()}
	text := func(t *time.Time) *string {
		if t == nil {
			return nil
		}
		s := t.Format(time.RFC3339Nano)
		return &s
	}
	for _, r := range rows {
		out.Routes = append(out.Routes, contract.RouteHealthRow{Host: r.HostID, AgentKind: r.AgentKind, Account: r.AccountID, Project: r.ProjectID,
			State: r.State, Share: int64(routeShare(r.State, int(r.Step))), Step: int64(r.Step), LastCause: r.LastCause, Failures: int64(r.Failures),
			LastSuccessAt: text(r.LastSuccessAt), Since: r.Since.Format(time.RFC3339Nano), NextCheckAt: text(r.NextCheckAt), Diagnosis: r.Diagnosis})
	}
	return out, err
}

func init() { op("route_health_list", routeHealthList) }

// routeClaimTrial: the run placement chose for a down route whose check is due becomes the check. The claim moves the
// next check ten minutes on, so no second run is admitted, and names the run, so only its outcome settles the route.
// It reports false when the locked row shows a down route whose check is not due (another pass claimed it, or the
// route went down since this pass ranked): the caller ranks again instead of sending a run to a down route.
func routeClaimTrial(q *Request, host, agentKind, account, project, executionID string, noCheckout bool) (bool, error) {
	key := normalizeOutcomeKey(host, agentKind, account, project)
	row, err := q.db().RouteHealthLock(q.ctx(), db.RouteHealthLockParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if row.State != RouteDown || noCheckout && checkoutCause(row.LastCause) {
		return true, nil
	}
	now := time.Now()
	if row.NextCheckAt == nil || now.Before(*row.NextCheckAt) {
		return false, nil
	}
	next := now.Add(routeProbeEvery)
	return true, q.db().RouteHealthPut(q.ctx(), db.RouteHealthPutParams{HostID: key.Host, AgentKind: key.AgentKind, AccountID: key.Account, ProjectID: key.Project,
		State: row.State, Step: row.Step, LastCause: row.LastCause, Failures: row.Failures, LastSuccessAt: pgtype.Timestamptz{Time: timeOrZero(row.LastSuccessAt), Valid: row.LastSuccessAt != nil},
		Since: pgtype.Timestamptz{Time: row.Since, Valid: true}, NextCheckAt: pgtype.Timestamptz{Time: next, Valid: true}, LastExecutionID: executionID})
}

func timeOrZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
