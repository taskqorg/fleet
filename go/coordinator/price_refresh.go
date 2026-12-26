package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

type providerObservation struct {
	result contract.PriceRefreshProvider
	rates  []contract.PriceRefreshChange
}

type providerFetcher func(context.Context, string) (string, error)

func priceRefresh(q *Request, b *contract.PriceRefreshRequest) (contract.PriceRefreshReply, error) {
	return priceRefreshWith(q, b, fetchProviderPrice, time.Now)
}

func priceRefreshWith(q *Request, b *contract.PriceRefreshRequest, fetch providerFetcher, clock func() time.Time) (contract.PriceRefreshReply, error) {
	var out contract.PriceRefreshReply
	if b.PlanId != nil {
		if id, err := hex.DecodeString(*b.PlanId); err != nil || len(id) != sha256.Size {
			return out, fail(400, "Expected the planId from a pricing preview")
		}
	}
	observations, err := readProviderPrices(q.ctx(), q.app, fetch, clock)
	if err != nil {
		return out, err
	}
	compare := func(q *Request) (err error) {
		// Recheck the director's authority in the same transaction as the catalog snapshot and any writes.
		if err := authorizeOp(q, "price_refresh"); err != nil {
			return err
		}
		saved, err := q.db().PriceEntries(q.ctx())
		if err != nil {
			return err
		}
		out, err = proposePrices(observations, saved)
		if err != nil || b.PlanId == nil {
			return err
		}
		if *b.PlanId != out.PlanId {
			return fail(409, "Pricing preview changed or was already applied. Get a fresh preview")
		}
		return appendPrices(q, &out)
	}
	if b.PlanId == nil {
		err := q.app.store.Read(q.ctx(), q, compare)
		return out, err
	}
	// price_add shares this lock. Fetches finish before taking it and no outside call runs inside it.
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, compare)
	return out, err
}

// pricePass is price_refresh as Fleet's own daily job. It saves only what needs no judgement: the price of a model that has
// none. A changed price or a zero waits for a person in the provider's one Problem, which also names what the page leaves
// open. Usage without a price is the daily paid check's (paid.go).
func pricePass(ctx context.Context, a *App, fetch providerFetcher, clock func() time.Time) error {
	observations, err := readProviderPrices(ctx, a, fetch, clock)
	if err != nil {
		return err
	}
	// One model per transaction: its first prices mark every earlier run (execution_spend_on_price).
	more := false
	save := func(q *Request) error {
		more = false
		saved, err := q.db().PriceEntries(q.ctx())
		if err != nil {
			return err
		}
		known := map[priceKey]bool{}
		for _, entry := range saved {
			known[priceKey{entry.Subject, entry.Unit}] = true
		}
		out, err := proposePrices(observations, saved)
		if err != nil {
			return err
		}
		held, subject := make([][]contract.PriceRefreshChange, len(out.Providers)), ""
		for i := range out.Providers {
			p := &out.Providers[i]
			changes := p.Changes
			p.Changes = nil
			for _, c := range changes {
				if c.Price <= 0 || known[priceKey{c.Subject, c.Unit}] {
					held[i] = append(held[i], c)
				} else if subject == "" || subject == c.Subject {
					subject = c.Subject
					p.Changes = append(p.Changes, c)
				} else {
					more = true
				}
			}
		}
		if err := appendPrices(q, &out); err != nil || more {
			return err
		}
		problems := []Problem{}
		unverified := map[string]bool{}
		for i, p := range out.Providers {
			problem, err := priceProblem(q, p, observations[i].rates, held[i], unverified)
			if err != nil {
				return err
			}
			if problem != nil {
				problems = append(problems, *problem)
			}
		}
		return problemsSetObserved(q, "price-refresh", "^"+priceCause, problems, unverified)
	}
	for {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, save); err != nil || !more {
			return err
		}
	}
}

// priceProblemData, by model, unit, page price and saved entry: from when a waiting change applies (the published date, else
// when it was first seen), whenever it is saved.
type priceProblemData struct {
	Seen map[string]int64 `json:"seen"`
}

func priceProblem(q *Request, p contract.PriceRefreshProvider, read, held []contract.PriceRefreshChange, unverified map[string]bool) (*Problem, error) {
	cause := priceCause + strings.ReplaceAll(strings.ToLower(p.Provider), " ", "-")
	var before priceProblemData
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	} else if err == nil {
		if err := json.Unmarshal(open.Data, &before); err != nil {
			return nil, err
		}
	}
	now := priceProblemData{Seen: map[string]int64{}}
	answered := map[string]bool{}
	for _, r := range read {
		answered[r.Subject+" "+r.Unit] = true
	}
	for key, at := range before.Seen {
		if f := strings.Fields(key); len(f) > 1 && !answered[f[0]+" "+f[1]] {
			now.Seen[key] = at // the page did not answer for it today
			unverified[cause] = true
		}
	}
	parts := p.Gaps
	if len(parts) > 0 {
		parts = append([]string{"The page does not confirm every price; the saved prices stay in use"}, parts...)
	}
	waiting, added := []string{}, false
	for _, c := range held {
		old, entry := "none", ""
		if c.Previous != nil {
			old, entry = priceText(c.Previous.Price)+" "+c.Previous.Currency, c.Previous.Id
		}
		key := fmt.Sprintf("%s %s %s %s", c.Subject, c.Unit, priceText(c.Price), entry)
		at, ok := before.Seen[key]
		if c.EffectiveFrom != nil {
			at = *c.EffectiveFrom
		} else if !ok {
			at = p.ObservedAt
		}
		if c.Previous != nil {
			at = max(at, c.Previous.EffectiveFrom) // an earlier entry would never apply
		}
		now.Seen[key] = at
		added = added || !ok
		waiting = append(waiting, fmt.Sprintf("%s %s: saved %s, page %s %s, effectiveFrom %d (%s)", c.Subject, c.Unit, old,
			priceText(c.Price), c.Currency, at, time.UnixMilli(at).UTC().Format("2006-01-02 15:04 UTC")))
	}
	if len(waiting) > 0 {
		parts = append(parts, "Not saved, because the page shows another price than the saved one, or zero (per token): "+strings.Join(waiting, "; ")+
			fmt.Sprintf(`. If the page is right, save each with price_add {subject, unit, price, currency, source: "vendor", sourceRef: %q, effectiveFrom} and these values`, p.SourceUrl))
	}
	if len(parts) == 0 {
		return nil, nil
	}
	parts = append(parts, `This Problem stays while a reason remains; closed by hand, it comes back with the next daily run. There are two ways to end it: save the right price with price_add, or, when the page is wrong or the difference is wanted, snooze it with a date: problem_update {id, phase: "snoozed", snoozedUntil}. Another price difference ends the snooze at once`)
	problem := &Problem{Cause: cause, RefreshText: true, Data: now,
		Text: fmt.Sprintf("%s prices need a look (%s). %s.", p.Provider, p.SourceUrl, strings.Join(parts, ". "))}
	if open.Phase == "snoozed" && added {
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: open.ID, Phase: ptr("new"), WakeOwner: true}); err != nil {
			return nil, err
		}
	}
	if open.ID != "" { // problemsSet leaves an open Problem as it is: its text, and that it was seen again
		return problem, problemRaise(q, "price-refresh", *problem)
	}
	return problem, nil
}

const priceModelDays = 14

// readProviderPrices reads every official page once, outside any transaction.
func readProviderPrices(ctx context.Context, a *App, fetch providerFetcher, clock func() time.Time) ([]providerObservation, error) {
	var ran []string // models
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ran, err = q.db().PriceModels(q.ctx(), clock().AddDate(0, 0, -priceModelDays))
		return err
	}); err != nil {
		return nil, err
	}
	observations := make([]providerObservation, 0, len(providerPriceSources))
	for _, source := range providerPriceSources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := fetch(ctx, source.document)
		at := clock()
		o := providerObservation{result: contract.PriceRefreshProvider{
			Provider: source.name, SourceUrl: source.url, ObservedAt: at.UnixMilli(),
			Gaps: []string{}, Changes: []contract.PriceRefreshChange{},
		}}
		if err != nil {
			o.result.Gaps = append(o.result.Gaps, "Official source unavailable: "+err.Error())
		} else {
			var gap string
			if o.rates, gap = source.parse(page, at, ran); gap != "" {
				o.result.Gaps = append(o.result.Gaps, gap)
			} else if len(o.rates) == 0 {
				o.result.Gaps = append(o.result.Gaps, "No rate could be read: the price format changed")
			}
			slices.SortFunc(o.rates, func(a, b contract.PriceRefreshChange) int {
				return cmp.Or(strings.Compare(a.Subject, b.Subject), strings.Compare(a.Unit, b.Unit), cmp.Compare(ms(a.EffectiveFrom), ms(b.EffectiveFrom)))
			})
		}
		observations = append(observations, o)
	}
	return observations, nil
}

// appendPrices saves the proposed changes, each with its audit entry.
func appendPrices(q *Request, out *contract.PriceRefreshReply) error {
	for _, p := range out.Providers {
		for _, change := range p.Changes {
			effective := p.ObservedAt
			if change.EffectiveFrom != nil {
				effective = *change.EffectiveFrom
			}
			by := actor(q, "fleet")
			entry, err := q.db().PriceInsert(q.ctx(), db.PriceInsertParams{
				ID: newID(), Subject: change.Subject, Unit: change.Unit, Price: strconv.FormatFloat(change.Price, 'f', -1, 64),
				Currency: change.Currency, Source: "vendor", SourceRef: &p.SourceUrl, CreatedBy: &by,
				ObservedAt: time.UnixMilli(p.ObservedAt), EffectiveFrom: time.UnixMilli(effective),
			})
			if err != nil {
				return err
			}
			view := priceView(entry)
			extra := auditExtra{Reason: "official provider pricing refresh"}
			if err := audit(q, "price:"+view.Id, "price", change.Previous, view, extra); err != nil {
				return err
			}
			out.Appended = append(out.Appended, view)
		}
	}
	return nil
}

type priceKey struct{ model, unit string }

func proposePrices(observations []providerObservation, saved []db.PriceEntry) (contract.PriceRefreshReply, error) {
	out := contract.PriceRefreshReply{Providers: []contract.PriceRefreshProvider{}, Appended: []contract.PriceEntry{}}
	timeline := map[priceKey][]contract.PriceEntry{}
	for _, entry := range saved { // PriceEntries is ordered by effective_from DESC, seq DESC.
		key := priceKey{entry.Subject, entry.Unit}
		timeline[key] = append(timeline[key], priceView(entry))
	}
	for _, o := range observations {
		p := o.result
		p.Gaps = append([]string{}, p.Gaps...)
		proposed := map[priceKey]contract.PriceRefreshChange{}
		confirmedDates := map[priceKey]map[int64]bool{}
		for _, rate := range o.rates {
			key := priceKey{rate.Subject, rate.Unit}
			if confirmedDates[key] == nil {
				confirmedDates[key] = map[int64]bool{}
			}
			if rate.EffectiveFrom != nil {
				confirmedDates[key][*rate.EffectiveFrom] = true
			}
			entries := timeline[key]
			effective := p.ObservedAt
			if rate.EffectiveFrom != nil {
				effective = *rate.EffectiveFrom
			}
			for _, entry := range entries {
				if entry.EffectiveFrom <= effective {
					rate.Previous = &entry
					break
				}
			}
			if prior, ok := proposed[key]; ok && (rate.Previous == nil || rate.Previous.EffectiveFrom < p.ObservedAt) {
				// A change from this run precedes the dated rate. Compare to what will be active then.
				if sameRate(rate, prior.Price, prior.Currency) {
					p.Unchanged++
					continue
				}
			} else if rate.Previous != nil && sameRate(rate, rate.Previous.Price, rate.Previous.Currency) {
				p.Unchanged++
				continue
			}
			proposed[key] = rate
			p.Changes = append(p.Changes, rate)
		}
		for key := range confirmedDates {
			for _, entry := range timeline[key] {
				if entry.EffectiveFrom > p.ObservedAt && !confirmedDates[key][entry.EffectiveFrom] {
					p.Gaps = append(p.Gaps, key.model+" "+key.unit+": saved future entry "+entry.Id+" has no matching published date")
				}
			}
		}
		sort.Strings(p.Gaps)
		out.Providers = append(out.Providers, p)
	}
	// Bind the exact changes and gaps. Observation times are omitted so a fresh fetch can confirm the same plan.
	evidence := append([]contract.PriceRefreshProvider(nil), out.Providers...)
	for i := range evidence {
		evidence[i].ObservedAt = 0
	}
	payload, err := json.Marshal(evidence)
	if err != nil {
		return contract.PriceRefreshReply{}, err
	}
	digest := sha256.Sum256(payload)
	out.PlanId = hex.EncodeToString(digest[:])
	return out, nil
}

// sameRate compares amounts of money: digits beyond the twelfth are floating-point noise.
func sameRate(rate contract.PriceRefreshChange, price float64, currency string) bool {
	return priceText(rate.Price) == priceText(price) && rate.Currency == currency
}

func priceText(price float64) string {
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(price, 'g', 12, 64), 64)
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// repriceBatch: rows repriced in one transaction.
const repriceBatch = 200

// repricePass gives the spend rows that wait for it their cost: those a new price covers (execution_spend_on_price), and once
// every row that has a model or a connection cost and was priced before fleet_spend_items. It works outside the start, newest
// first, and queues the prepared project totals of each row to follow.
func repricePass(ctx context.Context, a *App) error {
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().SpendRepriceTokens(q.ctx())
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			if _, err := lockExecutionForTotals(q, id); err != nil {
				return err
			}
			return q.db().TotalsTokens(q.ctx(), id)
		}); err != nil {
			failed = errors.Join(failed, fmt.Errorf("tokens of %s: %w", id, err))
		}
	}
	batch, skip := int32(repriceBatch), []string{}
	for ctx.Err() == nil {
		ids = nil
		err := a.store.Write(ctx, nil, nil, func(q *Request) (err error) {
			if ids, err = q.db().SpendRepriceDue(q.ctx(), db.SpendRepriceDueParams{Skip: skip, Batch: batch}); err != nil || len(ids) == 0 {
				return err
			}
			if err := q.db().SpendReprice(q.ctx(), ids); err != nil {
				return err
			}
			return resourceSeedWork(q, ids, "source", nil, nil)
		})
		switch {
		case err == nil && len(ids) < int(batch):
			return failed
		case err == nil:
			batch = repriceBatch
		case len(ids) == 0:
			return errors.Join(failed, err)
		case len(ids) > 1: // one bad row must not hold the others: find it
			batch = int32(len(ids)+1) / 2
		default:
			failed = errors.Join(failed, fmt.Errorf("cost of %s: %w", ids[0], err))
			skip = append(skip, ids[0])
		}
	}
	return errors.Join(failed, ctx.Err())
}

const priceCause = "problem:prices:"

func init() {
	op("price_refresh", priceRefresh)
	onStart(func(ctx context.Context, a *App) {
		if _, production := productionAccount(); !production {
			return
		}
		every(ctx, "price-refresh", 24*time.Hour, func(ctx context.Context) error {
			return pricePass(ctx, a, fetchProviderPrice, time.Now)
		})
	})
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "spend-reprice", time.Minute, func(ctx context.Context) error { return repricePass(ctx, a) })
	})
}
