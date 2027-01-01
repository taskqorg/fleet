package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const (
	projectPreparationOwnerReason   = "project_preparation"
	projectPreparationRecheckAnswer = "Recheck"
	projectPreparationWaveGraceMs   = int64(2 * 60 * 1000)
)

type preparationSettings struct {
	Repos        []contract.ProjectRepo `json:"repos"`
	Environments []projectEnvironment   `json:"environments"`
	Execution    struct {
		Forge bool `json:"forge"`
	} `json:"execution"`
}

func (s preparationSettings) primaryRepo() *contract.ProjectRepo {
	if len(s.Repos) == 0 || !contract.ValidCheckoutRemote(s.Repos[0]) {
		return nil
	}
	return &s.Repos[0]
}

func (s preparationSettings) primaryBinding(host string) *projectEnvironment {
	if len(s.Repos) == 0 {
		return nil
	}
	var unlabelled *projectEnvironment
	for i := range s.Environments {
		env := &s.Environments[i]
		if env.HostID != host || env.CheckoutPath == "" {
			continue
		}
		if env.Repo != nil && s.Repos[0].Id != nil && *env.Repo == *s.Repos[0].Id {
			return env
		}
		if env.Repo == nil && unlabelled == nil {
			unlabelled = env
		}
	}
	return unlabelled
}

func shouldAutoPrepareProject(create bool, beforeSettings, afterSettings rawObject) bool {
	after := agentView[preparationSettings](afterSettings)
	if after.primaryRepo() == nil {
		return false
	}
	if create {
		return true
	}
	before := agentView[preparationSettings](beforeSettings)
	if len(before.Repos) == 0 {
		return true
	}
	if !sameJSON(jsonBytes(before.Repos[0]), jsonBytes(after.Repos[0])) {
		return true
	}
	if len(after.Repos) > len(before.Repos) {
		return true
	}
	return !before.Execution.Forge && after.Execution.Forge
}

func projectReadinessInputsChanged(before, after rawObject) bool {
	return !sameJSON(before["repos"], after["repos"]) || !sameJSON(before["environments"], after["environments"]) ||
		!sameJSON(before["cleanup"], after["cleanup"]) ||
		!sameJSON(recOf(before["scripts"])["teardown"], recOf(after["scripts"])["teardown"])
}

func reverifyProjectReadiness(q *Request, projectID, sessionID string, settings rawObject) error {
	hosts := map[string]bool{}
	for _, env := range agentView[preparationSettings](settings).Environments {
		if env.HostID == "" || hosts[env.HostID] {
			continue
		}
		hosts[env.HostID] = true
		known, err := knownHost(q, env.HostID)
		if err != nil {
			return err
		}
		if !known {
			continue
		}
		if _, err := queueProjectReadiness(q, projectID, env.HostID, sessionID, settings, q.person.Email, true); err != nil {
			return err
		}
	}
	return nil
}

func projectReadinessPlacementWaits(q *Request, projectID string, settings rawObject) (map[string]bool, error) {
	rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), []string{projectID})
	if err != nil {
		return nil, err
	}
	return placementWaits(rows, settings), nil
}

// placementWaits: by host, whether the latest jobs (ProjectHostPreparationLatest) of one project hold its placement.
func placementWaits(rows []db.ProjectHostPreparationLatestRow, settings rawObject) map[string]bool {
	waits := map[string]bool{}
	for _, row := range rows {
		if row.Kind != "readiness" {
			continue
		}
		payload := recOf(json.RawMessage(row.CommandPayload))
		if wrapped := recOf(payload["payload"]); len(wrapped) != 0 {
			payload = wrapped
		}
		marked, _ := jsonBool(payload["verifyBeforePlacement"])
		if marked && !projectReadinessInputsChanged(recOf(payload["project"]), settings) {
			r := agentView[contract.Readiness](json.RawMessage(row.ReadinessData))
			// A check stored as failed for a project policy alone passed for the host.
			policyOnly := row.ExecutionState == db.ExecutionStateFailed && len(r.Checks) > 0 && r.HostPasses()
			waits[deref(row.HostID)] = !policyOnly && (row.ExecutionState != db.ExecutionStateSucceeded || !r.Ok)
		}
	}
	return waits
}

// readinessCommandProject: the project settings the readiness check of row was queued with.
func readinessCommandProject(row db.ProjectHostPreparationLatestRow) json.RawMessage {
	payload := recOf(json.RawMessage(row.CommandPayload))
	if wrapped := recOf(payload["payload"]); len(wrapped) != 0 {
		payload = wrapped
	}
	return payload["project"]
}

// readinessAccessMarks: per project, the accesses it has: each approved grant with its audience and each service
// connection it has, with whether it grants its check tool. checkAccess keeps the mark of what it checked; a different one
// makes the full check due.
func readinessAccessMarks(q *Request) (func(pid string, settings rawObject) json.RawMessage, error) {
	in := &readinessInputs{}
	grants := map[string][]any{}
	_, err := unscoped(q, func() (struct{}, error) {
		rows, err := q.db().AccessGrantList(q.ctx(), "")
		if err != nil {
			return struct{}{}, err
		}
		for _, row := range rows {
			g := accessGrantOf(db.AccessGrantGetRow(row))
			// Probe results move a grant between ready and failed: the state itself is no change.
			if !slices.Contains([]string{"asked", "declined", "withdrawn", "revoking", "revoked"}, string(g.State)) {
				grants[g.ProjectID] = append(grants[g.ProjectID], []any{g.ID, g.People, g.Groups})
			}
		}
		in.conns, err = apiConnectionAll(q)
		return struct{}{}, err
	})
	return func(pid string, settings rawObject) json.RawMessage {
		resolved := withResolvedRoles(q, settings)
		var services []string
		for _, c := range readinessServices(q, in, pid, resolved, agentView[runSettings](resolved)) {
			services = append(services, fmt.Sprint(c.Name, slices.Contains(c.Tools, accessGuides[c.Provider].probe)))
		}
		slices.SortFunc(grants[pid], func(a, b any) int { return strings.Compare(js(a), js(b)) })
		return jsonBytes(sha256hex(jsonBytes([]any{grants[pid], services})))
	}, err
}

const projectReadinessDailyMs = int64(24 * 60 * 60 * 1000)

const readinessAccessKey = "project_readiness_access:" // system_setting: per project, the mark checkAccess checked

type dueReadiness struct {
	project, host string
}

// dueProjectReadiness: the bound project and online host pairs whose full readiness check is due: none yet, older
// than a day, from before a restart or sustained host absence or of other repositories or checkouts. One per
// host at a time, the oldest first, so a host never gets all its projects at once.
func dueProjectReadiness(q *Request, now int64) ([]dueReadiness, error) {
	online, err := projectSetupHosts(q, now)
	if err != nil {
		return nil, err
	}
	live, err := hostsLive(q)
	if err != nil {
		return nil, err
	}
	holders := map[string]string{}
	for _, h := range live {
		if h.executes() {
			holders[h.ID] = h.holder()
		}
	}
	since := map[string]int64{}
	for _, h := range online {
		since[h.id] = h.readinessSince
	}
	ids, err := projectIDs(q)
	if err != nil {
		return nil, err
	}
	accessMark, err := readinessAccessMarks(q)
	if err != nil {
		return nil, err
	}
	busy := map[string]bool{}
	next := map[string]dueReadiness{}
	age := map[string]int64{}
	for _, pid := range ids {
		settings := projectSettingsOf(q, pid)
		var bound []string
		for _, env := range agentView[preparationSettings](settings).Environments {
			holder, executes := holders[env.HostID]
			if _, up := since[env.HostID]; up && executes && hostHolderAllowsProject(q, holder, pid) {
				bound = appendUnique(bound, env.HostID)
			}
		}
		if len(bound) == 0 {
			continue
		}
		rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), []string{pid})
		if err != nil {
			return nil, err
		}
		latest := map[string]db.ProjectHostPreparationLatestRow{}
		for _, row := range rows {
			if row.Kind == "readiness" {
				latest[deref(row.HostID)] = row
			}
		}
		gate, err := storedReadinessGate(q, pid)
		if err != nil {
			return nil, err
		}
		queued, err := q.db().BalanceQueuedIDs(q.ctx(), &pid)
		if err != nil {
			return nil, err
		}
		for _, host := range bound {
			row, checked := latest[host]
			due, at := true, int64(0)
			if checked {
				active := row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
				old := now-row.CreatedAtMs >= projectReadinessDailyMs
				if active && !old {
					busy[host] = true
					continue
				}
				project := recOf(readinessCommandProject(row))
				checkedMark, err := unscoped(q, func() (json.RawMessage, error) {
					v, err := q.db().SystemSettingGet(q.ctx(), readinessAccessKey+pid)
					return json.RawMessage(v), err
				})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return nil, err
				}
				due = old || gate.recheckSoon(host, len(queued) > 0) && now-row.CreatedAtMs >= readinessRecheckMs || row.ObservedAtMs < since[host] || projectReadinessInputsChanged(project, settings) ||
					!sameJSON(checkedMark, accessMark(pid, settings))
				at = row.CreatedAtMs
			}
			if _, have := next[host]; due && (!have || at < age[host]) {
				next[host], age[host] = dueReadiness{project: pid, host: host}, at
			}
		}
	}
	var out []dueReadiness
	for _, host := range slices.Sorted(maps.Keys(next)) {
		if !busy[host] {
			out = append(out, next[host])
		}
	}
	return out, nil
}

// recheckDailyReadiness queues the due full readiness checks. It keeps its state in the stored checks alone.
func (a *App) recheckDailyReadiness(ctx context.Context) error {
	var due []dueReadiness
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		due, err = dueProjectReadiness(q, nowMs())
		return err
	}); err != nil || len(due) == 0 {
		return err
	}
	return a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
		due, err := dueProjectReadiness(q, nowMs())
		if err != nil {
			return err
		}
		for _, d := range due {
			in, err := readReadinessInputs(q, nowMs()) // per check: the one before may have queued a probe
			if err != nil {
				return err
			}
			accessMark, err := readinessAccessMarks(q)
			if err != nil {
				return err
			}
			project := projectSettingsOf(q, d.project)
			if err := checkAccess(q, in, d.project, project, false); err != nil {
				return err
			}
			if err := saveReadinessAccessMarks(q, []string{d.project}, []json.RawMessage{accessMark(d.project, project)}); err != nil {
				return err
			}
			if _, err := queueProjectReadiness(q, d.project, d.host, "", projectSettingsOf(q, d.project), "", false,
				rawObject{"daily": jsonBytes(true)}); err != nil { // nobody asked for it: it opens no owner question
				return err
			}
		}
		return nil
	})
}

// startProjectPreparation dispatches prepare_checkout to every eligible online executor host
// advertising prepare-checkout-v1. It never fails the caller when no host is online.
func startProjectPreparation(q *Request, projectID string, settings rawObject, callerSession string, onlyUnready bool) error {
	cfg := agentView[preparationSettings](settings)
	if cfg.primaryRepo() == nil {
		return nil
	}
	checkoutCfg := agentView[checkoutSettings](settings)
	hosts, err := hostsLive(q)
	if err != nil {
		return err
	}
	observations, err := hostObservations(q)
	if err != nil {
		return err
	}
	byHost := make(map[string]hostObservation, len(observations))
	for _, o := range observations {
		byHost[o.ID] = o
	}
	settled := map[string]bool{}
	if onlyUnready {
		if settled, err = preparationSettled(q, projectID, settings); err != nil {
			return err
		}
	}
	now := float64(nowMs())
	for _, host := range hosts {
		if !host.executes() || !checkoutHostGranted(q.person, host) {
			continue
		}
		trusted, err := holderMayRun(q, host.holder(), projectID, q.person.Email)
		if err != nil {
			return err
		}
		if !trusted {
			continue
		}
		o := byHost[host.ID]
		seen := q.app.effectiveHostSeen(host.ID, valueOr(o.LastSeenAt))
		online := seen > 0 && now-seen < hostStaleMs
		if !online || !contract.HasCapability(o.Capabilities, string(contract.CapabilityPrepareCheckoutV1)) {
			continue
		}
		if settled[host.ID] {
			continue
		}
		blocked, err := blockedHostProjects(q, projectID, []string{host.ID})
		if err != nil {
			return err
		}
		if blocked[host.ID] != "" {
			continue
		}
		if _, err := queueProjectCheckout(q, projectID, host.ID, callerSession, checkoutCfg); err != nil {
			return err
		}
	}
	return nil
}

// preparationSettled: the hosts a Recheck does not prepare again. This is when to retry, not whether the project is
// ready (projectReadinessOf), and it reads and asks what Recheck always has: the latest preparation and readiness check
// of a host, finished or not (a cancelled one says nothing and retries), nothing in flight, the repository
// read, the checkout seen or prepared, the forge of a parsable repository seen or routed, and nothing failed that the
// current settings ask for (project policy aside).
func preparationSettled(q *Request, pid string, settings rawObject) (map[string]bool, error) {
	now := nowMs()
	online, err := projectSetupHosts(q, now)
	if err != nil {
		return nil, err
	}
	cfg := agentView[preparationSettings](settings)
	latest, err := unscoped(q, func() ([]db.ProjectHostPreparationLatestRow, error) {
		return q.db().ProjectHostPreparationLatest(q.ctx(), []string{pid})
	})
	if err != nil {
		return nil, err
	}
	primary := cfg.primaryRepo()
	ref, hasRef := contract.ParseRepoRemote(deref(primary.Remote), deref(primary.Forge), deref(primary.Host))
	hasForgeRepo := hasRef || slices.ContainsFunc(cfg.Repos, func(r contract.ProjectRepo) bool {
		_, ok := contract.ParseRepoRemote(deref(r.Remote), deref(r.Forge), deref(r.Host))
		return ok
	})
	appReady := projectpublisher.Serves(pid, ref) && slices.ContainsFunc(online, func(h projectSetupHost) bool {
		return h.id == projectpublisher.Executor && hostHolderAllowsProject(q, h.holder, pid) && publishingAppExecutorReady(h.capabilities)
	})
	out := map[string]bool{}
	for _, h := range online {
		var prep, ready *db.ProjectHostPreparationLatestRow
		active := false
		for i := range latest {
			row := &latest[i]
			if deref(row.HostID) != h.id || !commandMatchesProject(row.Kind, row.CommandPayload, cfg, h.id) {
				continue
			}
			running := row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
			// A result from before a restart or sustained host absence does not count.
			if !running && h.readinessSince > 0 && row.ObservedAtMs < h.readinessSince {
				continue
			}
			active = active || running
			switch row.Kind {
			case string(contract.CommandKindPrepareCheckout):
				prep = row
			case "readiness":
				ready = row
			}
		}
		if active || ready == nil || prep != nil && prep.ExecutionState == db.ExecutionStateFailed {
			continue
		}
		var data contract.Readiness
		if json.Unmarshal(ready.ReadinessData, &data) != nil {
			continue
		}
		var checkout, remote, forge, bad bool
		for _, c := range data.Checks {
			failed := c.Status == contract.CheckStatusFailed
			switch c.Check {
			case "checkout":
				checkout, bad = true, bad || failed
			case "remote":
				remote, bad = true, bad || failed
			case "forge-repo":
				if hasForgeRepo {
					forge, bad = true, bad || failed
				}
			case "forge", "forge-merge":
				if cfg.Execution.Forge {
					forge, bad = true, bad || failed
				}
			default:
				bad = bad || failed && !c.ReportOnly()
			}
		}
		checkout = checkout || prep != nil && prep.ExecutionState == db.ExecutionStateSucceeded && cfg.primaryBinding(h.id) != nil
		forge = forge || hasRef && publishingHostHasRoute(h.capabilities, ref, h.id, appReady)
		out[h.id] = !bad && checkout && remote && (forge || !hasForgeRepo)
	}
	return out, nil
}

// settleProjectCheckoutFailed queues a read-only readiness check on the host even when checkout failed,
// without appending to environments[], so repository-list and access gaps surface alongside the clone failure.
func settleProjectCheckoutFailed(q *Request, e *agentExecution, c agentCommand) error {
	if e.ProjectID == "" {
		return nil
	}
	project := projectSettingsOf(q, e.ProjectID)
	if project == nil {
		return nil
	}
	id, err := queueProjectReadiness(q, e.ProjectID, c.HostID, e.ReadinessOfSessionID, project, e.DirectedBy, false)
	if err != nil {
		return err
	}
	e.ReadinessExecutionID = id
	return nil
}

func commandMatchesProject(kind string, raw json.RawMessage, cfg preparationSettings, hostID string) bool {
	primary := cfg.primaryRepo()
	if primary == nil || primary.Remote == nil || *primary.Remote == "" {
		return false
	}
	payload := raw
	var wrapped struct {
		Payload json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Payload) > 0 {
		payload = wrapped.Payload
	}
	binding := cfg.primaryBinding(hostID)
	switch kind {
	case string(contract.CommandKindPrepareCheckout):
		var p contract.PrepareCheckoutPayload
		if json.Unmarshal(payload, &p) != nil || p.Repo.Remote == nil || *p.Repo.Remote != *primary.Remote {
			return false
		}
		if binding != nil && p.CheckoutPath != nil && *p.CheckoutPath != binding.CheckoutPath {
			return false
		}
		return true
	case "readiness":
		var p struct {
			Project struct {
				Repos []struct {
					Remote string `json:"remote"`
				} `json:"repos"`
				Environments []struct {
					HostID       string  `json:"hostId"`
					CheckoutPath string  `json:"checkoutPath"`
					Repo         *string `json:"repo"`
				} `json:"environments"`
			} `json:"project"`
		}
		if json.Unmarshal(payload, &p) != nil || len(p.Project.Repos) != len(cfg.Repos) {
			return false
		}
		for i := range cfg.Repos {
			if p.Project.Repos[i].Remote != deref(cfg.Repos[i].Remote) {
				return false
			}
		}
		if binding != nil {
			matchedPath := false
			for _, env := range p.Project.Environments {
				if env.HostID == hostID && env.CheckoutPath == binding.CheckoutPath {
					matchedPath = true
					break
				}
			}
			if !matchedPath {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func repoDisplaySlug(repo *contract.ProjectRepo) string {
	if repo == nil || repo.Remote == nil {
		return ""
	}
	if ref, ok := contract.ParseRepoRemote(*repo.Remote, deref(repo.Forge), deref(repo.Host)); ok {
		if ref.Provider == "gitlab" {
			return ref.Host + "/" + ref.Slug
		}
		return ref.Slug
	}
	return *repo.Remote
}

func missingCheckoutText(reason, repoSlug, conn string) (string, bool) {
	switch {
	case reason == "connection-missing":
		if conn != "" {
			return fmt.Sprintf("Install SSH key for connection %s in FLEET_CONNECTIONS_DIR", conn), true
		}
		return "Install repository SSH key in FLEET_CONNECTIONS_DIR", true
	case reason == "known-hosts-missing":
		return "Install known_hosts in FLEET_CONNECTIONS_DIR", true
	case reason == "connections-unconfigured":
		return "Configure FLEET_CONNECTIONS_DIR on the host", true
	case strings.HasPrefix(reason, "checkout-clone-auth-denied"),
		strings.HasPrefix(reason, "checkout-clone-repo-missing-or-denied"),
		strings.HasPrefix(reason, "checkout-clone-repo-missing"):
		return fmt.Sprintf("Grant Git clone access to %s (%s)", repoSlug, reason), true
	case reason == "":
		return "", false
	default:
		return fmt.Sprintf("Checkout preparation failed (%s)", reason), false
	}
}

func missingRemoteText(reason, repoSlug, conn string) (string, bool) {
	switch {
	case reason == contract.CheckoutLayout:
		return contract.CheckoutLayoutStep, true
	case reason == contract.GitReadBlocked:
		return "Let this host reach Fleet: POST " + contract.RouteGitRead.Path + " must pass the sign-in of Fleet's public address, as the other /api/hosts paths do", true
	case reason == contract.GitReadRefused:
		return "Let Fleet's GitHub App read " + repoSlug + ", and check that the project names the right repository", true
	case reason == "connection-missing":
		if conn != "" {
			return fmt.Sprintf("Install SSH key for connection %s in FLEET_CONNECTIONS_DIR", conn), true
		}
		return "Install repository SSH key in FLEET_CONNECTIONS_DIR", true
	case reason == "known-hosts-missing":
		return "Install known_hosts in FLEET_CONNECTIONS_DIR", true
	case reason == "connections-unconfigured":
		return "Configure FLEET_CONNECTIONS_DIR on the host", true
	case strings.HasPrefix(reason, "ls-remote-auth-denied"),
		strings.HasPrefix(reason, "ls-remote-repo-missing-or-denied"),
		strings.HasPrefix(reason, "ls-remote-repo-missing"):
		return fmt.Sprintf("Grant Git read access to %s (%s)", repoSlug, reason), true
	case reason == "":
		return "", false
	default:
		return fmt.Sprintf("Remote access check failed (%s)", reason), false
	}
}

func missingForgeText(checkName, reason, repoSlug string) (string, bool) {
	switch {
	case reason == "forge-repository-not-granted":
		return fmt.Sprintf("Add %s to FLEET_FORGE_REPOSITORIES and restart executor", repoSlug), true
	case reason == "forge-credential-store-missing":
		return "Configure forge token in FLEET_FORGE_CONFIG_DIR and restart executor", true
	case reason == "":
		return "", false
	case checkName == "forge-merge":
		return fmt.Sprintf("Grant forge merge permission on %s (%s)", repoSlug, reason), true
	default:
		return fmt.Sprintf("Fix forge access for %s (%s)", repoSlug, reason), true
	}
}

func appendUnique(items []string, value string) []string {
	if value == "" || slices.Contains(items, value) {
		return items
	}
	return append(items, value)
}

type projectPreparationHostGap struct {
	HostID  string   `json:"hostId"`
	Missing []string `json:"missing"`
}

type projectPreparationQuestionData struct {
	OwnerActionReason  string `json:"ownerActionReason"`
	ProjectPreparation struct {
		ProjectID string                      `json:"projectId"`
		Repo      string                      `json:"repo"`
		Hosts     []projectPreparationHostGap `json:"hosts"`
	} `json:"projectPreparation"`
}

func isProjectPreparationQuestion(data json.RawMessage) bool {
	var d struct {
		OwnerActionReason string `json:"ownerActionReason"`
	}
	return json.Unmarshal(data, &d) == nil && d.OwnerActionReason == projectPreparationOwnerReason
}

func withdrawPreparationQuestions(q *Request, rows []db.Question, reason string) error {
	withdrawal := jsonBytes(struct {
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
	}{Reason: reason, Actor: "system:project-preparation"})
	for _, row := range rows {
		if _, err := questionTransition(q, row.ID, questionEvent{To: "withdrawn", Withdrawal: withdrawal}); err != nil {
			return err
		}
	}
	return nil
}

// reconcileProjectPreparationQuestion maintains at most one open owner_action question per project
// naming each online host with owner-actionable missing access or repository-list prerequisites.
func reconcileProjectPreparationQuestion(q *Request, pid string) error {
	if pid == "" {
		return nil
	}
	_, err := unscoped(q, func() (struct{}, error) {
		settings := projectSettingsOf(q, pid)
		openQs, err := q.db().ProjectPreparationOpenQuestion(q.ctx(), pid)
		if err != nil {
			return struct{}{}, err
		}
		if settings == nil {
			return struct{}{}, withdrawPreparationQuestions(q, openQs, "Project removed or archived")
		}
		cfg := agentView[preparationSettings](settings)
		primary := cfg.primaryRepo()
		if primary == nil {
			return struct{}{}, withdrawPreparationQuestions(q, openQs, "Project has no configured repository")
		}
		in, err := readReadinessInputs(q, nowMs())
		if err != nil {
			return struct{}{}, err
		}
		report, err := projectReadinessOf(q, in, pid, settings)
		if err == nil {
			err = rememberReadinessGate(q, pid, report) // a finished check wakes waiting work at once
		}
		if err != nil || report.wave {
			return struct{}{}, err
		}
		var gaps []projectPreparationHostGap
		for _, host := range slices.Sorted(maps.Keys(report.ownerMissing)) {
			gaps = append(gaps, projectPreparationHostGap{HostID: host, Missing: report.ownerMissing[host]})
		}
		// A ready project works on its other hosts: its page shows the gap, the owner is not asked.
		if len(gaps) == 0 || report.setup.State == contract.ProjectSetupStateReady {
			return struct{}{}, withdrawPreparationQuestions(q, openQs, "Project is ready or no host access is missing")
		}
		repoSlug := repoDisplaySlug(primary)
		var b strings.Builder
		noun := "host"
		if len(gaps) != 1 {
			noun = "hosts"
		}
		fmt.Fprintf(&b, "Project %s (%s) is missing host access on %d %s:\n", pid, repoSlug, len(gaps), noun)
		for _, g := range gaps {
			fmt.Fprintf(&b, "- %s: %s\n", g.HostID, strings.Join(g.Missing, "; "))
		}
		b.WriteString("Apply the host configuration changes and answer Recheck to re-verify.")
		text := b.String()

		var payload projectPreparationQuestionData
		payload.OwnerActionReason = projectPreparationOwnerReason
		payload.ProjectPreparation.ProjectID = pid
		payload.ProjectPreparation.Repo = repoSlug
		payload.ProjectPreparation.Hosts = gaps
		dataBytes := jsonBytes(payload)

		if len(openQs) > 0 {
			if len(openQs) > 1 {
				if err := withdrawPreparationQuestions(q, openQs[1:], "Deduplicated project preparation question"); err != nil {
					return struct{}{}, err
				}
			}
			cur := openQs[0]
			if cur.Text == text && sameJSON(cur.Data, dataBytes) {
				return struct{}{}, nil
			}
			return struct{}{}, q.db().ProjectPreparationQuestionUpdate(q.ctx(), db.ProjectPreparationQuestionUpdateParams{
				ID: cur.ID, Text: text, Data: dataBytes,
			})
		}

		// The daily checks keep an open question current; only a check or preparation somebody caused opens one.
		asked, err := q.db().ProjectPreparationAsked(q.ctx(), pid)
		if err != nil || !asked {
			return struct{}{}, err
		}
		owner := ownerEmail(q)
		if owner == "" {
			return struct{}{}, nil
		}
		id := newID()
		askedBy := "system:project-preparation"
		reqID := "project-preparation:" + pid + ":" + id
		if err := q.db().TaskQuestionInsert(q.ctx(), db.TaskQuestionInsertParams{
			ID:        id,
			Kind:      db.QuestionKindOperatorDecision,
			ProjectID: &pid,
			Text:      text,
			Options:   jsonBytes([]string{projectPreparationRecheckAnswer}),
			AskedBy:   &askedBy,
			RequestID: &reqID,
			Data:      dataBytes,
		}); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: owner, ID: id})
	})
	return err
}

func reconcilePendingProjectPreparations(q *Request) error {
	pids, err := q.db().ProjectPreparationPendingProjects(q.ctx())
	if err != nil {
		return err
	}
	for _, pid := range pids {
		if pid == nil || *pid == "" {
			continue
		}
		if err := reconcileProjectPreparationQuestion(q, *pid); err != nil {
			return err
		}
	}
	return nil
}

func recheckProjectPreparation(q *Request, pid string) error {
	if pid == "" {
		return nil
	}
	settings := projectSettingsOf(q, pid)
	if settings == nil {
		return nil
	}
	return startProjectPreparation(q, pid, settings, "", true)
}

// readinessForgeUnknown reports whether a finished readiness check is not ok only because the forge could not be read:
// no check failed, and every check that is not ok is an unknown forge check. A known failure, an unknown check of any
// other kind, or no observation at all is not a retry case.
func readinessForgeUnknown(row db.ProjectHostPreparationLatestRow) bool {
	// The executor stores a check with ok=false as failed (go/executor/executor_launch.go), an ok one as succeeded.
	if row.ExecutionState != db.ExecutionStateFailed && row.ExecutionState != db.ExecutionStateSucceeded || len(row.ReadinessData) == 0 {
		return false
	}
	r := agentView[contract.Readiness](json.RawMessage(row.ReadinessData))
	if r.Ok {
		return false
	}
	unknown := false
	for _, c := range r.Checks {
		switch {
		case c.Status == contract.CheckStatusOk || c.ReportOnly():
		case c.Status == contract.CheckStatusUnknown && strings.HasPrefix(c.Check, "forge"):
			unknown = true
		default:
			return false
		}
	}
	return unknown
}

// forgeRetryMark: on a repeated readiness check, how many checks in a row before it ended on an unknown forge result.
// A check queued for any other reason does not carry it, so the pause starts again.
const forgeRetryMark = "forgeUnknownBefore"

type readinessRetry struct {
	previous string // the execution to repeat
	unknown  int    // checks in a row that ended on an unknown forge result, previous included
}

// projectReadinessRetryHosts: the hosts of project whose latest readiness check is a placement check of the current
// settings that ended only on an unknown forge result, and whose pause (recheckPause) has passed. The latest check per
// host is the only one read, so a newer check of any kind, or one still open, ends the repetition.
func projectReadinessRetryHosts(q *Request, projectID string, settings rawObject, now int64) (map[string]readinessRetry, error) {
	rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), []string{projectID})
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, env := range agentView[preparationSettings](settings).Environments {
		declared[env.HostID] = true
	}
	hosts := map[string]readinessRetry{}
	for _, row := range rows {
		host := deref(row.HostID)
		if row.Kind != "readiness" || !declared[host] || !readinessForgeUnknown(row) {
			continue
		}
		payload := recOf(json.RawMessage(row.CommandPayload))
		if wrapped := recOf(payload["payload"]); len(wrapped) != 0 {
			payload = wrapped
		}
		if marked, _ := jsonBool(payload["verifyBeforePlacement"]); marked && !projectReadinessInputsChanged(recOf(payload["project"]), settings) {
			before, _ := jsonAs[int](payload[forgeRetryMark])
			if unknown := before + 1; now >= row.ObservedAtMs+recheckPause(unknown).Milliseconds() {
				hosts[host] = readinessRetry{previous: deref(row.ExecutionID), unknown: unknown}
			}
		}
	}
	return hosts, nil
}

// retryUnknownForgeReadiness queues the placement readiness check again on each host where the last one ended only
// because the forge could not be read, once its pause has passed. The readiness pass calls it every minute, as
// the shortest pause is five. It keeps its state in the stored checks alone, so it survives a restart, and re-reads the
// latest check under the DISPATCH lock before it queues, so a host never has two open checks of one project.
func (a *App) retryUnknownForgeReadiness(ctx context.Context) error {
	var projects []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		envs, err := a.projectEnvironmentsCached(q)
		if err != nil {
			return err
		}
		var withEnv []string
		for id, hosts := range envs {
			if len(hosts) != 0 {
				withEnv = append(withEnv, id)
			}
		}
		if len(withEnv) == 0 {
			return nil
		}
		projects, err = q.db().ProjectsReadinessRetryCandidates(q.ctx(), withEnv)
		return err
	}); err != nil {
		return err
	}
	slices.Sort(projects)
	for _, id := range projects {
		var due bool
		if err := a.store.Read(ctx, nil, func(q *Request) error {
			hosts, err := projectReadinessRetryHosts(q, id, projectSettingsOf(q, id), nowMs())
			due = len(hosts) != 0
			return err
		}); err != nil {
			return err
		}
		if !due {
			continue
		}
		if err := a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			settings := projectSettingsOf(q, id)
			hosts, err := projectReadinessRetryHosts(q, id, settings, nowMs())
			if err != nil {
				return err
			}
			for host, retry := range hosts {
				known, err := knownHost(q, host)
				if err != nil || !known {
					if err != nil {
						return err
					}
					continue
				}
				prev, err := executionMaybeAs[agentExecution](q, retry.previous)
				if err != nil {
					return err
				}
				session, director := "", ""
				if prev != nil {
					session, director = prev.ReadinessOfSessionID, prev.DirectedBy
				}
				if _, err := queueProjectReadiness(q, id, host, session, settings, director, true,
					rawObject{forgeRetryMark: jsonBytes(retry.unknown)}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
