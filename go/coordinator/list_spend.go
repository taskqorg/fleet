package main

import (
	"errors"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// listSpendStatementTimeout: a list's cost column is secondary, so a slow plan leaves it empty and frees the connection
// instead of holding it for the pool's two minutes. Its longest query took 1.8 s on 28 and 29 December 2026.
const listSpendStatementTimeout = "5s"

func init() {
	op("list_spend", listSpend)
}

// taskRowSpend prices only the selected list rows. The lineage query must run as
// the caller: even a visible leaf can depend on an invisible path to the task.
func taskRowSpend(q *Request, tasks []contract.TaskRow) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].Id
	}
	return taskSpendRead(q, ids, func(costs map[string][]contract.CostFigure, leaves []db.AnalyticsTaskLineageRow) {
		byID := make(map[string][]string, len(leaves))
		for _, row := range leaves {
			byID[row.ID] = row.LeafIds
		}
		for i := range tasks {
			row := &tasks[i]
			row.Spend, row.SpendExecutionIds = costs[row.Id], byID[row.Id]
		}
	})
}

func taskSpendRead(q *Request, ids []string, apply func(map[string][]contract.CostFigure, []db.AnalyticsTaskLineageRow)) error {
	_, err := resourceLineageQuery(q, func() (struct{}, error) {
		rows, err := q.db().AnalyticsTaskLineage(q.ctx(), db.AnalyticsTaskLineageParams{RowIds: ids, TotalOnly: true})
		if err != nil {
			return struct{}{}, err
		}
		costs := make(map[string][]contract.CostFigure, len(rows))
		var p db.ListSpendCachedParams
		for _, row := range rows {
			costs[row.ID] = []contract.CostFigure{}
			for _, id := range row.LeafIds {
				p.RowIds, p.LeafIds = append(p.RowIds, row.ID), append(p.LeafIds, id)
			}
		}
		if len(p.LeafIds) != 0 {
			if err := cachedCosts(q, p, costs); err != nil {
				return struct{}{}, err
			}
		}
		apply(costs, rows)
		return struct{}{}, nil
	})
	return err
}

func listSpend(q *Request, r *contract.ListSpendRequest) (contract.ListSpendReply, error) {
	out := contract.ListSpendReply{Rows: map[string][]contract.CostFigure{}}
	if len(r.RowIds) == 0 {
		return out, nil
	}
	if err := q.db().LiveStatementTimeout(q.ctx(), listSpendStatementTimeout); err != nil {
		return out, err
	}
	if r.Kind == "tasks" {
		err := taskSpendRead(q, r.RowIds, func(costs map[string][]contract.CostFigure, _ []db.AnalyticsTaskLineageRow) {
			out.Rows = costs
		})
		return out, err
	}
	return resourceLineageQuery(q, func() (contract.ListSpendReply, error) {
		var p db.ListSpendCachedParams
		add := func(id string, leaves []string) {
			out.Rows[id] = []contract.CostFigure{}
			for _, leaf := range leaves {
				p.RowIds = append(p.RowIds, id)
				p.LeafIds = append(p.LeafIds, leaf)
			}
		}
		switch r.Kind {
		case "sessions":
			rows, err := q.db().AnalyticsSessionLineage(q.ctx(), db.AnalyticsSessionLineageParams{RowIds: r.RowIds, TotalOnly: true})
			if err != nil {
				return out, err
			}
			for _, row := range rows {
				add(row.ID, row.LeafIds)
			}
		case "projects":
			ids, err := projectIDs(q)
			if err != nil {
				return out, err
			}
			for _, id := range ids {
				if slices.Contains(r.RowIds, id) {
					p.ProjectIds = append(p.ProjectIds, id)
					add(id, nil)
				}
			}
		}
		return out, cachedCosts(q, p, out.Rows)
	})
}

// cachedCosts fills each row id of costs with its leaves' total cost (p: the row and leaf pairs), from the cached
// valuations, pricing live only the leaves without one. It carries no price references.
func cachedCosts(q *Request, p db.ListSpendCachedParams, costs map[string][]contract.CostFigure) error {
	rows, err := q.db().ListSpendCached(q.ctx(), p)
	if err != nil {
		return err
	}
	figures := make(map[string][]resourceLeafRow, len(costs))
	var scopes, keys, live []string
	for _, row := range rows {
		if row.LiveLeaf != "" {
			scopes, keys, live = append(scopes, "total"), append(keys, row.RowID), append(live, row.LiveLeaf)
			continue
		}
		f := contract.CostFigure{Basis: contract.ResourceBasisUnavailable}
		if row.Currency != "" {
			f.Value, f.Currency, f.Basis = &row.Value, &row.Currency, contract.ResourceBasis(row.Basis)
		}
		if row.Unpriced != 0 {
			f.Usages = &row.Unpriced
		}
		figures[row.RowID] = append(figures[row.RowID], resourceLeafRow{Costs: []contract.CostFigure{f}})
	}
	if len(live) != 0 {
		summaries, err := summarizeResourceQuery(q, scopes, keys, live)
		if err != nil {
			return err
		}
		for _, id := range keys {
			key := "total\x00" + id
			if s, ok := summaries[key]; ok {
				figures[id] = append(figures[id], resourceLeafRow{Costs: s.Cost})
				delete(summaries, key)
			}
		}
	}
	for id := range costs {
		cost := mergeCostFigures(figures[id])
		for i := range cost {
			cost[i].Prices = nil
		}
		costs[id] = cost
	}
	return nil
}

// sessionCost: one session's total cost over its resource lineage (session_view's head). Pricing every leaf of a long
// conversation live, as the whole rollup does, took most of that read.
func sessionCost(q *Request, sessionID string) ([]contract.CostFigure, error) {
	return resourceLineageQuery(q, func() ([]contract.CostFigure, error) {
		leaves, err := q.db().AnalyticsSessionTotalLeaves(q.ctx(), sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return []contract.CostFigure{}, nil
		}
		if err != nil {
			return nil, err
		}
		var p db.ListSpendCachedParams
		for _, leaf := range leaves {
			p.RowIds, p.LeafIds = append(p.RowIds, sessionID), append(p.LeafIds, leaf)
		}
		costs := map[string][]contract.CostFigure{sessionID: {}}
		err = cachedCosts(q, p, costs)
		return costs[sessionID], err
	})
}
