package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestProblemRecoverSupersede(t *testing.T) {
	e := openTestCoordinator(t, false)
	const (
		project          = "recovery-duplicate"
		bot              = "fixture-supersede-duty"
		dutyRun          = "fixture-supersede-duty-run"
		source           = "fixture-supersede-source"
		sourceRun        = "fixture-supersede-source-run"
		duplicate        = "fixture-supersede-duplicate"
		check            = "Confirm the fix in production"
		installedVersion = "1.261201.4"
		reason           = "The installed fix resolves the same regression."
	)
	var created map[string]any
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": "https://github.com/taskqorg/fleet.git"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Recovery fixture."}},
	}}, e.ownerHeaders(), &created)
	lifecycleSQL(t, e, "INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)", bot, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
		VALUES ($1,1,'Duty','Recovery','pm','','','','UTC',true,'{"problems":{"system":true}}')`, bot)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,bot_id,directed_by)
		VALUES ($1,'agent_run','running','confirmed',$2,$3)`, dutyRun, bot, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state,completion_requirements,expected_outcome)
		VALUES ($1,$3,'Fix','completed',jsonb_build_object('liveCheck',$4::text),NULL),
		($2,$3,'Duplicate','in_progress','{}','Landing: wait — live check: verify the duplicate report')`, source, duplicate, project, check)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		task, err := taskLoad(q, duplicate)
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, task, "", "", "Waiting for delivery", "delivery")
	}); err != nil {
		t.Fatal(err)
	}
	problem := assertTaskRecoveryProblem(t, e, duplicate, "delivery", "Waiting for delivery")
	var sourceCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT code FROM task WHERE id=$1", source).Scan(&sourceCode); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "healthy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldDir, oldVersion := releaseDir, version
	t.Cleanup(func() { releaseDir, version = oldDir, oldVersion })
	releaseDir, version = func() string { return dir }, installedVersion
	lifecycleSQL(t, e, "INSERT INTO host (id,host_id,holder) VALUES ('host:fixture-supersede','fixture-supersede',$1)", testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload)
		VALUES ('fixture-supersede',now(),jsonb_build_object('version',$1::text))`, installedVersion)

	now := time.Now().UTC()
	merge := strings.Repeat("b", 40)
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 12, URL: "https://github.com/taskqorg/fleet/pull/12",
		HeadSHA: strings.Repeat("a", 40), MergeSHA: merge, ReleaseTarget: merge, Release: "v" + installedVersion, ReleaseCovered: true,
		Stage: "installed", Delivered: true, MergedAt: now.Add(-2 * time.Minute).Format(time.RFC3339),
		DeliveredAt: now.Add(-time.Minute).Format(time.RFC3339),
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: installedVersion}}}
	putProof := func(proof deliveryMergedPR) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
			VALUES ($1,$2,$3,$4) ON CONFLICT(task_id) DO UPDATE SET proof=excluded.proof,verification_key=excluded.verification_key`,
			source, project, jsonBytes(deliverySnapPR{deliveryMergedPR: proof, SnapDelivered: proof.Delivered}), deliveryCheckKey(source, check, proof))
	}
	run := func(caller string, input doc, want int, message string) contract.ProblemRecoverReply {
		t.Helper()
		input["id"], input["reason"] = problem, reason
		var result any
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = caller
			var err error
			result, err = e.app.runOp(q, "problem_recover", jsonBytes(input), nil)
			return err
		})
		if want == 200 {
			if err != nil {
				t.Fatal(err)
			}
			return result.(contract.ProblemRecoverReply)
		}
		var refused *HTTPError
		if !errors.As(err, &refused) || refused.Code != want || !strings.Contains(err.Error(), message) {
			t.Fatalf("want %d %q, got %v", want, message, err)
		}
		return contract.ProblemRecoverReply{}
	}
	input := func() doc { return doc{"action": "supersede", "sourceTaskId": sourceCode, "prUrl": pr.URL} }
	checkSupersession := func(status, reason string) {
		t.Helper()
		var result any
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = "execution:" + dutyRun
			var err error
			result, err = e.app.runOp(q, "problem_get", jsonBytes(doc{"id": problem, "sourceTaskId": sourceCode, "prUrl": pr.URL}), nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		recovery := result.(contract.ProblemGetReply).Recovery
		if recovery != nil {
			for _, item := range recovery.Actions {
				if item.Action == "supersede" && item.Status == status && deref(item.Reason) == reason {
					return
				}
			}
		}
		t.Fatalf("want supersede %s with reason %q, got %+v", status, reason, recovery)
	}
	caller := "execution:" + dutyRun
	run(caller, doc{"action": "offer"}, 409, "waiting for the required verified delivery")
	run(caller, doc{"action": "unknown"}, 400, "Expected retry, offer, fail or supersede")
	run("", input(), 403, "assigned duty bot")
	run(caller, doc{"action": "supersede", "sourceTaskId": source}, 400, "requires sourceTaskId and prUrl")
	run(caller, input(), 409, "no retained delivery proof")
	mergedOnly := pr
	mergedOnly.Stage = "merged"
	putProof(mergedOnly)
	run(caller, input(), 409, "no verified merge and installation")
	putProof(pr)
	wrong := input()
	wrong["prUrl"] = "https://github.com/taskqorg/fleet/pull/13"
	run(caller, wrong, 409, "no verified merge and installation")
	checkSupersession("needs_evidence", "The sibling task's current delivery and live check are unverified")
	run(caller, input(), 409, "live check are unverified")
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,project_id,ended_at,data)
		VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,now(),
		jsonb_build_object('report',jsonb_build_object('outcome','succeeded','liveCheck',$4::text)))`,
		sourceRun, source, project, deliveryCheckKey(source, check, pr))

	lifecycleSQL(t, e, "INSERT INTO task (id,project_id,title,state) VALUES ('fixture-foreign-source','fleet','Other project','completed')")
	foreign := input()
	foreign["sourceTaskId"] = "fixture-foreign-source"
	run(caller, foreign, 409, "different completed task in the same project")
	lifecycleSQL(t, e, `INSERT INTO task_dependency(task_id,depends_on_task_id,kind)
		VALUES ($1,'fixture-foreign-source','blocks')`, duplicate)
	lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id='fixture-foreign-source'")
	run(caller, input(), 409, "unresolved dependency")
	lifecycleSQL(t, e, "DELETE FROM task_dependency WHERE task_id=$1", duplicate)

	lifecycleSQL(t, e, "UPDATE host_observation SET payload='{\"version\":\"1.261201.3\"}' WHERE id='fixture-supersede'")
	run(caller, input(), 409, "not confirmed installed on the current rollout")
	lifecycleSQL(t, e, "UPDATE host_observation SET payload=jsonb_build_object('version',$1::text) WHERE id='fixture-supersede'", installedVersion)
	lifecycleSQL(t, e, "UPDATE task SET state='paused' WHERE id=$1", duplicate)
	run(caller, input(), 409, "open, unpaused task")
	lifecycleSQL(t, e, "UPDATE task SET state='in_progress' WHERE id=$1", duplicate)
	for _, destination := range []string{"https://github.com/taskqorg/fleet/pull/13", "https://gitlab.example.com/fixture/project/-/merge_requests/12"} {
		lifecycleSQL(t, e, "UPDATE task SET result_destination=$2 WHERE id=$1", duplicate, destination)
		run(caller, input(), 409, "conflicts with the duplicate")
	}
	lifecycleSQL(t, e, "UPDATE task SET result_destination=NULL WHERE id=$1", duplicate)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,task_id,project_id)
		VALUES ('fixture-duplicate-run','agent_run','running','confirmed',$1,$2)`, duplicate, project)
	run(caller, input(), 409, "work or an answer continuation is pending")
	lifecycleSQL(t, e, "UPDATE execution SET state='failed' WHERE id='fixture-duplicate-run'")

	checkSupersession("eligible", "")
	out := run(caller, input(), 200, "")
	if out.Problem.State != "closed" || !strings.Contains(out.Problem.Note, sourceCode+" ("+pr.URL+")") ||
		!strings.Contains(out.Problem.Note, reason) || out.QuestionId != nil || out.ExecutionId != nil {
		t.Fatalf("unexpected supersession: %+v", out)
	}
	var state, sourceState string
	var accepted, copiedProof, audited bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,s.state,t.accepted_at IS NOT NULL,
		EXISTS(SELECT 1 FROM task_delivery_result WHERE task_id=t.id),
		EXISTS(SELECT 1 FROM audit_log WHERE target='task:'||t.id AND field='superseded_by'
			AND value->>'taskId'=s.id AND value->'delivery'->>'mergeSha'=$3)
		FROM task t CROSS JOIN task s WHERE t.id=$1 AND s.id=$2`, duplicate, source, pr.MergeSHA).
		Scan(&state, &sourceState, &accepted, &copiedProof, &audited); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" || sourceState != "completed" || accepted || copiedProof || !audited {
		t.Fatalf("state=%s source=%s accepted=%t copied proof=%t audited=%t", state, sourceState, accepted, copiedProof, audited)
	}
	run(caller, input(), 409, "open task recovery Problem")
}

func TestInstalledSupersedingDelivery(t *testing.T) {
	policy := deliveryProjectPolicy{repos: map[string]bool{"github.com/taskqorg/fleet": true}}
	sha := strings.Repeat("a", 40)
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 12, URL: "https://github.com/taskqorg/fleet/pull/12",
		HeadSHA: sha, MergeSHA: sha, ReleaseTarget: sha, Release: "ui-1.261201.1-v1.261201.4", ReleaseCovered: true,
		Stage: "installed", Delivered: true, MergedAt: "2026-12-01T00:00:00Z", DeliveredAt: "2026-12-01T00:01:00Z",
		InstalledOn: []taskDeliveryHostProof{{Target: "site", Version: "1.261201.4"}}}
	if !installedSupersedingDelivery(pr, policy) {
		t.Fatal("verified site installation was refused")
	}
	for _, tc := range []struct {
		name   string
		change func(*deliveryMergedPR)
	}{
		{"rollback", func(p *deliveryMergedPR) { p.RollbackConfirmed = true }},
		{"no merge SHA", func(p *deliveryMergedPR) { p.MergeSHA = "" }},
		{"no release ancestry", func(p *deliveryMergedPR) { p.ReleaseCovered = false }},
		{"repo outside project", func(p *deliveryMergedPR) { p.Repo = "fixture/other" }},
		{"no site proof", func(p *deliveryMergedPR) {
			p.InstalledOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261201.4"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := pr
			tc.change(&proof)
			if installedSupersedingDelivery(proof, policy) {
				t.Fatal("accepted invalid installation proof")
			}
		})
	}
}
