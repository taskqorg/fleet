package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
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

	// Seed 2 delivered tasks within the window (one unproven via delivery-verification-gap, with longer active time).
	deliveredBig := newID()
	deliveredSmall := newID()
	lifecycleSQL(t, e, `INSERT INTO task (id,code,project_id,title,state,priority,completion_requirements,accepted_at,state_at,created_at,updated_at)
		VALUES ($1,'T-FLT-101','fleet','Restore customer export','completed','normal','{}',$2,$2,$2,$2),
		       ($3,'T-FLT-102','fleet','Fix invoice totals','completed','normal','{}',$4,$4,$4,$4)`,
		deliveredBig, now.Add(-2*time.Hour), deliveredSmall, now.Add(-1*time.Hour))
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,project_id,task_id,started_at,ended_at)
		VALUES ($1,'agent_run','succeeded','fleet',$2,$3,$4),
		       ($5,'agent_run','succeeded','fleet',$6,$7,$8)`,
		newID(), deliveredBig, now.Add(-4*time.Hour), now.Add(-2*time.Hour),
		newID(), deliveredSmall, now.Add(-90*time.Minute), now.Add(-60*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at,severity)
		VALUES ($1,$2,'delivery-verification-gap','delivery-verification-gap','fleet','gap',$3,'open','new','','',1,0,0,0,$4,$4,$4,'normal')`,
		newID(), "delivery-verification-gap:"+deliveredBig, jsonBytes(doc{"taskId": deliveredBig}), now.Add(-90*time.Minute))

	// Seed lost, paused, and waiting-on-stopped-bot tasks.
	lostTask := newID()
	pausedTask := newID()
	waitingTask := newID()
	botID := newID()
	lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision,memory_revision,paused)
		VALUES ($1,'fleet',$2,1,0,true)`, botID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,created_at,duty)
		VALUES ($1,1,'Report Bot','Reports','pm','','','','UTC',false,$2,'{}')`, botID, now)
	lifecycleSQL(t, e, `INSERT INTO task (id,code,project_id,title,state,priority,completion_requirements,state_at,created_at,updated_at)
		VALUES ($1,'T-FLT-201','fleet','Rebuild dashboard','failed','normal','{}',$2,$2,$2),
		       ($3,'T-FLT-202','fleet','Migrate alerts','paused','normal','{}',$2,$2,$2),
		       ($4,'T-FLT-203','fleet','Publish report','waiting','normal','{}',$2,$2,$2)`,
		lostTask, now.Add(-3*time.Hour), pausedTask, waitingTask)
	lifecycleSQL(t, e, `INSERT INTO question (id,code,kind,project_id,task_id,text,asked_by,asked_at,state,data,addressed_to)
		VALUES ($1,'Q-FLT-88','agent_question','fleet',$2,'Waiting on bot','worker',$3,'open','{}',$4)`,
		newID(), waitingTask, now.Add(-3*time.Hour), "bot:"+botID)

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
	if home.LostOrStopped[0].Reason != "Lost" || home.LostOrStopped[1].Reason != "Paused" || home.LostOrStopped[2].Reason != "Waiting for stopped Report Bot" {
		t.Fatalf("unexpected lostOrStopped reasons = %+v", home.LostOrStopped)
	}

	// Rendered Telegram HTML from Home's view matches the queued Telegram text verbatim.
	wantHTML := dailySummaryHTML(home)
	if outText != wantHTML {
		t.Fatalf("Telegram text != Home rendered text:\n--- sent ---\n%s\n--- home ---\n%s", outText, wantHTML)
	}
	_ = context.Background()
}
