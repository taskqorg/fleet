package main

import (
	"context"
	"fleet/obs"
	"testing"
)

func TestBudgetCountTraceContainsNoPayload(t *testing.T) {
	e := openTestCoordinator(t, false)
	previousStore := spanStore
	spanStore = &obs.ClickHouse{}
	t.Cleanup(func() { spanStore = previousStore })
	ctx, parent := obs.Start(e.ctx, "fixture.parent", obs.KindInternal)
	var got []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "task.budget.count-live" || s.Name == "task.budget.count-automatic" {
			got = append(got, s)
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	err := e.app.store.Read(ctx, nil, func(q *Request) error {
		if _, err := taskRunBudgetCount(q, "private-task-marker", false); err != nil {
			return err
		}
		_, err := taskRunBudgetCount(q, "private-task-marker", true)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want two spans, got %d", len(got))
	}
	for _, s := range got {
		if s.TraceID != parent.TraceID || s.ParentSpanID != parent.SpanID || len(s.Attrs) != 0 || s.TaskID != nil {
			t.Fatalf("unexpected span context or payload: %+v", s)
		}
	}
}

func TestCIAdmissionTraceEnabledAndDisabled(t *testing.T) {
	previousStore := spanStore
	defer func() { spanStore = previousStore; obs.SetSink(nil) }()
	var seen []string
	obs.SetSink(func(s *obs.Span) { seen = append(seen, s.Name) })
	ctx, parent := obs.Start(context.Background(), "test-parent", obs.KindInternal)
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"off", false}, {"on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			seen = nil
			spanStore = nil
			if tc.enabled {
				spanStore = &obs.ClickHouse{}
			}
			for _, name := range []string{"delivery.recovery.readiness", "delivery.recovery.submit-rung", "task.budget.count-live", "task.budget.count-automatic"} {
				span := startCIAdmissionSpan(ctx, name)
				if tc.enabled && (span == nil || span.ParentSpanID != parent.SpanID || span.TraceID != parent.TraceID || len(span.Attrs) != 0) {
					t.Fatalf("invalid span %s: %+v", name, span)
				}
				if !tc.enabled && span != nil {
					t.Fatalf("disabled telemetry produced span %s", name)
				}
				span.End(nil)
			}
			if tc.enabled && len(seen) != 4 || !tc.enabled && len(seen) != 0 {
				t.Fatalf("spans=%v enabled=%t", seen, tc.enabled)
			}
		})
	}
}
