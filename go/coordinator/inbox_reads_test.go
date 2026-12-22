package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

type deliveryPublicationTracer struct {
	t     *testing.T
	store *Store
	write func(*Request) error
}

func (p *deliveryPublicationTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.HasPrefix(data.SQL, "-- name: DeliveryTaskNewerChange ") {
		return ctx
	}
	// This is the real query, called synchronously. A separate transaction must
	// be able to take GLOBAL while the query is in progress.
	if err := p.store.Write(ctx, nil, nil, func(q *Request) error {
		locked, err := tryAdvisoryLock(q.ctx(), q.tx, GLOBAL)
		if err != nil {
			return err
		}
		if !locked {
			p.t.Error("GLOBAL is held during publication supersession read")
			return nil
		}
		if p.write != nil {
			write := p.write
			p.write = nil
			return write(q)
		}
		return nil
	}); err != nil {
		p.t.Error(err)
	}
	return ctx
}

func (*deliveryPublicationTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
