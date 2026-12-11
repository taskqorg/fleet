package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestDailySummaryFormatting(t *testing.T) {
	clear := contract.DailySummaryViewReply{
		OwnerActions:  []contract.DailySummaryOwnerAction{},
		Degraded:      []contract.DailySummaryDegraded{},
		Delivered:     contract.DailySummaryDelivered{Count: 0, Rows: []contract.DailySummaryDelivery{}},
		LostOrStopped: []contract.DailySummaryStopped{},
	}
	bounds := dailySummaryBounds{
		WindowStart: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC),
		WindowEnd:   time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC),
		Loc:         time.UTC,
	}
	gotClear := formatDailySummaryTelegram(clear, "2026-12-09", bounds)
	if gotClear.htmlText != "Nothing needs you." || gotClear.payload.Document {
		t.Fatalf("clear summary = %q (doc=%v), want single line", gotClear.htmlText, gotClear.payload.Document)
	}

	noActions := clear
	noActions.Degraded = []contract.DailySummaryDegraded{
		{Work: "windows takes no Cyprus BZ work", Since: "6 Dec"},
		{Work: "pds18 is offline", Since: "Start time unknown"},
	}
	noActions.Delivered = contract.DailySummaryDelivered{
		Count: 2,
		Rows: []contract.DailySummaryDelivery{
			{Title: "Restore customer export", Unproven: ptr(true)},
			{Title: "Install reconciliation"},
		},
	}
	noActions.LostOrStopped = []contract.DailySummaryStopped{
		{Title: "Rebuild dashboard", Reason: "Lost"},
		{Title: "Migrate alerts", Reason: "Paused"},
		{Title: "Publish report", Reason: "Waiting for stopped Report Bot"},
	}
	gotNoActions := formatDailySummaryTelegram(noActions, "2026-12-09", bounds)
	for _, want := range []string{
		"<b>Daily summary</b>",
		"Nothing needs you.",
		"windows takes no Cyprus BZ work since 6 Dec",
		"pds18 is offline · Start time unknown",
		"<b>Delivered since the last summary · 2</b>",
		"Restore customer export · Live check unproven",
		"Rebuild dashboard · Lost",
		"Publish report · Waiting for stopped Report Bot",
	} {
		if !strings.Contains(gotNoActions.htmlText, want) {
			t.Fatalf("no-owner-actions missing %q in:\n%s", want, gotNoActions.htmlText)
		}
	}

	// Overflow > 4096 chars produces a single document message with a valid <=1024 UTF-16 caption.
	dense := noActions
	dense.OwnerActions = []contract.DailySummaryOwnerAction{
		{Text: "Install the GitLab key gradus-gitlab on windows", Href: "/questions/Q-TST-1"},
		{Text: "Finish the Claude sign-in on windows", Href: "/questions/Q-TST-2"},
	}
	dense.MoreActions = &contract.DailySummaryMoreActions{Count: 4, Href: dailySummaryOverflow}
	for i := 0; i < 120; i++ {
		dense.LostOrStopped = append(dense.LostOrStopped, contract.DailySummaryStopped{
			Title:  "Long stopped task name that forces the daily summary to overflow Telegram text limit",
			Reason: "Lost",
		})
	}
	gotDense := formatDailySummaryTelegram(dense, "2026-12-09", bounds)
	if !gotDense.payload.Document {
		t.Fatalf("expected document overflow for dense summary (html len=%d)", len(gotDense.htmlText))
	}
	if gotDense.payload.FileName != "daily-summary-2026-12-09.txt" {
		t.Fatalf("fileName = %q", gotDense.payload.FileName)
	}
	if !strings.Contains(gotDense.payload.FullBody, "Install the GitLab key gradus-gitlab on windows") ||
		!strings.Contains(gotDense.payload.FullBody, "Long stopped task name") {
		t.Fatalf("full document body missing expected entries")
	}
	if n := contract.TelegramCaptionLength(gotDense.htmlText, "HTML"); n > contract.TelegramCaptionLimit {
		t.Fatalf("document caption length %d exceeds %d", n, contract.TelegramCaptionLimit)
	}
	if !strings.Contains(gotDense.htmlText, "Install the GitLab key gradus-gitlab on windows") {
		t.Fatalf("document caption missing owner action: %s", gotDense.htmlText)
	}
}

func TestDailySummaryViewAndTelegramParity(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// Non-owner is refused 403.
	memberHeaders := e.ownerHeaders()
	memberHeaders["X-Fleet-Person"] = "member@example.com"
	status, _ := e.callJSON(t, "POST", "/api/ops/daily_summary_view", doc{}, memberHeaders)
	if status != 403 {
		t.Fatalf("non-owner status = %d, want 403", status)
	}

	// Seed 4 open owner-only questions (plus 1 duplicate and 1 failure triage that must be excluded).
	baseAsk := now.Add(-6 * time.Hour)
	for i, text := range []string{
		"Install the GitLab key gradus-gitlab on windows",
		"Install the GitLab key gradus-gitlab on windows", // duplicate collapsed
		"Finish the Claude sign-in on windows",
		"Approve the archive connection",
		"Renew the publisher account",
	} {
		lifecycleSQL(t, e, `INSERT INTO question (id,code,kind,project_id,text,asked_by,asked_at,state,data,addressed_to)
			VALUES ($1,$2,'operator_decision','fleet',$3,'bot:hal0',$4,'open','{"escalation":"only-you"}',$5)`,
			newID(), "Q-FLT-"+string(rune('1'+i)), text, baseAsk.Add(time.Duration(i)*time.Minute), testOwnerEmail)
	}
	lifecycleSQL(t, e, `INSERT INTO question (id,code,kind,project_id,text,asked_by,asked_at,state,data,addressed_to)
		VALUES ($1,'Q-FLT-9','operator_decision','fleet','Triaged failure','system',$2,'open','{"taskFailureTriage":{"taskId":"x"}}',$3)`,
		newID(), baseAsk, testOwnerEmail)

	// Seed a degraded host problem.
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at,severity)
		VALUES ($1,'problem:host:windows:disk','host','disk','fleet','windows takes no Cyprus BZ work','{}','open','new','','',1,0,0,0,$2,$2,$2,'critical')`,
		newID(), time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC))

	// Seed 2 delivered tasks within the window (one unproven via delivery-verification-gap, with larger recorded active_ms).
	deliveredBig := newID()
	deliveredSmall := newID()
	execBig := newID()
	execSmall := newID()
	lifecycleSQL(t, e, `INSERT INTO task (id,code,project_id,title,state,priority,completion_requirements,accepted_at,state_at,created_at,updated_at)
		VALUES ($1,'T-FLT-101','fleet','Restore customer export','completed','normal','{}',$2,$2,$2,$2),
		       ($3,'T-FLT-102','fleet','Fix invoice totals','completed','normal','{}',$4,$4,$4,$4)`,
		deliveredBig, now.Add(-2*time.Hour), deliveredSmall, now.Add(-1*time.Hour))
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,project_id,task_id,started_at,ended_at)
		VALUES ($1,'agent_run','succeeded','fleet',$2,$3,$4),
		       ($5,'agent_run','succeeded','fleet',$6,$7,$8)`,
		execBig, deliveredBig, now.Add(-4*time.Hour), now.Add(-2*time.Hour),
		execSmall, deliveredSmall, now.Add(-90*time.Minute), now.Add(-60*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO execution_totals (execution_id,project_id,active_ms,active_ms_basis,computed_at)
		VALUES ($1,'fleet',7200000,'measured',$2)`, execBig, now)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at,severity)
		VALUES ($1,$2,'delivery-verification-gap','delivery-verification-gap','fleet','gap',$3,'open','new','','',1,0,0,0,$4,$4,$4,'normal')`,
		newID(), "delivery-verification-gap:"+deliveredBig, jsonBytes(doc{"taskId": deliveredBig}), now.Add(-90*time.Minute))

	// Seed lost, paused, and waiting-on-stopped-bot tasks.
	lostTask := newID()
	pausedTask := newID()
	waitingTask := newID()
	botID := newID()
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision,memory_revision,paused)
		VALUES ($1,'fleet',$2,1,0,false)`, botID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,created_at,duty)
		VALUES ($1,1,'Report Bot','Reports','pm','','','','UTC',false,$2,'{}')`, botID, now)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := showDeleted(q); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE bot SET tombstoned_at=$2 WHERE id=$1`, botID, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO task (id,code,project_id,title,state,priority,completion_requirements,state_at,created_at,updated_at)
		VALUES ($1,'T-FLT-201','fleet','Rebuild dashboard','failed','normal','{}',$2,$2,$2),
		       ($3,'T-FLT-202','fleet','Migrate alerts','paused','normal','{}',$2,$2,$2),
		       ($4,'T-FLT-203','fleet','Publish report','waiting','normal','{}',$2,$2,$2)`,
		lostTask, now.Add(-3*time.Hour), pausedTask, waitingTask)
	lifecycleSQL(t, e, `INSERT INTO question (id,code,kind,project_id,task_id,text,asked_by,asked_at,state,data,addressed_to)
		VALUES ($1,'Q-FLT-88','agent_question','fleet',$2,'Waiting on bot','worker',$3,'open','{}',$4)`,
		newID(), waitingTask, now.Add(-3*time.Hour), "bot:"+botID)

	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, actor, project_id, payload)
		VALUES ($1, 'task:' || $2, 'pause', 'Operator', 'fleet', '{"reason":"Release window deferred"}')`,
		newID(), pausedTask)
	triagedTask := newID()
	lifecycleSQL(t, e, `INSERT INTO task (id, code, project_id, title, state)
		VALUES ($1, 'T-FLT-204', 'fleet', 'Triaged work', 'failed')`, triagedTask)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, text, asked_by, state, data)
		VALUES ($1, 'operator_decision', 'fleet', $2, 'Triage recorded', 'system', 'open', '{"taskFailureTriage":{}}')`,
		newID(), triagedTask)

	// Link owner's private Telegram chat so scheduler can queue the daily summary.
	const ownerChat = int64(777001)
	lifecycleSQL(t, e, `INSERT INTO telegram_person (email,telegram_user_id,username,language,linked_at) VALUES ($1,$2,'owner','en',$3)`,
		testOwnerEmail, ownerChat, now.Add(-24*time.Hour))
	lifecycleSQL(t, e, `INSERT INTO telegram_room (id,chat_id,thread_id,kind,title,project_hint,created_at,seen_at,chat_title)
		VALUES ($1,$2,0,'private','Owner','',$3,$3,'Owner')`,
		telegramRoomID(ownerChat, 0), ownerChat, now.Add(-24*time.Hour))

	// Run scheduler once at 10:00 UTC -> queues daily-summary:2026-12-09.
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, now)
	}); err != nil {
		t.Fatalf("telegramDailySummary: %v", err)
	}
	// Running again on the same day is a no-op (deduped by slot).
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, now.Add(time.Minute))
	}); err != nil {
		t.Fatalf("telegramDailySummary repeat: %v", err)
	}

	// Mark the queued summary as acknowledged so Home reads the exact same delivery window.
	var outText string
	var outPayload []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `UPDATE telegram_outbox SET state='sent',sent_at=$1,telegram_message_id=42 WHERE id='daily-summary:2026-12-09' RETURNING text, payload`, now).Scan(&outText, &outPayload); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	var payload dailySummaryOutboxPayload
	if err := json.Unmarshal(outPayload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Slot != "2026-12-09" || payload.AsOf != now.UnixMilli() {
		t.Fatalf("unexpected outbox payload: %+v", payload)
	}

	// Read Home view (`daily_summary_view`) and compare with the sent Telegram summary.
	var home contract.DailySummaryViewReply
	e.opInto(t, "daily_summary_view", doc{}, e.ownerHeaders(), &home)
	if len(home.OwnerActions) != 3 || home.MoreActions == nil || home.MoreActions.Count != 1 || home.MoreActions.Href != dailySummaryOverflow {
		t.Fatalf("unexpected ownerActions=%+v more=%+v", home.OwnerActions, home.MoreActions)
	}
	if home.OwnerActions[0].Text != "Install the GitLab key gradus-gitlab on windows" {
		t.Fatalf("first action = %q", home.OwnerActions[0].Text)
	}
	if len(home.Degraded) == 0 || home.Degraded[0].Work != "windows takes no Cyprus BZ work" || home.Degraded[0].Since != "6 Dec" {
		t.Fatalf("unexpected degraded = %+v", home.Degraded)
	}
	if home.Delivered.Count != 2 || len(home.Delivered.Rows) != 2 {
		t.Fatalf("unexpected delivered = %+v", home.Delivered)
	}
	if home.Delivered.Rows[0].Title != "Restore customer export" || home.Delivered.Rows[0].Unproven == nil || !*home.Delivered.Rows[0].Unproven {
		t.Fatalf("expected largest delivered task first with unproven=true: %+v", home.Delivered.Rows[0])
	}
	if len(home.LostOrStopped) != 3 {
		t.Fatalf("unexpected lostOrStopped = %+v", home.LostOrStopped)
	}
	if home.LostOrStopped[0].Reason != "Lost" || home.LostOrStopped[1].Reason != "Paused by Operator · Release window deferred" || home.LostOrStopped[2].Reason != "Waiting for stopped Report Bot" {
		t.Fatalf("unexpected lostOrStopped reasons = %+v", home.LostOrStopped)
	}

	// Rendered Telegram HTML from Home's view matches the queued Telegram text verbatim.
	wantHTML := dailySummaryHTML(home)
	if outText != wantHTML {
		t.Fatalf("Telegram text != Home rendered text:\n--- sent ---\n%s\n--- home ---\n%s", outText, wantHTML)
	}

	// questions_list(ownerOnly: true) returns the exact 4 canonical owner actions (3 shown + 1 overflow).
	var ownerQ contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"state": "open", "ownerOnly": true}, e.ownerHeaders(), &ownerQ)
	if len(ownerQ.Questions) != 4 {
		t.Fatalf("questions_list(ownerOnly:true) = %d, want 4", len(ownerQ.Questions))
	}

	// Dense overflow digest enqueues cleanly into telegram_outbox and dispatches via send_document.
	nextDay := now.Add(24 * time.Hour)
	for i := 0; i < 80; i++ {
		lifecycleSQL(t, e, `INSERT INTO task (id,code,project_id,title,state,priority,completion_requirements,state_at,created_at,updated_at)
			VALUES ($1,$2,'fleet','Long paused task title to trigger Telegram document overflow in daily summary','paused','normal','{}',$3,$3,$3)`,
			newID(), "T-FLT-OVF-"+newID()[:6], nextDay.Add(-time.Hour))
	}
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, nextDay)
	}); err != nil {
		t.Fatalf("dense telegramDailySummary enqueue failed: %v", err)
	}
	origDoc := telegramDocumentCall
	defer func() { telegramDocumentCall = origDoc }()
	var docCalled bool
	telegramDocumentCall = func(_ context.Context, _ *App, cap contract.TelegramPhotoCaption, up contract.Upload) contract.CallLine {
		docCalled = true
		if cap.ChatID != ownerChat || up.Name != "daily-summary-2026-12-10.txt" {
			t.Errorf("unexpected document send: chat=%d name=%q", cap.ChatID, up.Name)
		}
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(doc{"ok": true, "result": doc{"message_id": 99}})}
	}
	claim := &kitClaim{Key: "daily-summary:2026-12-10"}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return telegramSendStep(q, nextDay, claim)
	}); err != nil {
		t.Fatalf("telegramSendStep prepare: %v", err)
	}
	if claim.Call == nil {
		t.Fatal("expected document send call to be scheduled")
	}
	claim.Result = claim.Call(e.ctx)
	if !docCalled {
		t.Fatal("expected telegramDocumentCall to be invoked")
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return telegramSendStep(q, nextDay, claim)
	}); err != nil {
		t.Fatalf("telegramSendStep settle: %v", err)
	}
	var docState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id='daily-summary:2026-12-10'`).Scan(&docState); err != nil || docState != "sent" {
		t.Fatalf("dense digest state = %q (err=%v), want sent", docState, err)
	}

	// Relinking owner's Telegram chat before dispatch refuses to send to the old chat.
	thirdDay := nextDay.Add(24 * time.Hour)
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, thirdDay)
	}); err != nil {
		t.Fatalf("thirdDay enqueue: %v", err)
	}
	lifecycleSQL(t, e, `UPDATE telegram_person SET telegram_user_id=999999 WHERE email=$1`, testOwnerEmail)
	staleClaim := &kitClaim{Key: "daily-summary:2026-12-11"}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return telegramSendStep(q, thirdDay, staleClaim)
	}); err != nil {
		t.Fatalf("stale recipient send step: %v", err)
	}
	if staleClaim.Call != nil {
		t.Fatal("stale recipient should not schedule a Telegram send")
	}
	var staleState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id='daily-summary:2026-12-11'`).Scan(&staleState); err != nil || staleState != "failed" {
		t.Fatalf("stale recipient outbox state = %q (err=%v), want failed", staleState, err)
	}

	// HTML parse refusal (HTTP 400 -> CallOutcomeError) falls back once to plain text, then settles as sent or failed.
	lifecycleSQL(t, e, `UPDATE telegram_person SET telegram_user_id=$1 WHERE email=$2`, ownerChat, testOwnerEmail)
	fourthDay := thirdDay.Add(24 * time.Hour)
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, fourthDay)
	}); err != nil {
		t.Fatalf("fourthDay enqueue: %v", err)
	}
	var docAttempts int
	var seenParseModes []string
	telegramDocumentCall = func(_ context.Context, _ *App, cap contract.TelegramPhotoCaption, _ contract.Upload) contract.CallLine {
		docAttempts++
		seenParseModes = append(seenParseModes, cap.ParseMode)
		return contract.CallLine{
			Outcome:   contract.CallOutcomeError,
			ErrorCode: ptr("http-400"),
			Output:    jsonBytes(doc{"ok": false, "description": "Bad Request: can't parse entities"}),
		}
	}
	fallbackClaim := &kitClaim{Key: "daily-summary:2026-12-12"}
	for step := 0; step < 2; step++ {
		fallbackClaim.Call, fallbackClaim.Result = nil, nil
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramSendStep(q, fourthDay, fallbackClaim)
		}); err != nil {
			t.Fatalf("fallback step %d prepare: %v", step, err)
		}
		if fallbackClaim.Call == nil {
			t.Fatalf("fallback step %d expected send call", step)
		}
		fallbackClaim.Result = fallbackClaim.Call(e.ctx)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramSendStep(q, fourthDay, fallbackClaim)
		}); err != nil {
			t.Fatalf("fallback step %d settle: %v", step, err)
		}
	}
	if len(seenParseModes) != 2 || seenParseModes[0] != "HTML" || seenParseModes[1] != "" {
		t.Fatalf("expected HTML then plain fallback parse modes, got %v", seenParseModes)
	}
	var finalState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id='daily-summary:2026-12-12'`).Scan(&finalState); err != nil || finalState != "failed" {
		t.Fatalf("permanent refusal final state = %q (err=%v), want failed", finalState, err)
	}
}

func TestDailySummaryRecoveryAndCheckoutFailOpen(t *testing.T) {
	// 1. Checkout index fails open when project listing or project config loading fails.
	idx := dailySummaryCheckoutIndex{
		failed: map[string]bool{"broken-proj": true},
		active: map[string]bool{"h1|ok-proj|main": true},
	}
	if idx.isStale("h1", "broken-proj", "main") {
		t.Fatal("failed project config load must fail open (not mark restriction stale)")
	}
	if idx.isStale("h1", "ok-proj", "main") {
		t.Fatal("active checkout must not be marked stale")
	}
	if !idx.isStale("h1", "ok-proj", "removed") {
		t.Fatal("removed checkout in a loaded project should be marked stale")
	}
	allFailed := dailySummaryCheckoutIndex{allFailed: true}
	if allFailed.isStale("h1", "ok-proj", "removed") {
		t.Fatal("projectIDs failure must fail open")
	}

	e := openTestCoordinator(t, false)
	const ownerChat = int64(777002)
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email, telegram_user_id, username, language, linked_at)
		VALUES ($1, $2, 'owner', 'en', '2026-12-06T00:00:00Z')`, testOwnerEmail, ownerChat)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id, chat_id, thread_id, kind, title)
		VALUES ($1, $2, 0, 'private', 'Owner')`, telegramRoomID(ownerChat, 0), ownerChat)

	// 2. First-time rollout at 08:00 with no quiet hours and no sent history does NOT enqueue yesterday's slot.
	wed0800 := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, wed0800)
	}); err != nil {
		t.Fatalf("first-time rollout 08:00: %v", err)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id LIKE 'daily-summary:%'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("first-time rollout at 08:00 enqueued %d rows (err=%v), want 0", count, err)
	}

	// 3. First summary genuinely deferred from Tuesday (quiet hours 09:00-07:00 UTC) recovers Tuesday's slot
	// at Wednesday 08:00 with a window starting Monday 09:00 UTC (not Tuesday 09:00 UTC).
	if st, body := e.callJSON(t, "POST", "/api/ops/person_settings_set", doc{
		"timezone": "UTC",
		"telegramNotify": doc{
			"quietHours": doc{"start": "09:00", "end": "07:00", "timezone": "UTC"},
		},
	}, e.ownerHeaders()); st != 200 {
		t.Fatalf("person_settings_set quiet hours: %d %s", st, body)
	}
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, wed0800)
	}); err != nil {
		t.Fatalf("deferred first summary recovery: %v", err)
	}
	var payloadRaw []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT payload FROM telegram_outbox WHERE id='daily-summary:2026-12-08'`).Scan(&payloadRaw); err != nil {
		t.Fatalf("expected recovered Tuesday slot daily-summary:2026-12-08: %v", err)
	}
	var payload dailySummaryOutboxPayload
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	mon0900 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC).UnixMilli()
	if payload.WindowStart != mon0900 {
		t.Fatalf("recovered Tuesday first-send windowStart = %d, want Monday 09:00 (%d)", payload.WindowStart, mon0900)
	}

	// 4. Monday's slot acknowledged Tuesday at 09:01 does not suppress Wednesday 08:00 recovery of Tuesday's slot.
	lifecycleSQL(t, e, `DELETE FROM telegram_outbox WHERE id LIKE 'daily-summary:%'`)
	if st, body := e.callJSON(t, "POST", "/api/ops/person_settings_set", doc{
		"timezone":       "UTC",
		"telegramNotify": doc{"quietHours": doc{}},
	}, e.ownerHeaders()); st != 200 {
		t.Fatalf("person_settings_set clear quiet hours: %d %s", st, body)
	}
	monPayload := jsonBytes(dailySummaryOutboxPayload{
		Slot:        "2026-12-07",
		WindowStart: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC).UnixMilli(),
		AsOf:        time.Date(2026, 12, 8, 9, 1, 0, 0, time.UTC).UnixMilli(),
	})
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id, chat_id, thread_id, kind, text, payload, state, sent_at)
		VALUES ('daily-summary:2026-12-07', $1, 0, 'text', 'ok', $2::jsonb, 'sent', '2026-12-08T09:01:00Z')`,
		ownerChat, string(monPayload))
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, wed0800)
	}); err != nil {
		t.Fatalf("tuesday slot recovery after late monday ack: %v", err)
	}
	var tueState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM telegram_outbox WHERE id='daily-summary:2026-12-08'`).Scan(&tueState); err != nil || tueState != "pending" {
		t.Fatalf("expected Tuesday slot to be recovered as pending, got state=%q err=%v", tueState, err)
	}

	// 5. First summary queued at Tuesday 09:00 before quiet hours (09:05-07:00) is deferred in place
	// without head-of-line blocking later private messages, and stays pending for Wednesday 08:00 delivery
	// with a first-send window starting Monday 09:00.
	lifecycleSQL(t, e, `DELETE FROM telegram_outbox WHERE id LIKE 'daily-summary:%' OR id='reply:nonblock'`)
	if st, body := e.callJSON(t, "POST", "/api/ops/person_settings_set", doc{
		"timezone": "UTC",
		"telegramNotify": doc{
			"quietHours": doc{"start": "09:05", "end": "07:00", "timezone": "UTC"},
		},
	}, e.ownerHeaders()); st != 200 {
		t.Fatalf("person_settings_set 09:05-07:00 quiet hours: %d %s", st, body)
	}
	tue0900 := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	if err := e.app.store.Write(e.ctx, nil, []string{telegramWatchLock}, func(q *Request) error {
		return telegramDailySummary(q, tue0900)
	}); err != nil {
		t.Fatalf("tuesday 09:00 enqueue: %v", err)
	}
	tue0906 := time.Date(2026, 12, 8, 9, 6, 0, 0, time.UTC)
	deferClaim := &kitClaim{Key: "daily-summary:2026-12-08"}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return telegramSendStep(q, tue0906, deferClaim)
	}); err != nil {
		t.Fatalf("tuesday 09:06 defer step: %v", err)
	}
	if deferClaim.Call != nil {
		t.Fatal("deferred summary during quiet hours must not send")
	}
	// A later private message for the same chat must still be selected by TelegramOutboxDue.
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id, chat_id, thread_id, kind, text, state, next_attempt_at)
		VALUES ('reply:nonblock', $1, 0, 'text', 'hello', 'pending', $2)`, ownerChat, tue0906)
	var dueIDs []string
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TelegramOutboxDue(q.ctx(), db.TelegramOutboxDueParams{Now: tue0906, Lim: 10})
		if err != nil {
			return err
		}
		for _, r := range rows {
			dueIDs = append(dueIDs, r.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("TelegramOutboxDue during quiet hours: %v", err)
	}
	if !slices.Contains(dueIDs, "reply:nonblock") || slices.Contains(dueIDs, "daily-summary:2026-12-08") {
		t.Fatalf("expected reply:nonblock due and deferred daily summary skipped, got %v", dueIDs)
	}
	// After quiet hours end (Wednesday 08:00), the preserved Tuesday slot becomes due and keeps Monday 09:00 as WindowStart.
	lifecycleSQL(t, e, `DELETE FROM telegram_outbox WHERE id='reply:nonblock'`)
	dueIDs = nil
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TelegramOutboxDue(q.ctx(), db.TelegramOutboxDueParams{Now: wed0800, Lim: 10})
		if err != nil {
			return err
		}
		for _, r := range rows {
			dueIDs = append(dueIDs, r.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("TelegramOutboxDue after quiet hours: %v", err)
	}
	if !slices.Contains(dueIDs, "daily-summary:2026-12-08") {
		t.Fatalf("expected preserved Tuesday slot due at Wednesday 08:00, got %v", dueIDs)
	}

	// 6. Narrow delivery window (quiet hours 09:01-09:00) is never overshot, including across DST spring-forward.
	narrowQH := &contract.TelegramQuietHours{Start: "09:01", End: "09:00", Timezone: "UTC"}
	wed0859 := time.Date(2026, 12, 9, 8, 59, 0, 0, time.UTC)
	wed0900 := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	if got := telegramQuietNextCheck(narrowQH, wed0859); !got.Equal(wed0900) {
		t.Fatalf("telegramQuietNextCheck(09:01-09:00, 08:59) = %v, want %v", got, wed0900)
	}
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation America/New_York: %v", err)
	}
	dstQH := &contract.TelegramQuietHours{Start: "03:01", End: "02:00", Timezone: "America/New_York"}
	dstBefore := time.Date(2026, 3, 8, 1, 59, 0, 0, nyLoc) // 06:59 UTC (EST)
	dstOpen := time.Date(2026, 3, 8, 3, 0, 0, 0, nyLoc)    // 07:00 UTC (EDT)
	if got := telegramQuietNextCheck(dstQH, dstBefore); !got.Equal(dstOpen) {
		t.Fatalf("telegramQuietNextCheck(DST 03:01-02:00, 01:59 EST) = %v, want %v", got, dstOpen)
	}
}
