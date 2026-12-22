package main

import (
	"encoding/json"
	"reflect"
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
