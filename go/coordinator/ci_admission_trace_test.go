package main

import (
	"context"
	"fleet/obs"
	"testing"
)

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
