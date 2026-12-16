package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: work of a director with no ready subscription of the drawn kind borrows an eligible ready one without a
// question (fleet-people-access.md §6, "Borrowing a subscription"). One subtest per row of the state table.
// Risk: the Claude-only setting stops all new work of a person who holds no Claude subscription.
func TestShareBasedWorkBorrowsASubscription(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	owner := e.ownerHeaders()
	const director = "outsider@trial.test"
	makeProject := func(id string, extra doc) string {
		t.Helper()
		settings := doc{"id": id, "name": "Loan fixture", "roles": doc{"worker": "coding-worker"}, "contextFiles": []string{"rules.md"}}
		for k, v := range extra {
			settings[k] = v
		}
		e.opInto(t, "project_create", doc{"requestId": id, "id": id, "content": doc{"settings": settings,
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented loan fixture."}}}}, owner, &projectWriteResult{})
		lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, id)
		return id
	}
	project := makeProject("loan-fixture", nil)
	// Claude only, as the owner set it.
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "installation", "id": "balancing"}, "field": "weights", "value": []int64{0, 0, 10}, "until": nowMs() + time.Hour.Milliseconds()}, owner, &contract.BalanceSetReply{})
	asDirector := e.ownerHeaders()
	asDirector["X-Fleet-Person"] = director

	secrets := map[string]string{}
	poll := func(host string, load float64) {
		t.Helper()
		if secrets[host] == "" {
			secrets[host] = e.registerHost(t, host)
		}
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "claude"},
			Load: &contract.HostLoad{Cpus: ptr(int64(8)), Load1: &load, MemTotal: testPlacementLoad().MemTotal, MemFree: testPlacementLoad().MemFree},
		}, map[string]string{"Authorization": "Bearer " + secrets[host]})
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, body)
		}
	}
	subscription := func(name, holder, intake string, bindings ...doc) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ($1,$1,'claude',$2,$3,$4)`,
			name, holder, intake, jsonBytes(doc{"bindings": bindings}))
	}
	ready := func(host string) doc {
		return doc{"hostId": host, "binding": host + "-login", "readiness": "ready", "models": []string{"sonnet"}}
	}
	reset := func() {
		lifecycleSQL(t, e, `DELETE FROM managed_account`)
		lifecycleSQL(t, e, `UPDATE execution SET state='cancelled' WHERE state IN ('preparing','waiting')`)
	}
	n := 0
	start := func(project string) string {
		t.Helper()
		n++
		var task contract.TaskCreateReply
		e.opInto(t, "task_create", doc{"projectId": project, "title": "Loan fixture work", "held": false}, asDirector, &task)
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"taskId": task.Id, "projectId": project, "profileId": "coding-worker",
			"requestId": "loan-" + string(rune('a'+n)), "text": "Invented borrowed work."}, asDirector, &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return id
	}
	dispatch := func() {
		t.Helper()
		if err := e.app.dispatchRun(e.ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	type outcome struct {
		account, host, directedBy, waitReason, waitDetail string
		winner                                            struct {
			Subscription *candidateSubscription `json:"subscription"`
			Host         string                 `json:"host"`
			Loan         *candidateLoan         `json:"loan"`
		}
		candidates []candidate
	}
	read := func(id string) (o outcome) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(account_id,''),coalesce(host_id,''),coalesce(directed_by,''),
		 coalesce(data->>'waitReason',''),coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, id).
			Scan(&o.account, &o.host, &o.directedBy, &o.waitReason, &o.waitDetail); err != nil {
			t.Fatal(err)
		}
		var winner, candidates []byte
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(winner,'null'::jsonb),candidates FROM route_decision
		 WHERE execution_id=$1 ORDER BY at DESC, id DESC LIMIT 1`, id).Scan(&winner, &candidates)
		_ = json.Unmarshal(winner, &o.winner)
		_ = json.Unmarshal(candidates, &o.candidates)
		return o
	}
	questions := func() (open int) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question`).Scan(&open); err != nil {
			t.Fatal(err)
		}
		return open
	}
	for _, host := range []string{"windows", "owner-mac"} {
		poll(host, 0.5)
	}
	t.Run("director has a ready subscription: its own wins and nothing is borrowed", func(t *testing.T) {
		reset()
		subscription("claude-director", director, "all", ready("windows"))
		subscription("claude-owner", testOwnerEmail, "all", ready("windows"), ready("owner-mac"))
		o := read(func() string { id := start(project); dispatch(); return id }())
		if o.account != "claude-director" || o.winner.Loan != nil {
			t.Fatalf("own subscription expected, got %+v", o)
		}
	})

	t.Run("director has none: another eligible ready subscription pays, without a question", func(t *testing.T) {
		reset()
		subscription("claude-owner", testOwnerEmail, "all", ready("windows"), ready("owner-mac"))
		before := questions()
		id := start(project)
		dispatch()
		o := read(id)
		if o.account != "claude-owner" || o.host == "" || o.waitReason != "" {
			t.Fatalf("the borrowed subscription must start the run: %+v", o)
		}
		if l := o.winner.Loan; l == nil || l.Payer != testOwnerEmail || l.Director != director || !strings.Contains(l.Reason, "no ready claude subscription") {
			t.Fatalf("route_decision lacks payer, director and reason: %+v", o.winner)
		}
		if o.directedBy != director {
			t.Fatalf("the director changed to %q", o.directedBy)
		}
		// The host's poll rechecks the live grant at hand-out: a loan passes it.
		code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: o.host, Platform: contract.PlatformLinux, Capabilities: []string{string(contract.CapabilityStartAccessV1), "claude"},
			Load: testPlacementLoad(),
		}, map[string]string{"Authorization": "Bearer " + secrets[o.host]})
		var reply contract.PollReply
		if err := json.Unmarshal(jsonBytes(body), &reply); code != 200 || err != nil || !strings.Contains(string(jsonBytes(reply.Commands)), id) {
			t.Fatalf("the borrowed start was not handed out: HTTP %d, %v, %s", code, err, jsonBytes(reply.Commands))
		}
		if got := questions(); got != before {
			t.Fatalf("a question was opened: %d -> %d", before, got)
		}
		var view contract.BalanceViewReply
		e.opInto(t, "balance_view", doc{"project": project}, owner, &view)
		paid := false
		for _, p := range view.Projects {
			for _, s := range p.SubscriptionIds {
				paid = paid || strings.Contains(s, "claude-owner")
			}
		}
		if !paid {
			t.Fatalf("Balance does not attribute the run to the paying subscription: %s", jsonBytes(view.Projects))
		}
	})

	t.Run("own binding unready on an allowed host, ready on an excluded one: the loan starts", func(t *testing.T) {
		reset()
		project := makeProject("loan-hosts", doc{"placement": doc{"only": doc{"hosts": []string{"owner-mac"}}}})
		notReady := ready("owner-mac")
		notReady["readiness"] = "login-absent"
		subscription("claude-director", director, "all", notReady, ready("windows"))
		subscription("claude-owner", testOwnerEmail, "all", ready("owner-mac"))
		id := start(project)
		dispatch()
		o := read(id)
		if o.account != "claude-owner" || o.host != "owner-mac" || o.winner.Loan == nil {
			t.Fatalf("expected the loan on the allowed host: %+v", o)
		}
	})

	t.Run("a loan ranks ahead of host load, own routes first", func(t *testing.T) {
		reset()
		poll("owner-mac", 7.5) // heavier host
		poll("windows", 0.0)
		subscription("claude-owner", testOwnerEmail, "all", ready("owner-mac"), ready("windows"))
		subscription("claude-director", director, "all", ready("owner-mac"))
		id := start(project)
		dispatch()
		o := read(id)
		if o.account != "claude-director" || o.host != "owner-mac" || o.winner.Loan != nil {
			t.Fatalf("the director's own route must beat a lighter host's loan: %+v", o)
		}
		lifecycleSQL(t, e, `DELETE FROM managed_account WHERE id='claude-director'`)
		poll("owner-mac", 0.0)
		poll("windows", 7.5)
		id = start(project)
		dispatch()
		if o = read(id); o.account != "claude-owner" || o.winner.Loan == nil {
			t.Fatalf("a loan expected on the lighter host: %+v", o)
		}
	})

	t.Run("only a paused subscription is allowed: one auth cause for two runs", func(t *testing.T) {
		reset()
		poll("owner-mac", 0.5)
		poll("windows", 0.5)
		project := makeProject("loan-paused", doc{"placement": doc{"only": doc{"subscriptions": []string{"claude-owner"}}}})
		subscription("claude-owner", testOwnerEmail, "paused", ready("windows"))
		first, second := start(project), start(project)
		dispatch()
		for _, id := range []string{first, second} {
			if o := read(id); o.waitReason != "auth" || o.host != "" || !strings.Contains(o.waitDetail, "claude-owner, which is Paused") {
				t.Fatalf("auth wait expected for %s: %+v", id, o)
			}
		}
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1`,
			"director:"+director+":"+project+":claude").Scan(&open); err != nil || open != 1 {
			t.Fatalf("one Problem for the cause expected, got %d (%v)", open, err)
		}
		if got := questions(); got != 0 {
			t.Fatalf("a task question was opened: %d", got)
		}
	})

	t.Run("an unhanded loan that is paused is replaced, refusal and winner recorded", func(t *testing.T) {
		reset()
		poll("owner-mac", 0.5)
		poll("windows", 0.5)
		subscription("claude-owner", testOwnerEmail, "all", ready("windows"))
		subscription("claude-owner-2", testOwnerEmail, "all", ready("owner-mac"))
		id := start(project)
		dispatch()
		first := read(id)
		if first.winner.Loan == nil || first.account == "" {
			t.Fatalf("the run should start on a loan: %+v", first)
		}
		lifecycleSQL(t, e, `UPDATE managed_account SET intake='paused' WHERE id=$1`, first.account)
		dispatch()
		o := read(id)
		if o.account == "" || o.account == first.account || o.winner.Loan == nil || o.directedBy != director {
			t.Fatalf("the unhanded loan stayed on the paused subscription: %+v", o)
		}
		refused := false
		for _, c := range o.candidates {
			refused = refused || c.Subscription != nil && c.Subscription.ID == first.account && strings.Contains(c.Skipped, "Paused")
		}
		if !refused {
			t.Fatalf("the replacement decision lacks the old refusal: %+v", o.candidates)
		}
	})
}

// Requirement: an own route of a kind outranks a loan of that kind in any tier, and one cause names a set of kinds.
func TestLoanOrderingAndCauseAreStable(t *testing.T) {
	loan := &candidate{Harness: "claude", Model: "haiku", subscriptionRank: subscriptionRank{tier: 1, loan: 1}}
	own := &candidate{Harness: "claude", Model: "sonnet", subscriptionRank: subscriptionRank{tier: 1}}
	other := &candidate{Harness: "codex", Model: "gpt"}
	cs := []*candidate{loan, other, own}
	ownBeforeLoans(cs)
	if cs[0] != own || cs[1] != other || cs[2] != loan {
		t.Fatalf("own Sonnet must precede the routine loan, other kinds keep their slot: %+v", cs)
	}
	skip := func(h string) *candidate {
		return &candidate{Harness: h, Host: "h", drawnKind: h, Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}
	}
	_, _, a := eligibilityWait([]*candidate{skip("codex"), skip("claude")}, "d", "p")
	_, _, b := eligibilityWait([]*candidate{skip("claude"), skip("codex")}, "d", "p")
	if a == "" || a != b {
		t.Fatalf("causes differ by draw order: %q %q", a, b)
	}
	// T-FLT-1132: a fixed-harness run the project's subscription list refuses is named too, with the list as a fix.
	if r, fix, c := eligibilityWait([]*candidate{{Harness: "claude", Host: "h", Cause: "placement:only:subscription", Skipped: "x"}}, "d", "p"); c != "director:d:p:claude" ||
		r != "No Claude subscription is allowed for d in project p" || !strings.Contains(fix, "subscriptions p's placement allows") {
		t.Fatalf("a fixed run refused by the project's subscription list: %q %q %q", r, fix, c)
	}
}
