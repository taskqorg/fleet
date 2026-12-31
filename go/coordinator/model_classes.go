package main

import (
	"encoding/json"
	"fmt"
	"slices"

	"fleet/contract"
)

// modelClassBinding retains the provenance of the fixed profile now stored on the session.
type modelClassBinding struct {
	Class   contract.DefinitionRef  `json:"class"`
	Profile contract.DefinitionRef  `json:"profile"`
	Routine *contract.DefinitionRef `json:"routine,omitempty"` // written by the removed routine tier; kept as stored
}

const (
	codingClass         = "coding"
	codingRecoveryClass = "coding-recovery"
	fleetOpsProfileID   = "fleet-ops"
)

// profileAllowsModelClass reports whether a pinned profile's model class can serve a session's bound class.
// Delivery recovery promotes a coding profile to coding-recovery while keeping the source profile reference.
func profileAllowsModelClass(profileClass, boundClass string) bool {
	return profileClass == boundClass || profileClass == codingClass && boundClass == codingRecoveryClass
}

// These models take no coding work, including in coding revisions pinned before they left the class.
func routineOnlyCodingModel(model string) bool {
	switch model {
	case "gemini-4-hydrogen-low", "gpt-6-luna", "claude-haiku-4-5-20251001":
		return true
	default:
		return false
	}
}

func readModelClass(q *Request, id string, revision int64) (contract.ModelClassDefinition, contract.DefinitionRef, error) {
	kind := contract.DefinitionKindModelClass
	rows, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: string(kind), id: id, revision: revision, live: revision == 0})
	ref := contract.DefinitionRef{Kind: kind, Id: id}
	if err != nil {
		return contract.ModelClassDefinition{}, ref, err
	}
	if len(rows) == 0 {
		return contract.ModelClassDefinition{}, ref, fail(404, "Unknown model class "+id)
	}
	head := rows[0]
	class, err := contract.ParseModelClass(head.Content)
	if err != nil {
		return class, ref, fail(400, "Invalid model class "+id+": "+err.Error())
	}
	ref.Revision, ref.ContentSha = head.Revision, head.ContentSha
	return class, ref, nil
}

func (k *dispatchContext) directorSettings(q *Request, email string) (contract.PersonSettings, error) {
	ps, ok := k.settings[email]
	if !ok {
		var err error
		if ps, err = personSettings(q, email); err != nil {
			return ps, err
		}
		if k.settings == nil {
			k.settings = map[string]contract.PersonSettings{}
		}
		k.settings[email] = ps
	}
	if email == installationBalanceKey {
		return k.effectiveShares(q, ps, nowMs())
	}
	return ps, nil
}

func pinnedModelClass(q *Request, ref contract.DefinitionRef) (contract.ModelClassDefinition, error) {
	class, actual, err := readModelClass(q, ref.Id, ref.Revision)
	if err == nil && actual.ContentSha != ref.ContentSha {
		err = fail(409, "Model class revision differs from the queued definition")
	}
	return class, err
}

func modelClassRefOf(refs []contract.DefinitionRef, id string) *contract.DefinitionRef {
	for _, ref := range refs {
		if ref.Kind == contract.DefinitionKindModelClass && ref.Id == id {
			return &ref
		}
	}
	return nil
}

// rankCandidates resolves classes only for starts without a bound pair. Fixed and already-bound starts reuse the
// established ranking, including native account and host preference for continuations.
func (a *App) rankCandidates(q *Request, e *dispatchExecution, k *dispatchContext) ([]*candidate, error) {
	p, _ := profileOf(e.AgentConfig)
	if p.ModelClass == "" || e.Dispatch == nil {
		out, err := a.rankFixedCandidates(q, e, k)
		if err != nil || e.Dispatch == nil {
			return out, err
		}
		installation, err := k.directorSettings(q, installationBalanceKey)
		if err != nil {
			return nil, err
		}
		marked, err := sessionMarkedStart(q, e)
		if err != nil {
			return nil, err
		}
		excludeZeroShare(e, installation, marked, out)
		return a.continuationFallbackCandidates(q, e, k, out, installation)
	}
	cfg, err := contract.ParseProfile(e.AgentConfig)
	if err != nil {
		return []*candidate{{Skipped: err.Error(), Cause: "placement:model-class:" + p.ModelClass}}, nil
	}
	var refs []contract.DefinitionRef
	_ = json.Unmarshal(e.rest["definitions"], &refs)
	ref := modelClassRefOf(refs, p.ModelClass)
	if ref == nil {
		return []*candidate{{Skipped: "Model class revision is missing", Cause: "placement:model-class:" + p.ModelClass}}, nil
	}
	class, err := pinnedModelClass(q, *ref)
	if err != nil {
		var he *HTTPError
		if asHTTP(err, &he) && he.Code < 500 {
			return []*candidate{{Skipped: he.Msg, Cause: "placement:model-class:" + p.ModelClass}}, nil
		}
		return nil, err
	}
	ps, err := k.directorSettings(q, deref(e.DirectedBy))
	if err != nil {
		return nil, err
	}
	installation, err := k.directorSettings(q, installationBalanceKey)
	if err != nil {
		return nil, err
	}
	var parentHarness string
	// stopped writer as evidence, so it places on any harness of its model class.
	if e.ParentExecutionID != nil {
		parent, err := executionGetAs[dispatchExecution](q, *e.ParentExecutionID)
		if err != nil {
			return nil, err
		}
		parentHarness = harnessOfProfile(parent.AgentConfig)
	}
	now := nowMs()
	ps = effectiveBalanceSettings(installation, ps, now)
	out, err := a.rankModelTier(q, e, k, cfg, ref, class, ps, now, parentHarness)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		if p := e.taskPlacement; p != nil {
			return taskPlacementWait(p, fmt.Sprintf("The %q profile and its %q model class have no eligible matching candidate. Change the profile or edit the held task.", cfg.Id, class.Id)), nil
		}
		return []*candidate{{Skipped: "No model belongs to the selected tier", Cause: "placement:model-class:" + class.Id}}, nil
	}
	marked, err := sessionMarkedStart(q, e)
	if err != nil {
		return nil, err
	}
	// Shares end at the moment of use: read them again after ranking, which can cross the end time.
	if installation, err = k.directorSettings(q, installationBalanceKey); err != nil {
		return nil, err
	}
	if shouldDrawBalance(e, installation, marked) {
		return k.drawByShares(e.SessionID, installation, out), nil
	}
	return out, nil
}

// drawByShares orders the routes by the installation's shares; without shares their order stays.
func (k *dispatchContext) drawByShares(id string, installation contract.PersonSettings, cs []*candidate) []*candidate {
	if installation.Weights == nil || !validBalanceWeights(*installation.Weights) {
		return cs
	}
	cs = orderBalanceDraw(id, *installation.Weights, cs)
	if k.shares != nil && k.shares.live && slices.Contains(*installation.Weights, 0) {
		for _, c := range cs {
			c.sharesUntil = k.shares.Until // the claim rechecks it
		}
	}
	return cs
}

func orderedTaskModels(tier contract.ModelClassDefinition, p *contract.TaskPlacement, settings contract.PersonSettings, now int64) []contract.ModelClassCandidate {
	if p != nil && (p.Harness != nil || p.Model != nil) {
		tier.Candidates = slices.DeleteFunc(slices.Clone(tier.Candidates), func(c contract.ModelClassCandidate) bool {
			return !taskModelMatches(p, string(c.Harness), c.Model)
		})
	}
	return orderedModelCandidates(tier, settings, now)
}

func (a *App) rankModelTier(q *Request, e *dispatchExecution, k *dispatchContext, cfg contract.Profile, ref *contract.DefinitionRef, tier contract.ModelClassDefinition, settings contract.PersonSettings, now int64, parentHarness string) ([]*candidate, error) {
	var out []*candidate
	effort := e.Dispatch.EffortOverride
	for _, model := range orderedTaskModels(tier, e.taskPlacement, settings, now) {
		if effort != "" {
			if model.Harness != contract.ProfileHarnessCodex {
				continue
			}
			model.Effort = &effort
		}
		harness := string(model.Harness)
		cause := "placement:model-class:" + tier.Id + ":" + harness
		if parentHarness != "" && harness != parentHarness {
			out = append(out, &candidate{Harness: harness, Model: model.Model, Effort: model.Effort,
				Skipped: "Child profile requires the parent harness " + parentHarness, Cause: cause})
			continue
		}
		resolved, err := cfg.ProfileForCandidate(model)
		if err != nil {
			out = append(out, &candidate{Harness: harness, Model: model.Model, Effort: model.Effort, Skipped: err.Error(), Cause: cause})
			continue
		}
		profile := json.RawMessage(jsonBytes(resolved))
		trial, spec := *e, *e.Dispatch
		spec.selectHarness(harness)
		trial.Dispatch, trial.AgentConfig, trial.Model, trial.requireProbedModels = &spec, profile, model.Model, tier.Id == codingClass
		ranked, err := a.rankFixedCandidates(q, &trial, k)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			ranked = []*candidate{{Harness: harness, Model: model.Model, Skipped: "No compatible host and subscription", Cause: cause, noRoute: true}}
		}
		for _, c := range ranked {
			c.Effort, c.modelClassRef, c.modelProfile = model.Effort, ref, profile
		}
		out = append(out, ranked...)
	}
	// Spare hosts are last for new starts and forced moves. A home retains its model's position.
	spare := func(c *candidate) bool { return !c.isHome && k.spare(c.Host) }
	slices.SortStableFunc(out, func(a, b *candidate) int {
		switch {
		case preferredAccount(a) && !preferredAccount(b):
			return -1
		case !preferredAccount(a) && preferredAccount(b):
			return 1
		case spare(a) == spare(b):
			return 0
		case spare(a):
			return 1
		default:
			return -1
		}
	})
	ownBeforeLoans(out)
	return out, nil
}

// durableHarnessRefusal reports whether a candidate's refusal is a durable incompatibility for its harness
// (not a transient busy, budget, or fresh startup measurement wait). A pause counts once it lasts (harnessOut), a
// used-up quota when its reset is known and further away than continuationHostWait.
func durableHarnessRefusal(c *candidate, k *dispatchContext, p *contract.TaskPlacement, now int64) bool {
	if c == nil || c.Skipped == "" || c.Stop {
		return false
	}
	code, _ := ClassifyCauseString(c.Cause)
	switch code {
	case RefusalTaskPlacement:
		return p != nil && (p.Harness != nil || p.Model != nil)
	case RefusalPlacementOnlyHost, RefusalPlacementOnlySubscription, RefusalHostRequiredPlatform, RefusalHostDesignPlatform,
		RefusalHostPathMissing, RefusalHostTrust, RefusalHostHolder, RefusalSubscriptionNotTaken, RefusalSubscriptionModel,
		RefusalSubscriptionHarness, RefusalPlacementHarness, RefusalHostSubscriptionHarness, RefusalDirectorSubscription,
		RefusalPlacementHomeLogin, RefusalHostRemoved, RefusalPlacementRequestedSubscription, RefusalHostRequested,
		RefusalHostAvoided,
		RefusalHostAntigravitySandboxWrite, RefusalHostWorktreeReadOnly, RefusalHostRoots, RefusalHostReviewCheckout,
		RefusalHostCapabilityVersion, RefusalHostWorkspaceVersion, RefusalHostStartAccess, RefusalHostTool,
		RefusalSubscriptionNotReady, RefusalSubscriptionRefused, RefusalReadinessSignInExpired:
		return true
	case RefusalSubscriptionPaused:
		return true
	case RefusalSubscriptionLimit:
		return c.quotaResetAt-now > continuationHostWait
	case RefusalHostAntigravitySandboxMeasuring:
		if k == nil || c.Host == "" {
			return false
		}
		if k.sandboxProbeUnknown[c.Host] {
			return true
		}
		since := k.sandboxProbeSince[c.Host]
		return since > 0 && now-since >= continuationHostWait
	default:
		return false
	}
}

// harnessOut: no route of the run's bound harness can take it, and whether only the length of a subscription's pause is
// open. Dispatch then keeps the start of that wait (PauseWaitSince), and leaves reports it over: a short pause costs no
// conversation its native history. Pinned and special runs never leave.
func harnessOut(e *dispatchExecution, k *dispatchContext, cs []*candidate, now int64) (leaves, pauseWait bool) {
	if len(cs) == 0 || e.SessionID == "" || e.Dispatch == nil || e.Dispatch.Reviewer != "" ||
		e.PipelineRunID != nil || deref(e.ExperimentID) != "" || e.BotContext != nil ||
		deref(e.Dispatch.WorkingDirectory) != "" || deref(e.Dispatch.WorkspaceKey) != "" {
		return false, false
	}
	for _, c := range cs {
		if c.continuationSwitch {
			continue // a route of another harness
		}
		if !durableHarnessRefusal(c, k, e.taskPlacement, now) {
			return false, false
		}
		code, _ := ClassifyCauseString(c.Cause)
		pauseWait = pauseWait || code == RefusalSubscriptionPaused
	}
	return !pauseWait || e.PauseWaitSince != nil && now-*e.PauseWaitSince >= continuationHostWait, pauseWait
}

// switchRoutes orders the routes of the other harnesses for a conversation that leaves its own: by the shares, as a new
// start with the refused routes of its harness beside them, then its old host first.
func (k *dispatchContext) switchRoutes(id, host string, installation contract.PersonSettings, out, alt []*candidate) []*candidate {
	for _, c := range alt {
		c.continuationSwitch = true
	}
	alt = slices.DeleteFunc(k.drawByShares(id, installation, slices.Concat(out, alt)), func(c *candidate) bool { return !c.continuationSwitch })
	oldHostFirst(alt, host)
	return alt
}

// oldHostFirst: of the free routes of the model whose turn it is, the one on the conversation's last host goes first,
// because uncommitted work lives there. A preference only: without such a route the order stays.
func oldHostFirst(cs []*candidate, host string) {
	first := slices.IndexFunc(cs, func(c *candidate) bool { return c.Skipped == "" })
	if first < 0 {
		return
	}
	old := slices.IndexFunc(cs, func(c *candidate) bool {
		return c.Skipped == "" && c.Host == host && c.Harness == cs[first].Harness && c.Model == cs[first].Model
	})
	if old > first {
		c := cs[old]
		copy(cs[first+1:old+1], cs[first:old])
		cs[first] = c
	}
}

// continuationFallbackCandidates evaluates alternate harnesses of the session's pinned model class when a
// class-backed continuation cannot start on its bound harness because every route for that harness is durably
// incompatible and its home is not holding. Pinned profiles, native forks, bots, reviewers, pipeline steps,
// Lab trials, explicit workspace/directory bindings, and transiently busy or budget waits stay put.
func (a *App) continuationFallbackCandidates(q *Request, e *dispatchExecution, k *dispatchContext, out []*candidate, installation contract.PersonSettings) ([]*candidate, error) {
	now := nowMs()
	best, _, held := dispatchChoice(out)
	if leaves, _ := harnessOut(e, k, out, now); !leaves || best != nil || held != nil || stopped(out) {
		return out, nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil || s.ModelBinding == nil || s.ModelBinding.Class.Id == "" ||
		deref(s.Role) == "reviewer" || deref(s.BotID) != "" || s.ForkNativeSessionID != "" {
		return out, err
	}
	boundProfile, _ := profileOf(e.AgentConfig)
	if boundProfile.ID == "" || s.ModelBinding.Profile.Id != boundProfile.ID {
		return out, nil
	}
	profileRows, err := definitionsOf(q.ctx(), q.db(), definitionFilter{
		kind: string(contract.DefinitionKindAgent), id: s.ModelBinding.Profile.Id, revision: s.ModelBinding.Profile.Revision,
	})
	if err != nil || len(profileRows) == 0 || profileRows[0].ContentSha != s.ModelBinding.Profile.ContentSha {
		return out, err
	}
	cfg, err := contract.ParseProfile(profileRows[0].Content)
	if err != nil || cfg.ModelClass == nil || !profileAllowsModelClass(*cfg.ModelClass, s.ModelBinding.Class.Id) {
		return out, nil
	}
	class, err := pinnedModelClass(q, s.ModelBinding.Class)
	if err != nil {
		var he *HTTPError
		if asHTTP(err, &he) && he.Code < 500 {
			return out, nil
		}
		return nil, err
	}
	currentHarness := harnessOfProfile(e.AgentConfig)
	altClass := contract.ModelClassDefinition{Id: class.Id}
	for _, m := range class.Candidates {
		if string(m.Harness) != currentHarness || e.taskPlacement != nil && !taskModelMatches(e.taskPlacement, currentHarness, e.Model) {
			altClass.Candidates = append(altClass.Candidates, m)
		}
	}
	if len(altClass.Candidates) == 0 {
		return out, nil
	}
	ps, err := k.directorSettings(q, deref(e.DirectedBy))
	if err != nil {
		return nil, err
	}
	ps = effectiveBalanceSettings(installation, ps, now)
	classRef := s.ModelBinding.Class
	alt, err := a.rankModelTier(q, e, k, cfg, &classRef, altClass, ps, now, "")
	if err != nil {
		return nil, err
	}
	if len(alt) == 0 {
		return out, nil
	}
	// Shares end at the moment of use, as for a new start: read them again after ranking.
	if installation, err = k.directorSettings(q, installationBalanceKey); err != nil {
		return nil, err
	}
	alt = k.switchRoutes(e.SessionID, deref(e.Dispatch.Last), installation, out, alt)
	if to := slices.IndexFunc(alt, func(c *candidate) bool { return c.Skipped == "" }); to >= 0 {
		if fromHost := deref(e.Dispatch.Last); fromHost != "" {
			move := &placementMove{
				Host:    fromHost,
				Account: e.Dispatch.LastAccount,
				Cause:   out[0].Cause,
				Reason:  out[0].Skipped,
			}
			if readOnly := deref(e.Dispatch.Access) == "read" && e.Dispatch.Branch != nil && !*e.Dispatch.Branch; alt[to].Host != fromHost && !readOnly {
				move.Note = "Uncommitted or unpushed work may remain on " + fromHost + " in the session worktree. It is not carried over."
			}
			alt[to].move = move
		}
	}
	return append(out, alt...), nil
}

// bindModelCandidate commits the model class and materialized fixed profile with the claimed start.
func bindModelCandidate(q *Request, e *dispatchExecution, c *candidate) error {
	if c.modelClassRef == nil {
		return nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	sessionProfile, _ := profileOf(s.AgentConfig)
	runProfile, _ := profileOf(e.AgentConfig)
	freshOpsWake := e.FreshContext && runProfile.ID == fleetOpsProfileID && sessionProfile.ID == runProfile.ID
	continuationSwitch := c.continuationSwitch && s.ModelBinding != nil &&
		s.ModelBinding.Class.Id == c.modelClassRef.Id &&
		s.ModelBinding.Profile.Id == sessionProfile.ID &&
		sessionProfile.ID == runProfile.ID
	if !freshOpsWake && !continuationSwitch && (sessionProfile.ModelClass != c.modelClassRef.Id || s.ModelBinding != nil) {
		return fail(409, "Session model binding changed before placement")
	}
	prevHarness := harnessOfProfile(s.AgentConfig)
	prevHost := ""
	if e.Dispatch != nil {
		prevHost = deref(e.Dispatch.Last)
	}
	if (freshOpsWake || continuationSwitch) && prevHarness != c.Harness {
		// A native thread belongs to its harness. NativeSessions still indexes the older threads.
		s.NativeSessionID = nil
		if continuationSwitch {
			e.switchedFromHost = prevHost
			e.switchedFromHarness = prevHarness
		}
	}
	spec := *e.Dispatch
	spec.selectHarness(c.Harness)
	spec.EffortOverride = ""
	e.Dispatch, e.Model, e.Effort = &spec, c.Model, jsonBytes(c.Effort)
	var refs []contract.DefinitionRef
	if len(e.rest["definitions"]) > 0 {
		if err := json.Unmarshal(e.rest["definitions"], &refs); err != nil {
			return err
		}
	}
	index := slices.IndexFunc(refs, func(r contract.DefinitionRef) bool {
		return r.Kind == contract.DefinitionKindAgent && r.Id == runProfile.ID
	})
	var profileRef contract.DefinitionRef
	switch {
	case index >= 0:
		profileRef = refs[index]
	case continuationSwitch && s.ModelBinding != nil:
		profileRef = s.ModelBinding.Profile
	default:
		return fail(409, "Source profile revision is missing")
	}
	s.ModelBinding = &modelClassBinding{Class: *c.modelClassRef, Profile: profileRef}
	s.AgentConfig, e.AgentConfig = c.modelProfile, c.modelProfile
	if e.rest == nil {
		e.rest = recordRest{}
	}
	e.rest["profileSha256"] = jsonBytes(frameHash(jsonValue(e.AgentConfig)))
	if _, ok := e.rest["harness"]; ok {
		e.rest["harness"] = jsonBytes(c.Harness)
	}
	return dispatchSessionPut(q, &s)
}

// lendingAllowed: only task work placed by the installation's shares may borrow a subscription. Taskless runs,
// fixed profiles, pins, reviewers, pipeline and Lab runs, continuations, children and handoffs keep their placement.
// A start already bound to a model class stays eligible, so the replacement of an unhanded loan keeps its route.
func (a *App) lendingAllowed(q *Request, e *dispatchExecution, k *dispatchContext, pinned bool) (bool, *modelClassBinding, error) {
	if pinned || e.Dispatch == nil || e.SessionID == "" || e.PipelineRunID != nil || deref(e.ExperimentID) != "" {
		return false, nil, nil
	}
	installation, err := k.directorSettings(q, installationBalanceKey)
	if err != nil {
		return false, nil, err
	}
	marked, err := sessionMarkedStart(q, e)
	if err != nil || !shouldDrawBalance(e, installation, marked) {
		return false, nil, err
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil || s.TaskID == "" {
		return false, nil, err
	}
	p, _ := profileOf(e.AgentConfig)
	return p.ModelClass != "" || s.ModelBinding != nil, s.ModelBinding, nil
}
