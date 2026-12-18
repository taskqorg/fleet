package main

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestRequiredReservationIntentPrototype(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	_, _, run := seedWriterTask(t, e, "intent fixture", "deliver")
	base := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: "fleet", Name: "candidate.bundle", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/x-git-bundle", Scope: "prod", Role: "original", Required: true}
	register := func(in requiredReservationIntent, rollback bool) (bool, error) {
		var created bool
		err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			var err error
			created, err = registerRequiredReservationIntent(q, in)
			if err != nil {
				return err
			}
			if rollback {
				return errors.New("rollback fixture")
			}
			return nil
		})
		return created, err
	}
	created, err := register(base, false)
	if err != nil || !created {
		t.Fatalf("first registration: created=%v err=%v", created, err)
	}
	created, err = register(base, false)
	if err != nil || created {
		t.Fatalf("identical replay: created=%v err=%v", created, err)
	}
	changed := base
	changed.Hash = strings.Repeat("b", 64)
	if _, err = register(changed, false); err == nil {
		t.Fatal("changed receipt accepted")
	}
	rolled := base
	rolled.ArtifactID = newID()
	if _, err = register(rolled, true); err == nil {
		t.Fatal("rollback did not return error")
	}
	created, err = register(rolled, false)
	if err != nil || !created {
		t.Fatalf("registration after rollback: created=%v err=%v", created, err)
	}
	// A fake network failure happens only after the transaction committed. A
	// retry must reuse the same durable identity; this does not exercise S3 or
	// the real host route, which are intentionally not wired in this prototype.
	inFlight := base
	inFlight.ArtifactID = newID()
	attempt := func(failNetwork bool) error {
		if _, err := register(inFlight, false); err != nil {
			return err
		}
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM required_reservation_intent WHERE artifact_id=$1`, inFlight.ArtifactID).Scan(&n); err != nil || n != 1 {
			return errors.New("intent not visible before network")
		}
		if failNetwork {
			return errors.New("simulated network refusal")
		}
		return nil
	}
	if err := attempt(true); err == nil {
		t.Fatal("network failure missing")
	}
	if err := attempt(false); err != nil {
		t.Fatalf("retry after network failure: %v", err)
	}
	concurrent := base
	concurrent.ArtifactID = newID()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var createdCount int
	var errs [2]error
	var flags [2]bool
	for i := range 2 {
		wg.Add(1)
		go func(i int) { defer wg.Done(); <-start; flags[i], errs[i] = register(concurrent, false) }(i)
	}
	close(start)
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("concurrent %d: %v", i, errs[i])
		}
		if flags[i] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("concurrent first receipts = %d", createdCount)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM required_reservation_intent WHERE artifact_id=ANY($1::text[])`, []string{base.ArtifactID, rolled.ArtifactID, concurrent.ArtifactID}).Scan(&count); err != nil || count != 3 {
		t.Fatalf("durable receipt count=%d err=%v", count, err)
	}
}
