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
	session, designer, picture = newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session (id,project_id,task_id,directed_by) VALUES ($1,'fleet',$2,$3)", session, task.Id, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,project_id,task_id,session_id,profile_id,started_at,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4,now(),now(),'{"report":{"outcome":"succeeded","summary":"Prepared design previews"}}')`,
		designer, task.Id, session, designProfileID)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'fleet',$2,$3,'prod',$4,9,'image/png','draft.png','stored')`, picture, task.Id, designer, strings.Repeat("a", 64))
	return task, session, designer, picture
}

func fleetDesignProject(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "one-path-project", "id": "fleet", "content": doc{
		"settings":     doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented one-path design fixture."}},
	}}, e.ownerHeaders(), &project)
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
