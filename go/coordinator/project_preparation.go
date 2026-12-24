package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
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
	return !sameJSON(before["repos"], after["repos"]) || !sameJSON(before["environments"], after["environments"])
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
	rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), projectID)
	if err != nil {
		return nil, err
	}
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
			waits[deref(row.HostID)] = row.ExecutionState != db.ExecutionStateSucceeded ||
				!agentView[contract.Readiness](json.RawMessage(row.ReadinessData)).Ok
		}
	}
	return waits, nil
}

// readinessCommandProject: the project settings the readiness check of row was queued with.
func readinessCommandProject(row db.ProjectHostPreparationLatestRow) json.RawMessage {
	payload := recOf(json.RawMessage(row.CommandPayload))
	if wrapped := recOf(payload["payload"]); len(wrapped) != 0 {
		payload = wrapped
	}
	return payload["project"]
}

const projectReadinessDailyMs = int64(24 * 60 * 60 * 1000)

type dueReadiness struct {
	project, host string
	placement     bool // keeps a placement check that is still holding the host
}

// dueProjectReadiness: the bound project and online host pairs whose full readiness check is due: none yet, older
// than a day, from before the host came back (the status drops it) or of other repositories or checkouts. One per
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
		since[h.id] = h.onlineSince
	}
	ids, err := projectIDs(q)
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
		rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), pid)
		if err != nil {
			return nil, err
		}
		latest := map[string]db.ProjectHostPreparationLatestRow{}
		for _, row := range rows {
			if row.Kind == "readiness" {
				latest[deref(row.HostID)] = row
			}
		}
		for _, host := range bound {
			row, checked := latest[host]
			due, placement, at := true, false, int64(0)
			if checked {
				active := row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
				old := now-row.CreatedAtMs >= projectReadinessDailyMs
				if active && !old {
					busy[host] = true
					continue
				}
				project := recOf(readinessCommandProject(row))
				changed := projectReadinessInputsChanged(project, settings)
				due = old || row.ObservedAtMs < since[host] || changed
				payload := recOf(json.RawMessage(row.CommandPayload))
				if wrapped := recOf(payload["payload"]); len(wrapped) != 0 {
					payload = wrapped
				}
				marked, _ := jsonBool(payload["verifyBeforePlacement"])
				placement = marked && !changed && (row.ExecutionState != db.ExecutionStateSucceeded ||
					!agentView[contract.Readiness](json.RawMessage(row.ReadinessData)).Ok)
				at = row.CreatedAtMs
			}
			if _, have := next[host]; due && (!have || at < age[host]) {
				next[host], age[host] = dueReadiness{project: pid, host: host, placement: placement}, at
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
			if _, err := queueProjectReadiness(q, d.project, d.host, "", projectSettingsOf(q, d.project), "", d.placement,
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
	readySet := map[string]bool{}
	if onlyUnready {
		now := nowMs()
		setupHosts, _ := projectSetupHosts(q, now)
		for _, h := range projectPreparationHosts(q, projectID, settings, setupHosts, now) {
			if h.State == contract.ProjectSetupCheckStateReady {
				readySet[h.HostId] = true
			}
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
		if onlyUnready && readySet[host.ID] {
			continue
		}
		if _, err := queueProjectCheckout(q, projectID, host.ID, callerSession, checkoutCfg); err != nil {
			return err
		}
	}
	return nil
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

func missingOtherCheckText(checkName, target, reason string) string {
	detail := checkName
	if target != "" {
		detail += " (" + target + ")"
	}
	if reason != "" {
		return fmt.Sprintf("Readiness check %s failed: %s", detail, reason)
	}
	return fmt.Sprintf("Readiness check %s failed", detail)
}

func appendUnique(items []string, value string) []string {
	if value == "" || slices.Contains(items, value) {
		return items
	}
	return append(items, value)
}

type evaluatedSetupHost struct {
	view         contract.ProjectSetupHost
	ownerMissing []string
}

func evaluateProjectPreparationHosts(q *Request, pid string, settings rawObject, online []projectSetupHost, now int64) ([]evaluatedSetupHost, bool) {
	cfg := agentView[preparationSettings](settings)
	primary := cfg.primaryRepo()
	if primary == nil || primary.Remote == nil {
		return nil, false
	}
	wantRemote := *primary.Remote
	repoSlug := repoDisplaySlug(primary)
	connName := deref(primary.Connection)
	needsForge := cfg.Execution.Forge
	ref, hasRef := contract.ParseRepoRemote(wantRemote, deref(primary.Forge), deref(primary.Host))
	hasForgeRepo := hasRef
	for i := range cfg.Repos {
		if _, ok := contract.ParseRepoRemote(deref(cfg.Repos[i].Remote), deref(cfg.Repos[i].Forge), deref(cfg.Repos[i].Host)); ok {
			hasForgeRepo = true
			break
		}
	}

	var live []hostRecord
	var latest []db.ProjectHostPreparationLatestRow
	_, err := unscoped(q, func() (struct{}, error) {
		var e error
		if live, e = hostsLive(q); e != nil {
			return struct{}{}, e
		}
		latest, e = q.db().ProjectHostPreparationLatest(q.ctx(), pid)
		return struct{}{}, e
	})
	if err != nil {
		return nil, false
	}

	onlineByID := make(map[string]projectSetupHost, len(online))
	for _, h := range online {
		onlineByID[h.id] = h
	}
	appReady := pid == "fleet" && slices.ContainsFunc(online, func(h projectSetupHost) bool {
		return h.id == projectpublisher.Executor && hostHolderAllowsProject(q, h.holder, pid) &&
			publishingAppExecutorReady(h.capabilities)
	})

	type hostJobs struct {
		prep  *db.ProjectHostPreparationLatestRow
		ready *db.ProjectHostPreparationLatestRow
	}
	jobsByHost := map[string]*hostJobs{}
	waveActive := false
	for i := range latest {
		row := &latest[i]
		hid := deref(row.HostID)
		if !commandMatchesProject(row.Kind, row.CommandPayload, cfg, hid) {
			continue
		}
		onlineHost, hostOnline := onlineByID[hid]
		active := row.ExecutionState == db.ExecutionStatePreparing || row.ExecutionState == db.ExecutionStateRunning
		if hostOnline && !active && onlineHost.onlineSince > 0 && row.ObservedAtMs < onlineHost.onlineSince {
			continue
		}
		hj := jobsByHost[hid]
		if hj == nil {
			hj = &hostJobs{}
			jobsByHost[hid] = hj
		}
		if row.Kind == string(contract.CommandKindPrepareCheckout) {
			hj.prep = row
		} else if row.Kind == "readiness" {
			hj.ready = row
		}
		if active && (hostOnline || now-row.CreatedAtMs < projectPreparationWaveGraceMs) {
			waveActive = true
		}
	}

	out := make([]evaluatedSetupHost, 0, len(live))
	for _, h := range live {
		if !h.executes() || !hostHolderAllowsProject(q, h.holder(), pid) {
			continue
		}
		row := contract.ProjectSetupHost{
			HostId:    h.ID,
			State:     contract.ProjectSetupCheckStateUnknown,
			Checkout:  contract.ProjectSetupCheckStateUnknown,
			ForgeRepo: contract.ProjectSetupCheckStateNotApplicable,
			Access:    contract.ProjectSetupCheckStateUnknown,
			Missing:   []string{},
		}
		if hasForgeRepo {
			row.ForgeRepo = contract.ProjectSetupCheckStateUnknown
		}
		if binding := cfg.primaryBinding(h.ID); binding != nil {
			row.CheckoutPath = ptr(binding.CheckoutPath)
		}
		hj := jobsByHost[h.ID]
		var latestExecID *string
		var latestObs *int64
		if hj != nil {
			var chosen *db.ProjectHostPreparationLatestRow
			switch {
			case hj.ready != nil && hj.prep != nil:
				if hj.ready.CreatedAtMs >= hj.prep.CreatedAtMs {
					chosen = hj.ready
				} else {
					chosen = hj.prep
				}
			case hj.ready != nil:
				chosen = hj.ready
			case hj.prep != nil:
				chosen = hj.prep
			}
			if chosen != nil {
				latestExecID = chosen.ExecutionID
				ts := chosen.ObservedAtMs
				latestObs = &ts
			}
		}
		row.ExecutionId = latestExecID
		row.ObservedAt = latestObs

		onlineHost, isOnline := onlineByID[h.ID]
		if !isOnline {
			row.State = contract.ProjectSetupCheckStateUnknown
			row.ReasonCode = "host_offline"
			out = append(out, evaluatedSetupHost{view: row})
			continue
		}

		if hj == nil && !contract.HasCapability(onlineHost.capabilities, string(contract.CapabilityPrepareCheckoutV1)) {
			row.State = contract.ProjectSetupCheckStateBlocked
			row.ReasonCode = "executor_unsupported"
			row.Missing = []string{"Upgrade host executor to support checkout preparation"}
			out = append(out, evaluatedSetupHost{view: row})
			continue
		}

		// Active preparation or readiness job in flight.
		prepActive := hj != nil && hj.prep != nil && (hj.prep.ExecutionState == db.ExecutionStatePreparing || hj.prep.ExecutionState == db.ExecutionStateRunning)
		readyActive := hj != nil && hj.ready != nil && (hj.ready.ExecutionState == db.ExecutionStatePreparing || hj.ready.ExecutionState == db.ExecutionStateRunning)
		if prepActive || readyActive {
			if prepActive {
				row.Checkout = contract.ProjectSetupCheckStateChecking
				row.ExecutionId = hj.prep.ExecutionID
			}
			if readyActive {
				row.ExecutionId = hj.ready.ExecutionID
			}
			row.State = contract.ProjectSetupCheckStateChecking
			row.ReasonCode = "preparing"
			out = append(out, evaluatedSetupHost{view: row})
			continue
		}

		var ownerMissing []string
		firstReason := ""
		setReason := func(r string) {
			if firstReason == "" && r != "" {
				firstReason = r
			}
		}

		// Evaluate readiness event checks when available.
		var rdata contract.Readiness
		hasReadiness := hj != nil && hj.ready != nil && len(hj.ready.ReadinessData) > 0 && json.Unmarshal(hj.ready.ReadinessData, &rdata) == nil
		otherFailed := false
		if hasReadiness {
			var sawCheckout, sawRemote, sawForge bool
			var checkoutBad, remoteBad, forgeBad bool
			for _, c := range rdata.Checks {
				reason := deref(c.Reason)
				switch c.Check {
				case "checkout":
					sawCheckout = true
					if c.Status == contract.CheckStatusFailed {
						checkoutBad = true
						setReason(reason)
					}
				case "remote":
					sawRemote = true
					if c.Status == contract.CheckStatusFailed {
						remoteBad = true
						setReason(reason)
						targetSlug := firstString(c.Target, repoSlug)
						msg, actionable := missingRemoteText(reason, targetSlug, connName)
						row.Missing = appendUnique(row.Missing, msg)
						if actionable {
							ownerMissing = appendUnique(ownerMissing, msg)
						}
					}
				case "forge-repo":
					if !hasForgeRepo {
						continue
					}
					sawForge = true
					if c.Status == contract.CheckStatusFailed {
						forgeBad = true
						setReason(reason)
						targetSlug := firstString(c.Target, repoSlug)
						msg, actionable := missingForgeText(c.Check, reason, targetSlug)
						row.Missing = appendUnique(row.Missing, msg)
						if actionable {
							ownerMissing = appendUnique(ownerMissing, msg)
						}
					}
				case "forge", "forge-merge":
					if !needsForge {
						continue
					}
					sawForge = true
					// Only confirmed failures (not unknown observations such as non-publisher hosts) are gaps.
					if c.Status == contract.CheckStatusFailed {
						forgeBad = true
						setReason(reason)
						msg, actionable := missingForgeText(c.Check, reason, repoSlug)
						row.Missing = appendUnique(row.Missing, msg)
						if actionable {
							ownerMissing = appendUnique(ownerMissing, msg)
						}
					}
				default:
					if c.Status == contract.CheckStatusFailed {
						otherFailed = true
						setReason(firstString(reason, c.Check))
						row.Missing = appendUnique(row.Missing, missingOtherCheckText(c.Check, c.Target, reason))
					}
				}
			}
			if sawCheckout {
				if checkoutBad {
					row.Checkout = contract.ProjectSetupCheckStateMissing
				} else {
					row.Checkout = contract.ProjectSetupCheckStateReady
				}
			}
			if sawRemote {
				if remoteBad {
					row.Access = contract.ProjectSetupCheckStateBlocked
				} else {
					row.Access = contract.ProjectSetupCheckStateReady
				}
			}
			if hasForgeRepo && sawForge {
				if forgeBad {
					row.ForgeRepo = contract.ProjectSetupCheckStateMissing
				} else {
					row.ForgeRepo = contract.ProjectSetupCheckStateReady
				}
			}
		}

		// Incorporate prepare-checkout failure details. A failed prepare-checkout (for example
		// checkout-origin-mismatch) is never cleared by a follow-up readiness check that only sees .git.
		if hj != nil && hj.prep != nil {
			if hj.prep.ExecutionState == db.ExecutionStateFailed {
				row.Checkout = contract.ProjectSetupCheckStateBlocked
				setReason(hj.prep.ExecutionError)
				msg, actionable := missingCheckoutText(hj.prep.ExecutionError, repoSlug, connName)
				row.Missing = appendUnique(row.Missing, msg)
				if actionable {
					ownerMissing = appendUnique(ownerMissing, msg)
				}
			} else if hj.prep.ExecutionState == db.ExecutionStateSucceeded && row.Checkout == contract.ProjectSetupCheckStateUnknown && row.CheckoutPath != nil {
				row.Checkout = contract.ProjectSetupCheckStateReady
			}
		}

		// Fallback to live host poll capabilities when readiness has not observed forge yet.
		if hasForgeRepo && row.ForgeRepo == contract.ProjectSetupCheckStateUnknown && hasRef {
			if publishingHostHasRoute(onlineHost.capabilities, ref, onlineHost.id, appReady) {
				row.ForgeRepo = contract.ProjectSetupCheckStateReady
			}
		}

		// Summarize host state. When structured readiness checks are present, derive failures strictly
		// from Status == Failed so Unknown observations (e.g. forge-merge on a non-publisher host or
		// unavailable forge-pipeline) do not block an otherwise ready host.
		readinessFailed := !hasReadiness && hj != nil && hj.ready != nil && hj.ready.ExecutionState == db.ExecutionStateFailed
		switch {
		case row.Checkout == contract.ProjectSetupCheckStateMissing || row.ForgeRepo == contract.ProjectSetupCheckStateMissing || row.Access == contract.ProjectSetupCheckStateMissing:
			row.State = contract.ProjectSetupCheckStateMissing
			row.ReasonCode = firstString(firstReason, "missing_prerequisite")
		case row.Checkout == contract.ProjectSetupCheckStateBlocked || row.ForgeRepo == contract.ProjectSetupCheckStateBlocked || row.Access == contract.ProjectSetupCheckStateBlocked || otherFailed || readinessFailed || len(row.Missing) > 0:
			row.State = contract.ProjectSetupCheckStateBlocked
			row.ReasonCode = firstString(firstReason, "preparation_blocked")
		case row.Checkout == contract.ProjectSetupCheckStateReady && row.Access == contract.ProjectSetupCheckStateReady &&
			(row.ForgeRepo == contract.ProjectSetupCheckStateReady || row.ForgeRepo == contract.ProjectSetupCheckStateNotApplicable):
			row.State = contract.ProjectSetupCheckStateReady
			row.ReasonCode = "ready"
		default:
			row.State = contract.ProjectSetupCheckStateUnknown
			row.ReasonCode = "readiness_unverified"
		}

		out = append(out, evaluatedSetupHost{view: row, ownerMissing: ownerMissing})
	}

	slices.SortFunc(out, func(a, b evaluatedSetupHost) int {
		return cmp.Compare(a.view.HostId, b.view.HostId)
	})
	return out, waveActive
}

func projectPreparationHosts(q *Request, pid string, settings rawObject, online []projectSetupHost, now int64) []contract.ProjectSetupHost {
	evals, _ := evaluateProjectPreparationHosts(q, pid, settings, online, now)
	if len(evals) == 0 {
		return nil
	}
	out := make([]contract.ProjectSetupHost, len(evals))
	for i := range evals {
		out[i] = evals[i].view
	}
	return out
}

func combineProjectSetupWithHosts(state contract.ProjectSetupState, hosts []contract.ProjectSetupHost) contract.ProjectSetupState {
	for _, h := range hosts {
		if h.State == contract.ProjectSetupCheckStateMissing || h.State == contract.ProjectSetupCheckStateBlocked {
			return contract.ProjectSetupStateAttention
		}
	}
	if state != contract.ProjectSetupStateAttention {
		for _, h := range hosts {
			if h.State == contract.ProjectSetupCheckStateChecking {
				return contract.ProjectSetupStateChecking
			}
		}
	}
	return state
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
		now := nowMs()
		online, err := projectSetupHosts(q, now)
		if err != nil {
			return struct{}{}, err
		}
		evals, waveActive := evaluateProjectPreparationHosts(q, pid, settings, online, now)
		if waveActive {
			return struct{}{}, nil
		}
		var gaps []projectPreparationHostGap
		for _, e := range evals {
			if len(e.ownerMissing) > 0 {
				gaps = append(gaps, projectPreparationHostGap{HostID: e.view.HostId, Missing: e.ownerMissing})
			}
		}
		if len(gaps) == 0 {
			return struct{}{}, withdrawPreparationQuestions(q, openQs, "Project preparation passed on all online hosts")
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
		case c.Status == contract.CheckStatusOk:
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
	rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), projectID)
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
// because the forge could not be read, once its pause has passed. It looks in every dispatch pass
// (FLEET_DISPATCH_FALLBACK_MS), keeps its state in the stored checks alone, so it survives a restart, and re-reads the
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
