package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestLiveCheckAttestationPredicate(t *testing.T) {
	now := time.Now()
	installed := now.Add(-time.Hour)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	base := func() db.TaskLiveCheckAttestation {
		return db.TaskLiveCheckAttestation{Outcome: "affirmative", Complete: true, VerificationKey: "k", CheckedAt: at(-time.Minute)}
	}
	for name, c := range map[string]struct {
		mutate func(*db.TaskLiveCheckAttestation, *liveCheckSubject)
		want   bool
	}{
		"eligible":         {func(*db.TaskLiveCheckAttestation, *liveCheckSubject) {}, true},
		"at install":       {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = &installed }, true},
		"partial":          {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "partial" }, false},
		"failed":           {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "failed" }, false},
		"incomplete":       {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Complete = false }, false},
		"no checkedAt":     {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = nil }, false},
		"future":           {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(time.Hour) }, false},
		"before install":   {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(-2 * time.Hour) }, false},
		"other key":        {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.VerificationKey = "old" }, false},
		"registered check": {func(_ *db.TaskLiveCheckAttestation, s *liveCheckSubject) { s.registered = true }, false},
		"no current key":   {func(a *db.TaskLiveCheckAttestation, s *liveCheckSubject) { s.key, a.VerificationKey = "", "" }, false},
	} {
		a, s := base(), liveCheckSubject{installedAt: installed, key: "k", now: now}
		c.mutate(&a, &s)
		if got := liveCheckAttestationCounts(a, s); got != c.want {
			t.Errorf("%s: counts = %v, want %v", name, got, c.want)
		}
	}
}

// One table drives every consumer: detail counted, outcome.proof and delivery verification.
func TestLiveCheckAttestationConsumers(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const requirement = "Read installed status"
	for name, c := range map[string]struct {
		checkedAt  func(time.Time) string
		key        string
		outcome    string
		complete   bool
		wantCounts bool
	}{
		"eligible":     {func(m time.Time) string { return m.Add(5 * time.Minute).Format(time.RFC3339) }, "", "affirmative", true, true},
		"before":       {func(m time.Time) string { return m.Add(-time.Hour).Format(time.RFC3339) }, "", "affirmative", true, false},
		"future":       {func(time.Time) string { return time.Now().Add(time.Hour).Format(time.RFC3339) }, "", "affirmative", true, false},
		"invalid":      {func(time.Time) string { return "yesterday" }, "", "affirmative", true, false},
		"wrong key":    {func(m time.Time) string { return m.Add(5 * time.Minute).Format(time.RFC3339) }, "stale", "affirmative", true, false},
		"incomplete":   {func(m time.Time) string { return m.Add(5 * time.Minute).Format(time.RFC3339) }, "", "affirmative", false, false},
		"partial only": {func(m time.Time) string { return m.Add(5 * time.Minute).Format(time.RFC3339) }, "", "partial", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			id, sid := newID(), newID()
			merged := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
			pr := installedRecoveryTestPR(sid, merged)
			lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,created_at,completion_requirements)
			 VALUES($1,$1,$2,'waiting','awaiting live-check proof',$3,$4,$5)`, id, project, testOwnerEmail, taskOutcomeSince.Add(time.Second), jsonBytes(doc{"liveCheck": requirement}))
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, id, project, testOwnerEmail)
			key := deliveryCheckKey(id, requirement, pr)
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), key)
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
			if detail.Outcome == nil || detail.Outcome.VerificationKey == nil || *detail.Outcome.VerificationKey != key {
				t.Fatalf("outcome lacks the current key: %+v", detail.Outcome)
			}
			sent := c.key
			if sent == "" {
				sent = *detail.Outcome.VerificationKey
			}
			e.opInto(t, "task_live_check_attach", doc{"taskId": id, "observed": "Status read", "checkedAt": c.checkedAt(merged), "installedVersion": pr.Release,
				"outcome": c.outcome, "complete": c.complete, "key": sent}, e.ownerHeaders(), &detail)
			if len(detail.LiveCheckAttestations) != 1 || detail.LiveCheckAttestations[0].Counted != c.wantCounts {
				t.Fatalf("detail attestations = %+v, want counted %v", detail.LiveCheckAttestations, c.wantCounts)
			}
			wantProof := "not_yet_proven"
			if c.wantCounts {
				wantProof = "proven"
			}
			if detail.Outcome == nil || detail.Outcome.Proof == nil || *detail.Outcome.Proof != wantProof {
				t.Fatalf("outcome.proof = %+v, want %s", detail.Outcome, wantProof)
			}
			task := db.Task{}
			var verified bool
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				var err error
				if task, err = taskLoad(q, id); err != nil {
					return err
				}
				verified, err = taskDeliveryVerified(q, task, requirement, pr)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if verified != c.wantCounts {
				t.Fatalf("taskDeliveryVerified = %v, want %v", verified, c.wantCounts)
			}
		})
	}
}
