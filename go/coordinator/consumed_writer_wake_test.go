package main

import (
	"fleet/coordinator/db"
	"testing"
)

func TestConsumedWriterWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	for _, tc := range []struct {
		name, answer, state, obs, source, sender, scope string
		owner, spend, want                              bool
	}{
		{"success", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "same", true, true, true},
		{"other answer", "Allow one exact-head review", "succeeded", "confirmed", "wake", "Fleet", "same", true, true, false},
		{"no owner audit", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "same", false, true, false},
		{"unspent", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "same", true, false, false},
		{"failed", "Allow one writer turn", "failed", "confirmed", "wake", "Fleet", "same", true, true, false},
		{"unconfirmed", "Allow one writer turn", "succeeded", "unconfirmed", "wake", "Fleet", "same", true, true, false},
		{"other session", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "other", true, true, false},
		{"ordinary", "Allow one writer turn", "succeeded", "confirmed", "web", "Fleet", "same", true, true, false},
		{"ambiguous spend", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "same", true, true, false},
		{"other task", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "task", true, true, false},
		{"not reply", "Allow one writer turn", "succeeded", "confirmed", "wake", "Fleet", "notreply", true, true, false},
		{"other sender", "Allow one writer turn", "succeeded", "confirmed", "wake", "other", "same", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, sid, run := seedWriterTask(t, e, "consumed writer notice", "retain work")
			lifecycleSQL(t, e, `UPDATE execution SET state=$2,observation=$3,started_at=now()-interval '1 minute',ended_at=now() WHERE id=$1`, run, tc.state, tc.obs)
			id := newID()
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,asked_by,asked_at,text,data,options,state,answer,answered_by,answered_at,addressed_to,updated_at,class) VALUES($1,'operator_decision','fleet',$2,'fleet',now(),'one turn','{"escalation":"authority"}','["Allow one writer turn","Allow one exact-head review"]','answered',$3,$4,now(),$4,now(),'owner_decision')`, id, task, tc.answer, testOwnerEmail)
			if tc.owner {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,$2,'run-budget-owner-answer','fleet',$3,jsonb_build_object('answer',$4::text,'taskId',$5::text))`, newID(), "question:"+id, testOwnerEmail, tc.answer, task)
			}
			if tc.spend {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,$2,'run-budget-single-run','fleet','fleet',jsonb_build_object('answer',$3::text,'questionId',$4::text,'sessionId',$5::text,'executionId',$6::text))`, newID(), "task:"+task, tc.answer, id, sid, run)
			}
			if tc.name == "ambiguous spend" {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,$2,'run-budget-single-run','fleet','fleet',jsonb_build_object('answer',$3::text,'questionId',$4::text,'sessionId',$5::text,'executionId',$6::text))`, newID(), "task:"+task, tc.answer, id, sid, run)
			}
			reply := sid
			if tc.scope == "other" {
				_, reply, _ = seedWriterTask(t, e, "other writer", "result")
			}
			m := agentQueued{ID: newID(), SessionID: reply, TaskID: task, ProjectID: "fleet", RequestID: "reply:" + id, State: "queued", Source: tc.source, SentBy: tc.sender, Text: "retained owner decision", Error: "run budget reached (16 runs)"}
			if tc.scope == "task" {
				m.TaskID = newID()
			}
			if tc.scope == "notreply" {
				m.RequestID = "wake:" + id
			}
			if tc.scope != "notreply" && foldable(m) {
				t.Fatal("reply notice must end folding")
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return queuedMessagePut(q, &m) }); err != nil {
				t.Fatal(err)
			}
			if tc.name == "success" {
				var before int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1`, sid).Scan(&before); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 2; i++ {
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return agentPromoteOnly(q, sid) }); err != nil {
						t.Fatal(err)
					}
				}
				var after int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1`, sid).Scan(&after); err != nil {
					t.Fatal(err)
				}
				if before != after {
					t.Fatalf("notice started a run: %d to %d", before, after)
				}
			}
			for i := 0; i < 2; i++ {
				err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					rows, err := q.db().QueuedMessages(q.ctx(), db.QueuedMessagesParams{SessionID: &reply})
					if err != nil {
						return err
					}
					var got agentQueued
					for _, r := range rows {
						v, err := queuedOf(r)
						if err != nil {
							return err
						}
						if v.ID == m.ID {
							got = v
						}
					}
					settled, err := settleConsumedWriterWake(q, &got)
					if err != nil {
						return err
					}
					if settled != (tc.want && i == 0 && tc.name != "success") {
						t.Fatalf("iteration %d settled %v", i, settled)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			var state, text string
			var n int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,text FROM queued_message WHERE id=$1`, m.ID).Scan(&state, &text); err != nil {
				t.Fatal(err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='consumed-writer-notice'`, "queued-message:"+m.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := "queued"
			count := 0
			if tc.want {
				want = "cancelled"
				count = 1
			}
			if state != want || text != m.Text || n != count {
				t.Fatalf("state=%s text=%q audits=%d", state, text, n)
			}
		})
	}
}
