package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

var errForcedRollback = errors.New("forced rollback")

func placementDefectOpen(t *testing.T, e *testCoordEnv, cause string) bool {
	t.Helper()
	var open bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, cause).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

func TestFleetPublisherWaitAndPlacementDefectRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, project = "invented-remote", "fleet"
	publisher := projectpublisher.Executor
	cause := defectProblemCause("host:"+host, RefusalHostForge)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "placement-defect", Problem{
			Cause: cause, Rule: "placement-defect", ProjectID: project, Text: "Invented stale forge refusal",
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.restorePlacementDefects(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.app.defectProducer.OpenedCauses("host:" + host); !slices.Equal(got, []string{cause}) {
		t.Fatalf("after restart, open placement causes = %v, want %s", got, cause)
	}

	run := &dispatchExecution{
		DirectedBy: ptr(testOwnerEmail),
		Dispatch:   &dispatchSpec{ProjectID: ptr(project), Harness: "codex", Host: ptr(host)},
		ProjectSnapshot: jsonBytes(doc{"settings": doc{
			"execution":    doc{"forge": true},
			"repos":        []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"environments": []doc{{"hostId": host, "checkoutPath": "/work/invented-remote"}},
		}}),
	}
	k := &dispatchContext{
		hosts: map[string]dispatchHost{
			host:      {ID: host, Holder: ptr(testOwnerEmail)},
			publisher: {ID: publisher},
		},
		caps: map[string][]string{
			host:      {projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)},
			publisher: {projectpublisher.Capability, projectpublisher.SourceCapability},
		},
		persistedSeen: map[string]float64{},
		updating:      map[string]string{},
		loads:         map[string]*hostLoadObservation{host: hostLoadFromContract(testPlacementLoad(), nowMs())},
	}
	pass := func(want RefusalCode) {
		t.Helper()
		placementDefectPass(t, e, false, func(q *Request) {
			cs, err := e.app.rankFixedCandidates(q, run, k)
			if err != nil || len(cs) != 1 {
				t.Fatalf("rank: %d candidates, error %v", len(cs), err)
			}
			code, resource := ClassifyCauseString(cs[0].Cause)
			if code != want || want != "" && (resource != "host:"+publisher || placementDefectWait(cs)) {
				t.Fatalf("rank: got %q (%s), want %q", cs[0].Cause, cs[0].Skipped, want)
			}
			now := time.Now()
			e.app.raisePlacementDefects(q, cs, project, now)
			e.app.raisePlacementDefects(q, cs, project, now.Add(PlacementDefectWindow))
		})
	}
	k.persistedSeen[host] = float64(nowMs())
	pass(RefusalHostOffline)
	k.persistedSeen[publisher] = float64(nowMs())
	k.updating[publisher] = "invented-version"
	pass(RefusalHostUpdating)
	placementDefectPass(t, e, false, func(q *Request) {
		// A successful read-only placement never checks the App publishing route.
		e.app.clearPlacementDefects(q, "host:"+host, "placement succeeded on "+host)
	})
	if !placementDefectOpen(t, e, cause) ||
		placementDefectOpen(t, e, defectProblemCause("host:"+publisher, RefusalHostForge)) {
		t.Fatal("publisher waits changed the open forge Problems")
	}
	delete(k.updating, publisher)
	pass("")
	var reason, note string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(close_reason,''), note FROM problem WHERE cause=$1`, cause).Scan(&reason, &note); err != nil ||
		reason != "cleared" || !strings.Contains(note, "GitHub App publishing route ready") || placementDefectOpen(t, e, cause) {
		t.Fatalf("restored forge Problem: close reason %q, note %q, error %v", reason, note, err)
	}

	now := time.Now()
	resource := "host:" + host
	e.app.defectProducer.Observe(now, resource, RefusalHostForge, "Invented forge refusal", project)
	pass("")
	if got := e.app.defectProducer.Observe(now.Add(PlacementDefectWindow), resource, RefusalHostForge, "Invented forge refusal", project); got != nil {
		t.Fatalf("publishing readiness left a pre-recovery refusal in the persistence window: %+v", got)
	}

	// A second pass can see the committed Problem before MarkOpened runs.
	raised := e.app.defectProducer.Observe(now.Add(2*PlacementDefectWindow), resource, RefusalHostForge, "Invented forge refusal", project)
	if raised == nil {
		t.Fatal("expected the refusal to persist")
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "placement-defect", *raised)
	}); err != nil {
		t.Fatal(err)
	}
	pass("")
	e.app.defectProducer.MarkOpened(raised.Cause, project)
	if placementDefectOpen(t, e, cause) {
		t.Fatal("App readiness left a committed Problem open while MarkOpened was pending")
	}

	const sharedHost, otherProject = "invented-shared", "invented-other-project"
	sharedResource := "host:" + sharedHost
	sharedCause := defectProblemCause(sharedResource, RefusalHostForge)
	placementDefectPass(t, e, false, func(q *Request) {
		if err := problemRaise(q, "placement-defect", Problem{Cause: sharedCause, Rule: "placement-defect", ProjectID: project, Text: "Invented closed Fleet refusal"}); err != nil {
			t.Fatal(err)
		}
		if err := problemClose(q, sharedCause); err != nil {
			t.Fatal(err)
		}
	})
	e.app.defectProducer.Observe(now, sharedResource, RefusalHostForge, "Invented Fleet refusal", project)
	foreign := e.app.defectProducer.Observe(now.Add(PlacementDefectWindow), sharedResource, RefusalHostForge, "Invented other-project refusal", otherProject)
	if foreign == nil {
		t.Fatal("expected the shared host refusal to persist")
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "placement-defect", *foreign)
	}); err != nil {
		t.Fatal(err)
	}
	placementDefectPass(t, e, false, func(q *Request) { e.app.clearAppPublishingDefect(q, sharedHost, project) })
	e.app.defectProducer.MarkOpened(foreign.Cause, otherProject)
	if !placementDefectOpen(t, e, foreign.Cause) || !slices.Equal(e.app.defectProducer.OpenedCauses(sharedResource), []string{foreign.Cause}) {
		t.Fatal("Fleet App readiness cleared the other project's Problem or its pending observation")
	}

	const fleetRecoveryHost = "invented-fleet-recovery"
	recoveryResource := "host:" + fleetRecoveryHost
	recoveryCause := defectProblemCause(recoveryResource, RefusalHostForge)
	placementDefectPass(t, e, false, func(q *Request) {
		if err := problemRaise(q, "placement-defect", Problem{Cause: recoveryCause, Rule: "placement-defect", ProjectID: otherProject, Text: "Invented closed other-project refusal"}); err != nil {
			t.Fatal(err)
		}
		if err := problemClose(q, recoveryCause); err != nil {
			t.Fatal(err)
		}
		if err := problemRaise(q, "placement-defect", Problem{Cause: recoveryCause, Rule: "placement-defect", ProjectID: project, Text: "Invented returning Fleet refusal"}); err != nil {
			t.Fatal(err)
		}
	})
	e.app.defectProducer.Observe(now, recoveryResource, RefusalHostForge, "Invented Fleet refusal", project)
	e.app.defectProducer.MarkOpened(recoveryCause, project)
	placementDefectPass(t, e, false, func(q *Request) { e.app.clearAppPublishingDefect(q, fleetRecoveryHost, project) })
	if placementDefectOpen(t, e, recoveryCause) {
		t.Fatal("Fleet App readiness did not clear Fleet's Problem after another project's Problem closed")
	}
}

// placementDefectPass runs fn in a write transaction, as a dispatch pass does,
// and rolls it back when rollback is set.
func placementDefectPass(t *testing.T, e *testCoordEnv, rollback bool, fn func(q *Request)) {
	t.Helper()
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		fn(q)
		if rollback {
			return errForcedRollback
		}
		return nil
	})
	if rollback && !errors.Is(err, errForcedRollback) || !rollback && err != nil {
		t.Fatalf("pass error = %v", err)
	}
}

// A pass that raises a placement-defect Problem and then rolls back leaves no
// Problem, so its observation must stay unopened for the next pass to raise it.
// A pass that closes the Problem and then rolls back leaves it open, so the
// observation must stay for the next pass to close it.
func TestPlacementDefectObservationFollowsCommit(t *testing.T) {
	e := openTestCoordinator(t, false)
	producer := NewPlacementDefectProducer(time.Minute)
	e.app.defectProducer = producer
	cs := []*candidate{{Skipped: "Forge merge permission denied", Cause: contract.ForgePermissionDenied}}
	cause := defectProblemCause("forge", RefusalForgePermissionDenied)
	t0 := time.Now().UTC()

	placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0) })
	if placementDefectOpen(t, e, cause) {
		t.Fatal("raised before the persistence window")
	}

	placementDefectPass(t, e, true, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0.Add(time.Minute)) })
	if placementDefectOpen(t, e, cause) || len(producer.OpenedCauses("forge")) != 0 {
		t.Fatalf("rolled-back raise: open %v, opened causes %v; want neither", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, cs, "", t0.Add(time.Minute+time.Second)) })
	if !placementDefectOpen(t, e, cause) || !slices.Equal(producer.OpenedCauses("forge"), []string{cause}) {
		t.Fatalf("next raise: open %v, opened causes %v; want the Problem raised again", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, true, func(q *Request) {
		e.app.clearPlacementDefects(q, "forge", "forge readiness passed")
		var open bool
		if err := q.tx.QueryRow(q.ctx(), `SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')`, cause).Scan(&open); err != nil || open {
			t.Errorf("the pass did not close the Problem: open %v, error %v", open, err)
		}
	})
	if !placementDefectOpen(t, e, cause) || !slices.Equal(producer.OpenedCauses("forge"), []string{cause}) {
		t.Fatalf("rolled-back close: open %v, opened causes %v; want both kept", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}

	placementDefectPass(t, e, false, func(q *Request) { e.app.clearPlacementDefects(q, "forge", "forge readiness passed") })
	if placementDefectOpen(t, e, cause) || len(producer.OpenedCauses("forge")) != 0 {
		t.Fatalf("next close: open %v, opened causes %v; want both cleared", placementDefectOpen(t, e, cause), producer.OpenedCauses("forge"))
	}
}

// An unoffered review harness is no install defect for an Auto review while another candidate can still place;
// an explicit harness, or an Auto review with every route defective, keeps the Problem.
func TestPlacementDefectReviewHarnessAuto(t *testing.T) {
	skipped := func() *candidate {
		return &candidate{Reviewer: reviewClaude, Skipped: "invented-host does not advertise the claude harness", Cause: "host:invented-host:review-harness"}
	}
	waiting := &candidate{Reviewer: reviewCodex, Skipped: "invented-mac is overloaded", Cause: "host:invented-mac:overloaded"}
	cause := defectProblemCause("host:invented-host", RefusalHostReviewHarness)
	for _, tc := range []struct {
		name string
		cs   []*candidate
		auto bool
		want bool
	}{
		{"auto with a passing route", []*candidate{skipped(), waiting}, true, false},
		{"auto with a free route", []*candidate{skipped(), {Reviewer: reviewCodex}}, true, false},
		{"explicit harness", []*candidate{skipped(), waiting}, false, true},
		{"auto, every route defective", []*candidate{skipped()}, true, true},
		{"auto, other route barred by a setting", []*candidate{skipped(), {Reviewer: reviewCodex, Skipped: "Placement allows only invented-mac", Cause: "placement:only:host"}}, true, true},
		{"auto, other route barred by trust", []*candidate{skipped(), {Reviewer: reviewCodex, Skipped: "invented-mac is held by someone", Cause: "host:invented-mac:trust"}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			e.app.defectProducer = NewPlacementDefectProducer(time.Minute)
			t0 := time.Now().UTC()
			placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, tc.cs, "", t0, tc.auto) })
			placementDefectPass(t, e, false, func(q *Request) { e.app.raisePlacementDefects(q, tc.cs, "", t0.Add(time.Minute), tc.auto) })
			if got := placementDefectOpen(t, e, cause); got != tc.want {
				t.Fatalf("Problem open = %v, want %v", got, tc.want)
			}
		})
	}
}
