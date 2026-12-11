package main

import (
	"errors"
	"slices"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestBalanceWindowsLoginCoverage(t *testing.T) {
	e := openTestCoordinator(t, false)
	const primary, secondary, windows = "fixture-primary", "fixture-secondary", "windows"
	key := coverageKey{windows, "codex"}
	e.registerHost(t, windows)
	lifecycleSQL(t, e, `INSERT INTO host_observation (id, holder, last_seen_at, payload)
		VALUES ('windows', $1, now(), '{"platform":"win32","capabilities":["codex"]}')`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
		($1,$1,'codex',$3,'all',$4),($2,$2,'codex',$3,'all','{"bindings":[]}')`, primary, secondary, testOwnerEmail,
		jsonBytes(doc{"bindings": []doc{{"hostId": windows, "binding": primary, "readiness": "ready"}}}))
	lifecycleSQL(t, e, `INSERT INTO account_catalogue(id,host_id,harness,payload) VALUES ('windows-catalogue','windows','codex',$1)`,
		jsonBytes(doc{"bindings": []doc{{"name": primary, "executable": "/invented/codex"}, {"name": secondary, "executable": "/invented/codex"}}}))
	reset := time.Now().Add(time.Hour).UnixMilli()
	setQuota := func(id string, pct int) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO limit_reading_latest(account_id,period,scope,event_seq,updated_at,payload)
			VALUES ($1,'weekly','fleet',1,now(),jsonb_build_object('period','weekly','pct',$2::int,'resetsAt',$3::bigint))
			ON CONFLICT (account_id,period,scope) DO UPDATE SET payload=excluded.payload`, id, pct, reset)
	}
	setQuota(primary, 96)
	setQuota(secondary, 30)

	var preview contract.BalanceSetReply
	e.opInto(t, "balance_set", doc{"item": doc{"kind": "subscription", "id": primary}, "field": "intake", "value": "out", "dryRun": true},
		e.ownerHeaders(), &preview)
	if got := deref(preview.Warning); got != "windows loses its only usable Codex login" {
		t.Fatalf("dry-run warning = %q", got)
	}
	if preview.ChangeId != nil {
		t.Fatal("dry run recorded a change")
	}
	setIntake := func(intake string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE managed_account SET intake=$2 WHERE id=$1`, primary, intake)
	}
	setReady := func(ready bool) {
		t.Helper()
		var bindings []doc
		if ready {
			bindings = []doc{{"hostId": windows, "binding": secondary, "readiness": "ready"}}
		}
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=$2 WHERE id=$1`, secondary, jsonBytes(doc{"bindings": bindings}))
	}
	first := map[string]time.Time{}
	clock := time.Now()
	check := func(advance time.Duration, wantOpen bool) {
		t.Helper()
		clock = clock.Add(advance)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			k, err := loadDispatchContext(q, e.ctx)
			if err != nil {
				return err
			}
			coverage, err := measureLoginCoverage(q, k, clock.UnixMilli(), true)
			if err != nil {
				return err
			}
			first, err = syncLoginCoverage(q, coverage, first, clock)
			if err != nil {
				return err
			}
			open, err := q.db().ProblemIsOpen(q.ctx(), key.cause())
			if err == nil && open != wantOpen {
				t.Fatalf("problem open = %t, want %t; coverage = %+v", open, wantOpen, coverage[key])
			}
			if err != nil || !open {
				return err
			}
			p, err := q.db().ProblemOpenGet(q.ctx(), key.cause())
			if err == nil && (jsonPathString(p.Data, "accountId") != secondary || jsonPathString(p.Data, "signInLabel") != "Sign in on windows") {
				t.Fatalf("Problem sign-in target: %+v", p)
			}
			if err == nil {
				_, options := loginCoverageDecision(p)
				if len(options) != 2 || options[1] != coverageWaitOption {
					t.Fatalf("coverage with a future reset did not offer snooze: %v", options)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		restore func()
	}{
		{"secondary becomes ready", func() { setReady(true) }},
		{"primary intake returns", func() { setIntake("all") }},
		{"no subscription with capacity", func() { setQuota(secondary, 100) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setReady(false)
			setIntake("paused")
			setQuota(secondary, 30)
			if tc.name == "no subscription with capacity" {
				tc.restore()
				check(0, false)
				check(10*time.Minute, false)
				return
			}
			check(0, false)
			check(9*time.Minute, false)
			check(time.Minute, true)
			tc.restore()
			check(time.Minute, true)
			check(time.Minute, false)
		})
	}
}

func TestCoverageExpiresDeliveredResetChoice(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id, question = "fixture-coverage-problem", "fixture-coverage-question"
	reset := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,state,options,data)
		VALUES ($1,'operator_decision','Sign in or wait','open',$2,$3)`, question,
		jsonBytes([]string{"Sign in on windows", coverageWaitOption}), jsonBytes(workStallDecision{ProblemID: id, CoverageResetAt: reset.UnixMilli()}))
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,state,phase,question_id)
		VALUES ($1, 'problem:coverage:windows:codex', $2, $2, 'Coverage lost', 'open', 'escalated', $3)`, id, loginCoverageSource, question)
	for _, tc := range []struct {
		at       time.Time
		state    string
		phase    string
		question string
	}{
		{reset.Add(-time.Millisecond), "open", "escalated", question},
		{reset, "withdrawn", "new", ""},
	} {
		err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			if err := expireLoginCoverageQuestion(q, id, tc.at); err != nil {
				return err
			}
			p, err := q.db().ProblemGet(q.ctx(), id)
			if err != nil {
				return err
			}
			row, err := q.db().TaskQuestion(q.ctx(), question)
			if err == nil && (string(row.State) != tc.state || p.Phase != tc.phase || deref(p.QuestionID) != tc.question) {
				t.Fatalf("reset boundary left question %s, Problem phase %s and link %s", row.State, p.Phase, deref(p.QuestionID))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestCoverageKeepsDeliveredResetTerms(t *testing.T) {
	e := openTestCoordinator(t, false)
	const id, old, replacement = "fixture-coverage-problem", "fixture-coverage-old", "fixture-coverage-new"
	const cause, signIn = "problem:coverage:windows:codex", "Sign in on windows"
	now := time.Now()
	reset := now.Add(-time.Hour).UnixMilli()
	options := jsonBytes([]string{signIn, coverageWaitOption})
	decision := func(at int64) []byte {
		return jsonBytes(workStallDecision{ProblemID: id, CoverageResetAt: at})
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,state,cause,options,data)
		VALUES ($1,'operator_decision','Sign in or wait','open',$2,$3,$4)`, old, cause, options, decision(reset))
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,state,phase,question_id)
		VALUES ($1,$2,$3,$3,'Coverage lost','open','escalated',$4)`, id, cause, loginCoverageSource, old)
	answer := contract.QuestionAnswerRequest{QuestionId: old, Answer: coverageWaitOption}
	if status, _ := e.callJSON(t, "POST", "/api/ops/question_answer", answer, e.ownerHeaders()); status != 409 {
		t.Fatalf("Answer to an expired open card returned %d", status)
	}
	later := now.Add(time.Hour).UnixMilli()
	err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		rows, err := questionRows(q, db.TaskQuestionsParams{ID: ptr(old)}, nil, nil, true)
		if err != nil {
			return err
		}
		if len(rows) != 1 || !slices.Equal(tgChoices(rows[0].Options), []string{signIn}) {
			t.Fatalf("Duty read must hide the expired choice before the scan: %+v", rows)
		}
		spec, err := telegramRoomCardSpec(q, old, "en", true)
		if err != nil {
			return err
		}
		if len(spec.Options) != 1 || spec.Options[0].Value != signIn {
			t.Fatalf("Telegram must offer only sign-in: %+v", spec.Options)
		}
		p, err := q.db().ProblemGet(q.ctx(), id)
		if err != nil {
			return err
		}
		_, err = createProblemDecision(q, p, questionAsk{Options: options, Data: decision(later)}, "")
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code != 409 {
			t.Fatalf("A same-options escalation should reject a changed deadline: %v", err)
		}
		return expireLoginCoverageQuestion(q, id, now)
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,state,cause,options,data)
		VALUES ($1,'operator_decision','Sign in or wait','open',$2,$3,$4)`, replacement, cause, options, decision(later))
	if status, _ := e.callJSON(t, "POST", "/api/ops/question_answer", answer, e.ownerHeaders()); status != 409 {
		t.Fatalf("Answer to a replaced expired card returned %d", status)
	}
	err = e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		next, err := resolveQuestionForAnswer(q, replacement)
		if err != nil || next.State != db.QuestionStateOpen {
			t.Fatalf("Replacement is not open: %s, %v", next.State, err)
		}
		got, err := resolveQuestionForAnswer(q, old)
		if err == nil && (got.ID != old || got.State != db.QuestionStateWithdrawn) {
			t.Fatalf("Expired answer redirected to the next deadline: %s (%s)", got.ID, got.State)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCoverageTelegramDeliversAfterReset(t *testing.T) {
	e := openTestCoordinator(t, false)
	const prior, replacement, session = "fixture-coverage-sent", "fixture-coverage-replacement", "fixture-coverage-session"
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id) VALUES ($1,'fleet')`, session)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,class,text,state,project_id,session_id,data)
		VALUES ($1,'operator_decision','owner_decision','Past reset','withdrawn','fleet',$3,
		  '{"problemId":"fixture-coverage-problem","withdrawal":{"reason":"coverage-reset"}}'),
		($2,'operator_decision','owner_decision','Next reset','open','fleet',$3,
		  '{"problemId":"fixture-coverage-problem","escalation":"only-you"}')`, prior, replacement, session)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state)
		VALUES ('qp:' || $1,1001,'text','Past reset','sent')`, prior)

	check := func(bound bool) {
		t.Helper()
		err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			gate, err := telegramProblemAlertGate(q, replacement)
			if err != nil || gate != "allow" {
				t.Fatalf("Send gate for replacement was %q: %v", gate, err)
			}
			if bound {
				rows, err := q.db().TelegramQuestionsToPush(q.ctx())
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(rows, func(row db.TelegramQuestionsToPushRow) bool { return row.ID == replacement }) {
					t.Fatal("Room delivery suppressed the new reset choice")
				}
			} else {
				rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(rows, func(row db.TelegramPrivateDecisionsRow) bool { return row.ID == replacement }) {
					t.Fatal("Private delivery suppressed the new reset choice")
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,kind) VALUES ('fixture-coverage-room',1001,'private')`)
	lifecycleSQL(t, e, `INSERT INTO telegram_work(id,room_id,session_id,title,created_by)
		VALUES ('fixture-coverage-work','fixture-coverage-room',$1,'Coverage',$2)`, session, testOwnerEmail)
	check(true)
}
