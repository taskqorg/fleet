package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// HAL0 replay: a live host keeps claiming a silent native turn, while the next message waits behind it.
func TestSilentNativeTurnReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now()
	old := now.Add(-2 * time.Hour)
	const host = "windows"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id) VALUES ('silent-session','specq')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,host_id,started_at,last_seen_at,data)
	 VALUES ('silent','agent_run','running','confirmed','silent-session','specq','windows',$1,now(),'{}'),
	        ('progressing','agent_run','running','confirmed',NULL,'specq','windows',$1,now(),'{}'),
	        ('unobserved','agent_run','running','confirmed',NULL,'specq','windows',$1,now(),'{}')`, old)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
	 VALUES ('windows',now(),'{"activeExecutions":["silent","progressing"]}')
	 ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,project_id,delta,type,event_seq,updated_at,payload)
	 VALUES ('last-item','silent','specq',false,'item.completed',1,$1,'{"data":{"fleetNormalized":{}}}')`, old)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state,source)
	 VALUES ('child-wake','silent-session','specq','wake:child','child finished','queued','wake')`)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,handed_out)
	 VALUES ('handed-steer','silent','silent-session','windows','specq','steer','pending',false)`)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state,execution_id,steer_command_id,created_at)
	 VALUES ('handed-message','silent-session','specq','person-sent','may have arrived','steering','silent','handed-steer',now())`)
	if code, body := e.callJSON(t, "POST", "/api/hosts/poll", map[string]any{
		"hostId": host, "activeExecutions": []string{"silent", "progressing"},
	}, headers); code != 200 {
		t.Fatalf("poll returned HTTP %d: %v", code, body)
	}
	var handed bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT handed_out FROM command WHERE id='handed-steer'`).Scan(&handed); err != nil || !handed {
		t.Fatalf("poll did not hand the steer to the host: %v", err)
	}
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,handed_out)
	 VALUES ('unsent-steer','silent','silent-session','windows','specq','steer','pending',false)`)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state,execution_id,steer_command_id,created_at)
	 VALUES ('person-steer','silent-session','specq','person','please continue','steering','silent','unsent-steer',now())`)
	for _, run := range []string{"silent", "progressing"} {
		kind := "item.completed"
		if run == "silent" {
			kind = "limit_reading"
		}
		replayNativeEvent(t, e, headers, host, run, kind, 2)
	}
	for range 2 {
		if err := interruptSilentTurns(e.ctx, e.app, now.Add(time.Second), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	var stops, problems int
	var state, reason, queued string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
	 (SELECT count(*) FROM command WHERE kind='stop'),
	 (SELECT count(*) FROM problem WHERE source='agent-liveness'), e.state::text, coalesce(e.data->>'automaticStop',''),
	 (SELECT state FROM queued_message WHERE id='child-wake')
	 FROM execution e WHERE e.id='silent'`).Scan(&stops, &problems, &state, &reason, &queued)
	if err != nil || stops != 1 || problems != 1 || state != "running" || reason != nativeInactivity || queued != "queued" {
		t.Fatalf("stops=%d problems=%d run=%s reason=%s queued=%s: %v", stops, problems, state, reason, queued, err)
	}
	var stopID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE kind='stop' AND execution_id='silent'`).Scan(&stopID); err != nil {
		t.Fatal(err)
	}
	replayLaunchReceipt(t, e, headers, host, stopID, "silent", contract.ReceiptStatusStopped, "")
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM execution WHERE id='silent'`).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("stop receipt state=%s: %v", state, err)
	}
	var steer, command string
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.state,c.status::text FROM queued_message m
	 JOIN command c ON c.id='unsent-steer' WHERE m.id='person-steer'`).Scan(&steer, &command)
	if err != nil || steer != "queued" || command != "stopped" {
		t.Fatalf("unsent steer=%s command=%s: %v", steer, command, err)
	}
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.state,c.status::text FROM queued_message m
	 JOIN command c ON c.id='handed-steer' WHERE m.id='handed-message'`).Scan(&steer, &command)
	if err != nil || steer != "steer_unknown" || command != "pending" {
		t.Fatalf("handed steer=%s command=%s: %v", steer, command, err)
	}
	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, []string{DISPATCH}, func(q *Request) error {
			return agentPromoteOnly(q, "silent-session")
		}); err != nil {
			t.Fatal(err)
		}
	}
	var next int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id='silent-session' AND id<>'silent'`).Scan(&next); err != nil || next != 1 {
		t.Fatalf("one queued turn resumes after the stop, got %d: %v", next, err)
	}

	// An explicit stop still uses the original host delivery and failed-steer receipt path.
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id) VALUES ('manual-session','specq')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,host_id,started_at,data)
	 VALUES ('manual','agent_run','running','confirmed','manual-session','specq','windows',now(),'{}')`)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,handed_out)
	 VALUES ('manual-steer','manual','manual-session','windows','specq','steer','pending',false)`)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state,execution_id,steer_command_id,created_at)
	 VALUES ('manual-message','manual-session','specq','manual-send','waiting on steer','steering','manual','manual-steer',now())`)
	var stopped contract.ExecutionStopReply
	e.opInto(t, "execution_stop", map[string]any{"executionId": "manual"}, e.ownerHeaders(), &stopped)
	if code, body := e.callJSON(t, "POST", "/api/hosts/poll", map[string]any{
		"hostId": host, "activeExecutions": []string{"manual", "progressing"},
	}, headers); code != 200 {
		t.Fatalf("poll after manual stop returned HTTP %d: %v", code, body)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT handed_out FROM command WHERE id='manual-steer'`).Scan(&handed); err != nil || !handed {
		t.Fatalf("manual stop changed the existing steer delivery: %v", err)
	}
	replayLaunchReceipt(t, e, headers, host, "manual-steer", "manual", contract.ReceiptStatusFailed, "turn stopped")
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM queued_message WHERE id='manual-message'`).Scan(&steer); err != nil || steer != "cancelled" {
		t.Fatalf("manual stop steer=%s: %v", steer, err)
	}
}

// DAM replay: two failed launches in a sibling bot conversation feed the Home focus trigger. The failure already
// waiting in Home is cancelled, and the Problems scan cannot turn the same failure into another wake.
func TestRepeatedBotLaunchFailureReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	const host, bot, trigger = "windows", "11111111-2222-4333-8444-555555555555", "22222222-3333-4444-8555-666666666666"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", map[string]any{"botId": bot, "projectId": "specq", "baseRevision": 0,
		"settings": map[string]any{"name": "PM", "purpose": "ops", "profileId": "pm", "instructions": "x", "soul": "y",
			"duty": map[string]any{"problems": map[string]any{"system": true}}}}, owner, &saved)
	home := deref(saved.Bot.ConversationId)
	var watch contract.TriggerSaveReply
	e.opInto(t, "trigger_save", map[string]any{"id": trigger, "baseRevision": 0, "sessionId": home, "presetId": "focus-changes"}, owner, &watch)
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, fn); err != nil {
			t.Fatal(err)
		}
	}
	start := func(subject, executionID string) dispatchStartCommand {
		t.Helper()
		var command dispatchStartCommand
		write(func(q *Request) error {
			if executionID == "" {
				b, err := readBotFull(q, bot)
				if err != nil {
					return err
				}
				s, err := botConversation(q, &b, subject)
				if err != nil {
					return err
				}
				turn, err := agentEnqueue(q, &s, "independent work", newID(), nil, nil, host, nil)
				if err != nil {
					return err
				}
				executionID = turn.ID
			}
			run, err := executionGetAs[dispatchExecution](q, executionID)
			if err != nil {
				return err
			}
			command, err = e.app.startCommand(q, &run, host, nil)
			return err
		})
		return command
	}
	failLaunch := func(path string, reason ...string) {
		t.Helper()
		c := start("automation", "")
		problem := "argument list too long"
		if len(reason) > 0 {
			problem = reason[0]
		}
		for range 2 {
			replayLaunchReceipt(t, e, headers, host, c.ID, c.ExecutionID, contract.ReceiptStatusFailed,
				"preparation failed: fork/exec "+path+": "+problem)
		}
	}
	openProblem := func(wantOpen bool) string {
		t.Helper()
		var id, state string
		var n int
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*)::int,min(id),min(state) FROM problem WHERE cause=$1`,
			botLaunchCause(bot)).Scan(&n, &id, &state)
		if err != nil || n != 1 || (state == "open") != wantOpen {
			t.Fatalf("launch problem count=%d state=%s wantOpen=%v: %v", n, state, wantOpen, err)
		}
		return id
	}
	now := time.Now()
	pass := func() {
		t.Helper()
		now = now.Add(time.Minute)
		if err := triggerPass(e.ctx, e.app, now); err != nil {
			t.Fatal(err)
		}
	}
	busy := start("", "")
	failLaunch(`C:\tmp\invented-other`, "permission denied")
	failLaunch(`C:\tmp\invented-first`)
	write(botFailures)
	var singles int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE source='bot-failures' AND state='open'`).Scan(&singles); err != nil || singles != 1 {
		t.Fatalf("differing failures retain their ordinary Problem, count=%d: %v", singles, err)
	}
	pass()
	var queued string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM queued_message
	 WHERE session_id=$1 AND source='trigger' AND state='queued'`, home).Scan(&queued); err != nil {
		t.Fatalf("first failure should have queued a focus wake: %v", err)
	}
	failLaunch(`C:\tmp\invented-second`)
	openProblem(true)
	replayLaunchReceipt(t, e, headers, host, busy.ID, busy.ExecutionID, contract.ReceiptStatusStopped, "")
	write(func(q *Request) error { return agentPromoteOnly(q, home) })
	pass()
	write(botFailures)
	var state string
	var wakes, problems int
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,
	 (SELECT count(*) FROM message WHERE session_id=$2 AND source='trigger'),
	 (SELECT count(*) FROM problem WHERE state='open')
	 FROM queued_message WHERE id=$1`, queued, home).Scan(&state, &wakes, &problems)
	if err != nil || state != "cancelled" || wakes != 0 || problems != 1 {
		t.Fatalf("queued wake=%s dispatched=%d open problems=%d: %v", state, wakes, problems, err)
	}
	write(func(q *Request) error {
		pending, err := q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: bot, BatchAt: tstz(time.Now())})
		if pending {
			t.Error("the launch Problem would wake its own failing bot")
		}
		return err
	})

	// A failure from independent work is still a focus wake while the bot's gate is open.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,problem)
	 VALUES ('independent','agent_run','failed','confirmed','specq','independent failure')`)
	pass()
	var wakeRun, message string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id,text FROM message WHERE session_id=$1 AND source='trigger'`,
		home).Scan(&wakeRun, &message); err != nil || !strings.Contains(message, "execution independent failed") {
		t.Fatalf("independent trigger wake=%q: %v", message, err)
	}
	recovery := start("", wakeRun)
	replayLaunchReceipt(t, e, headers, host, recovery.ID, recovery.ExecutionID, contract.ReceiptStatusStarted, "")
	openProblem(true)
	replayNativeEvent(t, e, headers, host, recovery.ExecutionID, "item.completed", 1, `{"fleetNormalized":{},"item":{"type":"userMessage"}}`)
	replayNativeEvent(t, e, headers, host, recovery.ExecutionID, "assistant", 2, `{"fleetNormalized":{},"message":{"model":"<synthetic>"}}`)
	replayNativeEvent(t, e, headers, host, recovery.ExecutionID, "acp.update", 3, `{"fleetNormalized":{},"update":{"sessionUpdate":"current_mode_update"}}`)
	openProblem(true)
	replayNativeEvent(t, e, headers, host, recovery.ExecutionID, "item.completed", 4, `{"fleetNormalized":{},"item":{"type":"reasoning"}}`)
	openProblem(false)
	replayLaunchReceipt(t, e, headers, host, recovery.ID, recovery.ExecutionID, contract.ReceiptStatusCompleted, "")

	failLaunch("/tmp/invented-third")
	openProblem(false)
	pass()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM message WHERE session_id=$1 AND source='trigger'`, home).Scan(&wakes); err != nil || wakes != 2 {
		t.Fatalf("the first own wake after success should run, count=%d: %v", wakes, err)
	}
	failLaunch("/tmp/invented-fourth")
	pid := openProblem(true)
	var busyWake string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM message WHERE session_id=$1
	  AND source='trigger' AND execution_id<>$2`, home, recovery.ExecutionID).Scan(&busyWake); err != nil {
		t.Fatal(err)
	}
	resumed := start("", busyWake)
	replayLaunchReceipt(t, e, headers, host, resumed.ID, resumed.ExecutionID, contract.ReceiptStatusStopped, "")
	pass()
	var closed contract.ProblemUpdateReply
	e.opInto(t, "problem_update", map[string]any{"id": pid, "close": "fixed"}, owner, &closed)
	openProblem(false)
	failLaunch("/tmp/invented-fifth")
	openProblem(false)
	pass()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM message WHERE session_id=$1 AND source='trigger'`, home).Scan(&wakes); err != nil || wakes != 3 {
		t.Fatalf("the first own wake after closing the Problem should run, count=%d: %v", wakes, err)
	}
}

func replayLaunchReceipt(t *testing.T, e *testCoordEnv, headers map[string]string, host, command, run string, status contract.ReceiptStatus, problem string) {
	t.Helper()
	r := contract.Receipt{HostId: host, CommandId: command, ExecutionId: run, Status: status, Artifacts: []string{}, Error: strPtr(problem)}
	if code, body := e.callJSON(t, "POST", "/api/hosts/receipts", r, headers); code != 200 {
		t.Fatalf("%s receipt for %s returned HTTP %d: %v", status, run, code, body)
	}
}

func replayNativeEvent(t *testing.T, e *testCoordEnv, headers map[string]string, host, run, kind string, seq int64, payload ...string) {
	t.Helper()
	data := `{"fleetNormalized":{},"item":{"type":"reasoning"}}`
	if len(payload) > 0 {
		data = payload[0]
	}
	batch := contract.HostEvents{HostId: host, ExecutionId: run, Events: []contract.HostEvent{{
		Id: kind + "-" + fmt.Sprint(seq), Seq: seq, Type: kind, Timestamp: nowMs(), Data: json.RawMessage(data),
	}}}
	if code, body := e.callJSON(t, "POST", "/api/hosts/events", batch, headers); code != 200 {
		t.Fatalf("%s event for %s returned HTTP %d: %v", kind, run, code, body)
	}
}
