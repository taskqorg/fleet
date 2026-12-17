package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"fleet/obs"
)

func TestTaskLifecycleAuditPhaseTracing(t *testing.T) {
	oldStore := spanStore
	t.Cleanup(func() { spanStore = oldStore; obs.SetSink(nil) })
	for _, tc := range []struct {
		name                         string
		enabled, parent, backlogFail bool
	}{
		{"enabled", true, true, false}, {"disabled", false, true, false},
		{"no-parent", true, false, false}, {"backlog-failure", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spanStore = nil
			if tc.enabled {
				spanStore = &obs.ClickHouse{}
			}
			var spans []*obs.Span
			obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
			ctx := context.Background()
			var parent *obs.Span
			if tc.parent {
				ctx, parent = obs.Start(ctx, "fixture.parent", obs.KindInternal)
			}
			var order []int
			backlogErr, firstErr, secondErr := errors.New("backlog secret"), errors.New("first secret"), errors.New("second secret")
			backlog := func(context.Context) error {
				order = append(order, -1)
				if tc.backlogFail {
					return backlogErr
				}
				return nil
			}
			var phases [8]func(context.Context) error
			for i := range phases {
				i := i
				phases[i] = func(context.Context) error {
					order = append(order, i)
					if i == 1 {
						return firstErr
					}
					if i == 6 {
						return secondErr
					}
					return nil
				}
			}
			err := runTaskLifecycleAudit(ctx, backlog, phases)
			if tc.backlogFail {
				if !errors.Is(err, backlogErr) || !reflect.DeepEqual(order, []int{-1}) {
					t.Fatalf("backlog: order %v, error %v", order, err)
				}
			} else if !errors.Is(err, firstErr) || !errors.Is(err, secondErr) || !reflect.DeepEqual(order, []int{-1, 0, 1, 2, 3, 4, 5, 6, 7}) {
				t.Fatalf("phases: order %v, error %v", order, err)
			}
			names := []string{"terminal-link-backlog", "blockers", "automatic-deadlines", "liveness", "work-stalls", "wake-reconciliation", "closed-conversations", "design-pictures", "run-budgets"}
			if tc.backlogFail {
				names = names[:1]
			}
			if !tc.enabled || !tc.parent {
				names = nil
			}
			if len(spans) != len(names) {
				t.Fatalf("got %d spans, want %d", len(spans), len(names))
			}
			for i, s := range spans {
				if s.Name != "task-lifecycle."+names[i] || s.Kind != obs.KindInternal || s.ParentSpanID != parent.SpanID || s.TraceID != parent.TraceID || s.Outcome != obs.OK || s.ErrorClass != "" || len(s.Attrs) != 0 || s.TaskID != nil || s.ProjectID != nil {
					t.Error(fmt.Sprintf("unexpected phase span %#v", s))
				}
			}
		})
	}
}
