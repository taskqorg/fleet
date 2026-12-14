package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// designStageTask is a visual Fleet task whose designer conversation ended a run with one stored draft picture.
func designStageTask(t *testing.T, e *testCoordEnv, title string) (task contract.TaskDetail, session, designer, picture string) {
	t.Helper()
	e.opInto(t, "task_create", doc{"title": title, "projectId": "fleet", "completionRequirements": doc{"visualImpact": "visual"}}, e.ownerHeaders(), &task)
	session, designer, picture = retainDesignStageRun(t, e, task.Id)
	return task, session, designer, picture
}

func retainDesignStageRun(t *testing.T, e *testCoordEnv, taskID string) (session, designer, picture string) {
	t.Helper()
	session, designer, picture = newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", session, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id,started_at,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,now(),now(),'{"report":{"outcome":"succeeded","summary":"Prepared design previews"}}')`,
		designer, taskID, session, designProfileID)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'fleet',$2,$3,'prod',$4,9,'image/png','draft.png','stored')`, picture, taskID, designer, strings.Repeat("a", 64))
	return session, designer, picture
}

func fleetDesignProject(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "one-path-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"roles": doc{"designer": designProfileID, "worker": "coding-worker"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented one-path design fixture."}},
	}}, e.ownerHeaders(), &project)
}

func TestLegacyDesignDeclarationKeepsWaitingWriter(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Keep the existing legacy writer", "projectId": "fleet",
		"completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	if err := e.app.taskAutoStart(e.ctx); err != nil {
		t.Fatal(err)
	}
	var writerID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution
		WHERE task_id=$1 AND state='preparing' AND host_id IS NULL`, task.Id).Scan(&writerID); err != nil {
		t.Fatalf("expected an existing unplaced writer: %v", err)
	}
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='[]' WHERE id=$1`, task.Id)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "visual"}, e.ownerHeaders(), &task)
	for range 2 {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			writer, err := executionGetAs[dispatchExecution](q, writerID)
			if err != nil {
				return err
			}
			_, _, err = claimDesignInputs(q, task.Id, writerID, "unused", "github.com/taskqorg/fleet")
			var waiting *designBuildWait
			if !errors.As(err, &waiting) || waiting.reason != designWaitsForDesigner {
				t.Fatalf("writer admission before owner selection: %v", err)
			}
			retired, err := retireOrphanedDesignWriter(q, &writer, waiting.reason)
			if err == nil && retired {
				t.Error("dispatch retired the existing legacy writer while it was waiting for design")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id=$1 AND host_id IS NULL`, writerID).Scan(&state); err != nil || state != "preparing" {
		t.Fatalf("existing writer state = %q (%v), want preparing without a host", state, err)
	}
}

// T-FLT-859: pending design work can be skipped, but any recorded owner choice fences reclassification.
func TestVisualImpactReduction(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	for _, impact := range []string{"minor-ui", "nonvisual"} {
		t.Run(impact, func(t *testing.T) {
			initial := "visual"
			if impact == "nonvisual" {
				initial = "nonvisual"
			}
			var task contract.TaskDetail
			e.opInto(t, "task_create", doc{"title": "Reclassify after design triage", "projectId": "fleet",
				"completionRequirements": doc{"visualImpact": initial}}, e.ownerHeaders(), &task)
			if initial == "nonvisual" {
				if err := e.app.taskAutoStart(e.ctx); err != nil {
					t.Fatal(err)
				}
				var orphan string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution
					WHERE task_id=$1 AND state='preparing'`, task.Id).Scan(&orphan); err != nil {
					t.Fatalf("original writer was not admitted: %v", err)
				}
				e.opInto(t, "task_update", doc{"taskId": task.Id, "visualImpact": "visual"}, e.ownerHeaders(), &task)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					writer, err := executionGetAs[dispatchExecution](q, orphan)
					if err != nil {
						return err
					}
					retired, err := retireOrphanedDesignWriter(q, &writer, designWaitsForDesigner)
					if err == nil && !retired {
						t.Error("unstarted writer was not retired")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			session, _, _ := retainDesignStageRun(t, e, task.Id)
			card := newID()
			lifecycleSQL(t, e, `UPDATE session SET payload='{"role":"designer","agentConfig":{"id":"codex-designer"}}' WHERE id=$1`, session)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting' WHERE id=$1`, task.Id)
			lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,task_id,text,options,data)
				VALUES ($1,'operator_decision','fleet',$2,'Choose a design','["draft"]','{"productChoice":{"options":["draft"],"unsealedArtifacts":{"draft":[]}}}')`, card, task.Id)

			update := doc{"taskId": task.Id, "visualImpact": impact}
			task = contract.TaskDetail{}
			e.opInto(t, "task_update", update, e.ownerHeaders(), &task)
			e.opInto(t, "task_update", update, e.ownerHeaders(), &task)
			if got := designImpactOf(task.CompletionRequirements); got != impact {
				t.Fatalf("stored impact %q, want %q", got, impact)
			}
			if impact == "minor-ui" && (task.VisualStage == nil || *task.VisualStage != contract.TaskVisualStageImplement) ||
				impact == "nonvisual" && task.VisualStage != nil {
				t.Fatalf("wrong stage after reclassification: %v", task.VisualStage)
			}
			if status, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": card, "answer": "draft"}, e.ownerHeaders()); status != 409 || body["message"] != "Question withdrawn" {
				t.Fatalf("retired design card answered with HTTP %d %v", status, body)
			}
			var history contract.HistoryViewReply
			e.opInto(t, "history_view", doc{"taskId": task.Id, "kinds": []string{"task"}}, e.ownerHeaders(), &history)
			if len(history.Entries) == 0 {
				t.Fatal("missing task history")
			}
			entry := history.Entries[0]
			if entry.Verb != "changed" || entry.N != 1 || deref(entry.Actor) != testOwnerEmail ||
				string(entry.Detail["previous"]) != `"visual"` || string(entry.Detail["value"]) != string(jsonBytes(impact)) {
				t.Fatalf("missing attributed change in task history: %+v", history.Entries)
			}
			if err := e.app.taskAutoStart(e.ctx); err != nil {
				t.Fatal(err)
			}
			var writer string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id FROM execution e JOIN session s ON s.id=e.session_id
				WHERE e.task_id=$1 AND s.payload->>'role'='worker' AND e.state='preparing'`, task.Id).Scan(&writer); err != nil {
				t.Fatalf("first implementation writer was not admitted: %v", err)
			}
			if status, body := e.callJSON(t, "POST", "/api/ops/message_send",
				doc{"sessionId": session, "requestId": newID(), "text": "Continue the old design."}, e.ownerHeaders()); status != 409 ||
				body["message"] != errDesignImpactReduced.Error() {
				t.Fatalf("old designer conversation accepted a new turn: HTTP %d, message %v", status, body["message"])
			}
			if impact == "nonvisual" {
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', started_at=now(), ended_at=now(),
					data=data || '{"report":{"outcome":"succeeded"}}'::jsonb WHERE id=$1`, writer)
				if err := e.appStore.Write(e.ctx, &Request{app: e.app, person: owner}, nil, func(q *Request) error {
					_, err := acceptanceResult(q, task.Id, false, false, true)
					return err
				}); err != nil {
					t.Fatalf("implementation became ineligible for acceptance: %v", err)
				}
			}
		})
	}

	selected, _, _, picture := designStageTask(t, e, "Keep the selected design")
	var selection contract.DesignUnsealedSelectReply
	e.opInto(t, "design_unsealed_select", doc{"taskId": selected.Id, "artifactIds": []string{picture}}, e.ownerHeaders(), &selection)
	for _, impact := range []string{"minor-ui", "nonvisual"} {
		if status, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": selected.Id, "visualImpact": impact}, e.ownerHeaders()); status != 409 {
			t.Fatalf("reclassified a task after selection to %s: HTTP %d %v", impact, status, body)
		}
	}
}

// The owner's choice of the designer's pictures admits the writer with no renderer and after an older sealed answer.
func TestDesignerPicturesReachOwnerChoiceWithoutRenderer(t *testing.T) {
	old := pds18StateFile
	pds18StateFile = filepath.Join(t.TempDir(), "pds18-state.json")
	t.Cleanup(func() { pds18StateFile = old })
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	var readiness contract.DesignRendererReadinessReply
	e.opInto(t, "design_renderer_readiness", doc{}, e.ownerHeaders(), &readiness)
	if readiness.State != contract.RendererQualificationStateUnconfirmed {
		t.Fatalf("the fixture has a qualified renderer: %+v", readiness)
	}
	task, _, designer, picture := designStageTask(t, e, "Choose from the designer's pictures")
	// A sealed offer answered with rework before this change must not refuse the owner's later choice.
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,project_id,task_id,text,asked_by,addressed_to,answer,answered_by,answered_at,data)
		VALUES ($1,'operator_decision','answered','fleet',$2,'Choose a design','execution:designer',$3,$4,$3,now(),
		'{"designOffer":{"revision":1,"requestId":"r","digest":"x","request":{"repository":"github.com/taskqorg/fleet"}}}')`,
		newID(), task.Id, testOwnerEmail, designRework)

	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	writerSession, writer := newID(), newID()
	e.registerHost(t, "one-path-host")
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", writerSession, task.Id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref)
		VALUES ($1,'agent_run','preparing','one-path-host','fleet',$2,$3,'codex',now(),'{}','confirmed','{}')`, writer, writerSession, task.Id)
	var inputs []contract.InputArtifact
	claim := func(command string) string {
		t.Helper()
		err := e.appStore.Write(e.ctx, &Request{app: e.app, person: owner}, nil, func(q *Request) (err error) {
			inputs, _, err = claimDesignInputs(q, task.Id, writer, command, fleetDesignRepository)
			return err
		})
		var pending *designBuildWait
		if errors.As(err, &pending) {
			return pending.reason
		}
		if err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if got := claim("c1"); got != "Waiting for design pictures from the designer" {
		t.Fatalf("before any pictures the writer waits with %q", got)
	}

	const option = "draft"
	request := scopedRequest(e.ctx, e.app, owner)
	request.agent = "execution:" + designer
	asked, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
		ProjectId: "fleet", RequestId: "one-path-card", Text: "Use this layout?", Choice: &contract.ProductChoice{
			Decision: ptr("Use this layout?"), OnSilence: ptr("Implementation waits for a decision."), Options: []string{option},
			OptionDetails: map[string]contract.ProductChoiceOption{
				option: {Label: ptr("Accept this layout"), Effect: ptr("Build the proposed layout."), ImageArtifactIds: []string{picture}},
			},
			UnsealedArtifacts: map[string][]string{option: {picture}},
		},
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := claim("c2"); got != "Waiting for the owner to choose a design" {
		t.Fatalf("with the pictures on a card the writer waits with %q", got)
	}
	e.opInto(t, "questions_answer", doc{"questionId": asked.(contract.QuestionAskReply).Id, "answer": option}, e.ownerHeaders(), &doc{})
	if got := claim("c3"); got != "" || len(inputs) != 1 || inputs[0].ArtifactId != picture {
		t.Fatalf("the owner's choice did not admit the writer: wait %q, inputs %+v", got, inputs)
	}
}

// T-FLT-929: a cancelled design handoff leaves no owner action, while its replacement keeps its choice.
func TestCancelledDesignHandoffRetiresTaskBoundChoices(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	headers := e.ownerHeaders()
	owner := e.app.peopleSnapshot().person(testOwnerEmail)

	cancel := func(taskID string) {
		t.Helper()
		var task contract.TaskDetail
		e.opInto(t, "task_cancel", doc{"taskId": taskID}, headers, &task)
		if task.State != contract.TaskStateCancelled {
			t.Fatalf("cancelled task %s: state %s", taskID, task.State)
		}
	}
	question := func(id string) contract.QuestionRow {
		t.Helper()
		var reply contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": id}, headers, &reply)
		if len(reply.Questions) != 1 {
			t.Fatalf("question %s: got %d records", id, len(reply.Questions))
		}
		return reply.Questions[0]
	}
	askDraft := func(designer, picture, decision string) string {
		t.Helper()
		request := scopedRequest(e.ctx, e.app, owner)
		request.agent = "execution:" + designer
		out, err := e.app.runOp(request, "question_ask", jsonBytes(contract.QuestionAskRequest{
			ProjectId: "fleet", RequestId: newID(), Text: decision, Choice: &contract.ProductChoice{
				Decision: &decision, OnSilence: ptr("Implementation waits for a selection."), Options: []string{"draft"},
				OptionDetails: map[string]contract.ProductChoiceOption{
					"draft": {Label: ptr("Select draft"), Effect: ptr("Use these pictures for implementation."), ImageArtifactIds: []string{picture}},
				},
				UnsealedArtifacts: map[string][]string{"draft": {picture}},
			},
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(contract.QuestionAskReply).Id
	}

	var target contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Original implementation", "projectId": "fleet",
		"completionRequirements": doc{"visualImpact": "visual"}}, headers, &target)
	decision := "Select the design-only handoff for " + deref(target.Code)
	design, _, designer, picture := designStageTask(t, e, "Original design-only handoff")
	old := askDraft(designer, picture, decision)
	legacy, _, legacyDesigner, legacyPicture := designStageTask(t, e, "Earlier design-only handoff")
	legacyCard := askDraft(legacyDesigner, legacyPicture, decision)
	_, _, replacementDesigner, replacementPicture := designStageTask(t, e, "Authorized implementation restart")
	replacement := askDraft(replacementDesigner, replacementPicture, "Select the draft for the restart")

	lifecycleSQL(t, e, `INSERT INTO question (id,kind,class,project_id,task_id,text,addressed_to,options,data) VALUES
		('product-choice','operator_decision','owner_decision','fleet',$1,'Choose a product policy',$2,'["keep","change"]',
		 '{"productChoice":{"options":["keep","change"]}}'),
		('queue-plan','operator_decision','owner_decision','fleet',NULL,'Approve the Fleet PM queue cleanup plan',$2,
		 '["approve","revise"]','{"productChoice":{"options":["approve","revise"]}}')`, design.Id, testOwnerEmail)

	cancel(target.Id)
	if got := question(old).State; got != "open" {
		t.Fatalf("cancelling a task mentioned in the decision changed the active design card to %s", got)
	}
	cancel(design.Id)
	if got := question(old).State; got != "withdrawn" {
		t.Errorf("cancellation left the design handoff %s", got)
	}
	// Model a historical cancellation from before task cancellation withdrew design handoffs.
	lifecycleSQL(t, e, "UPDATE task SET state='cancelled' WHERE id=$1", legacy.Id)
	if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	for card, artifact := range map[string]string{old: picture, legacyCard: legacyPicture} {
		if got := question(card); got.State != "withdrawn" || got.ChoiceCard == nil ||
			len(got.ChoiceCard.Options) < 1 || len(got.ChoiceCard.Options[0].DraftArtifactIds) != 1 ||
			got.ChoiceCard.Options[0].DraftArtifactIds[0] != artifact {
			t.Errorf("expected retained withdrawn draft %s, got %+v", card, got)
		}
		var retained, audited bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			EXISTS (SELECT 1 FROM artifact WHERE id=$1 AND state='stored' AND tombstoned_at IS NULL),
			EXISTS (SELECT 1 FROM audit_log WHERE target='question:'||$2 AND value='"withdrawn"'::jsonb
			  AND payload->>'reason' LIKE '%Design handoff withdrawn because its design task was cancelled')`,
			artifact, card).Scan(&retained, &audited); err != nil || !retained || !audited {
			t.Errorf("draft %s: stored=%t withdrawal audited=%t err=%v", card, retained, audited, err)
		}
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/questions_answer",
		doc{"questionId": old, "answer": designRework}, headers); status != 409 || body["message"] != "Question withdrawn" {
		t.Errorf("retired handoff accepted rework: HTTP %d %v", status, body)
	}
	if got := question(replacement); got.State != "open" || deref(got.AnswerEligibility) != "eligible" || len(got.BlockedAnswers) != 0 {
		t.Errorf("replacement draft is no longer selectable: %+v", got)
	}
	if got := question("product-choice").State; got != "withdrawn" {
		t.Errorf("choice bound to the cancelled task stayed %s", got)
	}
	if got := question("queue-plan").State; got != "open" {
		t.Errorf("taskless choice changed to %s", got)
	}
}

// A designer that ended without a decision card is asked for its pictures once; a paused task waits for its resume.
func TestDesignStageWakeAsksTheDesignerOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, _, _ := designStageTask(t, e, "Wake the design stage")
	// A writer that Fleet retired after the designer's run does not hide the designer from the wake.
	writerSession := newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", writerSession, task.Id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,started_at,ended_at,data)
		VALUES ($1,'agent_run','cancelled','confirmed','fleet',$2,$3,now(),now(),'{}')`, newID(), task.Id, writerSession)
	var plain contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "No pictures needed", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &plain)
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	lifecycleSQL(t, e, "DELETE FROM task_wake WHERE task_id IN ($1,$2)", task.Id, plain.Id)

	// The deploy migration wakes the design-stage task only, whatever its pause state.
	migrations, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if strings.HasSuffix(m.Name(), "_wake_design_stage.sql") {
			sql, err := os.ReadFile("migrations/" + m.Name())
			if err != nil {
				t.Fatal(err)
			}
			lifecycleSQL(t, e, string(sql))
		}
	}
	asked := func() (wakes, turns int, disposition string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM task_wake WHERE task_id IN ($1,$2)),
			(SELECT count(*) FROM message WHERE request_id=$3)+(SELECT count(*) FROM queued_message WHERE request_id=$3 AND session_id=$4),
			coalesce((SELECT disposition FROM task_wake WHERE id='task:'||$1),'')`,
			task.Id, plain.Id, "design-pictures:"+task.Id, session).Scan(&wakes, &turns, &disposition); err != nil {
			t.Fatal(err)
		}
		return
	}
	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	if wakes, turns, disposition := asked(); wakes != 1 || turns != 0 || disposition != "operator pause" {
		t.Fatalf("paused design task: %d wakes, %d designer turns, disposition %q", wakes, turns, disposition)
	}
	e.opInto(t, "task_update", doc{"taskId": task.Id, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
	runLifecycleWake(t, e, "task:"+task.Id, now)
	if _, turns, disposition := asked(); turns != 1 || disposition != "designer asked for pictures" {
		t.Fatalf("resumed design task: %d designer turns, disposition %q", turns, disposition)
	}
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE session_id=$1", session)
	lifecycleSQL(t, e, "UPDATE task_wake SET disposition=NULL,attempts=0,next_attempt_at=now(),revision=revision+1 WHERE id=$1", "task:"+task.Id)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	if _, turns, _ := asked(); turns != 1 {
		t.Fatalf("the designer was asked %d times", turns)
	}
}

func TestDesignReworkReachesDesignerWithoutPicturesRequest(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	for _, tc := range []struct{ name, note string }{{"with note", "N"}, {"without note", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, designer, picture := designStageTask(t, e, "Rework the design "+tc.name)
			qid := postDesignCard(t, e, designer, picture)
			answer := doc{"questionId": qid, "answer": designRework}
			want := designRework
			if tc.note != "" {
				answer["reworkNote"] = tc.note
				want += "\n" + tc.note
			}
			e.opInto(t, "questions_answer", answer, e.ownerHeaders(), &contract.QuestionRow{})
			now := time.Now().Add(time.Second)
			runLifecycleWake(t, e, "task:"+task.Id, now)
			if got := readDesignDeadEnd(t, e, task.Id, session); got.turns != 0 {
				t.Fatalf("task wake requested pictures after rework: %+v", got)
			}
			rid := "reply:" + qid
			runLifecycleWake(t, e, rid, now)
			var replies int
			var text string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(text),'') FROM message
				WHERE session_id=$1 AND request_id=$2`, session, rid).Scan(&replies, &text); err != nil {
				t.Fatal(err)
			}
			if replies != 1 || !strings.HasSuffix(text, ":\n"+want) {
				t.Fatalf("designer received %d replies, text %q, want one reply ending in %q", replies, text, want)
			}
			// The reply turn finishes successfully without posting a replacement card.
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', started_at=now(), ended_at=now()
				WHERE id=(SELECT execution_id FROM message WHERE session_id=$1 AND request_id=$2)`, session, rid)
			rewakeTask(t, e, task.Id)
			runLifecycleWake(t, e, "task:"+task.Id, now)
			auditDesign(t, e, now)
			if got := readDesignDeadEnd(t, e, task.Id, session); got.turns != 0 || got.problem != "" {
				t.Fatalf("before the deadline: %+v", got)
			}
			for _, elapsed := range []time.Duration{31 * time.Minute, 32 * time.Minute} {
				auditDesign(t, e, now.Add(elapsed))
				if got := readDesignDeadEnd(t, e, task.Id, session); got.turns != 0 || got.problem != "open" || got.count != 1 {
					t.Fatalf("at %s: expected one dead-end Problem and no pictures request, got %+v", elapsed, got)
				}
			}
		})
	}
}

// T-FLT-858: owner input must get ahead of recovery, and a later card from the same conversation cannot hold it.
func TestDesignOwnerInputPrecedesTaskWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, picture := designStageTask(t, e, "Order owner words")
	qid := postDesignCard(t, e, designer, picture)
	lifecycleSQL(t, e, "UPDATE execution SET state='running',ended_at=NULL WHERE id=$1", designer)
	const note, chat = "  Keep the title.\nChange spacing.  ", "Start with the header."
	headers := e.ownerHeaders()
	var stored contract.QuestionRow
	e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": designRework, "reworkNote": note}, headers, &stored)
	if deref(stored.ReworkNote) != note || !strings.HasPrefix(deref(stored.AnswerDelivery), "waiting:") {
		t.Fatalf("answer response did not retain the note and receipt: %+v", stored)
	}
	e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "owner-chat", "text": chat}, headers, &doc{})

	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+task.Id, now)
	var disposition, wait *string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT disposition,wait_reason FROM task_wake WHERE id=$1", "task:"+task.Id).Scan(&disposition, &wait); err != nil ||
		disposition != nil || deref(wait) != "pending owner answer" {
		t.Fatalf("task wake ran past owner input: disposition %v, wait %v, error %v", disposition, wait, err)
	}

	// A later withdrawn card must not hide the last rework target.
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,project_id,task_id,text,state,data)
		SELECT $1,kind,project_id,task_id,'Withdrawn draft','withdrawn',data FROM question WHERE id=$2`, newID(), qid)
	// Ask another card after the answer; the same retained draft should be flagged while remaining answerable.
	newer := newID()
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4)`, newer, task.Id, session, designProfileID)
	repost := postDesignCard(t, e, newer, picture)
	var rows contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"questionId": repost}, headers, &rows)
	if len(rows.Questions) != 1 || rows.Questions[0].State != "open" || rows.Questions[0].ChoiceCard == nil ||
		deref(rows.Questions[0].ChoiceCard.SamePicturesAs) != deref(stored.Code) {
		t.Fatalf("identical repost should keep its open card with the prior question code: %+v", rows)
	}

	rid := "reply:" + qid
	runLifecycleWake(t, e, rid, now)
	var queuedText string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM queued_message WHERE request_id=$1 AND state='queued'", rid).Scan(&queuedText); err != nil ||
		!strings.HasSuffix(queuedText, designRework+"\n"+note) {
		t.Fatalf("reply did not queue verbatim while busy and a newer card is open: %q, %v", queuedText, err)
	}
	e.opInto(t, "questions_list", doc{"questionId": qid}, headers, &rows)
	if len(rows.Questions) != 1 || deref(rows.Questions[0].AnswerDelivery) != "waiting: conversation busy" {
		t.Fatalf("after a reload, expected the conversation wait: %+v", rows)
	}

	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1", designer)
	promote := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return agentPromoteOnly(q, session)
		}); err != nil {
			t.Fatal(err)
		}
	}
	promote()
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',started_at=now(),ended_at=now()
		WHERE id=(SELECT execution_id FROM message WHERE request_id=$1 AND session_id=$2)`, rid, session)
	promote()

	var requests, texts []string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT array_agg(request_id ORDER BY seq),array_agg(text ORDER BY seq)
		FROM message WHERE session_id=$1`, session).Scan(&requests, &texts); err != nil ||
		len(requests) != 2 || requests[0] != rid || requests[1] != "owner-chat" || texts[0] != queuedText || texts[1] != chat {
		t.Fatalf("message order or text changed: %v, %q, %v", requests, texts, err)
	}
	e.opInto(t, "questions_list", doc{"questionId": qid}, headers, &rows)
	if len(rows.Questions) != 1 || !strings.HasPrefix(deref(rows.Questions[0].AnswerDelivery), "delivered to ") ||
		deref(rows.Questions[0].ReworkNote) != note {
		t.Fatalf("delivered receipt unavailable after reload: %+v", rows)
	}
}

func TestDesignReworkTelegramPreservesDesignerInput(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	const note = "  Keep title & icon.\nRework spacing.  "
	for _, viaTelegram := range []bool{false, true} {
		task, session, designer, picture := designStageTask(t, e, "Compare web and Telegram rework")
		qid := postDesignCard(t, e, designer, picture)
		headers := e.ownerHeaders()
		if viaTelegram {
			owner := e.app.peopleSnapshot().person(testOwnerEmail)
			var claim kitClaim
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				telegramAnswer(q, &claim, owner, qid, note, tgAnswerAt{replied: true, email: owner.Email})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := claim.Call(e.ctx).(tgDelivered); got.err != nil {
				t.Fatal(got.err)
			}
		} else {
			e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": designRework, "reworkNote": note}, headers, &contract.QuestionRow{})
		}
		rid := "reply:" + qid
		runLifecycleWake(t, e, rid, time.Now().Add(time.Second))
		var input string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.data->'dispatch'->>'input' FROM message m JOIN execution e ON e.id=m.execution_id
			WHERE m.session_id=$1 AND m.request_id=$2 AND e.task_id=$3`, session, rid, task.Id).Scan(&input); err != nil ||
			input != questionReplyText(qid, "Use this layout?", designRework+"\n"+note) {
			t.Fatalf("rework via Telegram=%t had designer input %q (%v)", viaTelegram, input, err)
		}
	}
}

// A wake already preparing must yield. An earlier chat keeps its place within the answer's millisecond,
// and stopping that chat's run leaves the saved owner answer available for the next turn.
func TestOwnerInputSupersedesPreparingWakeAndSurvivesStop(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	task, session, designer, picture := designStageTask(t, e, "Wait for capacity")
	qid := postDesignCard(t, e, designer, picture)
	wakeID, wakeText := "design-pictures:"+task.Id, "Fleet asks for the designer's pictures."
	var wakeExecution string
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		d, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session, RequestId: &wakeID, Text: &wakeText}, "wake")
		if err == nil {
			wakeExecution = d.execution.ID
		}
		return err
	})
	e.opInto(t, "message_send", doc{"sessionId": session, "requestId": "earlier-chat", "text": "An earlier instruction."}, e.ownerHeaders(), &doc{})
	const note = "  Keep the header.  "
	e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": designRework, "reworkNote": note}, e.ownerHeaders(), &contract.QuestionRow{})
	lifecycleSQL(t, e, "UPDATE question SET answered_at='2026-12-11T08:00:01.001800Z' WHERE id=$1", qid)
	lifecycleSQL(t, e, "UPDATE queued_message SET created_at='2026-12-11T08:00:01.001200Z' WHERE session_id=$1 AND request_id='earlier-chat'", session)
	rid := "reply:" + qid
	runLifecycleWake(t, e, rid, time.Now().Add(time.Second))
	write(func(q *Request) error { return e.app.dispatchOne(q, wakeExecution, nil, "", &dispatchStalls{}) })

	var state, stop string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,data->>'automaticStop' FROM execution WHERE id=$1`, wakeExecution).Scan(&state, &stop); err != nil ||
		state != "cancelled" || stop != "superseded" {
		t.Fatalf("owner input did not supersede the unclaimed wake: %q %q %v", state, stop, err)
	}
	write(func(q *Request) error { return agentPromoteOnly(q, session) })
	var chatRun string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM message
		WHERE session_id=$1 AND request_id='earlier-chat'`, session).Scan(&chatRun); err != nil {
		t.Fatalf("earlier chat did not start before the reply in the same millisecond: %v", err)
	}
	write(func(q *Request) error {
		_, err := requestExecutionStop(q, chatRun, false)
		return err
	})
	write(func(q *Request) error { return agentPromoteOnly(q, session) })
	var input string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT x.data->'dispatch'->>'input' FROM message m JOIN execution x ON x.id=m.execution_id
		WHERE m.session_id=$1 AND m.request_id=$2`, session, rid).Scan(&input); err != nil ||
		!strings.HasSuffix(input, designRework+"\n"+note) {
		t.Fatalf("reply was lost after stopping the earlier chat: %q (%v)", input, err)
	}
}

func TestTelegramReworkReceiptRefreshesAfterDelivery(t *testing.T) {
	e := openTestCoordinator(t, false)
	fleetDesignProject(t, e)
	_, session, designer, picture := designStageTask(t, e, "Refresh the Telegram receipt")
	qid := postDesignCard(t, e, designer, picture)
	cardID, chat := "q:"+qid, int64(12345)
	privateCard := "qp:" + qid
	repairedCard := privateCard + ":resend"
	lifecycleSQL(t, e, `INSERT INTO telegram_person (email,telegram_user_id,language) VALUES ($1,$2,'en')`, testOwnerEmail, chat)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := telegramQuestionMessage(q, cardID, qid, "en", chat, 0, "", session, nil); err != nil {
			return err
		}
		if err := telegramQuestionMessage(q, privateCard, qid, "en", chat, 0, "", session, nil); err != nil {
			return err
		}
		return telegramQuestionMessage(q, repairedCard, qid, "en", chat, 0, "", session, nil)
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=678 WHERE id=$1", cardID)
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=679 WHERE id=$1", privateCard)
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=680 WHERE id=$1", repairedCard)
	e.opInto(t, "questions_answer", doc{"questionId": qid, "answer": designRework, "reworkNote": "Keep the header."}, e.ownerHeaders(), &contract.QuestionRow{})
	pass := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, telegramCloseDecisions); err != nil {
			t.Fatal(err)
		}
	}
	edit := "qend:" + qid
	pass()
	var text string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM telegram_outbox WHERE id=$1", edit).Scan(&text); err != nil ||
		!strings.Contains(text, "“Keep the header.” · waiting: reply scheduling") {
		t.Fatalf("initial Telegram receipt %q (%v)", text, err)
	}
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=678 WHERE id=$1", edit)
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=679 WHERE id='qlog:'||$1", qid)
	repair := "qlog:" + qid + ":resend"
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='sent',telegram_message_id=680,text='✓ Answered: {}' WHERE id=$1`, repair)
	pass()
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM telegram_outbox WHERE id=$1", repair+":context").Scan(&text); err != nil ||
		!strings.Contains(text, " · waiting: ") {
		t.Fatalf("repaired Telegram receipt %q (%v)", text, err)
	}
	lifecycleSQL(t, e, "UPDATE telegram_outbox SET state='sent',telegram_message_id=680 WHERE id=$1", repair+":context")
	runLifecycleWake(t, e, "reply:"+qid, time.Now().Add(time.Second))
	lifecycleSQL(t, e, `UPDATE execution SET state='running',started_at='2026-12-11T08:00:00Z'
		WHERE id=(SELECT execution_id FROM message WHERE session_id=$1 AND request_id=$2)`, session, "reply:"+qid)
	pass()
	pass()
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM telegram_outbox WHERE id=$1 AND edit_message_id=678", edit+":delivered").Scan(&text); err != nil ||
		!strings.Contains(text, "“Keep the header.” · delivered to "+designProfileID+" 08:00 UTC") {
		t.Fatalf("updated Telegram receipt %q (%v)", text, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM telegram_outbox WHERE id=$1 AND edit_message_id=680", repair+":delivered").Scan(&text); err != nil ||
		!strings.Contains(text, "“Keep the header.” · delivered to "+designProfileID+" 08:00 UTC") {
		t.Fatalf("updated repaired Telegram receipt %q (%v)", text, err)
	}
	lifecycleSQL(t, e, "UPDATE telegram_person SET language='ru' WHERE telegram_user_id=$1", chat)
	lifecycleSQL(t, e, `UPDATE question SET data=data||'{"inboxPresentation":{}}' WHERE id=$1`, qid)
	pass()
	var edits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM telegram_outbox WHERE edit_message_id=679 AND id LIKE 'qlog:'||$1||'%delivered'", qid).Scan(&edits); err != nil || edits != 1 {
		t.Fatalf("private Telegram delivery edits = %d after localization (%v)", edits, err)
	}
}
