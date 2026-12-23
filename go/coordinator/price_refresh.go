package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
// open and the models that ran without a price.
func pricePass(ctx context.Context, a *App, fetch providerFetcher, clock func() time.Time) error {
	observations, err := readProviderPrices(ctx, a, fetch, clock)
	if err != nil {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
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
		held := make([][]contract.PriceRefreshChange, len(out.Providers))
		for i := range out.Providers {
			p := &out.Providers[i]
			changes := p.Changes
			p.Changes = nil
			for _, c := range changes {
				if c.Price > 0 && !known[priceKey{c.Subject, c.Unit}] {
					p.Changes = append(p.Changes, c)
				} else {
					held[i] = append(held[i], c)
				}
			}
		}
		if err := appendPrices(q, &out); err != nil {
			return err
		}
		models, err := priceModels(q, clock())
		if err != nil {
			return err
		}
		problems := []Problem{}
		for i, p := range out.Providers {
			problem, err := priceProblem(q, i, p, observations[i].rates, held[i], models)
			if err != nil {
				return err
			}
			if problem != nil {
				problems = append(problems, *problem)
			}
		}
		return problemsSet(q, "price-refresh", "^"+priceCause, problems)
	})
}

// priceProblemData, by model, unit, page price and saved entry: Seen, from when a waiting change applies (the published date,
// else when it was first seen), whenever it is saved; Listed, the pairs that the Problem's text shows; Answered, the pairs
// that stood in a Problem somebody closed as fixed: they are not reported again.
type priceProblemData struct {
	Seen     map[string]int64 `json:"seen"`
	Listed   []string         `json:"listed"`
	Answered map[string]bool  `json:"answered"`
}

func priceProblem(q *Request, i int, p contract.PriceRefreshProvider, read, held []contract.PriceRefreshChange, models []db.PriceModelsRow) (*Problem, error) {
	source := providerPriceSources[i]
	cause := priceCause + strings.ReplaceAll(strings.ToLower(p.Provider), " ", "-")
	var before priceProblemData
	last, err := q.db().ProblemLatest(q.ctx(), cause)
	open := err == nil && last.State == "open"
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	} else if err == nil {
		if err := json.Unmarshal(last.Data, &before); err != nil {
			return nil, err
		}
	}
	now := priceProblemData{Seen: map[string]int64{}, Listed: []string{}, Answered: map[string]bool{}}
	maps.Copy(now.Answered, before.Answered)
	if err == nil && !open {
		if deref(last.CloseReason) == "fixed" {
			for _, key := range before.Listed {
				now.Answered[key] = true
			}
		}
		before.Seen = nil
	}
	answered := map[string]bool{}
	for _, r := range read {
		answered[r.Subject+" "+r.Unit] = true
	}
	for key, at := range before.Seen {
		if f := strings.Fields(key); len(f) > 1 && !answered[f[0]+" "+f[1]] {
			now.Seen[key] = at // the page did not answer for it today
		}
	}
	parts := slices.DeleteFunc(p.Gaps, func(g string) bool { return g == source.outside || now.Answered[g] })
	for _, g := range parts {
		if strings.Contains(g, savedFuture) { // an entry cannot be taken back, so only an answer ends this
			now.Listed = append(now.Listed, g)
		}
	}
	if len(parts) > 0 {
		parts = append([]string{"The page does not confirm every price; the saved prices stay in use"}, parts...)
	}
	waiting := []string{}
	for _, c := range held {
		old, entry := "none", ""
		if c.Previous != nil {
			old, entry = priceText(c.Previous.Price)+" "+c.Previous.Currency, c.Previous.Id
		}
		key := fmt.Sprintf("%s %s %s %s", c.Subject, c.Unit, priceText(c.Price), entry)
		if now.Answered[key] {
			continue
		}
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
		now.Listed = append(now.Listed, key)
		waiting = append(waiting, fmt.Sprintf("%s %s: saved %s, page %s %s, effectiveFrom %d (%s)", c.Subject, c.Unit, old,
			priceText(c.Price), c.Currency, at, time.UnixMilli(at).UTC().Format("2006-01-02 15:04 UTC")))
	}
	if len(waiting) > 0 {
		parts = append(parts, "Not saved, because the page shows another price than the saved one, or zero (per token): "+strings.Join(waiting, "; ")+
			fmt.Sprintf(`. If the page is right, save each with price_add {subject, unit, price, currency, source: "vendor", sourceRef: %q, effectiveFrom} and these values. If the saved price is right, close this Problem as fixed: the same pair of prices is not reported again while that entry applies`, p.SourceUrl))
	}
	unpriced := []string{}
	for _, m := range models {
		if m.Ran && !m.Priced && strings.HasPrefix(m.Model, source.prefix) {
			unpriced = append(unpriced, m.Model)
		}
	}
	if len(unpriced) > 0 {
		parts = append(parts, fmt.Sprintf("Models that ran in the last %d days without an input and output price: %s. Their cost is unavailable until price_add gives them one", priceModelDays, strings.Join(unpriced, ", ")))
	}
	if len(parts) == 0 {
		return nil, nil
	}
	problem := &Problem{Cause: cause, RefreshText: true, Data: now,
		Text: fmt.Sprintf("%s prices need a look (%s). %s.", p.Provider, p.SourceUrl, strings.Join(parts, ". "))}
	if open { // problemsSet leaves an open Problem as it is: its text, and that it was seen again
		return problem, problemRaise(q, "price-refresh", *problem)
	}
	return problem, nil
}

const (
	priceModelDays = 14
	savedFuture    = ": saved future entry "
)

func priceModels(q *Request, now time.Time) ([]db.PriceModelsRow, error) {
	return q.db().PriceModels(q.ctx(), tsOf(new(now.AddDate(0, 0, -priceModelDays))))
}

// readProviderPrices reads every official page once, outside any transaction.
func readProviderPrices(ctx context.Context, a *App, fetch providerFetcher, clock func() time.Time) ([]providerObservation, error) {
	var models []db.PriceModelsRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		models, err = priceModels(q, clock())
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
			own := slices.DeleteFunc(slices.Clone(models), func(m db.PriceModelsRow) bool { return !strings.HasPrefix(m.Model, source.prefix) })
			if o.rates, o.result.Gaps = source.parse(page, at, own); len(o.rates) > 0 {
				o.result.Gaps = append(o.result.Gaps, source.outside)
			} else if len(o.result.Gaps) == 0 {
				o.result.Gaps = append(o.result.Gaps, "No rate could be read: the price format changed")
			}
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
			if change.EffectiveSourceUrl != nil {
				extra.Note = *change.EffectiveSourceUrl
			}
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
			if rate.Previous == nil && rate.EffectiveFrom == nil {
				initialCacheReadDate(&rate, p.ObservedAt)
			}
			proposed[key] = rate
			p.Changes = append(p.Changes, rate)
		}
		for key := range confirmedDates {
			for _, entry := range timeline[key] {
				if entry.EffectiveFrom > p.ObservedAt && !confirmedDates[key][entry.EffectiveFrom] {
					p.Gaps = append(p.Gaps, key.model+" "+key.unit+savedFuture+entry.Id+" has no matching published date")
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

func initialCacheReadDate(rate *contract.PriceRefreshChange, observed int64) {
	if rate.Unit != "cache_read_tokens" || rate.Price != 0.10/1e6 {
		return
	}
	var at time.Time
	switch rate.Subject {
	case "gpt-6.2-sol":
		at = time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
		rate.EffectiveSourceUrl = ptr("https://openai.com/index/introducing-gpt-6-2-astra-sol/")
	case "claude-sonnet-5-5":
		at = time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
		rate.EffectiveSourceUrl = ptr("https://www.anthropic.com/claude-sonnet-5-5")
	default:
		return
	}
	effective := at.UnixMilli()
	if effective > observed {
		rate.EffectiveSourceUrl = nil
		return
	}
	rate.EffectiveFrom = &effective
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
}
