package main

import (
	"errors"
	"slices"
	"sort"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The comparison of one capability's methods (catalogue with capability; docs/design-system/pages/laboratory.md, Method
// for a purpose). Unlike a method's own assessment, which reads the newest experiment of that method alone, every figure
// here is over trials that can be compared: one task set, one evaluator, the newest evaluator version of each task.

// methodRun: a method's newest experiment on a task set.
type methodRun struct {
	method  int
	exp     evidenceExperiment
	variant string
}

// comparisonKey: what makes the experiments of two methods comparable: the scored split's pinned tasks and the primary
// evaluator. Empty when the experiment has no evaluator that scores a trial alone.
func comparisonKey(exp *labExperiment) (string, map[string]bool) {
	pins, key := map[string]bool{}, []string{}
	for _, p := range exp.Examples {
		if !hasHeldOut(exp) || p.Split == "held_out" {
			pins[p.ID] = true
			key = append(key, p.ID+"@"+p.Hash)
		}
	}
	if exp.primary() == "" || strings.HasSuffix(exp.primary(), ":pick_best") || len(pins) == 0 {
		return "", pins
	}
	sort.Strings(key)
	return exp.primary() + "\n" + strings.Join(key, "\n"), pins
}

// commonTasks keeps of each method's scored trials those on tasks every measured method has a score for, under the
// newest evaluator version of the task. A method without a score takes no part. It answers the tasks kept.
func commonTasks(scored map[int][]scoredTrial) []string {
	all := []scoredTrial{}
	for _, ts := range scored {
		all = append(all, ts...)
	}
	newest := newestVersions(all)
	tasks := map[string]int{}
	measured := 0
	for m, ts := range scored {
		seen := map[string]bool{}
		scored[m] = slices.DeleteFunc(ts, func(t scoredTrial) bool { return t.score.EvaluatorVersion != newest[t.example] })
		for _, t := range scored[m] {
			seen[t.example] = true
		}
		if len(seen) > 0 {
			measured++
		}
		for t := range seen {
			tasks[t]++
		}
	}
	out := []string{}
	for t, n := range tasks {
		if n == measured {
			out = append(out, t)
		}
	}
	for m, ts := range scored {
		scored[m] = slices.DeleteFunc(ts, func(t scoredTrial) bool { return !slices.Contains(out, t.example) })
	}
	return out
}

// taskMean: the mean over tasks of each task's mean score, so a task with more repeats does not weigh more.
func taskMean(trials []scoredTrial) float64 {
	sum, n := map[string]float64{}, map[string]float64{}
	for _, t := range trials {
		sum[t.example] += scoreNumber(t.score)
		n[t.example]++
	}
	total := 0.0
	for t := range sum {
		total += sum[t] / n[t]
	}
	return total / float64(len(sum))
}

// compareCatalogue adds each method's revision and evidence, the comparison they share and the caller's right to change
// the recommendation to c, a catalogue scoped to one capability.
func compareCatalogue(q *Request, c rawObject) error {
	view, _ := asT[labCatalogueView](c)
	rows, err := q.db().CatalogueExperiments(q.ctx(), view.ProjectID)
	if err != nil {
		return err
	}
	exps, err := evidenceExperiments(rows)
	if err != nil {
		return err
	}
	methods := make([]rawObject, len(view.Methods))
	evidence := make([]contract.MethodEvidence, len(view.Methods))
	groups := map[string][]methodRun{}
	keys := []string{} // newest experiment first
	for i, raw := range view.Methods {
		methods[i] = recOf(raw)
		evidence[i] = contract.MethodEvidence{Revisions: []int64{}}
		method := agentView[labMethod](raw)
		kind, id := "pipeline", strings.TrimSuffix(method.Pipeline, ".json")
		if id == "" {
			kind = "agent"
			id, _ = jsonString(methods[i]["agentProfile"])
		}
		head, err := q.db().DefHeadNumber(q.ctx(), db.DefHeadNumberParams{Kind: kind, ID: id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			methods[i]["revision"] = jsonBytes(head)
		}
	}
	for _, exp := range exps {
		key, _ := comparisonKey(exp.lab)
		for i, raw := range view.Methods {
			method := agentView[labMethod](raw)
			if method.Pipeline == "" {
				continue
			}
			v := evidenceVariant(exp.lab, method)
			if v == nil {
				continue
			}
			if evidence[i].ExperimentId == nil {
				evidence[i].ExperimentId = ptr(exp.ID)
			}
			if key == "" || exp.State != "done" && exp.State != "stopped" || slices.ContainsFunc(groups[key], func(r methodRun) bool { return r.method == i }) {
				continue
			}
			if groups[key] == nil {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], methodRun{i, exp, v.Label})
		}
	}
	// The task set that measures most methods, the newest first among equals; one without a comparable trial gives way.
	sort.SliceStable(keys, func(a, b int) bool { return len(groups[keys[a]]) > len(groups[keys[b]]) })
	for _, key := range keys {
		comparison, err := compareGroup(q, groups[key], evidence)
		if err != nil {
			return err
		}
		if comparison != nil {
			c["comparison"] = jsonBytes(comparison)
			break
		}
	}
	for i := range evidence {
		if id := evidence[i].ExperimentId; id != nil {
			exp, err := expRow(q, *id)
			if err != nil {
				return err
			}
			evidence[i].ExperimentCode = exp.Code
		}
		methods[i]["evidence"] = jsonBytes(evidence[i])
	}
	c["methods"], c["canRecommend"] = jsonBytes(methods), jsonBytes(!isViewer(q.person))
	return nil
}

// compareGroup fills the evidence of the methods that ran one task set; nil when no trial of them can be compared.
func compareGroup(q *Request, group []methodRun, evidence []contract.MethodEvidence) (*contract.CatalogueComparison, error) {
	views := map[string]labExperimentView{}
	scored, failed := map[int][]scoredTrial{}, map[int]int64{}
	_, pins := comparisonKey(group[0].exp.lab)
	for _, r := range group {
		if _, ok := views[r.exp.ID]; !ok {
			v, err := expGet(q, r.exp.ID)
			if err != nil {
				return nil, err
			}
			views[r.exp.ID] = v
		}
		runs, err := expRuns(q, r.exp.ID)
		if err != nil {
			return nil, err
		}
		scores, err := scoresCurrent(q, r.exp.ID)
		if err != nil {
			return nil, err
		}
		trials := expTrials(runs)
		_, last := expLatest(trials)
		for _, t := range last {
			if c := t.cell(); c.Variant == r.variant && pins[c.Example] && t.State == "failed" {
				failed[r.method]++
			}
		}
		for _, t := range scoredLatest(r.exp.lab, trials, scores, func(sc labScore) bool { return r.exp.lab.primaryScore(sc) && !sc.unscored() }) {
			if t.variant == r.variant && pins[t.example] {
				scored[r.method] = append(scored[r.method], t)
			}
		}
	}
	tasks := commonTasks(scored)
	if len(tasks) == 0 {
		return nil, nil
	}
	for _, r := range group {
		e, trials := &evidence[r.method], scored[r.method]
		e.ExperimentId, e.Trials, e.ExpectedTrials = ptr(r.exp.ID), int64(len(trials)), int64(len(pins))*int64(r.exp.Repeats)
		e.FailedTrials = failed[r.method]
		if len(trials) == 0 {
			continue
		}
		e.Score = ptr(taskMean(trials))
		costs := map[string][]contract.CostFigure{}
		for _, t := range views[r.exp.ID].Trials {
			costs[t.Id] = t.Cost
		}
		durations := []float64{}
		var total *contract.SpendMoney
		for _, t := range trials {
			if t.trial.DurationMs != nil {
				durations = append(durations, *t.trial.DurationMs)
			}
			for _, ref := range agentView[[]contract.DefinitionRef](t.trial.Definitions) {
				if ref.Kind == contract.DefinitionKindPipeline && !slices.Contains(e.Revisions, ref.Revision) {
					e.Revisions = append(e.Revisions, ref.Revision)
				}
			}
			priced := len(costs[t.trial.ID]) > 0
			for _, f := range costs[t.trial.ID] {
				if f.Value == nil || deref(f.Currency) != "USD" {
					priced = false
					continue
				}
				total = addSpend(total, spendMoneyOf(string(f.Basis), *f.Value))
				e.CostEstimated = e.CostEstimated || f.Basis != contract.ResourceBasisMeasured && f.Basis != contract.ResourceBasisSubscription
			}
			if priced {
				e.PricedTrials++
			}
		}
		slices.Sort(e.Revisions)
		// A median of some of the trials would not be over the same trials as the score.
		if len(durations) == len(trials) {
			sort.Float64s(durations)
			e.WallMsMedian = ptr(int64(durations[(len(durations)-1)/2]))
		}
		e.Cost = divideSpend(total, e.Trials)
	}
	return &contract.CatalogueComparison{Evaluator: group[0].exp.lab.primary(), Tasks: int64(len(tasks)), PlannedTasks: int64(len(pins))}, nil
}
