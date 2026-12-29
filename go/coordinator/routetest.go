package main

// Route tests (docs/designs/fleet-route-health.md): the named pass route-test tests every route that is not healthy
// through the readiness host job (a real fetch and a worktree, no AI call, no push), applies the verdict to
// routehealth.go, and owns the Problem of a route that stays broken after one repair.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	routeTestTick = 15 * time.Second
	// routeTestStale: a test job with no result this long after it was queued gave no verdict.
	routeTestStale    = 15 * time.Minute
	routeProblemSrc   = "route-health"
	routeProblemCause = "problem:route:"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		everyWake(ctx, "route-test", routeTestTick, a.routeTestCh, true, func(ctx context.Context, _ bool) error { return a.testRoutes(ctx) })
	})
}

func (a *App) wakeRouteTest() {
	select {
	case a.routeTestCh <- struct{}{}:
	default:
	}
}

func (a *App) testRoutes(ctx context.Context) error {
	var idle bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().RouteHealthList(q.ctx())
		if err != nil || slices.ContainsFunc(rows, func(r db.RouteHealth) bool { return r.State != RouteHealthy || r.ProblemCause != "" }) {
			return err
		}
		open, err := q.db().ProblemsOpenOfSource(q.ctx(), routeProblemSrc)
		idle = len(open) == 0
		return err
	}); err != nil || idle {
		return err
	}
	// The DISPATCH lock: a test is a host job queued like any other, and one pass at a time decides which.
	return a.store.Write(ctx, nil, []string{DISPATCH}, routeTestStep)
}

// routeSeen is what a route's row needs beside itself: the live hosts, which of them answer now, and the accounts.
type routeSeen struct {
	live   map[string]hostRecord
	online map[string]bool
}

func routeSight(q *Request) (routeSeen, error) {
	s := routeSeen{live: map[string]hostRecord{}, online: map[string]bool{}}
	live, err := unscoped(q, func() ([]hostRecord, error) { return hostsLive(q) })
	if err != nil {
		return s, err
	}
	for _, h := range live {
		if h.executes() {
			s.live[h.ID] = h
		}
	}
	online, err := projectSetupHosts(q, nowMs())
	for _, h := range online {
		s.online[h.id] = true
	}
	return s, err
}

// untestable: why no test can answer for the route; "" when one can. Such a route never stays down: only a run proves it.
func (s routeSeen) untestable(q *Request, r db.RouteHealth) string {
	if r.ProjectID == "" {
		return "the route has no project"
	}
	h, ok := s.live[r.HostID]
	if !ok {
		return "the host is not registered"
	}
	if !hostHolderAllowsProject(q, h.holder(), r.ProjectID) {
		return "the host's holder does not allow the project"
	}
	settings := projectSettingsOf(q, r.ProjectID)
	if settings == nil {
		return "the project has no settings"
	}
	cfg := agentView[preparationSettings](settings)
	if len(cfg.Repos) > 0 && cfg.primaryBinding(r.HostID) == nil {
		return "the project has no checkout on this host"
	}
	return ""
}

// row is the route as route_health_list and its Problem show it: the same words in both (note is what happens now).
func (s routeSeen) row(q *Request, r db.RouteHealth) (contract.RouteHealthRow, error) {
	at := func(t *time.Time) *string {
		if t == nil {
			return nil
		}
		v := t.UTC().Format(time.RFC3339)
		return &v
	}
	out := contract.RouteHealthRow{Host: r.HostID, AgentKind: r.AgentKind, Account: r.AccountID, Project: r.ProjectID, State: r.State,
		LastCause: r.LastCause, Detail: r.Detail, Failures: int64(r.Failures), LastSuccessAt: at(r.LastSuccessAt),
		Since: r.Since.UTC().Format(time.RFC3339), LastTestAt: at(r.TestedAt), ProvenBy: r.ProvenBy}
	if r.State == RouteHealthy {
		switch r.ProvenBy {
		case routeByRun:
			out.Note = "working"
		case routeByTest:
			out.Note = "passed its test; the AI account and the sandbox are not proven until a run"
		default:
			out.Note = "no run or test yet"
		}
		return out, nil
	}
	why := ""
	// A down route with a Problem has been tested, and the test pass asks this again at each due test (routeTestEvery), so
	// the list does not read the project's settings for it. After a test without a verdict the pause can be longer.
	if r.State != RouteDown || r.ProblemCause == "" || r.UnknownTests > 0 {
		why = s.untestable(q, r)
	}
	switch {
	case why != "":
		out.Note = "cannot be tested (" + why + "); only a run proves it"
		return out, nil
	case !s.online[r.HostID]:
		out.Note = "waits for the host to come back to test it"
		return out, nil
	case r.TestExecutionID != "" && r.TestFailures == 1:
		out.Note = "repairing (fetch, prune), then testing again"
	case r.TestExecutionID != "":
		out.Note = "testing now"
	case r.HeldUntil != nil && time.Now().Before(*r.HeldUntil):
		out.Note = "failed soon after a passing test; closed until " + r.HeldUntil.UTC().Format("15:04 UTC")
	case r.TestFailures >= 2:
		out.Note = "still failing after a repair"
	case r.UnknownTests > 0:
		out.Note = "the last test gave no verdict"
	case r.TestFailures == 1:
		out.Note = "test failed; a repair and a second test are next"
	default:
		out.Note = "a run failed; a test is next"
	}
	if r.TestExecutionID == "" {
		out.NextTestAt = at(r.NextCheckAt)
	}
	if r.ProblemCause != "" {
		problem, err := q.db().RouteProblem(q.ctx(), r.ProblemCause)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		code := problemCode(problem.Seq)
		out.Problem = &code
		switch {
		case problem.HeldAt != nil:
			out.Note += "; " + code + " waits on the coordinator's list"
		case problem.OwnerBotID != nil:
			out.Note += "; " + code + " is with the duty bot"
		default:
			out.Note += "; " + code + " is open with no duty bot"
		}
	}
	return out, nil
}

// routeVerdict reads a test's readiness report. A pass needs the fetch and the worktree checks: an executor that does
// not run them gives no verdict. The AI account's checks are left out: a test cannot prove an account.
func routeVerdict(data []byte) routeEvent {
	var report contract.Readiness
	_ = json.Unmarshal(data, &report)
	fetched, tree, unknown := false, false, false
	var lines, faults []string
	cause := ""
	for _, c := range report.Checks {
		if c.ReportOnly() || c.Check == "forge-merge" || c.Check == "account" || c.Check == readinessCheckClaudeLogin {
			continue
		}
		fetched = fetched || c.Check == contract.RouteCheckFetch
		tree = tree || c.Check == contract.RouteCheckWorktree
		switch c.Status {
		case contract.CheckStatusFailed:
			if strings.HasPrefix(deref(c.Reason), contract.GitReadRefused) {
				unknown = true // every host gets the same answer: it says nothing about this route
				continue
			}
			lines = appendUnique(lines, routeCheckLine(c))
			faults = appendUnique(faults, c.Check+" "+c.Target+" "+routeCheckReason(c))
			if cause == "" || cause == "host-forge-login" { // any other fault also stops the runs that need no login
				cause = routeCheckCause(c)
			}
		case contract.CheckStatusUnknown:
			unknown = true
		}
	}
	switch {
	case len(lines) > 0:
		slices.Sort(faults)
		return routeEvent{Test: routeTestFailed, Cause: cause, Detail: compactProblemDetail(strings.Join(lines, "; "), 300), Fault: strings.Join(faults, "; ")}
	case !fetched || !tree || unknown:
		return routeEvent{Test: routeTestUnknown}
	}
	return routeEvent{Test: routeTestPassed}
}

func routeCheckReason(c contract.ReadinessCheck) string {
	reason := deref(c.Reason)
	if c.Check == contract.RouteCheckFetch && strings.HasPrefix(reason, contract.RouteFetchFailed+": ") {
		return contract.RouteFetchFailed
	}
	return reason
}

// routeCheckLine: a failed check of a test in plain words; the test's own checks name no host path.
func routeCheckLine(c contract.ReadinessCheck) string {
	if strings.HasPrefix(deref(c.Reason), contract.CheckoutLayout) {
		return contract.CheckoutLayoutStep
	}
	if strings.Contains(deref(c.Reason), contract.GitReadBlocked+": ") {
		return "something before Fleet, such as the sign-in of its public address, answered the Git read in its place"
	}
	switch c.Check {
	case contract.RouteCheckFetch, contract.RouteCheckWorktree:
		switch routeCheckReason(c) {
		case contract.RouteFetchFailed:
			return "a fetch of the repository failed"
		case "checkout-missing":
			return "the checkout is missing on the host"
		case "checkout-forbidden":
			return "the checkout is in a folder the host may not use"
		case "worktree-root-readonly":
			return "the folder for worktrees cannot be written"
		}
		return "a worktree could not be added and removed"
	case "remote":
		return "the repository could not be read"
	}
	return "the " + c.Check + " check failed: " + safeReason(deref(c.Reason))
}

func routeCheckCause(c contract.ReadinessCheck) string {
	if strings.HasPrefix(deref(c.Reason), contract.CheckoutLayout) {
		return "host-setting"
	}
	if deref(c.Reason) == "forge-actor-auth-unready" {
		return "host-forge-login"
	}
	switch c.Check {
	case "checkout":
		return "host-checkout"
	case "remote", contract.RouteCheckFetch:
		return "host-remote"
	case contract.RouteCheckWorktree:
		return "host-files"
	}
	return "host-not-ready"
}

// queueRouteTest queues the readiness host job of the route's project on its host, with the fetch and worktree test.
// Only the route's agent kind is checked, and no browser: neither a site nor another kind's sign-in is the route.
func queueRouteTest(q *Request, r db.RouteHealth, repair bool) (string, error) {
	project := maps.Clone(projectSettingsOf(q, r.ProjectID))
	roles := map[string]string{}
	for role, v := range recOf(project["roles"]) {
		id, _ := jsonText(v)
		harness := id
		if p := roleProfile(q, id); p != nil {
			harness = firstString(agentView[agentProfile](p).Harness, "codex")
		}
		if harness == r.AgentKind {
			roles[role] = id
		}
	}
	if len(roles) == 0 {
		roles["coding"] = r.AgentKind
	}
	project["roles"] = jsonBytes(roles)
	delete(project, "agentSiteAccess")
	if execution := maps.Clone(recOf(project["execution"])); len(execution) > 0 {
		var tools []string
		_ = json.Unmarshal(execution["tools"], &tools)
		execution["tools"] = jsonBytes(slices.DeleteFunc(tools, func(t string) bool { return t == "browser" }))
		project["execution"] = jsonBytes(execution)
	}
	id, err := queueProjectReadiness(q, r.ProjectID, r.HostID, "", project, "", false,
		rawObject{contract.RouteTestPayload: jsonBytes(contract.RouteTest{Repair: repair})})
	if err == nil && q.app != nil {
		host := r.HostID
		afterCommit(q, func() { q.app.wakeHost(host) })
	}
	return id, err
}

// routeTestStep applies the finished tests, queues the due ones (one per host at a time) and brings the Problems in line.
func routeTestStep(q *Request) error {
	rows, err := q.db().RouteHealthOpen(q.ctx())
	if err != nil {
		return err
	}
	sight, err := routeSight(q)
	if err != nil {
		return err
	}
	now := time.Now()
	busy := map[string]bool{}
	kept := rows[:0]
	for _, r := range rows {
		if _, ok := sight.live[r.HostID]; !ok { // the host left the fleet: no route
			if err := q.db().RouteHealthDelete(q.ctx(), db.RouteHealthDeleteParams{HostID: r.HostID, AgentKind: r.AgentKind, AccountID: r.AccountID, ProjectID: r.ProjectID}); err != nil {
				return err
			}
			continue
		}
		if r.TestExecutionID != "" {
			res, err := q.db().RouteTestResult(q.ctx(), r.TestExecutionID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			ended := err != nil || res.State == db.ExecutionStateSucceeded || res.State == db.ExecutionStateFailed || res.State == db.ExecutionStateCancelled
			if ended || nowMs()-res.CreatedMs > routeTestStale.Milliseconds() {
				next := routeNext(r, routeVerdict(res.Data), now)
				if err := routePut(q, r.State, next); err != nil {
					return err
				}
				r = next
			} else {
				busy[r.HostID] = true
			}
		}
		kept = append(kept, r)
	}
	due := func(r db.RouteHealth) bool {
		return r.State != RouteHealthy && r.TestExecutionID == "" && r.NextCheckAt != nil && !now.Before(*r.NextCheckAt)
	}
	for i := range kept {
		r := &kept[i]
		if !due(*r) {
			continue
		}
		if sight.untestable(q, *r) != "" {
			was := r.State
			if r.State == RouteDown { // no test could ever open it: let a run prove it
				r.State, r.Since, r.HeldUntil = RouteSuspect, now, nil // an open Problem stays until a run proves the route
			}
			next := now.Add(routeTestEvery)
			r.NextCheckAt = &next
			if err := routePut(q, was, *r); err != nil {
				return err
			}
			continue
		}
		if !sight.online[r.HostID] || busy[r.HostID] {
			continue // due stays: the test runs as soon as the host answers
		}
		id, err := queueRouteTest(q, *r, r.TestFailures == 1)
		if err != nil {
			return err
		}
		busy[r.HostID] = true
		r.TestExecutionID = id
		if err := routePut(q, r.State, *r); err != nil {
			return err
		}
	}
	return routeProblems(q, sight, kept)
}

// routeProblems opens one Problem for a route that is still down after its repair, or that fell soon after a passing
// test; routes of one host with one fault share it. It closes only when no route names it, so only on a passing test or
// a run that succeeded.
func routeProblems(q *Request, sight routeSeen, rows []db.RouteHealth) error {
	for i := range rows {
		r := &rows[i]
		if r.State != RouteDown || r.ProblemCause != "" || r.TestFailures < 2 && r.HeldUntil == nil {
			continue
		}
		cause := routeProblemCause + strings.Join([]string{r.HostID, r.AgentKind, r.AccountID, r.ProjectID}, ":")
		for _, o := range rows {
			if o.ProblemCause != "" && o.HostID == r.HostID && o.Fault == r.Fault {
				cause = o.ProblemCause
				break
			}
		}
		r.ProblemCause = cause
		if err := routePut(q, r.State, *r); err != nil {
			return err
		}
	}
	grouped := map[string][]db.RouteHealth{}
	for _, r := range rows {
		if r.State != RouteHealthy && r.ProblemCause != "" {
			grouped[r.ProblemCause] = append(grouped[r.ProblemCause], r)
		}
	}
	accounts, err := accountsAll(q)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, a := range accounts {
		names[a.ID] = deref(a.Name)
	}
	var current []Problem
	wake := false
	for _, cause := range slices.Sorted(maps.Keys(grouped)) {
		list := grouped[cause]
		first := list[0]
		var routes, causes []string
		var tested, read *time.Time // the last failed test; the last failure of any kind
		for _, r := range list {
			causes = append(causes, r.LastCause)
			if r.State == RouteDown && (read == nil || r.Since.After(*read)) {
				read = &r.Since
			}
			if r.PassedAt == nil && r.TestedAt != nil && (tested == nil || r.TestedAt.After(*tested)) {
				tested = r.TestedAt
			}
			routes = append(routes, fmt.Sprintf("%s · %s · project %s", r.AgentKind, firstString(names[r.AccountID], r.AccountID, "no account"), r.ProjectID))
		}
		stamp := func(t *time.Time) string {
			if t == nil {
				return "not yet"
			}
			return t.UTC().Format("2006-01-02 15:04 UTC")
		}
		why := fmt.Sprintf("Last test %s failed, after one repair (fetch, prune).", stamp(first.TestedAt))
		if first.HeldUntil != nil {
			why = fmt.Sprintf("It passed a test at %s and failed again soon after (%s); no test opens it before %s.", stamp(first.PassedAt), first.LastCause, stamp(first.HeldUntil))
			if first.PassedAt == nil {
				why = fmt.Sprintf("It failed soon after a passing test (%s); the last test at %s failed too.", first.LastCause, stamp(first.TestedAt))
			}
		}
		ended, err := routeWatchEnds(q, cause, causes, tested)
		if err != nil {
			return err
		}
		wake = wake || ended
		if tested != nil && (read == nil || tested.After(*read)) {
			read = tested
		}
		data := routeProblemData{first.HostID, routes, first.LastCause, first.Detail, stamp(first.TestedAt)}
		if old, err := routeClosedSince(q, cause, data, read); err != nil {
			return err
		} else if old {
			continue
		}
		current = append(current, Problem{Cause: cause, Rule: "route-down", RefreshText: true, RefreshData: true, Data: data,
			Text: fmt.Sprintf("Fleet cannot work on %s: %s. Routes: %s. %s Fleet tests again about every 10 minutes and closes this when a test passes or a run succeeds.",
				first.HostID, strings.TrimSuffix(first.Detail, "."), strings.Join(routes, "; "), why)})
	}
	open, err := q.db().ProblemsOpenOfSource(q.ctx(), routeProblemSrc)
	if err != nil {
		return err
	}
	if err := problemsSyncObserved(q, routeProblemSrc, current,
		func(db.ProblemsOpenOfSourceRow) (*Problem, bool, error) { return nil, false, nil }); err != nil {
		return err
	}
	for _, p := range current {
		isNew := !slices.ContainsFunc(open, func(o db.ProblemsOpenOfSourceRow) bool { return o.Cause == p.Cause })
		wake = wake || isNew
		row, err := q.db().ProblemOpenByCause(q.ctx(), p.Cause)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		problem, err := q.db().ProblemGet(q.ctx(), row.ID)
		if err != nil {
			return err
		}
		if problem.OwnerBotID == nil || problem.HeldAt != nil {
			continue
		}
		if isNew {
			if err := q.db().RouteProblemTriggersDue(q.ctx(), *problem.OwnerBotID); err != nil {
				return err
			}
		}
		stranded, err := q.db().RouteBotStranded(q.ctx(), *problem.OwnerBotID)
		if err != nil {
			return err
		}
		if stranded {
			if err := holdProblem(q, problem.ID, problem.Seq, problem.ProjectID, "fleet", "No route is left on which the duty bot can run: its run waits on a route that is down."); err != nil {
				return err
			}
		}
	}
	if wake && q.app != nil {
		afterCommit(q, q.app.wakeBots) // at once, also when no work waits
	}
	return nil
}

type routeProblemData struct {
	HostID string   `json:"hostId"`
	Routes []string `json:"routes"`
	Cause  string   `json:"routeCause"`
	Detail string   `json:"detail"`
	Tested string   `json:"lastTest"`
}

// routeClosedSince: somebody closed the Problem of these routes after their last failure, so there is nothing new to report.
// A later failure, another cause or another route opens it again, and so does a route that is still down after routeFallSoon:
// a test without a verdict leaves no later failure.
func routeClosedSince(q *Request, cause string, now routeProblemData, read *time.Time) (bool, error) {
	if read == nil {
		return false, nil
	}
	since := time.Now().Add(-routeFallSoon)
	if read.After(since) {
		since = *read
	}
	recent, err := q.db().ProblemRecentClosed(q.ctx(), db.ProblemRecentClosedParams{Cause: cause, Since: tsOf(&since)})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	p, err := q.db().ProblemGet(q.ctx(), recent.ID)
	if err != nil || deref(p.CloseReason) == "cleared" {
		return false, err
	}
	var was routeProblemData
	return json.Unmarshal(p.Data, &was) == nil && was.Cause == now.Cause && slices.Equal(was.Routes, now.Routes), nil
}

// routeWatchEnds ends the watch on a route's Problem when the route fails for another reason, or when a test after the start of
// the watch failed and work names no open task. problem_update refuses a new watch by the same rule (problemWorkOpenTask), so
// the same failure, tested about every 10 minutes, wakes nobody again.
func routeWatchEnds(q *Request, cause string, causes []string, failed *time.Time) (bool, error) {
	row, err := q.db().ProblemOpenByCause(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	p, err := q.db().ProblemGet(q.ctx(), row.ID)
	if err != nil || p.Phase != "watching" {
		return false, err
	}
	if slices.Contains(causes, jsonPathString(p.Data, "routeCause")) {
		if failed == nil || !failed.After(p.PhaseAt) {
			return false, nil
		}
		if open, err := problemWorkOpenTask(q, p.Work); err != nil || open {
			return false, err
		}
	}
	return true, q.db().RouteWatchEnd(q.ctx(), p.ID)
}
