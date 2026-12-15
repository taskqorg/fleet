package main

import (
	"strings"
	"testing"
)

const experimentValidVerdict = "Verdict: confirmed, 12/12 runs\nRecommendation: adopt\nNext tasks: none"

// Requirement: docs/contracts/task-lifecycle.md (experiment tasks). The grammar cases run on every route.
var experimentVerdictCases = []struct {
	name, summary string
	ok            bool
}{
	{"none", "done", false},
	{"no recommendation", "Verdict: confirmed, 12/12 runs\nNext tasks: none", false},
	{"no next tasks", "Verdict: confirmed, 12/12 runs\nRecommendation: adopt", false},
	{"bare status", "Verdict: refuted\nRecommendation: drop\nNext tasks: none", false},
	{"punctuation evidence", "Verdict: confirmed !\nRecommendation: adopt\nNext tasks: none", false},
	{"ellipsis evidence", "Verdict: refuted …\nRecommendation: drop\nNext tasks: none", false},
	{"linked status", "Verdict: [confirmed](https://example.invalid)\nRecommendation: adopt\nNext tasks: none", false},
	{"blank fields", "Verdict: confirmed,\nRecommendation:\nNext tasks: none", false},
	{"inconclusive without missing evidence", "Verdict: inconclusive, only 2 runs\nRecommendation: retry\nNext tasks: none", false},
	{"inconclusive blank missing evidence", "Verdict: inconclusive, only 2 runs\nMissing evidence:\nRecommendation: retry\nNext tasks: none", false},
	{"unknown status", "Verdict: maybe, 2 runs\nRecommendation: retry\nNext tasks: none", false},
	{"confirmed", experimentValidVerdict, true},
	{"markdown labels", "**Verdict:** `confirmed`, 12/12 runs\n- Recommendation: adopt\nNext tasks: none", true},
	{"linked evidence", "Verdict: confirmed, [12/12 runs](https://example.invalid)\nRecommendation: adopt\nNext tasks: none", true},
	{"empty next tasks", "Verdict: confirmed, 12/12 runs\nRecommendation: adopt\nNext tasks:", true},
	{"inconclusive", "Verdict: inconclusive, only 2 runs\nMissing evidence: 10 more runs\nRecommendation: retry\nNext tasks: none", true},
}

func refusedForVerdict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no verdict, no close")
}

// Each route through the one owner: worker_done (the submitted report), acceptance and completion with gap (the
// latest succeeded agent report). Delivery reconciliation is covered in TestDeliveredTaskAcceptance.
func TestExperimentVerdictRoutes(t *testing.T) {
	e := openTestCoordinator(t, false)
	newExperiment := func(t *testing.T, summary *string) (id, run string) {
		t.Helper()
		id, sid := newID(), newID()
		run = newID()
		state := "running"
		if summary != nil {
			state = "succeeded"
		}
		lifecycleTask(t, e, id, sid, run, state)
		lifecycleSQL(t, e, `UPDATE task SET state='failed', completion_requirements='{"experiment":true}' WHERE id=$1`, id)
		if summary != nil {
			lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('report',jsonb_build_object('outcome','succeeded','summary',$2::text)) WHERE id=$1`, run, *summary)
		}
		return id, run
	}
	stored := map[string]func(q *Request, id string) error{
		"acceptance": func(q *Request, id string) error {
			return acceptTaskResult(q, id, testOwnerEmail, nil, acceptanceBasis{policy: "test"})
		},
		"complete_with_gap": func(q *Request, id string) error {
			_, err := taskTransition(q, id, "delivered_with_gap", "")
			return err
		},
	}
	for _, tc := range experimentVerdictCases {
		t.Run("worker_done/"+tc.name, func(t *testing.T) {
			_, run := newExperiment(t, nil)
			got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded", "summary": tc.summary})
			refused := got.Action == "rejected" && deref(got.Code) == experimentVerdictCode
			if refused == tc.ok || refused && !strings.Contains(deref(got.Reason), "no verdict, no close") {
				t.Fatalf("worker_done = %+v, ok want %v", got, tc.ok)
			}
		})
		for route, call := range stored {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				summary := tc.summary
				id, _ := newExperiment(t, &summary)
				err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return call(q, id) })
				if refusedForVerdict(err) == tc.ok {
					t.Fatalf("%s = %v, ok want %v", route, err, tc.ok)
				}
			})
		}
	}
	// The latest succeeded agent report counts: a later reportless turn, failed report or reportless pipeline run does
	// not hide it, and a task with no succeeded report is refused.
	for _, tc := range []struct {
		name, later string
		verdict, ok bool
	}{
		{"no report", "", false, false},
		{"verdict then reportless turn", `{}`, true, true},
		{"verdict then failed report", `{"report":{"outcome":"failed","summary":"x"}}`, true, true},
		{"verdict then reportless pipeline", "pipeline", true, true},
	} {
		for route, call := range stored {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				var summary *string
				if tc.verdict {
					v := experimentValidVerdict
					summary = &v
				}
				id, run := newExperiment(t, summary)
				if tc.later != "" {
					later := newID()
					lifecycleTask(t, e, newID(), newID(), later, "succeeded")
					kind, data := "agent_run", tc.later
					if tc.later == "pipeline" {
						kind, data = "pipeline_run", `{}`
					}
					lifecycleSQL(t, e, `UPDATE execution e SET task_id=r.task_id, session_id=r.session_id, kind=$3::execution_kind, data=$4::jsonb
						FROM execution r WHERE e.id=$1 AND r.id=$2`, later, run, kind, data)
				}
				err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return call(q, id) })
				if refusedForVerdict(err) == tc.ok {
					t.Fatalf("%s = %v, ok want %v", route, err, tc.ok)
				}
			})
		}
	}
}
