package main

import (
	"encoding/json"
	"strings"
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
		return db.TaskLiveCheckAttestation{
			Outcome:          "affirmative",
			Complete:         true,
			RecordedBy:       testOwnerEmail,
			Observed:         "Read live status on deployed release",
			InstalledVersion: "v1.2.3",
			CheckedAt:        at(-time.Minute),
		}
	}
	for name, c := range map[string]struct {
		mutate func(*db.TaskLiveCheckAttestation, *liveCheckSubject)
		want   bool
	}{
		"eligible":               {func(*db.TaskLiveCheckAttestation, *liveCheckSubject) {}, true},
		"at install":             {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = &installed }, true},
		"partial":                {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "partial" }, false},
		"failed":                 {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "failed" }, false},
		"incomplete":             {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Complete = false }, false},
		"blank recordedBy":       {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.RecordedBy = "   " }, false},
		"blank observed":         {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Observed = " " }, false},
		"blank installedVersion": {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.InstalledVersion = "" }, false},
		"no checkedAt":           {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = nil }, false},
		"future":                 {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(time.Hour) }, false},
		"before install":         {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(-2 * time.Hour) }, false},
		"no install time":        {func(_ *db.TaskLiveCheckAttestation, s *liveCheckSubject) { s.installedAt = time.Time{} }, false},
	} {
		a, s := base(), liveCheckSubject{installedAt: installed, now: now}
		c.mutate(&a, &s)
		if got := liveCheckAttestationCounts(a, s); got != c.want {
			t.Errorf("%s: liveCheckAttestationCounts = %v, want %v", name, got, c.want)
		}
	}
}

func TestLiveCheckAttestationOfferAndAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	const requirement = "Verify installed status"

	setupTask := func(t *testing.T) (id, sid string, merged time.Time) {
		t.Helper()
		id, sid = newID(), newID()
		merged = time.Now().Add(-30 * time.Minute).Truncate(time.Second)
		pr := installedRecoveryTestPR(sid, merged)
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state,wait_reason,directed_by,created_at,completion_requirements)
		 VALUES($1,$1,$2,'in_progress',NULL,$3,$4,$5)`,
			id, project, testOwnerEmail, taskOutcomeSince.Add(time.Second),
			jsonBytes(doc{"liveCheck": requirement, "acceptance": "human"}))
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`,
			sid, id, project, testOwnerEmail)
		run := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,started_at,ended_at,data)
		 VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7)`,
			run, project, id, sid, merged.Add(-10*time.Minute), merged.Add(-5*time.Minute),
			jsonBytes(doc{"report": doc{"outcome": "succeeded", "summary": "PR merged and installed"}}))
		key := deliveryCheckKey(id, requirement, pr)
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
			id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), key)
		return id, sid, merged
	}

	t.Run("ineligible attachment stays blocked from offer", func(t *testing.T) {
		id, _, merged := setupTask(t)
		var detail contract.TaskDetail
		e.opInto(t, "task_live_check_attach", doc{
			"taskId":           id,
			"observed":         "Checked before install",
			"checkedAt":        merged.Add(-time.Hour).Format(time.RFC3339),
			"installedVersion": "v1",
			"outcome":          "affirmative",
			"complete":         true,
		}, e.ownerHeaders(), &detail)
		if len(detail.LiveCheckAttestations) != 1 || detail.LiveCheckAttestations[0].Counted {
			t.Fatalf("before-install attachment counted: %+v", detail.LiveCheckAttestations)
		}
		if detail.Outcome == nil || detail.Outcome.Proof == nil || *detail.Outcome.Proof != "not_yet_proven" {
			t.Fatalf("outcome.proof = %+v, want not_yet_proven", detail.Outcome)
		}
		// Offer must still be refused with awaiting live-check proof.
		st, body := e.post(t, "/api/ops/task_request_acceptance", jsonBytes(doc{"taskId": id}), e.ownerHeaders())
		if st != 409 || !strings.Contains(body, awaitingLiveCheckProof) {
			t.Fatalf("task_request_acceptance = %d %s, want 409 %q", st, body, awaitingLiveCheckProof)
		}
	})

	t.Run("eligible attachment enables offer and acceptance and stays visible in history", func(t *testing.T) {
		id, _, merged := setupTask(t)
		longObserved := strings.Repeat("ok ", 800) // >2000 chars to exercise bounded History summary
		var detail contract.TaskDetail
		e.opInto(t, "task_live_check_attach", doc{
			"taskId":           id,
			"observed":         longObserved,
			"checkedAt":        merged.Add(5 * time.Minute).Format(time.RFC3339),
			"installedVersion": "v2.0.0",
			"outcome":          "affirmative",
			"complete":         true,
		}, e.ownerHeaders(), &detail)
		if len(detail.LiveCheckAttestations) != 1 || !detail.LiveCheckAttestations[0].Counted {
			t.Fatalf("eligible attachment not counted: %+v", detail.LiveCheckAttestations)
		}
		if detail.LiveCheckAttestations[0].Observed != strings.TrimSpace(longObserved) {
			t.Fatalf("raw observed text was truncated in task detail")
		}
		if detail.Outcome == nil || detail.Outcome.Proof == nil || *detail.Outcome.Proof != "proven" {
			t.Fatalf("outcome.proof = %+v, want proven", detail.Outcome)
		}

		// Second (ineligible) attachment stays a distinct History row and does not erase the first.
		e.opInto(t, "task_live_check_attach", doc{
			"taskId":           id,
			"observed":         "Partial follow-up note",
			"checkedAt":        "not-a-timestamp",
			"installedVersion": "v2.0.0",
			"outcome":          "partial",
			"complete":         false,
		}, e.ownerHeaders(), &detail)
		if len(detail.LiveCheckAttestations) != 2 || !detail.LiveCheckAttestations[0].Counted || detail.LiveCheckAttestations[1].Counted {
			t.Fatalf("unexpected attestations: %+v", detail.LiveCheckAttestations)
		}
		if detail.LiveCheckAttestations[1].CheckedAt != nil {
			t.Fatalf("invalid checkedAt should store NULL, got %v", *detail.LiveCheckAttestations[1].CheckedAt)
		}

		// Both attachments appear as separate entries in History with bounded summaries.
		var hist contract.HistoryViewReply
		e.opInto(t, "history_view", doc{"taskId": id}, e.ownerHeaders(), &hist)
		var attached int
		for _, item := range hist.Entries {
			var field string
			if raw, ok := item.Detail["field"]; ok && json.Unmarshal(raw, &field) == nil && field == "live_check_attached" {
				var v map[string]any
				if err := json.Unmarshal(item.Detail["value"], &v); err != nil || v["observed"] == nil {
					t.Fatalf("history entry missing bounded value payload: %+v (%v)", item.Detail, err)
				}
				attached++
			}
		}
		if attached != 2 {
			t.Fatalf("history live_check_attached entries = %d, want 2", attached)
		}

		// Offer reaches Delivered result (human acceptance is not bypassed).
		e.opInto(t, "task_request_acceptance", doc{"taskId": id}, e.ownerHeaders(), &detail)
		if detail.DeliveredResult == nil {
			t.Fatalf("expected deliveredResult offer, got nil (state=%s)", detail.State)
		}
		if detail.State == contract.TaskStateCompleted {
			t.Fatalf("human acceptance was bypassed")
		}

		// Acceptance succeeds using the eligible attached live check.
		e.opInto(t, "task_accept", doc{"taskId": id, "resultId": detail.DeliveredResult.ResultId}, e.ownerHeaders(), &detail)
		if detail.State != contract.TaskStateCompleted {
			t.Fatalf("state after task_accept = %s, want completed", detail.State)
		}
	})

	t.Run("read-time eligibility reflects currently selected delivery", func(t *testing.T) {
		id, _, merged := setupTask(t)
		var detail contract.TaskDetail
		e.opInto(t, "task_live_check_attach", doc{
			"taskId":           id,
			"observed":         "Verified on PR",
			"checkedAt":        merged.Add(5 * time.Minute).Format(time.RFC3339),
			"installedVersion": "v2.0.0",
			"outcome":          "affirmative",
			"complete":         true,
		}, e.ownerHeaders(), &detail)
		if len(detail.LiveCheckAttestations) != 1 || !detail.LiveCheckAttestations[0].Counted {
			t.Fatalf("expected counted=true before destination change")
		}
		// Change result_destination to a different PR so the retained delivery is no longer selected.
		lifecycleSQL(t, e, `UPDATE task SET result_destination=$2 WHERE id=$1`, id, "https://github.com/taskqorg/fleet/pull/999999")
		e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
		if len(detail.LiveCheckAttestations) != 1 || detail.LiveCheckAttestations[0].Counted {
			t.Fatalf("expected counted=false after delivery selection changed, got %+v", detail.LiveCheckAttestations)
		}
	})
}
