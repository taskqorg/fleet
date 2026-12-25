package main

// "Check the project" (docs/contracts/execution-and-dispatch.md#project-readiness): every item a project needs, tested by
// the call the work makes, on request and once a day. It only starts the owners of each test: the host's readiness check,
// the grant's probe and the connection's check. projectReadinessOf reads their answers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const (
	// sharedTestAge: the answer of one service, credential and host is shared between projects this long.
	sharedTestAge = 5 * time.Minute

	projectCheckAskedKey = "project_check_asked:" // system_setting: per project, tests older than this are due
)

// dailyTestDue: each subject has its own time of day, so a day's tests spread over the hours.
func dailyTestDue(subject string, last, now int64) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(subject))
	offset := int64(h.Sum32()) % projectReadinessDailyMs
	return last < now-(now-offset)%projectReadinessDailyMs
}

// markProjectCheck: the project's host checks and tests from before the moment are due. A check asked for passes
// now less sharedTestAge; the writer of a settings or grant change passes now. The mark only moves forward, so a
// check asked for right after a change does not undo it.
func markProjectCheck(q *Request, pid string, before int64) error {
	if marked, err := askedProjectCheck(q, pid); err != nil || marked >= before {
		return err
	}
	_, err := unscoped(q, func() (struct{}, error) {
		return struct{}{}, q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: projectCheckAskedKey + pid,
			Value: jsonBytes(before), UpdatedBy: "system:readiness"})
	})
	return err
}

func askedProjectCheck(q *Request, pid string) (int64, error) {
	raw, err := unscoped(q, func() (json.RawMessage, error) {
		v, err := q.db().SystemSettingGet(q.ctx(), projectCheckAskedKey+pid)
		return json.RawMessage(v), err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(string(raw), 10, 64)
}

// readinessCheckStale: the host check was queued with other settings than the project has now.
func readinessCheckStale(command json.RawMessage, settings rawObject) bool {
	before := recOf(command)
	same := func(a, b json.RawMessage) bool { return !jsonGiven(a) && !jsonGiven(b) || sameJSON(a, b) }
	return projectReadinessInputsChanged(before, settings) || !same(before["profileIds"], settings["roles"]) ||
		slices.ContainsFunc([]string{"execution", "agentSiteAccess", "scripts", "contextSources"},
			func(key string) bool { return !same(before[key], settings[key]) })
}

func latestReadiness(q *Request, pid string) (map[string]db.ProjectHostPreparationLatestRow, error) {
	rows, err := unscoped(q, func() ([]db.ProjectHostPreparationLatestRow, error) {
		return q.db().ProjectHostPreparationLatest(q.ctx(), pid)
	})
	out := map[string]db.ProjectHostPreparationLatestRow{}
	for _, row := range rows {
		if row.Kind == "readiness" {
			out[deref(row.HostID)] = row
		}
	}
	return out, err
}

func readinessActive(row db.ProjectHostPreparationLatestRow) bool {
	return row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
}

// readinessCheckHosts: the hosts that check the project: its bound ones, and the publisher for an App repository.
func readinessCheckHosts(pid string, project rawObject) []string {
	settings := agentView[struct {
		Environments []projectEnvironment `json:"environments"`
		Repos        []projectRepo        `json:"repos"`
	}](project)
	var hosts []string
	for _, env := range settings.Environments {
		hosts = appendUnique(hosts, env.HostID)
	}
	if pid == "fleet" && slices.ContainsFunc(settings.Repos, func(r projectRepo) bool {
		ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
		return ok && projectpublisher.Required(ref)
	}) {
		hosts = appendUnique(hosts, projectpublisher.Executor)
	}
	return hosts
}

// checkProjects starts every test of the named projects that has no answer younger than sharedTestAge. Of several
// projects, a host gets one readiness check at a time: the rest stay asked and the minute pass starts them in turn. It answers, by project, the
// host jobs and whether a test is still running.
func checkProjects(q *Request, pids []string, callerSession string) (map[string][]contract.ProjectReadinessHost, bool, error) {
	now := nowMs()
	in, err := readReadinessInputs(q, now)
	if err != nil {
		return nil, false, err
	}
	out, checking := map[string][]contract.ProjectReadinessHost{}, false
	_, err = unscoped(q, func() (struct{}, error) {
		var none struct{}
		for _, pid := range pids {
			if err := markProjectCheck(q, pid, now-sharedTestAge.Milliseconds()); err != nil {
				return none, err
			}
			pending, err := testProjectAccess(q, in, pid, projectSettingsOf(q, pid), true)
			if err != nil {
				return none, err
			}
			checking = checking || pending
		}
		// All projects at once would put more checks on a host than it finishes in their deadlines.
		var due readinessQueue
		if len(pids) > 1 {
			if due, err = queueDueReadiness(q, now, callerSession, pids); err != nil {
				return none, err
			}
		}
		for _, pid := range pids {
			project := projectSettingsOf(q, pid)
			latest, err := latestReadiness(q, pid)
			if err != nil {
				return none, err
			}
			hosts := []contract.ProjectReadinessHost{}
			for _, hid := range readinessCheckHosts(pid, project) {
				known, err := knownHost(q, hid)
				if err != nil {
					return none, err
				}
				if !known {
					hosts = append(hosts, contract.ProjectReadinessHost{HostId: hid, Problem: ptr("unregistered host " + hid)})
					continue
				}
				askedAt, err := askedProjectCheck(q, pid)
				if err != nil {
					return none, err
				}
				h := contract.ProjectReadinessHost{HostId: hid}
				online := slices.ContainsFunc(in.online, func(o projectSetupHost) bool { return o.id == hid })
				row, checked := latest[hid]
				switch {
				case checked && !readinessCheckStale(readinessCommandProject(row), project) &&
					(row.CreatedAtMs >= askedAt || readinessActive(row) && now-row.CreatedAtMs < projectReadinessDailyMs):
					h.ExecutionId = row.ExecutionID
					checking = checking || online && readinessActive(row)
				case online && slices.ContainsFunc(due.busy, func(b string) bool { return b == hid }):
					h.Problem = ptr("the host runs another check; this one starts after it")
					checking = true
				default: // the publisher, or a host that is away: its job waits for it
					id, err := queueProjectReadiness(q, pid, hid, callerSession, project, "", false)
					if err != nil {
						return none, err
					}
					h.ExecutionId = &id
					checking = checking || online
				}
				hosts = append(hosts, h)
			}
			out[pid] = hosts
		}
		return none, nil
	})
	return out, checking, err
}

// accessNoAnswer: the test did not reach the access, so it says nothing about it: the network, or Fleet's own root
// login that runs the recipes. Only a refusal takes an access off.
func accessNoAnswer(text string) bool {
	// A refusal that names tables is one, whatever the tables are called.
	return !strings.HasPrefix(text, tablesRefused) && (noAnswerText(text) || strings.Contains(text, " as root: "))
}

// readinessGrantItem: an approved, not withdrawn access that serves the project's runs.
func readinessGrantItem(in *readinessInputs, g accessGrant) bool {
	database := g.Kind == "mysql" || g.Kind == "postgres"
	if g.State != "ready" && g.State != "failed" && g.State != "provisioning" || !database && g.Kind != "files" && g.Kind != "server" ||
		database && g.Level == "write" || in.owner == nil || !grantAudienceAllows(g, in.owner) {
		return false
	}
	name := deref(g.connection())
	return !slices.ContainsFunc(in.conns, func(c apiConnection) bool { return c.Name == name && c.Intake == "paused" })
}

// testProjectAccess starts the tests the coordinator makes itself: the probe of each access grant, which changes no
// right, and the check of each outside service. asked: on request, else the daily pass. pending: one is running.
func testProjectAccess(q *Request, in *readinessInputs, pid string, raw rawObject, asked bool) (pending bool, err error) {
	askedAt, err := askedProjectCheck(q, pid)
	if err != nil {
		return false, err
	}
	due := func(subject string, last int64) bool {
		// A check asked for has just marked: askedAt is now less sharedTestAge, or a later change.
		return last < askedAt || !asked && dailyTestDue(subject, last, in.now)
	}
	for _, g := range in.grants[pid] {
		if !readinessGrantItem(in, g) {
			continue
		}
		if _, err := q.db().AccessWorkGet(q.ctx(), g.ID); err == nil {
			pending = true
			continue
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		var last int64
		if g.Probe != nil {
			last = g.Probe.At
		}
		if due(g.ID, last) {
			// Under the grant's row lock: a probe must not replace the revoke someone queued meanwhile.
			row, err := q.db().AccessGrantLockState(q.ctx(), g.ID)
			if err != nil {
				return false, err
			}
			if row.State != "ready" && row.State != "failed" {
				continue
			}
			if err := accessQueue(q, g.ID, "", "probe"); err != nil {
				return false, err
			}
			pending = true
		}
	}
	settings := withResolvedRoles(q, raw)
	for _, c := range readinessServices(q, in, pid, settings, agentView[runSettings](settings)) {
		g := accessGuides[c.Provider]
		if g.probe == "" || !slices.Contains(c.Tools, g.probe) || g.paid && !asked {
			continue // no check, none granted, or a paid call nobody asked for
		}
		project := ""
		if !slices.Contains(c.Access.Projects, "*") && len(c.Access.Projects) > 0 {
			project = c.Access.Projects[0]
		}
		pending = queueServiceTest(q, c, project, due, in.calls[c.Name].HealthStartedAt) || pending
	}
	return pending, nil
}

// serviceTests: the connection checks asked for and running, and when each was last started (a check that could not
// call records nothing and must not repeat at once).
var serviceTests = struct {
	sync.Mutex
	waiting map[string]string // connection -> project of its token
	running map[string]bool
	started map[string]int64
	failed  map[string]int64 // when the last check could not call the service at all
}{waiting: map[string]string{}, running: map[string]bool{}, started: map[string]int64{}, failed: map[string]int64{}}

func serviceTestFailed(name string) int64 {
	serviceTests.Lock()
	defer serviceTests.Unlock()
	return serviceTests.failed[name]
}

func queueServiceTest(q *Request, c apiConnection, project string, due func(string, int64) bool, lastCall int64) bool {
	serviceTests.Lock()
	defer serviceTests.Unlock()
	if _, waiting := serviceTests.waiting[c.Name]; waiting || serviceTests.running[c.Name] {
		return true
	}
	a := runningApp // tests and tools have no gateway to call
	if a == nil || !due(c.Name, max(lastCall, serviceTests.started[c.Name])) {
		return false
	}
	afterCommit(q, func() {
		serviceTests.Lock()
		serviceTests.waiting[c.Name], serviceTests.started[c.Name] = project, nowMs()
		serviceTests.Unlock()
		runServiceTests(a)
	})
	return true
}

var runServiceTests = coalesced("project.service-tests", func(ctx context.Context, a *App) error {
	serviceTests.Lock()
	waiting := maps.Clone(serviceTests.waiting)
	clear(serviceTests.waiting)
	for name := range waiting {
		serviceTests.running[name] = true
	}
	serviceTests.Unlock()
	var failed []error
	for _, name := range slices.Sorted(maps.Keys(waiting)) {
		var c apiConnection
		err := a.store.Read(ctx, nil, func(q *Request) (err error) { c, err = connNamed(q, name); return })
		if err == nil {
			err = accessProbe(backgroundRequest(ctx, a, nil), c, waiting[name], accessGuides[c.Provider])
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", name, err))
		}
		serviceTests.Lock()
		delete(serviceTests.running, name)
		delete(serviceTests.failed, name)
		if err != nil {
			serviceTests.failed[name] = nowMs()
		}
		serviceTests.Unlock()
	}
	return errors.Join(failed...)
})

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "project-tests", 10*time.Minute, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				in, err := readReadinessInputs(q, nowMs())
				if err != nil {
					return err
				}
				ids, err := projectIDs(q)
				if err != nil {
					return err
				}
				for _, pid := range ids {
					if _, err := testProjectAccess(q, in, pid, projectSettingsOf(q, pid), false); err != nil {
						return err
					}
				}
				return nil
			})
		})
	})
}
