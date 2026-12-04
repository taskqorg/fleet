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

// opInto: POST /api/ops/<op> as headers say, decoded into out; any status but 200 fails the test.
func (e *testCoordEnv) opInto(t *testing.T, op string, body any, headers map[string]string, out any) {
	t.Helper()
	code, got := e.callJSON(t, "POST", "/api/ops/"+op, body, headers)
	if code != 200 {
		t.Fatalf("%s = %d %v", op, code, got)
	}
	raw, _ := json.Marshal(got)
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s reply: %v", op, err)
	}
}

func TestLiveFlowResolvesRunsUnderRLS(t *testing.T) {
	e := openTestCoordinator(t, false)
	from := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	hour := func(offset int) time.Time { return from.Add(time.Duration(offset) * time.Hour) }
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,created_at,state_at) VALUES
		('flow-session-task','desiign','Visible session task',$1,$1),
		('flow-direct-task','desiign','Direct task',$2,$2),
		('flow-hidden-task','fleet','Hidden session task',$1,$1)`, hour(-1), hour(1))
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES
		('flow-visible','desiign','flow-session-task','member@trial.test'),
		('flow-hidden','fleet','flow-hidden-task',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id,started_at,ended_at) VALUES
		('flow-session-run','agent_run','succeeded','desiign','flow-direct-task','flow-visible',$1,$2),
		('flow-direct-run','agent_run','succeeded','desiign','flow-direct-task',NULL,$2,$3),
		('flow-hidden-session-run','agent_run','succeeded','desiign','flow-direct-task','flow-hidden',$3,$4)`,
		hour(0), hour(1), hour(2), hour(3))

	args := map[string]any{
		"projectId": "desiign",
		"window":    map[string]string{"from": hour(0).Format(time.RFC3339), "to": hour(3).Format(time.RFC3339)},
	}
	for _, tc := range []struct {
		person   string
		lastMove int64
	}{
		{person: testOwnerEmail, lastMove: 0},
		{person: "member@trial.test", lastMove: 1},
	} {
		headers := e.ownerHeaders()
		headers["X-Fleet-Person"] = tc.person
		var got contract.AnalyticsLiveIndicesReply
		e.opInto(t, "analytics_live_indices", args, headers, &got)
		wantMoving, wantEligible := []int64{1, 1, tc.lastMove}, []int64{1, 2, 2}
		if len(got.Flow) != len(wantMoving) {
			t.Fatalf("%s: got %d flow hours", tc.person, len(got.Flow))
		}
		for i, point := range got.Flow {
			if point.Moving != wantMoving[i] || point.Eligible != wantEligible[i] {
				t.Fatalf("%s hour %d: moving/eligible = %d/%d, want %d/%d",
					tc.person, i, point.Moving, point.Eligible, wantMoving[i], wantEligible[i])
			}
		}
	}
}

// The chart read partitions overlapping intervals once, counts a shared release once,
// and preserves unknowns when a run or site observation crosses the evidence boundary.
func TestLiveTriad(t *testing.T) {
	e := openTestCoordinator(t, false)
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	from := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	at := func(minutes int) time.Time { return from.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }

	write(`INSERT INTO delivery_history_state(id,project_id,backfilled,installs_from,refreshed_at)
	       VALUES('delivery-history','fleet',true,$1,$2)`, stamp(0), stamp(180))
	write(`INSERT INTO delivery_site_observation(first_seen,last_seen,covered_from,coordinator_version,ui_version,project_id)
	       VALUES($1,$2,$1,'1','1','fleet')`, at(0), at(120))
	write(`INSERT INTO delivery_release(id,tag,payload,project_id)
	       VALUES('fixture-release','fixture-release',$1,'fleet')`,
		map[string]any{"tag": "fixture-release", "target": strings.Repeat("a", 40), "published": stamp(38), "uiOnSite": stamp(40)})
	for i, task := range []string{"triad-first", "triad-retry"} {
		number := int64(i + 1)
		write(`INSERT INTO task(id,project_id,title,created_at) VALUES($1,'fleet',$1,$2)`, task, at(-10))
		write(`INSERT INTO session(id,project_id,task_id,directed_by) VALUES($1,'fleet',$2,$3)`, task+"-session", task, testOwnerEmail)
		write(`INSERT INTO execution(id,kind,state,observation,project_id,session_id,started_at,ended_at)
		       VALUES($1,'agent_run','succeeded','confirmed','fleet',$2,$3,$4)`, task+"-run", task+"-session", at(-5), at(15))
		write(`INSERT INTO question(id,kind,project_id,task_id,state,text,asked_at,answered_at,addressed_to)
		       VALUES($1,'operator_decision','fleet',$2,'answered','Fixture wait',$3,$4,$5)`, task+"-wait", task, at(1), at(9), testOwnerEmail)
		write(`INSERT INTO question(id,kind,project_id,task_id,state,text,asked_at,answered_at,addressed_to)
		       VALUES($1,'operator_decision','fleet',$2,'answered','Overlapping wait',$3,$4,$5)`, task+"-overlap", task, at(4), at(8), testOwnerEmail)
		write(`INSERT INTO delivery_pr(id,number,payload,project_id) VALUES($1,$2,$3,'fleet')`, task+"-pr", number,
			map[string]any{"url": task, "mergeSha": strings.Repeat("b", 40), "headSha": strings.Repeat("c", 40), "opened": stamp(12), "merged": stamp(33),
				"queueRuns": number, "prCiDone": stamp(21), "prCiRetried": false, "mqCiDone": stamp(30)})
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := taskLoad(q, task)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, row, deliveryMergedPR{
				Repo: githubPublicRepo, Number: number, URL: task, MergeSHA: strings.Repeat("b", 40), HeadSHA: strings.Repeat("c", 40),
				Release: "fixture-release", ReleaseTarget: strings.Repeat("a", 40), ReleaseCovered: true, Delivered: true,
				InstalledOn: []taskDeliveryHostProof{{Target: "coordinator"}},
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A disposable database models stopping immediately after the migration
	// commits, before the normal schema-file pass on startup.
	write(`DROP TRIGGER task_site_release_retain ON task_delivery_result; DROP TABLE task_site_release;`)
	write(`DELETE FROM schema_migration WHERE id=$1`, taskSiteReleaseMigration)
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	ownerURL := fmt.Sprintf("postgresql://fleet@/%s?host=%s&port=%d", e.dbName, e.sockDir, e.pgPort)
	for _, candidate := range ms {
		if candidate.id == taskSiteReleaseMigration {
			if err := applyMigrations(e.ctx, ownerURL, []migration{candidate}); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	// The current proof can change through the legacy writer after rollback. The
	// database trigger captures that write as well, with the first association retained.
	write(`UPDATE task_delivery_result SET proof=$1 WHERE task_id='triad-first'`, map[string]any{
		"repo": githubPublicRepo, "number": 3, "url": "later PR", "mergeSha": strings.Repeat("d", 40),
		"headSha": strings.Repeat("e", 40), "release": "later-release", "releaseTarget": strings.Repeat("f", 40),
		"releaseCovered": true, "delivered": true,
	})
	var retained int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_site_release WHERE task_id='triad-first'`).Scan(&retained); err != nil || retained != 2 {
		t.Fatalf("legacy writer retained %d release correlations: %v", retained, err)
	}
	write(`INSERT INTO delivery_run(id,run_id,payload,project_id) VALUES('late-rerun',1,$1,'fleet')`,
		map[string]any{"pr": 1, "attempt": 2, "created": stamp(20), "started": stamp(36)})

	write(`INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
	       VALUES('triad-late-failure','agent_run','failed','confirmed','fleet','triad-first',$1,$2)`, at(39), at(45))
	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at,ended_at)
	       VALUES('triad-spend','agent_run','failed','confirmed','fleet',$1,$2)`, at(61), at(71))
	write(`UPDATE execution_spend SET cost_currency='USD',cost_value=6.2,cost_unpriced=0,stale=false,payload=NULL
	       WHERE execution_id='triad-spend'`)
	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at)
	       VALUES('triad-accruing','agent_run','running','confirmed','fleet',$1)`, at(119))

	write(`INSERT INTO execution(id,kind,state,observation,project_id,ended_at)
	       VALUES('triad-missing-start','agent_run','succeeded','confirmed','fleet',$1)`, at(141))

	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at,ended_at)
	       VALUES('triad-reversed','agent_run','failed','confirmed','fleet',$1,$2)`, at(72), at(71))
	write(`UPDATE execution_spend SET cost_currency='USD',cost_value=7,cost_unpriced=0,stale=false,payload=NULL
	       WHERE execution_id='triad-reversed'`)

	var got contract.AnalyticsLiveIndicesReply
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &got)
	if len(got.Lead) != 1 || len(got.Waste) != 3 {
		t.Fatalf("lead and spend buckets: %+v %+v", got.Lead, got.Waste)
	}
	lead := got.Lead[0]
	min := float64(time.Minute.Milliseconds())
	wantLead := contract.LiveLeadStats{QueuedMs: 5 * min, AgentMs: 13 * min, HumanMs: 8 * min,
		DeliveryMs: 24 * min, P50Ms: 50 * min, P90Ms: 50 * min}
	wantCycle := wantLead
	wantCycle.HumanMs, wantCycle.P50Ms, wantCycle.P90Ms = 0, 42*min, 42*min
	if lead.From != stamp(0) || valueOr(lead.SampleCount) != 2 || lead.Lead == nil || *lead.Lead != wantLead || lead.Cycle == nil || *lead.Cycle != wantCycle || lead.FirstPass == nil || *lead.FirstPass != .5 {
		t.Fatalf("lead partitions and first-pass rate: %+v", lead)
	}
	released, burn, unknown := got.Waste[0], got.Waste[1], got.Waste[2]
	if released.Releases == nil || *released.Releases != 1 || released.DeliveredUsd != nil ||
		burn.Releases == nil || *burn.Releases != 0 || burn.FailedUsd == nil || *burn.FailedUsd != 6.2 ||
		burn.IncompleteRuns == 0 || unknown.Releases != nil || unknown.ReleaseCoverageReason == "" || unknown.IncompleteRuns != 2 ||
		unknown.FailedUsd == nil || *unknown.FailedUsd != 0 || unknown.InProgressUsd != nil {
		t.Fatalf("release and spend coverage: %+v", got.Waste)
	}
	// The same completed attempt can arrive again with its corrected start.
	// Before it does, classify only the other, confirmed first pass.
	write(`UPDATE delivery_pr SET payload=jsonb_set(payload,'{queueRuns}','1') WHERE number=2`)
	write(`UPDATE delivery_run SET payload=payload-'started' || '{"unplacedAttempts":[2]}'::jsonb WHERE run_id=1`)
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &got)
	if value := got.Lead[0].FirstPass; value == nil || *value != 1 {
		t.Fatalf("only the known first pass qualifies: %v", value)
	}
	write(`UPDATE delivery_run SET payload=(payload-'unplacedAttempts') || jsonb_build_object('started',$1::text) WHERE run_id=1`, stamp(28))
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &got)
	if value := got.Lead[0].FirstPass; value == nil || *value != .5 {
		t.Fatalf("the corrected pre-merge retry qualifies: %v", value)
	}
	write(`UPDATE delivery_pr SET payload=jsonb_set(payload,'{queueRuns}','2') WHERE number=2`)
	write(`DELETE FROM delivery_run WHERE run_id=1`)

	// An absent run endpoint removes only that task from timing. The other task still supplies the hour.
	write(`UPDATE execution SET ended_at=NULL WHERE id='triad-first-run'`)
	// The pending release can still land during the hour following publication.
	write(`INSERT INTO delivery_release(id,tag,payload,project_id)
	       VALUES('pending','pending',$1,'fleet')`, map[string]any{"tag": "pending", "published": stamp(51)})
	write(`INSERT INTO execution(id,kind,state,observation,project_id,started_at,ended_at)
	       VALUES('triad-other','agent_run','succeeded','confirmed','elsewhere',$1,$2)`, at(62), at(70))
	var partial contract.AnalyticsLiveIndicesReply
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "projectId": "fleet", "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &partial)
	if valueOr(partial.Lead[0].SampleCount) != 1 || partial.Lead[0].Lead == nil || partial.Lead[0].Lead.DeliveryMs != 25*min ||
		partial.Waste[0].Releases != nil || valueOr(partial.Waste[0].ConfirmedReleases) != 1 ||
		partial.Waste[1].Releases != nil || partial.Waste[1].ReleaseCoverageReason != "Release site timing unavailable" {
		t.Fatalf("partial timing: lead=%+v spend=%+v", partial.Lead, partial.Waste)
	}
	write(`UPDATE execution SET started_at=NULL,ended_at=$1 WHERE id='triad-first-run'`, at(15))
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "projectId": "fleet", "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &partial)
	if p := partial.Lead[0]; p.Lead == nil || p.Lead.DeliveryMs != 25*min || p.FirstPass == nil || *p.FirstPass != .5 {
		t.Fatalf("missing start excluded from timing but not known classification: %+v", p)
	}

	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &partial)
	if partial.Waste[1].Releases != nil || partial.Waste[1].ReleaseCoverageReason != "Release coverage missing for some spend" {
		t.Fatalf("scope coverage: %+v", partial.Waste[1])
	}

}

// Cost & Waste uses the task's delivery boundary and gives failed attempts precedence.
func TestLiveWasteSpendDeliveryAttribution(t *testing.T) {
	e := openTestCoordinator(t, false)
	to := time.Now().UTC().Truncate(time.Hour)
	cases := []struct {
		name, project, runState   string
		acceptedMinute, endMinute int
		siteRelease, rejected     bool
		want                      string
	}{
		{"site-confirmed", "fleet", "succeeded", 10, 20, true, false, "delivered"},
		{"after-site-confirmation", "fleet", "succeeded", 30, 21, true, false, "unattributed"},
		{"accepted", "desiign", "succeeded", 20, 20, false, false, "delivered"},
		{"after-acceptance", "desiign", "succeeded", 20, 21, false, false, "unattributed"},
		{"state-timestamp", "desiign", "succeeded", 0, 30, false, false, "delivered"},
		{"fleet-without-release", "fleet", "succeeded", 20, 20, false, false, "delivered"},
		{"failed", "desiign", "failed", 20, 15, false, false, "failed"},
		{"rejected", "desiign", "succeeded", 20, 15, false, true, "failed"},
	}
	from := to.Add(-time.Duration(len(cases)) * time.Hour)
	for i, tc := range cases {
		hour := from.Add(time.Duration(i) * time.Hour)
		at := func(minute int) time.Time { return hour.Add(time.Duration(minute) * time.Minute) }
		var acceptedAt *time.Time
		if tc.acceptedMinute > 0 {
			acceptedAt = ptr(at(tc.acceptedMinute))
		}
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,created_at,accepted_at,state_at)
			VALUES($1,$2,$1,'completed',$3,$4,$5)`, tc.name, tc.project, hour, acceptedAt, at(30))
		run := tc.name + "-run"
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
			VALUES($1,'agent_run',$2,'confirmed',$3,$4,$5,$6)`, run, tc.runState, tc.project, tc.name, at(5), at(tc.endMinute))
		lifecycleSQL(t, e, `UPDATE execution_spend SET cost_currency='USD',cost_value=1,cost_unpriced=0,stale=false,payload=NULL
			WHERE execution_id=$1`, run)
		if tc.siteRelease {
			target := strings.Repeat("a", 40)
			lifecycleSQL(t, e, `INSERT INTO delivery_release(id,tag,payload,project_id) VALUES($1,$1,$2,'fleet')`, tc.name,
				map[string]any{"target": target, "uiOnSite": at(20).Format(time.RFC3339)})
			lifecycleSQL(t, e, `INSERT INTO task_site_release(task_id,project_id,pr_number,pr_url,merge_sha,head_sha,release_tag,release_target)
				VALUES($1,'fleet',$2,$1,$3,$3,$1,$3)`, tc.name, i+1, target)
		}
		if tc.rejected {
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,project_id,task_id,execution_id,text,answer,answered_at)
				VALUES($1,'acceptance','answered',$2,$3,$4,'Offer the result','rejected',$5)`, tc.name+"-offer", tc.project, tc.name, run, at(18))
		}
	}

	var got contract.AnalyticsLiveIndicesReply
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)},
	}, e.ownerHeaders(), &got)
	if len(got.Waste) != len(cases) {
		t.Fatalf("got %d spend hours, want %d", len(got.Waste), len(cases))
	}
	for i, tc := range cases {
		point := got.Waste[i]
		for category, usd := range map[string]*float64{
			"delivered": point.DeliveredUsd, "unattributed": point.UnattributedUsd,
			"failed": point.FailedUsd, "progress": point.InProgressUsd,
		} {
			var want float64
			if category == tc.want {
				want = 1
			}
			if valueOr(usd) != want {
				t.Errorf("%s %s spend: got %g USD, want %g USD", tc.name, category, valueOr(usd), want)
			}
		}
	}
}

func TestLiveLeadStagesFollowMedianTask(t *testing.T) {
	hour := time.Unix(0, 0)
	got := liveLeadPoint(hour, []db.LiveLeadTasksRow{
		{TimingKnown: true, TotalMs: 60, AgentMs: 50, HumanMs: 5},
		{TimingKnown: true, TotalMs: 90, AgentMs: 5, HumanMs: 80},
		{TimingKnown: true, TotalMs: 120, AgentMs: 10, DeliveryMs: 100},
		{Attempt: "first"},
	})
	lead := contract.LiveLeadStats{QueuedMs: 5, AgentMs: 5, HumanMs: 80, P50Ms: 90, P90Ms: 120}
	cycle := contract.LiveLeadStats{QueuedMs: 5, AgentMs: 50, P50Ms: 55, P90Ms: 120}
	if valueOr(got.SampleCount) != 3 || valueOr(got.FirstPass) != 1 || valueOr(got.Lead) != lead || valueOr(got.Cycle) != cycle {
		t.Fatalf("sample count %d, lead %+v, cycle %+v, first pass %v", valueOr(got.SampleCount), got.Lead, got.Cycle, got.FirstPass)
	}
}
