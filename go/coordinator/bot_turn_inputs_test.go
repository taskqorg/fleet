package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func TestBotTurnInputsPreserveMessageSendAndStartContext(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		project      = "specq"
		host         = "bot-turn-fixture-host"
		profile      = "pm"
		memory       = "invented memory at admission"
		instructions = "Invented bot instructions."
		soul         = "Invented bot soul."
	)
	owner := e.ownerHeaders()
	e.registerHost(t, host)
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{
		"botId": newID(), "projectId": project, "baseRevision": 0,
		"settings": doc{
			"name": "Bot turn fixture", "purpose": "Preserve admission context", "profileId": profile,
			"instructions": instructions, "soul": soul,
			"duty": doc{"problems": doc{"projects": []string{project}}},
		},
	}, owner, &saved)
	botID, sid := saved.Bot.Id, deref(saved.Bot.ConversationId)
	if sid == "" {
		t.Fatal("bot settings did not create a test conversation")
	}
	lifecycleSQL(t, e, "INSERT INTO bot_memory_revision(bot_id,revision,memory) VALUES ($1,7,$2)", botID, memory)
	lifecycleSQL(t, e, "UPDATE bot SET memory_revision=7 WHERE id=$1", botID)
	e.opInto(t, "bot_pause", doc{"botId": botID, "paused": true}, owner, &contract.BotPauseReply{})

	// The human message uses the real message_send path and may start work while bot automations are paused.
	const requestID, text = "fixture-bot-turn-message", "Invented manual request"
	var sent contract.MessageSendReply
	e.opInto(t, "message_send", doc{"sessionId": sid, "requestId": requestID, "text": text}, owner, &sent)
	if queued, _ := jsonBool(sent["queued"]); queued {
		t.Fatal("manual message did not admit a turn on a paused bot")
	}
	var executionID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id FROM execution e JOIN message m ON m.execution_id=e.id
		WHERE e.session_id=$1 AND e.kind='agent_run' AND m.request_id=$2`, sid, requestID).Scan(&executionID); err != nil {
		t.Fatalf("manual message did not create an execution: %v", err)
	}

	// Dispatch must use the memory frozen at admission even after the operator saves a new revision.
	const latestMemory = "invented later memory"
	lifecycleSQL(t, e, "INSERT INTO bot_memory_revision(bot_id,revision,memory) VALUES ($1,8,$2)", botID, latestMemory)
	lifecycleSQL(t, e, "UPDATE bot SET memory_revision=8 WHERE id=$1", botID)
	if err := e.appStore.Write(e.ctx, nil, []string{DISPATCH, "session:" + sid}, func(q *Request) error {
		run, err := executionGetAs[dispatchExecution](q, executionID)
		if err != nil {
			return err
		}
		bc := run.BotContext
		if bc == nil || bc.BotID != botID || bc.ProjectID != project || bc.BotRevision != saved.Bot.Revision ||
			bc.Name != "Bot turn fixture" || bc.Purpose != "Preserve admission context" || bc.Soul != soul ||
			bc.MemoryRevision != 7 || bc.Memory != memory || !bc.ProblemsDuty ||
			bc.Instructions != instructions+"\n\n"+problemRecoveryDuty {
			t.Fatal("admitted run lost the exact bot settings, memory, or duty")
		}
		if pinned, ok := profileOf(run.AgentConfig); !ok || pinned.ID != profile {
			t.Fatal("admitted run did not retain the bot profile")
		}

		command, err := e.app.startCommand(q, &run, host, nil)
		if err != nil {
			return err
		}
		if command.ID == "" || command.ExecutionID != executionID || command.HostID != host || command.Kind != "start" || command.HandedOut {
			t.Fatal("manual execution did not assemble the expected local start command")
		}
		payload := agentView[contract.StartPayload](command.Payload)
		body := deref(payload.Instructions)
		if deref(payload.Text) != text || !strings.Contains(body, instructions) || !strings.Contains(body, problemRecoveryDuty) ||
			!strings.Contains(body, memory) || strings.Contains(body, latestMemory) {
			t.Fatal("fresh start command did not use the frozen memory, instructions, and duty")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBotTurnInputsRevokedDirectorPrecedesAutomationPause(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, director = "desiign", "member@trial.test"
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = director
	var saved contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{
		"botId": newID(), "projectId": project, "baseRevision": 0,
		"settings": doc{"name": "Bot authority fixture", "purpose": "Preserve the refusal order", "profileId": "pm"},
	}, member, &saved)
	botID, sid := saved.Bot.Id, deref(saved.Bot.ConversationId)
	if sid == "" {
		t.Fatal("bot settings did not create a test conversation")
	}
	const requestID = "youtrack:bot-turn-fixture"
	lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,state,source,sent_by,text,created_at)
		VALUES($1,$2,$3,$4,'queued','wake','Fleet','Invented addressed wake',now())`, newID(), sid, project, requestID)
	lifecycleSQL(t, e, "UPDATE bot SET paused=true,paused_at=now() WHERE id=$1", botID)
	lifecycleSQL(t, e, "DELETE FROM person_grant WHERE email=$1 AND object_kind='project' AND object_id=$2", director, project)

	promote := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{DISPATCH, "session:" + sid}, func(q *Request) error {
			return agentPromoteOnly(q, sid)
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantState, wantReason string, wantRuns int) {
		t.Helper()
		var state, reason string
		var runs int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `
			SELECT m.state,coalesce(m.payload->>'error',''),
			       (SELECT count(*) FROM execution WHERE session_id=$1 AND kind='agent_run')
			FROM queued_message m WHERE m.session_id=$1 AND m.request_id=$2`, sid, requestID).Scan(&state, &reason, &runs); err != nil {
			t.Fatal(err)
		}
		if state != wantState || reason != wantReason || runs != wantRuns {
			t.Fatalf("addressed wake = %q/%q/%d runs, want %q/%q/%d", state, reason, runs, wantState, wantReason, wantRuns)
		}
	}

	promote()
	check("queued", "Bot director no longer has access to project "+project, 0)
	lifecycleSQL(t, e, "INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)", director, project)
	promote()
	check("queued", errBotAutomationsPaused.Error(), 0)
	lifecycleSQL(t, e, "UPDATE bot SET paused=false,resumed_at=now() WHERE id=$1", botID)
	promote()
	check("started", "", 1)
}
