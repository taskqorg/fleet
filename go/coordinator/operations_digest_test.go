package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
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
		findings, err := digestStateRules(e.ctx, e.app, at)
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

// An index alert needs to explain the observation that opened it after the
// completion cohort changes, through the same read used by operators.
func TestOperationsIndexCoverageEvidenceSurvivesWindowRoll(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	at := time.Date(2026, 12, 5, 10, 35, 0, 123456000, time.UTC)
	from := at.Add(-6 * time.Hour)
	earlierSite, recentDone := from.Add(-time.Hour), at.Add(-10*time.Minute)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,created_at,state_at,accepted_at) VALUES
		('older-site','fleet','Private fixture title','completed',$1,$2,$2),
		('recent-done','fleet','Recent completion','completed',$1,$3,$3)`,
		earlierSite.Add(-time.Hour), from.Add(time.Minute), recentDone)
	var olderCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id='older-site'`).Scan(&olderCode); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO delivery_pr(id,number,project_id,payload)
		VALUES ('fixture-pr',981,'fleet','{"url":"invented-pr","mergeSha":"invented-merge"}')`)
	lifecycleSQL(t, e, `INSERT INTO delivery_release(id,tag,project_id,payload) VALUES
		('old-site','old-site','fleet',jsonb_build_object('target','old-target','uiOnSite',$1::timestamptz)),
		('new-site','new-site','fleet',jsonb_build_object('target','new-target','uiOnSite',$2::timestamptz))`,
		earlierSite, from.Add(2*time.Minute))
	lifecycleSQL(t, e, `INSERT INTO task_site_release(task_id,project_id,pr_number,pr_url,merge_sha,head_sha,release_tag,release_target) VALUES
		('older-site','fleet',981,'invented-pr','invented-merge','invented-head','old-site','old-target'),
		('older-site','fleet',981,'invented-pr','invented-merge','invented-head','new-site','new-target')`)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at) VALUES
		('evidence-delivered','agent_run','succeeded','confirmed','fleet','recent-done',$2,$3),
		('evidence-unattributed','agent_run','succeeded','confirmed','fleet','recent-done',$3,$4),
		('evidence-cross-hour','agent_run','succeeded','confirmed','fleet','recent-done',$1,$2),
		('evidence-unpriced','agent_run','succeeded','confirmed','fleet','recent-done',$2,$3)`,
		at.Add(-45*time.Minute), at.Add(-20*time.Minute), recentDone, at.Add(-time.Minute))
	lifecycleSQL(t, e, `UPDATE execution_spend SET cost_currency='USD', stale=false, payload=NULL,
		cost_unpriced=CASE WHEN execution_id='evidence-unpriced' THEN 1 ELSE 0 END,
		cost_value=CASE execution_id WHEN 'evidence-delivered' THEN 7 WHEN 'evidence-unattributed' THEN 3
			WHEN 'evidence-cross-hour' THEN 12 END WHERE execution_id LIKE 'evidence-%'`)
	hour := at.Truncate(time.Hour)
	lifecycleSQL(t, e, `INSERT INTO delivery_history_state(id,project_id,backfilled,installs_from,refreshed_at)
		VALUES ('delivery-history','fleet',true,$1,$2)`, hour.Add(-time.Hour).Format(time.RFC3339), hour.Format(time.RFC3339))
	lifecycleSQL(t, e, `INSERT INTO delivery_site_observation(first_seen,last_seen,covered_from,coordinator_version,ui_version,project_id)
		VALUES ($1,$2,$1,'1','1','fleet')`, hour.Add(-time.Hour), hour)

	pass := func(asOf time.Time) {
		t.Helper()
		if _, err := digestStateRules(e.ctx, e.app, asOf); err != nil {
			t.Fatal(err)
		}
	}
	get := func(request doc) (contract.ProblemRow, ruleProblemData) {
		t.Helper()
		var out contract.ProblemGetReply
		e.opInto(t, "problem_get", request, e.ownerHeaders(), &out)
		var data ruleProblemData
		if err := json.Unmarshal(out.Problem.Data, &data); err != nil {
			t.Fatal(err)
		}
		return out.Problem, data
	}
	pass(at)
	problem, data := get(doc{"cause": digestCausePrefix + indexCoverageRule})
	first := data.IndexCoverageFirst
	if first == nil || !first.AsOf.Equal(at) || !first.From.Equal(from) || first.Scope != "system" ||
		!first.WasteFrom.Equal(from.Truncate(time.Hour)) || !first.WasteTo.Equal(hour.Add(time.Hour)) ||
		first.Completed != 2 || first.LeadCovered != 1 || first.LeadRows != 1 ||
		first.LeadExclusions["on_site"]["before_window"] != 1 || len(first.LeadExamples) != 1 {
		t.Fatalf("first Lead observation: %+v", first)
	}
	example := first.LeadExamples[0]
	if deref(example.TaskCode) != olderCode || !example.CompletedAt.Equal(from.Add(time.Minute)) ||
		!example.MilestoneAt.Equal(earlierSite) || example.Reason != "before_window" {
		t.Fatalf("earlier canonical site milestone: %+v", example)
	}
	if first.KnownUSD != 10 || first.UnattributedUSD != 3 || !first.Partial || len(first.WasteHours) != 2 {
		t.Fatalf("Waste totals: %+v", first)
	}
	previous, current := first.WasteHours[0], first.WasteHours[1]
	if previous.KnownUSD != 0 || previous.TimingOrAllocationGapRunHours != 1 || previous.PricingGapRunHours != 0 || previous.ReleaseCoverageGap != "" ||
		current.KnownUSD != 10 || current.UnattributedUSD != 3 || current.UnattributedRunHours != 1 ||
		current.PricingGapRunHours != 1 || current.TimingOrAllocationGapRunHours != 1 || current.ReleaseCoverageGap == "" {
		t.Fatalf("Waste gap distinctions: %+v", first.WasteHours)
	}

	pass(at.Add(2 * time.Minute)) // The older completion rolls out while the Waste threshold still fires.
	refreshed, data := get(doc{"id": problem.Code})
	latest := data.IndexCoverage
	if refreshed.Count != problem.Count || !bytes.Equal(jsonBytes(first), jsonBytes(data.IndexCoverageFirst)) ||
		latest == nil || !latest.AsOf.Equal(at.Add(2*time.Minute)) || latest.Completed != 1 || len(latest.LeadExamples) != 0 {
		t.Fatalf("rolling observation replaced the first snapshot or failed to refresh: %+v", data)
	}
	for range problemCleanRuns {
		pass(at.Add(7 * time.Hour))
	}
	closed, closedData := get(doc{"id": problem.Code})
	if closed.State != "closed" || !bytes.Equal(jsonBytes(data), jsonBytes(closedData)) {
		t.Fatalf("closed Problem lost evidence: %s, %s", closed.State, closed.Data)
	}
	for _, private := range []string{"Private fixture title", "invented-pr", "evidence-cross-hour"} {
		if bytes.Contains(closed.Data, []byte(private)) {
			t.Fatalf("retained evidence leaked %q", private)
		}
	}

	// An architect with project access may read the system summary. The
	// cross-project task codes are governed by full system findings access.
	var roster contract.PeopleSetReply
	e.opInto(t, "people_set", doc{"people": []doc{
		{"email": testOwnerEmail, "name": "Owner", "roles": []string{"operator", "architect"}, "owner": true},
		{"email": "member@trial.test", "name": "Member", "roles": []string{"operator"}, "grants": []doc{{"kind": "project", "id": "desiign"}}},
		{"email": "architect@trial.test", "name": "Architect", "roles": []string{"architect"}, "grants": []doc{{"kind": "project", "id": "*"}}},
	}}, e.ownerHeaders(), &roster)
	scoped := e.ownerHeaders()
	scoped["X-Fleet-Person"] = "architect@trial.test"
	var scopedResult contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": problem.Code}, scoped, &scopedResult)
	for _, key := range []string{indexCoverageFirstKey, indexCoverageKey} {
		if bytes.Contains(scopedResult.Problem.Data, []byte(key)) {
			t.Fatalf("project-only architect received %s: %s", key, scopedResult.Problem.Data)
		}
	}
	if scopedResult.Problem.Text != closed.Text {
		t.Fatalf("project-only architect lost summary: %s", scopedResult.Problem.Text)
	}
	scoped["X-Fleet-Person"] = "member@trial.test"
	status, body := e.callJSON(t, "POST", "/api/ops/problem_get", doc{"id": problem.Code}, scoped)
	if status != 404 {
		t.Fatalf("project-only reader reached system evidence: %d, %v", status, body)
	}
}

const digestTestBot = "a1100000-1111-4222-8333-444444444444"

func TestOperationsOwnerQuestions(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	setupDigestBot(t, e)
	at := time.Date(2026, time.December, 8, 18, 0, 0, 0, time.FixedZone("UTC-07", -7*3600))
	legacyTechnicalRoute(t, e, `INSERT INTO question
	  (id, kind, project_id, addressed_to, text, state, asked_at, updated_at, answered_at, tombstoned_at, data)
	  SELECT id, 'operator_decision', project, recipient, 'Invented question', state::question_state,
	    $1::timestamptz-asked_ago, $1::timestamptz-updated_ago,
	    CASE WHEN answered THEN $1::timestamptz-updated_ago END,
	    CASE WHEN deleted THEN $1::timestamptz END, data::jsonb
	  FROM (VALUES
	    ('tech', 'specq', $2::text, 'open', '2 days'::interval, '2 days'::interval, false, false, '{"blocker":"technical"}'),
	    ('both', 'specq', $2, 'withdrawn', '30 minutes', '15 minutes', false, false, '{"blocker":"technical","escalation":"authority"}'),
	    ('stall', 'specq', $2, 'withdrawn', '3 hours', '5 minutes', false, false, '{"escalation":"work-stall"}'),
	    ('product', 'specq', $2, 'open', '15 minutes', '15 minutes', false, false, '{"blocker":"product"}'),
	    ('answered', 'specq', $2, 'withdrawn', '10 minutes', '5 minutes', true, false, '{"blocker":"access"}'),
	    ('historical', 'specq', $2, 'withdrawn', '4 days', '2 days', false, false, '{}'),
	    ('bot', 'specq', 'bot:pm', 'open', '5 minutes', '5 minutes', false, false, '{"blocker":"technical"}'),
	    ('deleted', 'specq', $2, 'open', '5 minutes', '5 minutes', false, true, '{"blocker":"technical"}'),
	    ('other-project', 'fleet', $2, 'open', '5 minutes', '5 minutes', false, false, '{}')
	  ) AS rows(id, project, recipient, state, asked_ago, updated_ago, answered, deleted, data)`, at, testOwnerEmail)

	for range 2 {
		findings, err := digestStateRules(e.ctx, e.app, at)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, f := range findings {
			if f.Rule != ownerQuestionRule {
				continue
			}
			count++
			if f.Cause != ownerQuestionCause || len(f.Exemplars) != 3 || f.Value != 3 {
				t.Errorf("question finding evidence and scope: %+v", f)
			}
		}
		if count != 1 {
			t.Fatalf("routing findings = %d, want 1", count)
		}
	}
	want := "Owner questions 2026-12-09 UTC: 3 asked (1 technical), 2 withdrawn unanswered, 2 open (oldest 48h0m0s), access/unclassified 1, product/unclassified 1, technical/authority 1"
	// The fixture's wall clock is independent of the snapshot's freshness check.
	rulesMu.Lock()
	digest := rulesDigests["specq"]
	rulesMu.Unlock()
	if !strings.Contains(digest, want) {
		t.Fatalf("owner-question line = %q, want %q", digest, want)
	}
	var id, phase, work string
	var wakeReason *string
	var rawData []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, phase, work, wake_reason, data
	  FROM problem
	  WHERE cause = $1 AND rule = $2 AND state = 'open' AND severity = 'normal' AND owner_bot_id = $3`,
		ownerQuestionCause, ownerQuestionRule, digestTestBot).Scan(&id, &phase, &work, &wakeReason, &rawData); err != nil {
		t.Fatalf("defect-level owner-question-routing Problem: %v", err)
	}
	if phase != "watching" || !strings.HasPrefix(work, "T-") || wakeReason != nil {
		t.Fatalf("digest Problem should open with auto-linked held task and no wake: phase=%q work=%q wake=%v", phase, work, wakeReason)
	}
	var heldState, heldReason, heldProject string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(pause_reason,''), project_id FROM task WHERE code = $1`, work).
		Scan(&heldState, &heldReason, &heldProject); err != nil || heldState != "paused" || heldReason != "held" || heldProject != ciProject {
		t.Fatalf("auto-linked held task: state=%q reason=%q project=%q (%v)", heldState, heldReason, heldProject, err)
	}
	var pdata struct {
		QuestionIDs   []string `json:"questionIds"`
		QuestionCodes []string `json:"questionCodes"`
	}
	if err := json.Unmarshal(rawData, &pdata); err != nil || len(pdata.QuestionIDs) != 3 || !slices.Contains(pdata.QuestionIDs, "both") {
		t.Fatalf("instance questionIds missing from problem.data: %s (%v)", string(rawData), err)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return problemsCloseIDs(q, []string{id}, "fixed")
	}); err != nil {
		t.Fatal(err)
	}
	findings, err := digestStateRules(e.ctx, e.app, at)
	if err != nil || slices.ContainsFunc(findings, func(f contract.Finding) bool { return f.Cause == ownerQuestionCause }) {
		t.Fatalf("closed Problem should suppress already-covered questions: %v (%v)", findings, err)
	}
	// A new misrouted question still triggers the defect-level Problem, and a subsequent pass
	// after reopen must NOT resurface previously covered questions.
	legacyTechnicalRoute(t, e, `INSERT INTO question (id, project_id, kind, text, addressed_to, state, asked_at, updated_at, data)
	  VALUES ('tech-new', 'specq', 'operator_decision', 'New technical routing defect', $2, 'open', $1::timestamptz - interval '1 minute', $1::timestamptz - interval '1 minute', '{"blocker":"technical"}'::jsonb)`, at, testOwnerEmail)
	for pass := 1; pass <= 2; pass++ {
		findings, err = digestStateRules(e.ctx, e.app, at)
		if err != nil || !slices.ContainsFunc(findings, func(f contract.Finding) bool { return f.Cause == ownerQuestionCause && f.Value == 1 }) {
			t.Fatalf("pass %d after new misrouted question: %v (%v)", pass, findings, err)
		}
	}
}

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
	if _, err := digestStateRules(e.ctx, e.app, time.Now()); err != nil {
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
		!strings.Contains(flow, "Owner questions ") ||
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
	// The Flow line at its longest keeps the digest within the budget.
	s.flowKnown, s.flow = true, db.RulesFlowRow{
		RunSecs3h: 1e12, RunSecsDay: 1e12, RunSecsWeek: 1e13, ClosedDay: math.MaxInt64, ClosedWeek: math.MaxInt64,
		ClosedWaitShare: 0.99, WaitProjects: math.MaxInt64, WaitWorstShare: 1, Active: math.MaxInt64 / 2, Waiting: math.MaxInt64 / 2,
		Failed: math.MaxInt64, FailedStale: math.MaxInt64, Asked: math.MaxInt64, AskedStale: math.MaxInt64, AskedOldestSecs: 1e12,
	}
	got = s.digest()
	if !utf8.ValidString(got) || len(got) >= 1000 || !strings.Contains(got, "Flow 24h: agents 277777777.8h") ||
		!strings.Contains(got, "worst project 100%") || !strings.Contains(got, fmt.Sprintf("questions over 4h %d", int64(math.MaxInt64))) ||
		!strings.Contains(got, "Stuck: 100 clusters, 200 victims") {
		t.Fatalf("digest with flow (%d bytes): %s", len(got), got)
	}
}

// A row already disposed (closed_at set) but still reading open+stuck is not a victim; genuine open
// members still cluster, and the summary clears on the next pass once none remain.
func TestStuckClustersIgnoreDisposedRows(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now()
	reason := "Recovery eligibility is stale."
	var ids []string
	if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		for j := range 3 {
			id, err := problemRaiseID(q, "task-recovery", Problem{Cause: fmt.Sprintf("problem:fixture:%d", j), ProjectID: "specq",
				Text: fmt.Sprintf("Task %d is stuck", j), Data: struct {
					Reason string `json:"reason"`
				}{reason}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE problem SET phase='stuck', phase_at = now() - interval '5 hours' WHERE id = ANY($1::text[])`, ids)
	lifecycleSQL(t, e, `UPDATE problem SET closed_at = now() WHERE id = $1`, ids[0])
	clusters := func() []db.ProblemStuckClustersRow {
		t.Helper()
		rows, err := db.New(e.ownerStore.pool).ProblemStuckClusters(e.ctx, db.ProblemStuckClustersParams{ObservedAt: tstz(now)})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if got := clusters(); len(got) != 1 || got[0].Victims != 2 {
		t.Fatalf("clusters = %+v, want one with 2 genuine victims", got)
	}
	lifecycleSQL(t, e, `UPDATE problem SET closed_at = now() WHERE id = ANY($1::text[])`, ids)
	if got := clusters(); len(got) != 0 {
		t.Fatalf("clusters = %+v, want none", got)
	}
}
