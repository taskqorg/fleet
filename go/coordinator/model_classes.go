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

const codingRoutineClass = "coding-routine"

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
	if ps, ok := k.settings[email]; ok {
		return ps, nil
	}
	ps, err := personSettings(q, email)
	if err == nil {
		if k.settings == nil {
			k.settings = map[string]contract.PersonSettings{}
		}
		k.settings[email] = ps
	}
	return ps, err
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
		return a.rankFixedCandidates(q, e, k)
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
	if routineRef := modelClassRefOf(refs, codingRoutineClass); err == nil && p.ModelClass == "coding" && routineRef != nil {
		var routine contract.ModelClassDefinition
		routine, err = pinnedModelClass(q, *routineRef)
		class.Candidates = append(routine.Candidates, class.Candidates...)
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
	var out []*candidate
	var parentHarness string
	if e.ParentExecutionID != nil {
		parent, err := executionGetAs[dispatchExecution](q, *e.ParentExecutionID)
		if err != nil {
			return nil, err
		}
		parentHarness = harnessOfProfile(parent.AgentConfig)
	}
	for _, model := range orderedModelCandidates(class, ps, nowMs()) {
		harness := string(model.Harness)
		cause := "placement:model-class:" + class.Id + ":" + harness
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
		trial.Dispatch, trial.Model = &spec, model.Model
		ranked, err := a.rankFixedCandidates(q, &trial, k)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			ranked = []*candidate{{Harness: harness, Model: model.Model, Skipped: "No compatible host and subscription", Cause: cause}}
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
	if p.ModelClass == "coding" {
		s.ModelBinding.Routine = modelClassRefOf(refs, codingRoutineClass)
	}
	s.AgentConfig, e.AgentConfig = c.modelProfile, c.modelProfile
	e.rest["profileSha256"] = jsonBytes(frameHash(jsonValue(e.AgentConfig)))
	return dispatchSessionPut(q, &s)
}
