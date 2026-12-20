package main

import (
	"errors"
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
var granted = true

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
		{"refusal on generic work-stall", awaitingRecovery, recoveryExhaustedStall, "missing typed review replan", "work-stall", 2008},
		{"approved exact-head review admission", awaitingDeliveryProof, recoveryExhaustedStall, "Its admission refusal is a technical blocker", "work-stall", 2220},
		{"typed pending replan without audit", awaitingReviewReplan, recoveryExhaustedStall, "Await the existing typed review replan", "work-stall", 2006},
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
			readCard := func(want string) {
				t.Helper()
				var projected contract.QuestionsListReply
				e.opInto(t, "questions_list", doc{"questionId": card, "includeEligibility": true}, e.ownerHeaders(), &projected)
				if len(projected.Questions) != 1 || projected.Questions[0].Id != card ||
					deref(projected.Questions[0].AnswerEligibility) != want {
					t.Fatalf("expected card %s with eligibility %q, got %+v", card, want, projected.Questions)
				}
			}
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
				// The old receipt used executionId and its execution is linked only through the task's session.
				legacyRun := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,session_id,project_id,kind,state,observation)
					VALUES($1,$2,$3,'tool_run','succeeded','confirmed')`, legacyRun, sid, project)
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
					VALUES($1,'publishing:fixture/project','publish_draft',$2,'fleet',$3)`,
					newID(), project, jsonBytes(doc{"provider": ref.Provider, "host": ref.Host, "repo": ref.Repo,
						"number": ref.Number, "branch": ref.Branch, "headSha": ref.Head, "executionId": legacyRun,
						"url": "https://gitlab.fixture.test/fixture/project/-/merge_requests/202", "state": "OPEN"}))
			case 2006:
				seedStallPublication(t, e, project, ref, "https://github.com/taskqorg/fleet/pull/2006")
				replan := reviewReplan{TaskID: id, Change: reviewConvergenceData{
					PRProvider: ref.Provider, PRHost: ref.Host, PRRepo: ref.Repo, PRBranch: ref.Branch,
					PRNumber: ref.Number, PRHead: ref.Head,
				}}
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data)
					VALUES($1,$2,'review-convergence',$3,'Invented exact pending replan',$4)`,
					newID(), reviewReplanCause(id), project, jsonBytes(replan))
			case 2220:
				approved = newID()
				lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$2 WHERE id=$1`, problem, manager)
				choice := contract.DeliveryAuthorityChoice{Label: "Allow one exact-head review", Consequence: "Authorize one additional review.", Grants: &granted}
				ref.Operation = "record_code_review"
				blocker := newID()
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id)
					VALUES($1,$2,'publishing-blocker',$3,'Invented review admission blocker',$4,$5)`,
					blocker, "publishing:"+blocker, project, jsonBytes(publishingBlockerData{Delivery: ref}), manager)
				approval := deliveryAuthorityQuestion{ProblemID: blocker, Policy: "invented-policy", Target: ref,
					Decision: contract.DeliveryAuthorityDecision{Authority: "project_policy", Recommendation: choice.Label, Choices: []contract.DeliveryAuthorityChoice{choice}}}
				lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
					VALUES($1,$2,$3,'operator_decision','answered','Invented review capacity decision',$4,$5,$6)`,
					approved, project, id, testOwnerEmail, choice.Label, jsonBytes(approval))
				seedStallPublication(t, e, project, ref, "https://github.com/taskqorg/fleet/pull/2220")
			case 2005, 2008:
				approved = newID()
				lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$2 WHERE id=$1`, problem, manager)
				lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
					VALUES($1,$2,$3,'operator_decision','answered','Narrow to terminal receipts',$4,'Narrow to terminal receipts',
					'{"escalation":"product"}')`, approved, project, id, testOwnerEmail)
				seedStallPublication(t, e, project, ref, fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", ref.Number))
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
					VALUES($1,$2,'review-not-converging',$3,'fleet',$4)`,
					newID(), "task:"+id, project, jsonBytes(reviewConvergenceAudit{Action: "refused_after_escalation",
						RequestedHead: ref.Head, WriterSessionID: sid, WriterExecutionID: run, FailCount: 3}))
				activeRun = newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,session_id,project_id,kind,state,observation)
					VALUES($1,$2,$3,$4,'agent_run','running','confirmed')`, activeRun, id, sid, project)
			}

			readCard("unavailable")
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
			var answered bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answered_at IS NOT NULL FROM question WHERE id=$1`, card).
				Scan(&answered); err != nil || answered {
				t.Fatalf("refused answer was recorded: %v (%v)", answered, err)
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
			if (tc.number == 2005 || tc.number == 2008 || tc.number == 2220) && deref(owner) != bot {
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
	}{
		{"enabled read-only", "Read-only %s follow-up. PR #2079 was installed.", true, true},
		{"disabled", "Read-only %s follow-up. PR #2079 was installed.", false, false},
		{"other change", "Read-only %s follow-up. PR #2080 was installed.", true, false},
		{"not the task", "Read-only follow-up of another task. PR #2079 was installed for %s.", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "failed")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3,
				completion_requirements='{"liveCheck":"Observe matching scheduled proof"}' WHERE id=$1`, id, project, awaitingRecovery)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			var code string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, id).Scan(&code); err != nil {
				t.Fatal(err)
			}
			scheduleSession := newID()
			lifecycleSQL(t, e, `INSERT INTO session(id,project_id,bot_id,subject,directed_by) VALUES($1,$2,$3,'problems',$4)`,
				scheduleSession, project, bot, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
				enabled,daily_time,daily_zone,effective_since,last_slot,fires)
				VALUES($1,$2,$3,1,'Scheduled proof','',$4::text,'daily',$5,'06:30','UTC',$6,'2026-12-13',1)`,
				newID(), scheduleSession, project, fmt.Sprintf(tc.text, code), tc.enabled, now.Add(-24*time.Hour))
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
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if got := wait.Reason != ""; got != tc.want {
				t.Fatalf("scheduled wait = %t (%q), want %t", got, wait.Reason, tc.want)
			}
		})
	}
}

func TestObservationMatchesInstalledChange(t *testing.T) {
	gh := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 2079, URL: "https://github.com/taskqorg/fleet/pull/2079", MergedAt: "2026-12-13T22:30:00Z"}
	gl := deliveryMergedPR{Repo: "gradus/dam", Number: 42, URL: "https://gitlab.example.com/gradus/dam/-/merge_requests/42", MergedAt: "2026-12-13T22:30:00Z"}
	for _, tc := range []struct {
		name  string
		text  string
		watch string
		pr    deliveryMergedPR
		want  bool
	}{
		{"bare PR matches installed repo", "Read-only T-FLT-1000 / P-2882 follow-up. Fleet delivery_history PR #2079 recorded uiOnSite.", "", gh, true},
		{"same repo URL", "Read-only T-FLT-1000 follow-up. https://github.com/taskqorg/fleet/pull/2079 installed.", "", gh, true},
		{"other repo URL", "Read-only T-FLT-1000 follow-up. https://github.com/other/repo/pull/2079 installed.", "", gh, false},
		{"same repo short ref", "Read-only T-FLT-1000 follow-up. taskqorg/fleet#2079 installed.", "", gh, true},
		{"other repo short ref", "Read-only T-FLT-1000 follow-up. other/repo#2079 installed.", "", gh, false},
		{"same repo prefixed prose", "Read-only T-FLT-1000 follow-up. taskqorg/fleet PR #2079 installed.", "", gh, true},
		{"other repo prefixed prose", "Read-only T-FLT-1000 follow-up. other/repo PR #2079 installed.", "", gh, false},
		{"other repo paren prose", "Read-only T-FLT-1000 follow-up. PR #2079 (other/repo) installed.", "", gh, false},
		{"other repo in prose", "Read-only T-FLT-1000 follow-up. PR #2079 in other/repo installed.", "", gh, false},
		{"other number", "Read-only T-FLT-1000 follow-up. PR #2080 installed.", "", gh, false},
		{"watch URL mismatch", "Read-only T-FLT-1000 follow-up. PR #2079 installed.", `{"pullRequestUrl":"https://github.com/other/repo/pull/2079"}`, gh, false},
		{"watch URL match", "Read-only T-FLT-1000 follow-up. PR #2079 installed.", `{"pullRequestUrl":"https://github.com/taskqorg/fleet/pull/2079"}`, gh, true},
		{"gitlab same repo URL", "Observe T-DAM-1 https://gitlab.example.com/gradus/dam/-/merge_requests/42 installed.", "", gl, true},
		{"gitlab other repo URL", "Observe T-DAM-1 https://gitlab.example.com/other/dam/-/merge_requests/42 installed.", "", gl, false},
		{"gitlab other repo short", "Observe T-DAM-1 other/dam!42 installed.", "", gl, false},
		{"gitlab PR kind mismatch", "Observe T-DAM-1 PR #42 installed.", "", gl, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := db.Trigger{Text: tc.text}
			if tc.watch != "" {
				tr.DeliveryWatch = []byte(tc.watch)
			}
			if got := observationMatchesInstalledChange(tr, tc.pr); got != tc.want {
				t.Fatalf("observationMatchesInstalledChange = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestScheduledObservationGatesAllSettlementPaths(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	now := time.Now().UTC().Truncate(time.Second)
	installedAt := now.Add(-4 * time.Hour)
	futureSlot := now.Add(2 * time.Hour).UTC().Format("15:04")

	seedInstalled := func(t *testing.T, liveCheck, workerOutcome string, workerEndedAt time.Time, prNum int64) (string, string, string, string, deliveryMergedPR) {
		t.Helper()
		id, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, run, workerOutcome)
		reqs := `{"visualImpact":"nonvisual"}`
		if liveCheck != "" {
			reqs = fmt.Sprintf(`{"visualImpact":"nonvisual","liveCheck":%q}`, liveCheck)
		}
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3,
			completion_requirements=$4::jsonb,created_at=$5,state_at=$6 WHERE id=$1`,
			id, project, awaitingRecovery, reqs, taskOutcomeSince.Add(time.Minute), installedAt)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,started_at=$3,ended_at=$4 WHERE id=$1`,
			run, project, workerEndedAt.Add(-time.Minute), workerEndedAt)
		var code string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, id).Scan(&code); err != nil {
			t.Fatal(err)
		}
		pr := installedRecoveryTestPR(sid, installedAt.Add(-10*time.Minute))
		pr.Number = prNum
		pr.URL = fmt.Sprintf("https://github.com/taskqorg/fleet/pull/%d", prNum)
		pr.DeliveredAt = installedAt.Format(time.RFC3339)
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value)
			VALUES($1,'publishing:fixture','publish_draft',$2,'fleet',$3)`,
			newID(), project, jsonBytes(doc{
				"provider": "github", "host": "github.com", "repo": githubPublicRepo,
				"number": pr.Number, "branch": pr.Branch, "headSha": pr.HeadSHA,
				"sourceExecutionId": run, "url": pr.URL, "state": "OPEN",
			}))
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, task, pr)
		}); err != nil {
			t.Fatal(err)
		}
		return id, sid, run, code, pr
	}

	addFollowup := func(t *testing.T, sid, text string, enabled bool, effectiveSince time.Time) string {
		t.Helper()
		tid := newID()
		lifecycleSQL(t, e, `INSERT INTO trigger(id,session_id,project_id,revision,name,preset_id,text,when_kind,
			enabled,daily_time,daily_zone,effective_since,last_slot,fires)
			VALUES($1,$2,$3,1,'Scheduled Bugsink observation','',$4::text,'daily',$5,$6,'UTC',$7,'',0)`,
			tid, sid, project, text, enabled, futureSlot, effectiveSince)
		return tid
	}

	// Acceptance (1) & (5): enabled future follow-up of installed change (no typed liveCheck),
	// with old incomplete-worker report and expired recovery lease.
	t.Run("pending_followup_blocks_all_settlement_and_lease_expiry", func(t *testing.T) {
		// Publisher finished before install, then an interim post-install turn ended failed.
		id, sid, pubRun, code, pr := seedInstalled(t, "", "succeeded", installedAt.Add(-20*time.Minute), 2079)
		failedRun := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,session_id,project_id,kind,state,observation,started_at,ended_at,data)
			VALUES($1,$2,$3,$4,'agent_run','succeeded','confirmed',$5,$6,'{"report":{"outcome":"failed","summary":"interim report before 24h window"}}'::jsonb)`,
			failedRun, id, sid, project, installedAt.Add(time.Minute), installedAt.Add(2*time.Minute))
		// Expired recovery lease (>90m ago).
		lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,execution_id,deadline) VALUES($1,$2,$3)`,
			id, failedRun, installedAt.Add(90*time.Minute))
		addFollowup(t, sid, fmt.Sprintf("Read-only %s / P-2882 follow-up. Fleet delivery_history PR #2079 recorded installation.", code), true, installedAt.Add(4*time.Minute))

		// Reducer across expired lease: stays waiting, no gap Problem, no offer.
		var disposition string
		var due time.Time
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			var err error
			disposition, due, err = decideTaskAction(q, now, db.TaskWake{SourceID: id})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if due.IsZero() || !strings.Contains(disposition, "Scheduled Bugsink observation") {
			t.Fatalf("expected scheduled wait from reducer, got disposition=%q due=%v", disposition, due)
		}
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
		if detail.State != "waiting" {
			t.Fatalf("expected task waiting, got %q", detail.State)
		}
		if detail.DeliveredResult != nil {
			t.Fatalf("expected no delivered offer, got %+v", detail.DeliveredResult)
		}
		if detail.Outcome == nil || detail.Outcome.Delivery != "installed" || deref(detail.Outcome.Proof) != "not_yet_proven" {
			t.Fatalf("expected installed + not_yet_proven, got %+v", detail.Outcome)
		}
		var gapCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx,
			`SELECT count(*) FROM problem WHERE source='delivery-verification-gap' AND data->>'taskId'=$1`, id).Scan(&gapCount); err != nil || gapCount != 0 {
			t.Fatalf("expected no gap Problem, got count=%d err=%v", gapCount, err)
		}

		// taskDeliveryVerified must be false.
		var verified bool
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			verified, err = taskDeliveryVerified(q, task, "", pr)
			return err
		}); err != nil || verified {
			t.Fatalf("taskDeliveryVerified = %t (%v), want false", verified, err)
		}

		// Ordinary acceptance request refused with 409.
		if code, body := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", doc{"taskId": id}, e.ownerHeaders()); code != 409 {
			t.Fatalf("task_request_acceptance = %d %v, want 409", code, body)
		}

		// Seed a recovery Problem and verify problem_recover offer & complete_with_gap both refuse with 409.
		problem := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data)
			VALUES($1,$2,'task-recovery',$3,'Delivery recovery fixture',$4)`,
			problem, taskRecoveryCause(id, "delivery"), project, jsonBytes(doc{"taskId": id, "executionId": failedRun, "kind": "delivery"}))
		if code, body := e.callJSON(t, "POST", "/api/ops/problem_recover",
			doc{"id": problem, "action": "offer", "reason": "Try operator offer while scheduled wait is pending"}, e.ownerHeaders()); code != 409 {
			t.Fatalf("problem_recover offer = %d %v, want 409", code, body)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/problem_recover",
			doc{"id": problem, "action": "complete_with_gap", "reason": "Try gap settlement while scheduled wait is pending"}, e.ownerHeaders()); code != 409 {
			t.Fatalf("problem_recover complete_with_gap = %d %v, want 409", code, body)
		}

		// Existing "not checked" Delivered offer: task_accept refused with 409.
		notCheckedOffer := deliveredTaskResult{
			questionData: questionData{
				EarlierResult: true, Delivery: &pr,
				FailedCheckExecutionID: failedRun, FailedCheckSummary: "interim report before 24h window",
			},
			ResultID: newID(), ExecutionID: pubRun, OfferedBy: testOwnerEmail, Summary: "not checked: interim", At: now,
		}
		lifecycleSQL(t, e, `UPDATE task SET wait_reason=$2,delivered_result=$3 WHERE id=$1`,
			id, deliveredResult, jsonBytes(notCheckedOffer))
		if code, body := e.callJSON(t, "POST", "/api/ops/task_accept",
			doc{"taskId": id, "resultId": notCheckedOffer.ResultID}, e.ownerHeaders()); code != 409 {
			t.Fatalf("task_accept on not-checked Delivered offer = %d %v, want 409", code, body)
		}

		// Existing ordinary Delivered offer: task_accept refused with 409.
		ordinaryOffer := deliveredTaskResult{
			questionData: questionData{Delivery: &pr},
			ResultID:     newID(), ExecutionID: pubRun, OfferedBy: deliveryActor, Summary: "PR #2079 delivered", At: now,
		}
		lifecycleSQL(t, e, `UPDATE task SET wait_reason=$2,delivered_result=$3 WHERE id=$1`,
			id, deliveredResult, jsonBytes(ordinaryOffer))
		if code, body := e.callJSON(t, "POST", "/api/ops/task_accept",
			doc{"taskId": id, "resultId": ordinaryOffer.ResultID}, e.ownerHeaders()); code != 409 {
			t.Fatalf("task_accept on ordinary Delivered offer = %d %v, want 409", code, body)
		}
	})

	// Acceptance (2): mature follow-up with recorded evidence ends the wait and settles normally.
	t.Run("mature_followup_ends_wait_and_settles", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			liveCheck string
			prNum     int64
		}{
			{"without_typed_live_check", "", 2081},
			{"with_typed_live_check", "Observe 24h Bugsink window", 2082},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id, sid, _, code, pr := seedInstalled(t, tc.liveCheck, "succeeded", installedAt.Add(-20*time.Minute), tc.prNum)
				addFollowup(t, sid, fmt.Sprintf("Read-only %s follow-up. PR #%d recorded installation.", code, tc.prNum), true, installedAt.Add(5*time.Minute))

				// Record mature evidence after installation and trigger effective_since.
				var key string
				if tc.liveCheck != "" {
					if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						task, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						key = taskDeliveryCheckKey(task, tc.liveCheck, pr)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				report := doc{"outcome": "succeeded", "summary": "Mature 24h observation verified clean"}
				if key != "" {
					report["liveCheck"] = key
				}
				matureRun := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,task_id,session_id,project_id,kind,state,observation,started_at,ended_at,data)
					VALUES($1,$2,$3,$4,'agent_run','succeeded','confirmed',$5,$6,$7::jsonb)`,
					matureRun, id, sid, project, now.Add(-2*time.Minute), now.Add(-time.Minute), jsonBytes(doc{"report": report}))

				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
				if detail.Outcome == nil || deref(detail.Outcome.Proof) != "proven" {
					t.Fatalf("expected proof=proven after mature evidence, got %+v", detail.Outcome)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					_, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: id})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
				if detail.State != "completed" {
					t.Fatalf("expected completed after mature follow-up, got state=%q wait=%q", detail.State, deref(detail.WaitReason))
				}
			})
		}
	})

	// Acceptance (3): disabled, missing, other-number, and same-number-other-repository follow-ups settle as before.
	t.Run("non_matching_followups_do_not_hold", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			text    string
			enabled bool
			add     bool
			prNum   int64
		}{
			{"disabled", "Read-only %s follow-up. PR #2091 installed.", false, true, 2091},
			{"missing", "", false, false, 2092},
			{"other_number", "Read-only %s follow-up. PR #9999 installed.", true, true, 2093},
			{"same_number_other_repo", "Read-only %s follow-up. other/repo#2094 installed.", true, true, 2094},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id, sid, _, code, _ := seedInstalled(t, "", "succeeded", installedAt.Add(-20*time.Minute), tc.prNum)
				if tc.add {
					addFollowup(t, sid, fmt.Sprintf(tc.text, code), tc.enabled, installedAt.Add(5*time.Minute))
				}
				var detail contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
				if detail.Outcome == nil || deref(detail.Outcome.Proof) != "proven" {
					t.Fatalf("expected proof=proven for %s, got %+v", tc.name, detail.Outcome)
				}
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					_, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: id})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				e.opInto(t, "task_get", doc{"taskId": id}, e.ownerHeaders(), &detail)
				if detail.State != "completed" {
					t.Fatalf("expected completed for %s, got state=%q", tc.name, detail.State)
				}
			})
		}
	})

	// Acceptance (4): installed task with no scheduled observation (with and without typed live check) unchanged.
	t.Run("no_scheduled_observation_unchanged", func(t *testing.T) {
		// Without typed liveCheck: proven and settles.
		id1, _, _, _, _ := seedInstalled(t, "", "succeeded", installedAt.Add(-20*time.Minute), 2095)
		var d1 contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": id1}, e.ownerHeaders(), &d1)
		if d1.Outcome == nil || deref(d1.Outcome.Proof) != "proven" {
			t.Fatalf("no-check task proof = %+v, want proven", d1.Outcome)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: id1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		e.opInto(t, "task_get", doc{"taskId": id1}, e.ownerHeaders(), &d1)
		if d1.State != "completed" {
			t.Fatalf("no-check task state = %q, want completed", d1.State)
		}

		// With typed liveCheck (unverified): stays not_yet_proven and does not settle.
		id2, _, _, _, pr2 := seedInstalled(t, "Check live health", "succeeded", installedAt.Add(-20*time.Minute), 2096)
		var d2 contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": id2}, e.ownerHeaders(), &d2)
		if d2.Outcome == nil || deref(d2.Outcome.Proof) != "not_yet_proven" {
			t.Fatalf("unverified live-check task proof = %+v, want not_yet_proven", d2.Outcome)
		}
		var verified bool
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			task, err := taskLoad(q, id2)
			if err != nil {
				return err
			}
			verified, err = taskDeliveryVerified(q, task, "Check live health", pr2)
			return err
		}); err != nil || verified {
			t.Fatalf("unverified live-check taskDeliveryVerified = %t (%v), want false", verified, err)
		}
	})
}

// Only the recommended answer on the exact-head review holds recovery. A declined
// or unanswered capacity decision, or another operation, leaves the owner path.
func TestReviewCapacityDecisionHoldsOnlyWhenApproved(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	allow := contract.DeliveryAuthorityChoice{Label: "Allow one exact-head review", Consequence: "Authorize one review.", Grants: &granted}
	keep := contract.DeliveryAuthorityChoice{Label: "Keep the current run limit", Consequence: "Wait."}
	for _, tc := range []struct {
		name, state, answer, op string
		held, spent, closed     bool
		reopened, otherHost     bool
		olderExternal           bool
	}{
		{"approved", "answered", allow.Label, "record_code_review", true, false, false, false, false, false},
		{"declined", "answered", keep.Label, "record_code_review", false, false, false, false, false, false},
		{"unanswered", "open", "", "record_code_review", false, false, false, false, false, false},
		{"other operation", "answered", allow.Label, "publish_draft", false, false, false, false, false, false},
		{"spent by a recorded review", "answered", allow.Label, "record_code_review", false, true, false, false, false, false},
		{"blocker closed", "answered", allow.Label, "record_code_review", false, false, true, false, false, false},
		{"blocker closed and reopened", "answered", allow.Label, "record_code_review", false, false, false, true, false, false},
		{"approval on another host", "answered", allow.Label, "record_code_review", false, false, false, false, true, false},
		{"unmarked allow label", "answered", "Allow no additional review", "record_code_review", false, false, false, false, false, false},
		{"unmarked grant label", "answered", "Grant one exact-head review", "record_code_review", false, false, false, false, false, false},
		{"answer matching no choice", "answered", "Allow one exact-head review.", "record_code_review", false, false, false, false, false, false},
		{"declined grant behind an older external decision", "answered", keep.Label, "record_code_review", false, false, false, false, false, true},
		{"open grant behind an older external decision", "open", "", "record_code_review", false, false, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "failed")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			ref := deliveryBlocker{Provider: "github", Host: "github.com", Repo: githubPublicRepo, Number: 2220, Branch: "fleet/" + sid,
				Head: strings.Repeat("a", 40), Task: id, Session: sid, Execution: run, Operation: tc.op}
			blocker := newID()
			blockerState := "open"
			if tc.closed {
				blockerState = "closed"
			}
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,state,owner_bot_id)
				VALUES($1,$2,'publishing-blocker',$3,'Invented review admission blocker',$4,$5,'invented-duty-bot')`,
				blocker, "publishing:"+blocker, project, jsonBytes(publishingBlockerData{Delivery: ref}), blockerState)
			if tc.reopened {
				lifecycleSQL(t, e, `UPDATE problem SET reopened=reopened+1 WHERE id=$1`, blocker)
			}
			if tc.olderExternal {
				// An older maintainer decision on the same head keeps its hold under any grant that holds nothing.
				choice := contract.DeliveryAuthorityChoice{Label: "Close PR, keep branch", Consequence: "The maintainer closes it."}
				external := deliveryAuthorityQuestion{ProblemID: newID(), Policy: "invented-policy", Target: ref,
					Decision: contract.DeliveryAuthorityDecision{Authority: "external_authority", Choices: []contract.DeliveryAuthorityChoice{choice}}}
				lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
					VALUES($1,$2,$3,'operator_decision','answered','Invented maintainer decision',$4,$5,$6)`,
					newID(), project, id, testOwnerEmail, choice.Label, jsonBytes(external))
			}
			approval := deliveryAuthorityQuestion{ProblemID: blocker, Policy: "invented-policy", Target: ref,
				Decision: contract.DeliveryAuthorityDecision{Authority: "project_policy", Recommendation: allow.Label,
					Choices: []contract.DeliveryAuthorityChoice{allow, keep, {Label: "Allow no additional review"}, {Label: "Allow no\u00a0additional review"}, {Label: "Allow zero extra reviews"}, {Label: "Grant one exact-head review"}}}}
			if tc.otherHost {
				// Same task, slug, number, branch and head on a second forge binding: a different repository.
				approval.Target.Host = "github.example.test"
			}
			var answer *string
			if tc.answer != "" {
				answer = &tc.answer
			}
			lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
				VALUES($1,$2,$3,'operator_decision',$4,'Invented review capacity decision',$5,$6,$7)`,
				newID(), project, id, tc.state, testOwnerEmail, answer, jsonBytes(approval))
			seedStallPublication(t, e, project, ref, "https://github.com/taskqorg/fleet/pull/2220")
			if tc.spent {
				lifecycleSQL(t, e, `INSERT INTO audit_log (id, project_id, target, field, actor, value) VALUES ($1,$2,$3,'code-review','test',$4)`,
					newID(), project, "forge:"+githubPublicRepo+":"+ref.Head, jsonBytes(map[string]any{"headSha": ref.Head, "branch": ref.Branch, "host": ref.Host, "provider": ref.Provider}))
			}
			var wait taskStallWait
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				wait, err = taskStallPrerequisite(q, task, now)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if (wait.Reason != "") != (tc.held || tc.olderExternal) || wait.Duty != tc.held {
				t.Errorf("held=%v duty=%v, want held=%v duty=%v", wait.Reason != "", wait.Duty, tc.held || tc.olderExternal, tc.held)
			}
			// Repeating the escalation for a held grant never reopens the owner decision.
			var escalated error
			_ = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), blocker)
				if err != nil {
					escalated = err
					return nil
				}
				d := approval.Decision
				d.Check, d.Diagnosis, d.Attempts, d.Uncertainty, d.Waiting = "Review admission", "Admission refused the review.", "Rechecked admission.", "The refusal cause.", "The review."
				d.Choices = []contract.DeliveryAuthorityChoice{allow, keep}
				_, escalated = askDeliveryAuthority(q, p, &contract.ProblemEscalateRequest{Id: blocker, Kind: "authority", Text: "May the task run one exact-head review?", DeliveryAuthority: &d}, sid, "invented-duty-bot")
				return errors.New("roll back the escalation")
			})
			if regranted := escalated != nil && strings.Contains(escalated.Error(), "already granted this exact-head review"); regranted != tc.held {
				t.Errorf("repeat escalation refused as granted=%v, want %v: %v", regranted, tc.held, escalated)
			}
		})
	}
}

func TestGrantMarkerOnlyOnGrantAuthority(t *testing.T) {
	for _, authority := range []contract.DeliveryAuthorityKind{"external_authority", "product_decision", "project_grant", "project_policy"} {
		d := contract.DeliveryAuthorityDecision{Authority: authority, Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w", Recommendation: "Allow",
			Choices: []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x", Grants: &granted}, {Label: "Keep", Consequence: "y"}}}
		_, _, _, err := deliveryAuthorityCopy("title", d)
		grant := authority == "project_grant" || authority == "project_policy"
		if (err == nil) != grant {
			t.Errorf("%s: err=%v, want accepted=%v", authority, err, grant)
		}
	}
	allow := contract.DeliveryAuthorityChoice{Label: "Allow", Consequence: "x", Grants: &granted}
	keep := contract.DeliveryAuthorityChoice{Label: "Keep", Consequence: "y"}
	markedKeep := keep
	markedKeep.Grants = &granted
	for _, tc := range []struct {
		name           string
		recommendation string
		choices        []contract.DeliveryAuthorityChoice
		ok             bool
	}{
		{"one marked recommended choice", "Allow", []contract.DeliveryAuthorityChoice{allow, keep}, true},
		{"marked decline", "Allow", []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x"}, markedKeep}, false},
		{"every choice marked", "Allow", []contract.DeliveryAuthorityChoice{allow, markedKeep}, false},
		{"marked choice not recommended", "Keep", []contract.DeliveryAuthorityChoice{allow, keep}, false},
	} {
		d := contract.DeliveryAuthorityDecision{Authority: "project_grant", Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w",
			Recommendation: tc.recommendation, Choices: tc.choices}
		_, _, card, err := deliveryAuthorityCopy("title", d)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want accepted=%v", tc.name, err, tc.ok)
		}
		if tc.ok && !strings.Contains(card, "Allow — x "+grantingChoiceNote) {
			t.Errorf("%s: card %q does not show which answer approves", tc.name, card)
		}
	}
}
