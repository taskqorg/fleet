package main

// Paid calls and runs (docs/designs/fleet-connections.md §6): what each connection used, and the daily check that a billed
// call or an agent run has an amount and a price. It only reports: nothing is stopped because of accounting.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	paidCause     = "problem:cost:"
	paidGapDays   = 14
	paidSpendDays = 30
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		if _, production := productionAccount(); !production {
			return
		}
		every(ctx, "paid-check", 24*time.Hour, func(ctx context.Context) error { return paidPass(ctx, a, time.Now()) })
	})
}

// paidPass first clears the gaps that an earlier release counted for free calls. It keeps one Problem per service whose billed calls or runs lack an amount or a price. A run without a gap closes it.
func paidPass(ctx context.Context, a *App, now time.Time) error {
	for n := int64(1); n > 0; {
		if err := a.store.Write(ctx, nil, nil, func(q *Request) (err error) {
			n, err = q.db().PaidFreeGapsClear(q.ctx())
			return err
		}); err != nil {
			return err
		}
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		rows, err := q.db().PaidGaps(q.ctx(), now.AddDate(0, 0, -paidGapDays))
		if err != nil {
			return err
		}
		// A provider that never says the amount is a known fact, not a fault: its connection's spend shows it.
		rows = slices.DeleteFunc(rows, func(r db.PaidGapsRow) bool {
			_, tool, _ := strings.Cut(r.Subject, "/")
			return r.Unreported && charge(gatewayProviders[r.Service].Tools[tool]) == contract.GatewayChargeUnreported
		})
		problems := []Problem{}
		for i := 0; i < len(rows); {
			service, missing, total := rows[i].Service, [2][]string{}, [2]int64{}
			for ; i < len(rows) && rows[i].Service == service; i++ {
				kind := 0
				if rows[i].Unreported {
					kind = 1
				}
				missing[kind] = append(missing[kind], fmt.Sprintf("%s (%d)", rows[i].Subject, rows[i].Uses))
				total[kind] += rows[i].Uses
			}
			parts := []string{}
			if total[1] > 0 {
				parts = append(parts, fmt.Sprintf("Amount %s, %d times: %s", unreportedCostReason, total[1], strings.Join(missing[1], ", ")))
			}
			if total[0] > 0 {
				parts = append(parts, fmt.Sprintf("No price, %d times: %s. price_add saves one; effectiveFrom may be earlier, so it covers these too", total[0], strings.Join(missing[0], ", ")))
			}
			problem := Problem{Cause: paidCause + service, RefreshText: true,
				Text: fmt.Sprintf("The cost of %d paid uses of %s in the last %d days is incomplete. %s. The next daily run without a gap closes this.",
					total[0]+total[1], service, paidGapDays, strings.Join(parts, ". "))}
			problems = append(problems, problem)
			if _, err := q.db().ProblemOpenGet(q.ctx(), problem.Cause); err == nil {
				if err := problemRaise(q, "paid-check", problem); err != nil {
					return err
				}
			}
		}
		return problemsSet(q, "paid-check", "^"+paidCause, problems)
	})
}

// connectionsSpend: what each connection used in the last days, by its name.
func connectionsSpend(q *Request) (func(name string) contract.ConnectionSpend, error) {
	var rows []db.ConnectionsSpendRow
	err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
		rows, err = q.db().ConnectionsSpend(q.ctx(), time.Now().AddDate(0, 0, -paidSpendDays))
		return err
	})
	if err != nil {
		return nil, err
	}
	return func(name string) contract.ConnectionSpend {
		out := contract.ConnectionSpend{Basis: contract.ResourceBasisMeasured, Days: paidSpendDays, Amounts: []contract.ConnectionAmount{}, Cost: []contract.CostFigure{}}
		figures := []contract.CostFigure{}
		for _, r := range rows {
			if r.Connection != name {
				continue
			}
			if r.Unit != "" {
				if n := len(out.Amounts); n > 0 && out.Amounts[n-1].Unit == r.Unit {
					out.Amounts[n-1].Amount += r.Amount
				} else {
					out.Amounts = append(out.Amounts, contract.ConnectionAmount{Unit: r.Unit, Amount: r.Amount})
				}
			}
			if r.CostCurrency != nil && r.CostBasis != nil {
				figures = append(figures, contract.CostFigure{Value: &r.Money, Currency: r.CostCurrency, Basis: contract.ResourceBasis(*r.CostBasis)})
			}
			for reason, n := range map[string]int64{unreportedCostReason: r.Unreported, unavailableCostReason: r.Unpriced} {
				if n > 0 {
					figures = append(figures, contract.CostFigure{Basis: contract.ResourceBasisUnavailable, Usages: &n, Reason: &reason})
				}
			}
		}
		if len(figures) > 0 {
			out.Cost = mergeCostFigures([]resourceLeafRow{{Costs: figures}})
			if len(out.Amounts) == 0 {
				out.Basis = contract.ResourceBasisUnavailable
			}
		}
		return out
	}, nil
}
