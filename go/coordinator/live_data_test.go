package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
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
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id,started_at,ended_at,last_seen_at) VALUES
		('flow-session-run','agent_run','succeeded','desiign','flow-direct-task','flow-visible',$1,$2,NULL),
		('flow-direct-run','agent_run','running','desiign','flow-direct-task',NULL,$2,NULL,$3),
		('flow-hidden-session-run','agent_run','succeeded','desiign','flow-direct-task','flow-hidden',$3,$4,NULL)`,
		hour(0), hour(1), hour(2), hour(3))

	args := map[string]any{
		"projectId": "desiign",
		"window":    map[string]string{"from": hour(0).Format(time.RFC3339), "to": hour(3).Format(time.RFC3339)},
	}
	checkFlow := func(t *testing.T) {
		t.Helper()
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
	t.Run("running", checkFlow)
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='unconfirmed', ended_at=$1
		WHERE id='flow-direct-run'`, hour(3))
	t.Run("abandoned", checkFlow)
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
		write(`INSERT INTO task(id,project_id,title,created_at,state,accepted_at) VALUES($1,'fleet',$1,$2,'completed',$3)`, task, at(-10), at(76))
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
		DeliveryMs: ptr(24 * min), P50Ms: 50 * min, P90Ms: 50 * min, Milestone: ptr("on_site")}
	wantCycle := wantLead
	wantCycle.HumanMs, wantCycle.P50Ms, wantCycle.P90Ms = 0, 42*min, 42*min
	if lead.From != stamp(0) || valueOr(lead.SampleCount) != 2 || !reflect.DeepEqual(lead.Lead, &wantLead) || !reflect.DeepEqual(lead.Cycle, &wantCycle) || lead.FirstPass == nil || *lead.FirstPass != .5 {
		t.Fatalf("lead partitions and first-pass rate: %+v", lead)
	}
	if valueOr(got.LeadMilestones) != (contract.LiveLeadMilestones{OnSite: 2}) ||
		valueOr(lead.Milestones) != *got.LeadMilestones || lead.ReleasesOnly == nil ||
		!reflect.DeepEqual(lead.ReleasesOnly.Lead, &wantLead) {
		t.Fatalf("site milestone composition or cohort: %+v, %+v", got.LeadMilestones, lead)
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
	if valueOr(partial.Lead[0].SampleCount) != 1 || partial.Lead[0].Lead == nil || valueOr(partial.Lead[0].Lead.DeliveryMs) != 25*min ||
		partial.Waste[0].Releases != nil || valueOr(partial.Waste[0].ConfirmedReleases) != 1 ||
		partial.Waste[1].Releases != nil || partial.Waste[1].ReleaseCoverageReason != "Release site timing unavailable" {
		t.Fatalf("partial timing: lead=%+v spend=%+v", partial.Lead, partial.Waste)
	}
	write(`UPDATE execution SET started_at=NULL,ended_at=$1 WHERE id='triad-first-run'`, at(15))
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "projectId": "fleet", "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &partial)
	if p := partial.Lead[0]; p.Lead == nil || valueOr(p.Lead.DeliveryMs) != 25*min || p.FirstPass == nil || *p.FirstPass != .5 {
		t.Fatalf("missing start excluded from timing but not known classification: %+v", p)
	}

	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &partial)
	if partial.Waste[1].Releases != nil || partial.Waste[1].ReleaseCoverageReason != "Release coverage missing for some spend" {
		t.Fatalf("scope coverage: %+v", partial.Waste[1])
	}

	write(`UPDATE delivery_pr SET payload=jsonb_set(payload,'{opened}','"unavailable"') WHERE number=2`)
	var invalidOpening contract.AnalyticsLiveIndicesReply
	e.opInto(t, "analytics_live_indices", map[string]any{
		"triad": true, "projectId": "fleet", "window": map[string]string{"from": stamp(0), "to": stamp(180)},
	}, e.ownerHeaders(), &invalidOpening)
	if p := invalidOpening.Lead[0]; valueOr(p.SampleCount) != 0 || p.Lead != nil ||
		valueOr(p.Milestones) != (contract.LiveLeadMilestones{OnSite: 2}) || p.FirstPass == nil || *p.FirstPass != .5 {
		t.Fatalf("unavailable on-site opening excludes duration while retaining composition and first-pass: %+v", p)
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

// The canonical milestone, rather than when Fleet accepted the result, assigns each completed task to exactly one hour.
func TestLiveLeadMilestones(t *testing.T) {
	e := openTestCoordinator(t, false)
	from := time.Now().UTC().Truncate(time.Hour).Add(-4 * time.Hour)
	at := func(minutes int) time.Time { return from.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }
	write := func(query string, args ...any) { t.Helper(); lifecycleSQL(t, e, query, args...) }
	write(`INSERT INTO task(id,project_id,title,created_at,state,state_at,accepted_at,tombstoned_at) VALUES
		('gitlab','desiign','GitLab merge',$1,'completed',$4,$4,NULL),
		('manual','fleet','Manual completion',$2,'completed',$3,NULL,NULL),
		('legacy','desiign','Merge without dates',$2,'completed',$4,$5,NULL),
		('open','desiign','Merge while task is active',$1,'in_progress',$3,NULL,NULL),
		('deleted','desiign','Deleted task',$2,'completed',$3,$3,$3),
		('github','fleet','GitHub merge before release',$1,'completed',$4,$4,NULL),
		('ambiguous','fleet','Competing merges',$2,'completed',$4,$4,NULL),
		('site','fleet','Site milestone',$6,'completed',$3,$3,NULL)`, at(-15), at(-20), at(45), at(125), at(70), at(-4))
	head, sha := strings.Repeat("a", 40), strings.Repeat("b", 40)
	_, mr := gitlabDeliveryStages("desiign", "gitlab.example.com", "team/project", glRepo{merged: []glMR{
		{IID: 8, WebURL: "https://gitlab.example.com/team/project/-/merge_requests/8",
			SHA: head, MergeCommitSHA: sha, CreatedAt: at(-5).In(time.FixedZone("fixture", 3600)).Format(time.RFC3339),
			MergedAt: ptr(stamp(25))},
		{IID: 10, WebURL: "https://gitlab.example.com/team/project/-/merge_requests/10",
			SHA: head, MergeCommitSHA: sha, CreatedAt: stamp(2)},
	}}, at(80))
	_, _, pr := deliveryStagesWithMerged("fleet", "example/project", ghRepo{closed: []ghPull{{Number: 9,
		URL: "https://github.com/example/project/pull/9", CreatedAt: stamp(59), MergedAt: ptr(stamp(74)), MergeSHA: sha,
	}}}, taskDeliveryRollout{}, at(100))
	if len(mr) != 2 || len(pr) != 1 || mr[1].Delivered || mr[1].Stage != "merged" {
		t.Fatalf("expected provider merges, with an unknown delivery timestamp on the second MR: %v, %v", mr, pr)
	}
	ambiguous := mr[0]
	ambiguous.Stage, ambiguous.Delivered = "ambiguous", false
	site := deliveryMergedPR{Repo: githubPublicRepo, Number: 11, URL: "fixture-pr", HeadSHA: head, MergeSHA: sha,
		OpenedAt: stamp(5), MergedAt: stamp(22), Release: "fixture-site", ReleaseTarget: sha, ReleaseCovered: true,
		Delivered: true, InstalledOn: []taskDeliveryHostProof{{Target: "coordinator"}}}
	write(`INSERT INTO delivery_pr(id,number,payload,project_id) VALUES('fixture-pr',11,$1,'fleet')`,
		map[string]any{"url": site.URL, "opened": site.OpenedAt, "merged": site.MergedAt, "headSha": head, "mergeSha": sha})
	write(`INSERT INTO delivery_release(id,tag,payload,project_id) VALUES('fixture-site','fixture-site',$1,'fleet')`,
		map[string]any{"target": sha, "uiOnSite": stamp(28)})
	for id, proof := range map[string]deliveryMergedPR{
		"gitlab": mr[0], "open": mr[0], "github": pr[0],
		"legacy": mr[1], "ambiguous": ambiguous, "site": site,
	} {
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return retainTaskDelivery(q, task, proof)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write(`INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at)
		VALUES('merged-agent','agent_run','succeeded','confirmed','desiign','gitlab',$1,$2)`, at(-4), at(12))
	write(`INSERT INTO question(id,kind,project_id,task_id,state,text,asked_at,answered_at,addressed_to)
		VALUES('merge-wait','operator_decision','desiign','gitlab','answered','Fixture wait',$1,$2,$3)`, at(0), at(5), testOwnerEmail)
	write(`INSERT INTO publishing_ci_recovery(id,project_id,round_key,repo,number,head_sha,run_number,original_attempt,
		source_execution_id,state,dispatched,created_at,updated_at,payload) VALUES
		('retry-mr','desiign','retry-mr','team/project',8,$1,1,1,'merged-agent','finished',true,$2,$3,'{"target":{"host":"gitlab.example.com"}}'),
		('unrelated','desiign','unrelated','team/project',10,$1,2,1,'merged-agent','finished',true,$2,$3,'{"target":{"host":"github.com"}}')`, head, at(14), at(21))

	read := func(start, end int, project string) contract.AnalyticsLiveIndicesReply {
		t.Helper()
		args := map[string]any{"triad": true, "window": map[string]string{"from": stamp(start), "to": stamp(end)}}
		if project != "" {
			args["projectId"] = project
		}
		var got contract.AnalyticsLiveIndicesReply
		e.opInto(t, "analytics_live_indices", args, e.ownerHeaders(), &got)
		return got
	}
	for _, tc := range []struct {
		project string
		closes  []int64
	}{{"", []int64{2, 1, 3, 0}}, {"fleet", []int64{2, 0, 2, 0}}} {
		flow := read(0, 240, tc.project).Flow
		if len(flow) != len(tc.closes) {
			t.Fatalf("project %q flow hours: got %d want %d", tc.project, len(flow), len(tc.closes))
		}
		for i, want := range tc.closes {
			if flow[i].ClosedTasks == nil || *flow[i].ClosedTasks != want {
				t.Errorf("project %q hour %d closed tasks: got %v want %d", tc.project, i, flow[i].ClosedTasks, want)
			}
		}
	}
	got := read(0, 60, "")
	if len(got.Lead) != 1 || valueOr(got.LeadMilestones) != (contract.LiveLeadMilestones{OnSite: 1, Merged: 1, Done: 1}) {
		t.Fatalf("milestones for the first hour: %+v / %+v", got.Lead, got.LeadMilestones)
	}
	point := got.Lead[0]
	min := float64(time.Minute.Milliseconds())
	if point.ReleasesOnly == nil || point.ReleasesOnly.SampleCount != 1 || point.ReleasesOnly.FirstPass != nil ||
		valueOr(point.SampleCount) != 3 || valueOr(point.FirstPass) != .5 ||
		point.Lead == nil || point.Lead.P50Ms != 40*min || point.Cycle == nil || point.Cycle.P50Ms != 35*min {
		t.Fatalf("mixed lead and release-only summaries: %+v", point)
	}
	merged := read(0, 60, "desiign").Lead[0]
	want := contract.LiveLeadStats{QueuedMs: 10 * min, HumanMs: 5 * min, AgentMs: 11 * min,
		DeliveryMs: ptr(14 * min), P50Ms: 40 * min, P90Ms: 40 * min, Milestone: ptr("merged")}
	if !reflect.DeepEqual(merged.Lead, &want) || merged.FirstPass == nil || *merged.FirstPass != 0 {
		t.Fatalf("GitLab open-to-merge partition and scoped CI retry: %+v / %+v", merged.Lead, merged.FirstPass)
	}
	// Readback establishes that CI retried even if Fleet never received the dispatch acknowledgement.
	write(`UPDATE publishing_ci_recovery SET dispatched=false, state='passed',
		payload=payload || '{"observation":{"state":"passed","reason":"replacement_required_jobs_passed_attribution_unknown","attempt":2,"runId":1}}'::jsonb
		WHERE id='retry-mr'`)
	replacement := read(0, 60, "desiign").Lead[0]
	if replacement.FirstPass == nil || *replacement.FirstPass != 0 {
		t.Fatalf("replacement CI attempt without dispatch acknowledgement: %+v", replacement)
	}
	// A late readback alone gives no timestamp for the trial. An earlier audit restores placement.
	write(`UPDATE publishing_ci_recovery SET updated_at=$1 WHERE id='retry-mr'`, at(87))
	if later := read(0, 60, "desiign").Lead[0]; later.FirstPass != nil {
		t.Fatalf("a replacement known only after merge leaves first-pass classification unknown: %+v", later)
	}
	write(`INSERT INTO audit_log(id,project_id,target,field,value,actor,at)
		VALUES('retry-observed','desiign','publishing-ci:retry-mr','observation',
			'{"state":"observing","attempt":2,"runId":1}','fixture',$1)`, at(19))
	if placed := read(0, 60, "desiign").Lead[0]; placed.FirstPass == nil || *placed.FirstPass != 0 {
		t.Fatalf("earlier audit places replacement before merge despite late readback: %+v", placed)
	}

	second := read(60, 120, "")
	if len(second.Lead) != 1 || valueOr(second.LeadMilestones) != (contract.LiveLeadMilestones{Merged: 2}) ||
		second.Lead[0].Lead == nil || valueOr(second.Lead[0].Lead.DeliveryMs) != 15*min {
		t.Fatalf("GitHub merge timestamp and legacy fallback: %+v / %+v", second.Lead, second.LeadMilestones)
	}
	// A future site milestone suppresses the earlier merge and completion buckets.
	write(`UPDATE delivery_release SET payload=payload || jsonb_build_object('uiOnSite',$1::text) WHERE tag='fixture-site'`, stamp(95))
	earlier := read(0, 60, "")
	if valueOr(earlier.LeadMilestones) != (contract.LiveLeadMilestones{Merged: 1, Done: 1}) {
		t.Fatalf("higher milestone outside the window must suppress fallback: %+v", earlier.LeadMilestones)
	}
	// A marked gap cannot stand in for a site confirmation, even with a timestamp.
	write(`UPDATE delivery_release SET payload=payload || '{"timingUnknown":true}'::jsonb WHERE tag='fixture-site'`)
	earlier = read(0, 60, "")
	if valueOr(earlier.LeadMilestones) != (contract.LiveLeadMilestones{Merged: 2, Done: 1}) {
		t.Fatalf("unknown site time must fall back to the confirmed merge: %+v", earlier.LeadMilestones)
	}
	legacyPoint := read(60, 120, "desiign").Lead[0]
	if legacyPoint.Lead == nil || legacyPoint.Lead.DeliveryMs != nil || legacyPoint.Lead.P50Ms != 90*min ||
		legacyPoint.FirstPass == nil || *legacyPoint.FirstPass != 1 {
		t.Fatalf("merge without actual boundaries uses acceptance and keeps delivery unavailable: %+v", legacyPoint)
	}
	write(`INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id)
		VALUES('ambiguous','manual','revision_of','fleet')`)
	last := read(120, 180, "")
	if len(last.Lead) != 1 || valueOr(last.LeadMilestones) != (contract.LiveLeadMilestones{Done: 1}) ||
		last.Lead[0].Lead == nil || last.Lead[0].Lead.DeliveryMs != nil ||
		last.Lead[0].FirstPass == nil || *last.Lead[0].FirstPass != 0 {
		t.Fatalf("only the revised completion qualifies in its acceptance hour: %+v", last.Lead)
	}

	window := read(0, 180, "")
	if len(window.Lead) != 3 || valueOr(window.LeadMilestones) != (contract.LiveLeadMilestones{Merged: 4, Done: 2}) {
		t.Fatalf("three-hour lead window: %+v / %+v", window.Lead, window.LeadMilestones)
	}
	for i, samples := range []int64{3, 2, 1} {
		p := window.Lead[i]
		if p.From != stamp(i*60) || p.SampleCount == nil || *p.SampleCount != samples {
			t.Errorf("hour %d: got %s with %v samples, want %s with %d", i, p.From, p.SampleCount, stamp(i*60), samples)
		}
	}
}

func TestLiveLeadPointsAggregateInterleavedHours(t *testing.T) {
	first := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	second, third := first.Add(time.Hour), first.Add(2*time.Hour)
	// The query orders its rows by task ID, independently of the milestone hour.
	got := liveLeadPoints([]db.LiveLeadTasksRow{
		{TaskID: "a", HourAt: second, Milestone: "on_site", Attempt: "retry"},
		{TaskID: "b", HourAt: first, Milestone: "done", Attempt: "first", TimingKnown: true, TotalMs: 10},
		{TaskID: "c", HourAt: second.In(time.FixedZone("fixture", 3600)), Milestone: "merged",
			Attempt: "first", TimingKnown: true, TotalMs: 40, HumanMs: 5, AgentMs: 10},
		{TaskID: "d", HourAt: third, Milestone: "done", Attempt: "unknown"},
		{TaskID: "e", HourAt: second, Milestone: "on_site", Attempt: "first",
			TimingKnown: true, TotalMs: 90, DeliveryKnown: true, DeliveryMs: 60},
		{TaskID: "f", HourAt: first, Milestone: "merged", Attempt: "unknown"},
		{TaskID: "g", HourAt: second, Milestone: "done", Attempt: "unknown", TimingKnown: true, TotalMs: 60},
	})
	want := []contract.LiveLeadPoint{
		{
			From: "2026-12-04T18:00:00Z", Milestones: &contract.LiveLeadMilestones{Merged: 1, Done: 1},
			SampleCount: ptr(int64(1)), FirstPass: ptr(1.0),
			Lead:  &contract.LiveLeadStats{QueuedMs: 10, P50Ms: 10, P90Ms: 10, Milestone: ptr("done")},
			Cycle: &contract.LiveLeadStats{QueuedMs: 10, P50Ms: 10, P90Ms: 10, Milestone: ptr("done")},
		},
		{
			From: "2026-12-04T19:00:00Z", Milestones: &contract.LiveLeadMilestones{OnSite: 2, Merged: 1, Done: 1},
			SampleCount: ptr(int64(3)), FirstPass: ptr(2.0 / 3),
			Lead:  &contract.LiveLeadStats{QueuedMs: 60, P50Ms: 60, P90Ms: 90, Milestone: ptr("done")},
			Cycle: &contract.LiveLeadStats{QueuedMs: 60, P50Ms: 60, P90Ms: 90, Milestone: ptr("done")},
			ReleasesOnly: &contract.LiveLeadSummary{
				SampleCount: 1, FirstPass: ptr(0.5),
				Lead:  &contract.LiveLeadStats{QueuedMs: 30, DeliveryMs: ptr(60.0), P50Ms: 90, P90Ms: 90, Milestone: ptr("on_site")},
				Cycle: &contract.LiveLeadStats{QueuedMs: 30, DeliveryMs: ptr(60.0), P50Ms: 90, P90Ms: 90, Milestone: ptr("on_site")},
			},
		},
		{
			From: "2026-12-04T20:00:00Z", Milestones: &contract.LiveLeadMilestones{Done: 1},
			SampleCount: ptr(int64(0)),
		},
	}
	if !reflect.DeepEqual(got, want) {
		actual, _ := json.Marshal(got)
		expected, _ := json.Marshal(want)
		t.Fatalf("lead points: got %s, want %s", actual, expected)
	}
}

func TestLiveLeadStagesFollowMedianTask(t *testing.T) {
	hour := time.Unix(0, 0)
	got := liveLeadPoint(hour, []db.LiveLeadTasksRow{
		{TimingKnown: true, TotalMs: 60, AgentMs: 50, HumanMs: 5},
		{TimingKnown: true, TotalMs: 90, AgentMs: 5, HumanMs: 80},
		{TimingKnown: true, TotalMs: 120, AgentMs: 10, DeliveryMs: 100, DeliveryKnown: true},
		{Attempt: "first"},
	})
	lead := contract.LiveLeadStats{QueuedMs: 5, AgentMs: 5, HumanMs: 80, P50Ms: 90, P90Ms: 120}
	cycle := contract.LiveLeadStats{QueuedMs: 5, AgentMs: 50, P50Ms: 55, P90Ms: 120}
	if valueOr(got.SampleCount) != 3 || valueOr(got.FirstPass) != 1 || valueOr(got.Lead) != lead || valueOr(got.Cycle) != cycle {
		t.Fatalf("sample count %d, lead %+v, cycle %+v, first pass %v", valueOr(got.SampleCount), got.Lead, got.Cycle, got.FirstPass)
	}
}

func TestLiveHostHistoryScopesStartsAndKeepsGaps(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO host(id,host_id,state,project_id,payload) VALUES ('live-shared-host','live-shared-host','active','desiign','{}')`)
	started := time.Now().UTC().Truncate(time.Minute).Add(-10 * time.Minute)
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("param_hosts"), "live-shared-host") {
			_ = json.NewEncoder(w).Encode(liveHostPoint{Host: "live-shared-host", Stamp: started.UnixMilli(),
				Cpus: ptr(int64(8)), Load: ptr(4.0), MemFree: ptr(5e9), MemTotal: ptr(10e9), DiskFree: ptr(15e9), DiskTotal: ptr(100e9)})
		}
	}))
	old := spanStore
	spanStore = &obs.ClickHouse{URL: store.URL}
	t.Cleanup(func() { spanStore = old; store.Close() })
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,host_id,started_at) VALUES
		('live-visible','agent_run','running','desiign','live-shared-host',$1),
		('live-hidden','agent_run','running','fleet','live-shared-host',$1),
		('live-no-start','agent_run','preparing','desiign','live-shared-host',NULL),
		('live-tool','tool_run','running','desiign','live-shared-host',$1)`, started)
	for _, tc := range []struct {
		person string
		starts int64
		access bool
	}{
		{"member@trial.test", 1, false},
		{testOwnerEmail, 2, true},
	} {
		t.Run(tc.person, func(t *testing.T) {
			headers := e.ownerHeaders()
			headers["X-Fleet-Person"] = tc.person
			var reply contract.LiveHostHistoryReply
			e.opInto(t, "live_host_history", map[string]any{}, headers, &reply)
			for _, host := range reply.Hosts {
				if host.HostId != "live-shared-host" {
					continue
				}
				if len(host.Buckets) != 12 || reply.BucketMs != (5*time.Minute).Milliseconds() {
					t.Fatalf("wrong history geometry: %#v", reply)
				}
				var starts int64
				var readings int
				for _, bucket := range host.Buckets {
					starts += bucket.Starts
					if bucket.CpuLoadPct != nil || bucket.RamUsedPct != nil || bucket.DiskFreeBytes != nil {
						if valueOr(bucket.CpuLoadPct) != 50 || valueOr(bucket.RamUsedPct) != 50 || valueOr(bucket.DiskTotalBytes) != 100e9 {
							t.Fatalf("paired resource values not retained: %#v", bucket)
						}
						readings++
					}
				}
				if starts != tc.starts || (readings == 1) != tc.access || (reply.ResourceError == nil) != tc.access {
					t.Fatalf("unexpected history coverage: starts=%d readings=%d reason=%v", starts, readings, reply.ResourceError)
				}
				return
			}
			t.Fatal("shared host missing from scoped history")
		})
	}
	t.Run("coherent disk peak and measured zero", func(t *testing.T) {
		var bucket contract.LiveHostBucket
		recordLiveHostPoint(&bucket, liveHostPoint{Load: ptr(0.0), Cpus: ptr(int64(8)),
			MemFree: ptr(8e9), MemTotal: ptr(8e9), DiskFree: ptr(5e9), DiskTotal: ptr(25e9)})
		recordLiveHostPoint(&bucket, liveHostPoint{Load: ptr(8.0), Cpus: ptr(int64(8)),
			MemFree: ptr(3e9), MemTotal: ptr(8e9), DiskFree: ptr(0.0)})
		if valueOr(bucket.CpuLoadPct) != 100 || valueOr(bucket.RamUsedPct) != 62.5 ||
			bucket.DiskFreeBytes == nil || *bucket.DiskFreeBytes != 0 || bucket.DiskTotalBytes != nil ||
			valueOr(bucket.DiskSeverity) != "danger" {
			t.Fatalf("peak or disk-pair mismatch: %#v", bucket)
		}
	})
}

func TestLiveTasksSingleScopedSnapshot(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,pause_reason,state_at) SELECT
		'live-task-'||n,'desiign','Open fixture '||n, CASE WHEN n=1 THEN 'paused' ELSE 'queued' END::task_state,
		CASE WHEN n=1 THEN 'held' END, now() FROM generate_series(1,207) n`)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,state_at) VALUES
		('recent-fixture','desiign','Recent','completed',now()),
		('old-fixture','desiign','Old','completed',now()-interval '3 days'),
		('outside-fixture','fleet','Outside','queued',now())`)
	read := func(wantOpen, wantDone int) {
		t.Helper()
		var got contract.LiveTasksReply
		e.opInto(t, "live_tasks", map[string]any{"projectIds": []string{"desiign"}, "timezone": "UTC"}, e.ownerHeaders(), &got)
		if len(got.Open) != wantOpen || len(got.Completed) != wantDone || len(got.Groups) != 1 ||
			int(got.Groups[0].Count) != wantOpen || got.Groups[0].Counts["held"] != 1 {
			t.Fatalf("inconsistent live snapshot: open=%d completed=%d groups=%#v", len(got.Open), len(got.Completed), got.Groups)
		}
		for _, row := range append(got.Open, got.Completed...) {
			if deref(row.ProjectId) != "desiign" || row.Id == "old-fixture" {
				t.Fatalf("unexpected task in snapshot: %s", row.Id)
			}
		}
	}
	read(207, 1)
	lifecycleSQL(t, e, `UPDATE task SET updated_at=now(), state='completed', state_at=now() WHERE id='live-task-2'`)
	read(206, 2)
}
