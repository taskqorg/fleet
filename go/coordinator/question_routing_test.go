package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTechnicalBlockerProjectPMEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "hello-world"
	const pm, duty, alternate, revoked = "invented-pm", "invented-duty", "invented-other-pm", "invented-revoked-pm"
	addBot := func(id, projectID, director, assignment string) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, id, projectID, director)
		lifecycleSQL(t, e, `INSERT INTO bot_revision
			(bot_id, revision, name, purpose, profile_id, instructions, soul, duty)
			VALUES ($1,1,$1,'Routing','pm','','',$2::jsonb)`, id, assignment)
	}
	addBot(pm, project, testOwnerEmail, `{}`)
	addBot(duty, project, testOwnerEmail, `{"problems":{"system":true,"projects":["hello-world"]}}`)
	addBot(alternate, project, testOwnerEmail, `{}`)
	const revokedDirector = "invented-revoked@trial.test"
	addBot(revoked, project, revokedDirector, `{}`)
	lifecycleSQL(t, e, `INSERT INTO person (email,name,roles,owner) VALUES ($1,'Invented former member','{operator}',false)`, revokedDirector)
	people := map[string]*Person{revokedDirector: {Email: revokedDirector, Grants: []personGrant{{Kind: "project", ID: project}}}}
	for _, p := range e.app.peopleSnapshot().list() {
		people[p.Email] = p
	}
	e.app.publishPeople(people)
	addBot("invented-other-project-pm", "fleet", testOwnerEmail, `{}`)
	lifecycleSQL(t, e, `INSERT INTO youtrack_binding (id, project_id, bot_id, instance, remote_project_id, remote_project_key,
		issue_ids, bot_user_id, reviewer_user_id, reviewer_person, token_sha256, started_ms, cursor_ms)
		VALUES ('invented-duty-binding', $1, $2, 'example.test', 'invented-project', 'INV', '{}',
		'invented-bot-user', 'invented-reviewer', $3, 'invented-digest', 0, 0)`, project, duty, testOwnerEmail)

	for _, tc := range []struct {
		name, want        string
		eligible, manages []string
		linkedHandoff     bool
	}{
		{name: "Fleet PM and HAL0 share a profile", eligible: []string{pm, duty}, want: pm},
		{name: "explicit task affinity beats project fallback", eligible: []string{pm, duty}, manages: []string{duty}, want: duty},
		{name: "active YouTrack handoff beats project fallback", eligible: []string{pm, duty}, linkedHandoff: true, want: duty},
		{name: "explicit task affinity beats active YouTrack handoff", eligible: []string{pm, duty}, manages: []string{pm}, linkedHandoff: true, want: pm},
		{name: "equal task affinity stays ambiguous", eligible: []string{pm, duty}, manages: []string{pm, duty}},
		{name: "equal project affinity stays ambiguous", eligible: []string{pm, alternate, duty}},
		{name: "director without access cannot outrank an eligible PM", eligible: []string{pm, revoked}, manages: []string{revoked}, want: pm},
		{name: "Problems duty without task affinity has no eligible PM", eligible: []string{duty, revoked}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, id := range []string{pm, duty, alternate, revoked} {
				lifecycleSQL(t, e, `UPDATE bot_revision SET profile_id=CASE WHEN $2::boolean THEN 'pm' ELSE 'worker' END WHERE bot_id=$1`,
					id, slices.Contains(tc.eligible, id))
			}
			taskID := newID()
			lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state) VALUES ($1,$2,'Blocker fixture','in_progress')`, taskID, project)
			for _, id := range tc.manages {
				lifecycleSQL(t, e, `INSERT INTO bot_task (bot_id, task_id, project_id, link_kind) VALUES ($1,$2,$3,'managed')`, id, taskID, project)
			}
			if tc.linkedHandoff {
				lifecycleSQL(t, e, `INSERT INTO youtrack_task (instance, issue_id, binding_id, project_id, task_id,
					decision_ms, assignment_ms, assignment_authorized, issue_updated_ms)
					VALUES ('example.test', $1, 'invented-duty-binding', $2, $1, 0, 0, true, 0)`, taskID, project)
			}
			var holder string
			req := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
			err := e.appStore.Write(e.ctx, req, nil, func(q *Request) error {
				var err error
				holder, err = configureTaskBlocker(q, "technical", &questionAsk{TaskID: taskID, ProjectID: project})
				return err
			})
			if tc.want == "" {
				var httpErr *HTTPError
				if holder != "" || !asHTTP(err, &httpErr) || httpErr.Code != 409 {
					t.Fatalf("unresolved route = %q, %v, want HTTP 409", holder, err)
				}
			} else if err != nil || holder != "bot:"+tc.want {
				t.Fatalf("route = %q, %v, want bot:%s", holder, err, tc.want)
			}
		})
	}
}

// A policy blocker can look like an incomplete worker turn. Keep the recovery budget untouched until
// a project actor answers, then deliver one ordinary continuation even if the answer is replayed.
func TestTaskBlockerRoutesAndContinuesOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, pm = "hello-world", "invented-project-pm"
	const pmDirector, worker = "agents@trial.test", "fleet-machine-blocker-fixture"
	const machineClient = "00000000000000000000000000000000.access"
	lifecycleSQL(t, e, `INSERT INTO person (email, name, roles, owner, loaded_at)
		VALUES ($1, $1, ARRAY['operator'], false, now())`, worker)
	lifecycleSQL(t, e, `INSERT INTO service_grant (name, project_id, request_id, asked_by, role, project_ids, all_projects,
		approved_at, adopted_at, expires_at, provider_check, binding_check, client_id)
		VALUES ($1, $2, 'invented-blocker-grant', $3, 'operator', ARRAY[]::text[], true, now(), now(), now()+interval '1 hour',
		'', '', $4)`, worker, project, testOwnerEmail, machineClient)
	if err := e.app.loadMachinePeople(e.ctx); err != nil {
		t.Fatal(err)
	}
	workerPerson, err := e.app.resolveAccess(e.ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	machineHeaders := e.ownerHeaders()
	machineHeaders["X-Fleet-Person"] = machineClient
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1, $2, $3, 1)`, pm, project, pmDirector)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you)
		VALUES ($1, 1, 'PM', 'Routing', 'pm', '', '', '', 'UTC', false)`, pm)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ('invented-other-pm', $1, $2, 1)`, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, duty)
		VALUES ('invented-other-pm', 1, 'Other PM', 'Routing', 'pm', '', '', '{"problems":{"system":true}}')`)
	pmSession, pmRun := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, directed_by, bot_id) VALUES ($1, $2, $3, $4)`, pmSession, project, pmDirector, pm)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id) VALUES ($1, $2, 'agent_run', 'running', $3, $4)`,
		pmRun, project, pmSession, pm)

	for _, tc := range []struct {
		name, kind string
		busy       bool
	}{
		{name: "technical", kind: "technical"},
		{name: "technical_busy", kind: "technical", busy: true},
		{name: "technical_owner", kind: "technical"},
		{name: "product", kind: "product"},
		{name: "authority", kind: "authority"},
		{name: "access", kind: "access"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, run := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, directed_by)
				VALUES ($1, $2, 'Blocker fixture', 'in_progress', $3)`, taskID, project, worker)
			lifecycleSQL(t, e, `INSERT INTO session (id, project_id, task_id, directed_by) VALUES ($1, $2, $3, $4)`,
				sid, project, taskID, worker)
			lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, observation, project_id, task_id, session_id, directed_by, started_at)
				VALUES ($1, 'agent_run', 'running', 'confirmed', $2, $3, $4, $5, now())`, run, project, taskID, sid, worker)
			req := scopedRequest(e.ctx, e.app, workerPerson)
			req.agent = "execution:" + run
			req.agentRunProject = project
			args := jsonBytes(doc{
				"projectId": project, "taskId": taskID, "requestId": "invented-blocker-" + tc.name,
				"blocker": tc.kind, "text": "Which prerequisite should this invented task use?",
			})
			askBlocker := func() (contract.QuestionAskReply, error) {
				out, err := e.app.runOp(req, "question_ask", args, nil)
				if err != nil {
					return contract.QuestionAskReply{}, err
				}
				return out.(contract.QuestionAskReply), nil
			}
			if tc.name == "technical" {
				expectRefusal := func(reason string) {
					t.Helper()
					_, err := askBlocker()
					var refusal *HTTPError
					if !asHTTP(err, &refusal) || refusal.Code != 409 {
						t.Fatalf("%s: got %v, want HTTP 409", reason, err)
					}
					var questions int
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1`, taskID).Scan(&questions); err != nil || questions != 0 {
						t.Fatalf("%s: refusal left %d questions, %v", reason, questions, err)
					}
				}
				lifecycleSQL(t, e, `UPDATE bot_revision SET duty='{}' WHERE bot_id='invented-other-pm'`)
				expectRefusal("two equally eligible PMs")
				lifecycleSQL(t, e, `UPDATE bot_revision SET duty='{"problems":{"system":true}}' WHERE bot_id='invented-other-pm'`)
				lifecycleSQL(t, e, `DELETE FROM person_grant WHERE email=$1 AND object_kind='*'`, pmDirector)
				expectRefusal("PM director's grant revoked in the database")
				lifecycleSQL(t, e, `INSERT INTO person_grant (email, object_kind, object_id) VALUES ($1, '*', '*')`, pmDirector)
			}
			if tc.busy {
				var conversation agentSession
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					bot, err := readBotFull(q, pm)
					if err != nil {
						return err
					}
					conversation, err = botConversation(q, &bot, "task:"+taskID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id, directed_by)
					VALUES ($1, $2, 'agent_run', 'running', $3, $4, $5)`, newID(), project, conversation.ID, pm, pmDirector)
				var refusal *HTTPError
				_, err := e.app.runOp(req, "message_send", jsonBytes(doc{
					"sessionId": conversation.ID, "requestId": "invented-direct-send", "text": "Direct send",
				}), nil)
				if !asHTTP(err, &refusal) || refusal.Code != 403 {
					t.Fatalf("the worker's direct message to the PM conversation returned %v, want HTTP 403", err)
				}
			}
			reply, err := askBlocker()
			if err != nil {
				t.Fatal(err)
			}
			if replay, err := askBlocker(); err != nil || replay.Id != reply.Id {
				t.Fatalf("blocker replay = %q, %v, want %q", replay.Id, err, reply.Id)
			}
			holder, routesToPM := worker, tc.kind == "technical"
			if routesToPM {
				holder = "bot:" + pm
			}
			var storedHolder, storedTask string
			var storedHumanOnly bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to, task_id, data ? 'humanOnly'
				FROM question WHERE id=$1`, reply.Id).Scan(&storedHolder, &storedTask, &storedHumanOnly); err != nil ||
				storedHolder != holder || deref(reply.AddressedTo) != holder || storedTask != taskID || storedHumanOnly {
				t.Fatalf("stored route = (%q, %q, %t), reply = %q, error = %v", storedHolder, storedTask, storedHumanOnly, deref(reply.AddressedTo), err)
			}
			var pmWakes int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session s JOIN
				(SELECT session_id, request_id FROM message WHERE NOT $4
				 UNION ALL SELECT session_id, request_id FROM queued_message WHERE $4 AND state='queued') m ON m.session_id=s.id
				WHERE m.request_id=$1 AND s.bot_id=$2 AND s.subject=$3`, "blocker:"+reply.Id, pm, "task:"+taskID, tc.busy).Scan(&pmWakes); err != nil ||
				(!routesToPM && pmWakes != 0) || (routesToPM && pmWakes != 1) {
				t.Fatalf("direct PM wakes = %d, routes to PM=%t, %v", pmWakes, routesToPM, err)
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				_, err := q.db().OpenQuestionTask(q.ctx(), db.OpenQuestionTaskParams{ID: reply.Id, BotTarget: true})
				if err == nil {
					t.Error("project-wide bot trigger would send another wake for the blocker")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			answer := doc{"questionId": reply.Id, "answer": "Use the existing prerequisite"}
			_, answerErr := e.app.runOp(req, "questions_answer", jsonBytes(answer), nil)
			var refusal *HTTPError
			if !asHTTP(answerErr, &refusal) || refusal.Code != 403 {
				t.Fatalf("answer by the asking run: got %v, want HTTP 403", answerErr)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				ex, err := getExecution(q, run)
				if err != nil {
					return err
				}
				ex.State, ex.FinishedAt = "succeeded", jsonBytes(nowMs())
				return executionPut(q, &ex)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			var state string
			var turns, runs int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state::text, coalesce(r.turns,0),
				(SELECT count(*) FROM execution WHERE task_id=t.id) FROM task t LEFT JOIN task_recovery r ON r.task_id=t.id
				WHERE t.id=$1`, taskID).Scan(&state, &turns, &runs); err != nil || state != "waiting" || turns != 0 || runs != 1 {
				t.Fatalf("open blocker = (%s, %d recovery turns, %d executions), %v", state, turns, runs, err)
			}

			answerAsPM := func() error {
				return e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					q.person, q.agent = q.peopleSnapshot().person(pmDirector), "execution:"+pmRun
					_, err := e.app.runOp(q, "questions_answer", jsonBytes(answer), nil)
					return err
				})
			}
			if !routesToPM {
				if err := answerAsPM(); err != nil {
					t.Fatalf("non-addressed PM execution failed to answer %s blocker: %v", tc.kind, err)
				}
			}
			{
				operation := "question_answer"
				if tc.name == "technical_owner" {
					// Model the stored route after the PM and director response windows expire.
					holder = testOwnerEmail
					if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE question SET addressed_to=$2 WHERE id=$1`, reply.Id, holder); pgCode(err) != "23514" {
						t.Fatalf("owner reassignment of a technical question returned %v", err)
					}
					legacyTechnicalRoute(t, e, `UPDATE question SET addressed_to=$2 WHERE id=$1`, reply.Id, holder)
					operation = "questions_answer"
				}
				for range 2 {
					if status, body := e.callJSON(t, "POST", "/api/ops/"+operation, answer, machineHeaders); status != 200 {
						t.Fatalf("machine answer to blocker addressed to %q = %d %v", holder, status, body)
					}
				}
				wantActor := worker
				if !routesToPM {
					wantActor = "execution:" + pmRun
				}
				var answeredBy, retainedHolder string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answered_by, addressed_to FROM question
					WHERE id=$1 AND state='answered'`, reply.Id).Scan(&answeredBy, &retainedHolder); err != nil ||
					answeredBy != wantActor || retainedHolder != holder {
					t.Fatalf("answer by %q addressed to %q, want %q and %q, %v", answeredBy, retainedHolder, wantActor, holder, err)
				}
				if tc.name == "technical" {
					if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						target := triggerTarget{botID: pm, bot: &botFull{}}
						target.bot.Id, target.bot.ProjectId, target.bot.Director = pm, project, pmDirector
						director, err := resolvePersonLive(q, pmDirector)
						if err != nil {
							return err
						}
						parts, _, _, err := triggerChanges(q, db.Trigger{IfChanged: []string{"question"}}, target, director, time.Now(), false)
						if err == nil && !slices.ContainsFunc(parts, func(part threadPart) bool {
							return part.Text == "question "+reply.Id+" answered on task "+taskID
						}) {
							t.Errorf("addressed bot did not receive the answer signal: %v", parts)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			rid := "reply:" + reply.Id
			runLifecycleWake(t, e, rid, time.Now().Add(time.Second))
			var count int
			var disposition string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition,
				(SELECT count(*) FROM message WHERE request_id=$1 AND session_id=$2)
				FROM task_wake WHERE id=$1`, rid, sid).Scan(&disposition, &count); err != nil ||
				disposition != "ordinary message admitted" || count != 1 {
				t.Fatalf("answer wake = (%q, %d ordinary continuations), %v", disposition, count, err)
			}
		})
	}
}

// Publishing recovery preserves the original exact-head Problem and proceeds through the assigned duty queue.
func TestDeliveryTaskBlockerRoutesAndContinuesOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, pm = "hello-world", "invented-project-pm"
	const machine = "fleet-machine-delivery-blocker-fixture"
	lifecycleSQL(t, e, `INSERT INTO person (email,name,roles,owner) VALUES ($1,$1,'{operator}',false)`, machine)
	lifecycleSQL(t, e, `INSERT INTO service_grant (name,project_id,request_id,asked_by,role,project_ids,
		approved_at,adopted_at,expires_at,provider_check,binding_check,client_id)
		VALUES ($1,$2,'invented-delivery-blocker-grant',$3,'operator',ARRAY[$2],now(),now(),now()+interval '1 hour',
		'','','invented-delivery-blocker.access')`, machine, project, testOwnerEmail)
	if err := e.app.loadMachinePeople(e.ctx); err != nil {
		t.Fatal(err)
	}
	machinePerson, err := e.app.resolveAccess(e.ctx, machine)
	if err != nil || machinePerson.MachineProjects == nil {
		t.Fatalf("managed machine grant = %v", err)
	}
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1, $2, $3, 1)`, pm, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you)
		VALUES ($1, 1, 'PM', 'Routing', 'pm', '', '', '', 'UTC', false)`, pm)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ('invented-other-pm', $1, $2, 1)`, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you)
		VALUES ('invented-other-pm', 1, 'Other PM', 'Routing', 'pm', '', '', '', 'UTC', false)`)
	const duty, head = "invented-other-pm", "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty='{"problems":{"projects":["hello-world"]}}' WHERE bot_id=$1`, duty)
	pmSession, pmRun := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, directed_by, bot_id) VALUES ($1, $2, $3, $4)`, pmSession, project, testOwnerEmail, pm)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id) VALUES ($1, $2, 'agent_run', 'running', $3, $4)`,
		pmRun, project, pmSession, pm)

	for _, name := range []string{
		"delivery tie with active turn", "delivery tie with queued work only",
		"delivery tie with compatible transition first", "delivery tie with later profile change", "delivery tie with later project change",
		"delivery tie with withdrawn question", "delivery tie with reassigned question",
	} {
		t.Run(name, func(t *testing.T) {
			hasEarlierWork := name != "delivery tie with compatible transition first"
			taskID, sid, run := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state,directed_by)
				VALUES ($1,$2,'Blocker fixture','in_progress',$3)`, taskID, project, machinePerson.Email)
			lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id,directed_by)
				VALUES ($1,$2,$3,$4)`, sid, project, taskID, machinePerson.Email)
			lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at)
				VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5,now())`, run, taskID, sid, project, machinePerson.Email)
			var problemID, botSession, oldTurn string
			answerRun := pmRun
			{
				for _, bot := range []string{pm, duty} {
					lifecycleSQL(t, e, `INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ($1,$2,$3,'managed')`, bot, taskID, project)
				}
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					p, err := raiseDeliveryBlocker(q, project, "", deliveryBlocker{
						Task: taskID, Session: sid, Execution: run, Head: head, Branch: "fleet/" + sid,
						Operation: "status", Reason: "provider_unavailable",
					})
					problemID = p.ID
					if err == nil && deref(p.OwnerBotID) != duty {
						t.Fatalf("delivery Problem owner = %q, want %q", deref(p.OwnerBotID), duty)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				mismatchedRun := newID()
				if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					_, err := configureTaskBlocker(q, "technical", &questionAsk{
						TaskID: taskID, ProjectID: project, SessionID: &sid, ExecutionID: &mismatchedRun,
					})
					return err
				}); err == nil || !strings.Contains(err.Error(), blockerPMUnavailable) {
					t.Fatalf("tie with a Problem from another execution = %v, want routing refusal", err)
				}
				botSession = newID()
				lifecycleSQL(t, e, `INSERT INTO session (id,project_id,directed_by,bot_id,subject,payload)
					VALUES ($1,$2,$3,$4,$5,jsonb_build_object('agentConfig',jsonb_build_object('id','coding-worker'),
						'pendingTransition',jsonb_build_object('sessionId',$1::text,'profileId','pm','account','invented-pending')))`,
					botSession, project, testOwnerEmail, duty, "task:"+taskID)
				if name == "delivery tie with active turn" {
					oldTurn = newID()
					lifecycleSQL(t, e, `INSERT INTO execution (id,project_id,kind,state,session_id,bot_id)
						VALUES ($1,$2,'agent_run','running',$3,$4)`, oldTurn, project, botSession, duty)
				}
				if hasEarlierWork {
					lifecycleSQL(t, e, `INSERT INTO queued_message (id,project_id,session_id,request_id,text,state)
						VALUES ($1,$2,$3,'older-work','Invented earlier work','queued')`, newID(), project, botSession)
				} else {
					lifecycleSQL(t, e, `UPDATE definition SET retired_at=now() WHERE kind='agent' AND id='coding-worker'`)
					t.Cleanup(func() {
						lifecycleSQL(t, e, `UPDATE definition SET retired_at=NULL WHERE kind='agent' AND id='coding-worker'`)
					})
				}
			}
			var reply contract.QuestionAskReply
			req := scopedRequest(e.ctx, e.app, machinePerson)
			if err := e.appStore.Write(e.ctx, req, nil, func(q *Request) error {
				q.agent, q.agentRunProject = "execution:"+run, project
				args := jsonBytes(doc{
					"projectId": project, "taskId": taskID, "requestId": "invented-blocker-" + name,
					"blocker": "technical", "text": "Which prerequisite should this invented task use?",
				})
				out, err := e.app.runOp(q, "question_ask", args, nil)
				if err != nil {
					return err
				}
				reply = out.(contract.QuestionAskReply)
				replay, err := e.app.runOp(q, "question_ask", args, nil)
				if err == nil && replay.(contract.QuestionAskReply).Id != reply.Id {
					t.Error("replaying the blocker request created another question")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			holder := "bot:" + duty
			var storedHolder, storedTask string
			var storedHumanOnly bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to, task_id, data ? 'humanOnly'
				FROM question WHERE id=$1`, reply.Id).Scan(&storedHolder, &storedTask, &storedHumanOnly); err != nil ||
				storedHolder != holder || deref(reply.AddressedTo) != holder || storedTask != taskID || storedHumanOnly {
				t.Fatalf("stored route = (%q, %q, %t), reply = %q, error = %v", storedHolder, storedTask, storedHumanOnly, deref(reply.AddressedTo), err)
			}
			var pmWakes int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM (
				SELECT session_id FROM message WHERE request_id=$1
				UNION ALL SELECT session_id FROM queued_message WHERE request_id=$1 AND state='queued'
				) wake JOIN session s ON s.id=wake.session_id WHERE s.subject=$2`, "blocker:"+reply.Id, "task:"+taskID).Scan(&pmWakes); err != nil ||
				pmWakes != 1 {
				t.Fatalf("direct duty wakes = %d, %v", pmWakes, err)
			}
			if problemID != "" {
				var owner, retainedHead, retainedRun string
				var occurrences int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id,data#>>'{delivery,headSha}',data#>>'{delivery,executionId}',count
					FROM problem WHERE id=$1 AND state='open'`, problemID).Scan(&owner, &retainedHead, &retainedRun, &occurrences); err != nil ||
					owner != duty || retainedHead != head || retainedRun != run || occurrences != 1 {
					t.Fatalf("original Problem = (%q, %q, %q, %d), %v", owner, retainedHead, retainedRun, occurrences, err)
				}
				if hasEarlierWork {
					var pending string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT payload#>>'{pendingTransition,account}' FROM session WHERE id=$1`,
						botSession).Scan(&pending); err != nil || pending != "invented-pending" {
						t.Fatalf("pending transition after blocker admission = %q, %v", pending, err)
					}
				}
				if oldTurn != "" {
					var state string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM execution WHERE id=$1`, oldTurn).Scan(&state); err != nil || state != "running" {
						t.Fatalf("existing turn after blocker admission = %q, %v", state, err)
					}
				}
				promote := func(finished string) {
					t.Helper()
					if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
						if finished != "" {
							x, err := getExecution(q, finished)
							if err != nil {
								return err
							}
							x.State, x.FinishedAt = "succeeded", jsonBytes(nowMs())
							if err := executionPut(q, &x); err != nil {
								return err
							}
						}
						return agentPromoteOnly(q, botSession)
					}); err != nil {
						t.Fatal(err)
					}
				}
				started := func(requestID string) string {
					t.Helper()
					var executionID, account, profile, runProject string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.execution_id,s.payload->>'account',e.profile_id,e.project_id
						FROM message m JOIN session s ON s.id=m.session_id JOIN execution e ON e.id=m.execution_id
						WHERE m.session_id=$1 AND m.request_id=$2`,
						botSession, requestID).Scan(&executionID, &account, &profile, &runProject); err != nil ||
						account != "invented-pending" || profile != "pm" || runProject != project {
						t.Fatalf("%s = %q with account %q, profile %q and project %q, %v", requestID, executionID, account, profile, runProject, err)
					}
					return executionID
				}
				if hasEarlierWork {
					if name == "delivery tie with later profile change" || name == "delivery tie with later project change" {
						transition := doc{"sessionId": botSession, "profileId": "coding-worker"}
						if name == "delivery tie with later project change" {
							transition["profileId"], transition["projectId"] = "pm", "fleet"
						}
						lifecycleSQL(t, e, `UPDATE session SET payload=jsonb_set(payload,'{pendingTransition}',
							$2::jsonb) WHERE id=$1`, botSession, jsonBytes(transition))
						promote(oldTurn)
						promote("")
						var kept, open, earlierQueued bool
						if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
							SELECT 1 FROM queued_message m JOIN session s ON s.id=m.session_id
							WHERE m.request_id=$1 AND m.state='failed' AND m.execution_id IS NULL
							AND s.payload->'pendingTransition'=$3::jsonb
							), EXISTS (SELECT 1 FROM question WHERE id=$2 AND state='open'),
							EXISTS (SELECT 1 FROM queued_message WHERE session_id=$4 AND request_id='older-work'
							  AND state='queued' AND execution_id IS NULL)`,
							"blocker:"+reply.Id, reply.Id, jsonBytes(transition), botSession).Scan(&kept, &open, &earlierQueued); err != nil ||
							!kept || !open || !earlierQueued {
							t.Fatalf("transition preserved = %t, blocker open = %t, older work queued = %t, %v", kept, open, earlierQueued, err)
						}
						return
					}
					promote(oldTurn)
					olderWork := started("older-work")
					if name == "delivery tie with withdrawn question" || name == "delivery tie with reassigned question" {
						if name == "delivery tie with withdrawn question" {
							e.opInto(t, "questions_withdraw", doc{"ids": []string{reply.Id}, "reason": "Invented withdrawal"}, e.ownerHeaders(), &contract.QuestionsWithdrawReply{})
						} else {
							legacyTechnicalRoute(t, e, `UPDATE question SET addressed_to=$2 WHERE id=$1`, reply.Id, testOwnerEmail)
						}
						promote(olderWork)
						var cancelled bool
						if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
							SELECT 1 FROM queued_message WHERE request_id=$1 AND state='cancelled' AND execution_id IS NULL
							)`, "blocker:"+reply.Id).Scan(&cancelled); err != nil || !cancelled {
							t.Fatalf("stale blocker wake cancelled = %t, %v", cancelled, err)
						}
						return
					}
					promote(olderWork)
				}
				answerRun = started("blocker:" + reply.Id)
				promote("")
				if replay := started("blocker:" + reply.Id); replay != answerRun {
					t.Fatalf("repeated promotion started blocker as %q, want %q", replay, answerRun)
				}
			}
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				_, err := q.db().OpenQuestionTask(q.ctx(), db.OpenQuestionTaskParams{ID: reply.Id, BotTarget: true})
				if err == nil {
					t.Error("project-wide bot trigger would send another wake for the blocker")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				ex, err := getExecution(q, run)
				if err != nil {
					return err
				}
				ex.State, ex.FinishedAt = "succeeded", jsonBytes(nowMs())
				return executionPut(q, &ex)
			}); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			var state string
			var turns, runs int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state::text, coalesce(r.turns,0),
				(SELECT count(*) FROM execution WHERE task_id=t.id) FROM task t LEFT JOIN task_recovery r ON r.task_id=t.id
				WHERE t.id=$1`, taskID).Scan(&state, &turns, &runs); err != nil || state != "waiting" || turns != 0 || runs != 1 {
				t.Fatalf("open blocker = (%s, %d recovery turns, %d executions), %v", state, turns, runs, err)
			}

			args := doc{"questionId": reply.Id, "answer": "Use the existing prerequisite"}
			answerAsPM := func() error {
				return e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
					q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+answerRun
					_, err := e.app.runOp(q, "questions_answer", jsonBytes(args), nil)
					return err
				})
			}
			for range 2 {
				if err := answerAsPM(); err != nil {
					t.Fatal(err)
				}
			}
			rid := "reply:" + reply.Id
			runLifecycleWake(t, e, rid, time.Now().Add(time.Second))
			var count int
			var disposition string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition,
				(SELECT count(*) FROM message WHERE request_id=$1 AND session_id=$2)
				FROM task_wake WHERE id=$1`, rid, sid).Scan(&disposition, &count); err != nil ||
				disposition != "ordinary message admitted" || count != 1 {
				t.Fatalf("answer wake = (%q, %d ordinary continuations), %v", disposition, count, err)
			}
		})
	}
	lifecycleSQL(t, e, `UPDATE definition SET retired_at=now() WHERE kind='agent' AND id='pm'`)
	for _, existing := range []bool{false, true} {
		taskID, sid, run := newID(), newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state) VALUES ($1,$2,'Unavailable PM fixture','in_progress')`, taskID, project)
		lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)`, sid, project, taskID, machine)
		lifecycleSQL(t, e, `INSERT INTO execution (id,session_id,task_id,project_id,directed_by,kind,state,observation)
			VALUES ($1,$2,$3,$4,$5,'agent_run','running','confirmed')`, run, sid, taskID, project, machine)
		if existing {
			lifecycleSQL(t, e, `UPDATE session SET subject=$2 WHERE id=$1`, pmSession, "task:"+taskID)
		}
		req := scopedRequest(e.ctx, e.app, machinePerson)
		err := e.appStore.Write(e.ctx, req, nil, func(q *Request) error {
			q.agent, q.agentRunProject = "execution:"+run, project
			_, err := e.app.runOp(q, "question_ask", jsonBytes(doc{
				"projectId": project, "taskId": taskID, "requestId": "invented-missing-pm-" + run,
				"blocker": "technical", "text": "Which prerequisite should this invented task use?",
			}), nil)
			return err
		})
		var refusal *HTTPError
		if !asHTTP(err, &refusal) || refusal.Code != 409 || refusal.Msg != blockerPMUnavailable {
			t.Fatalf("unavailable PM with existing conversation %t = %v, want routing refusal", existing, err)
		}
	}
}

// Requirement: when a worker execution on a bot-managed task calls question_ask instead of ask, the coordinator binds
// its task, session, execution and agent asker so addressToManagingBot routes the question to that managing bot
// rather than surfacing an unaddressed operator_decision in Home WAITING FOR YOU.
func TestAgentQuestionAskRoutesToManagingBot(t *testing.T) {
	e := openTestCoordinator(t, false)
	var created map[string]any
	e.opInto(t, "project_create", map[string]any{"requestId": "qr-proj-1", "id": "fleet", "content": map[string]any{
		"settings":     map[string]any{"id": "fleet", "name": "Fleet", "contextFiles": []any{"rules.md"}},
		"contextFiles": []any{map[string]any{"path": "rules.md", "text": "Rules."}}}}, e.ownerHeaders(), &created)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	botID := "hal0-routing-bot"
	exec(`INSERT INTO bot (id, project_id, director, revision) VALUES ($1, 'fleet', $2, 1)`, botID, testOwnerEmail)
	exec(`INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you) VALUES ($1, 1, 'HAL0', 'Ops', 'hal0', '', '', '', 'UTC', true)`, botID)
	exec(`INSERT INTO task (id, project_id, title, state) VALUES ('t-managed', 'fleet', 'Managed worker task', 'in_progress')`)
	exec(`INSERT INTO bot_task (bot_id, task_id, project_id, link_kind) VALUES ($1, 't-managed', 'fleet', 'created')`, botID)
	exec(`INSERT INTO session (id, project_id, task_id, directed_by) VALUES ('s-managed-worker', 'fleet', 't-managed', $1)`, testOwnerEmail)
	exec(`INSERT INTO execution (id, kind, state, session_id, task_id, harness, data, observation, config_ref) VALUES ('e-managed-worker', 'agent_run', 'running', 's-managed-worker', 't-managed', 'codex', '{}', 'confirmed', '{}')`)

	var reply contract.QuestionAskReply
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = "execution:e-managed-worker"
		bound, err := agentBoundArguments(q, "question_ask", nil, "e-managed-worker")
		if err != nil {
			return err
		}
		if string(bound["projectId"]) != `"fleet"` {
			t.Fatalf("bound projectId = %s, want \"fleet\"", bound["projectId"])
		}
		out, err := e.app.runOp(q, "question_ask", jsonBytes(map[string]any{
			"projectId": "fleet",
			"requestId": "req-route-review-1",
			"text":      "Need independent code review on T-FLT-111",
		}), nil)
		if err != nil {
			return err
		}
		reply = out.(contract.QuestionAskReply)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var taskID, sessionID, executionID, askedBy, addressedTo string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(task_id,''), coalesce(session_id,''), coalesce(execution_id,''), coalesce(asked_by,''), coalesce(addressed_to,'') FROM question WHERE id=$1`, reply.Id).Scan(&taskID, &sessionID, &executionID, &askedBy, &addressedTo); err != nil {
		t.Fatal(err)
	}
	if taskID != "t-managed" || sessionID != "s-managed-worker" || executionID != "e-managed-worker" || askedBy != "execution:e-managed-worker" || addressedTo != "bot:"+botID {
		t.Fatalf("question routing = (%q, %q, %q, %q, %q), want managed bot routing", taskID, sessionID, executionID, askedBy, addressedTo)
	}

	var home contract.HomeViewReply
	e.opInto(t, "home_view", map[string]any{}, e.ownerHeaders(), &home)
	for _, q := range home.Questions {
		if q.Id == reply.Id {
			t.Fatalf("managed bot question %s leaked into home_view.questions", reply.Id)
		}
	}
}

func TestBotManagedTaskAcceptanceRoutesToPeople(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sessionID, runID := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sessionID, runID, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, runID)
	lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision)
		VALUES ('acceptance-manager','hello-world',$1,1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_task(bot_id,task_id,project_id,link_kind)
		VALUES ('acceptance-manager',$1,'hello-world','managed')`, taskID)

	var task contract.TaskDetail
	e.opInto(t, "task_request_acceptance", doc{"taskId": taskID}, e.ownerHeaders(), &task)
	if offer := task.DeliveredResult; offer == nil || deref(offer.ExecutionId) != runID || !offer.CanSettle || len(task.Questions) != 0 {
		t.Fatalf("expected a delivered result with human controls: %+v", offer)
	}
	var home contract.HomeViewReply
	e.opInto(t, "home_view", doc{}, e.ownerHeaders(), &home)
	if !slices.ContainsFunc(home.DeliveredResults, func(row contract.HomeDeliveredResult) bool { return row.Code == deref(task.Code) }) {
		t.Fatal("result missing from Home Delivered")
	}
}

func TestExternalDeliveredResultCanBeReplacedAfterReopen(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "hello-world", "title": "External verification",
		"completionRequirements": doc{"acceptance": "human"}}, h, &task)
	original := func() string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO artifact (id,scope,content_hash,size,media_type,name,task_id,state,project_id)
			VALUES ($1,'prod',$1,1,'text/plain','verification.txt',$2,'stored','hello-world')`, id, task.Id)
		return id
	}
	first, second := original(), original()
	offer := func(artifacts ...string) doc {
		return doc{"taskId": task.Id, "artifactIds": artifacts}
	}
	e.opInto(t, "task_request_acceptance", offer(first, second), h, &task)
	if task.DeliveredResult == nil || task.DeliveredResult.ExecutionId != nil {
		t.Fatalf("expected an externally supplied result: %+v", task.DeliveredResult)
	}
	previous := task.DeliveredResult.ResultId
	e.opInto(t, "task_reopen", doc{"taskId": task.Id, "resultId": previous}, h, &task)
	if status, _ := e.callJSON(t, "POST", "/api/ops/task_request_acceptance", offer(second, first), h); status != 409 {
		t.Fatalf("the same rejected originals returned %d, want 409", status)
	}
	e.opInto(t, "task_request_acceptance", offer(first, first), h, &task)
	if task.DeliveredResult == nil || task.DeliveredResult.ResultId == previous ||
		!slices.Equal(task.DeliveredResult.ArtifactIds, []string{first, first}) {
		t.Fatalf("replacement originals were not retained: %+v", task.DeliveredResult)
	}
}

// A worker's open choice is the decision for the task. Problems duty and project asks
// must leave the original answer route and button values on that single question.
func TestTaskEscalationReusesAgentQuestion(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, bot, botRun, botSession = "hello-world", "invented-duty", "invented-duty-run", "invented-duty-session"
	taskID, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "running")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, taskID, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id) VALUES ($1,$2,$3)`, botSession, project, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state, session_id, bot_id) VALUES ($1,$2,'agent_run','running',$3,$4)`, botRun, project, botSession, bot)
	lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, owner_bot_id, work)
		SELECT 'invented-task-problem','invented-task-problem','test','test',$2,'Which baseline?', $3, code FROM task WHERE id=$1`, taskID, project, bot)

	call := func(execution, operation string, args doc) any {
		t.Helper()
		q := &Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + execution}
		out, err := e.app.runOp(q, operation, jsonBytes(args), nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	options := []string{"Temporary timer", "Historical baseline"}
	ask := doc{"executionId": run, "question": "Which baseline?", "requestId": "invented-ask", "options": options}
	first := agentView[agentQuestion](call(run, "ask", ask))
	replay := agentView[agentQuestion](call(run, "ask", ask))
	if replay.ID != first.ID || !slices.Equal(first.Options, options) || !slices.Equal(replay.Options, options) {
		t.Fatalf("ask and replay should return the same question and options: %+v, %+v", first, replay)
	}
	escalate := func() contract.ProblemEscalateReply {
		return call(botRun, "problem_escalate", doc{"id": "invented-task-problem", "kind": "product", "text": "Which baseline?", "options": options}).(contract.ProblemEscalateReply)
	}
	escalation := escalate()
	if escalation.QuestionId != first.ID || !isTrue(escalation.Reused) || escalation.Problem.QuestionId != nil {
		t.Errorf("escalation question = %q, want existing %q", escalation.QuestionId, first.ID)
	}
	projectAsk := call(run, "question_ask", doc{"projectId": project, "requestId": "invented-project-ask", "text": "Which baseline?"}).(contract.QuestionAskReply)
	if projectAsk.Id != first.ID || !isTrue(projectAsk.Reused) || !slices.Equal(projectAsk.Options, options) {
		t.Errorf("project question = %q, want existing %q", projectAsk.Id, first.ID)
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
	questions := agentView[[]contract.QuestionRow](detail.OpenQuestions)
	if len(questions) != 1 || questions[0].Id != first.ID || questions[0].Kind != "agent_question" ||
		!slices.Equal(tgChoices(questions[0].Options), options) {
		t.Fatalf("task questions = %+v, want one worker question with %q", questions, options)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{QuestionID: &first.ID})
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			t.Fatalf("Telegram decision rows = %d, want the worker question", len(rows))
		}
		values, labels, _ := telegramDecisionChoices(rows[0], telegramDecisionData{}, "en", "choice")
		if !slices.Equal(values, options) || !slices.Equal(labels, options) {
			t.Errorf("Telegram choices = %q, labels = %q, want %q", values, labels, options)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	e.opInto(t, "question_answer", doc{"questionId": first.ID, "answer": options[1]}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
	answered := agentView[agentQuestion](call(run, "ask", doc{"executionId": run, "resume": first.ID}))
	if answered.Answer != options[1] || !slices.Equal(answered.Options, options) {
		t.Fatalf("resume returned answer %q and options %q", answered.Answer, answered.Options)
	}
	fresh := escalate()
	if fresh.QuestionId == first.ID || isTrue(fresh.Reused) || deref(fresh.Problem.QuestionId) != fresh.QuestionId {
		t.Fatalf("a resolved task question should allow a new escalation: %+v", fresh)
	}
	var freshCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id=$1`, fresh.QuestionId).Scan(&freshCode); err != nil {
		t.Fatal(err)
	}
	q := &Request{app: e.app, person: &Person{Email: testOwnerEmail, Owner: true}, agent: "execution:" + botRun}
	_, err := e.app.runOp(q, "problem_escalate", jsonBytes(doc{
		"id": "invented-task-problem", "kind": "product", "text": "Which baseline?", "options": []string{"New baseline"},
	}), nil)
	var conflict *HTTPError
	if !errors.As(err, &conflict) || conflict.Code != 409 ||
		!strings.Contains(conflict.Msg, "different answer options") || !strings.Contains(conflict.Msg, freshCode) {
		t.Fatalf("option change should name the existing decision in a refusal, got %v", err)
	}
	args := doc{"projectId": project, "requestId": "invented-project-ask", "text": "Which timer?", "options": options}
	if ref := call(run, "question_ask", args).(contract.QuestionAskReply); ref.Id != fresh.QuestionId || !isTrue(ref.Reused) || deref(ref.AddressedTo) != testOwnerEmail {
		t.Fatalf("new escalation should be the task's open owner decision: %+v", ref)
	}
	e.opInto(t, "question_answer", doc{"questionId": fresh.QuestionId, "answer": options[0]}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
	var workerReply bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM task_wake WHERE id=$1)`, "reply:"+fresh.QuestionId).Scan(&workerReply); err != nil || workerReply {
		t.Fatalf("a problem answer should wake its owner without a worker reply: worker reply=%t, error=%v", workerReply, err)
	}

	next := call(run, "question_ask", args).(contract.QuestionAskReply)
	nextReplay := call(run, "question_ask", args).(contract.QuestionAskReply)
	if next.Id == first.ID || isTrue(next.Reused) || nextReplay.Id != next.Id ||
		!slices.Equal(next.Options, options) || !slices.Equal(nextReplay.Options, options) {
		t.Fatalf("new decision after answer and replay = %+v, %+v", next, nextReplay)
	}
}

// An unresolved PM route for a landing wait still has a delivery Problem with a duty owner.
func TestTechnicalBlockerStaysOnPublishingProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, duty = "hello-world", "invented-publishing-duty"
	for _, bot := range []string{"invented-pm-one", "invented-pm-two", duty} {
		lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
			VALUES ($1,1,$1,'Routing','pm','','',CASE WHEN $1=$2 THEN '{"problems":{"projects":["hello-world"]}}' ELSE '{}' END::jsonb)`, bot, duty)
	}
	// A paused duty bot gets no new Problem: it stays unowned for the owner.
	lifecycleSQL(t, e, `UPDATE bot SET paused=true WHERE id=$1`, duty)
	taskID, sid, run := newID(), newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state) VALUES ($1,$2,'Invented rollout','in_progress')`, taskID, project)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)`, sid, project, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,session_id,project_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5)`, run, taskID, sid, project, testOwnerEmail)
	const head = "0123456789abcdef0123456789abcdef01234567"
	var p db.Problem
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) (err error) {
		p, err = raiseDeliveryBlocker(q, project, "", deliveryBlocker{
			Task: taskID, Session: sid, Execution: run, Head: head, Branch: "fleet/" + sid,
			Operation: "host_landing", Reason: "outcome_unconfirmed",
		})
		return err
	}); err != nil || p.OwnerBotID != nil {
		t.Fatalf("publishing Problem owner = %q, %v", deref(p.OwnerBotID), err)
	}

	req := scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true})
	req.agent, req.agentRunProject = "execution:"+run, project
	const reason = "Confirm the installed release after the invented rollback."
	args := doc{"projectId": project, "requestId": "invented-landing-wait", "blocker": "technical", "text": reason}
	for i := range 2 {
		out, err := e.app.runOp(req, "question_ask", jsonBytes(args), nil)
		if err != nil {
			t.Fatalf("question_ask failed to route to %s: %v", problemCode(p.Seq), err)
		}
		reply := out.(contract.QuestionAskReply)
		if reply.Id != p.ID || reply.State != "routed" || deref(reply.ProblemCode) != problemCode(p.Seq) || isTrue(reply.Reused) != (i == 1) {
			t.Fatalf("reply = %#v, want routed to %s", reply, problemCode(p.Seq))
		}
	}
	out, err := e.app.runOp(req, "problem_get", jsonBytes(doc{"id": problemCode(p.Seq)}), nil)
	if err != nil {
		t.Fatal(err)
	}
	problem := out.(contract.ProblemGetReply).Problem
	if problem.OwnerBotId != nil || problem.QuestionId != nil || problem.Phase != contract.ProblemPhase(p.Phase) || problem.Count != 1 ||
		jsonPathString(problem.Data, "delivery.headSha") != head ||
		jsonPathString(problem.Data, "technicalBlockers.invented-landing-wait.text") != reason ||
		jsonPathString(problem.Data, "technicalBlockers.invented-landing-wait.routingReason") != blockerPMRoutingReason {
		t.Fatalf("retained Problem = %#v, data %s", problem, problem.Data)
	}
	var questions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1`, taskID).Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("task questions = %d, %v", questions, err)
	}

	// The same route also handles the incident's zero eligible PMs. The hold
	// and genuine human question must survive that attachment.
	lifecycleSQL(t, e, `UPDATE bot SET paused=true WHERE project_id=$1`, project)
	lifecycleSQL(t, e, `UPDATE task SET state='paused',state_before_pause='in_progress',pause_reason='held',
		held_by=$2,directed_by=$2 WHERE id=$1`, taskID, testOwnerEmail)
	humanAsk := doc{"projectId": project, "requestId": "invented-human-decision", "blocker": "authority",
		"text": "May this task use the invented restricted resource?"}
	out, err = e.app.runOp(req, "question_ask", jsonBytes(humanAsk), nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply := out.(contract.QuestionAskReply); reply.State != "waiting" || deref(reply.AddressedTo) != testOwnerEmail || reply.ProblemCode != nil {
		t.Fatalf("human ask = %#v", reply)
	}
	args["requestId"] = "invented-held-landing-wait"
	out, err = e.app.runOp(req, "question_ask", jsonBytes(args), nil)
	if err != nil || out.(contract.QuestionAskReply).Id != p.ID {
		t.Fatalf("route on held task = %#v, %v", out, err)
	}
	var state, pause, questionState string
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state, t.pause_reason, q.state FROM task t JOIN question q ON q.task_id=t.id
		WHERE t.id=$1 AND q.request_id='invented-human-decision'`, taskID).Scan(&state, &pause, &questionState)
	if err != nil || state != "paused" || pause != "held" || questionState != "open" {
		t.Fatalf("task and question state = (%q, %q, %q), %v", state, pause, questionState, err)
	}
}
