package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/obs"
)

func assertQuestionListTiming(t *testing.T, span *obs.Span, expected ...string) {
	t.Helper()
	var measured []string
	for key, val := range span.Attrs {
		if !strings.HasPrefix(key, "fleet.questions.") || key == "fleet.questions.read" ||
			key == "fleet.questions.include_eligibility" {
			continue
		}
		us, err := strconv.ParseInt(val, 10, 64)
		if !slices.Contains(expected, key) || err != nil || us < 0 {
			t.Errorf("unexpected timing attribute %q=%q", key, val)
		}
		measured = append(measured, key)
	}
	slices.Sort(expected)
	slices.Sort(measured)
	if !slices.Equal(measured, expected) {
		t.Fatalf("measured phases = %v, want %v", measured, expected)
	}
}

// questionListTiming keeps every read attempt's phases and reports each phase once, summed, with the counts of the
// linked-execution reads and the generic stall reads; a phase never measured is not reported.
func TestQuestionListTimingReport(t *testing.T) {
	timing := new(questionListTiming)
	for _, attempt := range []time.Duration{20 * time.Millisecond, 2 * time.Millisecond} {
		timing.record(questionListRows, attempt)
		timing.record(questionListGenericStallObserve, time.Millisecond)
	}
	timing.record(questionListGenericStallRetry, time.Millisecond)
	for _, r := range []struct {
		active bool
		err    error
	}{{true, nil}, {false, nil}, {false, errors.New("invented")}} {
		timing.startActiveLinkedExecutions()(r.active, r.err)
	}
	_, span := obs.Start(context.Background(), "questions_list", "server")
	timing.report(span)
	for key, want := range map[string]string{
		"fleet.questions.rows_us":                         "22000",
		"fleet.questions.generic_stall_observe_us":        "2000",
		"fleet.questions.generic_stall_observe_count":     "2",
		"fleet.questions.generic_stall_retry_count":       "1",
		"fleet.questions.active_linked_executions_count":  "3",
		"fleet.questions.active_linked_executions_hits":   "1",
		"fleet.questions.active_linked_executions_misses": "1",
		"fleet.questions.active_linked_executions_errors": "1",
		"fleet.questions.eligibility_us":                  "",
		"fleet.questions.delivery_context_us":             "",
	} {
		if got := span.Attrs[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}
