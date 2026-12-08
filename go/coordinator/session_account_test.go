package main

import (
	"errors"
	"testing"

	"fleet/contract"
)

// A director's project grants must not let an ordinary agent add a subscription
// requirement through any conversation operation. A person and qualification can.
func TestConversationSubscriptionAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, account = "subscription-test", "invented-subscription"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project, "content": doc{
		"settings": doc{"id": project, "name": "Subscription fixture", "roles": doc{
			"worker": "codex-researcher", "qualification": "pins-qualify-codex",
		}, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented subscription fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
	lifecycleSQL(t, e, `INSERT INTO managed_account (id, name, harness, holder, intake)
		VALUES ($1, $1, 'codex', $2, 'all')`, account, testOwnerEmail)

	call := func(agent bool, op string, args doc, wantStatus int) any {
		t.Helper()
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		if agent {
			q.agent = "execution:invented-subscription-caller"
		}
		out, err := e.app.runOp(q, op, jsonBytes(args), nil)
		var httpErr *HTTPError
		if wantStatus == 0 && err == nil || errors.As(err, &httpErr) && httpErr.Code == wantStatus {
			return out
		}
		t.Fatalf("%s (%v) = %v, want status %d", op, args, err, wantStatus)
		return nil
	}
	checkAccount := func(sessionID, want string) {
		t.Helper()
		var got string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(payload->>'account','') FROM session WHERE id=$1`, sessionID).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("conversation account = %q (%v), want %q", got, err, want)
		}
	}

	start := doc{"projectId": project, "role": "worker", "requestId": "ordinary-start", "account": account}
	call(true, "session_start", start, 403)
	delete(start, "account")
	ordinary := call(true, "session_start", start, 0).(contract.SessionStartReply)
	checkAccount(ordinary.SessionId, "")

	transition := doc{"sessionId": ordinary.SessionId, "account": account}
	call(true, "session_transition", transition, 403)
	call(false, "session_transition", transition, 0)
	checkAccount(ordinary.SessionId, account)
	call(true, "session_transition", doc{"sessionId": ordinary.SessionId, "account": nil}, 403)
	profile := doc{"sessionId": ordinary.SessionId, "profileId": "codex-researcher", "account": account}
	call(true, "session_profile", profile, 403)
	delete(profile, "account")
	call(true, "session_profile", profile, 0)
	checkAccount(ordinary.SessionId, account)

	fork := call(true, "session_fork", doc{"sessionId": ordinary.SessionId, "requestId": "ordinary-fork", "account": account}, 0).(contract.SessionForkReply)
	checkAccount(fork.SessionId, "")
	fork = call(false, "session_fork", doc{"sessionId": ordinary.SessionId, "requestId": "person-fork"}, 0).(contract.SessionForkReply)
	checkAccount(fork.SessionId, account)
	call(false, "session_transition", doc{"sessionId": ordinary.SessionId, "account": nil}, 0)
	checkAccount(ordinary.SessionId, "")

	start["requestId"], start["account"] = "person-start", account
	picked := call(false, "session_start", start, 0).(contract.SessionStartReply)
	checkAccount(picked.SessionId, account)

	start["role"], start["requestId"], start["account"] = "qualification", "qualification-start", account
	qualification := call(true, "session_start", start, 0).(contract.SessionStartReply)
	checkAccount(qualification.SessionId, account)
	call(true, "session_transition", doc{"sessionId": qualification.SessionId, "profileId": "codex-researcher"}, 403)
	fork = call(true, "session_fork", doc{"sessionId": qualification.SessionId, "requestId": "qualification-fork"}, 0).(contract.SessionForkReply)
	checkAccount(fork.SessionId, account)
	call(true, "session_transition", doc{"sessionId": qualification.SessionId, "account": nil}, 0)
	checkAccount(qualification.SessionId, "")
	call(true, "session_transition", doc{"sessionId": qualification.SessionId, "account": account}, 0)
	checkAccount(qualification.SessionId, account)
}
