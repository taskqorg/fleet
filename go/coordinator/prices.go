package main

// The price table (docs/designs/fleet-analytics.md, Price table): what one unit of a model or connection tool costs, from
// one source, on one date. Append-only. Usage times a price entry gives an estimated cost; no entry gives unavailable.

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// priceUnit: the four token kinds, each per token. A prefix names a rate of its own: requests above the long-context limit
// (fleet_long_context), one kind of input or output, or a cache kept for 5 minutes or 12 hours.
var priceUnit = regexp.MustCompile(`^(text_|image_|audio_|video_|12h_|5m_)?(long_)?(input|output|cache_read|cache_write)_tokens$`)

func priceView(r db.PriceEntry) contract.PriceEntry {
	price, _ := strconv.ParseFloat(r.Price, 64)
	return contract.PriceEntry{Id: r.ID, Subject: r.Subject, Unit: r.Unit, Price: price, Currency: r.Currency, Source: r.Source,
		SourceRef: r.SourceRef, ObservedAt: r.ObservedAt.UnixMilli(), EffectiveFrom: r.EffectiveFrom.UnixMilli(), CreatedBy: r.CreatedBy}
}

// priceAdd: one entry. subject is a resolved model ID or <connection>/<tool>; unit a token unit or the tool's catalogue
// unit; effectiveFrom defaults to observedAt, which defaults to now, and may be earlier so a price covers past work.
func priceAdd(q *Request, b *contract.PriceAddRequest) (contract.PriceEntry, error) {
	var none contract.PriceEntry
	subject, unit := b.Subject, b.Unit
	if subject == "" || len([]rune(subject)) > 200 {
		return none, fail(400, "Expected subject")
	}
	if strings.HasSuffix(subject, "-latest") {
		return none, fail(400, "subject is a resolved model ID, never an alias")
	}
	if unit == "" || len([]rune(unit)) > 80 {
		return none, fail(400, "Expected unit")
	}
	// <connection>/<tool> when the connection exists (its tool must exist and the unit is its catalogue unit); otherwise
	// a model ID, which may itself contain a slash, priced in a token unit.
	conn, tool, isTool := strings.Cut(subject, "/")
	provider, found := "", false
	if isTool {
		var err error
		if provider, found, err = connectionProvider(q, conn); err != nil {
			return none, err
		}
	}
	if found {
		want := gatewayProviders[provider].Tools[tool].Unit
		if want == "" {
			return none, fail(400, "Connection "+conn+" has no tool "+tool)
		}
		if want != unit && unit != paidCapUnitMaxPerCall {
			return none, fail(400, "The unit of "+subject+" is "+want+" (or "+paidCapUnitMaxPerCall+")")
		}
	} else if !priceUnit.MatchString(unit) {
		return none, fail(400, "A model's unit is input_tokens, output_tokens, cache_read_tokens or cache_write_tokens, with the prefix long_, text_, image_, audio_, video_, 5m_ or 12h_ for a rate of its own")
	}
	if b.Price < 0 {
		return none, fail(400, "Expected price, a number >= 0")
	}
	if !currencyCode.MatchString(b.Currency) {
		return none, fail(400, "currency is an ISO 4217 code such as USD")
	}
	if !inList([]string{"vendor", "snapshot", "owner"}, b.Source) {
		return none, fail(400, "source is vendor, snapshot or owner")
	}
	observed := time.Now()
	if b.ObservedAt != nil {
		observed = time.UnixMilli(*b.ObservedAt)
	}
	effective := observed
	if b.EffectiveFrom != nil {
		effective = time.UnixMilli(*b.EffectiveFrom)
	}
	by := actor(q, "operator")
	var r db.PriceEntry
	err := q.app.store.Write(q.ctx(), q, nil, func(q *Request) (err error) {
		r, err = q.db().PriceInsert(q.ctx(), db.PriceInsertParams{ID: newID(), Subject: subject, Unit: unit,
			Price: strconv.FormatFloat(b.Price, 'f', -1, 64), Currency: b.Currency, Source: b.Source, SourceRef: b.SourceRef,
			ObservedAt: observed, EffectiveFrom: effective, CreatedBy: &by})
		return err
	})
	if err != nil {
		return none, err
	}
	return priceView(r), nil
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// connectionProvider: the provider of the API connection name, found false when there is none.
func connectionProvider(q *Request, name string) (string, bool, error) {
	var p string
	err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
		p, err = q.db().PriceConnectionProvider(q.ctx(), "connection:"+name)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return p, err == nil, err
}

func pricesList(q *Request, b *contract.PricesListRequest) (contract.PricesListReply, error) {
	out := contract.PricesListReply{Prices: []contract.PriceEntry{}}
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		rs, err := q.db().PricesList(q.ctx(), deref(b.Subject))
		for _, r := range rs {
			out.Prices = append(out.Prices, priceView(r))
		}
		return err
	})
	return out, err
}

func init() {
	op("price_add", priceAdd)
	op("prices_list", pricesList)
}
