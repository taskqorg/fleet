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
	questionListPhaseCount
)

var questionListPhaseAttrs = [questionListPhaseCount]string{
	questionListRows:                   "fleet.questions.rows_us",
	questionListEligibility:            "fleet.questions.eligibility_us",
	questionListDeliveryContext:        "fleet.questions.delivery_context_us",
	questionListPublicationObservation: "fleet.questions.publication_observation_us",
}

type questionListTiming [questionListPhaseCount]struct {
	elapsed  time.Duration
	measured bool
}

func (t *questionListTiming) start(phase questionListPhase) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		t[phase].elapsed += time.Since(start)
		t[phase].measured = true
	}
}

func (t *questionListTiming) report(span *obs.Span) {
	for phase, attr := range questionListPhaseAttrs {
		if sample := t[phase]; sample.measured {
			span.Set(attr, strconv.FormatInt(sample.elapsed.Microseconds(), 10))
		}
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
