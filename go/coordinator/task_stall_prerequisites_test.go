package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A stale generic card must neither block a known prerequisite nor replace an
// authorized decision. Exercise the question operation and the work-stall audit
// against synthetic retained records, without running a trigger or forge call.
func TestWorkStallPreservesRecoveryPrerequisites(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Fixture Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	manager := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": manager, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Fixture task manager", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
	}}, e.ownerHeaders(), &doc{})
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, wait, kind, want, escalation string
		number                             int64
	}{
		{"scheduled installation observation", awaitingRecovery, "idle", "2026-12-14 06:30 UTC", "work-stall", 2036},
		{"scheduled read-only installation observation", awaitingRecovery, "idle", "2026-12-14 06:30 UTC", "work-stall", 2079},
		{"approved maintainer closure", awaitingDeliveryProof, recoveryExhaustedStall, "Close the MR in GitLab and preserve its source branch.", "work-stall", 202},
		{"missing typed review replan", awaitingRecovery, recoveryExhaustedStall, "missing typed review replan", "only-you", 2005},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run, problem, card := newID(), newID(), newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "failed")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3,
				expected_outcome='Approved fixture scope' WHERE id=$1`, id, project, tc.wait)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-3*time.Hour))
			var code string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, id).Scan(&code); err != nil {
				t.Fatal(err)
			}

			since := now.Add(-2 * time.Hour)
			kind := tc.kind
			if kind == "idle" {
				kind = "stalled"
			}
			cause := taskRecoveryCause(id, kind)
			key := workStallKey{TaskID: id, ExecutionID: run, Kind: tc.kind, State: "waiting", WaitReason: tc.wait, IdleSince: since.UnixMicro()}
			evidence := workStallEvidence{TaskID: id, ExecutionID: run, Kind: tc.kind, Reason: "Invented generic stall", Key: &key}
			d := workStallDecision{ProblemID: problem, StallEscalation: true, Key: &key, Escalation: tc.escalation}
			var options []string
			if tc.escalation == "work-stall" {
				d.Actions = []string{"diagnose", "cancel"}
				options = []string{say("en", "stall_diagnose", ""), say("en", "stall_cancel", "")}
			}
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage)
				VALUES($1,$2,'task-recovery',$3,'Invented generic stall',$4,$5,'owner')`, problem, cause, project, jsonBytes(evidence), since)
			lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
				VALUES($1,$2,'operator_decision','Invented generic recovery','fleet',$3,$4,$5)`,
				card, project, testOwnerEmail, jsonBytes(d), jsonBytes(options))
			lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)

			ref := deliveryBlocker{Provider: "github", Host: "github.com", Repo: githubPublicRepo,
				Number: tc.number, Branch: "fleet/" + sid, Head: strings.Repeat("a", 40), Task: id, Session: sid, Execution: run}
			var approved, schedule, activeRun string
			switch tc.number {
			case 2036, 2079:
				schedule = newID()
				scheduleSession := newID()
				pr := installedRecoveryTestPR(sid, now.Add(-4*time.Hour))
				pr.Number, pr.URL = tc.number, fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", tc.number)
				text := fmt.Sprintf("Observe %s after PR #2036 installation.", code)
				if tc.number == 2079 {
					text = fmt.Sprintf("Read-only %s / P-2882 follow-up. Fleet delivery_history PR #2079 recorded the installation. At maturity read the observation.", code)
				}
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"liveCheck":"Observe matching scheduled proof"}' WHERE id=$1`, id)
				lifecycleSQL(t, e, `INSERT INTO session(id,project_id,bot_id,subject,directed_by) VALUES($1,$2,$3,'problems',$4)`,
					scheduleSession, project, bot, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
					enabled,daily_time,daily_zone,effective_since,last_slot,fires)
					VALUES($1,$2,$3,1,'Scheduled fixture proof','',$4::text,'daily',true,'06:30','UTC',$5,'2026-12-13',1)`,
					schedule, scheduleSession, project, text, now.Add(-24*time.Hour))
				lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
					enabled,daily_time,daily_zone,effective_since,last_slot,fires)
					VALUES($1,$2,$3,1,'Unrelated reminder','','Remind the team about '||$4::text||' and PR #2036.','daily',true,'05:30','UTC',$5,'2026-12-13',1)`,
					newID(), scheduleSession, project, code, now.Add(-24*time.Hour))
				for _, instruction := range []string{
					"Do not observe " + code + " after PR #2036 installation. Send a reminder only.",
					"Observe " + code + " after PR #2043 installation. PR #2036 was verified separately.",
				} {
					lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
						enabled,daily_time,daily_zone,effective_since,last_slot)
						VALUES($1,$2,$3,1,'Unrelated observation','',''||$4::text,'daily',true,'05:30','UTC',$5,'2026-12-13')`,
						newID(), scheduleSession, project, instruction, now.Add(-24*time.Hour))
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					return retainTaskDelivery(q, task, pr)
				}); err != nil {
					t.Fatal(err)
				}
			case 202:
				ref.Provider, ref.Host, ref.Repo = "gitlab", "gitlab.fixture.test", "fixture/project"
				approved = newID()
				choice := contract.DeliveryAuthorityChoice{Label: "Close MR, keep branch", Consequence: tc.want}
				approval := deliveryAuthorityQuestion{ProblemID: newID(), Policy: "invented-policy", Target: ref,
					Decision: contract.DeliveryAuthorityDecision{Authority: "external_authority", Choices: []contract.DeliveryAuthorityChoice{choice}}}
				lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
					VALUES($1,$2,$3,'operator_decision','answered','Invented maintainer decision',$4,$5,$6)`,
					approved, project, id, testOwnerEmail, choice.Label, jsonBytes(approval))
				seedStallPublication(t, e, project, ref, "https://gitlab.fixture.test/fixture/project/-/merge_requests/202")
			case 2005:
				approved = newID()
				lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$2 WHERE id=$1`, problem, manager)
				lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
					VALUES($1,$2,$3,'operator_decision','answered','Narrow to terminal receipts',$4,'Narrow to terminal receipts',
					'{"escalation":"product"}')`, approved, project, id, testOwnerEmail)
				seedStallPublication(t, e, project, ref, "https://github.com/taskqorg/fleet/pull/2005")
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
					VALUES($1,$2,'review-not-converging',$3,'fleet',$4)`,
					newID(), "task:"+id, project, jsonBytes(reviewConvergenceAudit{Action: "refused_after_escalation",
						RequestedHead: ref.Head, WriterSessionID: sid, WriterExecutionID: run, FailCount: 3}))
				activeRun = newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,session_id,project_id,kind,state,observation)
					VALUES($1,$2,$3,$4,'agent_run','running','confirmed')`, activeRun, id, sid, project)
			}

			answer := "Diagnose this"
			if len(options) > 0 {
				answer = options[0]
			}
			status, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": card, "answer": answer}, e.ownerHeaders())
			answerReason := tc.want
			if schedule != "" {
				answerReason = "Scheduled fixture proof"
			}
			if status != 409 || !strings.Contains(fmt.Sprint(reply), answerReason) {
				t.Errorf("generic card was actionable before audit: %d %v", status, reply)
			}
			for range 2 {
				if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
					t.Fatal(err)
				}
			}
			var text, cardState, problemState, withdrawal, waitReason, outcome, head string
			var questionID, owner *string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.text,p.state,p.question_id,p.owner_bot_id,q.state,
				coalesce(q.data#>>'{withdrawal,kind}',''),t.wait_reason,t.expected_outcome,coalesce(p.data#>>'{recoveryWait,head}','')
				FROM problem p JOIN question q ON q.id=$2 JOIN task t ON t.id=$3 WHERE p.id=$1`, problem, card, id).
				Scan(&text, &problemState, &questionID, &owner, &cardState, &withdrawal, &waitReason, &outcome, &head); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text, tc.want) || problemState != "open" || questionID != nil || cardState != "withdrawn" ||
				withdrawal != "recovery_prerequisite" || waitReason != tc.wait || outcome != "Approved fixture scope" {
				t.Errorf("wrong retained recovery: %q, Problem %s with card %v, old card %s (%s), task wait %q, scope %q",
					text, problemState, questionID, cardState, withdrawal, waitReason, outcome)
			}
			if tc.number == 2005 && deref(owner) != bot {
				t.Errorf("missing typed replan was not routed to Problems duty: %v", owner)
			}
			if head != ref.Head {
				t.Error("recovery routing lost its exact head binding")
			}
			if tc.number == 202 && !strings.Contains(text, ref.Branch) {
				t.Errorf("approval lost its exact branch: %q", text)
			}
			if approved != "" {
				var state string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id=$1`, approved).Scan(&state); err != nil || state != "answered" {
					t.Errorf("prior approval state = %q, %v", state, err)
				}
			}
			if schedule != "" {
				var enabled bool
				var fires int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT enabled,fires FROM trigger WHERE id=$1`, schedule).Scan(&enabled, &fires); err != nil || !enabled || fires != 1 {
					t.Errorf("schedule changed: enabled=%v fires=%d (%v)", enabled, fires, err)
				}
			}
			if tc.number == 202 {
				// Ordinary settlement can reclassify the failed primary turn as
				// awaiting recovery. That label must not displace the approval.
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					_, err := settleTask(q, id, "")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
					t.Fatal(err)
				}
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.wait_reason,p.state,coalesce(p.data#>>'{recoveryWait,head}','')
					FROM task t,problem p WHERE t.id=$1 AND p.id=$2`, id, problem).Scan(&waitReason, &problemState, &head); err != nil ||
					waitReason != awaitingRecovery || problemState != "open" || head != ref.Head {
					t.Errorf("settlement lost maintainer prerequisite: wait=%q Problem=%q exact head=%v (%v)",
						waitReason, problemState, head == ref.Head, err)
				}
			}
			if tc.number == 2005 {
				older := reviewReplan{TaskID: id, Change: reviewConvergenceData{
					PRProvider: ref.Provider, PRHost: ref.Host, PRRepo: ref.Repo, PRBranch: ref.Branch, PRNumber: ref.Number,
					PRHead: strings.Repeat("b", 40),
				}}
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data)
					VALUES($1,$2,'review-convergence',$3,'Invented older replan',$4)`, newID(), reviewReplanCause(id), project, jsonBytes(older))
				lifecycleSQL(t, e, `UPDATE task SET wait_reason=$2 WHERE id=$1`, id, awaitingReviewReplan)
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
					VALUES($1,$2,'review-not-converging',$3,'fleet',$4)`,
					newID(), "task:"+id, project, jsonBytes(reviewConvergenceAudit{Action: "replan_pending",
						RequestedHead: ref.Head, WriterSessionID: sid, WriterExecutionID: run, FailCount: 3,
						Replan: &reviewConvergenceRefusal{TaskID: id, RequestedHead: ref.Head}}))
				if err := auditWorkStalls(e.ctx, e.app, now); err != nil {
					t.Fatal(err)
				}
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text,owner_bot_id FROM problem WHERE id=$1`, problem).Scan(&text, &owner); err != nil ||
					!strings.Contains(text, tc.want) || deref(owner) != bot {
					t.Errorf("older replan displaced exact-head routing: %q owner=%v (%v)", text, owner, err)
				}
			}
			wantRuns := 1
			if activeRun != "" {
				wantRuns++
				var active bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state='running' AND data->>'stopRequested' IS DISTINCT FROM 'true'
					FROM execution WHERE id=$1`, activeRun).Scan(&active); err != nil || !active {
					t.Errorf("recovery interrupted active work: active=%v (%v)", active, err)
				}
			}
			var runs int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE task_id=$1`, id).Scan(&runs); err != nil || runs != wantRuns {
				t.Errorf("recovery replayed task work: runs=%d want=%d (%v)", runs, wantRuns, err)
			}
		})
	}
}

func seedStallPublication(t *testing.T, e *testCoordEnv, project string, target deliveryBlocker, url string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
		VALUES($1,'publishing:fixture','publish_draft',$2,'fleet',$3)`,
		newID(), project, jsonBytes(doc{"provider": target.Provider, "host": target.Host, "repo": target.Repo,
			"number": target.Number, "branch": target.Branch, "headSha": target.Head, "sourceExecutionId": target.Execution,
			"url": url, "state": "OPEN"}))
}

// A read-only observation schedule owns the wait only while it is enabled,
// names the task and binds the installed change. Otherwise recovery stays visible.
func TestScheduledObservationWaitControls(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Fixture Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	now := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, text string
		enabled    bool
		want       bool
		noCheck    bool
		fired      bool
	}{
		{"enabled read-only", "Read-only %s follow-up. PR #2079 was installed.", true, true, false, false},
		{"disabled", "Read-only %s follow-up. PR #2079 was installed.", false, false, false, false},
		{"other change", "Read-only %s follow-up. PR #2080 was installed.", true, false, false, false},
		{"same number in another repository", "Read-only %s follow-up. example/other#2079 was installed.", true, false, false, false},
		{"not the task", "Read-only follow-up of another task. PR #2079 was installed for %s.", true, false, false, false},
		{"enabled without typed live check", "Read-only %s follow-up. PR #2079 was installed.", true, true, true, false},
		{"disabled without typed live check", "Read-only %s follow-up. PR #2079 was installed.", false, false, true, false},
		{"missing follow-up without typed live check", "Read-only follow-up of another task. PR #2079 was installed for %s.", true, false, true, false},
		{"mature: ran after installation", "Read-only %s follow-up. PR #2079 was installed.", true, false, true, true},
		{"mature with typed live check", "Read-only %s follow-up. PR #2079 was installed.", true, false, false, true},
		{"nested group of another repository", "Read-only %s follow-up. division/taskqorg/fleet#2079 was installed.", true, false, true, false},
		{"dotted group of another repository", "Read-only %s follow-up. division.ops/taskqorg/fleet#2079 was installed.", true, false, true, false},
		{"same path on another host", "Read-only %s follow-up. https://gitlab.example.com/taskqorg/fleet/pull/2079 was installed.", true, false, true, false},
		{"exact qualified reference", "Read-only %s follow-up. taskqorg/fleet#2079 was installed.", true, true, true, false},
		{"valid first reference, later other repository", "Read-only %s follow-up. PR #2079 was installed; compare example/other#2079.", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "failed")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3,
				completion_requirements='{"liveCheck":"Observe matching scheduled proof"}' WHERE id=$1`, id, project, awaitingRecovery)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			if tc.noCheck {
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{}' WHERE id=$1`, id)
			}
			var code string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, id).Scan(&code); err != nil {
				t.Fatal(err)
			}
			var fired *time.Time
			if tc.fired {
				at := now.Add(-time.Hour)
				fired = &at
			}
			scheduleSession := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,project_id,bot_id,subject,directed_by) VALUES($1,$2,$3,'problems',$4)`,
				scheduleSession, project, bot, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
				enabled,daily_time,daily_zone,effective_since,last_slot,fires,last_fire_at)
				VALUES($1,$2,$3,1,'Scheduled proof','',$4::text,'daily',$5,'06:30','UTC',$6,'2026-12-13',1,$7)`,
				newID(), scheduleSession, project, fmt.Sprintf(tc.text, code), tc.enabled, now.Add(-24*time.Hour), fired)
			pr := installedRecoveryTestPR(sid, now.Add(-4*time.Hour))
			pr.Number, pr.URL = 2079, "https://github.com/taskqorg/fleet/pull/2079"
			var wait taskStallWait
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, task, pr); err != nil {
					return err
				}
				wait, err = scheduledStallObservation(q, task, now)
				if err != nil {
					return err
				}
				if tc.noCheck {
					// An installed task without a typed check is proven only once no scheduled observation is pending.
					proof, err := taskOutcomeVerification(q, task, db.TaskDeliveryResult{TaskID: id, ProjectID: task.ProjectID}, pr, now)
					if err != nil {
						return err
					}
					if tc.want == (proof.verdict == "proven") {
						return fmt.Errorf("proof verdict %q with scheduled wait %t", proof.verdict, tc.want)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := wait.Reason != ""; got != tc.want {
				t.Fatalf("scheduled wait = %t (%q), want %t", got, wait.Reason, tc.want)
			}
		})
	}
}
