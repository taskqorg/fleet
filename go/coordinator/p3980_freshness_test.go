package main

import (
	"context"
	"fleet/coordinator/db"
	"fmt"
	"testing"
	"time"
)

func TestP3980LegacyWriteDoesNotProveFreshness(t *testing.T) {
	now := time.Now().UTC()
	proof := db.TaskDeliveryResult{Proof: []byte(`{"stage":"mq_wait"}`), StageSince: now}
	if deliveryProofObservationFresh(now, proof) {
		t.Fatal("recent database write falsely proved source freshness")
	}
	proof.Proof = []byte(`{"stage":"mq_wait","observationAt":"` + now.Add(-48*time.Hour).Format(time.RFC3339Nano) + `"}`)
	if deliveryProofObservationFresh(now, proof) {
		t.Fatal("stale source observation reported fresh")
	}
	proof.Proof = []byte(`{"stage":"mq_wait","observationAt":"` + now.Format(time.RFC3339Nano) + `"}`)
	if !deliveryProofObservationFresh(now, proof) {
		t.Fatal("current source observation not fresh")
	}
}

// A cache hit preserves the actual source request's start rather than inventing
// a new one when the caller reads a cached reply.
func TestP3980CachedReadRetainsSourceStart(t *testing.T) {
	key := "p3980-cache-" + newID()
	sourceStart := time.Now().Add(-2 * time.Minute)
	githubMu.Lock()
	githubCache[key] = githubCached{at: time.Now(), startedAt: sourceStart, body: []byte("pending A")}
	githubMu.Unlock()
	t.Cleanup(func() { githubMu.Lock(); delete(githubCache, key); githubMu.Unlock() })
	var got time.Time
	ctx := context.WithValue(context.Background(), forgeStartedAtKey{}, &got)
	b, err := githubOnce(ctx, key, time.Minute, func() ([]byte, error) { return nil, fmt.Errorf("unexpected fetch") }, func(error) bool { return true })
	if err != nil || string(b) != "pending A" || !got.Equal(sourceStart) {
		t.Fatalf("cached source start: got=%v want=%v body=%q err=%v", got, sourceStart, b, err)
	}
}
