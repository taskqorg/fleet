package main

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The comparison of one capability's methods (catalogue with capability; docs/design-system/pages/laboratory.md, Method
// for a purpose). Unlike a method's own assessment, which reads the newest experiment of that method alone, every figure
// here is over trials that can be compared: one task set, one evaluator, the same evaluator version of a task.

// methodRun: a finished experiment of a method on a task set.
type methodRun struct {
	exp     evidenceExperiment
	variant string
	scored  []scoredTrial
	failed  int64
	apart   bool    // it has scored trials and none is compared
	newer   *string // the newest later experiment that gave no scored trial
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

// comparableTrials: the trials that can be compared across methods, by method, and on how many tasks. Two trials compare
// when they ran one task under one evaluator version. Of the groups of methods scored together on a task, the one with
// the most evidence (methods times the tasks all of them have) is compared, at least two methods when there are two, and
// the one with the newer evaluator version at a tie; a method outside it has no comparable trial and takes no task from the others.
func comparableTrials(scored map[int][]scoredTrial) (map[int][]scoredTrial, int) {
	type rubricTask struct{ example, version string }
	methods, at := map[rubricTask][]int{}, map[rubricTask]time.Time{} // at: a version's first score, since versions have no order of their own
	for _, m := range slices.Sorted(maps.Keys(scored)) {
		for _, t := range scored[m] {
			k := rubricTask{t.example, t.score.EvaluatorVersion}
			if !slices.Contains(methods[k], m) {
				methods[k] = append(methods[k], m)
			}
			if first, ok := at[k]; !ok || t.score.CreatedAt.Before(first) {
				at[k] = t.score.CreatedAt
			}
		}
	}
	var group []int
	var newest time.Time
	var version map[string]string // the newest evaluator version of a task that the whole group has
	for _, g := range slices.SortedFunc(maps.Values(methods), slices.Compare) {
		v := map[string]string{}
		for k, ms := range methods {
			if slices.ContainsFunc(g, func(m int) bool { return !slices.Contains(ms, m) }) {
				continue
			}
			old, ok := v[k.example]
			if was := at[rubricTask{k.example, old}]; !ok || at[k].After(was) || at[k].Equal(was) && k.version > old {
				v[k.example] = k.version
			}
		}
		var last time.Time
		for example, ver := range v {
			if t := at[rubricTask{example, ver}]; t.After(last) {
				last = t
			}
		}
		if c := cmp.Or(cmp.Compare(min(len(g), 2), min(len(group), 2)), cmp.Compare(len(g)*len(v), len(group)*len(version)), cmp.Compare(len(g), len(group)), last.Compare(newest)); c > 0 {
			group, version, newest = g, v, last
		}
	}
	out := map[int][]scoredTrial{}
	for _, m := range group {
		for _, t := range scored[m] {
			if v, ok := version[t.example]; ok && v == t.score.EvaluatorVersion {
				out[m] = append(out[m], t)
			}
		}
	}
	return out, len(version)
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
// the recommendation to c, a catalogue scoped to one capability whose assessments ev was read for.
func compareCatalogue(q *Request, c rawObject, ev *catalogueEvidence) error {
	view, _ := asT[labCatalogueView](c)
	methods := make([]rawObject, len(view.Methods))
	evidence := make([]contract.MethodEvidence, len(view.Methods))
	groups := map[string]map[int][]methodRun{}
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
	for _, exp := range ev.exps {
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
				evidence[i].ExperimentId, evidence[i].ExperimentCode = ptr(exp.ID), exp.Code
			}
			if key == "" || exp.State != "done" && exp.State != "stopped" {
				continue
			}
			if groups[key] == nil {
				keys, groups[key] = append(keys, key), map[int][]methodRun{}
			}
			groups[key][i] = append(groups[key][i], methodRun{exp: exp, variant: v.Label})
		}
	}
	// The task set that compares most methods, the newest first among equals. A set fewer methods ran cannot compare more.
	sort.SliceStable(keys, func(a, b int) bool { return len(groups[keys[a]]) > len(groups[keys[b]]) })
	var runs map[int]methodRun
	var compared map[int][]scoredTrial
	tasks := 0
	for _, key := range keys {
		if len(groups[key]) <= len(compared) {
			break
		}
		ran, trials, n, err := compareRuns(q, ev, groups[key])
		if err != nil {
			return err
		}
		if len(trials) > len(compared) {
			runs, compared, tasks = ran, trials, n
		}
	}
	for m, r := range runs {
		_, pins := comparisonKey(r.exp.lab)
		planned := len(pins)
		c["comparison"] = jsonBytes(contract.CatalogueComparison{Evaluator: r.exp.lab.primary(), Tasks: int64(tasks), PlannedTasks: int64(planned)})
		e := &evidence[m]
		e.ExperimentId, e.ExperimentCode, e.NewerUnscoredCode = ptr(r.exp.ID), r.exp.Code, r.newer
		e.ExpectedTrials, e.FailedTrials = int64(planned)*int64(r.exp.Repeats), r.failed
		if r.apart {
			e.ScoredApart = ptr(true)
		}
		if len(compared[m]) > 0 {
			evidenceFigures(e, compared[m], ev.reads[r.exp.ID].costs)
		}
	}
	// A method scored on other task sets only has a measurement too, though none to compare.
	for _, key := range keys {
		for m, rs := range groups[key] {
			if len(compared[m]) > 0 || evidence[m].ScoredApart != nil {
				continue
			}
			r, err := lastScoredRun(q, ev, rs)
			if err != nil {
				return err
			}
			if len(r.scored) > 0 {
				evidence[m].ScoredApart = ptr(true)
			}
		}
	}
	for i := range evidence {
		methods[i]["evidence"] = jsonBytes(evidence[i])
	}
	c["methods"], c["canRecommend"] = jsonBytes(methods), jsonBytes(!isViewer(q.person))
	return nil
}

// compareRuns: the run of each method on one task set that counts, its comparable trials and the number of tasks compared.
func compareRuns(q *Request, ev *catalogueEvidence, group map[int][]methodRun) (map[int]methodRun, map[int][]scoredTrial, int, error) {
	ran, scored := map[int]methodRun{}, map[int][]scoredTrial{}
	for m, runs := range group {
		r, err := lastScoredRun(q, ev, runs)
		if err != nil {
			return nil, nil, 0, err
		}
		ran[m], scored[m] = r, r.scored
	}
	trials, tasks := comparableTrials(scored)
	for m, r := range ran {
		r.apart = len(r.scored) > 0 && len(trials[m]) == 0
		ran[m] = r
	}
	return ran, trials, tasks, nil
}

// lastScoredRun: of a method's finished experiments on a task set, newest first, the first with a scored trial, else the
// newest. The newest without one is named with it, so figures of an older experiment do not hide that the method now fails.
func lastScoredRun(q *Request, ev *catalogueEvidence, runs []methodRun) (methodRun, error) {
	for i := range runs {
		r := &runs[i]
		read, err := ev.read(q, r.exp.ID)
		if err != nil {
			return *r, err
		}
		_, pins := comparisonKey(r.exp.lab)
		for _, t := range scoredLatest(r.exp.lab, read.trials, read.scores, func(sc labScore) bool { return r.exp.lab.primaryScore(sc) && !sc.unscored() }) {
			if t.variant == r.variant && pins[t.example] {
				r.scored = append(r.scored, t)
			}
		}
		_, last := expLatest(read.trials)
		for _, t := range last {
			if c := t.cell(); c.Variant == r.variant && pins[c.Example] && t.State == "failed" {
				r.failed++
			}
		}
		if len(r.scored) > 0 {
			if i > 0 {
				r.newer = runs[0].exp.Code
			}
			return *r, nil
		}
	}
	return runs[0], nil
}

// evidenceFigures fills e with the figures over trials, a method's comparable ones.
func evidenceFigures(e *contract.MethodEvidence, trials []scoredTrial, costs map[string][]contract.CostFigure) {
	e.Trials, e.Score = int64(len(trials)), ptr(taskMean(trials))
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
	if e.Cost != nil && e.PricedTrials < e.Trials {
		e.CostAtLeast = ptr(true)
	}
}
