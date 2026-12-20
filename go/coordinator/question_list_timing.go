package main

import (
	"context"
	"strconv"
	"time"

	"fleet/obs"
)

type questionListPhase int

const (
	questionListRows questionListPhase = iota
	questionListEligibility
	questionListDeliveryContext
	questionListPublicationObservation
	questionListActiveLinkedExecutions
	questionListPhaseCount
)

const questionListLinkedExecutionsPrefix = "fleet.questions.active_linked_executions"

var questionListPhaseAttrs = [questionListPhaseCount]string{
	questionListRows:                   "fleet.questions.rows_us",
	questionListEligibility:            "fleet.questions.eligibility_us",
	questionListDeliveryContext:        "fleet.questions.delivery_context_us",
	questionListPublicationObservation: "fleet.questions.publication_observation_us",
	questionListActiveLinkedExecutions: questionListLinkedExecutionsPrefix + "_us",
}

type questionListTiming struct {
	phases [questionListPhaseCount]struct {
		elapsed  time.Duration
		measured bool
	}
	linkedHits, linkedMisses, linkedErrors int
}

func (t *questionListTiming) start(phase questionListPhase) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		t.phases[phase].elapsed += time.Since(start)
		t.phases[phase].measured = true
	}
}

func (t *questionListTiming) startActiveLinkedExecutions() func(bool, error) {
	if t == nil {
		return func(bool, error) {}
	}
	finish := t.start(questionListActiveLinkedExecutions)
	return func(active bool, err error) {
		finish()
		switch {
		case err != nil:
			t.linkedErrors++
		case active:
			t.linkedHits++
		default:
			t.linkedMisses++
		}
	}
}

func (t *questionListTiming) report(span *obs.Span) {
	for phase, attr := range questionListPhaseAttrs {
		if sample := t.phases[phase]; sample.measured {
			span.Set(attr, strconv.FormatInt(sample.elapsed.Microseconds(), 10))
		}
	}
	if count := t.linkedHits + t.linkedMisses + t.linkedErrors; count != 0 {
		span.Set(questionListLinkedExecutionsPrefix+"_count", strconv.Itoa(count))
		span.Set(questionListLinkedExecutionsPrefix+"_hits", strconv.Itoa(t.linkedHits))
		span.Set(questionListLinkedExecutionsPrefix+"_misses", strconv.Itoa(t.linkedMisses))
		span.Set(questionListLinkedExecutionsPrefix+"_errors", strconv.Itoa(t.linkedErrors))
	}
}

// A traced request retains its timings through all read attempts and reports them once.
func readQuestionsList(ctx context.Context, store *Store, q *Request, run func(*Request) error) error {
	if span := obs.From(ctx); span != nil {
		q.questionListTiming = new(questionListTiming)
		defer q.questionListTiming.report(span)
	}
	return store.Read(ctx, q, run)
}
