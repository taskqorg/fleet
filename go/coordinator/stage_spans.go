package main

import (
	"context"

	"fleet/obs"
)

// stageSpansKey marks a request whose every stage records a child span: each statement, each entity lock wait and the
// post-commit hooks. Opt-in per route, so the cost stays with the route whose time was not explained (T-FLT-1270).
type stageSpansKey struct{}

func stageSpansOn(ctx context.Context) bool { return ctx.Value(stageSpansKey{}) == true && obs.From(ctx) != nil }

// stageSpans turns the stage spans on for q and starts the named stage. The returned end closes it and restores the
// parent, so later stages are siblings. Without a request span it does nothing.
func stageSpans(q *Request, name string) (end func(error)) {
	if q == nil || q.r == nil || obs.From(q.r.Context()) == nil {
		return func(error) {}
	}
	parent := q.r.WithContext(context.WithValue(q.r.Context(), stageSpansKey{}, true))
	ctx, span := obs.Start(parent.Context(), name, obs.KindInternal)
	q.r = parent.WithContext(ctx)
	return func(err error) {
		span.End(err)
		q.r = parent
	}
}
