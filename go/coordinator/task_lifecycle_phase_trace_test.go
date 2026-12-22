package main

import (
	"context"
	"errors"
	"fmt"

	"reflect"

	"testing"
	"time"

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
				var wantAttrs map[string]string
				if names[i] == "run-budgets" {
					wantAttrs = map[string]string{
						"fleet.task_lifecycle.global_hold_ns":      "0",
						"fleet.task_lifecycle.global_hold_count":   "0",
						"fleet.task_lifecycle.global_hold_unknown": "0",
					}
				}
				if s.Name != "task-lifecycle."+names[i] || s.Kind != obs.KindInternal || s.ParentSpanID != parent.SpanID || s.TraceID != parent.TraceID || s.Outcome != obs.OK || s.ErrorClass != "" || !reflect.DeepEqual(s.Attrs, wantAttrs) || s.TaskID != nil || s.ProjectID != nil {
					t.Error(fmt.Sprintf("unexpected phase span %#v", s))
				}
			}
		})
	}
}

func TestTaskRunBudgetsGlobalHoldExcludesWait(t *testing.T) {
	oldStore := spanStore
	spanStore = &obs.ClickHouse{}
	t.Cleanup(func() { spanStore = oldStore; obs.SetSink(nil) })
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	ctx, pass := obs.Start(context.Background(), "pass.task-lifecycle-audit", obs.KindPass)

	queueArrival := time.Unix(100, 0)
	acquired := queueArrival.Add(8 * time.Second)
	recordTaskLifecycleGlobalHold(ctx, acquired, acquired.Add(time.Second), nil)
	if err := traceLifecyclePhase(ctx, taskAuditBlockers, func(ctx context.Context) error {
		recordTaskLifecycleGlobalHold(ctx, acquired, acquired.Add(time.Second), nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	settlementErr := errors.New("unconfirmed settlement")
	err := traceLifecyclePhase(ctx, taskAuditRunBudgets, func(ctx context.Context) error {
		if obs.From(ctx) != pass {
			t.Fatal("phase changed the parent span for nested work")
		}
		recordTaskLifecycleGlobalHold(ctx, acquired, acquired.Add(2*time.Millisecond), nil)
		recordTaskLifecycleGlobalHold(ctx, acquired.Add(time.Second), acquired.Add(time.Second+3*time.Millisecond), nil)
		recordTaskLifecycleGlobalHold(ctx, acquired.Add(2*time.Second), acquired.Add(3*time.Second), settlementErr)
		return settlementErr
	})
	if !errors.Is(err, settlementErr) {
		t.Fatalf("phase error = %v, want %v", err, settlementErr)
	}
	if len(spans) != 2 || spans[0].Attrs != nil {
		t.Fatalf("only the run-budget phase should have GLOBAL totals, spans = %v", spans)
	}
	want := map[string]string{
		"fleet.task_lifecycle.global_hold_ns":      "5000000",
		"fleet.task_lifecycle.global_hold_count":   "2",
		"fleet.task_lifecycle.global_hold_unknown": "1",
	}
	phase := spans[1]
	if phase.Name != "task-lifecycle.run-budgets" || phase.ParentSpanID != pass.SpanID ||
		phase.Outcome != obs.OK || phase.ErrorClass != "" || !reflect.DeepEqual(phase.Attrs, want) {
		t.Fatalf("run-budget phase recorded %#v, want attrs %v under %s", phase, want, pass.SpanID)
	}
}
