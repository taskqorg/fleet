package main

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"fleet/contract"
)

// A batch can publish a later target, including across UTC midnight. A run on
// the target SHA, a cancelled one and a skipped publish cannot own the tag.
func TestDeliveryReleaseWorkflowBatch(t *testing.T) {
	const published = "2026-12-04T00:12:00Z"
	rel := ghRelease{Tag: "v1.261204.1", Published: published, Target: "batch-target"}
	rel.Author.Login = "github-actions[bot]"
	stored := contract.DeliveryRelease{Tag: rel.Tag, Published: published, Target: rel.Target, Installed: map[string]string{}}

	run := dhRun{ID: 10, Attempt: 1, HeadSHA: "trigger-sha", Branch: "main", Event: "schedule", Status: "completed",
		Conclusion: ptr("success"), CreatedAt: "2026-12-03T23:59:50Z", StartedAt: "2026-12-04T00:00:00Z",
		UpdatedAt: "2026-12-04T00:12:01Z", URL: "https://github.com/taskqorg/fleet/actions/runs/10"}
	other := run
	other.ID, other.HeadSHA = 11, rel.Target
	cancelled := run
	cancelled.ID, cancelled.Conclusion = 12, ptr("cancelled")
	skipped := run
	skipped.ID = 13
	active := run
	active.ID, active.Status, active.Conclusion = 14, "in_progress", nil
	rerun := run
	rerun.Attempt, rerun.StartedAt, rerun.UpdatedAt = 2, "2026-12-04T00:20:00Z", "2026-12-04T00:25:00Z"
	job := func(id int64, name, start, end, conclusion string) releaseWorkflowJob {
		return releaseWorkflowJob{Attempt: 1, ciJob: ciJob{
			Name: name, RunID: id, Status: "completed", Conclusion: ptr(conclusion), StartedAt: start, CompletedAt: ptr(end),
		}}
	}
	publish := job(10, "publish", "2026-12-04T00:11:00Z", run.UpdatedAt, "success")
	gate := job(10, "gate", "2026-12-04T00:00:05Z", "2026-12-04T00:10:30Z", "success")
	gate.Steps = []releaseWorkflowStep{
		{Name: releaseSlotStep, Status: "completed", Conclusion: "success", StartedAt: "2026-12-04T00:00:06Z", EndedAt: "2026-12-04T00:10:00Z"},
		{Name: releaseQualificationStep, Status: "completed", Conclusion: "success", StartedAt: "2026-12-04T00:10:12Z", EndedAt: "2026-12-04T00:10:14Z"},
	}
	read := func(out any, tool string, args ...string) error {
		switch tool {
		case "workflow_runs_day":
			if args[1] != "release.yml" {
				t.Fatalf("unexpected workflow: %v", args)
			}
			if args[3] == "schedule" && args[5] == "2026-12-03" {
				return json.Unmarshal(jsonBytes(map[string]any{"workflow_runs": []dhRun{other, skipped, cancelled, active, rerun}}), out)
			}
			return json.Unmarshal([]byte(`{"workflow_runs":[]}`), out)
		case "run_attempt":
			if args[1] != "10" || args[3] != "1" {
				t.Fatalf("unexpected attempt lookup: %v", args)
			}
			return json.Unmarshal(jsonBytes(run), out)
		case "run_attempt_jobs":
			if args[3] != "1" {
				t.Fatalf("job evidence must come from the publishing attempt: %v", args)
			}
			var jobs []releaseWorkflowJob
			switch args[1] {
			case "10":
				jobs = []releaseWorkflowJob{gate, publish}
			case "11":
				jobs = []releaseWorkflowJob{job(11, "publish", "2026-12-04T00:10:30Z", "2026-12-04T00:11:00Z", "success")}
			case "13":
				jobs = []releaseWorkflowJob{job(13, "publish", publish.StartedAt, run.UpdatedAt, "skipped")}
			default:
				t.Fatalf("unexpected job lookup: %v", args)
			}
			return json.Unmarshal(jsonBytes(map[string]any{"jobs": jobs}), out)
		default:
			return fmt.Errorf("unexpected tool %s", tool)
		}
	}
	failures := collectReleaseWorkflows(time.Date(2026, 12, 4, 0, 30, 0, 0, time.UTC), read, []ghRelease{rel}, map[string]*contract.DeliveryRelease{rel.Tag: &stored})
	if len(failures) > 0 {
		t.Fatal(failures)
	}
	loaded := decodeDeliveryRecords[contract.DeliveryRelease]([][]byte{jsonBytes(stored)})[0]
	w := loaded.Workflow
	if w == nil || w.Status != "observed" || w.RunId == nil || *w.RunId != run.ID || deref(w.Url) != run.URL+"/attempts/1" ||
		deref(w.Event) != "schedule" || deref(w.HeadSha) != run.HeadSHA || loaded.Target != rel.Target {
		t.Fatalf("wrong publishing evidence: %+v, target %q", w, loaded.Target)
	}
	for stage, want := range map[*contract.DeliveryReleaseInterval]int64{w.CreationToGate: 15_000, w.SlotWait: 594_000, w.Qualification: 2_000} {
		if stage == nil || stage.Status != "observed" || stage.DurationMs == nil || *stage.DurationMs != want {
			t.Fatalf("stage %+v, want %d ms", stage, want)
		}
	}

	prs := []contract.DeliveryPr{
		{MergeSha: "first", Merged: "2026-12-03T23:59:00Z"},
		{MergeSha: "during-slot", Merged: "2026-12-04T00:08:00Z"},
		{MergeSha: rel.Target, Merged: "2026-12-04T00:10:06Z"},
	}
	deliveryDerive(prs, nil, []contract.DeliveryRelease{loaded})
	for i, want := range []int64{594_000, 120_000, 0} {
		if prs[i].ReleaseSlotOverlapMs == nil || *prs[i].ReleaseSlotOverlapMs != want {
			t.Fatalf("PR %d overlap = %v, want %d ms", i, prs[i].ReleaseSlotOverlapMs, want)
		}
	}
	if prs[1].Durations["release"] != 240_000 {
		t.Fatalf("raw release latency = %d ms, want 240000 ms", prs[1].Durations["release"])
	}
}

// An explicit skip carries no timing. A missing or malformed stage remains
// unknown even when the publication and another stage can be verified.
func TestDeliveryReleaseWorkflowMissingAndSkipped(t *testing.T) {
	const at = "2026-12-04T00:12:00Z"
	run := dhRun{ID: 10, Attempt: 2, Branch: "main", Event: "workflow_dispatch", Status: "completed",
		Conclusion: ptr("success"), CreatedAt: "2026-12-03T23:59:50Z", StartedAt: "2026-12-04T00:00:00Z", UpdatedAt: at}
	gate := releaseWorkflowJob{Attempt: 2, ciJob: ciJob{
		Name: "gate", Status: "completed", Conclusion: ptr("success"), RunID: 10,
		StartedAt: run.StartedAt, CompletedAt: ptr("2026-12-04T00:10:00Z"),
	}, Steps: []releaseWorkflowStep{{Name: releaseSlotStep, Status: "completed", Conclusion: "skipped", StartedAt: at, EndedAt: at}}}
	publish := releaseWorkflowJob{Attempt: 2, ciJob: ciJob{
		Name: "publish", Status: "completed", Conclusion: ptr("success"), RunID: 10,
		StartedAt: "2026-12-04T00:11:00Z", CompletedAt: ptr(at),
	}}
	for _, tc := range []struct {
		name        string
		added       []releaseWorkflowStep
		wantPublish bool
		attempt     int64
		duplicate   bool
	}{
		{name: "absent qualification", wantPublish: true, attempt: 2},
		{name: "invalid qualification", wantPublish: true, attempt: 2, added: []releaseWorkflowStep{{
			Name: releaseQualificationStep, Status: "completed", Conclusion: "success", StartedAt: at, EndedAt: at,
		}}},
		{name: "wrong publishing attempt", attempt: 1},
		{name: "ambiguous publication", attempt: 2, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, p := gate, publish
			g.Steps = append(g.Steps, tc.added...)
			p.Attempt = tc.attempt
			runs := []dhRun{run}
			if tc.duplicate {
				other := run
				other.ID++
				runs = append(runs, other)
			}
			w, _, err := matchReleaseWorkflow(at, runs, func(r dhRun) ([]releaseWorkflowJob, error) {
				p.RunID = r.ID
				return []releaseWorkflowJob{g, p}, nil
			})
			if err != nil || (w != nil) != tc.wantPublish {
				t.Fatalf("publication match = %+v, error %v", w, err)
			}
			if !tc.wantPublish {
				return
			}
			for _, stage := range []struct {
				value *contract.DeliveryReleaseInterval
				want  string
			}{{w.SlotWait, "skipped"}, {w.Qualification, "unknown"}} {
				v := stage.value
				if v == nil || v.Status != stage.want || v.StartedAt != nil || v.CompletedAt != nil || v.DurationMs != nil {
					t.Fatalf("stage = %+v, want %s with no timings", v, stage.want)
				}
			}
			if overlap := releaseSlotOverlap(run.StartedAt, contract.DeliveryRelease{Published: at, Workflow: w}); overlap != nil {
				t.Fatalf("skipped slot produced overlap %d", *overlap)
			}
		})
	}
}
