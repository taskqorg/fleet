package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func TestTaskFailureTriage(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const chat int64 = 918004 // invented
	now := time.Now().UTC().Truncate(time.Minute)
	oldOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = oldOrigin })
	write := func(f func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, nil, f); err != nil {
			t.Fatal(err)
		}
	}
	home := func(args doc) contract.HomeViewReply {
		t.Helper()
		var got contract.HomeViewReply
		e.opInto(t, "home_view", args, h, &got)
		if got.FailedTasks == nil {
			t.Fatal("missing scoped failure count")
		}
		return got
	}
	logicalCount := func(query string, args ...any) int {
		t.Helper()
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, query, args...).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, testOwnerEmail, chat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	tasks := make([]contract.TaskDetail, 0, 5)
	for index, project := range []string{"hello-world", "hello-world", "hello-world", "hello-world", "desiign"} {
		id := fmt.Sprintf("terminal-failure-%d", index)
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by,expected_outcome)
			VALUES ($1,$2,'A failed import','in_progress',$3,'Preserve the full original brief')`, id, project, testOwnerEmail)
		if index == 1 {
			e.opInto(t, "task_update", doc{"taskId": id, "title": "  "}, h, &contract.TaskDetail{})
		}
		if index == 3 {
			var edited contract.TaskDetail
			e.opInto(t, "task_update", doc{"taskId": id, "title": "A failed import " + strings.Repeat("界", 520)}, h, &edited)
			lifecycleSQL(t, e, `UPDATE task SET priority='urgent', result_destination='Retain the report',
				completion_requirements='{"requiresHuman":true}' WHERE id=$1`, id)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,problem)
				VALUES ('failed-import','agent_run','failed','confirmed',$1,$2,'step:provider-429:internal-details')`, id, project)
		}
		if index == 2 {
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,project_id,data)
				VALUES ('missing-failure-reason','agent_run','succeeded','confirmed',$1,$2,'{"report":{"outcome":"failed"}}')`, id, project)
		}
		var row contract.TaskDetail
		e.opInto(t, "task_update", doc{"taskId": id, "action": "fail"}, h, &row)
		if row.State != contract.TaskStateFailed || len(row.Questions) != 1 {
			t.Fatalf("terminal transition: state=%s, questions=%+v", row.State, row.Questions)
		}
		tasks = append(tasks, row)
	}
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ('historical','hello-world','Historical failure','failed')`)

	visible := home(doc{"projectIds": []string{"hello-world"}})
	if visible.FailedTasks.Total != 4 || len(visible.FailedTasks.Rows) != 3 || len(visible.Questions) != 0 ||
		visible.FailedTasks.Rows[0].Code != deref(tasks[3].Code) ||
		visible.FailedTasks.Rows[0].Reason != contract.PlainCause("step:provider-429", "").Text ||
		visible.FailedTasks.Rows[1].Reason != noTaskFailureReason || visible.FailedTasks.Rows[2].Title != "Untitled task" {
		t.Fatalf("scoped Home preview: %+v, questions=%v", visible.FailedTasks, visible.Questions)
	}
	if excluded := home(doc{"excludeProjectIds": []string{"hello-world"}}); excluded.FailedTasks.Total != 1 {
		t.Fatalf("ignored project count: %+v", excluded.FailedTasks)
	}
	var link contract.ViewLinkReply
	e.opInto(t, "view_link", doc{"view": doc{"view": "tasks", "state": []string{"failed"}, "triage": "unacknowledged"}}, h, &link)
	if deref(link.Path) != "/tasks?state=failed&triage=unacknowledged" {
		t.Fatalf("triage link: %+v", link.Path)
	}
	var page contract.TaskPageReply
	filter := doc{"projectId": []string{"hello-world"}, "untriaged": true}
	e.opInto(t, "task_page", doc{"filter": filter}, h, &page)
	if page.Total != 4 || len(page.Tasks) != 4 {
		t.Fatalf("filtered Tasks scope: %+v", page)
	}

	id := tasks[3].Questions[0].Id
	var prefs contract.PersonSettings
	e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"choice": "off"}}, h, &prefs)
	write(func(q *Request) error {
		if err := telegramPrivateDecisions(q, now); err != nil {
			return err
		}
		_, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("disabled choice sent a card: %v", err)
		}
		return nil
	})
	e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"choice": "instant"}}, h, &prefs)
	write(func(q *Request) error {
		for range 2 {
			if err := telegramPrivateDecisions(q, now); err != nil {
				return err
			}
		}
		if _, err := q.db().TelegramOutboxGet(q.ctx(), "qb:"+tasks[0].Questions[0].Id); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("failed task received a second inbox send identity: %v", err)
		}
		out, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
		if err == nil && (!strings.Contains(out.Text, deref(tasks[3].Code)) ||
			!strings.Contains(out.Text, visible.FailedTasks.Rows[0].Reason) || strings.Contains(out.Text, "internal-details") ||
			!strings.Contains(string(out.Payload), "qp:"+id+":0") || !strings.Contains(string(out.Payload), "Acknowledge")) {
			t.Fatalf("card has wrong copy or actions: %s, %s", out.Text, out.Payload)
		}
		return err
	})
	const message int64 = 101
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='sent',telegram_message_id=$2,sent_at=now() WHERE id=$1`, "qp:"+id, message)
	tap := func(number int64, choice int) {
		t.Helper()
		updateID := fmt.Sprintf("tg:%d", number)
		write(func(q *Request) error {
			_, err := q.db().TelegramUpdateAdd(q.ctx(), db.TelegramUpdateAddParams{ID: updateID, UpdateID: number, Payload: jsonBytes(tgUpdate{
				UpdateID: number, CallbackQuery: &tgCallback{
					ID: updateID, From: tgUser{ID: chat}, Message: &tgMessage{MessageID: message, Chat: tgChat{ID: chat, Type: "private"}},
					Data: fmt.Sprintf("qp:%s:%d", id, choice),
				},
			})})
			return err
		})
		e.telegramPass(t, "telegram-intake")
	}
	tap(780, 0)
	tap(781, 1)
	if got := e.telegramUpdate(t, "tg:780").Outcome; got != "answered" {
		t.Fatalf("retry callback did not answer: %s", got)
	}
	if got := e.telegramUpdate(t, "tg:781").Outcome; got != "tap-stale" {
		t.Fatalf("stale callback = %s", got)
	}
	var followUp contract.TaskDetail
	var followUpCode string
	write(func(q *Request) error {
		row, data, _, err := telegramPrivateDecision(q, id, true)
		if err != nil {
			return err
		}
		followUpCode = data.TaskFailureTriage.FollowUpCode
		if followUpCode == "" || row.TaskCode == nil {
			t.Fatal("confirmed retry did not retain the linked task code")
		}
		return telegramCloseDecisions(q)
	})
	var ref contract.EntityResolveReply
	e.opInto(t, "entity_resolve", doc{"code": followUpCode}, h, &ref)
	e.opInto(t, "task_get", doc{"taskId": ref.Id}, h, &followUp)
	source := tasks[3]
	if followUp.State != contract.TaskStateQueued || followUp.Title != source.Title || followUp.Priority != source.Priority ||
		deref(followUp.ExpectedOutcome) != deref(source.ExpectedOutcome) ||
		deref(followUp.ResultDestination) != deref(source.ResultDestination) ||
		string(followUp.CompletionRequirements) != string(source.CompletionRequirements) ||
		deref(followUp.ProjectId) != deref(source.ProjectId) || len(followUp.Executions) != 0 {
		t.Fatalf("retry must create a clean follow-up: %+v", followUp)
	}
	if n := logicalCount(`SELECT count(*) FROM telegram_outbox WHERE id='qlog:'||$1 AND edit_message_id=$2
		AND position($3 in text)>0 AND position('callback_data' in payload::text)=0`, id, message, followUpCode); n != 1 {
		t.Fatal("retry did not edit the original card with the confirmed follow-up and closed actions")
	}
	if n := logicalCount(`SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='retry_of'
		AND value=to_jsonb($2::text)`, followUp.Id, source.Id); n != 1 {
		t.Fatal("follow-up history did not retain the original task link")
	}
	var original contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": tasks[3].Id}, h, &original)
	if original.State != contract.TaskStateFailed || original.Questions[0].Answer == nil || *original.Questions[0].Answer != retryFailedTask {
		t.Fatal("retry changed or lost the original failure history")
	}
	e.opInto(t, "task_page", doc{"filter": filter}, h, &page)
	if page.Total != 3 || slices.ContainsFunc(page.Tasks, func(row contract.TaskRow) bool { return row.Id == original.Id }) {
		t.Fatal("confirmed Retry still appears in untriaged Tasks")
	}

	ackID := tasks[4].Questions[0].Id
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	var memberHome contract.HomeViewReply
	e.opInto(t, "home_view", doc{}, member, &memberHome)
	if memberHome.FailedTasks == nil || memberHome.FailedTasks.Total != 1 ||
		memberHome.FailedTasks.Rows[0].Code != deref(tasks[4].Code) {
		t.Fatalf("project member's read scope: %+v", memberHome.FailedTasks)
	}
	var memberTask contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": tasks[4].Id}, member, &memberTask)
	if len(memberTask.Questions) != 1 || deref(memberTask.Questions[0].AnswerEligibility) != "read-only" {
		t.Fatalf("project member received actionable triage controls: %+v", memberTask.Questions)
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": ackID, "answer": ackFailedTask}, member); status != 403 {
		t.Fatalf("project member without authority received %d", status)
	}
	var ack contract.QuestionRow
	e.opInto(t, "questions_answer", doc{"questionId": ackID, "answer": ackFailedTask}, h, &ack)
	if deref(ack.Answer) != ackFailedTask {
		t.Fatal("Acknowledge did not record its outcome")
	}
	if got := home(doc{"projectIds": []string{"desiign"}}); got.FailedTasks.Total != 0 {
		t.Fatalf("acknowledged failure still on Home: %+v", got.FailedTasks)
	}

	concurrentID := tasks[2].Questions[0].Id
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": concurrentID, "answer": retryFailedTask}, h)
			if status != 200 {
				t.Errorf("identical retry replay received %d", status)
			}
		})
	}
	both.Wait()
	if n := logicalCount(`SELECT count(*) FROM task WHERE state='queued' AND expected_outcome='Preserve the full original brief'`); n != 2 {
		t.Fatalf("expected one follow-up per retried failure, got %d", n)
	}
	competing := tasks[1].Questions[0].Id
	type answerResult struct {
		answer string
		status int
	}
	outcomes := make(chan answerResult, 2)
	for _, answer := range []string{retryFailedTask, ackFailedTask} {
		both.Go(func() {
			status, _ := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{"questionId": competing, "answer": answer}, h)
			outcomes <- answerResult{answer, status}
		})
	}
	both.Wait()
	a, b := <-outcomes, <-outcomes
	if a.status != 200 {
		a, b = b, a
	}
	if a.status != 200 || b.status != 409 {
		t.Fatalf("competing answers both changed the failure, or neither did: %+v, %+v", a, b)
	}
	expected := 2
	if a.answer == retryFailedTask {
		expected++
	}
	if n := logicalCount(`SELECT count(*) FROM task WHERE state='queued' AND expected_outcome='Preserve the full original brief'`); n != expected {
		t.Fatalf("the %s outcome retained %d follow-ups, expected %d", a.answer, n, expected)
	}
	e.opInto(t, "task_update", doc{"taskId": tasks[0].Id, "title": "  "}, h, &contract.TaskDetail{})
	e.opInto(t, "questions_answer", doc{"questionId": tasks[0].Questions[0].Id, "answer": retryFailedTask}, h, &contract.QuestionRow{})
	if n := logicalCount(`SELECT count(*) FROM task t JOIN audit_log a ON a.target='task:'||t.id
		WHERE t.state='queued' AND t.title='Untitled task' AND a.field='retry_of' AND a.value=to_jsonb($1::text)`, tasks[0].Id); n != 1 {
		t.Fatal("retry of a blank-title task did not get a readable title")
	}
}

func TestTaskFailureTriageCardPreservesUnspacedReason(t *testing.T) {
	reason := strings.Repeat("接続失敗", 300)
	card := telegramTaskFailureCard(db.TelegramPrivateDecisionsRow{Text: reason}, &taskFailureTriage{}, "en", "q:", true)
	if !strings.HasPrefix(reason, strings.TrimSuffix(card.Details, "…")) || len([]rune(card.Details)) != 600 {
		t.Fatalf("expected a readable failure excerpt, got %q", card.Details)
	}
}

func TestTaskFailureTriageRoomKeepsOneSend(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const chat int64 = -918004 // invented
	room := telegramRoomID(chat, 0)
	now := time.Now().UTC()
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'group')`, room, chat)
	const privateChat int64 = 918004 // invented
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'en')`, testOwnerEmail, privateChat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(privateChat, 0), privateChat)

	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by)
		VALUES ('room-failure','hello-world','Room task','in_progress',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by)
		VALUES ('room-conversation','hello-world','room-failure',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO telegram_work(id,session_id,room_id,created_by,title)
		VALUES ('room-work','room-conversation',$1,$2,'Work in the room')`, room, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,work_id,kind,text,state,telegram_message_id)
		VALUES ('notice:newwork:fixture',$1,'room-work','text','Room task','sent',91)`, chat)
	var task contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": "room-failure", "action": "fail"}, h, &task)
	id := task.Questions[0].Id
	var withdrawal contract.QuestionsWithdrawReply
	e.opInto(t, "questions_withdraw", doc{"ids": []string{id}, "reason": "fixture"}, h, &withdrawal)
	if len(withdrawal.Skipped) != 1 || withdrawal.Skipped[0].State != "open" {
		t.Fatalf("withdrawal should skip this open task decision: %+v", withdrawal)
	}
	queue := func(choice, expected string) {
		t.Helper()
		var prefs contract.PersonSettings
		e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"choice": choice}}, h, &prefs)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			run, err := q.db().TelegramSessionRun(q.ctx(), strPtr("room-conversation"))
			if err != nil || run.OpenQuestions != 0 {
				return fmt.Errorf("task triage counted as a conversation question: %d, %v", run.OpenQuestions, err)
			}
			if triage, _, err := telegramRoomFailureSendAllowed(q, "removed-question", "room-work", now); triage || err != nil {
				return fmt.Errorf("missing ordinary question changed legacy delivery: triage=%t, %v", triage, err)
			}
			if err := telegramQueueRoomDecisions(q, now); err != nil {
				return err
			}
			if err := telegramPrivateDecisions(q, now); err != nil {
				return err
			}
			out, err := q.db().TelegramOutboxGet(q.ctx(), "q:"+id)
			if expected == "" && errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if out.State != expected || out.ChatID != chat || deref(out.WorkID) != "room-work" {
				return fmt.Errorf("unexpected failure delivery: %s, %d, %v", out.State, out.ChatID, out.WorkID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	queue("off", "")
	queue("instant", "pending")
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { return telegramMilestones(q, now) }); err != nil {
		t.Fatal(err)
	}
	var statusEdits, milestoneMessages int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE id='status:room-work:ms:task:room-failure:failed' AND kind='edit'),
		count(*) FILTER (WHERE id='ms:room-work:task:room-failure:failed') FROM telegram_outbox`).Scan(&statusEdits, &milestoneMessages); err != nil ||
		statusEdits != 1 || milestoneMessages != 0 {
		t.Fatalf("expected only the work status edit: edits=%d, messages=%d, error=%v", statusEdits, milestoneMessages, err)
	}
	lifecycleSQL(t, e, `UPDATE telegram_outbox SET state='unknown',error='no send receipt' WHERE id='q:'||$1`, id)
	queue("instant", "unknown")
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE
		id IN ('q:'||$1, 'qp:'||$1, 'qp:'||$1||':resend')`, id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("room or private send reproduced an ambiguous delivery: %d, %v", count, err)
	}
	var home contract.HomeViewReply
	e.opInto(t, "home_view", doc{}, h, &home)
	if home.FailedTasks == nil || home.FailedTasks.Total != 1 {
		t.Fatalf("unknown Telegram delivery hid the failure: %+v", home.FailedTasks)
	}

	lifecycleSQL(t, e, `INSERT INTO question(id, project_id, kind, text, data)
		SELECT 'muted-triage-' || n, 'hello-world', 'operator_decision', 'Muted failure',
			'{"taskFailureTriage":{"title":"Muted task","roomSessionId":"room-conversation"}}'::jsonb
		FROM generate_series(1, 50) AS n`)
	lifecycleSQL(t, e, `INSERT INTO question(id, project_id, session_id, kind, text)
		VALUES ('ordinary-room-question', 'hello-world', 'room-conversation', 'agent_question', 'An ordinary question')`)
	var prefs contract.PersonSettings
	e.opInto(t, "person_settings_set", doc{"telegramNotify": doc{"choice": "off"}}, h, &prefs)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return telegramQueueRoomDecisions(q, now)
	}); err != nil {
		t.Fatal(err)
	}
	var ordinary, muted int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE id='q:ordinary-room-question' AND state='pending'),
		count(*) FILTER (WHERE id LIKE 'q:muted-triage-%') FROM telegram_outbox`).Scan(&ordinary, &muted); err != nil ||
		ordinary != 1 || muted != 0 {
		t.Fatalf("muted failures must not consume the batch: ordinary=%d, muted=%d, error=%v", ordinary, muted, err)
	}
}

func TestTerminalRecoveryDecisionWithdrawal(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by)
		VALUES ('terminal-recovery','hello-world','Failed work','in_progress',$1),
		       ('open-recovery','hello-world','Recoverable work','in_progress',$1)`, testOwnerEmail)
	stall := func(id, taskID string) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			pid, err := problemRaiseID(q, "task-recovery", Problem{Cause: taskRecoveryCause(taskID, id),
				Text: "Recovery fixture", ProjectID: "hello-world", Data: workStallEvidence{TaskID: taskID}})
			if err != nil {
				return err
			}
			_, err = askQuestionAs(q, questionAsk{ID: id, Kind: "operator_decision", ProjectID: "hello-world",
				Text: "Diagnose the worker failure", AskedBy: ptr("fleet"), Data: jsonBytes(workStallDecision{
					ProblemID: pid, StallEscalation: true, Escalation: "work-stall", HumanOnly: true,
					Key: &workStallKey{TaskID: taskID}, Actions: []string{"diagnose"},
				})})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	stall("terminal-stall", "terminal-recovery")
	stall("open-stall", "open-recovery")
	stall("closing-stall", "open-recovery")
	stall("historical-stall", "open-recovery")
	lifecycleSQL(t, e, `UPDATE problem SET question_id='closing-stall' WHERE cause=$1`, taskRecoveryCause("open-recovery", "closing-stall"))
	lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE cause=$1`, taskRecoveryCause("open-recovery", "historical-stall"))
	lifecycleSQL(t, e, `UPDATE question SET data=(data-'stallKey'-'stallActions')||'{"escalation":"only-you"}'
		WHERE id='historical-stall'`)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,task_id,project_id,text,asked_by,data) VALUES
		('legacy-recovery','operator_decision','terminal-recovery','hello-world','Retry worker turn','fleet','{"idle":true,"taskRecovery":"run_failed"}'),
		('product-choice','operator_decision','terminal-recovery','hello-world','Choose a product direction','fleet','{"stallEscalation":true,"escalation":"product","stallKey":{"TaskID":"terminal-recovery"}}'),
		('authority-choice','operator_decision','terminal-recovery','hello-world','Authorize a separate action','fleet','{"escalation":"authority"}'),
		('owner-only-choice','operator_decision','terminal-recovery','hello-world','Resolve an owner-only prerequisite','fixture-duty-bot','{"stallEscalation":true,"escalation":"only-you","stallKey":{"TaskID":"terminal-recovery"}}'),
		('result-choice','acceptance','terminal-recovery','hello-world','Review retained work','fleet','{}')`)
	lifecycleSQL(t, e, `UPDATE problem SET question_id='authority-choice' WHERE cause=$1`, taskRecoveryCause("terminal-recovery", "terminal-stall"))

	var detail contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": "terminal-recovery", "action": "fail"}, h, &detail)
	if detail.State != "failed" || !slices.ContainsFunc(detail.Questions, func(row contract.QuestionRow) bool {
		return row.State == "open" && slices.Equal(tgChoices(row.Options), []string{retryFailedTask, ackFailedTask})
	}) {
		t.Fatalf("terminal failure history or triage missing: %+v", detail)
	}
	check := func(id, state string, audited bool) {
		t.Helper()
		var result contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": id}, h, &result)
		if len(result.Questions) != 1 || string(result.Questions[0].State) != state {
			t.Fatalf("%s: want %s, got %+v", id, state, result.Questions)
		}
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log a JOIN question q ON a.target='question:'||q.id
			WHERE q.id=$1 AND a.field='state' AND a.value='"withdrawn"'
			  AND a.payload->>'reason'=q.data->'withdrawal'->>'reason' AND q.data->'withdrawal'->>'actor'=a.actor`,
			id).Scan(&n); err != nil ||
			(n != 0 && !audited) || (audited && n != 1) {
			t.Fatalf("%s: withdrawal audit count %d, error %v", id, n, err)
		}
	}
	check("legacy-recovery", "withdrawn", true)
	check("terminal-stall", "withdrawn", true)
	check("closing-stall", "open", false)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemsClose(q, []string{taskRecoveryCause("open-recovery", "closing-stall"),
			taskRecoveryCause("terminal-recovery", "terminal-stall")})
	}); err != nil {
		t.Fatal(err)
	}
	check("closing-stall", "withdrawn", true)
	for range 2 {
		if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	check("historical-stall", "withdrawn", true)
	check("terminal-stall", "withdrawn", true)
	for _, id := range []string{"open-stall", "product-choice", "authority-choice", "owner-only-choice", "result-choice"} {
		check(id, "open", false)
	}
}
