package main

import (
	"fmt"
	"slices"
	"testing"

	"fleet/contract"
)

func TestWorkStallRecoveryViewsReadPublicationWhenNeeded(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Fixture Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	choices := []contract.WorkStallChoice{
		{Action: "retry", Answer: "Retry task"},
		{Action: "diagnose", Answer: "Diagnose and fix the cause"},
		{Action: "cancel", Answer: "Cancel task"},
	}
	cards := map[string]string{}
	var firstTask string
	for _, title := range []string{"Recover the draft", "Recover the result"} {
		task, session, run, problem, card := newID(), newID(), newID(), newID(), newID()
		cards[card] = title
		if firstTask == "" {
			firstTask = task
		}
		lifecycleTask(t, e, task, session, run, "failed")
		lifecycleSQL(t, e, `UPDATE task SET title=$2,project_id=$3,state='waiting',wait_reason=$4 WHERE id=$1`, task, title, project, awaitingRecovery)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '15 minutes' WHERE id=$1`, run, project)
		key := workStallKey{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", State: "waiting", WaitReason: awaitingRecovery}
		decision := workStallDecision{ProblemID: problem, StallEscalation: true, Escalation: "work-stall", Key: &key,
			Actions: []string{choices[0].Action, choices[1].Action, choices[2].Action}}
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,$2,'task-recovery',$3,'Fixture blocked run',$4,now()-interval '10 minutes','owner',$5)`,
			problem, taskRecoveryCause(task, "run_failed"), project,
			jsonBytes(workStallEvidence{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", Key: &key}), bot)
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
			VALUES($1,$2,'operator_decision','Fixture recovery','fleet',$3,$4,$5)`, card, project, testOwnerEmail,
			jsonBytes(decision), jsonBytes([]string{choices[0].Answer, choices[1].Answer, choices[2].Answer}))
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)
	}

	for _, op := range []string{"work_stalls_view", "home_view"} {
		t.Run(op, func(t *testing.T) {
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			check := func(params doc, want map[string]string, wantPublicationCalls int64) {
				t.Helper()
				if err := e.appStore.Read(e.ctx, q, func(q *Request) error {
					state, ok := txLockStates.Load(q.tx)
					if !ok || txWrites(q.tx) {
						return fmt.Errorf("expected a registered read-only Store transaction")
					}
					rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
					txLockStates.Store(rec, state)
					defer txLockStates.Delete(rec)
					sub := *q
					sub.tx, sub.body = rec, jsonBytes(params)
					if err := authorizeOp(&sub, op); err != nil {
						return err
					}
					result, err := operations[op].h(&sub)
					if err != nil {
						return err
					}
					var recovery []contract.WorkStallRecovery
					switch reply := result.(type) {
					case contract.WorkStallsViewReply:
						recovery = reply.Recovery
					case contract.HomeViewReply:
						recovery = reply.Recovery
					default:
						return fmt.Errorf("unexpected %s reply type %T", op, result)
					}
					if len(recovery) != len(want) {
						return fmt.Errorf("recovery cards = %v, want %d", recovery, len(want))
					}
					seen := map[string]bool{}
					for _, card := range recovery {
						if title, ok := want[card.DecisionId]; !ok || seen[card.DecisionId] ||
							card.Title != title || card.TaskCode == "" || !slices.Equal(card.Choices, choices) {
							return fmt.Errorf("unexpected recovery card: %+v", card)
						}
						seen[card.DecisionId] = true
					}
					publications := c17StatementCalls(rec, "TaskLatestPublishedPR")
					probes := c17StatementCalls(rec, "TaskStallHasPublicationPrerequisite")
					if publications != wantPublicationCalls || probes != int64(len(want)) {
						return fmt.Errorf("%s publication/probe queries = %d/%d, want %d/%d",
							op, publications, probes, wantPublicationCalls, len(want))
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			included := doc{"projectIds": []string{project}}
			check(included, cards, 0)
			check(doc{"excludeProjectIds": []string{project}}, nil, 0)
			// A new snapshot sees the refusal and retains the publication lookup for just its card.
			refusal := newID()
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
				VALUES($1,$2,'review-not-converging',$3,'fleet','{}')`, refusal, "task:"+firstTask, project)
			check(included, cards, 1)
			lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id=$1`, refusal)
		})
	}
}
