package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

// An admission supplies a check identity. The persisted report still supplies
// its outcome and the exact check key when one was reported.
func TestTaskTurnsAfterNullableVerificationEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name, state, reportOutcome     string
		inWindow, verified, exemptible bool
	}{
		{name: "reportless failed turn stays contradictory", state: "failed", inWindow: true},
		{name: "reportless successful turn never verifies", state: "succeeded", inWindow: true},
		{name: "reportless expired turn never verifies", state: "succeeded"},
		{name: "matching successful report verifies", state: "succeeded", reportOutcome: "succeeded", inWindow: true, verified: true},
		{name: "expired successful report does not verify", state: "succeeded", reportOutcome: "succeeded"},
		{name: "matching failed report remains eligible for gap rules", state: "succeeded", reportOutcome: "failed", inWindow: true, exemptible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, publisher, turnID := newID(), newID(), newID(), newID()
			key := "fixture-check-" + task
			start := time.Date(2025, 2, 3, 10, 0, 0, 0, time.UTC)
			end := start.Add(time.Minute)
			deadline := end.Add(-time.Second)
			if tc.inWindow {
				deadline = end.Add(time.Second)
			}
			data := doc{}
			if tc.reportOutcome != "" {
				data["report"] = doc{"outcome": tc.reportOutcome, "liveCheck": key}
			}
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by)
				VALUES($1,'Fixture paused verification','paused',$2,$3)`, task, project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`,
				session, task, project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,session_id,project_id,state,observation,started_at,ended_at,data)
				VALUES($1,'agent_run',$3,$4,$5,'succeeded','confirmed',$6::timestamptz-interval '2 minutes',$6::timestamptz-interval '1 minute','{}'),
				      ($2,'agent_run',$3,$4,$5,$8,'confirmed',$6,$7,$9)`,
				publisher, turnID, task, session, project, start, end, tc.state, jsonBytes(data))
			lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(task_id,project_id,execution_id,verification_key,deadline,attempt)
				VALUES($1,$2,$3,$4,$5,1)`, task, project, turnID, key, deadline)

			var tail []db.TaskTurnsAfterRow
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
				tail, err = q.db().TaskTurnsAfter(q.ctx(), db.TaskTurnsAfterParams{
					ExecutionID: publisher, VerificationKey: key, CheckKeys: []string{key},
				})
				return err
			}); err != nil {
				t.Fatalf("read admitted turn evidence: %v", err)
			}
			if len(tail) != 1 || tail[0].ID != turnID || tail[0].VerifiedCheck != tc.verified || tail[0].Exemptible != tc.exemptible {
				t.Fatalf("got %+v, want one row with verified_check=%t and exemptible=%t", tail, tc.verified, tc.exemptible)
			}
			if tc.state == "failed" && tc.reportOutcome == "" {
				// A later verified check cannot supersede an old turn that never
				// reported a failure for an eligible check key.
				followup := db.TaskTurnsAfterRow{SessionID: session, State: "succeeded", Observation: "confirmed", Outcome: "succeeded", VerifiedCheck: true}
				if !contradictedAfterCheck(append(tail, followup), session) {
					t.Fatal("later verification improperly erased a reportless failed turn")
				}
			}
		})
	}
}
