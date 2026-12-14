package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

// modelClassBinding retains the provenance of the fixed profile now stored on the session.
type modelClassBinding struct {
	Class   contract.DefinitionRef  `json:"class"`
	Profile contract.DefinitionRef  `json:"profile"`
	Routine *contract.DefinitionRef `json:"routine,omitempty"`
}

const (
	codingClass        = "coding"
	codingRoutineClass = "coding-routine"
)

// These models are routine-only, including in coding revisions pinned before the tier split.
func routineOnlyCodingModel(model string) bool {
	switch model {
	case "gemini-4-hydrogen-low", "gpt-6-luna", "claude-haiku-4-5-20251001":
		return true
	default:
		return false
	}
}

func routineTaskTitle(title string) bool {
	scope, outcome, ok := strings.Cut(title, ":")
	if !ok || strings.TrimSpace(outcome) == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "routine rebase", "docs only", "docs-only", "docs", "simple ci fix", "initial triage":
		return true
	}
	return false
}

func taskRoutineClass(q *Request, id string) (*contract.DefinitionRef, error) {
	task, err := q.db().TaskGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !routineTaskTitle(task.Title) {
		return nil, err
	}
	_, ref, err := readModelClass(q, codingRoutineClass, 0)
	if err != nil {
		var he *HTTPError
		if asHTTP(err, &he) && he.Code == 404 {
			return nil, nil
		}
		return nil, err
	}
	return &ref, nil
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
		return out, nil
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
	tiers := []contract.ModelClassDefinition{class}
	if routineRef := modelClassRefOf(refs, codingRoutineClass); err == nil && p.ModelClass == codingClass && routineRef != nil {
		var routine contract.ModelClassDefinition
		routine, err = pinnedModelClass(q, *routineRef)
		tiers = []contract.ModelClassDefinition{routine, class}
	}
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
	var out []*candidate
	var parentHarness string
	// A delegated child runs on its parent's harness. A review replan only reads the
	// stopped writer as evidence, so it places on any harness of its model class.
	if e.ParentExecutionID != nil && !e.ReviewReplan {
		parent, err := executionGetAs[dispatchExecution](q, *e.ParentExecutionID)
		if err != nil {
			return nil, err
		}
		parentHarness = harnessOfProfile(parent.AgentConfig)
	}
	// Routine starts try their title-selected tier first, then fall back to standard coding.
	// Keep each tier intact through both model and resource preference sorting.
	now := nowMs()
	ps = effectiveBalanceSettings(installation, ps, now)
	for _, tier := range tiers {
		ranked, err := a.rankModelTier(q, e, k, cfg, ref, tier, ps, now, parentHarness)
		if err != nil {
			return nil, err
		}
		out = append(out, ranked...)
	}
	ownBeforeLoans(out) // across tiers: a routine-tier loan never beats an own route of the kind
	if len(out) == 0 {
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
		out = orderBalanceDraw(e.SessionID, *installation.Weights, out)
		if k.shares != nil && k.shares.live && slices.Contains(*installation.Weights, 0) {
			for _, c := range out {
				c.sharesUntil = k.shares.Until // the claim rechecks it
			}
		}
		return out, nil
	}
	return out, nil
}

func (a *App) rankModelTier(q *Request, e *dispatchExecution, k *dispatchContext, cfg contract.Profile, ref *contract.DefinitionRef, tier contract.ModelClassDefinition, settings contract.PersonSettings, now int64, parentHarness string) ([]*candidate, error) {
	var out []*candidate
	for _, model := range orderedModelCandidates(tier, settings, now) {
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
		trial, spec := *e, *e.Dispatch
		spec.selectHarness(harness)
		trial.Dispatch, trial.Model, trial.requireProbedModels = &spec, model.Model, tier.Id == codingClass
		ranked, err := a.rankFixedCandidates(q, &trial, k)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			ranked = []*candidate{{Harness: harness, Model: model.Model, Skipped: "No compatible host and subscription", Cause: cause, noRoute: true}}
		}
		profile := json.RawMessage(jsonBytes(resolved))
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

// bindModelCandidate commits the model class and materialized fixed profile with the claimed start.
func bindModelCandidate(q *Request, e *dispatchExecution, c *candidate) error {
	if c.modelClassRef == nil {
		return nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if p, _ := profileOf(s.AgentConfig); p.ModelClass != c.modelClassRef.Id || s.ModelBinding != nil {
		return fail(409, "Session model binding changed before placement")
	}
	spec := *e.Dispatch
	spec.selectHarness(c.Harness)
	e.Dispatch, e.Model, e.Effort = &spec, c.Model, jsonBytes(c.Effort)
	var refs []contract.DefinitionRef
	if err := json.Unmarshal(e.rest["definitions"], &refs); err != nil {
		return err
	}
	p, _ := profileOf(e.AgentConfig)
	index := slices.IndexFunc(refs, func(r contract.DefinitionRef) bool {
		return r.Kind == contract.DefinitionKindAgent && r.Id == p.ID
	})
	if index < 0 {
		return fail(409, "Source profile revision is missing")
	}
	s.ModelBinding = &modelClassBinding{Class: *c.modelClassRef, Profile: refs[index]}
	if p.ModelClass == codingClass {
		s.ModelBinding.Routine = modelClassRefOf(refs, codingRoutineClass)
	}
	s.AgentConfig, e.AgentConfig = c.modelProfile, c.modelProfile
	e.rest["profileSha256"] = jsonBytes(frameHash(jsonValue(e.AgentConfig)))
	return dispatchSessionPut(q, &s)
}

// lendingAllowed: only task work placed by the installation's shares may borrow a subscription. Taskless runs,
// fixed profiles, pins, reviewers, pipeline and Lab runs, continuations, children and handoffs keep their placement.
// A start already bound to a model class stays eligible, so the replacement of an unhanded loan keeps its route.
func (a *App) lendingAllowed(q *Request, e *dispatchExecution, k *dispatchContext, pinned bool) (bool, *modelClassBinding, error) {
	if pinned || e.Dispatch == nil || e.SessionID == "" || e.PipelineRunID != nil || deref(e.ExperimentID) != "" || e.ReviewReplan {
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
