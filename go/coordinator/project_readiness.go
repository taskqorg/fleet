package main

// Project readiness (docs/contracts/execution-and-dispatch.md#readiness-and-placement): the one judgement of whether a
// project has what its work needs. The project page, the project list, project_readiness, the readiness Problems and
// the project preparation question read it. It reads stored evidence only and starts nothing.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const (
	itemProven    = contract.ProjectReadinessItemStateProven
	itemRefused   = contract.ProjectReadinessItemStateRefused
	itemNoAnswer  = contract.ProjectReadinessItemStateNoAnswer
	itemExpired   = contract.ProjectReadinessItemStateExpired
	itemNotTested = contract.ProjectReadinessItemStateNotTested

	readinessSinceKey = "project_readiness_since:" // system_setting: per project, since when each item's state holds
)

type readinessItem = contract.ProjectReadinessItem

// readinessInputs: what every project's answer reads, loaded once.
type readinessInputs struct {
	now      int64
	online   []projectSetupHost
	live     []hostRecord
	observed map[string][]contract.HostReadinessEntry // by online host
	grants   map[string][]accessGrant                 // by project
	conns    []apiConnection
	calls    map[string]db.AccessLastCallsRow // by connection
	accounts []accountRec
	refused  map[db.AccountHostHarnessRefusedRow]bool // harnesses a live host refuses
	owner    *Person
	stored   map[string]*readinessStored // by project, when read for all at once; else projectReadinessOf reads its own
	profiles map[string]rawObject        // by id, nil for an invalid one; see profile
}

// profile reads and validates an agent profile once: most projects name the same ones.
func (in *readinessInputs) profile(q *Request, id string) rawObject {
	p, read := in.profiles[id]
	if !read {
		p, _ = readTrustedProfile(q, id) // nil with an error
		if in.profiles == nil {
			in.profiles = map[string]rawObject{}
		}
		in.profiles[id] = p
	}
	return p
}

// readinessStored: what is stored about one project.
type readinessStored struct {
	head        []byte // the saved bundle
	latest      []db.ProjectHostPreparationLatestRow
	done        []db.ProjectHostPreparationLatestRow // the last finished check of a host whose latest one is not finished
	gate, since []byte                               // system_setting values; nil when none
	connections []readinessConnection
}

// readinessConnection: the answer about one repository's named connection.
type readinessConnection struct {
	item readinessItem
	name string
}

type readinessProject struct {
	id    string
	head  []byte // the saved bundle
	repos []projectRepo
}

// readinessFinished: row is a check that ProjectHostReadinessDone would return: it ended and did not time out as a whole.
func readinessFinished(row db.ProjectHostPreparationLatestRow) bool {
	return (row.ExecutionState == db.ExecutionStateSucceeded || row.ExecutionState == db.ExecutionStateFailed) &&
		!slices.ContainsFunc(agentView[contract.Readiness](row.ReadinessData).Checks, func(c contract.ReadinessCheck) bool {
			return c.Check == "project-readiness" && c.Status == contract.CheckStatusFailed
		})
}

// readReadinessStored reads the stored state of all projects in one all-rows block and one statement per kind: a
// row-scoped caller pays three statements for each such block.
func readReadinessStored(q *Request, projects []readinessProject) (map[string]*readinessStored, error) {
	out := map[string]*readinessStored{}
	ids, keys := []string{}, []string{}
	for _, p := range projects {
		out[p.id] = &readinessStored{head: p.head}
		ids = append(ids, p.id)
		keys = append(keys, readinessGateKey+p.id, readinessSinceKey+p.id)
	}
	_, err := unscoped(q, func() (struct{}, error) {
		var none struct{}
		latest, err := q.db().ProjectHostPreparationLatest(q.ctx(), ids)
		if err != nil {
			return none, err
		}
		open := db.ProjectHostReadinessDoneParams{} // only here can an older check be the last finished one
		for _, row := range latest {
			out[row.ProjectID].latest = append(out[row.ProjectID].latest, row)
			if row.Kind == "readiness" && !readinessFinished(row) {
				open.ProjectIds = append(open.ProjectIds, row.ProjectID)
				open.HostIds = append(open.HostIds, deref(row.HostID))
			}
		}
		if len(open.ProjectIds) > 0 {
			done, err := q.db().ProjectHostReadinessDone(q.ctx(), open)
			if err != nil {
				return none, err
			}
			for _, row := range done {
				out[row.ProjectID].done = append(out[row.ProjectID].done, db.ProjectHostPreparationLatestRow(row))
			}
		}
		settings, err := q.db().SystemSettingsByKeys(q.ctx(), keys)
		if err != nil {
			return none, err
		}
		for _, row := range settings {
			if pid, ok := strings.CutPrefix(row.Key, readinessGateKey); ok {
				out[pid].gate = row.Value
			} else {
				out[strings.TrimPrefix(row.Key, readinessSinceKey)].since = row.Value
			}
		}
		for _, p := range projects {
			// A repository's named connection serves publishing; the host's "remote" check proves reading the code.
			neverPublishes := publishingOff(p.head)
			for _, repo := range p.repos {
				if repo.Connection == "" || neverPublishes {
					continue
				}
				i, name, err := readinessRepoConnection(q, p.id, repo)
				if err != nil {
					return none, err
				}
				out[p.id].connections = append(out[p.id].connections, readinessConnection{i, name})
			}
		}
		return none, nil
	})
	return out, err
}

func readReadinessInputs(q *Request, now int64) (*readinessInputs, error) {
	in := &readinessInputs{now: now, observed: map[string][]contract.HostReadinessEntry{}, grants: map[string][]accessGrant{},
		calls: map[string]db.AccessLastCallsRow{}}
	var err error
	if in.online, err = projectSetupHosts(q, now); err != nil {
		return nil, err
	}
	_, err = unscoped(q, func() (struct{}, error) {
		var none struct{}
		var err error
		if in.live, err = hostsLive(q); err != nil {
			return none, err
		}
		observations, err := hostObservations(q)
		if err != nil {
			return none, err
		}
		for _, o := range observations {
			if slices.ContainsFunc(in.online, func(h projectSetupHost) bool { return h.id == o.ID }) {
				in.observed[o.ID] = o.Readiness
			}
		}
		grants, err := q.db().AccessGrantList(q.ctx(), "")
		if err != nil {
			return none, err
		}
		for _, row := range grants {
			in.grants[row.ProjectID] = append(in.grants[row.ProjectID], accessGrantOf(db.AccessGrantGetRow(row)))
		}
		if in.conns, err = apiConnectionAll(q); err != nil {
			return none, err
		}
		names := make([]string, len(in.conns))
		for i, c := range in.conns {
			names[i] = c.Name
		}
		calls, err := connectionLastCalls(q, names, true)
		if err != nil {
			return none, err
		}
		for _, c := range calls {
			in.calls[c.Connection] = c
		}
		if in.accounts, err = accountRecs(q); err != nil {
			return none, err
		}
		if email := ownerEmail(q); email != "" {
			in.owner, err = resolveAccessTx(q.ctx(), q.tx, email)
		}
		return none, err
	})
	if err != nil {
		return nil, err
	}
	// Under the caller's own row scope, not unscoped: a host row the caller cannot see refuses nothing.
	ids := make([]string, len(in.live))
	for n, h := range in.live {
		ids[n] = h.ID
	}
	var harnesses []string
	for _, h := range contract.Vocabulary.Harnesses {
		harnesses = append(harnesses, h.ID)
	}
	in.refused, err = harnessesRefused(q, ids, harnesses)
	return in, err
}

// readinessReport: one project's answer and what its readers need beside it.
type readinessReport struct {
	setup        contract.ProjectSetup
	access       contract.ProjectSiteAccess
	causes       map[string]string   // item key -> what several projects can share: a server, a host, a connection
	ownerMissing map[string][]string // by host: steps only the owner can take (the preparation question)
	wave         bool                // a preparation or check is in flight
	gate         readinessGate
	pipelineHeld bool // the current readings do not prove every pipeline policy safe
}

func readinessItemKey(i readinessItem) string {
	return string(i.Kind) + "|" + i.Label + "|" + deref(i.HostId)
}
func readinessStateKey(i readinessItem) string { return fmt.Sprintf("%s|%t", i.State, i.SetUp) }

// readinessBad: known to be missing. readinessUnsure: no real test says either way.
func readinessBad(i readinessItem) bool {
	return i.Kind != contract.ProjectReadinessItemKindPolicy && (!i.SetUp || i.State == itemRefused || i.State == itemExpired)
}

// An item with no actor that is not proven is one Fleet has no way to test: it is shown and holds nothing.
func readinessUnsure(i readinessItem) bool {
	return i.Kind != contract.ProjectReadinessItemKindPolicy && !readinessBad(i) && i.State != itemProven && i.Actor != ""
}

// readinessUntestable marks such an item. A refusal it did get stands.
func readinessUntestable(i *readinessItem) {
	if i.State != itemProven && i.State != itemRefused {
		i.Actor = ""
	}
}

func readinessCounts(items []readinessItem) (bad, unsure int) {
	for _, i := range items {
		if readinessBad(i) {
			bad++
		} else if readinessUnsure(i) {
			unsure++
		}
	}
	return bad, unsure
}

func readinessStateOf(items []readinessItem) contract.ProjectSetupState {
	switch bad, unsure := readinessCounts(items); {
	case bad > 0:
		return contract.ProjectSetupStateNotReady
	case unsure > 0:
		return contract.ProjectSetupStateNotProven
	}
	return contract.ProjectSetupStateReady
}

var readinessCode = regexp.MustCompile(`^[a-z0-9-]{1,80}$`)

// safeReason: a registered reason code; free text can carry addresses and paths and is never repeated.
func safeReason(reason string) string {
	if readinessCode.MatchString(reason) {
		return reason
	}
	return ""
}

func noAnswerText(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "timeout") || strings.Contains(text, "timed out") || strings.Contains(text, "unreachable") ||
		strings.Contains(text, "connection refused") || strings.Contains(text, "no route")
}

func readinessNew(kind contract.ProjectReadinessItemKind, label, host string) readinessItem {
	return readinessItem{Kind: kind, Label: label, HostId: optStr(host), State: itemNotTested, SetUp: true,
		Actor: "Fleet", Next: readinessNoResult}
}

// readinessNoResult: the reason of an item no test has a result for, until its reader names a closer one.
const readinessNoResult = "Not checked: no test result is stored"

// readinessUnchecked says why a host check left an item untested, when nothing closer did; at is when the check ended.
func readinessUnchecked(i *readinessItem, host string, at int64) {
	switch {
	case i.State != itemNotTested || i.Next != readinessNoResult:
	case at == 0:
		i.Next = "Not checked: no finished readiness check of " + host + " counts for its current start and project setup"
	default:
		i.Next = "Not checked: the readiness check of " + host + " reported no result for it"
	}
}

func readinessProve(i *readinessItem, test string, at int64) {
	i.State, i.Test, i.Actor, i.Next = itemProven, test, "", ""
	if at > 0 {
		i.TestedAt = ptr(at)
	}
}

func readinessFail(i *readinessItem, state contract.ProjectReadinessItemState, test string, at int64, actor, next string) {
	i.State, i.Test, i.Actor, i.Next = state, test, actor, next
	if at > 0 {
		i.TestedAt = ptr(at)
	}
}

func readinessMissing(i *readinessItem, actor, next string) {
	i.SetUp, i.Actor, i.Next = false, actor, next
}

// readinessCheckItem folds the checks a host's readiness run made of one thing: any failure refuses it, else any answer
// that is not ok is no answer, else proven. No check leaves it not tested.
func readinessCheckItem(i *readinessItem, checks []contract.ReadinessCheck, test string, at int64, actor string, next func(contract.ReadinessCheck) string) {
	for _, status := range []contract.CheckStatus{contract.CheckStatusFailed, contract.CheckStatusUnknown, contract.CheckStatusOk} {
		for _, c := range checks {
			if c.Status != status {
				continue
			}
			switch status {
			case contract.CheckStatusOk:
				readinessProve(i, test, at)
			case contract.CheckStatusFailed:
				readinessFail(i, itemRefused, test, at, actor, next(c))
				i.Note = optStr(safeReason(deref(c.Reason)))
			default:
				readinessFail(i, itemNoAnswer, test, at, "Fleet", "Repeats at the next readiness check")
			}
			return
		}
	}
}

type readinessJobs struct {
	prep, done *db.ProjectHostPreparationLatestRow
	active     bool
}

// readinessAnswers: what a stored check answered. The executor records its own timeout as a failure: that is no answer.
func readinessAnswers(raw []byte) contract.Readiness {
	var data contract.Readiness
	_ = json.Unmarshal(raw, &data)
	for n, c := range data.Checks {
		if strings.HasSuffix(deref(c.Reason), "-deadline") {
			data.Checks[n].Status = contract.CheckStatusUnknown
		}
	}
	return data
}

// readinessHostJobs: each host's latest preparation and latest finished readiness check of the current repositories,
// connections and checkouts. A check that timed out as a whole is no check (the query keeps the one before it), and a
// restart voids none: keepProof ends a proof by its age. rows hold the checks of the current settings only.
func readinessHostJobs(in *readinessInputs, rows []db.ProjectHostPreparationLatestRow, cfg preparationSettings) (map[string]*readinessJobs, bool) {
	out, wave := map[string]*readinessJobs{}, false
	for _, row := range rows {
		host := deref(row.HostID)
		if row.Kind != "readiness" && !commandMatchesProject(row.Kind, row.CommandPayload, cfg, host) {
			continue
		}
		online := slices.ContainsFunc(in.online, func(h projectSetupHost) bool { return h.id == host })
		active := row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
		jobs := out[host]
		if jobs == nil {
			jobs = &readinessJobs{}
			out[host] = jobs
		}
		switch {
		case active:
			jobs.active = true
			if online || in.now-row.CreatedAtMs < projectPreparationWaveGraceMs {
				wave = true
			}
		case row.Kind == "readiness":
			jobs.done = &row
		default:
			jobs.prep = &row
		}
	}
	return out, wave
}

// readinessRoles: the harnesses the project's roles need, each with its roles.
func readinessRoles(q *Request, in *readinessInputs, settings rawObject) map[string][]string {
	out := map[string][]string{}
	for role, id := range presetSettingsOf(settings).Roles {
		if id == "" {
			continue
		}
		harness := "codex"
		if profile := in.profile(q, id); profile != nil {
			harness = firstString(agentView[agentProfile](profile).Harness, harness)
		}
		out[harness] = append(out[harness], role)
		slices.Sort(out[harness])
	}
	return out
}

// readinessAccount: whether an account that may serve the project is signed in for harness on host.
func readinessAccount(in *readinessInputs, pid, host, harness string, roles []string) readinessItem {
	i := readinessNew(contract.ProjectReadinessItemKindAccount,
		fmt.Sprintf("%s account for %s", readinessHarnessLabel(harness), strings.Join(roles, ", ")), host)
	allowed := !in.refused[db.AccountHostHarnessRefusedRow{HostID: host, Harness: harness}]
	var found []accountBinding
	for _, a := range in.accounts {
		if !allowed || a.Harness != harness || a.Intake == "paused" || deref(a.ProjectID) != "" && *a.ProjectID != pid ||
			(in.owner == nil || a.Holder != in.owner.Email) && !slices.Contains(takeProjectsOf(a.Take), pid) {
			continue
		}
		if b := a.binding(host, nil, false); b != nil {
			found = append(found, *b)
		}
	}
	i.Next = "Not checked: no sign-in check of this account is stored for this host"
	for _, b := range found {
		if at, ok := jsonAs[int64](b.ObservedAt); ok && at > 0 && deref(b.Readiness) == "ready" && deref(b.Binding) != "" {
			readinessProve(&i, "account sign-in check", at)
			return i
		}
	}
	for _, b := range found {
		at, _ := jsonAs[int64](b.ObservedAt)
		switch {
		case bindingSignInExpired(b, in.now):
			readinessFail(&i, itemExpired, "account sign-in check", at, "Subscription holder", "Start a new sign-in")
			return i
		case at > 0 && deref(b.Readiness) != "ready":
			readinessFail(&i, itemRefused, "account sign-in check", at, "Subscription holder", "Sign in to the account on the host")
		}
	}
	if len(found) == 0 {
		readinessMissing(&i, "Fleet owner", "Add a "+readinessHarnessLabel(harness)+" account on this host")
	}
	return i
}

// readinessHostItems: what one host must have for the project.
func readinessHostItems(in *readinessInputs, pid string, cfg runSettings, prep preparationSettings,
	host string, jobs *readinessJobs, roles map[string][]string, site siteAccessProject, report *readinessReport) []readinessItem {
	var data contract.Readiness
	var at int64
	if jobs != nil && jobs.done != nil {
		at = jobs.done.ObservedAtMs
		if len(jobs.done.ReadinessData) > 0 {
			data = readinessAnswers(jobs.done.ReadinessData)
		}
	}
	checks := func(match func(contract.ReadinessCheck) bool) []contract.ReadinessCheck {
		var out []contract.ReadinessCheck
		for _, c := range data.Checks {
			if match(c) {
				out = append(out, c)
			}
		}
		return out
	}
	owed := func(step string, actionable bool) {
		if actionable {
			report.ownerMissing[host] = appendUnique(report.ownerMissing[host], step)
		}
	}
	env := slices.IndexFunc(cfg.Environments, func(e projectEnvironment) bool { return e.HostID == host })
	var binding *projectEnvironment
	if b := prep.primaryBinding(host); b != nil {
		binding = b
	} else if env >= 0 {
		binding = &cfg.Environments[env]
	}
	var paths []string // every checkout bound on this host
	for _, e := range cfg.Environments {
		if e.HostID == host {
			paths = appendUnique(paths, e.CheckoutPath)
		}
	}
	if binding != nil {
		paths = appendUnique(paths, binding.CheckoutPath)
	}
	var items []readinessItem
	forge := cfg.Execution != nil && cfg.Execution.Forge
	for _, repo := range cfg.Repos {
		slug, app := repo.ID, false
		ref, parsed := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if parsed {
			slug, app = ref.Slug, projectpublisher.Required(ref)
		}
		code := readinessNew(contract.ProjectReadinessItemKindCode, "Repository read "+slug, host)
		read := "git ls-remote"
		if slices.ContainsFunc(data.Checks, func(c contract.ReadinessCheck) bool {
			return c.Check == "remote" && c.Target == repo.ID && deref(c.Reason) == contract.CheckFetched
		}) {
			read = "git fetch"
		}
		readinessCheckItem(&code, checks(func(c contract.ReadinessCheck) bool {
			return c.Check == "remote" && c.Target == repo.ID || c.Check == "instruction-sources"
		}), read, at, "Host administrator", func(c contract.ReadinessCheck) string {
			reason, _, _ := strings.Cut(deref(c.Reason), ": ") // the code
			step, actionable := missingRemoteText(reason, slug, repo.Connection)
			step = firstString(safeStep(step, reason), "Fix the repository read on the host")
			owed(step, actionable)
			return step
		})
		// instruction-sources alone is no proof that the repository was read
		if code.State == itemProven && len(checks(func(c contract.ReadinessCheck) bool { return c.Check == "remote" && c.Target == repo.ID })) == 0 {
			code = readinessNew(code.Kind, code.Label, host)
		}
		items = append(items, code)
		if !forge || app {
			continue
		}
		publish := readinessNew(contract.ProjectReadinessItemKindPublishing, "Publishing "+slug, host)
		readinessPublishing(&publish, data.Checks, ref, mergeTarget(repo), at, owed)
		items = append(items, publish)
		if parsed {
			items = append(items, readinessForgeHygiene(repo, ref, host, data.Checks, at))
		}
	}
	if bound := len(paths) > 0 || env >= 0; bound || len(checks(func(c contract.ReadinessCheck) bool { return c.Check == "checkout" })) > 0 {
		checkout := readinessNew(contract.ProjectReadinessItemKindCheckout, "Checkout", host)
		switch {
		case jobs != nil && jobs.prep != nil && jobs.prep.ExecutionState == db.ExecutionStateFailed:
			// A failed preparation is not cleared by a later check that only sees .git.
			step, actionable := missingCheckoutText(jobs.prep.ExecutionError, repoDisplaySlug(prep.primaryRepo()), deref(prep.primaryRepo().Connection))
			step = firstString(safeStep(step, jobs.prep.ExecutionError), "Prepare the checkout again")
			owed(step, actionable)
			readinessFail(&checkout, itemRefused, "checkout preparation", jobs.prep.ObservedAtMs, "Host administrator", step)
		default:
			// A check counts for the path it names (the host's name when nothing is bound), and only all paths prove.
			got := checks(func(c contract.ReadinessCheck) bool {
				return c.Check == "checkout" && (len(paths) == 0 || slices.Contains(paths, c.Target))
			})
			if slices.ContainsFunc(paths, func(path string) bool {
				return !slices.ContainsFunc(got, func(c contract.ReadinessCheck) bool { return c.Target == path && c.Status == contract.CheckStatusOk })
			}) {
				got = slices.DeleteFunc(got, func(c contract.ReadinessCheck) bool { return c.Status == contract.CheckStatusOk })
			}
			readinessCheckItem(&checkout, got, "checkout check", at,
				"Host administrator", func(contract.ReadinessCheck) string { return "Prepare the checkout on the host" })
		}
		items = append(items, checkout)
		if bound {
			items = append(items, readinessWrite(in.observed[host], pid, host, paths))
			cleanup := readinessNew(contract.ProjectReadinessItemKindHygiene, "Host cleanup", host)
			readinessCheckItem(&cleanup, checks(func(c contract.ReadinessCheck) bool {
				return c.Check == contract.CheckHostCleanup && c.Target == host
			}), "cleanup policy and teardown syntax check", at, "Host administrator", func(c contract.ReadinessCheck) string {
				if deref(c.Reason) == "invalid-teardown-script" {
					return "Correct the shell syntax of scripts.teardown in Projects › Setup"
				}
				return "Use documented cleanup.keepWhen values in Projects › Setup"
			})
			items = append(items, cleanup)
		}
	}
	if cfg.Execution != nil {
		for _, tool := range cfg.Execution.Tools {
			i := readinessNew(contract.ProjectReadinessItemKindTool, "Tool "+tool, host)
			got := checks(func(c contract.ReadinessCheck) bool { return c.Check == "tool:"+tool })
			// One account that runs the tool is enough.
			started := slices.ContainsFunc(got, func(c contract.ReadinessCheck) bool {
				return c.Status == contract.CheckStatusOk && deref(c.Reason) == contract.CheckStarted
			})
			if ok := slices.IndexFunc(got, func(c contract.ReadinessCheck) bool { return c.Status == contract.CheckStatusOk }); ok >= 0 {
				got = got[ok : ok+1]
			}
			actor, step := "Host administrator", "Install "+tool+" on the host"
			if slices.ContainsFunc(got, func(c contract.ReadinessCheck) bool {
				return strings.Contains(deref(c.Reason), contract.BrowserNotGranted)
			}) {
				actor, step = "Fleet owner", "Add the project's browser grant for the host"
			}
			readinessCheckItem(&i, got, "tool start check", at, actor, func(contract.ReadinessCheck) string { return step })
			if at > 0 && len(got) == 0 { // a finished check said nothing of it: no account there runs the roles' tools
				readinessUntestable(&i)
			}
			if tool == "browser" && i.State == itemProven && !started {
				i = readinessNew(i.Kind, i.Label, host)
				i.Note, i.Next = ptr("Installed"), "Not checked: the browser start; the host check recorded none"
				// The executor only looks for the files then (executor/readiness.go).
				if site.Config != nil && site.Config.Mode != contract.AgentSiteAccessModeWeb {
					i.Next = "Not checked: the browser start; the project declares no web site"
					readinessUntestable(&i)
				}
			}
			items = append(items, i)
		}
	}
	for _, c := range checks(func(c contract.ReadinessCheck) bool {
		return (c.Check == "setup" || c.Check == "project-check") && c.Status != contract.CheckStatusOk
	}) {
		label := map[string]string{"setup": "Setup command", "project-check": "Project check"}[c.Check]
		i := readinessNew(contract.ProjectReadinessItemKindTool, label, host)
		readinessCheckItem(&i, []contract.ReadinessCheck{c}, "readiness check", at, "Host administrator",
			func(contract.ReadinessCheck) string {
				return "Fix what the " + strings.ToLower(label) + " needs on the host"
			})
		items = append(items, i)
	}
	for _, harness := range slices.Sorted(maps.Keys(roles)) {
		account := readinessAccount(in, pid, host, harness, roles[harness])
		if account.State != itemProven && slices.ContainsFunc(in.observed[host], func(e contract.HostReadinessEntry) bool {
			return harness == "claude" && e.Check == readinessCheckClaudeLogin && e.State == contract.ReadinessProbeStateFailed
		}) {
			readinessFail(&account, itemRefused, "account sign-in check", 0, "Host administrator", "Sign in to Claude on the host")
			account.SetUp = true
		}
		items = append(items, account)
	}
	offline := !slices.ContainsFunc(in.online, func(h projectSetupHost) bool { return h.id == host })
	for n := range items {
		i := &items[n]
		readinessUnchecked(i, host, at)
		if offline {
			i.State, i.Actor, i.Next = itemNoAnswer, "Host administrator", "Start the host: it does not answer"
		}
		cause := "host:" + host
		if i.Kind == contract.ProjectReadinessItemKindAccount {
			cause += ":" + i.Label
		}
		report.causes[readinessItemKey(*i)] = cause
	}
	return items
}

// safeStep drops a step that would repeat a reason that is not a registered code.
func safeStep(step, reason string) string {
	if reason != "" && safeReason(reason) == "" {
		return ""
	}
	return step
}

func mergeTarget(r projectRepo) string {
	return contract.ForgeMergeTarget(r.Remote, firstString(r.DefaultBranch, "main"))
}

func readinessForgeHygiene(repo projectRepo, ref contract.RepoRef, host string, checks []contract.ReadinessCheck, at int64) readinessItem {
	item := readinessNew(contract.ProjectReadinessItemKindHygiene, "Source branch cleanup "+ref.Slug, host)
	next := "Enable Automatically delete head branches under Settings › General › Pull Requests for " + ref.Slug
	if ref.Provider == "gitlab" {
		next = "Enable Delete source branch when merge request is accepted under Settings › Merge requests for " + ref.Slug
	}
	target := mergeTarget(repo)
	checks = slices.DeleteFunc(slices.Clone(checks), func(c contract.ReadinessCheck) bool {
		return c.Check != contract.CheckForgeHygiene || c.Target != target
	})
	readinessCheckItem(&item, checks, "repository settings read", at, "Repository owner", func(contract.ReadinessCheck) string { return next })
	if item.State == itemNoAnswer {
		item.Actor, item.Next = "Repository owner", "Verify the setting in the forge. If disabled, "+strings.ToLower(next[:1])+next[1:]
	}
	return item
}

// readinessPublishing: publishing to one repository is proven only by a host's merge check of that repository: allowed,
// or with branch rules it could not read but the repository visible to the publishing API (noted, refuses nothing). The
// forge login and the granted-repository list can refuse it, never prove it.
func readinessPublishing(i *readinessItem, all []contract.ReadinessCheck, ref contract.RepoRef, target string, at int64, owed func(string, bool)) {
	var got []contract.ReadinessCheck
	var proof *contract.ReadinessCheck
	undetermined := false
	for _, c := range all {
		switch {
		case c.Check == "forge" || c.Check == "forge-repo" && strings.HasSuffix(c.Target, ref.Slug):
			if c.Status != contract.CheckStatusOk {
				got = append(got, c)
			}
		// A dry run can refuse; it does not prove the merge right.
		case c.Check == contract.CheckPush && c.Target == target:
			if c.Status != contract.CheckStatusOk {
				got = append(got, c)
			}
		// Exactly this repository: one slug can begin another (group/app, group/app-web).
		case c.Check == "forge-merge" && c.Target == target:
			if c.Status == contract.CheckStatusUnknown {
				// Any other unknown has its own cause (no credential store, no answer): it says nothing of branch rules.
				if !c.RulesUnread() {
					undetermined = true
					continue
				}
				i.Note = ptr("Branch rules cannot be read")
				c.Status = contract.CheckStatusOk
			}
			if c.Status == contract.CheckStatusOk {
				proof = &c
			} else {
				got = append(got, c)
			}
		}
	}
	if proof != nil {
		got = append(got, *proof)
	} else if undetermined {
		i.Next = "Not checked: the right to merge; the merge check could not determine it"
	}
	readinessCheckItem(i, got, "forge access check", at, "Fleet owner", func(c contract.ReadinessCheck) string {
		// The reason's code, never its free detail.
		code, _, _ := strings.Cut(deref(c.Reason), ":")
		if code != "" {
			code = firstString(safeReason(code), "check-failed")
		}
		step, actionable := missingForgeText(c.Check, code, ref.Slug)
		if step == "" {
			return "Grant publishing access to " + ref.Slug
		}
		owed(step, actionable)
		return step
	})
}

// readinessRepoConnection: the delivery reader's own answer for a repository: the connection it picks has an active key,
// and a read token for the project is granted it (mintReadToken).
// Its caller reads under the all-rows scope.
func readinessRepoConnection(q *Request, pid string, repo projectRepo) (i readinessItem, name string, err error) {
	slug, keyed := repo.ID, false
	name = repo.Connection
	if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok {
		owner, _, _ := strings.Cut(ref.Slug, "/")
		slug = ref.Slug
		var picked string
		if ref.Provider == "github" {
			picked, _, keyed, err = githubConnectionOf(q, owner)
		} else {
			picked, _, keyed, err = gitlabConnectionOf(q, ref.Host, owner, name)
		}
		if err != nil {
			return i, name, err
		}
		if keyed {
			name = picked
		}
	}
	m, err := mintSpecs(q, mintRun{ProjectID: &pid, Step: true, SystemActor: new("coordinator")}, []string{name})
	names := m.names
	i = readinessNew(contract.ProjectReadinessItemKindCode, "Connection for "+slug, "")
	if keyed && len(names) > 0 {
		readinessProve(&i, "connection grant", 0)
	} else {
		readinessMissing(&i, "Fleet owner", "Connection "+name+" is not granted to this project")
	}
	return i, name, err
}

// readinessCall: what the last real call through a connection said; false when it had none.
func readinessCall(i *readinessItem, call db.AccessLastCallsRow, test string) bool {
	if call.HealthStartedAt == 0 {
		return false
	}
	switch {
	case call.HealthState == "succeeded":
		readinessProve(i, test, call.HealthStartedAt)
	case noAnswerText(call.HealthCode):
		readinessFail(i, itemNoAnswer, test, call.HealthStartedAt, "Fleet owner", "Check that the service answers")
	case call.HealthState == "failed" || call.HealthState == "cancelled":
		readinessFail(i, itemRefused, test, call.HealthStartedAt, "Fleet owner", "Fix the access, then call it again")
		i.Note = optStr(safeReason(call.HealthCode))
	default:
		return false
	}
	return true
}

// readinessGrant: one access approved for the project's agents, by its newest real test.
func readinessGrant(g accessGrant, call db.AccessLastCallsRow, now int64) readinessItem {
	var label string
	switch g.Kind {
	case "mysql":
		label = "MySQL database " + deref(g.Scope.Database)
	case "postgres":
		label = "PostgreSQL database " + deref(g.Scope.Database)
	case "files":
		label = "Folders"
	default:
		label = "Server commands"
	}
	label += " on " + g.ServerID
	if g.Level == "write" {
		label += " (write)"
	}
	i := readinessNew(map[string]contract.ProjectReadinessItemKind{"mysql": contract.ProjectReadinessItemKindDatabase,
		"postgres": contract.ProjectReadinessItemKindDatabase, "files": contract.ProjectReadinessItemKindFolder,
		"server": contract.ProjectReadinessItemKindServer}[g.Kind], label, "")
	switch {
	case g.State == "provisioning":
		i.Next = "Not checked: provisioning is running"
	case g.Kind == "files":
		i.Next = "Not checked: the project check runs no folder probe, which may remove its own marker file"
	default:
		i.Next = "Not checked: no probe of this access is stored"
	}
	var probeAt int64
	if g.Probe != nil {
		probeAt = g.Probe.At
	}
	// A refused table stands until a probe reads it: a good call of another table says nothing of it. The names stay with
	// the grant: this answer has a wider audience.
	if g.Probe != nil && strings.HasPrefix(deref(g.Probe.Error), tablesRefused) {
		readinessFail(&i, itemRefused, "access probe", probeAt, "Fleet owner", "Fix the access on the server, then check the grant")
	} else if call.HealthStartedAt > probeAt && (g.State != "failed" || call.HealthState == "succeeded") && readinessCall(&i, call, "agent call") {
		// judged by the call
	} else if g.Probe != nil && g.Probe.Ok && g.State != "failed" {
		readinessProve(&i, "access probe", probeAt)
	} else if g.Probe != nil && (g.State != "failed" || noAnswerText(deref(g.Probe.Error))) {
		// A failed probe that left the access on is no refusal (accessWorkRecord decides that).
		readinessFail(&i, itemNoAnswer, "access probe", probeAt, "Fleet owner", "Check that the server answers, then check the grant")
	} else if g.Probe != nil || g.State == "failed" {
		readinessFail(&i, itemRefused, "access probe", probeAt, "Fleet owner", "Fix the access on the server, then check the grant")
	}
	if g.ExpiresAt != nil && g.ExpiresAt.UnixMilli() <= now {
		readinessFail(&i, itemExpired, i.Test, valueOr(i.TestedAt), "Fleet owner", "Ask for the access again")
		i.Since = g.expiryMs()
	}
	return i
}

// readinessSites: each declared site as this one host verified it.
func readinessSites(q *Request, in *readinessInputs, pid string, site siteAccessProject, host string, report *readinessReport) []readinessItem {
	if site.Config == nil || site.Config.Mode != contract.AgentSiteAccessModeWeb || len(site.Config.Targets) == 0 {
		return nil
	}
	at := slices.DeleteFunc(slices.Clone(in.online), func(h projectSetupHost) bool { return h.id != host })
	var out []readinessItem
	for _, t := range projectSiteSetup(q, pid, site, at, in.now).Targets {
		i := readinessSite(t)
		i.HostId = ptr(host)
		if len(at) == 0 {
			i.State, i.Actor, i.Next = itemNoAnswer, "Host administrator", "Start the host: it does not answer"
		}
		report.causes[readinessItemKey(i)] = "host:" + host
		out = append(out, i)
	}
	return out
}

// siteProblemNames: the site Problem (project_site_problems.go) is open for this item's target: it judges a target over
// all hosts and opens for a missing or blocked one, and for a web project with no target.
func siteProblemNames(access contract.ProjectSiteAccess, i readinessItem) bool {
	return len(access.Targets) == 0 || slices.ContainsFunc(access.Targets, func(t contract.ProjectSiteAccessTarget) bool {
		return i.Label == "Site "+t.TargetId &&
			(t.State == contract.ProjectSetupCheckStateMissing || t.State == contract.ProjectSetupCheckStateBlocked)
	})
}

// readinessWrite: the write probe of every checkout bound on the host; one refusal refuses, all passing prove.
func readinessWrite(observed []contract.HostReadinessEntry, pid, host string, paths []string) readinessItem {
	i := readinessNew(contract.ProjectReadinessItemKindWrite, "Right to write", host)
	passed, at := 0, int64(0)
	for _, path := range paths {
		for _, e := range observed {
			if e.Check != readinessCheckWorktreeWrite || deref(e.Project) != pid || deref(e.Target) != path {
				continue
			}
			if e.State == contract.ReadinessProbeStateFailed {
				readinessFail(&i, itemRefused, "worktree write probe", valueOr(e.CheckedAt), "Host administrator",
					"Grant the executor write access to the checkout")
				i.Since = e.Since
				return i
			}
			if e.State == contract.ReadinessProbeStatePassed {
				passed, at = passed+1, valueOr(e.CheckedAt)
				break
			}
		}
	}
	i.Next = "Not checked: the host has reported no write probe of every bound checkout"
	if len(paths) > 0 && passed == len(paths) {
		readinessProve(&i, "worktree write probe", at)
	}
	return i
}

// readinessServices: the outside services approved for the project's agents: those opened to the project, and those its
// role and worker profiles name that are open to every project. Project access grants and sites are items of their own.
func readinessServices(q *Request, in *readinessInputs, pid string, settings rawObject, cfg runSettings) []apiConnection {
	named := map[string]bool{}
	var profiles []string
	for _, id := range presetSettingsOf(settings).Roles {
		profiles = append(profiles, id)
	}
	if cfg.Execution != nil {
		profiles = append(profiles, cfg.Execution.Profiles...)
	}
	for _, id := range profiles {
		if profile := in.profile(q, id); profile != nil {
			for _, name := range agentView[struct {
				Connections []string `json:"connections"`
			}](profile).Connections {
				named[name] = true
			}
		}
	}
	var out []apiConnection
	for _, c := range in.conns {
		own := slices.Contains(c.Access.Projects, pid)
		if c.Intake == "paused" || isAccessProvider(c.Provider) || contract.ProjectHTTPSiteOnly(c.Provider, c.Tools) ||
			!own && !(named[c.Name] && slices.Contains(c.Access.Projects, "*")) {
			continue
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b apiConnection) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func readinessSite(t contract.ProjectSiteAccessTarget) readinessItem {
	i := readinessNew(contract.ProjectReadinessItemKindSite, "Site "+t.TargetId, "")
	at, reason := valueOr(t.CheckedAt), t.ReasonCode
	switch t.State {
	case contract.ProjectSetupCheckStateReady:
		readinessProve(&i, "site identity probe", at)
	case contract.ProjectSetupCheckStateMissing:
		readinessMissing(&i, "Fleet owner", "Set up the site access: "+safeReason(reason))
	case contract.ProjectSetupCheckStateBlocked:
		state := itemRefused
		if reason == "credential_expired" {
			state = itemExpired
		} else if reason == "probe_failed" || reason == "runtime_unavailable" {
			state = itemNoAnswer
		}
		readinessFail(&i, state, "site identity probe", at, "Fleet owner", "Repair the site access: "+safeReason(reason))
	default:
		i.Next = "Not checked: the site identity; " + firstString(strings.ReplaceAll(reason, "_", " "), "no probe result")
	}
	return i
}

type readinessSince struct {
	State   string          `json:"state"`
	Since   int64           `json:"since"`
	Missing []readinessItem `json:"missing,omitzero"` // only of the project's own state (key ""), for listedReadiness
}

func storedReadinessSince(q *Request, pid string) (map[string]readinessSince, error) {
	raw, err := unscoped(q, func() (json.RawMessage, error) {
		v, err := q.db().SystemSettingGet(q.ctx(), readinessSinceKey+pid)
		return json.RawMessage(v), err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]readinessSince{}
	return out, json.Unmarshal(raw, &out)
}

// rememberReadinessSince keeps the moment each item entered its state; the minute pass is its one writer.
func rememberReadinessSince(q *Request, pid string, r readinessReport, now int64) error {
	stored, err := storedReadinessSince(q, pid)
	if err != nil {
		return err
	}
	next := map[string]readinessSince{}
	all := slices.Clone(r.setup.Items)
	for _, h := range r.setup.Hosts {
		all = append(all, h.Items...)
	}
	for _, i := range all {
		next[readinessItemKey(i)] = readinessSince{State: readinessStateKey(i), Since: cmp.Or(valueOr(i.Since), now)}
	}
	next[""] = readinessSince{State: string(r.setup.State), Since: cmp.Or(valueOr(r.setup.Since), now), Missing: readinessSummary(pid, r.setup).Missing}
	if sameJSON(jsonBytes(stored), jsonBytes(next)) {
		return nil
	}
	return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: readinessSinceKey + pid, Value: jsonBytes(next), UpdatedBy: "system:readiness"})
}

// publishingOff: the saved project bundle says execution.forge: false, a decision that the project never publishes. The
// effective settings show the same false for a missing value, which is still a gap.
func publishingOff(bundle []byte) bool {
	var b struct {
		Settings struct {
			Execution struct {
				Forge *bool `json:"forge"`
			} `json:"execution"`
		} `json:"settings"`
	}
	return json.Unmarshal(bundle, &b) == nil && b.Settings.Execution.Forge != nil && !*b.Settings.Execution.Forge
}

// publishingRefusal names no host or account: every reader of the run sees it (preparingStallReason).
const publishingRefusal = "This project does not publish (execution.forge is false), so work that publishes does not start"

// publishingRefused: why a queued run must not start: it publishes (a pipeline step that does, or a publishing profile
// with write access) and the project, as it is saved now, never does. A pipeline run's frozen definition does not count.
func publishingRefused(q *Request, e *dispatchExecution) (string, error) {
	profile := agentView[struct {
		Publishing bool `json:"publishing"`
	}](e.AgentConfig)
	if !publishes(e) || deref(e.PipelineStepID) == "" && !profile.Publishing {
		return "", nil
	}
	head, _, err := headText(q, "project", deref(e.projectID()))
	if err != nil || !publishingOff(head) {
		return "", err
	}
	return publishingRefusal, nil
}

// projectReadinessOf is the one judgement: project -> ready, not ready or not proven, with its items.
func projectReadinessOf(q *Request, in *readinessInputs, pid string, raw rawObject) (readinessReport, error) {
	settings := withResolvedRoles(q, raw) // grants and roles read the effective roles
	report := readinessReport{causes: map[string]string{}, ownerMissing: map[string][]string{}}
	cfg := agentView[runSettings](settings)
	prep := agentView[preparationSettings](settings)
	roles := readinessRoles(q, in, settings)
	items := []readinessItem{}
	saved := in.stored[pid]
	if saved == nil {
		head, _, err := headText(q, "project", pid)
		if err != nil {
			return report, err
		}
		got, err := readReadinessStored(q, []readinessProject{{id: pid, head: head, repos: cfg.Repos}})
		if err != nil {
			return report, err
		}
		saved = got[pid]
	}
	// A check queued with other settings answers nothing below: compared once here, not by each reader.
	current := func(rows []db.ProjectHostPreparationLatestRow) []db.ProjectHostPreparationLatestRow {
		return slices.DeleteFunc(slices.Clone(rows), func(row db.ProjectHostPreparationLatestRow) bool {
			return row.Kind == "readiness" && projectReadinessInputsChanged(recOf(readinessCommandProject(row)), settings)
		})
	}
	latest := current(saved.latest)
	var stored readinessGate
	if saved.gate != nil {
		if err := json.Unmarshal(saved.gate, &stored); err != nil {
			return report, err
		}
	}
	report.gate = readinessGate{ReadyAt: stored.ReadyAt, Items: map[string]readinessProof{},
		Inputs: sha256hex(jsonBytes([]any{settings["repos"], settings["environments"]}))}
	if stored.Inputs != report.gate.Inputs {
		stored.Items = nil // proofs of other repositories or checkouts
	}
	keep := func(i *readinessItem) {
		key := readinessItemKey(*i)
		old, seen := stored.Items[key]
		if !seen && (i.Label == "Setup command" || i.Label == "Project check") { // listed only when failed: two in a row too
			old = readinessProof{Proven: true, Test: "readiness check"}
		}
		if p := keepProof(i, old, in.now); p != (readinessProof{}) {
			report.gate.Items[key] = p
		}
	}
	global := func(i readinessItem, cause string) {
		keep(&i)
		items = append(items, i)
		report.causes[readinessItemKey(i)] = cause
	}
	if len(cfg.Repos) == 0 {
		i := readinessNew(contract.ProjectReadinessItemKindCode, "Repository", "")
		readinessMissing(&i, "Fleet owner", "Add the project's repository")
		global(i, "")
	}
	neverPublishes := publishingOff(saved.head)
	if !neverPublishes && (cfg.Execution == nil || !cfg.Execution.Forge) {
		i := readinessNew(contract.ProjectReadinessItemKindPublishing, "Publishing", "")
		readinessMissing(&i, "Fleet owner", "Turn on publishing in the project's execution settings")
		global(i, "")
	}

	jobs := map[string]*readinessJobs{}
	if repo := prep.primaryRepo(); repo != nil && deref(repo.Remote) != "" {
		jobs, report.wave = readinessHostJobs(in, slices.Concat(latest, current(saved.done)), prep)
	}
	only := balanceOnly(settings)
	site := agentView[siteAccessProject](settings)
	hosts := []contract.ProjectSetupHost{}
	best, bestBad, bestUnsure := -1, 0, 0
	live := slices.Clone(in.live)
	slices.SortFunc(live, func(a, b hostRecord) int { return cmp.Compare(a.ID, b.ID) })
	for _, h := range live {
		bound := slices.ContainsFunc(cfg.Environments, func(e projectEnvironment) bool { return e.HostID == h.ID })
		if !h.executes() || !hostHolderAllowsProject(q, h.holder(), pid) || !bound && jobs[h.ID] == nil {
			continue
		}
		got := readinessHostItems(in, pid, cfg, prep, h.ID, jobs[h.ID], roles, site, &report)
		hosts = append(hosts, contract.ProjectSetupHost{HostId: h.ID})
		got = append(got, readinessSites(q, in, pid, site, h.ID, &report)...)
		for n := range got {
			keep(&got[n])
		}
		hosts[len(hosts)-1].State, hosts[len(hosts)-1].Items = readinessStateOf(got), got
		bad, unsure := readinessCounts(got)
		if bound && placementHostAllowed(only, h.ID) && (best < 0 || bad < bestBad || bad == bestBad && unsure < bestUnsure) {
			best, bestBad, bestUnsure = len(hosts)-1, bad, unsure
		}
	}
	if best < 0 {
		i := readinessNew(contract.ProjectReadinessItemKindHost, "A host with a checkout", "")
		readinessMissing(&i, "Fleet owner", "Bind a host and its checkout to the project")
		global(i, "")
	}

	for _, c := range saved.connections {
		global(c.item, "connection:"+c.name)
	}

	// A repository that publishes through the GitHub App is answered by the publisher host alone.
	for _, repo := range cfg.Repos {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if !ok || !projectpublisher.Required(ref) || cfg.Execution == nil || !cfg.Execution.Forge {
			continue
		}
		i := readinessNew(contract.ProjectReadinessItemKindPublishing, "Publishing "+ref.Slug, "")
		var at int64
		var appChecks []contract.ReadinessCheck
		if j := jobs[projectpublisher.Executor]; j != nil && j.done != nil && len(j.done.ReadinessData) > 0 {
			at = j.done.ObservedAtMs
			appChecks = readinessAnswers(j.done.ReadinessData).Checks
			readinessPublishing(&i, appChecks, ref, mergeTarget(repo), at,
				func(step string, actionable bool) {
					if actionable {
						report.ownerMissing[projectpublisher.Executor] = appendUnique(report.ownerMissing[projectpublisher.Executor], step)
					}
				})
		}
		readinessUnchecked(&i, projectpublisher.Executor, at)
		global(i, "host:"+projectpublisher.Executor)
		hygiene := readinessForgeHygiene(repo, ref, "", appChecks, at)
		readinessUnchecked(&hygiene, projectpublisher.Executor, at)
		global(hygiene, "")
	}

	for _, g := range in.grants[pid] {
		database := g.Kind == "mysql" || g.Kind == "postgres"
		if g.State != "ready" && g.State != "failed" && g.State != "provisioning" || !database && g.Kind != "files" && g.Kind != "server" ||
			database && g.Level == "write" || in.owner == nil || !grantAudienceAllows(g, in.owner) {
			continue // not approved, taken away, or an access that serves only named people outside the project's runs
		}
		name := deref(g.connection())
		if slices.ContainsFunc(in.conns, func(c apiConnection) bool { return c.Name == name && c.Intake == "paused" }) {
			continue
		}
		i := readinessGrant(g, in.calls[name], in.now)
		if i.Since == nil && i.TestedAt == nil {
			i.Since = ptr(g.UpdatedAt.UnixMilli())
		}
		if g.Kind == "files" { // no probe: it may remove its own marker file
			if i.State == itemProven && in.now-valueOr(i.TestedAt) >= readinessProofMs {
				i.State, i.Next = itemNotTested, readinessStaleProof
			}
			readinessUntestable(&i)
		}
		if g.Moved != "" { // a proof of the old server counts for nothing: the start gate forgets it
			readinessMissing(&i, "Host administrator", "The server has moved: run its enroll command, then access_server_check; the grant's error says what is still missing")
		}
		global(i, "server:"+g.ServerID)
	}

	report.access = projectSiteSetup(q, pid, site, in.online, in.now)
	if config := ambientSiteAccess(pid, site.Config); config != nil && config.Mode == contract.AgentSiteAccessModeWeb && len(config.Targets) == 0 {
		i := readinessNew(contract.ProjectReadinessItemKindSite, "Site", "")
		readinessMissing(&i, "Fleet owner", "Declare the site target")
		global(i, "")
	}
	for _, c := range readinessServices(q, in, pid, settings, cfg) {
		i := readinessNew(contract.ProjectReadinessItemKindService, "Service "+c.Name, "")
		switch probe := accessGuides[c.Provider].probe; {
		case probe == "":
			i.Next = "Not checked: the " + c.Provider + " provider has no test call"
		case !slices.Contains(c.Tools, probe):
			i.Next = "Not checked: the connection does not grant the test call " + probe
		default:
			i.Next = "Not checked: no result of a call is stored; the daily check calls no service"
		}
		readinessCall(&i, in.calls[c.Name], "connection call")
		// No test call, none the daily check may make, or only one that spends money.
		if g := accessGuides[c.Provider]; g.probe == "" || g.paid || !slices.Contains(c.Tools, g.probe) {
			if i.State == itemProven && in.now-valueOr(i.TestedAt) >= readinessProofMs {
				i.State, i.Next = itemNotTested, readinessStaleProof
			}
			readinessUntestable(&i)
		}
		global(i, "connection:"+c.Name)
	}
	report.setup.Hosts = hosts
	noHost := items
	if best >= 0 {
		hosts[best].Judged = true
		items = append(items, hosts[best].Items...)
	}

	policies, held := readinessPipelinePolicies(in, cfg, settings, latest)
	items = append(items, policies...)
	report.pipelineHeld = held

	var sinces map[string]readinessSince
	if saved.since != nil {
		if err := json.Unmarshal(saved.since, &sinces); err != nil {
			return report, err
		}
	}
	since := func(list []readinessItem) {
		for n := range list {
			i := &list[n]
			if s, ok := sinces[readinessItemKey(*i)]; ok && s.State == readinessStateKey(*i) {
				i.Since = ptr(s.Since)
			} else if i.Since == nil {
				i.Since = i.TestedAt
			}
		}
	}
	since(items)
	for _, h := range hosts {
		since(h.Items)
	}
	state := readinessStateOf(items)
	// Since when is recorded by the minute pass, never derived from the items: none until it saw this state.
	var from *int64
	if s, ok := sinces[""]; ok && s.State == string(state) {
		from = ptr(s.Since)
	}
	report.setup = contract.ProjectSetup{State: state, Since: from, Items: items, Hosts: hosts}
	report.gate = gateOf(report.gate, report, noHost, in.now)
	return report, nil
}

func readinessSummary(pid string, setup contract.ProjectSetup) contract.ProjectReadinessSummary {
	out := contract.ProjectReadinessSummary{ProjectId: pid, State: setup.State, Since: setup.Since, Missing: []readinessItem{}}
	for _, i := range setup.Items {
		if i.Kind != contract.ProjectReadinessItemKindPolicy && (i.State != itemProven || !i.SetUp) {
			out.Missing = append(out.Missing, i)
		}
	}
	return out
}

// visibleReadiness: the answer of every project the caller may see.
func visibleReadiness(q *Request) ([]contract.ProjectReadinessSummary, error) {
	return memoStill(q, memoStatements, func(q *Request) ([]contract.ProjectReadinessSummary, error) {
		out := []contract.ProjectReadinessSummary{}
		heads, err := headTexts(q, "project")
		if err != nil {
			return nil, err
		}
		in, err := readReadinessInputs(q, nowMs())
		if err != nil {
			return nil, err
		}
		var projects []readinessProject
		settings := map[string]rawObject{}
		for _, head := range heads {
			if !mayAccessProjectID(q.person, head.id) {
				continue
			}
			settings[head.id] = projectHeadSettings(head.id, head.text)
			projects = append(projects, readinessProject{id: head.id, head: head.text, repos: agentView[runSettings](settings[head.id]).Repos})
		}
		if in.stored, err = readReadinessStored(q, projects); err != nil {
			return nil, err
		}
		for _, p := range projects {
			r, err := projectReadinessOf(q, in, p.id, settings[p.id])
			if err != nil {
				return nil, err
			}
			out = append(out, readinessSummary(p.id, r.setup))
		}
		return out, nil
	})
}

// listedReadiness: visibleReadiness as the last readiness pass judged it, for a caller who sees every row; anyone else may
// learn only what his own rows say. It judges now while a project has no stored answer, and when the pass is late: each
// pass renews seen_at of its open Problems.
func listedReadiness(q *Request) ([]contract.ProjectReadinessSummary, error) {
	if sc := requestDatabaseScope(q); !fullAccess(q.person) || sc != nil && sc.ProjectIDs != "*" {
		return visibleReadiness(q)
	}
	open, err := q.db().ProblemsOpenOfSource(q.ctx(), readinessProblemSource)
	if err != nil {
		return nil, err
	}
	keys, err := projectIDs(q)
	if err != nil {
		return nil, err
	}
	for n := range keys {
		keys[n] = readinessSinceKey + keys[n]
	}
	rows, err := q.db().SystemSettingsByKeys(q.ctx(), keys)
	if err != nil {
		return nil, err
	}
	out := []contract.ProjectReadinessSummary{}
	for _, row := range rows {
		var stored map[string]readinessSince
		if err := json.Unmarshal(row.Value, &stored); err != nil {
			return nil, err
		}
		if s := stored[""]; s.Missing != nil {
			out = append(out, contract.ProjectReadinessSummary{ProjectId: strings.TrimPrefix(row.Key, readinessSinceKey),
				State: contract.ProjectSetupState(s.State), Since: ptr(s.Since), Missing: s.Missing})
		}
	}
	if len(out) < len(keys) || !slices.ContainsFunc(open, func(p db.ProblemsOpenOfSourceRow) bool { return nowMs()-p.SeenAt.UnixMilli() < 5*60*1000 }) {
		return visibleReadiness(q)
	}
	return out, nil
}

// projectReadinessProblems: the Problems of missing readiness, written from projectReadinessOf: one per project, and one
// for a cause several projects share (a server, a host, a connection) that names them. They list what is known to be
// missing on the judged host and in the project itself. It also keeps since when each state holds.
func projectReadinessProblems(q *Request, now int64) ([]Problem, map[string]bool, error) {
	in, err := readReadinessInputs(q, now)
	if err != nil {
		return nil, nil, err
	}
	heads, err := headTexts(q, "project")
	if err != nil {
		return nil, nil, err
	}
	byCause := map[string][]hostGap{}
	pipelineHeld := map[string]bool{}
	var out []Problem
	for _, head := range heads {
		r, err := projectReadinessOf(q, in, head.id, projectHeadSettings(head.id, head.text))
		if err != nil {
			return nil, nil, err
		}
		if err := errors.Join(rememberReadinessSince(q, head.id, r, now), rememberReadinessGate(q, head.id, r)); err != nil {
			return nil, nil, err
		}
		add := func(i readinessItem) {
			key := head.id + "|" + readinessItemKey(i)
			line := i.Label + ": " + readinessText(i)
			if i.HostId != nil {
				line += " on " + *i.HostId
			}
			if i.Next != "" {
				line += ". " + i.Actor + ": " + i.Next
			}
			if i.Kind == contract.ProjectReadinessItemKindSite && siteProblemNames(r.access, i) ||
				!readinessBad(i) {
				return
			}
			cause := r.causes[readinessItemKey(i)]
			byCause[cause] = append(byCause[cause], hostGap{Key: key, Kind: string(i.Kind), Project: head.id, Line: line})
		}
		pipelineHeld[head.id] = r.pipelineHeld
		var unsafe []string
		for _, i := range r.setup.Items {
			if i.Kind == contract.ProjectReadinessItemKindPolicy && i.State == itemRefused {
				unsafe = appendUnique(unsafe, deref(i.Note)+" ("+i.Label+")")
			}
			// An expired sign-in already has the account's own Problem on its host.
			if i.Kind != contract.ProjectReadinessItemKindAccount || i.State != itemExpired {
				add(i)
			}
		}
		if len(unsafe) > 0 {
			slices.Sort(unsafe)
			out = append(out, readinessPipelineProblem(head.id, unsafe))
		}
	}

	shared := map[string][]hostGap{} // by project: what no other project shares
	for _, cause := range slices.Sorted(maps.Keys(byCause)) {
		gaps := byCause[cause]
		slices.SortFunc(gaps, func(a, b hostGap) int { return cmp.Compare(a.Key, b.Key) })
		if cause == "" || len(gapProjects(gaps)) < 2 {
			for _, g := range gaps {
				shared[g.Project] = append(shared[g.Project], g)
			}
			continue
		}
		kind, name, _ := strings.Cut(cause, ":")
		href := "/projects"
		if kind == "host" {
			name, _, _ = strings.Cut(name, ":")
			href = "/hosts/" + url.PathEscape(name)
		}
		text, finding := commonReadinessText(readinessCommonCausePrefix+cause, name, href, nil)
		out = append(out, Problem{Cause: finding.ID, Rule: readinessCommonRule, Severity: contract.ProblemSeverityNormal,
			RefreshText: true, RefreshData: true, Text: text,
			Data: readinessProblemData{Check: readinessCommonRule, Target: name, Gaps: gaps, Readiness: finding}})
	}
	for _, project := range slices.Sorted(maps.Keys(shared)) {
		var lines []string
		for _, g := range shared[project] {
			lines = appendUnique(lines, g.Line)
		}
		slices.Sort(lines)
		finding := readinessFinding{ID: readinessProjectCausePrefix + project, Title: "Project is not ready", Scope: project,
			Remedy: strings.Join(lines, "; "), Actor: "Fleet owner", Href: "/projects/" + url.PathEscape(project) + "?facet=setup",
			Label: "Open " + project}
		out = append(out, Problem{Cause: finding.ID, Rule: "readiness-project", ProjectID: project, Severity: contract.ProblemSeverityNormal,
			RefreshText: true, RefreshData: true, Text: fmt.Sprintf("%s (%s). %s", finding.Title, project, finding.Remedy),
			Data: readinessProblemData{ProjectID: project, Check: "readiness-project", Gaps: shared[project], Readiness: finding}})
	}
	return out, pipelineHeld, nil
}

const readinessCommonRule = "readiness-common-cause"

func gapProjects(gaps []hostGap) []string {
	var out []string
	for _, g := range gaps {
		out = appendUnique(out, g.Project)
	}
	slices.Sort(out)
	return out
}

// commonReadinessText: a shared cause's Problem as it reads with these gaps; with none it names no project, which is how
// it is stored.
func commonReadinessText(cause, name, href string, gaps []hostGap) (string, readinessFinding) {
	title, remedy := "Projects are not ready", "Open the Problem for the projects and their next steps"
	if len(gaps) > 0 {
		var lines []string
		for _, g := range gaps {
			lines = appendUnique(lines, g.Project+": "+g.Line)
		}
		slices.Sort(lines)
		title, remedy = title+": "+strings.Join(gapProjects(gaps), ", "), strings.Join(lines, "; ")
	}
	return fmt.Sprintf("%s (%s). %s", title, name, remedy),
		readinessFinding{ID: cause, Title: title, Scope: name, Remedy: remedy, Actor: "Fleet owner", Href: href, Label: "Open " + name}
}

// visibleCommonReadiness: a shared cause's Problem with the projects this reader may see (problemOutNamed).
func visibleCommonReadiness(p *Person, raw []byte) (string, []byte) {
	var data readinessProblemData
	if json.Unmarshal(raw, &data) != nil {
		return "Projects are not ready", nil
	}
	data.Gaps = slices.DeleteFunc(data.Gaps, func(g hostGap) bool { return !mayAccessProjectID(p, g.Project) })
	f := data.Readiness
	text, finding := commonReadinessText(f.ID, f.Scope, f.Href, data.Gaps)
	data.Readiness = finding
	out, err := openObject(raw) // keeps the Problem's own cause, source and rule
	if err != nil {
		return text, nil
	}
	out["gaps"], out["readiness"] = jsonBytes(data.Gaps), jsonBytes(data.Readiness)
	return text, jsonBytes(out)
}

// readinessText: an item's state in the words every reader shows.
func readinessText(i readinessItem) string {
	if !i.SetUp {
		return "not set up"
	}
	return map[contract.ProjectReadinessItemState]string{itemProven: "proven", itemRefused: "refused", itemNoAnswer: "no answer",
		itemExpired: "expired", itemNotTested: "not tested yet"}[i.State]
}
