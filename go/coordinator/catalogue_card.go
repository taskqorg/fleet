package main

import (
	"errors"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

// methodCards: each method's card, in the order of methods: how it is paid and what its ordinary runs in the project
// showed. It never orders methods.
func methodCards(q *Request, project string, methods []labMethod) ([]contract.MethodCard, error) {
	cards, ids := make([]contract.MethodCard, len(methods)), []string{}
	sole := map[string]string{} // a pipeline without its suffix, and its method when no other uses it
	for i, m := range methods {
		paid, err := methodPayment(q, m)
		if err != nil {
			return nil, err
		}
		cards[i].Paid, ids = paid, append(ids, m.ID)
		pipeline := strings.TrimSuffix(m.Pipeline, ".json")
		if _, shared := sole[pipeline]; shared {
			sole[pipeline] = ""
		} else {
			sole[pipeline] = m.ID
		}
	}
	rows, err := q.db().CatalogueMethodRuns(q.ctx(), db.CatalogueMethodRunsParams{Sole: jsonBytes(sole), ProjectID: project, Methods: ids})
	if err != nil {
		return nil, err
	}
	runs, runIDs := map[string][]db.CatalogueMethodRunsRow{}, []string{}
	for _, r := range rows {
		if of := runs[r.Method]; len(of) == 0 || of[0].Revision == r.Revision {
			runs[r.Method], runIDs = append(of, r), append(runIDs, r.ID)
		}
	}
	if len(runIDs) == 0 {
		return cards, nil
	}
	lineage, err := q.db().LabTrialsLineage(q.ctx(), runIDs)
	if err != nil {
		return nil, err
	}
	spent, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return nil, err
	}
	moves, err := q.db().CatalogueWeekMoves(q.ctx(), lineage.LeafIds)
	if err != nil {
		return nil, err
	}
	moved, week := map[string]float64{}, map[string]*float64{}
	for _, m := range moves {
		moved[m.ExecutionID] = m.Pct
	}
	for i, leaf := range lineage.LeafIds {
		if pct, ok := moved[leaf]; ok {
			run := lineage.ScopeKeys[i]
			week[run] = ptr(valueOr(week[run]) + pct)
		}
	}
	for i, m := range methods {
		if of := runs[m.ID]; len(of) > 0 {
			cardFigures(&cards[i], of, spent, week)
		}
	}
	return cards, nil
}

// cardFigures fills c from runs, a method's runs on one revision, newest first.
func cardFigures(c *contract.MethodCard, runs []db.CatalogueMethodRunsRow, spent map[string]contract.ResourceSummary, week map[string]*float64) {
	c.Runs, c.Revision, c.LastAt = int64(len(runs)), &runs[0].Revision, labTimeText(&runs[0].StartedAt)
	walls, whole := []int64{}, true
	var total *contract.SpendMoney
	var pct *float64
	for _, r := range runs {
		switch {
		case r.State == "succeeded":
			walls = append(walls, r.WallMs)
		case r.State == "failed" && c.LastFailure == nil:
			c.LastFailure = &contract.MethodFailure{Cause: firstString(r.Problem, "not recorded"), At: *labTimeText(&r.StartedAt)}
		}
		usd, priced, _ := usdSpend(spent["trial\x00"+r.ID].Cost)
		total, whole = addSpend(total, usd), whole && priced
		if w := week[r.ID]; w != nil {
			pct = ptr(valueOr(pct) + *w)
		}
	}
	c.Good = int64(len(walls))
	if c.Good == 0 {
		return
	}
	slices.Sort(walls)
	c.WallMsMedian, c.CostPerGood = &walls[(len(walls)-1)/2], divideSpend(total, c.Good)
	if !whole {
		c.CostAtLeast = ptr(true)
	}
	if pct != nil {
		c.WeekPctPerGood = ptr(*pct / float64(c.Good))
	}
}

// usdSpend: the USD of a run's cost figures, whether every figure has a price, and whether a billed part is estimated.
func usdSpend(figures []contract.CostFigure) (total *contract.SpendMoney, priced, estimated bool) {
	priced = true
	for _, f := range figures {
		if f.Value == nil || deref(f.Currency) != "USD" {
			priced = false
			continue
		}
		total = addSpend(total, spendMoneyOf(string(f.Basis), *f.Value))
		estimated = estimated || f.Basis != contract.ResourceBasisMeasured && f.Basis != contract.ResourceBasisSubscription
	}
	return total, priced, estimated
}

// methodPayment: each way a step of the method is paid: an api step per use by its connection's key, an agent step by the
// subscription of its profile's agent. The one place that derives this before a run.
func methodPayment(q *Request, m labMethod) ([]contract.MethodPayment, error) {
	out := []contract.MethodPayment{}
	if m.Pipeline == "" { // a task-bound method
		return out, nil
	}
	def, err := loadPipelineDef(q, m.Pipeline)
	var he *HTTPError
	if errors.As(err, &he) { // an unknown or invalid pipeline: methodGap names it
		return out, nil
	} else if err != nil {
		return nil, err
	}
	for _, s := range def.Steps {
		var p contract.MethodPayment
		switch s.Kind {
		case "api":
			p = contract.MethodPayment{Basis: contract.MethodPaidBasisPerUse, Name: s.Connection}
		case "agent":
			profile, _, err := headText(q, "agent", firstString(agentView[pipelineOverrides](m.Overrides).Profile, s.Profile))
			if err != nil {
				return nil, err
			}
			p = contract.MethodPayment{Basis: contract.MethodPaidBasisSubscription, Name: "the agent the run chooses"}
			if harness := profileHarness(profile); harness != "" {
				p.Name = readinessHarnessLabel(harness)
			}
		default:
			continue
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}
