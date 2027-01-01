package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

func init() {
	op("publishing_capabilities", publishingCapabilities)
	op("publishing_status", publishingStatus)
	op("publishing_publish_draft", publishingPublishDraft)
	op("publishing_record_code_review", publishingRecordCodeReview)
	op("publishing_mark_ready", publishingMarkReady)
	op("publishing_request_merge", publishingRequestMerge)
	op("publishing_cancel_merge_request", publishingCancelMergeRequest)
	op("publishing_close_pr", publishingClosePR)
	op("publishing_forge_hygiene", publishingForgeHygiene)
	op(releaseStartOp, publishingReleaseStart)
	hostRoute(contract.RoutePublishingRecord, publishingRecordRoute)
}

const publishingCommandTimeout = 45 * time.Second

type publishingProjectSettings struct {
	runSettings
	Worktree *struct {
		BranchPrefix string `json:"branchPrefix"`
	} `json:"worktree"`
}

type publishingCmdOutcome struct {
	reported bool
	outcome  string
	errMsg   string
	result   json.RawMessage
}

var (
	pubMu          sync.Mutex
	pubRecords     = map[string]cachedPublishingRecord{}
	pubCmdOutcomes = map[string]publishingCmdOutcome{}
	pubCmdWaiters  = map[string][]chan struct{}{}
)

type cachedPublishingRecord struct {
	contract.PublishingRecord
	observedAt time.Time
	base       baseStateObservation
}

// pubItemKey identifies one pull request by project, provider, host, repository and number; a missing provider or host
// reads as GitHub, the way Delivery's base advice does.
func pubItemKey(project, provider, host, repo string, number int64) string {
	return deliveryBaseKey(project, firstString(provider, "github"), firstString(host, "github.com"), repo, number)
}

func publishingRecordKey(projectID string, r contract.PublishingRecord) string {
	return fmt.Sprintf("%s|%s|%s|%s#%d", projectID, r.Provider, strings.ToLower(r.Host), strings.ToLower(r.Repo), r.Number)
}

func publishingRegisterWaiter(cmdID string) (chan struct{}, func()) {
	ch := make(chan struct{})
	pubMu.Lock()
	if _, done := pubCmdOutcomes[cmdID]; done {
		close(ch)
	} else {
		pubCmdWaiters[cmdID] = append(pubCmdWaiters[cmdID], ch)
	}
	pubMu.Unlock()
	return ch, func() {
		pubMu.Lock()
		remaining := slices.DeleteFunc(pubCmdWaiters[cmdID], func(waiter chan struct{}) bool { return waiter == ch })
		if len(remaining) == 0 {
			delete(pubCmdWaiters, cmdID)
		} else {
			pubCmdWaiters[cmdID] = remaining
		}
		pubMu.Unlock()
	}
}

// The caller holds pubMu.
func publishingWakeWaitersLocked(cmdID string) {
	for _, waiter := range pubCmdWaiters[cmdID] {
		close(waiter)
	}
	delete(pubCmdWaiters, cmdID)
}

func publishingWakeCommand(cmdID string) {
	if cmdID == "" {
		return
	}
	pubMu.Lock()
	publishingWakeWaitersLocked(cmdID)
	pubMu.Unlock()
}

func publishingNotifyCommand(cmdID, status, errMsg string) {
	if cmdID == "" {
		return
	}
	pubMu.Lock()
	if _, exists := pubCmdOutcomes[cmdID]; !exists {
		msg := errMsg
		if msg == "" && status != "completed" {
			msg = "publishing command " + status
		}
		pubCmdOutcomes[cmdID] = publishingCmdOutcome{outcome: status, errMsg: msg}
	}
	publishingWakeWaitersLocked(cmdID)
	pubMu.Unlock()
}

func publishingAwaitCommand(ctx context.Context, cmdID string, timeout time.Duration) (publishingCmdOutcome, error) {
	ch, cleanup := publishingRegisterWaiter(cmdID)
	defer cleanup()
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-ch:
		pubMu.Lock()
		out, ok := pubCmdOutcomes[cmdID]
		pubMu.Unlock()
		if !ok {
			return publishingCmdOutcome{}, fail(502, "Publishing command finished without outcome")
		}
		return out, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return publishingCmdOutcome{}, fail(499, "Request cancelled waiting for host publishing result")
		}
		return publishingCmdOutcome{}, fail(504, "Timed out waiting for host publishing result")
	}
}

func hostCapsHaveRepo(caps []string, ref contract.RepoRef) bool {
	if projectpublisher.Required(ref) {
		return contract.HasCapability(caps, projectpublisher.Capability)
	}
	return hostCapsHaveLegacyRepo(caps, ref)
}

func hostCapsHaveLegacyRepo(caps []string, ref contract.RepoRef) bool {
	if contract.HasCapability(caps, contract.PublishingHostCapability(ref.Provider, ref.Host, ref.Slug)) {
		return true
	}
	if contract.HasCapability(caps, contract.ForgeCapability(ref.Slug)) {
		return true
	}
	if contract.HasCapability(caps, contract.ForgeCapability(ref.Host+"/"+ref.Slug)) {
		return true
	}
	if ref.Provider == "gitlab" {
		for _, g := range contract.SlugGroupGrants(ref.Slug) {
			if contract.HasCapability(caps, contract.PublishingHostCapability(ref.Provider, ref.Host, g)) {
				return true
			}
		}
	}
	return false
}

func hostProjectPublishingRefusal(caps []string, settings runSettings, hostID string, appReady bool, publisherWait RefusalCode) (code RefusalCode, reason string, appRouteReady bool) {
	connectionUnavailable := "project forge connection unavailable on " + hostID
	repo := forgeSelectedRepo(settings, hostID)
	if repo == nil {
		return RefusalHostForge, connectionUnavailable, false
	}
	ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
	if !ok {
		legacy := strings.TrimSuffix(strings.TrimPrefix(repo.Remote, "https://github.com/"), ".git")
		if legacy != "" && contract.HasCapability(caps, contract.ForgeCapability(legacy)) {
			return "", "", false
		}
		return RefusalHostForge, connectionUnavailable, false
	}
	app := projectpublisher.Required(ref)
	if app {
		switch publisherWait {
		case RefusalHostOffline:
			return publisherWait, "GitHub App publishing host " + projectpublisher.Executor + " is offline", false
		case RefusalHostUpdating:
			return publisherWait, "GitHub App publishing host " + projectpublisher.Executor + " is updating or starting", false
		}
	}
	// The publishing call also needs the executor's App login; appReady carries it, so a host never runs a
	// publishing task into the 409 "no verified repository App route".
	if publishingHostHasRoute(caps, ref, hostID, appReady) && (!app || appReady) {
		return "", "", app && appReady
	}
	if app {
		if hostID == projectpublisher.Executor || !appReady {
			return RefusalHostForge, "repository GitHub App publishing is unavailable on " + projectpublisher.Executor, false
		}
		return RefusalHostForge, hostID + " lacks the executor capabilities for remote GitHub App publishing", false
	}
	switch ref.Provider {
	case "gitlab":
		return RefusalHostForge, connectionUnavailable + ": install " + ref.Host + " token in FLEET_FORGE_CONFIG_DIR/glab/config.yml (and ensure FLEET_FORGE_REPOSITORIES includes " + ref.Host + "/" + ref.Slug + ") and restart executor", false
	case "github":
		return RefusalHostForge, connectionUnavailable + ": install github.com token in FLEET_FORGE_CONFIG_DIR/hosts.yml (and ensure FLEET_FORGE_REPOSITORIES includes " + ref.Slug + ") and restart executor", false
	default:
		return RefusalHostForge, connectionUnavailable, false
	}
}

func publishingRemoteAppSource(hostID string, ref contract.RepoRef) bool {
	return hostID != projectpublisher.Executor && projectpublisher.Required(ref)
}

func publishingHostHasRoute(caps []string, ref contract.RepoRef, hostID string, appReady bool) bool {
	if publishingRemoteAppSource(hostID, ref) {
		return appReady && contract.HasCapability(caps, projectpublisher.SourceCapability) &&
			contract.HasCapability(caps, string(contract.CapabilityArtifactStore))
	}
	return hostCapsHaveRepo(caps, ref)
}

type publishingHostView struct {
	id          string
	caps        []string
	holder      string
	forgeLogins *[]contract.ForgeLogin
	updating    string // the version the host is draining or updating to, "" when not
}

func publishingOnlineHosts(q *Request) ([]publishingHostView, error) {
	rows, err := q.db().HostObservations(q.ctx())
	if err != nil {
		return nil, err
	}
	out := make([]publishingHostView, 0, len(rows))
	now := time.Now()
	for _, r := range rows {
		hr, herr := hostRecordByID(q, r.ID)
		if herr != nil {
			return nil, herr
		}
		if hr != nil && hr.removed() {
			continue
		}
		seenAt := timeMs(r.LastSeenAt)
		if q.app != nil {
			seenAt = q.app.effectiveHostSeen(r.ID, seenAt)
		}
		if seenAt <= 0 || now.Sub(time.UnixMilli(int64(seenAt))) > time.Duration(hostStaleMs)*time.Millisecond {
			continue
		}
		var obs hostPollObservationPayload
		if err := json.Unmarshal(r.Payload, &obs); err != nil || obs.Capabilities == nil {
			continue
		}
		holder := deref(r.Holder)
		if hr != nil && deref(hr.Holder) != "" {
			holder = *hr.Holder
		}
		var upd mergedUpdate
		if obs.Update != nil {
			_ = lenientDecode(jsonBytes(obs.Update), &upd)
		}
		out = append(out, publishingHostView{id: r.ID, caps: *obs.Capabilities, holder: holder, forgeLogins: obs.ForgeLogins,
			updating: hostUpdatingTarget(obs.Version, obs.Drain, upd)})
	}
	return out, nil
}

const (
	publishingLoginVerified = iota
	publishingLoginUnknown
	publishingLoginFailed
)

func publishingForgeLoginRank(logins *[]contract.ForgeLogin, provider, host string) int {
	for _, l := range valueOr(logins) {
		if strings.EqualFold(l.Provider, provider) && strings.EqualFold(l.Host, host) {
			if l.Ok {
				return publishingLoginVerified
			}
			return publishingLoginFailed
		}
	}
	return publishingLoginUnknown
}

func publishingMediatorRank(h publishingHostView, ref contract.RepoRef) int {
	provider := ref.Provider
	if projectpublisher.Required(ref) {
		provider = projectpublisher.Mode
	}
	return publishingForgeLoginRank(h.forgeLogins, provider, ref.Host)
}

func selectPublishingMediator(online []publishingHostView, ref contract.RepoRef, eligible func(publishingHostView) bool) string {
	app := projectpublisher.Required(ref)
	target, bestRank := "", publishingLoginFailed
	for _, h := range online {
		if (app && h.id != projectpublisher.Executor) || !eligible(h) || !hostCapsHaveRepo(h.caps, ref) {
			continue
		}
		rank := publishingMediatorRank(h, ref)
		if rank < bestRank {
			target, bestRank = h.id, rank
			if rank == publishingLoginVerified {
				break
			}
		}
	}
	return target
}

func hostHolderAllowsProject(q *Request, holder, projectID string) bool {
	if holder == "" || projectID == "" {
		return true
	}
	return mayAccessProjectID(q.peopleSnapshot().person(holder), projectID)
}

// autoMerge: the project grants merge requests.
func (s publishingProjectSettings) autoMerge() bool {
	return s.Integration != nil && s.Integration.Mode == "pr" && s.Integration.AutoMerge
}

func loadPublishingSettings(q *Request, projectID string) (publishingProjectSettings, string, error) {
	var s publishingProjectSettings
	raw := projectSettingsOf(q, projectID)
	if raw == nil {
		return s, "fleet", fail(404, "Unknown project")
	}
	if err := lenientDecode(jsonBytes(raw), &s); err != nil {
		return s, "fleet", err
	}
	prefix := "fleet"
	if s.Worktree != nil && s.Worktree.BranchPrefix != "" {
		prefix = s.Worktree.BranchPrefix
	}
	return s, prefix, nil
}

func buildProjectPublishingCapabilities(q *Request, projectID, repoFilter string, online []publishingHostView) ([]contract.PublishingCapability, error) {
	s, _, err := loadPublishingSettings(q, projectID)
	if err != nil {
		return nil, err
	}
	forgeEnabled := s.Execution != nil && s.Execution.Forge
	autoMerge := s.autoMerge()
	mergeMethod := "squash"
	if s.Integration != nil && s.Integration.MergeMethod != "" {
		mergeMethod = s.Integration.MergeMethod
	}
	envHosts := map[string]map[string]bool{}
	anyEnv := map[string]bool{}
	for _, co := range s.Environments {
		anyEnv[co.HostID] = true
		if co.Repo != nil {
			if envHosts[*co.Repo] == nil {
				envHosts[*co.Repo] = map[string]bool{}
			}
			envHosts[*co.Repo][co.HostID] = true
		}
	}
	out := make([]contract.PublishingCapability, 0, len(s.Repos))
	for _, r := range s.Repos {
		if repoFilter != "" && r.ID != repoFilter && !strings.EqualFold(r.Remote, repoFilter) {
			continue
		}
		ref, rok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
		if !rok {
			continue
		}
		if repoFilter != "" && r.ID != repoFilter && !strings.EqualFold(ref.Slug, repoFilter) && !strings.EqualFold(r.Remote, repoFilter) {
			continue
		}
		owner := strings.Split(ref.Slug, "/")[0]
		var factsReady bool
		if ref.Provider == "gitlab" {
			_, _, factsReady, err = gitlabConnectionOf(q, ref.Host, owner, r.Connection)
		} else {
			_, _, factsReady, err = githubConnectionOf(q, owner)
		}
		if err != nil {
			return nil, err
		}
		eligible := []string{}
		var ciHosts []string
		ciPolicy := publishingCIPolicy(s, r.ID, ref)
		restricted := envHosts[r.ID]
		appReady := projectpublisher.Serves(projectID, ref) && publishingAppHostReady(q, online, projectID)
		for _, h := range online {
			if len(restricted) > 0 && !restricted[h.id] {
				continue
			}
			if !hostHolderAllowsProject(q, h.holder, projectID) {
				continue
			}
			if ciPolicy != nil && publishingCIHost(h, ref, r.ID, s.Environments) {
				ciHosts = append(ciHosts, h.id)
			}
			if publishingHostHasRoute(h.caps, ref, h.id, appReady) &&
				(!projectpublisher.Required(ref) || projectpublisher.Serves(projectID, ref)) &&
				(publishingRemoteAppSource(h.id, ref) || publishingMediatorRank(h, ref) < publishingLoginFailed) {
				eligible = append(eligible, h.id)
			}
		}
		supported := forgeEnabled && len(eligible) > 0
		actions := []string{"capabilities", "status"}
		var reason *string
		if supported {
			actions = append(actions, "publish_draft", "record_code_review", "mark_ready")
			if autoMerge {
				actions = append(actions, "request_merge", "cancel_merge_request")
			}
		} else if !forgeEnabled {
			reason = ptr("project execution.forge is disabled")
		} else {
			reason = ptr("no online eligible host has an available publishing connection for " + ref.Host + "/" + ref.Slug)
		}
		if len(ciHosts) != 0 {
			actions = append(actions, "rerun_failed")
		}
		var identity, providerActor *string
		if projectpublisher.Required(ref) {
			identity, providerActor = ptr(projectpublisher.Mode), ptr(projectpublisher.Actor)
			if forgeEnabled && !supported {
				reason = ptr("repository GitHub App is unavailable on " + projectpublisher.Executor)
			}
		}
		defBranch := r.DefaultBranch
		if defBranch == "" {
			defBranch = "main"
		}
		out = append(out, contract.PublishingCapability{
			ProjectId:               projectID,
			RepoId:                  r.ID,
			Provider:                contract.PublishingProvider(ref.Provider),
			Host:                    ref.Host,
			Repo:                    ref.Slug,
			Remote:                  optStr(r.Remote),
			DefaultBranch:           defBranch,
			GitConnection:           optStr(r.Connection),
			ForgeEnabled:            forgeEnabled,
			AutoMergeGranted:        autoMerge,
			CiRerunPolicy:           ciPolicy,
			CiRerunHosts:            ciHosts,
			MergeMethod:             mergeMethod,
			ProviderFactsConfigured: factsReady,
			PublicationIdentity:     identity,
			ProviderActor:           providerActor,
			PublicationSupported:    supported,
			EligibleHosts:           eligible,
			SupportedActions:        actions,
			Reason:                  reason,
		})
	}
	return out, nil
}

func publishingProjectFilter(q *Request, projectID *string, projectIDs, exclude []string) ([]string, map[string]bool, error) {
	if deref(projectID) != "" {
		if !mayAccessProjectID(q.person, *projectID) {
			return nil, nil, fail(404, "Unknown project")
		}
		if slices.Contains(exclude, *projectID) {
			return []string{}, map[string]bool{}, nil
		}
		return []string{*projectID}, map[string]bool{*projectID: true}, nil
	}
	all, err := projectIDsList(q)
	if err != nil {
		return nil, nil, err
	}
	want := map[string]bool{}
	if len(projectIDs) > 0 {
		for _, id := range projectIDs {
			want[id] = true
		}
	}
	out := make([]string, 0, len(all))
	allowed := map[string]bool{}
	for _, id := range all {
		if !fullAccess(q.person) && !mayAccessProjectID(q.person, id) {
			continue
		}
		if len(want) > 0 && !want[id] {
			continue
		}
		if slices.Contains(exclude, id) {
			continue
		}
		out = append(out, id)
		allowed[id] = true
	}
	return out, allowed, nil
}

func projectIDsList(q *Request) ([]string, error) {
	return projectIDs(q)
}

func publishingCapabilities(q *Request, r *contract.PublishingCapabilitiesRequest) (contract.PublishingCapabilitiesReply, error) {
	var none contract.PublishingCapabilitiesReply
	projID := r.ProjectId
	if deref(projID) == "" && deref(r.SessionId) != "" {
		s, err := sessionByID(q, *r.SessionId)
		if err != nil {
			return none, err
		}
		if s.ProjectID != "" {
			projID = ptr(s.ProjectID)
		}
	}
	if deref(projID) == "" && deref(r.ExecutionId) != "" {
		e, err := getExecution(q, *r.ExecutionId)
		if err != nil {
			return none, err
		}
		if e.ProjectID != "" {
			projID = ptr(e.ProjectID)
		}
	}
	pids, _, err := publishingProjectFilter(q, projID, nil, nil)
	if err != nil {
		return none, err
	}
	online, err := publishingOnlineHosts(q)
	if err != nil {
		return none, err
	}
	repos := []contract.PublishingCapability{}
	for _, pid := range pids {
		caps, err := buildProjectPublishingCapabilities(q, pid, deref(r.RepoId), online)
		if err != nil {
			return none, err
		}
		repos = append(repos, caps...)
	}
	return contract.PublishingCapabilitiesReply{ProjectId: projID, Repos: repos}, nil
}

func publishingStatus(q *Request, r *contract.PublishingStatusRequest) (contract.PublishingStatusReply, error) {
	var none contract.PublishingStatusReply
	projID := r.ProjectId
	if deref(projID) == "" && deref(r.ExecutionId) != "" {
		e, err := getExecution(q, *r.ExecutionId)
		if err != nil {
			return none, err
		}
		if e.ProjectID != "" {
			projID = ptr(e.ProjectID)
		}
	}
	if deref(projID) == "" && deref(r.SessionId) != "" {
		s, err := sessionByID(q, *r.SessionId)
		if err != nil {
			return none, err
		}
		if s.ProjectID != "" {
			projID = ptr(s.ProjectID)
		}
	}
	pids, allowed, err := publishingProjectFilter(q, projID, r.ProjectIds, r.ExcludeProjectIds)
	if err != nil {
		return none, err
	}
	online, err := publishingOnlineHosts(q)
	if err != nil {
		return none, err
	}
	caps := []contract.PublishingCapability{}
	repoByProjAndSlug := map[string]contract.PublishingCapability{}
	for _, pid := range pids {
		pc, err := buildProjectPublishingCapabilities(q, pid, deref(r.RepoId), online)
		if err != nil {
			return none, err
		}
		for _, c := range pc {
			caps = append(caps, c)
			repoByProjAndSlug[pid+"|"+strings.ToLower(c.Repo)] = c
		}
	}
	base, items, recs, err := publishingItems(q, r, allowed, repoByProjAndSlug)
	if err != nil {
		return none, err
	}
	advice, err := publishingStatusAdvice(q, r, items, recs)
	if err != nil {
		return none, err
	}
	return contract.PublishingStatusReply{
		Advice:       optStr(advice),
		Capabilities: caps,
		Error:        base.Error,
		Items:        items,
		Landing:      base.Landing,
		Records:      recs,
		RefreshedAt:  base.RefreshedAt,
		Samples:      base.Samples,
		Source:       base.Source,
	}, nil
}

// publishingItems: publishing_status's pull requests of the allowed projects: delivery's items merged with the
// publishing records, linked to their tasks and sessions, filtered by r's branch, repoId (repos: the capabilities by
// project and repository slug, needed only with repoId) and taskId; with delivery's reply and the kept records.
func publishingItems(q *Request, r *contract.PublishingStatusRequest, allowed map[string]bool, repoByProjAndSlug map[string]contract.PublishingCapability) (contract.DeliveryStatusReply, []contract.DeliveryItem, []contract.PublishingRecord, error) {
	branchFilter := deref(r.Branch)
	deliveryMu.Lock()
	last := deliveryLast
	deliveryMu.Unlock()
	var baseSources []string
	base := deliveryReplyWithSources(last, func(p string) bool { return allowed[p] }, &baseSources)

	recs, observed, retainedSources, err := publishingStatusRecords(q, r, allowed, last)
	if err != nil {
		return base, nil, nil, err
	}

	items := make([]contract.DeliveryItem, 0, len(base.Items)+len(recs))
	rowSources := make([]string, 0, len(base.Items))
	for i, it := range base.Items {
		if !allowed[it.ProjectId] {
			continue
		}
		if branchFilter != "" && deref(it.Branch) != branchFilter {
			continue
		}
		if deref(r.RepoId) != "" {
			if c, ok := repoByProjAndSlug[it.ProjectId+"|"+strings.ToLower(it.Repo)]; !ok || (c.RepoId != *r.RepoId && !strings.EqualFold(c.Repo, *r.RepoId)) {
				continue
			}
		}
		items = append(items, it)
		rowSources = append(rowSources, baseSources[i])
	}
	items = overlayPublishingRecords(last, items, rowSources, recs, observed)
	if err := linkDeliveryItems(q, items); err != nil {
		return base, nil, nil, err
	}
	// A project-forge record names its source execution: that links a pull request whose branch names no session.
	srcByKey, srcs := map[string]string{}, []string{}
	for _, rec := range recs {
		src := firstString(deref(rec.SourceExecutionId), retainedSources[publishingRecordKey(rec.ProjectId, rec)])
		if src != "" {
			srcByKey[pubItemKey(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number)] = src
			srcs = append(srcs, src)
		}
	}
	bySource, err := sourceTasks(q, srcs)
	if err != nil {
		return base, nil, nil, err
	}
	for i, it := range items {
		if st, ok := bySource[srcByKey[pubItemKey(it.ProjectId, deref(it.Provider), deref(it.Host), it.Repo, it.Number)]]; ok && it.TaskId == nil {
			items[i].TaskId = ptr(st[1])
			if st[0] != "" {
				items[i].SessionId = ptr(st[0])
			}
		}
	}
	if task := deref(r.TaskId); task != "" {
		kept := map[string]bool{}
		items = slices.DeleteFunc(items, func(it contract.DeliveryItem) bool {
			mine := deref(it.TaskId) == task
			if mine {
				kept[pubItemKey(it.ProjectId, deref(it.Provider), deref(it.Host), it.Repo, it.Number)] = true
			}
			return !mine
		})
		recs = slices.DeleteFunc(recs, func(rec contract.PublishingRecord) bool {
			return !kept[pubItemKey(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number)]
		})
	}
	return base, items, recs, nil
}

// Overlay retained and warm records on Delivery items before attaching task links.
func overlayPublishingRecords(last deliveryState, items []contract.DeliveryItem, rowSources []string, recs []contract.PublishingRecord, observed map[string]time.Time) []contract.DeliveryItem {
	indicesByKey := map[string][]int{}
	duplicateRows := map[int]bool{}
	for i, it := range items {
		key := pubItemKey(it.ProjectId, deref(it.Provider), deref(it.Host), it.Repo, it.Number)
		indicesByKey[key] = append(indicesByKey[key], i)
	}
	for _, rec := range recs {
		key := pubItemKey(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number)
		stage := contract.DeliveryStage(rec.Stage)
		if !stage.Valid() {
			stage = contract.DeliveryStagePrOpen
		}
		prov := string(rec.Provider)
		kind := string(rec.Kind)
		host := rec.Host
		mergedItem := contract.DeliveryItem{
			ProjectId:        rec.ProjectId,
			Repo:             rec.Repo,
			Number:           rec.Number,
			Title:            rec.Title,
			Url:              rec.Url,
			Stage:            stage,
			Since:            rec.Since,
			Opened:           rec.Opened,
			Merged:           rec.Merged,
			Release:          rec.Release,
			Provider:         &prov,
			Host:             &host,
			Kind:             &kind,
			Branch:           rec.Branch,
			BaseBranch:       rec.BaseBranch,
			HeadSha:          rec.HeadSha,
			IsDraft:          rec.IsDraft,
			AutoMergeEnabled: rec.AutoMergeEnabled,
			MergeMethod:      rec.MergeMethod,
		}
		observation := observedPublishing(last, rec, observed[publishingRecordKey(rec.ProjectId, rec)])
		indices := indicesByKey[key]
		storeItem := func(item contract.DeliveryItem) {
			if len(indices) == 0 {
				items = append(items, item)
				return
			}
			items[indices[0]] = item
			for _, i := range indices[1:] {
				duplicateRows[i] = true
			}
		}
		head := observation.head
		if observation.state == "merged" {
			item := mergedItem
			if len(indices) > 0 {
				item = items[indices[0]]
			}
			// An open row from the same poll cannot supply merge or release evidence. Prefer a genuine
			// later stage for the observed head and project, even if it appears after the first row.
			bestRank := 0
			for _, i := range indices {
				candidate := items[i]
				if deref(candidate.HeadSha) != head || rowSources[i] != rec.ProjectId {
					continue
				}
				rank := publishingMergedStageRank(candidate.Stage)
				if rank > bestRank || rank > 0 && rank == bestRank && item.Merged == nil && candidate.Merged != nil {
					item, bestRank = candidate, rank
				}
			}
			var receiptSince string
			if bestRank == 0 {
				item.Stage = contract.DeliveryStageMerged
				item.Since = ""
				item.IsDraft, item.AutoMergeEnabled, item.MergeMethod = nil, nil, nil
				item.Merged, item.Release = nil, nil
			}
			if observation.mergedAt != "" {
				item.Merged = &observation.mergedAt
			} else if item.Merged == nil && rec.Stage == string(contract.DeliveryStageMerged) && deref(rec.HeadSha) == head {
				item.Merged, receiptSince = rec.Merged, rec.Since
			}
			if item.Stage == contract.DeliveryStageMerged || item.Since == "" {
				item.Since = firstString(receiptSince, deref(item.Merged), item.Since, observation.at.UTC().Format(time.RFC3339))
			}
			item.HeadSha = &head
			if item.Branch == nil {
				item.Branch = rec.Branch
			}
			storeItem(item)
			continue
		}
		if observation.state == "opened" {
			item := mergedItem
			if len(indices) > 0 {
				item = items[indices[0]]
			}
			verifiedOpen := false
			for _, i := range indices {
				candidate := items[i]
				if deref(candidate.HeadSha) == head && publishingOpenStage(candidate.Stage, "") && rowSources[i] == rec.ProjectId {
					item, verifiedOpen = candidate, true
					break
				}
			}
			if !verifiedOpen {
				item.Stage = contract.DeliveryStagePrOpen
				item.Since = observation.at.UTC().Format(time.RFC3339)
				item.IsDraft, item.AutoMergeEnabled, item.MergeMethod = nil, nil, nil
			}
			item.Merged, item.Release, item.HeadSha = nil, nil, &head
			if item.Branch == nil {
				item.Branch = rec.Branch
			}
			storeItem(item)
			continue
		}
		if len(indices) > 0 {
			selected := indices[len(indices)-1]
			for _, i := range indices {
				candidate := items[i]
				if rowSources[i] == rec.ProjectId && keepsInstalledDelivery(candidate, rec) {
					selected = i
					mergedItem.Stage, mergedItem.Release, mergedItem.Since = candidate.Stage, candidate.Release, candidate.Since
					break
				}
			}
			existing := items[selected]
			if mergedItem.Title == "" {
				mergedItem.Title = existing.Title
			}
			if mergedItem.Url == "" {
				mergedItem.Url = existing.Url
			}
			if mergedItem.Opened == nil {
				mergedItem.Opened = existing.Opened
			}
			if publishingOpenStage(mergedItem.Stage, "") {
				mergedItem.Merged, mergedItem.Release = nil, nil
			} else if mergedItem.Merged == nil && deref(existing.HeadSha) == deref(rec.HeadSha) && rowSources[selected] == rec.ProjectId {
				mergedItem.Merged = existing.Merged
			}
			if mergedItem.HeadSha == nil {
				mergedItem.HeadSha = existing.HeadSha
			}
			if mergedItem.Branch == nil {
				mergedItem.Branch = existing.Branch
			}
			if mergedItem.BaseBranch == nil {
				mergedItem.BaseBranch = existing.BaseBranch
			}
			if mergedItem.IsDraft == nil {
				mergedItem.IsDraft = existing.IsDraft
			}
			if mergedItem.AutoMergeEnabled == nil {
				mergedItem.AutoMergeEnabled = existing.AutoMergeEnabled
			}
		}
		storeItem(mergedItem)
	}

	visible := items[:0]
	for i, item := range items {
		if !duplicateRows[i] {
			visible = append(visible, item)
		}
	}
	return visible
}

func publishingMergedStageRank(stage contract.DeliveryStage) int {
	switch stage {
	case contract.DeliveryStageInstalled:
		return 4
	case contract.DeliveryStageInstalling:
		return 3
	case contract.DeliveryStageReleasing:
		return 2
	case contract.DeliveryStageMerged:
		return 1
	default:
		return 0
	}
}

type publishingObservation struct {
	head, state, mergedAt string
	at                    time.Time
}

func publishingRepositoryKey(rec contract.PublishingRecord) string {
	return (deliveryBlocker{Provider: string(rec.Provider), Host: strings.ToLower(rec.Host), Repo: rec.Repo}).repositoryKey()
}

// Compare observed head, stage and provider merge time. An equivalent refresh can update the interval
// without changing status. Include scoped list merges outside the bounded display window.
func publishingStatusObservationChanged(prev, next deliveryState, cached cachedPublishingRecord) bool {
	rec := cached.PublishingRecord
	repoKey := publishingRepositoryKey(rec)
	linkedKey := fmt.Sprintf("%s|%d", rec.ProjectId, rec.Number)
	hasEvidence := func(repo *deliveryRepo) bool {
		if repo == nil {
			return false
		}
		_, hasHead := repo.ci.LinkedHeads[linkedKey]
		_, hasClosure := repo.ci.LinkedClosed[linkedKey]
		_, hasListMerge := repo.ci.MergedHeads[rec.Number]
		return hasHead || hasClosure || repo.ci.ReadProject == rec.ProjectId && hasListMerge
	}
	if !hasEvidence(prev.repos[repoKey]) && !hasEvidence(next.repos[repoKey]) {
		return false
	}
	before := observedPublishing(prev, rec, cached.observedAt)
	after := observedPublishing(next, rec, cached.observedAt)
	return !samePublishingObservation(before, after)
}

func samePublishingObservation(a, b publishingObservation) bool {
	return a.head == b.head && a.state == b.state && a.mergedAt == b.mergedAt
}

// observedPublishing chooses the latest successful, project-scoped observation of this request. A read that
// started before the receipt may have captured the earlier state, even if it finished after the receipt.
func observedPublishing(last deliveryState, rec contract.PublishingRecord, recordedAt time.Time) publishingObservation {
	if !validCommitSHA(deref(rec.HeadSha)) {
		return publishingObservation{}
	}
	return publishingObservationAt(last.repos[publishingRepositoryKey(rec)], rec.ProjectId, rec.Number, recordedAt)
}

func publishingObservationAt(repo *deliveryRepo, project string, number int64, recordedAt time.Time) publishingObservation {
	observation := forgeObservationAt(repo, project, number, recordedAt)
	if !validCommitSHA(observation.head) {
		return publishingObservation{}
	}
	return observation
}

// forgeObservationAt is publishingObservationAt with a closed request too, which has no head.
func forgeObservationAt(repo *deliveryRepo, project string, number int64, recordedAt time.Time) publishingObservation {
	if repo == nil || repo.problem != "" || recordedAt.IsZero() {
		return publishingObservation{}
	}
	var observation publishingObservation
	var latestStart time.Time
	consider := func(head, state, mergedAt string, startedAt, readAt time.Time) {
		if !startedAt.After(recordedAt) || readAt.Before(startedAt) || startedAt.Before(latestStart) {
			return
		}
		observation, latestStart = publishingObservation{head: head, state: state, mergedAt: mergedAt, at: readAt}, startedAt
	}
	ci := repo.ci
	if ci.ReadProject == project {
		if head, ok := ci.OpenHeads[number]; ok {
			consider(head, "opened", "", ci.OpenListStartedAt, ci.OpenListReadAt)
		}
		if head, ok := ci.MergedHeads[number]; ok {
			consider(head, "merged", ci.MergedTimes[number], ci.ClosedListStartedAt, ci.ClosedListReadAt)
		}
		if _, ok := ci.ClosedUnmerged[number]; ok {
			consider("", "closed", "", ci.ClosedListStartedAt, ci.ClosedListReadAt)
		}
	}
	key := fmt.Sprintf("%s|%d", project, number)
	if linked, ok := ci.LinkedHeads[key]; ok {
		switch linked.State {
		case "opened", "merged":
			consider(linked.Head, linked.State, linked.MergedAt, linked.StartedAt, linked.ReadAt)
		case "closed":
			consider("", "closed", "", linked.StartedAt, linked.ReadAt)
		}
	}
	if closure, ok := ci.LinkedClosed[key]; ok && closure.Project == project {
		consider("", "closed", "", closure.StartedAt, closure.ReadAt)
	}
	return observation
}

// A provider merge receipt has no release or installation evidence of its own.
func keepsInstalledDelivery(item contract.DeliveryItem, rec contract.PublishingRecord) bool {
	return item.Stage == contract.DeliveryStageInstalled && deref(item.Release) != "" &&
		rec.Stage == string(contract.DeliveryStageMerged) && item.ProjectId == rec.ProjectId &&
		strings.EqualFold(item.Repo, rec.Repo) && item.Number == rec.Number &&
		deref(item.Branch) != "" && deref(item.Branch) == deref(rec.Branch) &&
		validCommitSHA(deref(item.HeadSha)) && deref(item.HeadSha) == deref(rec.HeadSha)
}

func publishingRecordToContract(b *contract.PublishingHostRecord, now string) contract.PublishingRecord {
	stage := string(contract.DeliveryStagePrOpen)
	checksState := b.ChecksState
	autoMerge := b.AutoMergeEnabled
	switch strings.ToUpper(b.State) {
	case "MERGED":
		stage = string(contract.DeliveryStageMerged)
	case "OPEN":
		facts := publishingFacts(*b)
		// Older dispatched cancellation receipts only carry the outcome in the result.
		if autoMerge == nil && deref(b.Action) == "cancel_merge_request" && (facts.Cancelled || facts.AlreadyInactive) {
			autoMerge = ptr(false)
		}
		checks, observed := publishingChecks(*b, facts)
		if observed && deref(checksState) == "" {
			switch checks {
			case contract.ThreadDeliveryStageChecks:
				checksState = ptr("running")
			case contract.ThreadDeliveryStageChecksFailed:
				checksState = ptr("failed")
			default:
				checksState = ptr("completed")
			}
		}
		if b.Provider == "gitlab" && ((gitLabNeedsRebase(facts.MergeStateStatus) && !contract.GitLabQueueWaits(facts.MergeQueued, facts.MergeStateStatus, facts.HasConflicts)) || checks == contract.ThreadDeliveryStageChecksFailed) {
			stage = string(contract.DeliveryStagePrFailed)
		} else if isTrue(autoMerge) {
			stage = string(contract.DeliveryStageMqWait)
		} else if checks == contract.ThreadDeliveryStageChecksFailed {
			stage = string(contract.DeliveryStagePrFailed)
		} else if checks == contract.ThreadDeliveryStageChecks {
			stage = string(contract.DeliveryStagePrCi)
		}
	}
	return contract.PublishingRecord{
		ProjectId:         deref(b.ProjectId),
		RepoId:            b.RepoId,
		Provider:          contract.PublishingProvider(b.Provider),
		Host:              b.Host,
		Repo:              b.Repo,
		Kind:              contract.PublishingKind(b.Kind),
		Number:            b.Number,
		Title:             b.Title,
		Url:               b.Url,
		Stage:             stage,
		Since:             now,
		Branch:            optStr(b.Branch),
		BaseBranch:        b.BaseBranch,
		HeadSha:           optStr(b.HeadSha),
		IsDraft:           ptr(b.IsDraft),
		State:             optStr(b.State),
		AutoMergeEnabled:  autoMerge,
		MergeMethod:       b.MergeMethod,
		Mergeable:         b.Mergeable,
		ChecksState:       checksState,
		ReviewState:       b.ReviewState,
		SourceExecutionId: b.SourceExecutionId,
	}
}

// threadDeliveryStage maps retained provider facts. A missing check observation never becomes a checks stage.
func threadDeliveryStage(raw []byte) (*contract.ThreadDeliveryStage, error) {
	var b contract.PublishingHostRecord
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	stage := contract.ThreadDeliveryStageUnknown
	switch strings.ToLower(b.State) {
	case "merged", "published":
		stage = contract.ThreadDeliveryStageMerged
	case "integrating", "merging":
		stage = contract.ThreadDeliveryStageMerging
	case "open", "opened", "pr-open":
		stage = openPublishingStage(b)
	}
	return &stage, nil
}

type publishingStatusFacts struct {
	MergeStateStatus  string                                             `json:"mergeStateStatus"`
	Mergeable         string                                             `json:"mergeable"`
	HasConflicts      bool                                               `json:"has_conflicts"`
	Cancelled         bool                                               `json:"cancelled"`
	MergeQueued       bool                                               `json:"mergeQueued"`
	AlreadyInactive   bool                                               `json:"alreadyInactive"`
	MergeQueueEntry   *struct{ State string }                            `json:"mergeQueueEntry"`
	HeadPipeline      *struct{ SHA, Status string }                      `json:"headPipeline"`
	StatusCheckRollup []struct{ Status, Conclusion, State, Name string } `json:"statusCheckRollup"`
}

func publishingFacts(b contract.PublishingHostRecord) publishingStatusFacts {
	var result publishingStatusFacts
	// Older or partial receipts may carry no provider detail.
	if json.Unmarshal(b.Result, &result) != nil {
		return publishingStatusFacts{}
	}
	return result
}

func publishingChecks(b contract.PublishingHostRecord, result publishingStatusFacts) (contract.ThreadDeliveryStage, bool) {
	state := deref(b.ChecksState)
	if state == "" && b.Provider == "gitlab" && result.HeadPipeline != nil && b.HeadSha != "" && result.HeadPipeline.SHA == b.HeadSha {
		state = result.HeadPipeline.Status
	}
	checks, _ := observedPublishingCheck(state)
	if state != "" || b.Provider != "github" {
		return checks, state != ""
	}
	complete := result.StatusCheckRollup != nil
	for _, check := range result.StatusCheckRollup {
		stage, known := observedPublishingCheck(firstString(check.Conclusion, check.State, check.Status))
		complete = complete && known
		if stage == contract.ThreadDeliveryStageChecksFailed {
			return stage, true
		}
		if stage == contract.ThreadDeliveryStageChecks {
			checks = stage
		}
	}
	return checks, checks == contract.ThreadDeliveryStageChecks || complete
}

func openPublishingStage(b contract.PublishingHostRecord) contract.ThreadDeliveryStage {
	result := publishingFacts(b)
	checks, _ := publishingChecks(b, result)
	// Requested auto-merge is permission to merge later. Use the provider's observed queue state.
	if result.MergeQueueEntry != nil && checks != contract.ThreadDeliveryStageChecksFailed {
		switch result.MergeQueueEntry.State {
		case "AWAITING_CHECKS", "LOCKED", "MERGEABLE", "QUEUED":
			return contract.ThreadDeliveryStageMerging
		}
	}
	return checks
}

func observedPublishingCheck(state string) (contract.ThreadDeliveryStage, bool) {
	switch strings.ToLower(state) {
	case "failed", "failure", "error", "timed_out", "startup_failure", "action_required":
		return contract.ThreadDeliveryStageChecksFailed, true
	case "running", "pending", "queued", "in_progress", "waiting", "requested":
		return contract.ThreadDeliveryStageChecks, true
	case "completed", "success", "cancelled", "neutral", "skipped", "stale":
		return contract.ThreadDeliveryStagePrOpen, true
	default:
		return contract.ThreadDeliveryStagePrOpen, false
	}
}

// publishingReceiptSupersededInHistory checks durable fences using source observation time.
// An untimed receipt cannot establish ordering against contrary durable evidence.
func publishingReceiptSupersededInHistory(q *Request, rec contract.PublishingRecord, value []byte, since time.Time) (bool, error) {
	var at pgtype.Timestamptz
	if !since.IsZero() {
		at = pgtype.Timestamptz{Time: since, Valid: true}
	}
	newer, err := q.db().AuditPublicationSuperseded(q.ctx(), db.AuditPublicationSupersededParams{
		ProjectID: rec.ProjectId, Provider: string(rec.Provider), Host: rec.Host,
		Repo: rec.Repo, Number: rec.Number, Since: at,
	})
	if err != nil || newer {
		return newer, err
	}
	closes, err := q.db().AuditClosePublications(q.ctx(), db.AuditClosePublicationsParams{
		ProjectID: rec.ProjectId, Target: "publishing:" + rec.Repo, Provider: string(rec.Provider), Host: rec.Host, Repo: rec.Repo, Number: rec.Number,
	})
	if err != nil {
		return false, err
	}
	for _, close := range closes {
		var result contract.PublishingHostRecord
		if json.Unmarshal(close.Value, &result) != nil {
			return true, nil
		}
		observed := publishingObservationTime(result.Result)
		if observed.After(close.At) {
			observed = time.Time{}
		}
		if since.IsZero() {
			return true, nil
		}
		if observed.IsZero() {
			observed = close.At
		}
		if !observed.Before(since) {
			return true, nil
		}
	}
	publications, err := q.db().AuditOtherPublications(q.ctx(), db.AuditOtherPublicationsParams{
		ProjectID: rec.ProjectId, Target: "publishing:" + rec.Repo, Provider: string(rec.Provider), Host: rec.Host,
		Repo: rec.Repo, Number: rec.Number, Value: value,
	})
	if err != nil {
		return false, err
	}
	for _, publication := range publications {
		var other contract.PublishingHostRecord
		if json.Unmarshal(publication.Value, &other) != nil {
			return true, nil
		}
		observed := publishingObservationTime(other.Result)
		if publication.TimeUnknown || observed.After(publication.At) {
			observed = time.Time{}
		}
		// Missing source times cannot establish ordering. Refuse to make the old head current.
		if since.IsZero() {
			return true, nil
		}
		if observed.IsZero() {
			// Its audit commit is an upper bound on the source event, not its event time.
			if !publication.At.Before(since) {
				return true, nil
			}
			continue
		}
		if !observed.Before(since) {
			return true, nil
		}
	}
	return false, nil
}

// publishingReceiptOvertaken: whether a later observation of the change is already on record. A record without a source
// time, or with one after its own commit (a host clock ahead of ours), cannot establish order.
func publishingReceiptOvertaken(since time.Time, rows []db.AuditLaterPublishingRecordsRow) bool {
	return slices.ContainsFunc(rows, func(row db.AuditLaterPublishingRecordsRow) bool {
		var r contract.PublishingHostRecord
		if json.Unmarshal(row.Value, &r) != nil {
			return false
		}
		observed := publishingObservationTime(r.Result)
		return observed.After(since) && !observed.After(row.At)
	})
}

func laterPublishingRecords(q *Request, rec contract.PublishingRecord, value []byte, since time.Time) ([]db.AuditLaterPublishingRecordsRow, error) {
	return q.db().AuditLaterPublishingRecords(q.ctx(), db.AuditLaterPublishingRecordsParams{
		ProjectID: rec.ProjectId, Target: "publishing:" + rec.Repo, Provider: string(rec.Provider), Host: rec.Host,
		Number: rec.Number, Since: pgtype.Timestamptz{Time: since, Valid: true}, Value: value,
	})
}

func publishingReceiptSuperseded(q *Request, rec contract.PublishingRecord, value []byte, since time.Time) (bool, error) {
	if newer, err := publishingReceiptSupersededInHistory(q, rec, value, since); err != nil || newer {
		return newer, err
	}
	deliveryMu.Lock()
	last := deliveryLast
	deliveryMu.Unlock()
	repo := last.repos[deliveryBlocker{Provider: string(rec.Provider), Host: strings.ToLower(rec.Host), Repo: rec.Repo}.repositoryKey()]
	if repo == nil {
		return false, nil
	}
	var head string
	var closed bool
	var latest time.Time
	consider := func(observedHead string, observedClosed bool, startedAt, readAt time.Time) {
		orderAt := readAt
		if !since.IsZero() {
			// An overlapping read may have captured the state before this publication.
			if !startedAt.After(since) || readAt.Before(startedAt) {
				return
			}
			orderAt = startedAt
		}
		if !orderAt.IsZero() && !orderAt.Before(latest) {
			head, closed, latest = observedHead, observedClosed, orderAt
		}
	}
	if repo.ci.ReadProject == rec.ProjectId {
		if h, ok := repo.ci.OpenHeads[rec.Number]; ok {
			consider(h, false, repo.ci.OpenListStartedAt, repo.ci.OpenListReadAt)
		}
		if h, ok := repo.ci.MergedHeads[rec.Number]; ok {
			consider(h, false, repo.ci.ClosedListStartedAt, repo.ci.ClosedListReadAt)
		}
		if _, ok := repo.ci.ClosedUnmerged[rec.Number]; ok {
			consider("", true, repo.ci.ClosedListStartedAt, repo.ci.ClosedListReadAt)
		}
	}
	key := fmt.Sprintf("%s|%d", rec.ProjectId, rec.Number)
	if linked, ok := repo.ci.LinkedHeads[key]; ok {
		consider(linked.Head, linked.State == "closed", linked.StartedAt, linked.ReadAt)
	}
	if closure, ok := repo.ci.LinkedClosed[key]; ok {
		consider("", true, closure.StartedAt, closure.ReadAt)
	}
	return closed || validCommitSHA(head) && head != deref(rec.HeadSha), nil
}

func publishingRecordRoute(q *Request, b *contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
	var none contract.PublishingHostRecordReply
	if b.HostId != q.hostID() {
		return none, fail(403, "Host rejected")
	}
	if action := deref(b.Action); action == contract.ForgeDraftRebaseCheck || action == contract.ForgeDraftRebaseConverted {
		return publishingDraftRebaseRecord(q, b)
	}
	cmdID := deref(b.CommandId)
	execID := deref(b.ExecutionId)
	action := deref(b.Action)
	receivedAt := time.Now().UTC()
	now := receivedAt.Format(time.RFC3339)
	rec := publishingRecordToContract(b, now)
	observationTime := publishingObservationTime(b.Result)
	futureObservation := observationTime.After(receivedAt)
	if futureObservation {
		observationTime = receivedAt
		if action == "publish_draft" {
			observationTime = time.Time{}
		}
	} else if !observationTime.IsZero() && action == "publish_draft" {
		rec.Since = observationTime.UTC().Format(time.RFC3339)
	}
	outcome := "completed"
	if deref(b.Error) != "" {
		outcome = "failed"
	}
	var problem, queuePolicy string
	publishDerived := func(replay, superseded bool) {
		facts := publishingFacts(*b)
		hasBase := publishingHasBaseFields(*b, facts)
		baseObs := baseStateFromPublishingRecord(*b, facts, observationTime)
		pubMu.Lock()
		if outcome == "completed" && rec.Number > 0 && !superseded {
			key := publishingRecordKey(rec.ProjectId, rec)
			if action != projectpublisher.ClosePR {
				old, exists := pubRecords[key]
				if replay && exists && old.Since != "" && deref(old.HeadSha) == deref(rec.HeadSha) && old.Stage == rec.Stage {
					rec.Since = old.Since
				}
				if !(observationTime.IsZero() && replay && exists) && (old.observedAt.IsZero() || !observationTime.Before(old.observedAt)) {
					if !hasBase && old.base.Class != "" && old.base.Head == b.HeadSha {
						baseObs = old.base
					}
					pubRecords[key] = cachedPublishingRecord{PublishingRecord: rec, observedAt: observationTime, base: baseObs}
				}
			} else if cached := pubRecords[key]; b.State == "CLOSED" && deref(cached.HeadSha) == b.HeadSha {
				// The audit retains the close receipt. Delivery's open list comes from the forge.
				delete(pubRecords, key)
			}
		}
		if cmdID != "" {
			pubCmdOutcomes[cmdID] = publishingCmdOutcome{
				reported: true,
				outcome:  outcome,
				errMsg:   contract.MergePermissionProblemDetail(deref(b.Error), problem),
				result:   b.Result,
			}
		}
		pubMu.Unlock()
		if outcome == "completed" && action != projectpublisher.ClosePR && rec.Number > 0 && hasBase && !superseded {
			if replay && observationTime.IsZero() {
				restoreDeliveryBaseIfAbsent(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number, deref(rec.Branch), firstString(deref(rec.BaseBranch), "main"), baseObs)
			} else {
				recordDeliveryBaseObservation(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number, deref(rec.Branch), firstString(deref(rec.BaseBranch), "main"), baseObs)
			}
		}
		publishingWakeCommand(cmdID)
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(wq *Request) error {
		if !hostHolderAllowsProject(wq, wq.host.Holder, rec.ProjectId) {
			return fail(403, "Publishing host project rejected")
		}
		sourceID := execID
		commandResult := false
		var command agentCommand
		if cmdID != "" {
			cmd, err := commandOf(wq, b.HostId, execID, cmdID, "Publishing record rejected")
			if err != nil {
				return err
			}
			command = cmd
			if cmd.Kind == string(contract.CommandKindPublishing) {
				commandResult = true
				var payload contract.PublishingCommandPayload
				if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
					return err
				}
				if payload.Action == projectpublisher.ClosePR {
					if action != payload.Action || b.Number != valueOr(payload.Number) ||
						b.Branch != deref(payload.Branch) || deref(b.RequestId) != payload.RequestId ||
						b.Repo != payload.Repo || b.Provider != payload.Provider || b.Host != payload.Host || rec.ProjectId != payload.ProjectId ||
						(outcome == "completed" && (!matchesPublishingCloseState(deref(payload.HygieneStep), b.State) || b.HeadSha != deref(payload.ExpectedHeadSha))) {
						return fail(403, "Publishing close receipt does not match its command")
					}
				}
				sourceID = deref(payload.SourceExecutionId)
			}
		} else if execID != "" {
			if err := ownedBody(wq, b.HostId, execID); err != nil {
				return err
			}
		}
		if source := deref(b.SourceExecutionId); source != "" && source != sourceID {
			return fail(403, "Publishing record source execution rejected")
		}
		// A timed-out host delivery may have committed even though its reply was lost.
		// Only the identical record for the same publishing command is idempotent.
		// A native publish_draft receipt travels under the agent's start command, so the command kind does not decide.
		superseded := false
		if cmdID != "" && action == "publish_draft" {
			value := auditValue(b)
			committed, err := wq.db().AuditPublishingReceiptAt(wq.ctx(), db.AuditPublishingReceiptAtParams{
				ProjectID: rec.ProjectId, Target: "publishing:" + b.Repo, Value: value,
			})
			if err != nil {
				return err
			}
			if committed.Valid && !observationTime.IsZero() && observationTime.After(committed.Time) {
				// A receipt stored by an older coordinator can still reveal a future host clock.
				futureObservation, observationTime = true, time.Time{}
			}
			if committed.Valid && outcome == "completed" {
				timeUnknown, err := wq.db().AuditPublishingReceiptTimeUnknown(wq.ctx(), db.AuditPublishingReceiptTimeUnknownParams{
					ProjectID: rec.ProjectId, Target: "publishing:" + b.Repo, Value: value,
				})
				if err != nil {
					return err
				}
				if timeUnknown {
					observationTime = time.Time{}
				}
			}
			if futureObservation && outcome == "completed" {
				timeUnknown, err := wq.db().AuditPublishingReceiptTimeUnknown(wq.ctx(), db.AuditPublishingReceiptTimeUnknownParams{
					ProjectID: rec.ProjectId, Target: "publishing:" + b.Repo, Value: value,
				})
				if err != nil {
					return err
				}
				if !timeUnknown {
					if err := audit(wq, "publishing:"+b.Repo, "publish_draft_time_unknown", nil, b, auditExtra{ProjectID: b.ProjectId, Holder: wq.host.Holder}); err != nil {
						return err
					}
				}
			}
			wasSuperseded := false
			if outcome == "completed" {
				if committed.Valid {
					superseded, err = wq.db().AuditPublishingReceiptWasSuperseded(wq.ctx(), db.AuditPublishingReceiptWasSupersededParams{
						ProjectID: rec.ProjectId, Target: "publishing:" + b.Repo, Value: value,
					})
					if err != nil {
						return err
					}
					wasSuperseded = superseded
				}
				if !superseded {
					if superseded, err = publishingReceiptSuperseded(wq, rec, value, observationTime); err != nil {
						return err
					}
				}
				if !superseded && !committed.Valid && !observationTime.IsZero() {
					later, err := laterPublishingRecords(wq, rec, value, observationTime)
					if err != nil {
						return err
					}
					superseded = publishingReceiptOvertaken(observationTime, later)
				}
			}
			if committed.Valid {
				if !observationTime.IsZero() {
					rec.Since = observationTime.UTC().Format(time.RFC3339)
				} else {
					rec.Since = committed.Time.UTC().Format(time.RFC3339)
				}
				if superseded && !wasSuperseded {
					if err := audit(wq, "publishing:"+b.Repo, "publish_draft_superseded", nil, b, auditExtra{ProjectID: b.ProjectId, Holder: wq.host.Holder}); err != nil {
						return err
					}
				}
				afterCommit(wq, func() { publishDerived(true, superseded) })
				return nil
			}
		}
		if execID != "" {
			execution, err := wq.db().ExecutionByID(wq.ctx(), execID)
			if err != nil {
				return err
			}
			if rec.ProjectId != "" && deref(execution.ProjectID) != rec.ProjectId {
				return fail(403, "Publishing record project rejected")
			}
			// The publishing result and the status receipt travel separately. Either can land first.
			if commandResult && outcome == "failed" && execution.Kind == db.ExecutionKindHostJob &&
				execution.State != db.ExecutionStateSucceeded && execution.State != db.ExecutionStateCancelled {
				if err := recordExecutionProblem(wq, execID, deref(b.Error)); err != nil {
					return err
				}
			}
		}
		code, err := recordLegacyMergePermission(wq, b, command, sourceID)
		if err != nil {
			return err
		}
		problem = code
		if action == contract.ForgeMergeScopeCheck {
			if code == "" && contract.DeclaresNoMergeQueue(rec.ProjectId,
				contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo}, deref(b.BaseBranch)) {
				queuePolicy = "none"
			}
			return nil
		}
		if cmdID != "" && (action == "request_merge" || action == projectpublisher.RepublishDraft) {
			value := auditValue(b)
			receipt, err := wq.db().AuditActionReceipt(wq.ctx(), db.AuditActionReceiptParams{
				Action: action, ProjectID: rec.ProjectId, Target: "publishing:" + b.Repo, Value: value,
			})
			if err != nil {
				return err
			}
			superseded = receipt.Superseded
			if !superseded && outcome == "completed" && !observationTime.IsZero() {
				if superseded, err = publishingReceiptSuperseded(wq, rec, value, observationTime); err != nil {
					return err
				}
				if !superseded {
					later, err := laterPublishingRecords(wq, rec, value, observationTime)
					if err != nil {
						return err
					}
					superseded = publishingReceiptOvertaken(observationTime, later)
				}
			}
			if receipt.Committed {
				afterCommit(wq, func() { publishDerived(true, superseded) })
				return nil
			}
		}
		mayObserve := true
		if action == "request_merge" && outcome == "completed" {
			var err error
			mayObserve, err = mergeReceiptAdmitted(wq, b, command)
			if err != nil {
				return err
			}
		}
		if mayObserve && !superseded && !(action == "publish_draft" && observationTime.IsZero()) {
			if err := observePublishingBlockers(wq, b); err != nil {
				return err
			}
		}
		auditAction := action
		if superseded {
			auditAction += "_superseded" // publish_draft, republish_draft or request_merge: on record, never the newest state
		}
		if err := audit(wq, "publishing:"+b.Repo, auditAction, nil, b, auditExtra{
			ProjectID: b.ProjectId,
			Holder:    wq.host.Holder,
		}); err != nil {
			return err
		}
		if action == "request_merge" && strings.HasPrefix(deref(b.Error), contract.PublishingMergeRefused) {
			if err := releaseMergeAdmission(wq, b, command); err != nil {
				return err
			}
		}
		if commandResult && action == "request_merge" && outcome == "failed" {
			if err := ownerMergeFailed(wq, deref(b.RequestId), deref(b.ProjectId), deref(b.Error)); err != nil {
				return err
			}
		}
		if action == "request_merge" && outcome == "completed" {
			if err := wakeStoppedTaskMerge(wq, rec.ProjectId, b.Repo, b.Number); err != nil {
				return err
			}
		}
		if rec.ProjectId != "" {
			if err := wq.db().DeliveryStatePut(wq.ctx(), db.DeliveryStatePutParams{
				ID:          "delivery-state:" + rec.ProjectId,
				ProjectID:   rec.ProjectId,
				RefreshedAt: &now,
			}); err != nil {
				return err
			}
		}
		afterCommit(wq, func() { publishDerived(action == "publish_draft" && observationTime.IsZero(), superseded) })
		return nil
	})
	if err != nil {
		return none, err
	}
	reply := contract.PublishingHostRecordReply{Ok: true, ProblemCode: optStr(problem), MergeQueuePolicy: optStr(queuePolicy)}
	if action == contract.ForgeMergeScopeCheck {
		reply.MergeScopeChecked = ptr(true)
	}
	return reply, nil
}

type publishingMutationParams struct {
	action            string
	requestID         string
	projectID         *string
	repoID            *string
	repo              *string
	branch            *string
	number            *int64
	hostID            *string
	expectedHeadSha   *string
	title             *string
	body              *string
	artifactID        *string
	description       *string
	mergeMethod       *string
	sourceExecutionID *string
	requireLocalHost  bool
	requireAutoMerge  bool
	ownerMerge        bool // the owner answered yes to this exact commit (answerOwnerMerge)
	keepBranch        bool
	hygieneStep       string
	hygieneOperation  string
	hygieneRepoID     int64
	hygieneState      string
	taskStop          bool // cancel_merge_request for a stopped task (queueMergeStop): no veto
	excludeHosts      map[string]bool
}

// sameTarget: a request id that completed answers only the same request. For another change the caller gets a refusal
// that names the stored one, never its result. stored is the PublishingCommandPayload of the completed command.
func (p publishingMutationParams) sameTarget(stored []byte) error {
	var c contract.PublishingCommandPayload
	if err := json.Unmarshal(stored, &c); err != nil {
		return err
	}
	repo := deref(p.repo)
	if valueOr(p.number) == valueOr(c.Number) && deref(p.expectedHeadSha) == deref(c.ExpectedHeadSha) &&
		(deref(p.branch) == "" || *p.branch == deref(c.Branch)) &&
		(deref(p.repoID) == "" || *p.repoID == deref(c.RepoId)) &&
		(repo == "" || strings.EqualFold(repo, c.Repo) || strings.EqualFold(repo, c.Host+"/"+c.Repo)) {
		return nil
	}
	target := c.Host + "/" + c.Repo
	if c.Number != nil {
		target += fmt.Sprintf(" number %d", *c.Number)
	}
	if c.Branch != nil {
		target += " branch " + *c.Branch
	}
	if c.ExpectedHeadSha != nil {
		target += " commit " + *c.ExpectedHeadSha
	}
	return fail(409, "requestId "+p.requestID+" already completed "+p.action+" for "+target+". Use a new requestId for another target")
}

func resolvePublishingTarget(q *Request, p publishingMutationParams) (projectID, targetHost, cmdID string, err error) {
	if deref(p.projectID) == "" && deref(p.sourceExecutionID) != "" {
		se, eerr := getExecution(q, *p.sourceExecutionID)
		if eerr != nil {
			return "", "", "", eerr
		}
		if se.ProjectID != "" {
			p.projectID = ptr(se.ProjectID)
		}
	}
	if deref(p.projectID) == "" {
		return "", "", "", fail(400, "Expected projectId")
	}
	projectID = *p.projectID
	if !mayAccessProjectID(q.person, projectID) {
		return "", "", "", fail(404, "Unknown project")
	}
	settings, prefix, err := loadPublishingSettings(q, projectID)
	if err != nil {
		return "", "", "", err
	}
	if settings.Execution == nil || !settings.Execution.Forge {
		return "", "", "", fail(403, "Project does not grant forge execution")
	}
	autoMerge := settings.autoMerge()
	if p.requireAutoMerge && !autoMerge {
		return "", "", "", fail(403, "Project does not grant auto-merge. Ask the owner with approval_ask")
	}

	var sourceExec *agentExecution
	var sourceSession agentSession
	var sourceSessionBranch string
	var preferredRepoID *string
	if deref(p.sourceExecutionID) != "" {
		se, eerr := getExecution(q, *p.sourceExecutionID)
		if eerr != nil {
			return "", "", "", eerr
		}
		if se.ProjectID != "" && se.ProjectID != projectID {
			return "", "", "", fail(403, "Source execution belongs to another project")
		}
		s, serr := sessionByID(q, se.SessionID)
		if serr != nil {
			return "", "", "", serr
		}
		if p.requireLocalHost {
			if s.Access == "read" {
				return "", "", "", fail(403, "Read-only session cannot publish")
			}
			if s.Branch != nil && !*s.Branch {
				return "", "", "", fail(403, "Branchless session cannot publish")
			}
		}
		prof, _ := profileOf(se.AgentConfig)
		if fleetDesigner(projectID, prof.ID) {
			return "", "", "", fail(403, "The Fleet design execution creates a proposal and cannot publish it")
		}
		if len(settings.Execution.Profiles) > 0 && prof.ID != "" && !slices.Contains(settings.Execution.Profiles, prof.ID) {
			return "", "", "", fail(403, "Execution profile is not granted forge access")
		}
		sourceExec = &se
		sourceSession = s
		for _, co := range settings.Environments {
			if co.HostID == deref(se.HostID) && co.Repo != nil {
				preferredRepoID = co.Repo
				break
			}
		}
	}

	var chosen *projectRepo
	var chosenRef contract.RepoRef
	for i := range settings.Repos {
		r := settings.Repos[i]
		ref, rok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
		if !rok {
			continue
		}
		if deref(p.repoID) != "" {
			if r.ID == *p.repoID {
				chosen, chosenRef = &r, ref
				break
			}
			continue
		}
		if deref(p.repo) != "" {
			if strings.EqualFold(ref.Slug, *p.repo) || strings.EqualFold(ref.Host+"/"+ref.Slug, *p.repo) {
				chosen, chosenRef = &r, ref
				break
			}
			continue
		}
		if preferredRepoID != nil {
			if r.ID == *preferredRepoID {
				chosen, chosenRef = &r, ref
				break
			}
			continue
		}
		chosen, chosenRef = &r, ref
		break
	}
	if chosen == nil {
		return "", "", "", fail(404, "Repository is not granted by project")
	}
	if repo := deref(p.repo); p.hygieneOperation != "" && repo != "" && !strings.EqualFold(repo, chosenRef.Host+"/"+chosenRef.Slug) {
		return "", "", "", fail(409, "Granted repository changed after preview")
	}

	if p.action == "request_merge" {
		target := mergePermissionTarget(chosenRef, firstString(chosen.DefaultBranch, "main"))
		code, err := openMergePermissionCode(q, projectID, target)
		if err != nil {
			return "", "", "", err
		}
		if code != "" {
			return "", "", "", &mergeAdmissionHold{code: code, source: deref(p.sourceExecutionID)}
		}
	}
	app := projectpublisher.Required(chosenRef)
	if app && !p.taskStop && (p.action == "cancel_merge_request" || p.action == "request_merge") {
		// Match the App callback's order: publishing lock before design's task lock.
		if err := acquireTxLock(q, appRecoveryLock); err != nil {
			return "", "", "", err
		}
	}

	if sourceExec != nil {
		if err := checkCurrentPublishingSession(q, projectID, publishingTask(*sourceExec, sourceSession), sourceSession.ID); err != nil {
			return "", "", "", err
		}
		if err := checkPublishingDesign(q, projectID, *sourceExec, p.action, deref(p.expectedHeadSha), chosenRef); err != nil {
			return "", "", "", err
		}
	}
	if sourceExec != nil {
		sourceSessionBranch = publicationExecutionBranch(prefix, *sourceExec)
	}
	branch := deref(p.branch)
	if branch == "" && sourceSessionBranch != "" {
		branch = sourceSessionBranch
	}
	// The receipt gives the change to the source's task, so only the writer that owns the branch can be the source. The
	// App callback checks this for its repository.
	if !app && sourceExec != nil && p.action != projectpublisher.ClosePR {
		if sourceSession.Access == "read" || sourceSession.Branch != nil && !*sourceSession.Branch {
			return "", "", "", fail(403, "A read-only or branchless session cannot be the source of a publication")
		}
		if branch != sourceSessionBranch {
			return "", "", "", fail(403, "Source execution does not own branch "+branch+". Name the execution that published it as sourceExecutionId")
		}
	}
	if branch == "" && p.number != nil && *p.number > 0 {
		pubMu.Lock()
		for _, rec := range pubRecords {
			if rec.ProjectId == projectID && strings.EqualFold(rec.Repo, chosenRef.Slug) && rec.Number == *p.number && deref(rec.Branch) != "" {
				branch = *rec.Branch
				break
			}
		}
		pubMu.Unlock()
		if branch == "" {
			deliveryMu.Lock()
			for _, dr := range deliveryLast.repos {
				for _, it := range dr.items {
					if it.ProjectId == projectID && strings.EqualFold(it.Repo, chosenRef.Slug) && it.Number == *p.number && deref(it.Branch) != "" {
						branch = *it.Branch
						break
					}
				}
				if branch != "" {
					break
				}
			}
			deliveryMu.Unlock()
		}
	}
	if p.action == "mark_ready" || p.action == "request_merge" {
		var sourceTask string
		if sourceExec != nil {
			sourceTask = publishingTask(*sourceExec, sourceSession)
		}
		if err := checkTaskMerge(q, p.action, projectID, chosenRef.Slug, valueOr(p.number), branch, sourceTask); err != nil {
			return "", "", "", err
		}
		var number string
		if p.number != nil {
			number = strconv.FormatInt(*p.number, 10)
		}
		owner, err := q.db().PublishedChangeTask(q.ctx(), db.PublishedChangeTaskParams{
			ProjectID: projectID, Target: "publishing:" + chosenRef.Slug, Number: number, Branch: branch})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", err
		}
		owner = firstString(owner, sourceTask)
		if answersInPerson(q) { // a person's own request is that person's decision
			err = letsTaskGo(q, owner, &projectID, p.action)
		} else {
			err = checkHumanStop(q, projectID, chosenRef, valueOr(p.number), branch, owner)
		}
		if err != nil {
			return "", "", "", err
		}
	}
	if p.requireLocalHost && !strings.HasPrefix(branch, prefix+"/") {
		return "", "", "", fail(403, "Branch is outside project branchPrefix")
	}

	if p.action == projectpublisher.ClosePR {
		if p.hygieneOperation == "close_pr" && chosenRef.Provider != "github" || p.hygieneOperation == "close_mr" && chosenRef.Provider != "gitlab" {
			return "", "", "", fail(409, "Close operation differs from the granted forge provider")
		}
		if !validForgeBranch(branch) || !projectpublisher.ManagedCloseBranch(branch, prefix, firstString(chosen.DefaultBranch, "main")) {
			return "", "", "", fail(403, "Close requires a non-default branch inside the project branchPrefix")
		}
		if err := checkPublishingRetirementOwner(q, projectID, prefix, branch, chosenRef, p.requestID); err != nil {
			return "", "", "", err
		}
		if p.hygieneOperation == "fleet_branches_cleanup" {
			if err := requireBranchCleanupReceipt(q, projectID, prefix, branch, deref(p.expectedHeadSha), chosenRef, valueOr(p.number)); err != nil {
				return "", "", "", err
			}
		}
	}

	online, err := publishingOnlineHosts(q)
	if err != nil {
		return "", "", "", err
	}
	envHosts := map[string]bool{}
	for _, co := range settings.Environments {
		if co.Repo == nil || *co.Repo == chosen.ID {
			envHosts[co.HostID] = true
		}
	}
	requireHost := ""
	if p.requireLocalHost && sourceExec != nil {
		requireHost = deref(sourceExec.HostID)
	} else if deref(p.hostID) != "" {
		requireHost = *p.hostID
	}
	if app && (!projectpublisher.Serves(projectID, chosenRef) || (requireHost != "" && requireHost != projectpublisher.Executor)) {
		return "", "", "", fail(409, "Repository GitHub App publishing requires an eligible PDS18 execution")
	}
	hostIDs := make([]string, 0, len(online))
	for _, host := range online {
		hostIDs = append(hostIDs, host.id)
	}
	draining, err := blockedHostProjects(q, projectID, hostIDs)
	if err != nil {
		return "", "", "", err
	}
	targetHost = selectPublishingMediator(online, chosenRef, func(h publishingHostView) bool {
		if draining[h.id] != "" {
			return false
		}
		return !p.excludeHosts[h.id] &&
			(requireHost == "" || h.id == requireHost) &&
			(len(envHosts) == 0 || envHosts[h.id]) &&
			(p.action != "request_merge" || app || contract.HasCapability(h.caps, string(contract.CapabilityPublishingMergeAdmissionV1))) &&
			(p.action != projectpublisher.ClosePR || contract.HasCapability(h.caps, string(contract.CapabilityPublishingClosePrV2))) &&
			(p.action != projectpublisher.ClosePR || !p.keepBranch || contract.HasCapability(h.caps, string(contract.CapabilityPublishingClosePrKeepBranchV1))) &&
			(p.hygieneOperation == "" || contract.HasCapability(h.caps, string(contract.CapabilityPublishingHygieneV1))) &&
			hostHolderAllowsProject(q, h.holder, projectID)
	})
	if targetHost == "" {
		if deref(p.hostID) != "" && !p.requireLocalHost {
			return "", "", "", fail(409, "Requested host "+requireHost+" is not online and eligible for publishing "+chosenRef.Slug)
		}
		if requireHost != "" {
			return "", "", "", fail(409, "Source execution host is not online and eligible for publishing "+chosenRef.Slug)
		}
		return "", "", "", fail(409, "No online eligible host has an available publishing connection for "+chosenRef.Slug)
	}

	defBranch := chosen.DefaultBranch
	if defBranch == "" {
		defBranch = "main"
	}
	mergeMethod := deref(p.mergeMethod)
	if mergeMethod == "" && settings.Integration != nil && settings.Integration.MergeMethod != "" {
		mergeMethod = settings.Integration.MergeMethod
	}
	if mergeMethod == "" {
		mergeMethod = "squash"
	}
	payload := contract.PublishingCommandPayload{
		Action:            p.action,
		RequestId:         p.requestID,
		ProjectId:         projectID,
		RepoId:            optStr(chosen.ID),
		Repo:              chosenRef.Slug,
		Host:              chosenRef.Host,
		Provider:          chosenRef.Provider,
		Remote:            optStr(chosen.Remote),
		Prefix:            optStr(prefix),
		Branch:            optStr(branch),
		BaseBranch:        defBranch,
		Number:            p.number,
		Title:             p.title,
		Body:              p.body,
		ExpectedHeadSha:   p.expectedHeadSha,
		ArtifactId:        p.artifactID,
		Description:       p.description,
		MergeMethod:       mergeMethod,
		SourceExecutionId: p.sourceExecutionID,
		AutoMerge:         autoMerge || p.ownerMerge,
	}
	if p.keepBranch {
		payload.KeepBranch = ptr(true)
	}
	payload.HygieneStep, payload.HygieneRequestState = optStr(p.hygieneStep), optStr(p.hygieneState)
	if p.hygieneRepoID != 0 {
		payload.HygieneRepositoryId = ptr(p.hygieneRepoID)
	}
	if settings.Integration != nil {
		if settings.Integration.StaleBaseDays != nil {
			payload.StaleBaseDays = settings.Integration.StaleBaseDays
		}
		if settings.Integration.BranchUpdateMethod != "" {
			payload.BranchUpdateMethod = optStr(settings.Integration.BranchUpdateMethod)
		}
	}

	var decision string
	decisionBranch := branch
	if app && !p.taskStop && (p.action == "cancel_merge_request" || p.action == "request_merge") && (payload.Number != nil || branch != "") {
		target := projectpublisher.Operation{Repo: projectpublisher.OperationRepo(chosenRef), Base: defBranch, Number: valueOr(payload.Number), Branch: branch}
		switch {
		case p.action == "cancel_merge_request":
			fencedBranch, err := fenceAppRecovery(q, target, projectpublisher.Authorize)
			if err != nil {
				return "", "", "", err
			}
			decision = "merge_veto_legacy"
			if fencedBranch != "" {
				decision, decisionBranch = "merge_veto", fencedBranch
			}
		case q.agent == "":
			decision = "merge_resume"
		}
	}
	if q.agent == "" && q.person != nil && contract.DeclaresNoMergeQueue(projectID, chosenRef, defBranch) {
		switch p.action {
		case "cancel_merge_request":
			if payload.Number != nil || branch != "" {
				decision = "merge_veto"
			}
		case "request_merge":
			if !contract.ValidPublishingSHA(deref(payload.ExpectedHeadSha)) {
				return "", "", "", fail(400, "Declared no-queue delivery requires exact expectedHeadSha")
			}
			var number string
			if payload.Number != nil {
				number = strconv.FormatInt(*payload.Number, 10)
			}
			if number != "" || branch != "" {
				vetoSeq, err := publishingVetoSequence(q, projectID, chosenRef.Slug, number, branch)
				if err != nil {
					return "", "", "", err
				}
				if vetoSeq != 0 {
					payload.OperatorVetoSeq = &vetoSeq
				}
			}
		}
	}
	if p.action == projectpublisher.ClosePR {
		cmdID, err = queueRetirementCommand(q, targetHost, payload)
		if err == nil {
			var cmd agentCommand
			cmd, err = commandGet(q, cmdID)
			targetHost = cmd.HostID
		}
		return projectID, targetHost, cmdID, err
	}
	cmdID, err = queuePublishingCommand(q, targetHost, payload)
	if err == nil && decision != "" && !p.taskStop {
		scope := struct {
			Branch    *string `json:"branch,omitempty"`
			Number    *int64  `json:"number,omitempty"`
			CommandID string  `json:"commandId"`
		}{Branch: optStr(decisionBranch), Number: payload.Number, CommandID: cmdID}
		err = audit(q, "publishing:"+chosenRef.Slug, decision, nil, scope, auditExtra{ProjectID: &projectID})
	}
	return projectID, targetHost, cmdID, err
}

func publishingTask(source agentExecution, session agentSession) string {
	return firstString(source.TaskID, session.TaskID, source.DeliveryID, session.DeliveryID)
}

func checkCurrentPublishingSession(q *Request, projectID, task, session string) error {
	if task == "" {
		return nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
		return err
	}
	superseded, err := q.db().SessionPublishingSuperseded(q.ctx(), db.SessionPublishingSupersededParams{
		TaskID: task, ProjectID: projectID, SessionID: session,
	})
	if err == nil && superseded {
		return fail(409, "Publishing moved to a fresh writer for this task. Read the current change's status from its owning session.")
	}
	return err
}

// The caller holds the task lifecycle lock through admission of the new writer.
func fenceFreshWriterPublishing(q *Request, project, task string) error {
	for _, repo := range projectRepoSpecs(q, project) {
		if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok && projectpublisher.Serves(project, ref) {
			if q.app.fenceTaskPublishing != nil {
				return q.app.fenceTaskPublishing(q.ctx(), task)
			}
			// The publisher fences by task, so one call covers every repository of the project.
			result, err := projectpublisher.Authorize(q.ctx(), projectpublisher.Operation{Action: projectpublisher.FenceTaskPushes, Base: "main", TaskID: task})
			var reply struct{ Fenced bool }
			if err != nil {
				return fail(409, "Fleet could not fence prior publishing tickets: "+err.Error())
			}
			if json.Unmarshal(result.Result, &reply) != nil || !reply.Fenced {
				return fail(409, "Fleet could not confirm the prior publishing tickets were fenced")
			}
			return nil
		}
	}
	return nil
}

func checkPublishingDesign(q *Request, projectID string, source agentExecution, action, head string, ref contract.RepoRef) error {
	if projectID != "fleet" || (!projectpublisher.PushAction(action) && action != "mark_ready" && action != "request_merge") {
		return nil
	}
	link, err := q.db().TaskExecutionLink(q.ctx(), source.ID)
	if err != nil {
		return err
	}
	task := deref(link.TaskID)
	if task == "" && source.SessionID != "" {
		session, err := sessionByID(q, source.SessionID)
		if err != nil {
			return err
		}
		task = firstString(session.TaskID, session.DeliveryID)
	}
	return checkDesignPublication(q, task, source.ID, ref.Host+"/"+ref.Slug, action, head)
}

// queuePublishingCommand creates a host job and its typed command in the caller's transaction.
func queuePublishingCommand(q *Request, targetHost string, payload contract.PublishingCommandPayload) (string, error) {
	cmdID := newID()
	return cmdID, insertPublishingCommand(q, targetHost, cmdID, payload)
}

func insertPublishingCommand(q *Request, targetHost, cmdID string, payload contract.PublishingCommandPayload) error {
	eid := newID() // a host job: no session
	var director string
	if q.person != nil && (payload.Action == projectpublisher.ClosePR ||
		projectpublisher.Required(contract.RepoRef{Provider: payload.Provider, Host: payload.Host, Slug: payload.Repo})) {
		director = q.person.Email
	}
	if err := executionStart(q, fleetFor(q, fleetHostJob), &struct {
		ID          string `json:"id"`
		ExecutionID string `json:"executionId"`
		HostID      string `json:"hostId"`
		ProjectID   string `json:"projectId"`
		State       string `json:"state"`
		CreatedAt   int64  `json:"createdAt"`
		Actor       string `json:"actor"`
		DirectedBy  string `json:"directedBy,omitempty"`
	}{ID: eid, ExecutionID: eid, HostID: targetHost, ProjectID: payload.ProjectId, State: "preparing", CreatedAt: nowMs(), Actor: "program-worker", DirectedBy: director}); err != nil {
		return err
	}
	if err := commandPut(q, &agentCommand{
		ID:          cmdID,
		ExecutionID: eid,
		HostID:      targetHost,
		ProjectID:   payload.ProjectId,
		Kind:        string(contract.CommandKindPublishing),
		Status:      "pending",
		HandedOut:   ptr(false), // App callbacks can arrive before the host's receipt.
		Payload:     jsonBytes(payload),
	}); err != nil {
		return err
	}
	return nil
}

// A hold must commit its execution association before returning the refusal.
type mergeAdmissionHold struct {
	code   string
	source string
}

func (e *mergeAdmissionHold) Error() string {
	return mergeOnHold(e.code)
}

func runPublishingMutation[Rep any](q *Request, p publishingMutationParams) (Rep, error) {
	var none Rep
	if strings.TrimSpace(p.requestID) == "" {
		return none, fail(400, "Expected requestId")
	}
	tried := map[string]bool{}
	p.excludeHosts = tried
	var lastMsg string
	for {
		var targetHost, cmdID string
		var earlier json.RawMessage
		var permissionHold *mergeAdmissionHold
		runWrite := func(wq *Request) error {
			pid := deref(p.projectID)
			if pid == "" && deref(p.sourceExecutionID) != "" {
				if se, eerr := getExecution(wq, *p.sourceExecutionID); eerr == nil && se.ProjectID != "" {
					pid = se.ProjectID
				}
			}
			if (p.action != projectpublisher.ClosePR || projectpublisher.IsHygieneStep(p.hygieneStep)) && pid != "" {
				done, err := wq.db().PublishingRequestResult(wq.ctx(), db.PublishingRequestResultParams{
					ProjectID: pid, Action: p.action, RequestID: p.requestID, SourceExecutionID: deref(p.sourceExecutionID),
				})
				if err == nil {
					earlier = done.Result
					return p.sameTarget(done.Request)
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			var err error
			_, targetHost, cmdID, err = resolvePublishingTarget(wq, p)
			if errors.As(err, &permissionHold) {
				return associateMergePermission(wq, permissionHold.source, permissionHold.code)
			}
			return err
		}
		if q.tx == nil && q.app != nil {
			if err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, runWrite); err != nil {
				if lastMsg != "" {
					return none, fail(502, lastMsg)
				}
				return none, err
			}
		} else {
			if err := runWrite(q); err != nil {
				if lastMsg != "" {
					return none, fail(502, lastMsg)
				}
				return none, err
			}
		}
		if permissionHold != nil {
			return none, fail(403, permissionHold.Error())
		}
		if len(earlier) > 0 {
			if err := json.Unmarshal(earlier, &none); err != nil {
				return none, fail(502, "Invalid publishing result payload: "+err.Error())
			}
			return none, nil
		}
		if q.app != nil && targetHost != "" {
			q.app.wakeHost(targetHost)
		}
		out, err := publishingAwaitCommand(q.ctx(), cmdID, publishingCommandTimeout)
		if err != nil {
			return none, err
		}
		if (p.action == "request_merge" || p.action == projectpublisher.ClosePR) && !out.reported {
			return none, fail(502, "project-delivery-unconfirmed: publishing receipt missing; inspect exact-head status before retry")
		}
		if p.action == "request_merge" {
			if strings.HasPrefix(out.errMsg, contract.PublishingMergeRefused) ||
				strings.HasPrefix(out.errMsg, "project-delivery-unconfirmed") {
				return none, fail(502, out.errMsg)
			}
		}
		if out.outcome != "completed" {
			msg := out.errMsg
			if msg == "" {
				msg = "Publishing action failed"
			}
			if p.action == "request_merge" && strings.HasPrefix(msg, contract.ForgePermissionDenied+":") {
				return none, fail(403, msg)
			}
			if (p.action == projectpublisher.ClosePR && strings.HasPrefix(msg, projectpublisher.RetirementFence)) ||
				strings.Contains(msg, "head changed") || strings.Contains(msg, "draft") || strings.Contains(msg, "not open") {
				return none, fail(409, msg)
			}
			if p.action != projectpublisher.ClosePR && !p.requireLocalHost && deref(p.hostID) == "" && targetHost != "" && !tried[targetHost] {
				tried[targetHost] = true
				lastMsg = msg
				continue
			}
			return none, fail(502, msg)
		}
		if len(out.result) == 0 {
			return none, fail(502, "Host completed publishing action without result payload")
		}
		if err := json.Unmarshal(out.result, &none); err != nil {
			return none, fail(502, "Invalid publishing result payload: "+err.Error())
		}
		return none, nil
	}
}

const releaseStartOp = "publishing_release_start"

func publishingReleaseStart(q *Request, _ *contract.PublishingReleaseStartRequest) (contract.PublishingReleaseStartReply, error) {
	return startFleetRelease(q, projectpublisher.Authorize)
}

// startFleetRelease asks Fleet's GitHub App to start Fleet's own release workflow on main. A person with full access
// starts it, also through an outside agent on the Hub; a run does not. The publisher fixes what is started.
func startFleetRelease(q *Request, authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error)) (contract.PublishingReleaseStartReply, error) {
	var out contract.PublishingReleaseStartReply
	if q.agent != "" {
		return out, closed("start Fleet's own release")
	}
	if !fullAccess(q.person) {
		return out, fail(403, "Starting Fleet's release requires full access")
	}
	if q.hubFleet != nil {
		if q.hubProject != ciProject {
			return out, fail(403, "Fleet's release starts only in the project "+ciProject)
		}
		if err := q.app.store.Read(q.ctx(), q, q.hubFleet.authorizeWrite); err != nil {
			return out, err
		}
	}
	ctx := context.WithoutCancel(q.ctx()) // a caller that goes away must not hide a started run
	reply, err := authorize(ctx, projectpublisher.Operation{Action: projectpublisher.StartRelease, Base: "main"})
	if err == nil {
		if err = json.Unmarshal(reply.Result, &out); err == nil {
			err = out.Validate()
		}
	}
	record := func(q *Request, result any) error {
		return audit(q, "publishing:"+projectpublisher.Repo, "release_start", nil, result, auditExtra{ProjectID: ptr(ciProject)})
	}
	if err != nil {
		// The publisher's own error is a refusal before the start, or says that the start is not confirmed. Without its answer nobody knows.
		if reply.Error != "" && !strings.HasPrefix(reply.Error, projectpublisher.ReleaseUnconfirmed) {
			return out, fail(502, "Fleet's release was not started: "+err.Error())
		}
		text := "The start of Fleet's release is not confirmed: " + err.Error() + ". Read the runs of release.yml before another call"
		if failed := q.app.store.Write(ctx, q, nil, func(q *Request) error {
			return record(q, map[string]string{"state": "unconfirmed", "error": err.Error()})
		}); failed != nil {
			text += ". This call could not be recorded: " + failed.Error()
		}
		return out, fail(502, text)
	}
	return out, q.app.store.Write(ctx, q, nil, func(q *Request) error {
		if out.State == contract.PublishingReleaseStartStateStarted || out.State == contract.PublishingReleaseStartStatePaused { // a paused start has its run too
			if err := record(q, out); err != nil {
				return err
			}
		}
		if q.hubFleet != nil { // what runOp does for the hub's other writes
			return recordHubFleetWrite(q, releaseStartOp, out)
		}
		return nil
	})
}

func publishingPublishDraft(q *Request, r *contract.PublishingPublishDraftRequest) (contract.PublishingPublishDraftReply, error) {
	return runPublishingMutation[contract.PublishingPublishDraftReply](q, publishingMutationParams{
		action:            "publish_draft",
		requestID:         r.RequestId,
		projectID:         r.ProjectId,
		repoID:            r.RepoId,
		expectedHeadSha:   r.ExpectedHeadSha,
		title:             &r.Title,
		body:              &r.Body,
		sourceExecutionID: r.SourceExecutionId,
		requireLocalHost:  true,
	})
}

func publishingRecordCodeReview(q *Request, r *contract.PublishingRecordCodeReviewRequest) (contract.PublishingRecordCodeReviewReply, error) {
	return runPublishingMutation[contract.PublishingRecordCodeReviewReply](q, publishingMutationParams{
		action:            "record_code_review",
		requestID:         r.RequestId,
		projectID:         r.ProjectId,
		repoID:            r.RepoId,
		expectedHeadSha:   &r.ExpectedHeadSha,
		artifactID:        &r.ArtifactId,
		description:       &r.Description,
		sourceExecutionID: r.SourceExecutionId,
		requireLocalHost:  true,
	})
}

func publishingMarkReady(q *Request, r *contract.PublishingMarkReadyRequest) (contract.PublishingMarkReadyReply, error) {
	return runPublishingMutation[contract.PublishingMarkReadyReply](q, publishingMutationParams{
		action:            "mark_ready",
		requestID:         r.RequestId,
		projectID:         r.ProjectId,
		repoID:            r.RepoId,
		repo:              r.Repo,
		branch:            r.Branch,
		number:            r.Number,
		hostID:            r.HostId,
		expectedHeadSha:   r.ExpectedHeadSha,
		sourceExecutionID: r.SourceExecutionId,
	})
}

func publishingRequestMerge(q *Request, r *contract.PublishingRequestMergeRequest) (contract.PublishingRequestMergeReply, error) {
	var mm *string
	if r.MergeMethod != nil {
		s := string(*r.MergeMethod)
		mm = &s
	}
	return runPublishingMutation[contract.PublishingRequestMergeReply](q, publishingMutationParams{
		action:            "request_merge",
		requestID:         r.RequestId,
		projectID:         r.ProjectId,
		repoID:            r.RepoId,
		repo:              r.Repo,
		branch:            r.Branch,
		number:            r.Number,
		hostID:            r.HostId,
		expectedHeadSha:   r.ExpectedHeadSha,
		mergeMethod:       mm,
		sourceExecutionID: r.SourceExecutionId,
		requireAutoMerge:  true,
	})
}

func publishingCancelMergeRequest(q *Request, r *contract.PublishingCancelMergeRequestRequest) (contract.PublishingCancelMergeRequestReply, error) {
	return runPublishingMutation[contract.PublishingCancelMergeRequestReply](q, publishingMutationParams{
		action:            "cancel_merge_request",
		requestID:         r.RequestId,
		projectID:         r.ProjectId,
		repoID:            r.RepoId,
		repo:              r.Repo,
		branch:            r.Branch,
		number:            r.Number,
		hostID:            r.HostId,
		expectedHeadSha:   r.ExpectedHeadSha,
		sourceExecutionID: r.SourceExecutionId,
	})
}

// Close is destructive, so match the managed branch to its owning Fleet execution and repository.
func checkPublishingCloseOwner(q *Request, project, prefix, branch string, ref contract.RepoRef) error {
	_, _, err := publishingCloseOwner(q, project, prefix, branch, ref)
	return err
}

func publishingCloseOwner(q *Request, project, prefix, branch string, ref contract.RepoRef) (agentExecution, agentSession, error) {
	var none agentSession
	owner, err := appBranchExecution(q, prefix, branch)
	if err != nil {
		return owner, none, err
	}
	if owner.ID == "" || firstString(owner.dispatchProject(), owner.ProjectID) != project {
		return owner, none, fail(403, "Publishing close requires a branch owned by this Fleet project")
	}
	session, err := sessionByID(q, owner.SessionID)
	if err != nil {
		return owner, none, err
	}
	if session.ProjectID != project || session.Access != "write" || !isTrue(session.Branch) ||
		(owner.Dispatch != nil && (deref(owner.Dispatch.Access) == "read" || owner.Dispatch.Branch != nil && !*owner.Dispatch.Branch)) {
		return owner, none, fail(403, "Publishing close requires a writable managed workspace")
	}

	settings, pinnedPrefix, err := forgeProjectSettings(q, owner, project)
	if err != nil {
		return owner, none, err
	}
	pinned, ok := forgeSelectedRepoRef(settings, deref(owner.HostID))
	if !ok || pinned != ref || pinnedPrefix != prefix || settings.Execution == nil || !settings.Execution.Forge {
		return owner, none, fail(403, "Publishing close branch owner is outside the repository grant")
	}
	return owner, session, nil
}

func publishingClosePR(q *Request, r *contract.PublishingClosePrRequest) (contract.PublishingClosePrReply, error) {
	if q.person == nil || !fullAccess(q.person) {
		return contract.PublishingClosePrReply{}, fail(403, "Closing a request requires a Fleet operator with full access")
	}
	if strings.HasPrefix(strings.TrimSpace(r.RequestId), publishingGCRequestPrefix) || strings.HasPrefix(strings.TrimSpace(r.RequestId), publishingHygienePrefix) {
		return contract.PublishingClosePrReply{}, fail(400, "Reserved publishing request ID")
	}
	if strings.HasPrefix(strings.TrimSpace(r.RequestId), retiredReviewClosePrefix) {
		return contract.PublishingClosePrReply{}, fail(400, "Review convergence close requests are retired")
	}
	return runPublishingClosePR(q, r)
}

func runPublishingClosePR(q *Request, r *contract.PublishingClosePrRequest) (contract.PublishingClosePrReply, error) {
	return runPublishingClosePRKeep(q, r, true)
}

// keepBranch retires the request and leaves its source ref untouched.
func runPublishingClosePRKeep(q *Request, r *contract.PublishingClosePrRequest, keepBranch bool) (contract.PublishingClosePrReply, error) {
	if strings.TrimSpace(r.ProjectId) == "" || r.Number <= 0 || !validForgeBranch(r.Branch) || !contract.ValidPublishingSHA(r.ExpectedHeadSha) {
		return contract.PublishingClosePrReply{}, fail(400, "Close requires a project, request number, branch and exact expectedHeadSha")
	}
	requestID := strings.TrimSpace(r.RequestId)
	result, err := runPublishingMutation[contract.PublishingClosePrReply](q, publishingMutationParams{
		action: projectpublisher.ClosePR, requestID: requestID, projectID: &r.ProjectId,
		repoID: r.RepoId, repo: r.Repo, hostID: r.HostId, branch: &r.Branch, number: &r.Number,
		expectedHeadSha: &r.ExpectedHeadSha, body: r.Comment, keepBranch: keepBranch,
	})
	if err != nil {
		return result, err
	}
	if result.State != "CLOSED" || result.Number != r.Number || result.Branch != r.Branch ||
		result.HeadSha != r.ExpectedHeadSha || result.RequestId != requestID {
		return contract.PublishingClosePrReply{}, fail(409, "Publishing close receipt differs from the requested target")
	}
	return result, nil
}

// Keep unused pgx reference satisfied cleanly across build tags if needed.
var _ = pgx.ErrNoRows

func reviewReplanHostOnline(q *Request, hostID string) (bool, error) {
	online, err := unscoped(q, func() ([]publishingHostView, error) { return publishingOnlineHosts(q) })
	return slices.ContainsFunc(online, func(h publishingHostView) bool { return h.id == hostID }), err
}

func branchPrefix(branch string) string {
	at := strings.LastIndexByte(branch, '/')
	if at < 0 {
		return ""
	}
	return branch[:at]
}
