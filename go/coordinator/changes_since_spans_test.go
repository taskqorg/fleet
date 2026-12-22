package main

import (
	"context"
	"errors"
	"testing"

	"fleet/obs"
)

// A slow phase shows as its own span; server time outside phase spans is the surrounding handling.
func TestObservePhaseSpan(t *testing.T) {
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })
	ctx, root := obs.Start(context.Background(), "root", obs.KindServer)
	if err := observePhase(ctx, "changes_since.read", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("fixture")
	if err := observePhase(ctx, "changes_since.head", func(context.Context) error { return boom }); err != boom {
		t.Fatal("phase must return the error unchanged")
	}
	setHTTPSpanAttr(ctx, "fleet.changes_since.mode", "head")
	root.End(nil)
	if len(spans) != 3 {
		t.Fatalf("want 2 phase spans and the root, got %d", len(spans))
	}
	read, head := spans[0], spans[1]
	if read.Name != "changes_since.read" || read.ParentSpanID != root.SpanID || read.Kind != obs.KindInternal ||
		read.Outcome != obs.OK {
		t.Fatalf("slow phase span: %+v", read)
	}
	if head.Outcome == obs.OK || root.Attrs["fleet.changes_since.mode"] != "head" || len(root.Attrs) != 1 {
		t.Fatalf("error phase or attrs: %+v %+v", head, root.Attrs)
	}
}
