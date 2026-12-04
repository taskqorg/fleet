package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
)

// A dominant group, an empty Lead index, and an old unconfirmed YouTrack issue
// must each open exactly one Problem, including when another pass sees them.
func TestOperationsAnomalyRules(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	at := time.Now().UTC().Truncate(time.Hour).Add(-20 * time.Minute)
	setupDigestBot(t, e)
	lifecycleSQL(t, e, `INSERT INTO trigger(id, bot_id, project_id, revision, name, preset_id, text, when_kind, enabled)
		VALUES ('yt-fixture', $1, 'specq', 1, 'YouTrack', 'youtrack-project', '', 'manual', true)`, digestTestBot)
	lifecycleSQL(t, e, `INSERT INTO youtrack_binding(id, project_id, bot_id, instance, remote_project_id, remote_project_key,
		issue_ids, bot_user_id, reviewer_user_id, reviewer_person, token_sha256, started_ms, cursor_ms)
		VALUES ('yt-fixture','specq',$1,'youtrack.invalid','invented','YT','{}','bot','reviewer',$2,'invented',0,0)`,
		digestTestBot, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state, created_at, state_at, accepted_at) VALUES
		('just-completed','specq','Recent index task','completed',$2,$1,$1),
		('yt-stale','specq','Old inactive','completed',$2,$2,$2),
		('yt-closed','specq','Old externally resolved','cancelled',$2,$2,NULL),
		('yt-legacy','specq','Old confirmed acceptance','completed',$2,$2,$2),
		('yt-grace','specq','Within grace','cancelled',$3,$3,NULL),
		('yt-active','specq','Old but active','in_progress',$2,$2,NULL),
		('yt-cancelled','specq','Cancelled without resolution','cancelled',$2,$2,NULL)`,
		at.Add(-15*time.Minute), at.Add(-25*time.Hour), at.Add(-24*time.Hour))
	// A task can be accepted in the current window while its canonical Lead
	// milestone (the merge here) falls outside it.
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,verification_key,stage_since,proof)
		VALUES ('just-completed','specq','fixture',$1::timestamptz,jsonb_build_object('stage','merged','mergedAt',$1::timestamptz))`, at.Add(-9*time.Hour))
	lifecycleSQL(t, e, `INSERT INTO youtrack_task (instance, issue_id, binding_id, project_id, task_id, decision_ms,
		assignment_ms, assignment_authorized, issue_updated_ms, issue_resolved)
		SELECT 'youtrack.invalid', id, 'yt-fixture', 'specq', id, 0, 0, false, 0,
			CASE WHEN id = 'yt-closed' THEN true WHEN id = 'yt-cancelled' THEN false END
		FROM task WHERE id LIKE 'yt-%'`)
	lifecycleSQL(t, e, `INSERT INTO youtrack_comment_work (id, binding_id, issue_id, project_id, milestone, kind, confirmed_at)
		VALUES ('accepted-fixture','yt-fixture','yt-legacy','specq','accepted','accepted',$1)`, at)
	observe := func() operationsSignals {
		t.Helper()
		var signals operationsSignals
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			signals, err = readOperationsSignals(q, at, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return signals
	}
	lifecycleSQL(t, e, `INSERT INTO activity (at,kind,verb,outcome,section,subject,group_key,title)
		SELECT $1::timestamptz,'settings','ready','ok','system','fixture','b','runner' FROM generate_series(1,50)`, at)
	exactCount := observe()
	if len(exactCount.activity) != 1 || exactCount.activity[0].Total != 50 || exactCount.activity[0].Flood {
		t.Fatalf("50 rows alone should not trigger an activity flood: %+v", exactCount.activity)
	}
	lifecycleSQL(t, e, `INSERT INTO activity (at,kind,verb,outcome,section,subject,group_key,title)
		SELECT $1::timestamptz,'settings','ready','ok','system','fixture', grp, title
		FROM (VALUES ('a','provider-ready',51), ('c','runner',50), ('d','runner',53)) g(grp,title,n)
		CROSS JOIN LATERAL generate_series(1,n)`, at)
	before := observe()
	if len(before.activity) != 3 || before.activity[0].GroupKey != "d" || before.activity[1].Flood || before.activity[1].Total != 204 {
		t.Fatalf("strict 25%% ratio and top-three order: %+v", before.activity)
	}
	lifecycleSQL(t, e, `INSERT INTO activity (at,kind,verb,outcome,section,subject,group_key,title)
		SELECT $1::timestamptz,'settings','ready','ok','system','fixture','a','provider-ready' FROM generate_series(1,234)
		UNION ALL SELECT $2::timestamptz,'settings','ready','ok','system','fixture','old','expired' FROM generate_series(1,500)`,
		at, at.Add(-4*time.Hour))
	after := observe()
	if after.activity[0].N != 285 || after.activity[0].Total != 438 || !after.activity[0].Flood || after.indices.completed != 1 || after.youtrack != 2 {
		t.Fatalf("unexpected rule inputs: %+v", after)
	}
	want := []string{"activity-flood", "indices-coverage-gap", "youtrack-stale-open"}
	for range 2 {
		findings, err := digestStateRules(e.ctx, e.app)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(findings))
		for _, f := range findings {
			if f.Cause != digestCausePrefix+f.Rule {
				t.Errorf("incorrect cause %s", f.Cause)
			}
			got = append(got, f.Rule)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("rules = %v, want %v", got, want)
		}
	}
	var open, occurrences int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), sum(count) FROM problem
		WHERE state='open' AND source='digest-rules'`).Scan(&open, &occurrences); err != nil || open != 3 || occurrences != 3 {
		t.Fatalf("grouped upsert = %d problems, %d occurrences (%v)", open, occurrences, err)
	}

	// A normal Lead row clears the first branch of the rule. A separate spend
	// regression must still fire, and spend for the old completed task cannot mask it.
	lifecycleSQL(t, e, `INSERT INTO delivery_release(id,tag,payload,project_id)
		VALUES ('digest-release','digest-release',jsonb_build_object('target','head','uiOnSite',$1::timestamptz),'specq')`, at.Add(-time.Minute))
	lifecycleSQL(t, e, `INSERT INTO delivery_pr(id,number,payload,project_id)
		VALUES ('digest-pr',981,jsonb_build_object('url','fixture','mergeSha','head','opened',$1::timestamptz),'specq')`, at.Add(-14*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO task_site_release(task_id,project_id,pr_number,pr_url,merge_sha,head_sha,release_tag,release_target)
		VALUES ('just-completed','specq',981,'fixture','head','head','digest-release','head')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at) VALUES
		('digest-good','agent_run','succeeded','confirmed','specq','just-completed',$1,$2),
		('digest-gap','agent_run','succeeded','confirmed','specq','just-completed',$1,$3),
		('digest-old','agent_run','succeeded','confirmed','specq','yt-stale',$1,$2)`,
		at.Add(-12*time.Minute), at.Add(-2*time.Minute), at)
	lifecycleSQL(t, e, `UPDATE execution_spend SET cost_currency='USD',cost_unpriced=0,stale=false,payload=NULL,
		cost_value=CASE execution_id WHEN 'digest-good' THEN 8 WHEN 'digest-gap' THEN 2 ELSE 100 END
		WHERE execution_id LIKE 'digest-%'`)
	hasIndexGap := func(s operationsSignals) bool {
		return slices.ContainsFunc(s.findings(), func(f contract.Finding) bool { return f.Rule == "indices-coverage-gap" })
	}
	s := observe()
	if s.indices.covered != 1 || s.indices.usd != 10 || s.indices.unattributed != 2 || hasIndexGap(s) {
		t.Fatalf("exactly 20%% unattributed with Lead coverage: %+v", s.indices)
	}
	lifecycleSQL(t, e, `UPDATE execution_spend SET cost_value=3 WHERE execution_id='digest-gap'`)
	if s = observe(); !hasIndexGap(s) {
		t.Fatalf("more than 20%% unattributed with Lead coverage: %+v", s.indices)
	}
	lifecycleSQL(t, e, `UPDATE youtrack_binding SET disconnected=true WHERE id='yt-fixture'`)
	if s = observe(); s.youtrack != 0 {
		t.Fatalf("disconnected binding counted: %d", s.youtrack)
	}
}

const digestTestBot = "a1100000-1111-4222-8333-444444444444"

func setupDigestBot(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var out contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": digestTestBot, "projectId": "specq", "baseRevision": 0,
		"settings": doc{"name": "HAL0", "purpose": "Operations", "profileId": "pm",
			"duty": doc{"problems": doc{"system": true, "projects": []string{"specq"}}}}}, e.ownerHeaders(), &out)
}

// The third quiet wake starts the SLA. Identical reasons share one wake even
// with different task links, and an ordinary scheduled bot trigger sees the digest.
func TestOperationsStuckClusterWake(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	setupDigestBot(t, e)
	var trigger contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": newID(), "botId": digestTestBot, "baseRevision": 0, "presetId": "needs-you"}, e.ownerHeaders(), &trigger)
	e.opInto(t, "trigger_save", doc{"id": newID(), "botId": digestTestBot, "baseRevision": 0,
		"settings": doc{"name": "Flow watch", "when": "every", "everyMs": 60000, "enabled": true}}, e.ownerHeaders(), &trigger)
	now := time.Now()
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, fn); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	write(func(q *Request) error {
		for j, reason := range []string{"The previous run and session have different directing actors.", "THE PREVIOUS RUN AND SESSION HAVE DIFFERENT DIRECTING ACTORS", "The previous run and session have different   directing actors."} {
			id, err := problemRaiseID(q, "task-recovery", Problem{Cause: fmt.Sprintf("problem:fixture:%d", j), ProjectID: "specq",
				Text: fmt.Sprintf("Task %d is stuck", j), Data: struct {
					Reason string `json:"reason"`
				}{reason}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for range 3 {
			if err := recordProblemWake(q, ids, "", false); err != nil {
				return err
			}
		}
		return syncStuckProblemClusters(q, now.Add(3*time.Hour))
	})
	check := func(want int) {
		t.Helper()
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE source='stuck-cluster' AND state='open'`).Scan(&count); err != nil || count != want {
			t.Fatalf("open summaries = %d, want %d (%v)", count, want, err)
		}
	}
	check(0)
	lifecycleSQL(t, e, `UPDATE problem SET phase_at = now() - interval '5 hours' WHERE id = ANY($1::text[])`, ids)
	for range 2 {
		write(problemsWatch)
		check(1)
	}
	var summary string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE source='stuck-cluster' AND state='open'`).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	status, _ := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": summary, "close": "fixed"}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("manual summary close returned %d, want 409 while victims are stuck", status)
	}
	lifecycleSQL(t, e, `INSERT INTO activity (at,kind,verb,outcome,section,subject,group_key,title,project_id) VALUES
		(now(),'settings','ready','ok','system','fixture','accepted','visible activity','specq'),
		(now(),'settings','ready','ok','system','fixture','private','cross-project activity','desiign')`)
	if _, err := digestStateRules(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if err := triggerPass(e.ctx, e.app, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var batch, flow string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.text FROM message m JOIN session s ON s.id=m.session_id
		WHERE s.bot_id=$1 AND s.subject='problems'`, digestTestBot).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	if strings.Count(batch, "3 stuck Problems share") != 1 || strings.Contains(batch, "Task 0 is stuck") {
		t.Fatalf("expected one clustered wake: %s", batch)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.text FROM message m JOIN session s ON s.id=m.session_id
		JOIN trigger t ON t.id=$2 AND s.subject='trigger:'||t.id WHERE s.bot_id=$1`, digestTestBot, trigger.Trigger.Id).Scan(&flow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(flow, "Fleet operations digest") || !strings.Contains(flow, "Stuck: 1 clusters, 3 victims") ||
		!strings.Contains(flow, "Stale YouTrack: 0") || !strings.Contains(flow, "visible activity") ||
		strings.Contains(flow, "cross-project activity") {
		t.Fatalf("missing digest from Flow watch: %s", flow)
	}
	write(func(q *Request) error { return problemsCloseIDs(q, ids, "fixed") })
	for range problemCleanRuns {
		write(problemsWatch)
	}
	check(0)
}

func TestOperationsDigestByteBudget(t *testing.T) {
	long := strings.Repeat("実", 400)
	s := operationsSignals{
		youtrack: 12,
		activity: slices.Repeat([]db.RulesActivityGroupsRow{{Kind: long, GroupKey: long, Title: long, N: 100}}, 3),
		clusters: slices.Repeat([]db.ProblemStuckClustersRow{{Project: long, Source: long, Reason: long, Victims: 2, Examples: []int64{123, 456}}}, 100),
	}
	got := s.digest()
	if !utf8.ValidString(got) || len(got) >= 1000 || !strings.Contains(got, "more clusters") ||
		!strings.Contains(got, "Stuck: 100 clusters, 200 victims") || strings.Count(got, "×100") != 3 ||
		!strings.Contains(got, "Stale YouTrack: 12") || !strings.Contains(got, "Lead coverage unknown") {
		t.Fatalf("digest (%d bytes): %s", len(got), got)
	}
}
