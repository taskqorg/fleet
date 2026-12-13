package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestFlowReceiptRatesContract(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,host_id,started_at,ended_at,problem,data) VALUES
		('ok','agent_run','succeeded','confirmed','specq','mac','2026-12-07 23:00Z','2026-12-08 00:00Z',NULL,'{}'),
		('real-stop','agent_run','cancelled','confirmed','specq','mac','2026-12-07 23:00Z','2026-12-08 01:00Z',NULL,'{}'),
		('lost','agent_run','failed','unconfirmed','specq','mac','2026-12-07 23:00Z','2026-12-08 01:10Z','unknown:abandoned',
		 '{"error":"abandoned: reconciled (process_closed_no_receipt): lost"}'),
		('restored','agent_run','succeeded','confirmed','specq','mac','2026-12-07 23:00Z',NULL,NULL,
		 '{"receiptRestoredAt":1,"abandonedAt":"2026-12-08T01:12:00Z","abandonedWithoutReceipt":true}'),
		('restored-other-day','agent_run','succeeded','confirmed','specq','mac','2026-12-07 23:00Z','2026-12-09 00:01Z',NULL,
		 '{"receiptRestoredAt":1,"abandonedAt":"2026-12-08T01:14:00Z"}'),
		('discarded','agent_run','cancelled','confirmed','specq','mac','2026-12-07 23:00Z','2026-12-08 01:20Z',NULL,
		 '{"error":"mentions process_closed_no_receipt in another message"}'),
		('no-start','agent_run','failed','confirmed','specq','mac',NULL,'2026-12-08 01:30Z',NULL,'{}'),
		('open','agent_run','running','confirmed','specq','mac','2026-12-08 01:00Z',NULL,NULL,'{}'),
		('next-day','agent_run','failed','confirmed','specq','linux','2026-12-08 23:00Z','2026-12-09 00:00Z',NULL,'{}'),
		('end-boundary','agent_run','failed','confirmed','specq','linux','2026-12-09 23:00Z','2026-12-10 00:00Z',NULL,'{}'),
		('other','agent_run','succeeded','confirmed','fleet','linux','2026-12-08 01:00Z','2026-12-08 02:00Z',NULL,'{}'),
		('wrapper','pipeline_run','failed','confirmed','specq','mac','2026-12-08 01:00Z','2026-12-08 02:00Z',NULL,'{}')`)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,handed_out,stop_detail) VALUES
		('ok-start','ok','mac','specq','start','completed',true,NULL),
		('ok-stop','ok','mac','specq','stop','stopped',true,NULL),
		('real-stop-receipt','real-stop','mac','specq','stop','stopped',true,NULL),
		('lost-late-start','lost','mac','specq','start','completed',true,NULL),
		('restored-start','restored','mac','specq','start','completed',true,NULL),
		('restored-other-start','restored-other-day','mac','specq','start','completed',true,NULL),
		('discarded-start','discarded','mac','specq','start','stopped',true,'cancelled by coordinator'),
		('discarded-control','discarded','mac','specq','steer','completed',true,NULL),
		('next-day-start','next-day','linux','specq','start','failed',true,NULL),
		('other-start','other','linux','fleet','start','completed',true,NULL)`)
	lifecycleSQL(t, e, `INSERT INTO person_grant (email,object_kind,object_id) VALUES ('member@trial.test','project','specq')
		ON CONFLICT DO NOTHING`)
	headers := e.ownerHeaders()
	headers["X-Fleet-Person"] = "member@trial.test"
	args := doc{"from": "2026-12-07T19:00:00-05:00", "until": "2026-12-10T00:00:00Z", "projectId": "specq"}
	path := "/api/ops/flow_receipt_rates"
	code, body := e.callJSON(t, "POST", path, args, headers)
	want := `{"rows":[{"confirmed":2,"day":"2026-12-08","ended":6,"hostId":"mac","rate":0.3333333333333333,"relabelled":2,"restored":2},{"confirmed":1,"day":"2026-12-09","ended":1,"hostId":"linux","rate":1,"relabelled":0,"restored":0}]}`
	if got := string(jsonBytes(body)); code != 200 || got != want {
		t.Fatalf("project receipt rates: %d %s", code, got)
	}
	args["projectId"] = "fleet"
	if code, _ := e.callJSON(t, "POST", path, args, headers); code != 404 {
		t.Fatalf("ungranted project receipt rates: %d", code)
	}
	delete(args, "projectId")
	if code, _ := e.callJSON(t, "POST", path, args, headers); code != 403 {
		t.Fatalf("system receipt rates without full access: %d", code)
	}
	args["from"] = args["until"]
	if code, _ := e.callJSON(t, "POST", path, args, e.ownerHeaders()); code != 400 {
		t.Fatalf("empty time range: %d", code)
	}
	args["until"] = "2026-12-11T00:00:00Z"
	if code, body := e.callJSON(t, "POST", path, args, e.ownerHeaders()); code != 200 || string(jsonBytes(body)) != `{"rows":[{"confirmed":0,"day":"2026-12-10","ended":1,"hostId":"linux","rate":0,"relabelled":0,"restored":0}]}` {
		t.Fatalf("system receipt rates: %d %v", code, body)
	}
	args["from"] = "2026-12-10T01:00:00Z"
	if code, body := e.callJSON(t, "POST", path, args, e.ownerHeaders()); code != 200 || string(jsonBytes(body)) != `{"rows":[]}` {
		t.Fatalf("empty receipt rates: %d %v", code, body)
	}
}

func TestFlowReceiptSummary(t *testing.T) {
	for _, tc := range []struct {
		signals operationsSignals
		want    string
	}{
		{operationsSignals{}, "receipts unknown"},
		{operationsSignals{receiptsKnown: true}, "no ended runs for receipt rate"},
		{operationsSignals{receiptsKnown: true, receipts: []db.RulesFlowReceiptRatesRow{
			{Ended: 9, Confirmed: 8, Relabelled: 1}, {Ended: 1, Relabelled: 1, Restored: 1},
		}}, "receipts 8/10 (80.0%), 2 relabelled, 1 restored late"},
	} {
		if got := tc.signals.receiptSummary(); got != tc.want {
			t.Errorf("receipt summary = %q, want %q", got, tc.want)
		}
	}
}

// The flow rules read task, run and question state as it is: idle agents with open work, time spent waiting,
// failed tasks nobody touched and questions left to a person each raise one finding, and a quiet fleet raises none.
func TestOperationsFlowRules(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	at := time.Now().UTC().Truncate(time.Hour).Add(-20 * time.Minute)
	observe := func(project *string) operationsSignals {
		t.Helper()
		var signals operationsSignals
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			signals, err = readOperationsSignals(q, at, project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return signals
	}
	rules := func(s operationsSignals) []string {
		var out []string
		for _, f := range flowFindings(s.flow) {
			out = append(out, f.rule)
		}
		return out
	}
	if got := rules(observe(nil)); len(got) != 0 {
		t.Fatalf("empty fleet raised %v", got)
	}
	// Five tasks closed now after 10 hours each, with one hour of agent run each: 90% waiting.
	// Seven failed tasks; six await triage (below). Three tasks in progress and no run in the last 3 hours.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, created_at, state_at, accepted_at)
		SELECT 'done-'||n, 'specq', 'Closed', 'completed'::task_state, $1::timestamptz - interval '10 hours', $1, $1 FROM generate_series(1,5) n
		UNION ALL SELECT 'failed-'||n, 'specq', 'Failed', 'failed'::task_state, $1::timestamptz - interval '3 days',
			$1::timestamptz - interval '25 hours', NULL FROM generate_series(1,7) n
		UNION ALL SELECT 'active-'||n, 'specq', 'Active', 'in_progress'::task_state, $1::timestamptz - interval '5 hours', $1::timestamptz - interval '5 hours', NULL FROM generate_series(1,3) n`, at)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
		SELECT 'run-'||n, 'agent_run'::execution_kind, 'succeeded'::execution_state, 'confirmed'::observation, 'specq', 'done-'||n,
			$1::timestamptz - interval '9 hours', $1::timestamptz - interval '8 hours' FROM generate_series(1,5) n
		UNION ALL SELECT 'overlap-1', 'agent_run'::execution_kind, 'succeeded'::execution_state, 'confirmed'::observation, 'specq', 'done-1',
			$1::timestamptz - interval '9 hours', $1::timestamptz - interval '8 hours 30 minutes'
		UNION ALL SELECT 'week-'||n, 'agent_run'::execution_kind, 'succeeded'::execution_state, 'confirmed'::observation, 'specq', 'failed-1',
			$1::timestamptz - interval '3 days', $1::timestamptz - interval '3 days' + interval '20 hours' FROM generate_series(1,7) n`, at)
	// Open runs nobody ended add no time: one last confirmed 12 days ago ends before the 7-day window,
	// and one confirmed before its start has no length.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,last_seen_at) VALUES
		('stale-open','agent_run','running','confirmed','specq','failed-1',$1::timestamptz - interval '14 days',$1::timestamptz - interval '12 days'),
		('seen-before-start','agent_run','running','confirmed','specq','failed-1',$1::timestamptz - interval '2 days',$1::timestamptz - interval '3 days')`, at)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, text, asked_at, state, addressed_to) VALUES
		('q-old','acceptance','specq','active-1','Accept?',$1::timestamptz - interval '6 hours','open',NULL),
		('q-new','acceptance','specq','active-2','Accept?',$1::timestamptz - interval '1 hour','open',NULL),
		('q-bot','operator_decision','specq','active-3','Decide?',$1::timestamptz - interval '9 hours','open','bot:pm'),
		('q-done','acceptance','specq','done-1','Accept?',$1::timestamptz - interval '9 hours','answered',NULL)`, at)
	// Six failed tasks await triage, five of them for over 24 hours; a bot-addressed decision is not a question to a person.
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, text, asked_at, state, addressed_to, data)
		SELECT 'triage-'||n, 'operator_decision', 'specq', 'failed-'||n, 'Failed', $1::timestamptz - CASE WHEN n = 6 THEN interval '1 hour' ELSE interval '25 hours' END,
			'open', 'bot:pm', '{"taskFailureTriage":{}}'::jsonb FROM generate_series(1,6) n`, at)

	// Per-project thresholds: two waiting tasks are too few, and three tasks at exactly 75% do not count.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, created_at, state_at, accepted_at)
		SELECT 'few-'||n, 'few', 'Closed', 'completed'::task_state, $1::timestamptz - interval '10 hours', $1, $1 FROM generate_series(1,2) n
		UNION ALL SELECT 'edge-'||n, 'edge', 'Closed', 'completed'::task_state, $1::timestamptz - interval '4 hours', $1, $1 FROM generate_series(1,3) n`, at)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
		SELECT 'edge-run-'||n, 'agent_run'::execution_kind, 'succeeded'::execution_state, 'confirmed'::observation, 'edge', 'edge-'||n,
			$1::timestamptz - interval '4 hours', $1::timestamptz - interval '3 hours' FROM generate_series(1,3) n`, at)

	s := observe(nil)
	f := s.flow
	if f.ClosedDay != 10 || f.ClosedWaitShare != 0.9 || f.WaitProjects != 1 || f.WaitWorstShare != 0.9 || f.Active != 3 || f.Failed != 6 ||
		f.FailedStale != 5 || f.Asked != 2 || f.AskedStale != 1 || f.AskedOldestSecs != 6*3600 ||
		f.RunSecs3h != 0 || f.RunSecsDay != 8.5*3600 || f.RunSecsWeek != 7*20*3600 {
		t.Fatalf("flow inputs: %+v", f)
	}
	want := []string{flowIdleRule, flowSlowdownRule, flowWaitShareRule, flowFailedRule, flowOwnerWaitRule}
	if got := rules(s); !slices.Equal(got, want) {
		t.Fatalf("rules = %v, want %v", got, want)
	}
	digest := s.digest()
	if !strings.Contains(digest, "Flow 24h: agents 8.5h (7d avg 20.0h), closed 10 (7d avg 0.0), median wait share 90%, open 3, failed untriaged 6 (5 over 24h), questions over 4h 1") {
		t.Fatalf("digest: %s", digest)
	}
	other := "other"
	if got := observe(&other); got.flow != (db.RulesFlowRow{ClosedWaitShare: -1, WaitWorstShare: -1}) {
		t.Fatalf("another project's flow: %+v", got.flow)
	}

	// Non-trend findings become Problems with auto-linked held tasks; trend rules (flow-slowdown, flow-wait-share)
	// stay in the digest line and findings without opening Problems (D1).
	findings, err := digestStateRules(e.ctx, e.app, at)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		if strings.HasPrefix(f.Rule, "flow-") {
			got = append(got, f.Rule)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("finding rules = %v, want %v", got, want)
	}
	var critical, normal, trendProblems, linkedHeld int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		count(*) FILTER (WHERE severity='critical'),
		count(*) FILTER (WHERE severity='normal'),
		count(*) FILTER (WHERE rule IN ('flow-slowdown','flow-wait-share')),
		count(*) FILTER (WHERE work <> '' AND phase = 'watching' AND wake_reason IS NULL)
		FROM problem WHERE state='open' AND source='digest-rules' AND rule LIKE 'flow-%'`).
		Scan(&critical, &normal, &trendProblems, &linkedHeld); err != nil || critical != 1 || normal != 2 || trendProblems != 0 || linkedHeld != 3 {
		t.Fatalf("flow Problems: critical=%d normal=%d trend=%d linkedHeld=%d (%v)", critical, normal, trendProblems, linkedHeld, err)
	}
	// An unknown flow keeps the flow Problems open however many passes miss them; a known clean flow closes them.
	sync := func(passes int, flowKnown bool, want int) {
		t.Helper()
		for range passes {
			if err := e.app.store.Write(e.ctx, nil, []string{"problems:rules"}, func(q *Request) error {
				return digestProblemsSync(q, nil, flowKnown, true, false)
			}); err != nil {
				t.Fatal(err)
			}
		}
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
			WHERE state='open' AND source='digest-rules' AND rule LIKE 'flow-%'`).Scan(&open); err != nil || open != want {
			t.Fatalf("flow known %v: %d open flow Problems, want %d (%v)", flowKnown, open, want, err)
		}
	}
	sync(1, true, 3)
	sync(problemCleanRuns, false, 3)
	sync(1, true, 3)
	sync(1, true, 0)

	// A run in the last 3 hours ends the idle finding; thresholds are strict.
	// An open run counts while its host confirms it: one never seen again adds 10 minutes, a confirmed one ends the idle finding.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
		VALUES ('recent','agent_run','running','confirmed','specq','active-1',$1::timestamptz - interval '1 hour',NULL)`, at)
	if got := observe(nil); got.flow.RunSecs3h != 600 || !slices.Contains(rules(got), flowIdleRule) {
		t.Fatalf("an unconfirmed open run: %+v", got.flow)
	}
	// A run still preparing has no start and adds no time; while its host confirms it the fleet is not idle.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,last_seen_at)
		VALUES ('preparing','agent_run','preparing','confirmed','specq','active-2',$1::timestamptz - interval '1 minute')`, at)
	if got := observe(nil); got.flow.RunSecs3h != 600 || got.flow.LiveRuns != 1 || slices.Contains(rules(got), flowIdleRule) {
		t.Fatalf("a confirmed preparing run: %+v", got.flow)
	}
	lifecycleSQL(t, e, `UPDATE execution SET last_seen_at = $1::timestamptz - interval '11 minutes' WHERE id = 'preparing'`, at)
	if got := observe(nil); got.flow.LiveRuns != 0 || !slices.Contains(rules(got), flowIdleRule) {
		t.Fatalf("a preparing run not confirmed for 11 minutes: %+v", got.flow)
	}
	lifecycleSQL(t, e, `UPDATE execution SET last_seen_at = $1 WHERE id = 'recent'`, at)
	if got := rules(observe(nil)); slices.Contains(got, flowIdleRule) || !slices.Contains(got, flowSlowdownRule) {
		t.Fatalf("after a 1h run: %v", got)
	}
	// A closed task's open confirmed run counts as run time up to its cap: 2 of 4 hours here.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, created_at, state_at, accepted_at)
		SELECT 'open-'||n, 'open', 'Closed', 'completed'::task_state, $1::timestamptz - interval '4 hours', $1, $1 FROM generate_series(1,3) n`, at)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,last_seen_at)
		SELECT 'open-run-'||n, 'agent_run'::execution_kind, 'running'::execution_state, 'confirmed'::observation, 'open', 'open-'||n,
			$1::timestamptz - interval '4 hours', $1::timestamptz - interval '2 hours 10 minutes' FROM generate_series(1,3) n`, at)
	open := "open"
	if got := observe(&open).flow; got.ClosedDay != 3 || got.ClosedWaitShare != 0.5 || got.WaitProjects != 0 || got.RunSecsDay != 3*2*3600 {
		t.Fatalf("closed tasks with open runs: %+v", got)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='unconfirmed', ended_at=$1,
		started_at=$1::timestamptz - interval '5 hours', last_seen_at=$1::timestamptz - interval '4 hours'
		WHERE id='recent'`, at)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		flow, err := q.db().RulesFlow(q.ctx(), db.RulesFlowParams{
			ObservedAt: tstz(at), ObservedOnly: true, ProjectID: ptr("specq"),
		})
		if err == nil && flow.RunSecs3h != 0 {
			t.Errorf("Live recent work counts silence after the last report: %v seconds", flow.RunSecs3h)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := flowFindings(db.RulesFlowRow{ClosedDay: 5, ClosedWaitShare: 0.75, WaitWorstShare: 0.75, FailedStale: 4, Active: 2}); len(got) != 0 {
		t.Fatalf("at the thresholds: %+v", got)
	}
	if got := flowFindings(db.RulesFlowRow{Active: 3, LiveRuns: 1}); len(got) != 0 {
		t.Fatalf("idle with a live run: %+v", got)
	}
}
