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
	questionListGenericStallObserve
	questionListGenericStallRetry
	questionListGenericStallPendingBeforeLinked
	questionListGenericStallPendingAuthority
	questionListPhaseCount
)

const (
	questionListLinkedExecutionsPrefix    = "fleet.questions.active_linked_executions"
	questionListGenericStallObservePrefix = "fleet.questions.generic_stall_observe"
	questionListGenericStallRetryPrefix   = "fleet.questions.generic_stall_retry"
)

var questionListPhaseAttrs = [questionListPhaseCount]string{
	questionListRows:                            "fleet.questions.rows_us",
	questionListEligibility:                     "fleet.questions.eligibility_us",
	questionListDeliveryContext:                 "fleet.questions.delivery_context_us",
	questionListPublicationObservation:          "fleet.questions.publication_observation_us",
	questionListActiveLinkedExecutions:          questionListLinkedExecutionsPrefix + "_us",
	questionListGenericStallObserve:             questionListGenericStallObservePrefix + "_us",
	questionListGenericStallRetry:               questionListGenericStallRetryPrefix + "_us",
	questionListGenericStallPendingBeforeLinked: "fleet.questions.generic_stall_pending_before_linked_us",
	questionListGenericStallPendingAuthority:    "fleet.questions.generic_stall_pending_authority_us",
}

type questionListTiming struct {
	phases [questionListPhaseCount]struct {
		elapsed time.Duration
		count   int
	}
	linkedHits, linkedMisses, linkedErrors int
}

func (t *questionListTiming) start(phase questionListPhase) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		t.record(phase, time.Since(start))
	}
}

func (t *questionListTiming) record(phase questionListPhase, elapsed time.Duration) {
	t.phases[phase].elapsed += elapsed
	t.phases[phase].count++
}

func (q *Request) startQuestionListGenericStall(phase questionListPhase) func() {
	if q.questionListTiming == nil || !q.ownerStallRetryPreview {
		return func() {}
	}
	if _, registered := txLockStates.Load(q.tx); !registered || txWrites(q.tx) {
		return func() {}
	}
	return q.questionListTiming.start(phase)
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
		if sample := t.phases[phase]; sample.count != 0 {
			span.Set(attr, strconv.FormatInt(sample.elapsed.Microseconds(), 10))
		}
	}
	if count := t.linkedHits + t.linkedMisses + t.linkedErrors; count != 0 {
		span.Set(questionListLinkedExecutionsPrefix+"_count", strconv.Itoa(count))
		span.Set(questionListLinkedExecutionsPrefix+"_hits", strconv.Itoa(t.linkedHits))
		span.Set(questionListLinkedExecutionsPrefix+"_misses", strconv.Itoa(t.linkedMisses))
		span.Set(questionListLinkedExecutionsPrefix+"_errors", strconv.Itoa(t.linkedErrors))
	}
	if count := t.phases[questionListGenericStallObserve].count; count != 0 {
		span.Set(questionListGenericStallObservePrefix+"_count", strconv.Itoa(count))
	}
	if count := t.phases[questionListGenericStallRetry].count; count != 0 {
		span.Set(questionListGenericStallRetryPrefix+"_count", strconv.Itoa(count))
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
