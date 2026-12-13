package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A post-merge native release report survives PR reconciliation until there
// is coverage for its exact merged head. Publication is independent of landing.
func TestFleetReleaseBlockerRequiresCoveringNativeRelease(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()
	d := deliveryBlocker{Provider: "github", Host: "github.com", Repo: githubPublicRepo,
		Branch: "fleet/release-fixture", Number: 123, Head: strings.Repeat("a", 40),
		Task: "ended-release-fixture", Run: 456, Attempt: 1, Job: 789,
		Operation: "release", Reason: "diagnostics_unavailable"}
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ($1,'specq','Ended release fixture','cancelled')`, d.Task)
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	var p db.Problem
	write(func(q *Request) (err error) {
		p, err = raiseDeliveryBlocker(q, "specq", "", d)
		return err
	})
	pr := ghPull{Number: d.Number, Head: ghPullHead{Ref: d.Branch, SHA: d.Head},
		MergeSHA: strings.Repeat("b", 40), MergedAt: ptr(now.Add(-time.Minute).Format(time.RFC3339))}
	pr.Head.Repo.FullName = d.Repo
	receipt := contract.PublishingHostRecord{Provider: d.Provider, Host: d.Host, Repo: d.Repo,
		Number: d.Number, Branch: d.Branch, HeadSha: d.Head, State: "MERGED", ProjectId: ptr("specq"),
		Result: jsonBytes(doc{"observedAt": now.Add(time.Minute)})}
	observe := func(pr ghPull, want string, releases ...ghRelease) {
		t.Helper()
		g := ghRepo{closed: []ghPull{pr}, releases: releases}
		coverage := observeFleetReleaseCoverage(e.ctx, e.app, []string{"specq"}, g)
		write(func(q *Request) error {
			repo := &deliveryRepo{projects: []string{"specq"}, releaseCovered: coverage,
				ci: githubDeliveryFacts(g, now.Add(time.Minute))}
			if err := observeDeliveryProblems(q, deliveryState{repos: map[string]*deliveryRepo{d.Repo: repo}}); err != nil {
				return err
			}
			if err := observePublishingBlockers(q, &receipt); err != nil {
				return err
			}
			got, err := q.db().ProblemGet(q.ctx(), p.ID)
			if err != nil {
				return err
			}
			if got.State != want {
				t.Fatalf("release coverage %v: Problem is %s, want %s", coverage, got.State, want)
			}
			return nil
		})
	}
	observe(pr, "open")
	var data publishingBlockerData
	if err := json.Unmarshal(p.Data, &data); err != nil || data.Delivery.Job != d.Job || data.NextStep == "" ||
		!slices.Equal(data.Links, []string{"https://github.com/taskqorg/fleet/actions/runs/456/attempts/1"}) {
		t.Fatalf("missing diagnostic evidence: %s (%v)", p.Data, err)
	}
	native := ghRelease{Tag: "v1.261213.1", Target: pr.MergeSHA, Published: now.Format(time.RFC3339)}
	ui := ghRelease{Tag: "ui-1.261213.0-v1.261213.1", Target: pr.MergeSHA, Published: now.Add(-time.Second).Format(time.RFC3339)}
	unresolved := native
	unresolved.Target = "main"
	observe(pr, "open", ui, unresolved)
	wrong := pr
	wrong.Head.SHA = strings.Repeat("d", 40)
	observe(wrong, "open", native)
	observe(pr, "closed", ui, native)
}

// T-FLT-143: the normal worker route reports a single bot-owned operational
// Problem. Only a real structured decision reaches a person. An owner answer
// reaches the duty bot once, even if two surfaces submit it at the same time.
func TestPublishingBlockerAuthorityLifecycle(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const (
		project     = "ci-authority-fixture"
		botProject  = "desiign"
		memberEmail = "member@trial.test"
		starEmail   = "agents@trial.test"
		dutyEmail   = "duty@trial.test"
		bot         = "ci-duty-bot"
		task        = "ci-worker-task"
		worker      = "ci-worker-session"
		duty        = "ci-duty-session"
		run         = "ci-worker-execution"
		botRun      = "ci-duty-execution"
	)
	sha := strings.Repeat("a", 40)
	settings := doc{"id": project, "name": "CI escalations", "contextFiles": []string{"rules.md"},
		"repos":     []doc{{"id": "main", "remote": "https://github.com/example/repo", "forge": "github"}},
		"execution": doc{"forge": true}, "integration": doc{"mode": "pr", "autoMerge": true}}
	var roster contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": memberEmail, "name": "Member", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": project}}},
		{"email": dutyEmail, "name": "Scoped duty", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": project}, {"kind": "project", "id": botProject}}},
		{"email": starEmail, "name": "Full access", "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
		{"email": "architect@trial.test", "name": "All projects", "roles": []string{"architect"}, "grants": []doc{{"kind": "project", "id": "*"}}},
	}}, h, &roster)
	machine := siteAgentsTestHeaders(t, e)
	var created projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "ci-escalation", "id": project, "content": doc{
		"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture for CI escalation."}},
	}}, h, &created)

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO bot(id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, botProject, testOwnerEmail)
	exec(`INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'HAL0','Operations','coding-worker','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	exec(`INSERT INTO task(id,project_id,title,state) VALUES ($1,$2,'Escalation fixture','in_progress')`, task, project)
	exec(`INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ($1,$2,$3,'managed')`, bot, task, project)
	write(func(q *Request) error {
		profile := jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"})
		if err := sessionPut(q, &agentSession{ID: worker, ProjectID: project, TaskID: task, DirectedBy: memberEmail, AgentConfig: profile}); err != nil {
			return err
		}
		if err := sessionPut(q, &agentSession{ID: duty, ProjectID: botProject, BotID: bot, DirectedBy: testOwnerEmail, AgentConfig: profile}); err != nil {
			return err
		}
		for _, execution := range []agentExecution{
			{ID: run, SessionID: worker, ProjectID: project, TaskID: task, DirectedBy: memberEmail, State: "running", AgentConfig: profile},
			{ID: botRun, SessionID: duty, ProjectID: botProject, DirectedBy: testOwnerEmail, State: "running", AgentConfig: profile},
		} {
			if err := executionWrite(q, &execution); err != nil {
				return err
			}
		}
		return nil
	})
	exec(`UPDATE execution SET bot_id=$1 WHERE id=$2`, bot, botRun)
	exec(`INSERT INTO telegram_person(email,telegram_user_id) VALUES ($1,4100), ('member@trial.test',4101)`, testOwnerEmail)
	exec(`INSERT INTO telegram_room(id,chat_id,thread_id,kind) VALUES ('4100:0',4100,0,'private'), ('4101:0',4101,0,'private'), ('-4102:0',-4102,0,'forum')`)
	exec(`INSERT INTO telegram_work(id,room_id,session_id,created_by,title) VALUES ('ci-authority-group','-4102:0',$1,$2,'CI fixture')`, duty, testOwnerEmail)

	asAgent := func(id, operation string, body any) (any, error) {
		t.Helper()
		email := testOwnerEmail
		if id == run {
			email = memberEmail
		}
		p := e.app.peopleSnapshot().person(email)
		q := scopedRequest(e.ctx, e.app, p)
		q.agent = "execution:" + id
		return e.app.runOp(q, operation, jsonBytes(body), nil)
	}
	report := func(head string, attempt int64, op contract.PublishingBlockerOperation) contract.ProblemRow {
		t.Helper()
		b, err := asAgent(run, "publishing_report_blocker", contract.PublishingReportBlockerRequest{
			ProjectId: ptr(project), SourceExecutionId: ptr(run), Operation: op, Reason: "access_unavailable",
			Number: ptr(int64(7)), ExpectedHeadSha: &head, RunId: ptr(int64(12)), JobId: ptr(int64(21)), Attempt: &attempt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.(contract.PublishingReportBlockerReply).Problem
	}
	p := report(sha, 1, "ci_logs")
	if got := report(sha, 1, "ci_logs"); got.Id != p.Id || got.Count != 2 || deref(got.OwnerBotId) != bot {
		t.Fatalf("duplicate blocker did not stay with HAL0: %+v", got)
	}
	var evidence publishingBlockerData
	if err := json.Unmarshal(p.Data, &evidence); err != nil ||
		evidence.Delivery.Task != task || evidence.Delivery.Execution != run || evidence.Delivery.Branch != "fleet/"+worker ||
		evidence.Delivery.Repo != "example/repo" || evidence.Delivery.Job != 21 || evidence.Delivery.Attempt != 1 {
		t.Fatalf("problem missing actionable scope: %s, %v", p.Data, err)
	}
	var home contract.HomeViewReply
	e.opInto(t, "home_view", doc{}, h, &home)
	if len(home.Questions) != 0 {
		t.Fatalf("operational reports reached people: %+v", home.Questions)
	}

	decision := &contract.DeliveryAuthorityDecision{
		Authority: "project_grant", Check: "Go checks", Diagnosis: "The provider denied the log read.",
		Attempts: "Checked status and available diagnostics.", Uncertainty: "The failing step is unknown.",
		Waiting: "The worker needs evidence to diagnose the failure.",
		Choices: []contract.DeliveryAuthorityChoice{
			{Label: "Approve read scope", Consequence: "The owner can grant the project access to job metadata."},
			{Label: "Keep current scope", Consequence: "The worker continues with the available evidence."},
		},
		Recommendation: "Keep current scope",
	}
	ask := contract.ProblemEscalateRequest{Id: p.Code, Kind: "authority", Text: "May the project read Go failure evidence?", DeliveryAuthority: decision}
	expectCode := func(err error, code int, contains ...string) {
		t.Helper()
		var h *HTTPError
		if !errors.As(err, &h) || h.Code != code {
			t.Fatalf("got %v, want HTTP %d", err, code)
		}
		for _, part := range contains {
			if !strings.Contains(h.Msg, part) {
				t.Errorf("HTTP %d message %q is missing %q", code, h.Msg, part)
			}
		}
	}
	_, err := asAgent(run, "problem_escalate", ask)
	expectCode(err, 403, "ownerBotId", "problem_get")
	exec(`UPDATE problem SET owner_bot_id=NULL WHERE id=$1`, p.Id)
	_, err = asAgent(botRun, "problem_escalate", ask)
	expectCode(err, 403, "Problems duty")
	exec(`UPDATE problem SET owner_bot_id=$2 WHERE id=$1`, p.Id, bot)
	_, err = asAgent(botRun, "problem_escalate", contract.ProblemEscalateRequest{Id: p.Code, Kind: "authority", Text: "Copy the log or click rerun"})
	expectCode(err, 400)
	escalate := func(r contract.ProblemEscalateRequest) string {
		t.Helper()
		x, err := asAgent(botRun, "problem_escalate", r)
		if err != nil {
			t.Fatal(err)
		}
		return x.(contract.ProblemEscalateReply).QuestionId
	}
	unavailable := ask
	cancelOnly := *decision
	cancelOnly.Choices = []contract.DeliveryAuthorityChoice{
		{Label: rerunCIAnswer, Consequence: "Fleet starts the eligible CI run."},
		{Label: "Cancel task", Consequence: "Duty receives the cancellation decision."},
	}
	cancelOnly.Recommendation = rerunCIAnswer
	unavailable.DeliveryAuthority = &cancelOnly
	if id := escalate(unavailable); id != "" {
		t.Fatalf("unavailable rerun produced a Cancel-only card %s", id)
	}
	// An unlinked technical question can already cover the task, even while
	// Problem.questionId is empty. Its authorized answer releases the collision.
	var info db.Question
	write(func(q *Request) error {
		id, err := askQuestionAs(q, questionAsk{Kind: "operator_decision", TaskID: task, ProjectID: project,
			SessionID: ptr(worker), ExecutionID: ptr(run), AskedBy: ptr("execution:" + run),
			AddressedTo: ptr("bot:" + bot), DirectToOwner: true,
			Text: "What does the existing CI evidence establish?", Data: jsonBytes(doc{"blocker": "technical"})})
		if err != nil {
			return err
		}
		info, err = q.db().TaskQuestion(q.ctx(), id)
		return err
	})
	var before contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": p.Code}, h, &before)
	if info.Class != "information" || info.Code == nil || before.Problem.QuestionId != nil {
		t.Fatalf("expected a coded information question and an unlinked Problem, got %s/%v", info.Class, before.Problem.QuestionId)
	}
	_, err = asAgent(botRun, "problem_escalate", ask)
	expectCode(err, 409, "Information question "+*info.Code, "answer eligibility", "existing route")
	_, err = asAgent(run, "question_answer", contract.QuestionAnswerRequest{QuestionId: info.ID, Answer: "Use retained diagnostics"})
	expectCode(err, 403)
	_, err = asAgent(botRun, "question_answer", contract.QuestionAnswerRequest{QuestionId: info.ID, Answer: "The provider denied the log read"})
	if err != nil {
		t.Fatal(err)
	}
	first := escalate(ask)
	var authorityCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id=$1`, first).Scan(&authorityCode); err != nil {
		t.Fatal(err)
	}
	reusedReply, err := asAgent(botRun, "problem_escalate", ask)
	if err != nil {
		t.Fatalf("repeat escalation on same problem failed: %v", err)
	}
	if r := reusedReply.(contract.ProblemEscalateReply); r.QuestionId != first || r.Reused == nil || !*r.Reused {
		t.Fatalf("repeat escalation on same problem: got %+v, want reused %s", r, first)
	}
	// Evidence-only update (diagnosis/attempts/uncertainty) must refresh in place without 409.
	evidenceRefresh := ask
	evidenceAuth := *ask.DeliveryAuthority
	evidenceAuth.Diagnosis = "Updated diagnosis: provider still denies log read on second check."
	evidenceAuth.Attempts = "Rechecked status and diagnostics."
	evidenceAuth.Uncertainty = "Still unable to see failing step."
	evidenceRefresh.DeliveryAuthority = &evidenceAuth
	refreshedReply, err := asAgent(botRun, "problem_escalate", evidenceRefresh)
	if err != nil {
		t.Fatalf("evidence-only update on same problem failed: %v", err)
	}
	if r := refreshedReply.(contract.ProblemEscalateReply); r.QuestionId != first || r.Reused == nil || !*r.Reused {
		t.Fatalf("evidence-only update on same problem: got %+v, want reused %s", r, first)
	}
	// Changing consent-bearing terms (choice consequence) must still return 409.
	changedTerms := ask
	changedAuth := *ask.DeliveryAuthority
	changedAuth.Choices = append([]contract.DeliveryAuthorityChoice(nil), ask.DeliveryAuthority.Choices...)
	changedAuth.Choices[0].Consequence = "Different consequence text for the same label."
	changedTerms.DeliveryAuthority = &changedAuth
	_, err = asAgent(botRun, "problem_escalate", changedTerms)
	expectCode(err, 409, "different terms", authorityCode, "preserve its answer route and choices")
	other := report(sha, 1, "status")
	otherAsk := ask
	otherAsk.Id = other.Code
	_, err = asAgent(botRun, "problem_escalate", otherAsk)
	expectCode(err, 409, "already has an open authority decision", authorityCode)

	// Delivery deduplication reads unscoped. A scoped caller must get the
	// same refusal without learning the code of a question outside its grant.
	exec(`UPDATE question SET project_id='hello-world' WHERE id=$1`, first)
	scopedDuty := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(dutyEmail))
	scopedDuty.agent = "execution:" + botRun
	_, err = e.app.runOp(scopedDuty, "problem_escalate", jsonBytes(otherAsk), nil)
	expectCode(err, 409, "already has an open authority decision", "visible questions")
	if err != nil && (strings.Contains(err.Error(), authorityCode) || strings.Contains(err.Error(), first)) {
		t.Fatalf("refusal exposed a question outside the caller's grant: %v", err)
	}
	exec(`UPDATE question SET project_id=$2 WHERE id=$1`, first, project)

	var detail contract.TaskDetail
	var view contract.SessionViewReply
	e.opInto(t, "task_get", doc{"taskId": task}, h, &detail)
	e.opInto(t, "session_view", doc{"sessionId": duty}, h, &view)
	e.opInto(t, "home_view", doc{}, h, &home)
	choices := []string{"Keep current scope", "Approve read scope"}
	if len(detail.Questions) != 2 || len(view.Questions) != 1 || len(home.Questions) != 1 {
		t.Fatalf("decision unavailable in a web surface: task %d, conversation %d, home %d", len(detail.Questions), len(view.Questions), len(home.Questions))
	}
	authorityIndex := slices.IndexFunc(detail.Questions, func(row contract.QuestionRow) bool { return row.Id == first })
	if authorityIndex < 0 {
		t.Fatal("task history is missing the new authority decision")
	}
	card := detail.Questions[authorityIndex]
	if card.Id != first || view.Questions[0].Id != first || home.Questions[0].Id != first ||
		card.Text != view.Questions[0].Text || card.Text != home.Questions[0].Text ||
		!slices.Equal(view.Questions[0].Options, choices) || !slices.Equal(tgChoices(card.Options), choices) || !slices.Equal(tgChoices(home.Questions[0].Options), choices) ||
		!strings.Contains(card.Text, p.Code) || !strings.Contains(card.Text, "HAL0") ||
		!strings.Contains(card.Text, "Recommended: Keep current scope") || strings.Contains(card.Text, sha) {
		t.Fatalf("inconsistent decision presentation: %+v", card)
	}
	// Simulate an initially recommended rerun whose run readiness has since
	// expired. The stored card retains the original terms for audit and replay.
	var stored db.Question
	const consequence = "Fleet dispatches the original failed CI attempt."
	write(func(q *Request) error {
		var err error
		stored, err = q.db().TaskQuestion(q.ctx(), first)
		if err != nil {
			return err
		}
		data, err := recordMap(stored.Data)
		if err != nil {
			return err
		}
		typed, _ := deliveryAuthorityOf(stored.Data)
		typed.Decision.Choices = append(typed.Decision.Choices, contract.DeliveryAuthorityChoice{Label: rerunCIAnswer, Consequence: consequence})
		typed.Decision.Recommendation = rerunCIAnswer
		data["deliveryAuthority"] = jsonBytes(typed.Decision)
		return q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
			ID: first, Data: jsonBytes(data),
			Options: jsonBytes(deliveryAuthorityOptions{Choices: append([]string{rerunCIAnswer}, choices...), DeliveryAuthority: true}),
			Text:    strings.Replace(stored.Text, "Recommended: Keep current scope", rerunCIAnswer+" — "+consequence+"\nRecommended: "+rerunCIAnswer, 1),
		})
	})
	e.opInto(t, "task_get", doc{"taskId": task}, h, &detail)
	e.opInto(t, "session_view", doc{"sessionId": duty}, h, &view)
	e.opInto(t, "home_view", doc{}, h, &home)
	for _, web := range []struct {
		text    string
		options []string
	}{
		{detail.Questions[authorityIndex].Text, tgChoices(detail.Questions[authorityIndex].Options)},
		{view.Questions[0].Text, view.Questions[0].Options},
		{home.Questions[0].Text, tgChoices(home.Questions[0].Options)},
	} {
		if !slices.Equal(web.options, choices) || strings.Contains(web.text, rerunCIAnswer) ||
			strings.Contains(web.text, consequence) || !strings.Contains(web.text, "Keep current scope — ") {
			t.Fatalf("stale CI choice leaked into a web card: %v, %q", web.options, web.text)
		}
	}
	write(func(q *Request) error {
		return q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
			ID: first, Text: stored.Text, Options: stored.Options, Data: stored.Data,
		})
	})

	write(func(q *Request) error {
		ordinary, err := q.db().TelegramQuestionsToPush(q.ctx())
		if err != nil {
			return err
		}
		owner, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
		if err != nil {
			return err
		}
		private, err := q.db().TelegramNeedsAll(q.ctx(), false)
		if err != nil {
			return err
		}
		if len(ordinary) != 0 || len(owner) != 1 || owner[0].ID != first ||
			owner[0].Text != card.Text || len(private) != 0 {
			t.Fatalf("decision went to an unauthorized Telegram surface: %+v / %+v / %+v", ordinary, owner, private)
		}
		if err := telegramPrivateDecisions(q, time.Now()); err != nil {
			return err
		}
		pushed, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+first)
		if err != nil {
			return err
		}
		if pushed.ChatID != 4100 || !strings.Contains(pushed.Text, "Recommended: Keep current scope") {
			t.Fatalf("authority card was not queued for the owner's chat: %+v", pushed)
		}
		return nil
	})
	exec(`UPDATE telegram_outbox SET state='sent', telegram_message_id=1 WHERE id=$1`, "qp:"+first)
	for _, email := range []string{memberEmail, starEmail, "architect@trial.test"} {
		request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(email))
		if err := e.app.store.Read(e.ctx, request, func(q *Request) error {
			rows, err := questionRows(q, db.TaskQuestionsParams{ID: &first}, nil, nil, true)
			if err == nil && len(rows) != 1 {
				t.Fatalf("project actor %s cannot read the delivery question", email)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = asAgent(botRun, "questions_answer", contract.QuestionsAnswerRequest{QuestionId: first, Answer: choices[0]})
	expectCode(err, 403)

	// A historical success from a delayed outbox cannot clear a newer report.
	for _, tc := range []struct {
		at   time.Time
		want string
	}{{time.Now().Add(-time.Hour), "open"}, {time.Now(), "closed"}} {
		write(func(q *Request) error {
			b := contract.PublishingHostRecord{Provider: "github", Host: "github.com", Repo: "example/repo",
				Branch: "fleet/" + worker, Number: 7, HeadSha: sha, State: "open", ProjectId: ptr(project), Action: ptr("status"),
				Result: jsonBytes(doc{"observedAt": tc.at})}
			if err := observePublishingBlockers(q, &b); err != nil {
				return err
			}
			got, err := q.db().ProblemGet(q.ctx(), other.Id)
			if err == nil && got.State != tc.want {
				t.Fatalf("success receipt from %v changed problem to %q, want %q", tc.at, got.State, tc.want)
			}
			return err
		})
	}

	observe := func(head string, attempt int64) {
		t.Helper()
		facts := githubDeliveryFacts(ghRepo{
			open: []ghPull{{Number: 7, Head: ghPullHead{Ref: "fleet/" + worker, SHA: head}}},
			finished: []ghRun{{ID: 12, Event: "pull_request", Branch: "fleet/" + worker,
				HeadSHA: head, Attempt: attempt, Status: "completed", Conclusion: "failure"}},
		}, time.Now())
		s := deliveryState{repos: map[string]*deliveryRepo{"example/repo": {projects: []string{project}, ci: facts}}}
		write(func(q *Request) error {
			if err := observeDeliveryProblems(q, s); err != nil {
				return err
			}
			return deliverySave(q, s)
		})
	}
	observe(sha, 2)
	write(func(q *Request) error {
		qu, err := q.db().TaskQuestion(q.ctx(), first)
		if err != nil {
			return err
		}
		edits, err := q.db().TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		if qu.State != db.QuestionStateWithdrawn || len(edits) != 1 ||
			edits[0].ID != first || edits[0].State != "withdrawn" || edits[0].EditID != "qlog:"+first {
			t.Fatalf("stale card was not withdrawn in Telegram and web: %s / %+v", qu.State, edits)
		}
		return nil
	})
	e.opInto(t, "home_view", doc{}, h, &home)
	if len(home.Questions) != 0 {
		t.Fatalf("withdrawn decision stayed in Needs you: %+v", home.Questions)
	}

	answer := func(id string, value string) int {
		status, _ := e.callJSON(t, "POST", "/api/ops/question_answer", contract.QuestionAnswerRequest{QuestionId: id, Answer: value}, machine)
		return status
	}
	if code := answer(first, choices[0]); code != 409 {
		t.Fatalf("stale run accepted an answer: %d", code)
	}
	p = report(sha, 2, "ci_logs")
	ask.Id = p.Code
	second := escalate(ask)
	nextSHA := strings.Repeat("b", 40)
	observe(nextSHA, 1)
	if code := answer(second, choices[0]); code != 409 {
		t.Fatalf("stale head accepted an answer: %d", code)
	}
	p = report(nextSHA, 1, "ci_logs")
	ask.Id = p.Code
	third := escalate(ask)
	// T-FLT-771 (owner decision, 2026-12-09): an answer remains accepted and visible while the bot is paused.
	exec(`UPDATE bot SET paused=true WHERE id=$1`, bot)

	var wg sync.WaitGroup
	results := [2]int{}
	for i := range results {
		wg.Go(func() { results[i] = answer(third, choices[0]) })
	}
	wg.Wait()
	if results != [2]int{200, 200} || answer(third, choices[1]) != 409 {
		t.Fatalf("answer retry semantics failed: %+v", results)
	}
	write(func(q *Request) error {
		queued, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: ptr(duty)})
		if err != nil {
			return err
		}
		if len(queued) != 1 || queued[0].RequestID != "reply:"+third || !strings.Contains(queued[0].Text, nextSHA) {
			t.Fatalf("expected one scoped continuation, got %+v", queued)
		}
		if queued[0].State != "queued" || queued[0].Error != errBotAutomationsPaused.Error() {
			t.Fatalf("the authorized answer did not wait for the paused bot: %+v", queued[0])
		}
		sent, err := messagesBySession(q, duty, ptr("reply:"+third))
		if err != nil || len(sent) != 0 {
			t.Fatalf("the paused bot received a turn: %+v, %v", sent, err)
		}
		p, err := q.db().ProblemGet(q.ctx(), p.Id)
		if err != nil {
			return err
		}
		if p.Phase != "working" || p.QuestionID != nil || p.WokenAt == nil || p.PhaseAt.After(*p.WokenAt) {
			t.Fatalf("problem change can wake the bot again: %+v", p)
		}
		return nil
	})
	exec(`UPDATE bot SET paused=false WHERE id=$1`, bot)
	var answeredCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM question WHERE id=$1`, third).Scan(&answeredCode); err != nil {
		t.Fatal(err)
	}
	answeredConflict := ask
	answeredConflict.Id = report(nextSHA, 1, "status").Code
	answeredConflict.Text = "For " + answeredCode + ", reconsider the delivery approval."
	_, err = asAgent(botRun, "problem_escalate", answeredConflict)
	expectCode(err, 409, "Read the recorded answer in "+answeredCode, "verify its scope")

	t.Run("ForgeMergePermission", func(t *testing.T) {
		const host = "merge-fixture-host"
		started := time.Now()
		for _, ref := range []contract.RepoRef{
			{Provider: "github", Host: "github.com", Slug: "example/repo"},
			{Provider: "gitlab", Host: "gitlab.example.test", Slug: "example/repo"},
		} {
			reports := make([]contract.PublishingHostRecord, 3)
			for i := range reports {
				sid, source, job, cmd := newID(), newID(), newID(), newID()
				kind := string(contract.CommandKindPublishing)
				var workspace string
				if i == 2 && ref.Provider == "github" {
					kind, workspace, job = string(contract.CommandKindStart), newID(), source
				}
				branch, base, head := "fleet/"+contract.WorkspaceSession(sid, workspace), "main", strings.Repeat(string(rune('b'+i)), 40)
				number := int64(20 + i)
				action, request := "request_merge", "fixture-"+cmd
				write(func(q *Request) error {
					if err := sessionPut(q, &agentSession{ID: sid, ProjectID: project, TaskID: task, DirectedBy: memberEmail}); err != nil {
						return err
					}
					if err := executionWrite(q, &agentExecution{ID: source, SessionID: sid, ProjectID: project, TaskID: task, State: "running", HostID: ptr(host)}); err != nil {
						return err
					}
					if kind == string(contract.CommandKindStart) {
						return commandPut(q, &agentCommand{ID: cmd, ExecutionID: source, SessionID: sid, ProjectID: project, HostID: host,
							Kind: kind, Status: "started", Payload: jsonBytes(contract.StartPayload{WorkspaceKey: &workspace})})
					}
					if err := executionWrite(q, &agentExecution{ID: job, ProjectID: project, HostID: ptr(host), State: "preparing", Actor: "program-worker"}); err != nil {
						return err
					}
					payload := contract.PublishingCommandPayload{ProjectId: project, Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
						Action: action, RequestId: request, Number: &number, Branch: &branch, BaseBranch: base, ExpectedHeadSha: &head, SourceExecutionId: &source}
					if i == 1 {
						payload.Branch = nil // number-only merge request
					}
					return commandPut(q, &agentCommand{ID: cmd, ExecutionID: job, ProjectID: project, HostID: host,
						Kind: "publishing", Status: "started", Payload: jsonBytes(payload)})
				})
				msg := contract.MergePermissionError(401+2*i, base, contract.ForgeMergePermission{
					Actor: "invented-bot", Rule: "Maintainer", CanMerge: new(false),
				}).Error()
				reports[i] = contract.PublishingHostRecord{HostId: host, Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
					ProjectId: ptr(project), Action: &action, RequestId: &request, CommandId: &cmd, ExecutionId: &job, SourceExecutionId: &source,
					Branch: branch, BaseBranch: &base, HeadSha: head, Number: number, Error: &msg, State: "FAILED"}
			}
			req := &Request{app: e.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
			unauthorized := reports[0]
			unauthorized.HeadSha = strings.Repeat("f", 40)
			if _, err := publishingRecordRoute(req, &unauthorized); err == nil {
				t.Fatal("accepted a refusal without a bound admission")
			}
			for _, report := range reports {
				probe := report
				probe.Action, probe.Error = ptr(contract.ForgeMergeScopeCheck), nil
				ack, err := publishingRecordRoute(req, &probe)
				if err != nil || !isTrue(ack.MergeScopeChecked) || ack.ProblemCode != nil {
					t.Fatalf("valid merge was not admitted: %+v, %v", ack, err)
				}
			}
			var codes [2]string
			var failures [2]error
			for i := range reports[:2] {
				wg.Go(func() {
					req := &Request{app: e.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
					reply, err := publishingRecordRoute(req, &reports[i])
					codes[i], failures[i] = deref(reply.ProblemCode), err
				})
			}
			wg.Wait()
			if failures[0] != nil || failures[1] != nil || codes[0] == "" || codes[0] != codes[1] {
				t.Fatalf("%s reports did not coalesce: %v, %v", ref.Provider, codes, failures)
			}
			replay, err := publishingRecordRoute(req, &reports[0])
			if err != nil || deref(replay.ProblemCode) != codes[0] {
				t.Fatalf("refusal replay did not read back the original Problem: %+v, %v", replay, err)
			}
			wrongBase := reports[0]
			wrongBase.BaseBranch = ptr("unrelated")
			if _, err := publishingRecordRoute(req, &wrongBase); err == nil {
				t.Fatal("merge receipt accepted for an unauthorized base")
			}
			preflight := reports[1]
			preflight.Action, preflight.Error = ptr(contract.ForgeMergeScopeCheck), nil
			held, err := publishingRecordRoute(req, &preflight)
			if err != nil || !isTrue(held.MergeScopeChecked) || deref(held.ProblemCode) != codes[0] {
				t.Fatalf("a running worker missed the merge hold: %+v, %v", held, err)
			}
			write(func(q *Request) error {
				p, err := problemFind(q, codes[0], "")
				if err != nil {
					return err
				}
				worker, err := getExecution(q, deref(reports[1].SourceExecutionId))
				if err != nil {
					return err
				}
				if blocker, err := executionMergePermissionBlock(q, &worker); err != nil || blocker != codes[0] {
					t.Fatalf("durable retry hold missing: %q, %v", blocker, err)
				}
				if err := requireMergePermissionRepair(q, p); err == nil {
					t.Fatal("permission hold could close before verified repair")
				}
				if p.Count != 2 || deref(p.OwnerBotID) != bot || p.SeenAt.Sub(started) > 5*time.Minute {
					t.Fatalf("unexpected Problem aggregation or duty owner: %+v", p)
				}
				var evidence publishingBlockerData
				if err := json.Unmarshal(p.Data, &evidence); err != nil {
					return err
				}
				if !strings.Contains(evidence.Delivery.Observation, "invented-bot") || evidence.Delivery.Base != "main" {
					t.Fatalf("lost refusal evidence: %+v", evidence)
				}
				targets, err := projectMergePermissionProblems(q, project)
				if err != nil {
					return err
				}
				settings := runSettings{Repos: []projectRepo{{Remote: "https://" + ref.Host + "/" + ref.Slug, Forge: ref.Provider}}}
				if got := mergePermissionBlock(targets, project, settings, host); got != codes[0] {
					t.Fatalf("publishing dispatch would repeat the refused target: %q", got)
				}
				if got := mergePermissionBlock(targets, "another-project", settings, host); got != "" {
					t.Fatalf("blocked an unrelated project's dispatch: %q", got)
				}
				return nil
			})
			ask.Id, ask.Text = codes[0], "May the publishing actor receive merge access?"
			var unrelated string
			if ref.Provider == "github" {
				write(func(q *Request) error {
					var err error
					unrelated, err = askQuestionAs(q, questionAsk{
						Kind: "operator_decision", Text: "Choose an unrelated task option",
						ProjectID: project, TaskID: task, DirectToOwner: true,
					})
					return err
				})
			}
			question := escalate(ask)
			if question == unrelated {
				t.Fatal("merge permission reused an unrelated task question")
			}
			dupReply, err := asAgent(botRun, "problem_escalate", ask)
			if err != nil {
				t.Fatalf("repeat merge permission escalation on same problem failed: %v", err)
			}
			if r := dupReply.(contract.ProblemEscalateReply); r.QuestionId != question || r.Reused == nil || !*r.Reused {
				t.Fatalf("repeat merge permission escalation: got %+v, want reused %s", r, question)
			}
			write(func(q *Request) error {
				cards, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
				if err == nil && !slices.ContainsFunc(cards, func(card db.TelegramPrivateDecisionsRow) bool {
					return card.ID == question && strings.Contains(card.Text, "→ Fleet owner")
				}) {
					t.Fatalf("question %s did not reach the owner-only channel", question)
				}
				return err
			})
			if ref.Provider == "github" {
				assertStaleCIDoesNotResolve := func(q *Request, p db.Problem) error {
					var data publishingBlockerData
					if err := json.Unmarshal(p.Data, &data); err != nil {
						return err
					}
					d := data.Delivery
					row := db.PublishingCiRecovery{ProjectID: project, Repo: ref.Slug, Number: d.Number, HeadSha: d.Head}
					target := ciRecoveryPayload{Target: contract.PublishingCommandPayload{Host: ref.Host, Branch: &d.Branch}}
					if err := observeCIRecoveryBlockers(q, row, target, contract.PublishingCIObservation{Reason: "stale_head"}); err != nil {
						return err
					}
					updated, err := q.db().ProblemGet(q.ctx(), p.ID)
					if err == nil && updated.State != "open" {
						t.Fatalf("stale CI resolved the permission Problem: %s", updated.State)
					}
					return err
				}
				// A check requested after the refusal is the close prerequisite.
				readiness := contract.Readiness{HostId: host, Ok: true, Checks: []contract.ReadinessCheck{{
					Check: "forge-merge", Target: contract.ForgeMergeTarget("https://github.com/example/repo", "main"), Status: contract.CheckStatusOk,
				}}}
				observe := func(requestedAt time.Time) {
					job, cmd := newID(), newID()
					write(func(q *Request) error {
						if err := executionWrite(q, &agentExecution{ID: job, ProjectID: project, HostID: ptr(host), State: "succeeded",
							Actor: "program-worker", CreatedAt: requestedAt.UnixMilli()}); err != nil {
							return err
						}
						return commandPut(q, &agentCommand{ID: cmd, ExecutionID: job, ProjectID: project, HostID: host,
							Kind: "readiness", Status: "completed", Payload: jsonBytes(doc{})})
					})
					exec(`INSERT INTO event(id, execution_id, project_id, type, event_seq, payload)
						VALUES ($1,$2,$3,'readiness',0,$4)`, cmd+"-0", job, project, jsonBytes(doc{"data": readiness}))
				}
				observe(started.Add(-time.Second))
				var seenAt time.Time
				write(func(q *Request) error {
					p, err := problemFind(q, codes[0], "")
					if err != nil {
						return err
					}
					seenAt = p.SeenAt
					if err := requireMergePermissionRepair(q, p); err == nil {
						t.Fatal("a delayed readiness check requested before the refusal cleared it")
					}
					return assertStaleCIDoesNotResolve(q, p)
				})
				observe(seenAt.Add(time.Millisecond))
				write(func(q *Request) error {
					p, err := problemFind(q, codes[0], "")
					if err != nil {
						return err
					}
					if err := assertStaleCIDoesNotResolve(q, p); err != nil {
						return err
					}
					return closeDeliveryBlocker(q, p, "cleared", "Verified permission restored")
				})
				late, err := publishingRecordRoute(req, &reports[2])
				if err != nil || late.ProblemCode != nil {
					t.Fatalf("a refusal admitted before repair reopened the permission hold: %+v, %v", late, err)
				}
			}
		}
	})

}

// T-FLT-143: a replaced head pipeline withdraws its decision. A different
// pipeline ref or an incomplete listing cannot masquerade as a replacement.
func TestGitLabDeliveryAuthorityEvidence(t *testing.T) {
	d := deliveryBlocker{Provider: "gitlab", Host: "gitlab.example.test", Repo: "group/repo", Branch: "fleet/session",
		Number: 15, Head: strings.Repeat("b", 40), Run: 75, Operation: "ci_logs"}
	mr := glMR{IID: d.Number, SourceBranch: d.Branch, SHA: d.Head, HeadPipeline: &glMRPipeline{ID: d.Run, SHA: d.Head, Status: "failed"}}
	old := glPipeline{ID: d.Run, Ref: d.Branch, SHA: d.Head, Status: "failed"}
	replaced := mr
	replaced.HeadPipeline = &glMRPipeline{ID: d.Run + 1, SHA: d.Head, Status: "pending"}
	synthetic := glPipeline{ID: d.Run + 2, Ref: d.Branch, SHA: d.Head, Status: "pending"}
	for _, tc := range []struct {
		name  string
		repo  glRepo
		stale bool
	}{
		{"same scope", glRepo{open: []glMR{mr}, failed: []glPipeline{old}}, false},
		{"replaced pipeline", glRepo{open: []glMR{replaced}}, true},
		{"unassociated pipeline on the same branch", glRepo{open: []glMR{mr}, pending: []glPipeline{synthetic}}, false},
		{"closed in complete list", glRepo{open: []glMR{}}, true},
		{"incomplete list", glRepo{open: make([]glMR, 30)}, false},
		{"unknown reads", glRepo{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gitLabDeliveryFacts(tc.repo, time.Now()).conflicts(d, true); got != tc.stale {
				t.Fatalf("stale = %v, want %v", got, tc.stale)
			}
		})
	}
}
