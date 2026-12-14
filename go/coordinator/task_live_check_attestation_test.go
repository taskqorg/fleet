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
			if detail.LiveCheckKey == nil || *detail.LiveCheckKey != key {
				t.Fatalf("detail lacks the current key: %v", detail.LiveCheckKey)
			}
			sent := c.key
			if sent == "" {
				sent = *detail.LiveCheckKey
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

func TestLiveCheckAttestationSupersessionAndKey(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const requirement = "Read installed status"
	setup := func() (id string, pr deliveryMergedPR, key string, merged time.Time) {
		id, sid := newID(), newID()
		merged = time.Now().Add(-30 * time.Minute).Truncate(time.Second)
		pr = installedRecoveryTestPR(sid, merged)
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,created_at,completion_requirements)
		 VALUES($1,$1,$2,'waiting','awaiting live-check proof',$3,$4,$5)`, id, project, testOwnerEmail, taskOutcomeSince.Add(time.Second), jsonBytes(doc{"liveCheck": requirement}))
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`, sid, id, project, testOwnerEmail)
		key = deliveryCheckKey(id, requirement, pr)
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
			id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), key)
		return
	}
	attach := func(id, key string, at time.Time) contract.TaskDetail {
		var d contract.TaskDetail
		e.opInto(t, "task_live_check_attach", doc{"taskId": id, "observed": "Status read", "checkedAt": at.Format(time.RFC3339Nano), "installedVersion": "v1",
			"outcome": "affirmative", "complete": true, "key": key}, e.ownerHeaders(), &d)
		return d
	}
	verified := func(id string, pr deliveryMergedPR, requirement string) (v bool, at *time.Time) {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			if at, err = taskDeliveryMilestone(q, task, requirement, pr); err != nil {
				return err
			}
			v = at != nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}

	t.Run("later failure supersedes and a gap Problem closes", func(t *testing.T) {
		id, pr, key, merged := setup()
		lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,source,cause,state,text,data,opened_at) VALUES($1,$2,'delivery-verification-gap',$3,'open','gap',$4,$5)`,
			newID(), project, "delivery-verification-gap:"+id, jsonBytes(doc{"taskId": id, "liveCheck": key, "reason": "no fixture"}), merged.Add(10*time.Minute))
		checked := merged.Add(5 * time.Minute)
		d := attach(id, key, checked)
		if d.Outcome == nil || *d.Outcome.Proof != "proven" {
			t.Fatalf("gap not cleared: %+v", d.Outcome)
		}
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "delivery-verification-gap:"+id).Scan(&open); err != nil || open != 0 {
			t.Fatalf("gap Problem still open: %d %v", open, err)
		}
		if v, at := verified(id, pr, requirement); !v || !at.Equal(checked) {
			t.Fatalf("verified-at = %v, want %v", at, checked)
		}
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at,data)
		 VALUES($1,'agent_run','failed','confirmed',$2,$3,$4,$5,$6)`, run, project, id, merged.Add(2*time.Minute), time.Now().Add(-time.Minute), jsonBytes(doc{"report": doc{"outcome": "failed"}}))
		lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt) VALUES($1,$2,$3,$4,$5,1)`,
			key, id, project, run, time.Now().Add(time.Hour))
		e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &d)
		if d.Outcome == nil || *d.Outcome.Proof != "not_yet_proven" {
			t.Fatalf("outcome = %+v", d.Outcome)
		}
		if v, _ := verified(id, pr, requirement); v {
			t.Fatal("milestone survived a later confirmed failure")
		}
	})

	t.Run("a changed criterion counts nothing until rekeyed", func(t *testing.T) {
		id, pr, key, merged := setup()
		lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2 WHERE id=$1`, id, jsonBytes(doc{"liveCheck": "A different check"}))
		var d contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &d)
		if d.LiveCheckKey != nil {
			t.Fatalf("advertised key %v while the retained key is stale", *d.LiveCheckKey)
		}
		d = attach(id, key, merged.Add(5*time.Minute))
		if len(d.LiveCheckAttestations) != 1 || d.LiveCheckAttestations[0].Counted {
			t.Fatalf("counted against a stale retained key: %+v", d.LiveCheckAttestations)
		}
		if v, _ := verified(id, pr, "A different check"); v {
			t.Fatal("verified against a stale retained key")
		}
	})

	t.Run("a gap of another key stays open and a policy error keeps the raw row", func(t *testing.T) {
		id, _, key, merged := setup()
		lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,source,cause,state,text,data,opened_at) VALUES($1,$2,'delivery-verification-gap',$3,'open','gap',$4,$5)`,
			newID(), project, "delivery-verification-gap:"+id, jsonBytes(doc{"taskId": id, "liveCheck": "other-key", "reason": "no fixture"}), merged.Add(10*time.Minute))
		attach(id, key, merged.Add(5*time.Minute))
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "delivery-verification-gap:"+id).Scan(&open); err != nil || open != 1 {
			t.Fatalf("a counted attestation closed another key's gap: %d %v", open, err)
		}
		lifecycleSQL(t, e, `UPDATE task SET completion_requirements=$2 WHERE id=$1`, id, jsonBytes(doc{"liveCheck": 7}))
		d := attach(id, key, merged.Add(6*time.Minute))
		if len(d.LiveCheckAttestations) != 2 {
			t.Fatalf("raw evidence lost after a policy error: %+v", d.LiveCheckAttestations)
		}
	})
}
