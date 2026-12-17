package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Risk: a passed reviewer's wake for a head that is already installed started a run on a task whose budget was spent,
// leaving it stuck (T-FLT-1149). Only the exact, fully proven notice settles; anything else is still delivered.
func TestInstalledReviewWakeSettlesWithoutRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	head := strings.Repeat("c", 40)
	const marker = installedReviewWakeNote
	for _, tc := range []struct {
		name    string
		verdict string
		stored  bool
		reviewH string // review head; default is the installed head
		stage   string // proof stage; default installed
		source  string
		sentBy  string
		otherTK bool   // wake names another task
		other   bool   // reviewer was spawned by an unrelated session
		project string // delivery proof project
		cancel  bool
		normal  bool   // the budget has not refused this wake: it takes the normal path
		fold    bool   // an older ordinary child wake waits ahead and would fold it into its turn
		bound   bool   // the reviewer run is explicitly bound to another task
		resultW bool   // the wake carries the stored review result id
		reply   bool   // an owner decision's reply wake: wake source, sent by Fleet, id reply:<question>
		state   string // queue state of the wake; default queued
		detach  bool   // the reviewer is a detached review of another task: only its review binding says so
		garbage bool   // the retained proof cannot be decoded
		busy    bool   // a prior promotion found the conversation busy
		noNote  bool   // no ordinary message remains in the queue
	}{
		{name: "covered", verdict: reviewPass, stored: true, cancel: true},
		{name: "combined1169", verdict: reviewPass, stored: true, cancel: true, busy: true},
		{name: "busy without ordinary note", verdict: reviewPass, stored: true, cancel: true, busy: true, noNote: true},
		{name: "busy other task", verdict: reviewPass, stored: true, busy: true, otherTK: true},
		{name: "busy other project", verdict: reviewPass, stored: true, busy: true, project: "elsewhere"},
		{name: "busy no installed proof", verdict: reviewPass, stored: true, busy: true, stage: "merged"},
		{name: "busy other head", verdict: reviewPass, stored: true, busy: true, reviewH: strings.Repeat("d", 40)},
		{name: "case-insensitive head", verdict: reviewPass, stored: true, reviewH: strings.ToUpper(head), cancel: true},
		{name: "stored result wake id", verdict: reviewPass, stored: true, resultW: true, cancel: true},
		{name: "behind an older foldable wake", verdict: reviewPass, stored: true, fold: true, cancel: true},
		{name: "detached review of another task", verdict: reviewPass, stored: true, detach: true},
		{name: "reviewer bound to another task", verdict: reviewPass, stored: true, bound: true},
		{name: "normal wake not looked up", verdict: reviewPass, stored: true, normal: true},
		{name: "failed review", verdict: reviewFail, stored: true},
		{name: "no stored artifact", verdict: reviewPass},
		{name: "other head", verdict: reviewPass, stored: true, reviewH: strings.Repeat("d", 40)},
		{name: "invalid head", verdict: reviewPass, stored: true, reviewH: "abc"},
		{name: "not installed", verdict: reviewPass, stored: true, stage: "merged"},
		{name: "owner reply", verdict: reviewPass, stored: true, reply: true},
		{name: "owner message", verdict: reviewPass, stored: true, sentBy: "someone@example.test"},
		{name: "steering", verdict: reviewPass, stored: true, state: "steering"},
		{name: "unknown steer", verdict: reviewPass, stored: true, state: "steer_unknown"},
		{name: "steer source", verdict: reviewPass, stored: true, source: "steer"},
		{name: "other task", verdict: reviewPass, stored: true, otherTK: true},
		{name: "other originating session", verdict: reviewPass, stored: true, other: true},
		{name: "undecodable proof", verdict: reviewPass, stored: true, garbage: true},
		{name: "other project proof", verdict: reviewPass, stored: true, project: "elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, writer, writerExec := seedWriterTask(t, e, "Invented task "+tc.name, "outcome")
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, writerExec)
			rh := head
			if tc.reviewH != "" {
				rh = tc.reviewH
			}
			creator := writer
			if tc.other {
				creator = newID()
				lifecycleSQL(t, e, `INSERT INTO session(id, project_id, directed_by, payload) VALUES ($1,'fleet',$2,'{}'::jsonb)`, creator, testOwnerEmail)
			}
			run, _ := seedReviewRound(t, e, taskID, creator, writerExec, rh, tc.verdict, "invented", time.Now().Add(-time.Hour), tc.stored)
			if tc.other { // the reviewer's creator has no task here, so the task cannot be derived
				lifecycleSQL(t, e, `UPDATE session SET created_by_execution_id=NULL WHERE created_by_session_id=$1`, creator)
			}
			if tc.bound {
				elsewhere, _, _ := seedWriterTask(t, e, "Invented other task", "outcome")
				lifecycleSQL(t, e, `UPDATE execution SET task_id=$2 WHERE id=$1`, run, elsewhere)
			}
			if tc.detach {
				elsewhere, _, _ := seedWriterTask(t, e, "Invented detached task", "outcome")
				lifecycleSQL(t, e, `UPDATE execution SET review_task_id=$2 WHERE id=$1`, run, elsewhere)
			}
			if !tc.normal { // exhaust the run budget so the normal path refuses these wakes
				for i := 0; i < 16; i++ {
					lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ($1,'agent_run','succeeded','fleet',$2,'{}')`, newID(), taskID)
				}
			}
			stage, project := tc.stage, tc.project
			if stage == "" {
				stage = "installed"
			}
			if project == "" {
				project = "fleet"
			}
			pr := installedRecoveryTestPR(writer, time.Now().Add(-30*time.Minute))
			pr.HeadSHA, pr.Stage = head, stage
			wakeTask := taskID
			if tc.otherTK {
				wakeTask = newID()
			}
			source, sentBy := tc.source, tc.sentBy
			if source == "" {
				source = "wake"
			}
			if sentBy == "" {
				sentBy = "Fleet"
			}
			var wakeID, unrelatedID string
			err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if _, err := q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{
					TaskID: taskID, ProjectID: ptr(project), VerificationKey: "invented-" + tc.name, Proof: jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}),
				}); err != nil {
					return err
				}
				if tc.garbage {
					if _, err := q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{
						TaskID: taskID, ProjectID: ptr(project), VerificationKey: "invented-" + tc.name, Proof: []byte(`{"headSha":42}`),
					}); err != nil {
						return err
					}
				}
				mk := func(req, text string) (string, error) {
					errText := taskRunBudgetMessage(15)
					if tc.normal {
						errText = ""
					}
					if tc.busy {
						errText = "conversation busy"
					}
					m := agentQueued{ID: newID(), SessionID: writer, ProjectID: "fleet", TaskID: wakeTask, RequestID: req, Text: text,
						State: firstString(tc.state, "queued"), CreatedAt: nowMs(), SentBy: sentBy, Source: source, Error: errText}
					return m.ID, queuedMessagePut(q, &m)
				}
				if tc.fold {
					if _, err := mk("wake:older-"+tc.name, "an older child finished"); err != nil {
						return err
					}
				}
				prefix := "wake:"
				if tc.resultW {
					prefix = reviewResultWake
				}
				if tc.reply {
					prefix = "reply:"
				}
				var err error
				if wakeID, err = mk(prefix+run, "reviewer finished"); err != nil {
					return err
				}
				if tc.noNote {
					return nil
				}
				u := agentQueued{ID: newID(), SessionID: writer, ProjectID: "fleet", TaskID: taskID, RequestID: "person-" + tc.name,
					Text: "a person's note", State: "queued", CreatedAt: nowMs() + 1, SentBy: "someone@example.test"}
				if tc.name == "combined1169" {
					u.SentBy = testOwnerEmail
					u.ExecutionID = writerExec
				}
				unrelatedID = u.ID
				return queuedMessagePut(q, &u)
			})
			if err != nil {
				t.Fatal(err)
			}
			state := func() (map[string]agentQueued, int) {
				got := map[string]agentQueued{}
				var runs int
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &writer})
					for _, m := range ms {
						got[m.ID] = m
					}
					xs, err2 := agentExecutions(q, writer)
					runs = len(xs)
					if err != nil {
						return err
					}
					return err2
				}); err != nil {
					t.Fatal(err)
				}
				return got, runs
			}
			if tc.name == "combined1169" {
				code, body := e.callJSON(t, "POST", "/api/ops/queue_withdraw", doc{"sessionId": writer, "messageId": unrelatedID, "reason": "verified separately"}, e.ownerHeaders())
				if code != 200 {
					t.Fatalf("withdraw %d %v", code, body)
				}
			}
			_, before := state()
			promote := func() {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return agentPromoteOnly(q, writer) }); err != nil {
					t.Fatal(err)
				}
			}
			promote()
			got, after := state()
			covered := got[wakeID].State == "cancelled" && got[wakeID].Error == marker
			if covered != tc.cancel {
				t.Fatalf("wake settled=%v, want %v (state %q error %q)", covered, tc.cancel, got[wakeID].State, got[wakeID].Error)
			}
			if !tc.cancel && !tc.normal && got[wakeID].State != firstString(tc.state, "queued") {
				t.Fatalf("an uncovered wake must stay queued under the exhausted budget, got %q", got[wakeID].State)
			}
			if tc.cancel && after != before {
				t.Fatalf("settling started a run: %d -> %d", before, after)
			}
			if got[unrelatedID].Error == marker {
				t.Fatalf("unrelated message settled: %+v", got[unrelatedID])
			}
			if tc.name == "combined1169" {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					_, err := settleTask(q, taskID, "")
					if err != nil {
						return err
					}
					ok, recErr := reconcileTaskDelivery(q, taskID, pr)
					if recErr != nil {
						return recErr
					}
					if !ok {
						t.Fatal("installed delivery not reconciled")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var st string
				var result *string
				var why *string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state, delivered_result->>'resultId', wait_reason FROM task WHERE id=$1", taskID).Scan(&st, &result, &why); err != nil {
					t.Fatal(err)
				}
				if st != "completed" {
					t.Fatalf("installed delivery did not complete task: state=%s result=%v wait=%v", st, result, deref(why))
				}
			}
			if tc.cancel {
				first := got[wakeID]
				promote() // idempotent: the settled row stays as it was
				again, runs := state()
				if again[wakeID].State != first.State || again[wakeID].Error != marker || runs != after {
					t.Fatalf("second pass changed the settled wake: %+v runs %d", again[wakeID], runs)
				}
			}
		})
	}
}
