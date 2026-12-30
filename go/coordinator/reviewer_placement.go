package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

const (
	fleetReviewProject  = "fleet"
	reviewAuto          = "auto"
	reviewClaude        = "claude"
	reviewCodex         = "codex"
	claudeReviewProfile = "claude-reviewer"
	codexReviewProfile  = "codex-reviewer"
)

func fleetReviewPreset(project string, p preset, role, profile string) bool {
	return project != "" && p.ID == "review" && p.Role == "reviewer" &&
		p.Access == "read" && !p.Branch && role == "reviewer" && standardReviewChoice(profile) != ""
}

func reviewProfileID(choice string) string {
	switch choice {
	case reviewClaude:
		return claudeReviewProfile
	case reviewCodex:
		return codexReviewProfile
	}
	return ""
}

func standardReviewChoice(profile string) string {
	switch profile {
	case claudeReviewProfile:
		return reviewClaude
	case codexReviewProfile:
		return reviewCodex
	default:
		return ""
	}
}

// validateReviewerProfile is shared by settings writes and reviewer admission.
func validateReviewerProfile(profile rawObject) error {
	if profile == nil {
		return fail(400, "Reviewer profile is unavailable")
	}
	publishing, _ := jsonBool(profile["publishing"])
	if profile.text("id") == designProfileID || publishing {
		return fail(400, "Reviewer role requires a profile that does not design or publish")
	}
	if choice := standardReviewChoice(profile.text("id")); choice != "" && !approvedReviewProfile(profile, choice) {
		return fail(400, "The approved "+reviewLabel(choice)+" profile is unavailable")
	}
	return nil
}

func approvedReviewProfile(profile rawObject, choice string) bool {
	return profile.text("harness") == choice && profile.text("modelClass") == "" &&
		(choice == reviewClaude && profile.text("model") == "sonnet" ||
			choice == reviewCodex && profile.text("model") == "gpt-6.2-sol")
}

func reviewLabel(choice string) string {
	switch choice {
	case reviewClaude:
		return "Claude Sonnet"
	case reviewCodex:
		return "Codex GPT-6.2 Sol"
	default:
		return "a reviewer"
	}
}

func reviewProfile(q *Request, choice string) (rawObject, error) {
	profile, err := readTrustedProfile(q, reviewProfileID(choice))
	if err != nil {
		return nil, err
	}
	if err := validateReviewerProfile(profile); err != nil {
		return nil, err
	}
	return profile, nil
}

// reviewQuota keeps the scheduler's subscription thresholds and probe interval. A new window needs a new observation.
func reviewQuota(switchPct *float64, readings []Reading, now int64, interval time.Duration, model string) (string, *Reading, time.Time) {
	threshold := 100.0
	if switchPct != nil {
		threshold = *switchPct
	}
	cutoff := now - interval.Milliseconds()
	probe := time.UnixMilli(cutoff)
	var blocked, latest *Reading
	var expired, freshAt int64
	for i := range readings {
		r := &readings[i]
		if !r.appliesToModel(model) {
			continue
		}
		status := deref(r.Status)
		atLimit := status == "rejected" || (r.Pct != nil && *r.Pct >= threshold)
		if r.ResetsAt != nil && *r.ResetsAt <= float64(now) {
			if atLimit {
				expired = max(expired, int64(*r.ResetsAt))
			}
			continue
		}
		if r.State != "known" {
			continue
		}
		if atLimit && (r.ResetsAt != nil || r.At > cutoff) {
			latest = newerBlockingReading(latest, r)
			if blocked == nil || blocked.ResetsAt != nil && (r.ResetsAt == nil || *r.ResetsAt > *blocked.ResetsAt) {
				blocked = r
			}
		}
		// Claude can confirm that the provider admits work without reporting a utilization percentage.
		// Status alone cannot establish capacity below a custom switch point.
		if r.At > cutoff && (r.Pct != nil || threshold == 100 && (status == "allowed" || status == "allowed_warning")) {
			freshAt = max(freshAt, r.At)
		}
	}
	if blocked != nil {
		label := "Subscription quota reached"
		switch blocked.Period {
		case "weekly":
			label = "Weekly quota reached"
		case "5h":
			label = "Five-hour quota reached"
		}
		if blocked.Pct != nil {
			label += fmt.Sprintf(" (%g%%)", *blocked.Pct)
		}
		if blocked.ResetsAt == nil {
			return label + ". Reset time unknown.", latest, probe
		}
		label += ". Next reset " + time.UnixMilli(int64(*blocked.ResetsAt)).UTC().Format("2 Jan at 15:04 MST") + "."
		if blocked.At <= cutoff {
			return label, latest, probe
		}
		return label, latest, time.Time{}
	}
	if freshAt == 0 || expired >= freshAt {
		return "Quota availability unknown. Waiting for a fresh reading.", nil, time.UnixMilli(max(cutoff, expired))
	}
	return "", nil, time.Time{}
}

func pinnedPipelineReviewer(q *Request, native, requested string) (rawObject, error) {
	raw, err := q.db().PipelineExecutionPins(q.ctx(), native)
	if err != nil {
		return nil, err
	}
	var pins []contract.DefinitionRef
	if err := json.Unmarshal(raw, &pins); err != nil {
		return nil, err
	}
	for _, pin := range pins {
		if pin.Kind != contract.DefinitionKindAgent {
			continue
		}
		choice := standardReviewChoice(pin.Id)
		if choice == "" || requested != reviewAuto && choice != requested {
			return nil, fail(403, "Pipeline review profile is not approved")
		}
		profile, err := reviewProfile(q, choice)
		if err != nil {
			var he *HTTPError
			if asHTTP(err, &he) && he.Code < 500 {
				return nil, fail(403, he.Msg)
			}
			return nil, err
		}
		current, err := definitionRef(q, "agent", pin.Id, profile)
		if err != nil {
			return nil, err
		}
		if current.ContentSha != pin.ContentSha {
			return nil, fail(403, "Pipeline pinned reviewer profile changed")
		}
		return profile, nil
	}
	return nil, fail(403, "Pipeline reviewer placement is missing")
}

func preflightPipelineReviewer(q *Request, run *runRecord) error {
	review := slices.IndexFunc(run.Definition.Steps, func(step pipelineDefStep) bool {
		return fleetReviewStep(run, &step)
	})
	if review < 0 {
		return nil
	}
	e := dispatchExecution{DirectedBy: optStr(run.director()), ProjectSnapshot: run.ProjectSnapshot, Dispatch: &dispatchSpec{
		Reviewer: run.ReviewerChoice, ProjectID: run.ProjectID, Host: optStr(run.Overrides.host()),
		Access: ptr("read"), Branch: new(false),
	}}
	k, err := loadDispatchContext(q, context.Background())
	if err != nil {
		return err
	}
	candidates, err := q.app.reviewerCandidates(q, &e, k, run, review)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return failReviewerPreflight(q, run, "No compatible reviewer host and subscription")
	}
	first := candidates[0]
	if first.Skipped == "" {
		run.ReviewWait = ""
		return nil
	}
	if settingsRefuse(candidates) {
		return failReviewerPreflight(q, run, first.Skipped)
	}
	if err := refreshPlacementLimits(q, candidates, k); err != nil {
		return err
	}
	if run.ReviewWait == first.Skipped {
		return nil
	}
	run.ReviewWait = first.Skipped
	return run.put(q)
}

func failReviewerPreflight(q *Request, run *runRecord, reason string) error {
	if err := raiseReviewerProblem(q, run.project(), run.ID, firstString(run.DeliveryID, run.TaskID), reason); err != nil {
		return err
	}
	run.failure = jsonBytes(pipelineStepError{Code: "reviewer-setup", Message: reason})
	return run.finish(q, "failed", "reviewer-setup")
}

func raiseReviewerProblem(q *Request, project, runID, taskID, reason string) error {
	return problemRaise(q, "reviewer-placement", Problem{
		Cause: "reviewer-setup:" + project, ProjectID: project, RefreshText: true,
		Text: "Independent review is blocked in " + project + ". " + strings.TrimSuffix(reason, ".") + ". Check the reviewer profile, grants and subscription bindings.",
		Data: map[string]string{"executionId": runID, "taskId": taskID},
	})
}

func preflightReviewSession(q *Request, s *agentSession, attachments []string, callerID string) error {
	payload := struct {
		Attachments  []string `json:"attachments"`
		ReviewBundle bool     `json:"reviewBundle"`
	}{attachments, s.ReviewRecovery != nil}
	e := dispatchExecution{AgentConfig: s.AgentConfig, DirectedBy: optStr(s.DirectedBy), Dispatch: &dispatchSpec{
		Reviewer: s.ReviewChoice, ProjectID: optStr(s.ProjectID), Host: optStr(s.HostID), Account: optStr(s.Account),
		Access: optStr(s.Access), Branch: s.Branch, Payload: jsonBytes(payload),
	}}
	if s.ReviewHead != "" && s.ReviewRecovery == nil {
		e.Dispatch.reviewRepoPin = s.StartRepo
	}
	var k *dispatchContext
	// Dispatch can use projectless hosts and subscriptions held by another person. The ranking still applies the
	// session director's project, host and account authority to every route.
	cs, err := unscoped(q, func() ([]*candidate, error) {
		var err error
		k, err = loadDispatchContextWithQuota(q, q.ctx(), q.reviewQuota)
		if err != nil {
			return nil, err
		}
		return q.app.reviewerCandidates(q, &e, k, nil, -1)
	})
	if err != nil {
		return err
	}
	reason, err := reviewSessionRefusal(q, &e, callerID, k, cs)
	if err != nil {
		return err
	}
	if reason != "" {
		return fail(409, reason)
	}
	return nil
}

// reviewSessionRefusal preserves waits that can clear on an online route.
func reviewSessionRefusal(q *Request, e *dispatchExecution, callerID string, k *dispatchContext, cs []*candidate) (string, error) {
	now := nowMs()
	for _, c := range cs {
		if c.Skipped == "" {
			return "", nil
		}
	}
	routes := reviewRouteHosts(q.app, k, cs, now)
	if len(routes) == 0 && reviewWaitsOnShares(q.app, k, cs, now) {
		return "", nil // compatible routes exist; they start when a share returns, whatever their hosts' load
	}
	if len(routes) == 0 {
		label := reviewLabel(e.Dispatch.Reviewer)
		message := "No compatible online host and subscription for " + label + "."
		// A route that the project's own placement excludes, or a host without an environment for the project, was never an
		// option: name what ruled out one the project allows.
		i := slices.IndexFunc(cs, func(c *candidate) bool {
			return c.Skipped != "" && !strings.HasPrefix(c.Cause, "placement:only:") && c.Cause != missingProjectEnvironmentCause(c.Host)
		})
		if i < 0 {
			i = slices.IndexFunc(cs, func(c *candidate) bool { return c.Skipped != "" })
		}
		if i >= 0 {
			reason := strings.TrimPrefix(cs[i].Skipped, "Waiting for "+label+". ")
			message += " First ruled out, " + firstString(cs[i].Host, "no host") + ": " + strings.TrimSuffix(reason, ".") + "."
		}
		if e.Dispatch.Reviewer == reviewClaude {
			message += " Try codex-reviewer (reviewer: codex with the reviewer role)."
		}
		return message + pathRefusalReasons(cs), nil
	}
	if callerID == "" {
		return "", nil
	}
	caller, err := executionMaybe(q, callerID)
	if err != nil || caller == nil || caller.State != "running" {
		return "", err
	}
	blocked, err := unscoped(q, func() (bool, error) {
		return reviewSlotsBlocked(q, k, callerID, deref(caller.HostID), routes, now)
	})
	if err != nil || !blocked {
		return "", err
	}
	message := "Review callers occupy all slots on the eligible hosts."
	if deref(e.Dispatch.Host) != "" {
		message += " Omit hostId to let Fleet consider other hosts."
	}
	return message + " Retry once a calling turn releases a slot.", nil
}

// pathRefusalReasons: when a path the task names ruled a host out, the refusal carries every candidate's reason, so the
// caller sees the path and can change the brief; "" otherwise.
func pathRefusalReasons(cs []*candidate) string {
	var reasons []string
	named := false
	for _, c := range cs {
		named = named || strings.HasSuffix(c.Cause, ":path-missing")
		reason := c.Skipped
		if rest, ok := strings.CutPrefix(reason, "Waiting for "); ok { // the label reviewerCandidates adds
			_, reason, _ = strings.Cut(rest, ". ")
		}
		if reason = strings.TrimSuffix(reason, "."); !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	if !named {
		return ""
	}
	return " " + strings.Join(reasons, ". ") + "."
}

// reviewWaitsOnShares: a zero-share route on an online host can start once its share returns. An offline host is
// no compatible route, so the placement error applies.
func reviewWaitsOnShares(a *App, k *dispatchContext, cs []*candidate, now int64) bool {
	return slices.ContainsFunc(cs, func(c *candidate) bool { return c.zeroShare && k.hostOnline(a, c.Host, now) })
}

func reviewRouteHosts(a *App, k *dispatchContext, candidates []*candidate, now int64) []string {
	var hosts []string
	for _, c := range candidates {
		// A zero-share route waits on the share, so a freed slot cannot start it.
		if c.zeroShare {
			continue
		}
		if c.Skipped == "" || passingCause(c.Cause) && k.hostOnline(a, c.Host, now) {
			if !slices.Contains(hosts, c.Host) {
				hosts = append(hosts, c.Host)
			}
		}
	}
	return hosts
}

type reviewSlotCaller struct {
	host   string
	routes []string
}

// Follow pending reviews through saturated hosts. A host can eventually free a slot if fewer than its slot
// limit are held by callers that still need a review. Releasing those callers may free slots on other hosts.
func reviewSlotsBlocked(q *Request, k *dispatchContext, callerID, callerHost string, routes []string, now int64) (bool, error) {
	slots := func(host string) int64 { return hostConcurrencyLimit(k.hosts[host], k.loads[host], now) }
	open := func(host string) bool { return !slotsFull(k.running[host], slots(host), nil, nil) }
	if slices.ContainsFunc(routes, open) {
		return false, nil
	}
	callers := map[string]*reviewSlotCaller{callerID: {host: callerHost, routes: routes}}
	canFinish := map[string]bool{}
	visited := map[string]bool{}
	hosts := slices.Clone(routes)
	for i := 0; i < len(hosts); i++ {
		host := hosts[i]
		if visited[host] || open(host) {
			continue
		}
		visited[host] = true
		siblings, err := q.db().DispReviewSiblings(q.ctx(), host)
		if err != nil {
			return false, err
		}
		for _, sibling := range siblings {
			if sibling.CallerID == callerID || canFinish[sibling.CallerID] {
				continue
			}
			run, err := executionGetAs[dispatchExecution](q, sibling.ReviewID)
			if err != nil {
				return false, err
			}
			if !claimable(&run) || run.Dispatch == nil || run.Dispatch.Reviewer == "" {
				continue
			}
			cs, err := q.app.executionCandidates(q, &run, k)
			if err != nil {
				return false, err
			}
			otherRoutes := reviewRouteHosts(q.app, k, cs, now)
			if len(otherRoutes) == 0 && reviewWaitsOnShares(q.app, k, cs, now) {
				// It waits on a share, not a slot, so it never releases its caller's slot.
				if callers[sibling.CallerID] == nil {
					callers[sibling.CallerID] = &reviewSlotCaller{host: host}
				}
				continue
			}
			if len(otherRoutes) == 0 || slices.ContainsFunc(otherRoutes, open) {
				canFinish[sibling.CallerID] = true
				delete(callers, sibling.CallerID)
				continue
			}
			c := callers[sibling.CallerID]
			if c == nil {
				c = &reviewSlotCaller{host: host}
				callers[sibling.CallerID] = c
			}
			c.routes = append(c.routes, otherRoutes...)
			hosts = append(hosts, otherRoutes...)
		}
	}
	waiting := map[string]int64{}
	for _, c := range callers {
		waiting[c.host]++
	}
	canRelease := func(host string) bool { return open(host) || waiting[host] < slots(host) }
	for changed := true; changed; {
		changed = false
		for id, c := range callers {
			if slices.ContainsFunc(c.routes, canRelease) {
				delete(callers, id)
				waiting[c.host]--
				changed = true
			}
		}
	}
	return !slices.ContainsFunc(routes, canRelease), nil
}

func (a *App) executionCandidates(q *Request, e *dispatchExecution, k *dispatchContext) ([]*candidate, error) {
	if e.TaskID != nil && e.Dispatch != nil && e.Dispatch.Reviewer == "" && e.ExperimentID == nil {
		blockers, err := q.db().TaskEnvironmentBlockers(q.ctx(), e.TaskID)
		if err != nil {
			return nil, err
		}
		e.environmentBlockers = blockers
		t, err := taskLoad(q, *e.TaskID)
		if err != nil {
			return nil, err
		}
		if err := applyTaskPlacement(q, e, t.Placement); err != nil {
			return nil, err
		}
		e.postgreSQLFixture = deref(e.Dispatch.ProjectID) == "fleet" && taskNeedsPostgreSQLFixture(t, blockers)
		if gap, err := taskCapabilityGap(q, t); err != nil {
			return nil, err
		} else if gap != "" {
			c := &candidate{}
			skipCandidate(c, RefusalPlacementTaskCapability, "placement:task:"+t.ID+taskCapabilityCause, deref(t.Code)+": "+strings.TrimSuffix(gap, "."))
			return []*candidate{c}, nil
		}
		e.hostTools = taskHostTools(t)
	}
	if e.Dispatch == nil || e.Dispatch.Reviewer == "" {
		out, err := a.rankCandidates(q, e, k)
		if err != nil || e.BotContext == nil {
			return out, err
		}
		return preferOtherBotHost(q, e.BotContext.BotID, out, func(host string) ([]*candidate, error) {
			trial := *e
			trial.avoidBotHost = host
			return a.rankCandidates(q, &trial, k)
		})
	}
	var pipeline *runRecord
	index := -1
	if e.PipelineRunID != nil {
		var err error
		pipeline, err = getRun(q, *e.PipelineRunID)
		if err != nil {
			var he *HTTPError
			if !asHTTP(err, &he) || he.Code != 404 && he.Code != 409 {
				return nil, err
			}
			pipeline = nil
		}
		if pipeline != nil {
			index = pipelineStepIndex(pipeline, deref(e.PipelineStepID))
		}
		if index < 0 || !fleetReviewStep(pipeline, pipeline.def(index)) {
			c := &candidate{}
			skipCandidate(c, RefusalPlacementReviewAuthority, "placement:review:authority", "Pipeline review placement no longer applies")
			return []*candidate{c}, nil
		}
	}
	return a.reviewerCandidates(q, e, k, pipeline, index)
}

func (a *App) reviewerCandidates(q *Request, e *dispatchExecution, k *dispatchContext, pipeline *runRecord, index int) ([]*candidate, error) {
	if pipeline != nil {
		mapped := presetSettingsOf(projectSettingsOf(q, pipeline.project())).Roles["reviewer"]
		if mapped != "" && standardReviewChoice(mapped) == "" {
			profile, err := readTrustedProfile(q, mapped)
			if err == nil {
				err = validateReviewerProfile(profile)
			}
			if err != nil {
				var he *HTTPError
				if !asHTTP(err, &he) || he.Code >= 500 {
					return nil, err
				}
				c := &candidate{}
				skipCandidate(c, RefusalPlacementReviewProfile, "placement:review:profile", "Project reviewer role "+mapped+": "+he.Msg)
				return []*candidate{c}, nil
			}
		}
	}
	choice := e.Dispatch.Reviewer
	choices := []string{choice}
	if choice == reviewAuto {
		choices = []string{reviewClaude, reviewCodex}
	}
	var candidates []*candidate
	for _, reviewer := range choices {
		profile := rawObject(recOf(e.AgentConfig))
		if pipeline != nil || choice == reviewAuto {
			cfg, err := reviewProfile(q, reviewer)
			if err != nil {
				var he *HTTPError
				if !asHTTP(err, &he) || he.Code >= 500 {
					return nil, err
				}
				c := &candidate{Reviewer: reviewer}
				skipCandidate(c, RefusalPlacementReviewProfile, "placement:review:profile", "Reviewer profile unavailable")
				candidates = append(candidates, c)
				continue
			}
			profile = cfg
		}
		if pipeline != nil {
			if _, _, err := pipelineAuthorityForProfile(q, pipeline, index, "", "", "", profile); err != nil {
				var he *HTTPError
				if !asHTTP(err, &he) || he.Code >= 500 {
					return nil, err
				}
				c := &candidate{Reviewer: reviewer}
				skipCandidate(c, RefusalPlacementReviewAuthority, "placement:review:authority", reviewLabel(reviewer)+": "+he.Msg)
				candidates = append(candidates, c)
				continue
			}
		}
		raw := jsonBytes(profile)
		cfg, _ := profileOf(raw)
		trial, spec := *e, *e.Dispatch
		trial.Dispatch, trial.AgentConfig, trial.Model, trial.Effort = &spec, raw, cfg.Model, cfg.Effort
		spec.selectHarness(harnessOfProfile(raw))
		ranked, err := a.rankCandidates(q, &trial, k)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			c := &candidate{}
			skipCandidate(c, RefusalPlacementReviewBinding, "placement:review:binding", "No compatible host and subscription")
			ranked = []*candidate{c}
		}
		for _, item := range ranked {
			item.Reviewer, item.reviewProfile = reviewer, raw
			if item.Harness != "" {
				item.Reviewer = item.Harness
			}
		}
		candidates = append(candidates, ranked...)
	}
	writer, exactHead, err := reviewWriter(q, e, pipeline, index)
	if err != nil {
		return nil, err
	}
	preferred := reviewClaude
	if writer == reviewClaude {
		preferred = reviewCodex
	}
	if choice == reviewAuto && exactHead {
		preferred = reviewCodex
		installation, err := k.directorSettings(q, installationBalanceKey)
		if err != nil {
			return nil, err
		}
		director, err := k.directorSettings(q, deref(e.DirectedBy))
		if err != nil {
			return nil, err
		}
		now := nowMs()
		settings := effectiveBalanceSettings(installation, director, now)
		for _, item := range candidates {
			item.reviewPreference = modelPreference(settings, contract.ModelClassCandidate{
				Harness: contract.ProfileHarness(item.Reviewer), Model: item.Model,
			}, now)
		}
	}
	for _, item := range candidates {
		item.reviewWriter, item.reviewRank = writer, reviewPlacementRank(item, k)
	}
	sortReviewCandidates(candidates, preferred)
	if pipeline != nil && settingsRefuse(candidates) {
		return candidates, nil
	}
	for _, item := range candidates {
		if item.Skipped == "" {
			continue
		}
		label := "Waiting for " + reviewLabel(choice) + ". "
		if isBackpressureCause(item.Cause) {
			item.Skipped = label + "Eligible hosts are busy."
		} else if choice == reviewAuto && strings.HasSuffix(item.Cause, ":limit") {
			item.Skipped = label + reviewLabel(item.Reviewer) + ": " + item.Skipped
		} else {
			item.Skipped = label + item.Skipped
		}
	}
	return candidates, nil
}

func sortReviewCandidates(candidates []*candidate, preferred string) {
	slices.SortStableFunc(candidates, func(a, b *candidate) int {
		if a.Skipped == "" && b.Skipped == "" && a.reviewRank >= 0 && b.reviewRank >= 0 &&
			a.reviewPreference != b.reviewPreference {
			return a.reviewPreference - b.reviewPreference
		}
		if a.reviewRank != b.reviewRank {
			return a.reviewRank - b.reviewRank
		}
		if a.Skipped == "" && b.Skipped == "" && a.Reviewer != b.Reviewer {
			if a.Reviewer == preferred {
				return -1
			}
			if b.Reviewer == preferred {
				return 1
			}
		}
		return 0
	})
}

// reviewWriter reads the writer's bound harness and whether the session was started for an exact candidate.
func reviewWriter(q *Request, e *dispatchExecution, pipeline *runRecord, index int) (string, bool, error) {
	var ids []string
	exactHead := e.Dispatch.reviewRepoPin != ""
	if pipeline != nil {
		exactHead = pipeline.reviewHead() != ""
		for i := index - 1; i >= 0; i-- {
			if pipeline.def(i).Kind == "agent" {
				ids = append(ids, pipeline.Steps[i].ExecutionID)
				break
			}
		}
	} else if e.SessionID != "" {
		session, err := sessionByID(q, e.SessionID)
		if err != nil {
			return "", false, err
		}
		exactHead = session.ReviewHead != ""
		ids = append(ids, session.CreatedByExecutionID)
	}
	ids = append(ids, deref(e.ParentExecutionID))
	for _, id := range ids {
		if id == "" {
			continue
		}
		writer, err := executionMaybeAs[dispatchExecution](q, id)
		if err != nil {
			return "", false, err
		}
		// A class-backed writer has a kind only once its start bound one.
		if p, ok := profileOf(writer.agentConfig()); ok && p.ModelClass == "" {
			return harnessOfProfile(writer.agentConfig()), exactHead, nil
		}
	}
	return "", exactHead, nil
}

// reviewIndependence is the route decision's record of the review's agent kind against the writer's.
type reviewIndependence struct {
	WriterHarness string `json:"writerHarness"`
	SameHarness   bool   `json:"sameHarness"`
	Reason        string `json:"reason,omitempty"`
}

func describeReviewIndependence(cs []*candidate, winner *candidate) *reviewIndependence {
	if winner == nil || winner.Reviewer == "" || winner.reviewWriter == "" {
		return nil
	}
	review := &reviewIndependence{WriterHarness: winner.reviewWriter, SameHarness: winner.Reviewer == winner.reviewWriter}
	if !review.SameHarness {
		return review
	}
	review.Reason = "No other agent kind is permitted for this review."
	for _, c := range cs {
		if c.Reviewer == winner.Reviewer {
			continue
		}
		if c.Skipped == "" {
			switch {
			case winner.reviewRank == -1 && c.reviewRank != -1:
				review.Reason = "The requested account placed " + reviewLabel(winner.Reviewer) + " first."
			case winner.reviewPreference < c.reviewPreference:
				review.Reason = "The balance preferences placed " + reviewLabel(winner.Reviewer) + " first."
			case c.reviewRank > winner.reviewRank:
				review.Reason = reviewLabel(c.Reviewer) + ": ready only on a standby host; active hosts take work first."
			default:
				review.Reason = "Auto placed " + reviewLabel(winner.Reviewer) + " first."
			}
			break
		}
		// The skip already carries the "Waiting for <reviewer>. " label of the candidate list.
		reason := c.Skipped
		if rest, ok := strings.CutPrefix(reason, "Waiting for "); ok {
			_, reason, _ = strings.Cut(rest, ". ")
		}
		review.Reason = reviewLabel(c.Reviewer) + ": " + strings.TrimPrefix(reason, reviewLabel(c.Reviewer)+": ")
		break
	}
	return review
}

func (e *dispatchExecution) agentConfig() json.RawMessage {
	if e == nil {
		return nil
	}
	return e.AgentConfig
}

func autoCodexReviewNote(cs []*candidate) string {
	note := "Auto chose Codex GPT-6.2 Sol."
	for _, c := range cs {
		if c.Reviewer == reviewClaude && c.Skipped == "" {
			return note
		}
	}
	for _, c := range cs {
		if c.Reviewer == reviewClaude && strings.HasSuffix(c.Cause, ":limit") {
			return note + " " + strings.TrimPrefix(c.Skipped, "Waiting for a reviewer. ")
		}
	}
	return note
}

func reviewPlacementRank(c *candidate, k *dispatchContext) int {
	switch {
	case c.Skipped == "" && preferredAccount(c):
		return -1
	case c.Skipped == "" && !k.spare(c.Host):
		return 0
	case c.Skipped == "":
		return 1
	case c.Stop || strings.HasPrefix(c.Cause, "budget:"):
		return 2
	case isBackpressureCause(c.Cause):
		return 3
	case strings.HasSuffix(c.Cause, ":limit"):
		return 4
	case passingCause(c.Cause):
		return 5
	default:
		return 6
	}
}

// startCandidate freezes the selected profile and command in the same transaction and savepoint as the claim.
func (a *App) startCandidate(q *Request, e *dispatchExecution, selected *candidate) (dispatchStartCommand, error) {
	var none dispatchStartCommand
	if selected.Reviewer != "" {
		session, err := sessionByID(q, e.SessionID)
		if err != nil {
			return none, err
		}
		if !session.ReviewPending || session.ProjectID == "" || session.ProjectID != deref(e.projectID()) || session.Access != "read" ||
			session.Branch == nil || *session.Branch || session.NativeSessionID != "" || len(session.NativeSessions) != 0 ||
			session.ReviewChoice != e.Dispatch.Reviewer {
			return none, fail(409, "Review routing changed before placement")
		}
		profile, _ := profileOf(selected.reviewProfile)
		ref, err := definitionRef(q, "agent", profile.ID, jsonValue(selected.reviewProfile))
		if err != nil {
			return none, err
		}
		skills, err := profileSkills(selected.reviewProfile)
		if err != nil {
			return none, err
		}
		var payload rawObject
		_ = json.Unmarshal(e.Dispatch.Payload, &payload)
		if payload == nil {
			payload = rawObject{}
		}
		payload["skills"] = jsonBytes(skills)
		spec := *e.Dispatch
		spec.selectHarness(harnessOfProfile(selected.reviewProfile))
		spec.Reviewer, spec.Payload = "", jsonBytes(payload)
		e.Dispatch = &spec
		e.AgentConfig, e.Model, e.Effort = selected.reviewProfile, profile.Model, profile.Effort
		if e.rest == nil {
			e.rest = recordRest{}
		}
		var refs []contract.DefinitionRef
		_ = json.Unmarshal(e.rest["definitions"], &refs)
		refs = slices.DeleteFunc(refs, func(r contract.DefinitionRef) bool { return r.Kind == contract.DefinitionKindAgent })
		e.rest["definitions"], e.rest["profileSha256"] = jsonBytes(append([]contract.DefinitionRef{ref}, refs...)), jsonBytes(frameHash(jsonValue(selected.reviewProfile)))
		session.ReviewPending, session.AgentConfig = false, selected.reviewProfile
		if err := sessionPut(q, &session); err != nil {
			return none, err
		}
	}
	if err := bindModelCandidate(q, e, selected); err != nil {
		return none, err
	}
	e.BrowserRequired = ptr(selected.browserNeeded)
	return a.startCommand(q, e, selected.Host, selected.binding)
}

// reviewQuotaSnapshot holds quota links and latest limit readings loaded in a read transaction before
// session_start acquires GLOBAL, so preflightReviewSession does not hold GLOBAL during quota reads.
// Mutable eligibility (hosts, observations, running counts, accounts, candidate ranking and slot cycles)
// is still evaluated under GLOBAL; dispatch still loads fresh quota under its own lock.
type reviewQuotaSnapshot struct {
	aliases       map[string]string
	members       map[string]string
	readings      map[string][]Reading
	localReadings map[string][]Reading
}

func (a *App) readReviewQuota(q *Request, name string) *reviewQuotaSnapshot {
	var snap *reviewQuotaSnapshot
	pq := *q
	pq.tx, pq.accessTx, pq.reviewQuota = nil, nil, nil
	_ = a.store.Read(withDBPoolOperation(q.ctx(), name), &pq, func(sub *Request) error {
		if err := authorizeOp(sub, name); err != nil {
			return err
		}
		var phaseCtx context.Context
		var phase *obs.Span
		if obs.From(sub.ctx()) != nil {
			phaseCtx, phase = obs.Start(sub.ctx(), "session_start.preflight.quota-readings", obs.KindInternal)
		}
		s, err := unscoped(sub, func() (*reviewQuotaSnapshot, error) {
			var linksCtx context.Context
			var linkRead *obs.Span
			if phaseCtx != nil {
				linksCtx, linkRead = obs.Start(phaseCtx, "dispatch.context.quota-links", obs.KindInternal)
			}
			links, err := activeQuotaLinksWithTrace(sub, linksCtx)
			linkRead.End(err)
			if err != nil {
				return nil, err
			}
			readings, localReadings, err := latestReadingsWithTrace(withTx(sub), a, links, phaseCtx)
			if err != nil {
				return nil, err
			}
			return &reviewQuotaSnapshot{
				aliases:       links.aliases,
				members:       links.members,
				readings:      readings,
				localReadings: localReadings,
			}, nil
		})
		phase.End(err)
		if err != nil {
			return err
		}
		snap = s
		return nil
	})
	return snap
}
