package main

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func methodDigest(m labMethod) string {
	return labConfigDigestOf(strings.TrimSuffix(m.Pipeline, ".json"), m.overridesValue())
}

// Identity links evidence; only the actual digest in this project qualifies its cohort.
func evidenceVariant(exp *labExperiment, method labMethod) *labVariant {
	actual := methodDigest(method)
	identity := method.ConfigRef
	if identity == "" {
		identity = actual
	}
	for i, v := range exp.Variants {
		if v.ConfigRef != actual {
			continue
		}
		if link := v.CatalogueConfigRef; link != "" && link != identity {
			continue
		}
		return &exp.Variants[i]
	}
	return nil
}

// evidenceExperiment: an experiment row as evidence reads it, with the record the Lab helpers read (its JSON columns
// decoded).
type evidenceExperiment struct {
	db.CatalogueExperimentsRow
	lab *labExperiment
}

func evidenceExperiments(rows []db.CatalogueExperimentsRow) ([]evidenceExperiment, error) {
	out := []evidenceExperiment{}
	for _, r := range rows {
		e, err := expOf(db.Experiment{ID: r.ID, State: r.State, StopReason: r.StopReason, CreatedAt: r.CreatedAt, PipelineID: r.PipelineID, PrimaryEvaluator: r.PrimaryEvaluator,
			Examples: r.Examples, Variants: r.Variants, Repeats: r.Repeats})
		if err != nil {
			return nil, err
		}
		out = append(out, evidenceExperiment{r, e})
	}
	return out, nil
}

// catalogueEvidence: what every method's assessment of one project's catalogue reads, read once per catalogue: the
// project's experiments and, when a method has no terminal experiment, the 30-day usage of every pipeline (one lineage
// read, not one per method: FLT-41).
type catalogueEvidence struct {
	project   string
	pipelines []string // the pipelines of the catalogue's methods
	exps      []evidenceExperiment
	usage     map[string]contract.Window // nil until a method needs it
	reads     map[string]*experimentRead
}

// experimentRead: an experiment's trials with their current scores and costs, read once per catalogue.
type experimentRead struct {
	trials []*labRun
	scores []labScore
	costs  map[string][]contract.CostFigure // by trial
}

func (ev *catalogueEvidence) read(q *Request, id string) (*experimentRead, error) {
	if r, ok := ev.reads[id]; ok {
		return r, nil
	}
	runs, err := expRuns(q, id)
	if err != nil {
		return nil, err
	}
	r := &experimentRead{trials: expTrials(runs), costs: map[string][]contract.CostFigure{}}
	if r.scores, err = scoresCurrent(q, id); err != nil {
		return nil, err
	}
	resources, err := trialResources(q, r.trials)
	if err != nil {
		return nil, err
	}
	for _, t := range r.trials {
		r.costs[t.ID] = resources["trial\x00"+t.ID].Cost
	}
	ev.reads[id] = r
	return r, nil
}

func newCatalogueEvidence(q *Request, project string) (*catalogueEvidence, error) {
	rows, err := q.db().CatalogueExperiments(q.ctx(), project)
	if err != nil {
		return nil, err
	}
	exps, err := evidenceExperiments(rows)
	if err != nil {
		return nil, err
	}
	return &catalogueEvidence{project: project, exps: exps, reads: map[string]*experimentRead{}}, nil
}

func (ev *catalogueEvidence) pipelineUsage(q *Request) (map[string]contract.Window, error) {
	if ev.usage == nil {
		totals, _, err := usageWindows(q, "pipeline", "", ev.pipelines, 30)
		if err != nil {
			return nil, err
		}
		ev.usage = totals
	}
	return ev.usage, nil
}

func methodAssessment(q *Request, ev *catalogueEvidence, method labMethod) (contract.MethodAssessment, error) {
	out := contract.MethodAssessment{Basis: contract.AssessmentBasisNone, CostBasis: "unavailable"}
	if method.Pipeline == "" {
		return out, nil
	}
	project, exps := ev.project, ev.exps
	var chosen *evidenceExperiment
	var variant *labVariant
	for i, exp := range exps {
		v := evidenceVariant(exp.lab, method)
		if v == nil {
			continue
		}
		if exp.State == "running" || exp.State == "paused" {
			if chosen == nil && out.OngoingExperimentId == nil {
				id, state := exp.ID, exp.State
				out.OngoingExperimentId, out.OngoingState = &id, &state
			}
			continue
		}
		if chosen == nil && (exp.State == "done" || exp.State == "stopped") {
			chosen, variant = &exps[i], v
		}
	}
	pipeline := strings.TrimSuffix(method.Pipeline, ".json")
	if chosen == nil {
		totals, err := ev.pipelineUsage(q)
		if err != nil {
			return out, err
		}
		if w, ok := totals[pipeline]; ok && w.Runs > 0 {
			reason := "Visible pipeline usage over 30 days; no method quality score"
			out.Basis, out.Reason = contract.AssessmentBasisUsage, &reason
			json.Unmarshal(jsonBytes(w), &out.Usage)
			out.WallMsMedian = w.WallMsMedian
		}
		if source := method.SourceExperiment; source != "" {
			rows, err := q.db().CatalogueSourceExperiment(q.ctx(), db.CatalogueSourceExperimentParams{ID: source, ProjectID: project})
			if err != nil {
				return out, err
			}
			sources := []db.CatalogueExperimentsRow{}
			for _, r := range rows {
				sources = append(sources, db.CatalogueExperimentsRow(r))
			}
			exps, err := evidenceExperiments(sources)
			if err != nil {
				return out, err
			}
			if len(exps) > 0 {
				reason := "Source experiment has no terminal assessment"
				if evidenceVariant(exps[0].lab, method) == nil {
					reason = "Source experiment uses a different executable configuration (including Lab scoring bands when present)"
				}
				out.SourceExperimentId, out.Reason = &source, &reason
			}
		}
		return out, nil
	}
	exp := chosen.lab
	label, configRef, pipelineID, at := variant.Label, variant.ConfigRef, variantPipelineID(exp, variant), *labTimeText(&chosen.CreatedAt)
	out.Basis, out.ExperimentId, out.Variant, out.State, out.StopReason = contract.AssessmentBasisLab, &exp.ID, &label, &exp.State, chosen.StopReason
	out.ConfigRef, out.PipelineId, out.At = &configRef, &pipelineID, &at
	split := "all"
	if hasHeldOut(exp) {
		split = "held_out"
	}
	out.Split = &split
	pins := map[string]bool{}
	for _, p := range exp.Examples {
		if split == "all" || p.Split == "held_out" {
			pins[p.ID] = true
		}
	}
	expected := int64(len(pins)) * int64(chosen.Repeats)
	out.ExpectedCells = &expected
	read, err := ev.read(q, chosen.ID)
	if err != nil {
		return out, err
	}
	trials, scores := read.trials, read.scores
	cohort := scoredLatest(exp, trials, scores, func(sc labScore) bool {
		return exp.primaryScore(sc) && sc.Form != "pick_best" && !sc.unscored()
	})
	// The cohort's form is that of its first score of this variant's pinned cells; per example only its newest
	// evaluator version counts (a script evaluator's version is the hash of the example's own checks, expComparison).
	mine := []scoredTrial{}
	for _, st := range cohort {
		if st.variant == label && pins[st.example] {
			mine = append(mine, st)
		}
	}
	form := ""
	if len(mine) > 0 {
		form = mine[0].score.Form
	}
	newest := newestVersions(mine)
	version := versionLabel(newest)
	out.Evaluator, out.EvaluatorVersion, out.ScoreForm = chosen.PrimaryEvaluator, &version, &form
	sum := float64(0)
	eligible := int64(0)
	examples := map[string]bool{}
	for _, st := range mine {
		if st.score.EvaluatorVersion == newest[st.example] && st.score.Form == form {
			sum += scoreNumber(st.score)
			eligible++
			examples[st.example] = true
		}
	}
	excluded, exampleCount := expected-eligible, int64(len(examples))
	out.EligibleCells, out.Examples, out.ExcludedCells = &eligible, &exampleCount, &excluded
	partial := eligible < expected || chosen.State != "done" || deref(chosen.StopReason) != "complete"
	out.Partial = &partial
	if eligible > 0 {
		score := sum / float64(eligible)
		out.Score = &score
	} else {
		reason := "No confirmed compatible scalar scores"
		out.Reason = &reason
	}
	exclusions := "Failed/unconfirmed trials, missing or unscored primary values, and different evaluator versions/forms are excluded; missing cells are never zero"
	out.Exclusions = &exclusions
	durations := []float64{}
	_, last := expLatest(trials)
	failed := int64(0)
	ids := map[string]bool{}
	for _, t := range last {
		if c := t.cell(); c.Variant != label || !pins[c.Example] {
			continue
		}
		ids[t.ID] = true
		if t.State == "failed" {
			failed++
		}
		if rawValue(t.FinishedAt) != nil && t.DurationMs != nil {
			durations = append(durations, *t.DurationMs)
		}
	}
	samples := int64(len(durations))
	out.FailedCells, out.DurationSamples = &failed, &samples
	if len(durations) > 0 {
		sort.Float64s(durations)
		median := int64(durations[(len(durations)-1)/2])
		out.WallMsMedian = &median
	}
	// Costs remain explicitly unavailable until the selected trials have attributable USD entries.
	var total *contract.SpendMoney
	known := true
	priced := 0
	basis := string(contract.ResourceBasisSubscription) // until a trial has a billed amount
	for _, t := range trials {
		if !ids[t.ID] {
			continue
		}
		if len(read.costs[t.ID]) == 0 {
			known = false
		}
		for _, c := range read.costs[t.ID] {
			if c.Value == nil || deref(c.Currency) != "USD" {
				known = false
				continue
			}
			total = addSpend(total, spendMoneyOf(string(c.Basis), *c.Value))
			priced++
			if c.Basis != contract.ResourceBasisSubscription && basis != string(contract.ResourceBasisEstimated) {
				basis = string(c.Basis)
			}
		}
	}
	if known && priced > 0 {
		out.Cost, out.CostBasis = divideSpend(total, int64(len(ids))), basis
	}
	return out, nil
}

// labCatalogueView: the fields of a project's catalogue (catalogueBase) evidence reads.
type labCatalogueView struct {
	ProjectID string            `json:"projectId"`
	Methods   []json.RawMessage `json:"methods"`
}

// enrichCatalogue adds each method's assessment, its card and the projects recommending it to c, a project's catalogue as
// catalogueBase gives it; numbers keep their text. With a capability only its methods are read and kept. It answers the
// evidence read, for compareCatalogue.
func enrichCatalogue(q *Request, c rawObject, capability *string) (*catalogueEvidence, error) {
	view, _ := asT[labCatalogueView](c)
	other := func(m string) bool { return capability != nil && m != *capability }
	view.Methods = slices.DeleteFunc(view.Methods, func(raw json.RawMessage) bool { return other(agentView[labMethod](raw).Capability) })
	projects := []string{view.ProjectID} // an outside agent learns of no other project
	if q.hubProject == "" {
		var err error
		if projects, err = projectIDs(q); err != nil {
			return nil, err
		}
	}
	peerIDs := make([]string, 0, len(projects))
	for _, id := range projects {
		if id != view.ProjectID {
			peerIDs = append(peerIDs, id)
		}
	}
	recommendations, err := catalogueRecommendations(q, peerIDs)
	if err != nil {
		return nil, err
	}
	// The canonical entry includes capability and project scope. IDs alone can repeat.
	projectsByEntry := map[string][]string{}
	for _, id := range projects {
		of := c
		if id != view.ProjectID {
			of, err = catalogueBaseWithRecommendations(q, id, recommendations)
			if err != nil {
				return nil, err
			}
		}
		for _, capability := range catalogueCapabilities(agentView[labCatalogueView](of)) {
			if other(capability) {
				continue
			}
			r, err := resolveCatalogue(of, capability)
			if err != nil {
				return nil, err
			}
			if r.entry != nil {
				key := string(r.entry)
				projectsByEntry[key] = append(projectsByEntry[key], id)
			}
		}
	}

	ev, err := newCatalogueEvidence(q, view.ProjectID)
	if err != nil {
		return nil, err
	}
	ev.pipelines = []string{}
	parsed := []labMethod{}
	for _, raw := range view.Methods {
		var method labMethod
		json.Unmarshal(raw, &method)
		parsed, ev.pipelines = append(parsed, method), append(ev.pipelines, strings.TrimSuffix(method.Pipeline, ".json"))
	}
	cards, err := methodCards(q, view.ProjectID, parsed)
	if err != nil {
		return nil, err
	}
	methods := []map[string]json.RawMessage{}
	for i, raw := range view.Methods {
		a, err := methodAssessment(q, ev, parsed[i])
		if err != nil {
			return nil, err
		}
		recommended := projectsByEntry[string(raw)]
		if recommended == nil {
			recommended = []string{}
		}
		var m map[string]json.RawMessage
		json.Unmarshal(raw, &m)
		m["assessment"], m["card"], m["recommendedFor"] = jsonBytes(a), jsonBytes(cards[i]), jsonBytes(recommended)
		methods = append(methods, m)
	}
	c["methods"] = jsonBytes(decodeNumbers(string(jsonBytes(methods))))
	return ev, nil
}

// catalogueCapabilities: the distinct capabilities of a catalogue's methods.
func catalogueCapabilities(c labCatalogueView) []string {
	out, seen := []string{}, map[string]bool{}
	for _, raw := range c.Methods {
		var m labMethod
		if json.Unmarshal(raw, &m) == nil && strings.TrimSpace(m.Capability) != "" && !seen[m.Capability] {
			seen[m.Capability] = true
			out = append(out, m.Capability)
		}
	}
	return out
}
