package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestTaskOutcomeObservationOrder(t *testing.T) {
	now := time.Now()
	gap := taskProofObservation{id: "gap", at: now, verdict: "cannot_be_proven", reason: "Fixture unavailable"}
	proof := taskProofObservation{id: "check", at: now.Add(time.Minute), verdict: "proven"}
	failure := taskProofObservation{id: "failed check", at: now.Add(2 * time.Minute), verdict: "not_yet_proven"}
	if got := latestTaskProof([]taskProofObservation{proof, gap}); got != proof {
		t.Fatalf("late gap superseded a later affirmative check: %+v", got)
	}
	order := []taskProofObservation{gap, proof, failure}
	var permutations func(int)
	permutations = func(i int) {
		if i == len(order) {
			if got := latestTaskProof(order); got != failure {
				t.Fatalf("order %v returned %+v, want the latest failure", order, got)
			}
			return
		}
		for j := i; j < len(order); j++ {
			order[i], order[j] = order[j], order[i]
			permutations(i + 1)
			order[i], order[j] = order[j], order[i]
		}
	}
	permutations(0)
}

func TestTaskOutcomeViewsReadOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://github.com/example/release.git"})
	created := taskOutcomeSince.Add(time.Second)
	merged := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	headers := e.ownerHeaders()
	const requirement = "Verify the invented installation."
	tasks := make(map[string]string)
	sessions := make(map[string]string)
	keys := make(map[string]string)
	prs := make(map[string]deliveryMergedPR)
	for _, c := range []struct {
		name, state string
		installed   bool
	}{
		{"gap", "completed", true},
		{"replacement", "in_progress", true},
		{"report", "completed", false},
		{"lost", "failed", false},
		{"moving", "waiting", false},
		{"decision", "waiting", false},
		{"history", "failed", false},
		{"merged", "waiting", true},
	} {
		id, sid := newID(), newID()
		tasks[c.name], sessions[c.name] = id, sid
		at := created
		if c.name == "history" {
			at = taskOutcomeSince.Add(-time.Second)
		}
		lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,created_at,completion_requirements,wait_reason,directed_by)
		 VALUES ($1,$2,$3,$4,$5,$6,'Waiting on a dependency',$7)`,
			id, c.name, c.state, project, at, jsonBytes(doc{"liveCheck": requirement}), testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO session(id,task_id,title,project_id,directed_by) VALUES ($1,$2,$3,$4,$5)`,
			sid, id, c.name, project, testOwnerEmail)
		// Keep a current session visible even when the task lifecycle is terminal.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,task_id,session_id,project_id,state,started_at,directed_by)
		 VALUES ($1,'agent_run',$2,$3,$4,'running',$5,$6)`, newID(), id, sid, project, created, testOwnerEmail)
		if !c.installed {
			continue
		}
		pr := installedRecoveryTestPR(sid, merged)
		if c.name == "merged" {
			// External GitHub repositories can retain a merge as delivered
			// even though Fleet cannot verify installation on any target.
			pr.Repo, pr.URL, pr.Stage = "example/release", "https://github.com/example/release/pull/42", "merged"
			pr.ReleaseCovered, pr.InstalledOn, pr.ReleaseTarget = false, nil, ""
		}
		prs[c.name] = pr
		key := deliveryCheckKey(id, requirement, pr)
		keys[c.name] = key
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
		 VALUES($1,$2,$3,$4)`, id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), key)
	}
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{}',accepted_at=$2 WHERE id=$1`, tasks["report"], merged)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,addressed_to,state)
	 VALUES ($1,'operator_decision',$2,$3,'Review the invented decision',$4,$4,'open')`, newID(), project, tasks["decision"], testOwnerEmail)
	gapAt := merged.Add(3 * time.Minute)
	addCheck := func(name, key, state string, at time.Time, attempt int, report doc) string {
		id := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,started_at,ended_at,data)
		 VALUES($1,'agent_run',$2,'confirmed',$3,$4,$5,$6,$7)`,
			id, state, project, tasks[name], merged.Add(2*time.Minute), at, jsonBytes(doc{"report": report}))
		if attempt > 0 {
			lifecycleSQL(t, e, `INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
			 VALUES($1,$2,$3,$4,$5,$6)`, key, tasks[name], project, id, at.Add(time.Minute), attempt)
		}
		return id
	}
	gapRun := addCheck("gap", keys["gap"], "succeeded", gapAt, 1, doc{
		"outcome": "failed", "liveCheck": keys["gap"], "liveCheckGap": "missing_fixture", "summary": "Fixture unavailable",
	})
	prior := prs["replacement"]
	prior.HeadSHA = strings.Repeat("c", 40)
	addCheck("replacement", deliveryCheckKey(tasks["replacement"], requirement, prior), "failed", gapAt.Add(2*time.Minute), 1, doc{"outcome": "failed"})
	addCheck("replacement", keys["replacement"], "succeeded", gapAt, 1,
		doc{"outcome": "succeeded", "liveCheck": keys["replacement"]})
	// Compare entire protected rows (including states and timestamps), not only counts.
	readWrites := func() string {
		t.Helper()
		var snapshot string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT jsonb_build_array(
		 (SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM problem p WHERE project_id=$1),
		 (SELECT jsonb_agg(to_jsonb(w) ORDER BY id) FROM watch w WHERE project_id=$1),
		 (SELECT jsonb_agg(to_jsonb(q) ORDER BY id) FROM question q WHERE project_id=$1))::text`, project).Scan(&snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	checkViews := func(gapProof string) {
		t.Helper()
		before := readWrites()
		var home contract.HomeViewReply
		e.opInto(t, "home_view", doc{"projectIds": []string{project}}, headers, &home)
		var summary contract.DailySummaryViewReply
		e.opInto(t, "daily_summary_view", doc{}, headers, &summary)
		summaryMarks := make(map[string]bool)
		for _, row := range summary.Delivered.Rows {
			summaryMarks[row.Title] = valueOr(row.Unproven)
		}
		if _, ok := summaryMarks["report"]; ok || summary.Delivered.Count != 2 {
			t.Fatalf("Home summary reported a completion without a delivered change: %+v", summary.Delivered)
		}
		if gapMark, ok := summaryMarks["gap"]; !ok || gapMark != (gapProof != "proven") {
			t.Fatalf("Home summary gap mark = %v, present = %v, proof = %s", gapMark, ok, gapProof)
		}
		var page contract.TaskPageReply
		e.opInto(t, "task_page", doc{"projectId": []string{project}}, headers, &page)
		list := make(map[string]*contract.TaskOutcomeFacts)
		for _, task := range page.Tasks {
			list[task.Id] = task.Outcome
		}
		for _, c := range []struct{ name, outcome, delivery, proof string }{
			{"gap", "delivered", "installed", gapProof},
			{"replacement", "delivered", "installed", "proven"},
			{"report", "", "", ""},
			{"lost", "lost", "not_delivered", ""},
			{"moving", "moving", "not_delivered", ""},
			{"decision", "waiting_for_you", "not_delivered", ""},
			{"history", "", "", ""},
			{"merged", "moving", "merged", "not_yet_proven"},
		} {
			var detail contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": tasks[c.name]}, headers, &detail)
			homeFacts, seen := home.TaskOutcomes[sessions[c.name]]
			if c.outcome == "" {
				if detail.Outcome != nil || list[detail.Id] != nil || seen {
					t.Fatalf("%s gained a delivery outcome", c.name)
				}
				if c.name == "report" && detail.State != "completed" {
					t.Fatalf("report lifecycle = %s", detail.State)
				}
				continue
			}
			facts := detail.Outcome
			if facts == nil || !seen || facts.State != c.outcome || facts.Delivery != c.delivery || deref(facts.Proof) != c.proof {
				t.Fatalf("%s detail=%s home=%s", c.name, mustOutcomeJSON(t, facts), mustOutcomeJSON(t, homeFacts))
			}
			if c.name == "gap" && c.proof == "cannot_be_proven" && deref(facts.ProofReason) != "Fixture unavailable" {
				t.Fatalf("retained gap reason = %v", facts.ProofReason)
			}
			if want := mustOutcomeJSON(t, facts); mustOutcomeJSON(t, homeFacts) != want || mustOutcomeJSON(t, list[detail.Id]) != want {
				t.Fatalf("%s differs between detail, Home and page", c.name)
			}
		}
		if after := readWrites(); after != before {
			t.Fatal("outcome reads changed a Problem, watch or question")
		}
	}
	checkViews("cannot_be_proven")
	// The gap Problem materializes after the affirmative observation, which
	// arrives late. The report time orders the gap ahead of that proof.
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,
	 quiet_wakes,reopened,opened_at,seen_at,phase_at,severity)
	 VALUES($1,$2,'delivery-verification-gap','delivery-verification-gap',$3,'Fixture unavailable',$4,'open','new',
	  '','',1,0,0,0,$5,$5,$5,'normal')`, newID(), deliveryGapCause(tasks["gap"]), project,
		jsonBytes(doc{"taskId": tasks["gap"], "executionId": gapRun, "liveCheck": keys["gap"], "reason": "Fixture unavailable"}),
		gapAt.Add(3*time.Minute))
	checkViews("cannot_be_proven")
	addCheck("gap", keys["gap"], "succeeded", gapAt.Add(time.Minute), 0,
		doc{"outcome": "succeeded", "liveCheck": keys["gap"]})
	checkViews("proven")
	addCheck("gap", keys["gap"], "failed", gapAt.Add(2*time.Minute), 2, doc{"outcome": "failed"})
	checkViews("not_yet_proven")
}

func mustOutcomeJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
