package main

import (
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

func TestNavQuestionsCountMatchesOpenInbox(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	outsider := e.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,project_id,state,addressed_to,data) VALUES
		('inbox','operator_decision','In the inbox','desiign','open',NULL,'{}'),
		('other','operator_decision','Other project','hello-world','open',NULL,'{}'),
		('projectless','operator_decision','No project',NULL,'open',NULL,'{"cause":null}'),
		('answered','operator_decision','Answered','desiign','answered',NULL,'{}'),
		('withdrawn','operator_decision','Withdrawn','desiign','withdrawn',NULL,'{}'),
		('bot','operator_decision','For a bot','desiign','open','bot:test','{}'),
		('problem','operator_decision','Operational problem','desiign','open',NULL,'{"cause":{"code":"fixture"}}')`)

	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by)
		VALUES ('inbox-failure','desiign','Failed work','in_progress',$1)`, testOwnerEmail)
	var failed contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": "inbox-failure", "action": "fail"}, owner, &failed)
	if len(failed.Questions) != 1 {
		t.Fatalf("expected one triage question, got %+v", failed.Questions)
	}
	triageID := failed.Questions[0].Id

	check := func(headers map[string]string, listFilter doc, in, outside int64, split bool) {
		t.Helper()
		var nav contract.NavCountsReply
		e.opInto(t, "nav_counts", doc{}, headers, &nav)
		want := contract.NavCount{InFocus: in, Outside: outside, Split: split, View: "Open", Label: "open"}
		if got, ok := nav.Sections["questions"]; !ok || got != want {
			t.Fatalf("questions counter = %+v (present: %v), want %+v", got, ok, want)
		}
		listFilter["state"], listFilter["forPeople"], listFilter["includeFailureTriage"] = "open", true, true
		var list contract.QuestionsListReply
		e.opInto(t, "questions_list", listFilter, headers, &list)
		var inbox int64
		for _, row := range list.Questions {
			if row.Cause == nil {
				inbox++
			}
		}
		if inbox != in {
			t.Fatalf("Questions inbox has %d rows, badge counts %d", inbox, in)
		}
	}

	check(owner, doc{}, 4, 0, false)
	check(member, doc{}, 2, 0, false)
	check(outsider, doc{}, 0, 0, false)

	var people contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"state": "open", "forPeople": true}, owner, &people)
	if slices.ContainsFunc(people.Questions, func(row contract.QuestionRow) bool { return row.Id == triageID }) {
		t.Fatal("triage appeared in the people-only read without the queue option")
	}
	for _, actor := range []struct {
		headers     map[string]string
		eligibility string
	}{
		{owner, "eligible"},
		{member, "read-only"},
	} {
		var detail contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": triageID}, actor.headers, &detail)
		if len(detail.Questions) != 1 || deref(detail.Questions[0].AnswerEligibility) != actor.eligibility {
			t.Fatalf("triage detail eligibility: got %+v, want %s", detail.Questions, actor.eligibility)
		}
	}
	answer := doc{"questionId": triageID, "answer": ackFailedTask}
	if status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", answer, member); status != 403 {
		t.Fatalf("member without triage authority received %d", status)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:triage-fixture-agent"
		_, err := e.app.runOp(q, "questions_answer", jsonBytes(answer), nil)
		return err
	})
	var forbidden *HTTPError
	if !asHTTP(err, &forbidden) || forbidden.Code != 403 {
		t.Fatalf("agent acting for the owner received %v, want HTTP 403", err)
	}

	var settings contract.PersonSettings
	e.opInto(t, "person_settings_set", doc{"focus": []string{"desiign"}, "ignored": []string{"hello-world"}}, owner, &settings)
	check(owner, doc{"projectIds": []string{"desiign"}}, 2, 1, true)
	e.opInto(t, "person_settings_set", doc{"focus": []string{"-"}}, owner, &settings)
	check(owner, doc{"projectIds": []string{"-"}}, 1, 2, true)
	e.opInto(t, "person_settings_set", doc{"focus": []string{}, "ignored": []string{"hello-world", "-"}}, owner, &settings)
	check(owner, doc{"excludeProjectIds": []string{"hello-world", "-"}}, 2, 0, false)

	// Directly addressed questions can reach a person without a grant on the question's project.
	// Creation and both terminal transitions must invalidate that person's counter too.
	var cursor contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, member, &cursor)
	for _, step := range []struct {
		sql string
		id  string
		n   int64
	}{
		{`INSERT INTO question(id,kind,text,project_id,addressed_to) VALUES ('direct','operator_decision','For the member','hello-world','member@trial.test')`, "direct", 3},
		{`UPDATE question SET state='answered' WHERE id='direct'`, "direct", 2},
		{`UPDATE question SET state='withdrawn' WHERE id='inbox'`, "inbox", 1},
	} {
		lifecycleSQL(t, e, step.sql)
		var next contract.ChangesSinceReply
		deadline := time.Now().Add(3 * time.Second)
		for {
			next = contract.ChangesSinceReply{}
			e.opInto(t, "changes_since", doc{"cursor": cursor.Cursor}, member, &next)
			if slices.ContainsFunc(next.Changes, func(c contract.Change) bool {
				return c.Kind == "question" && c.Id == step.id && slices.Contains(c.Touches, "nav_counts")
			}) {
				break
			}
			if next.Held == nil || !*next.Held || time.Now().After(deadline) {
				t.Fatalf("change for %s did not invalidate nav_counts: %+v", step.id, next)
			}
			cursor = next
			time.Sleep(10 * time.Millisecond)
		}
		cursor = next
		check(member, doc{}, step.n, 0, false)
	}
}
