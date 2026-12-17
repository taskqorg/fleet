package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAgentTaskSessionRecoveryAccess(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", doc{"requestId": "task-recovery-access", "id": "recovery", "content": doc{
		"settings":     doc{"id": "recovery", "name": "Recovery", "roles": doc{"pm": "pm"}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Recovery fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
	const caller = "caller-run"

	lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision)
		VALUES ('caller', 'recovery', $1, 1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision
		(bot_id, revision, name, profile_id, purpose, instructions, soul, schedule_time, schedule_zone, wake_on_needs_you)
		VALUES ('caller', 1, 'Caller', 'coding-worker', '', '', '', '', 'UTC', false)`)
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title)
		VALUES ('target-task', 'recovery', 'Task')`)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, bot_id, task_id)
		VALUES ('caller-session', 'recovery', 'caller', NULL),
		       ('target-session', 'recovery', NULL, 'target-task'),
		       ('foreign-session', 'specq', NULL, 'target-task'),
		       ('unlinked-session', 'recovery', NULL, NULL)`)
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, session_id, project_id, bot_id, data, config_ref)
		VALUES ('caller-run', 'agent_run', 'running', 'caller-session', 'recovery', 'caller', '{}', '{}'),
		       ('target-run', 'agent_run', 'succeeded', 'target-session', 'recovery', NULL, '{}', '{}')`)
	lifecycleSQL(t, e, `UPDATE execution SET task_id = 'target-task' WHERE id = 'target-run'`)
	lifecycleSQL(t, e, `INSERT INTO problem (id, cause, source, rule, project_id, text, data, owner_bot_id)
		VALUES ('target-problem', 'access-fixture', 'task-recovery', '', 'recovery', 'Task problem', '{"taskId":"target-task"}', 'caller')`)

	owner := &Person{Email: testOwnerEmail, Owner: true}
	check := func(person *Person, op, session, delivery string, want int) {
		t.Helper()
		err := e.app.store.Read(e.ctx, scopedRequest(e.ctx, e.app, person), func(q *Request) error {
			args := map[string]json.RawMessage{"sessionId": jsonBytes(session)}
			if delivery != "" {
				args["delivery"] = jsonBytes(delivery)
			}
			bound, err := agentBoundArguments(q, op, args, caller)
			if err == nil && op == "execution_status" && string(bound["executionId"]) != `"target-run"` {
				t.Errorf("execution_status bound to %s, want target-run", bound["executionId"])
			}
			if err == nil && op == "message_send" && string(bound["sessionId"]) != `"target-session"` {
				t.Errorf("message_send bound to %s, want target-session", bound["sessionId"])
			}
			return err
		})
		var httpErr *HTTPError
		if (want == 0 && err == nil) || (errors.As(err, &httpErr) && httpErr.Code == want) {
			// An ownership refusal must distinguish ordinary recovery from steering without disclosing the target.
			if op == "message_send" && want == 403 &&
				(!strings.HasPrefix(httpErr.Msg, "Session belongs to another agent.") ||
					!strings.Contains(httpErr.Msg, "omit delivery and setup") ||
					strings.Contains(httpErr.Msg, session)) {
				t.Errorf("message_send ownership refusal lacks safe continuation guidance: %q", httpErr.Msg)
			}
			return
		}
		t.Errorf("%s to %s (delivery %q): want %d, got %v", op, session, delivery, want, err)
	}
	// queue_withdraw binds to the run's own sessions like the other session operations.
	check(owner, "queue_withdraw", "caller-session", "", 0)
	check(owner, "queue_withdraw", "unlinked-session", "", 403)
	checkBoth := func(want int) {
		t.Helper()
		for _, op := range []string{"execution_status", "message_send"} {
			check(owner, op, "target-session", "", want)
		}
	}

	checkBoth(0)
	check(owner, "message_send", "target-session", "steer", 403)
	check(owner, "session_resume", "target-session", "", 403)
	check(owner, "message_send", "foreign-session", "", 403)
	check(owner, "message_send", "unlinked-session", "", 403)
	lifecycleSQL(t, e, `UPDATE execution SET project_id = 'specq' WHERE id = 'target-run'`)
	check(owner, "execution_status", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE execution SET project_id = 'recovery' WHERE id = 'target-run'`)
	lifecycleSQL(t, e, `UPDATE problem SET data = '{"executionId":"target-run"}' WHERE id = 'target-problem'`)
	checkBoth(0)
	lifecycleSQL(t, e, `UPDATE problem SET data = '{}', work = (SELECT code FROM task WHERE id = 'target-task')
		WHERE id = 'target-problem'`)
	checkBoth(0)
	lifecycleSQL(t, e, `UPDATE problem SET project_id = NULL WHERE id = 'target-problem'`)
	checkBoth(0)
	lifecycleSQL(t, e, `SELECT fleet_project_code_set('recovery', 'RCVX')`)
	checkBoth(0)
	lifecycleSQL(t, e, `UPDATE problem SET project_id = 'specq' WHERE id = 'target-problem'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE problem SET project_id = 'recovery', owner_bot_id = NULL WHERE id = 'target-problem'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id = 'caller', state = 'closed' WHERE id = 'target-problem'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty = '{"problems":{"system":true}}' WHERE bot_id = 'caller'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty = '{"problems":{"projects":["recovery"]}}' WHERE bot_id = 'caller'`)
	checkBoth(0)
	lifecycleSQL(t, e, `UPDATE bot_revision SET duty = '{}', profile_id = 'pm' WHERE bot_id = 'caller'`)
	checkBoth(0)
	lifecycleSQL(t, e, `UPDATE bot SET project_id = 'specq' WHERE id = 'caller'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)

	lifecycleSQL(t, e, `UPDATE problem SET state = 'open', project_id = NULL WHERE id = 'target-problem'`)
	check(owner, "execution_status", "target-session", "", 0)
	check(owner, "message_send", "target-session", "", 403)
	lifecycleSQL(t, e, `UPDATE problem SET data = '{"taskId":"target-task"}' WHERE id = 'target-problem'`)
	lifecycleSQL(t, e, `UPDATE execution SET project_id = 'specq' WHERE id = 'caller-run'`)
	checkBoth(0)
	limited := &Person{Email: "limited@trial.test", Grants: []personGrant{{Kind: "project", ID: "specq"}}}
	check(limited, "execution_status", "target-session", "", 404)
	check(limited, "message_send", "target-session", "", 404)
}
