package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"fleet/contract"
	"fleet/coordinator/db"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDeliveryCIObservation(t *testing.T) {
	now := time.Now()
	ready := now.Add(-prCIMissingAfter)
	head := strings.Repeat("a", 40)
	pr := ghPull{Number: 1543}
	pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = head, githubPublicRepo, "main"
	run := ghRun{ID: 20, Attempt: 2, HeadSHA: head, Status: "in_progress"}
	job := deliveryCIJob{ID: 30, RunID: run.ID, RunAttempt: run.Attempt, Name: "app",
		HeadSHA: head, Status: "completed", Conclusion: "failure"}
	job.Steps = []struct{ Name, Conclusion string }{{"Checkout", "success"}, {"Contract lint", "failure"}}
	failed := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{job})
	if failed == nil || failed.Check != "app / Contract lint" ||
		failed.URL != "https://github.com/taskqorg/fleet/actions/runs/20/job/30" || failed.Head != head {
		t.Fatalf("failed job message: %+v", failed)
	}
	for _, tc := range []struct {
		name string
		edit func(*deliveryCIJob)
	}{
		{"optional job", func(j *deliveryCIJob) { j.Name = "design-approval" }},
		{"old head", func(j *deliveryCIJob) { j.HeadSHA = strings.Repeat("b", 40) }},
		{"old attempt", func(j *deliveryCIJob) { j.RunAttempt-- }},
		{"other run", func(j *deliveryCIJob) { j.RunID-- }},
		{"successful job", func(j *deliveryCIJob) { j.Conclusion = "success" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := job
			tc.edit(&candidate)
			if got := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{candidate}); got != nil {
				t.Fatalf("unexpected alert: %+v", got)
			}
		})
	}
	if got := deliveryCIObservation(pr, ready, now, ghRun{}, nil); got != nil {
		t.Fatalf("alert at exactly ten minutes: %+v", got)
	}
	later := now.Add(time.Second)
	if got := deliveryCIObservation(pr, time.Time{}, later, ghRun{}, nil); got != nil {
		t.Fatalf("unknown readiness reported missing: %+v", got)
	}
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got == nil ||
		got.URL != "https://github.com/taskqorg/fleet/pull/1543/checks" {
		t.Fatalf("missing CI alert: %+v", got)
	}
	for _, status := range []string{"queued", "in_progress", "completed"} {
		run.Status, run.Conclusion = status, "success"
		if got := deliveryCIObservation(pr, ready, later, run, nil); got != nil {
			t.Fatalf("%s run reported missing: %+v", status, got)
		}
	}
	pr.Draft = true
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got != nil {
		t.Fatalf("draft reported missing: %+v", got)
	}
}

func TestDeliveryRecoveryProgress(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name        string
		observation deliveryRecoveryObservation
		reviewed    bool
		want        deliveryRecoveryCode
	}{
		{"draft", deliveryRecoveryObservation{draft: true}, false, deliveryDraft},
		{"rebase", deliveryRecoveryObservation{rebase: true, mergeState: "need_rebase"}, true, deliveryRebase},
		{"required check failed", deliveryRecoveryObservation{check: "go", running: true}, false, deliveryCheckFailed},
		{"pipeline failed", deliveryRecoveryObservation{check: "unit"}, true, deliveryCheckFailed},
		{"checks running", deliveryRecoveryObservation{running: true}, false, ""},
		{"merge queued", deliveryRecoveryObservation{queued: true}, true, ""},
		{"missing exact-head review", deliveryRecoveryObservation{}, false, deliveryReview},
		{"merge idle", deliveryRecoveryObservation{mergeState: "clean"}, true, deliveryMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.observation.head = head
			if got := tc.observation.work(tc.reviewed).code; got != tc.want {
				t.Fatalf("work = %q, want %q", got, tc.want)
			}
		})
	}
	o := deliveryRecoveryObservation{head: head, check: "go", firstLine: "example.go: error: invented failure"}
	fingerprint := o.fingerprint(deliveryCheckFailed)
	var history deliveryRecoveryAdmission
	for _, want := range []deliveryRecoveryRung{
		deliverySameSession, deliveryOtherHost, deliveryStrongerClass, deliveryOtherAgent, deliveryPerson, deliveryPerson,
	} {
		o.head = strings.Repeat("b", 40)
		got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed))
		if got != want {
			t.Fatalf("unchanged diagnostic landed on rung %d, want %d", got, want)
		}
		history = deliveryRecoveryAdmission{Fingerprint: fingerprint, Rung: got}
	}
	o.firstLine = "example.go: error: different invented failure"
	if got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed)); got != deliverySameSession {
		t.Fatalf("changed diagnostic landed on rung %d, want %d", got, deliverySameSession)
	}
	// Run-specific numbers and ids do not make a new diagnostic.
	o.firstLine = "error: job 4107 failed after 93s at 0a1b2c3d4e"
	first := o.fingerprint(deliveryCheckFailed)
	o.firstLine = "error: job 4212 failed after 101s at 9f8e7d6c5b"
	if o.fingerprint(deliveryCheckFailed) != first {
		t.Fatal("run-specific text changed the diagnostic fingerprint")
	}
}

func TestDeliveryRecoveryQueuesOneTurnWithoutSpendingPlacementBudget(t *testing.T) {
	e := openTestCoordinator(t, false)
	// The retained row is per task: only the target change past merge silences recovery.
	for _, tc := range []struct {
		name, retained string // retained: a stage, or the raw record when it is JSON
		other, closed  bool   // other: the row describes another change of the task; closed: the forge closed the target
		repaired       bool   // the record then becomes readable as the target change past merge
		second         bool   // the task has a second open change, number 43
		spent          bool   // the change already had every recovery turn it may get
		want           int
		problem        deliveryRecoveryCode
	}{
		{name: "no retained delivery", want: 1},
		{name: "retained open request", retained: string(contract.DeliveryStagePrOpen), want: 1},
		{name: "retained failed request", retained: string(contract.DeliveryStagePrFailed), want: 1},
		{name: "retained merge", retained: string(contract.DeliveryStageMerged)},
		{name: "retained installation", retained: string(contract.DeliveryStageInstalled)},
		{name: "retained merge of another change", retained: string(contract.DeliveryStageMerged), other: true, want: 1},
		{name: "retained open request of another change", retained: string(contract.DeliveryStagePrOpen), other: true, want: 1},
		{name: "retained closed request", retained: "closed", closed: true, problem: deliveryClosed},
		{name: "retained ambiguous match", retained: "ambiguous", want: 1},
		{name: "unreadable retained record", retained: `"invented"`, problem: deliveryUnread, repaired: true},
		{name: "unreadable retained record of this change", retained: `{"number":42,"stage":7}`, problem: deliveryUnread, repaired: true},
		{name: "unreadable retained record of another change", retained: `{"number":41,"stage":7}`, other: true, want: 1},
		{name: "unreadable retained record with two changes", retained: `"invented"`, second: true, want: 1},
		{name: "turn limit", spent: true, want: deliveryRecoveryTurnLimit, problem: deliveryExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := strings.ReplaceAll(tc.name, " ", "-")
			project, repo := "invented-recovery-"+slug, "invented/"+slug
			e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
				"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
					"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": "release"}},
					"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
			}}, e.ownerHeaders(), &doc{})
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof' WHERE id=$1", id, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,turns,execution_id)
			 VALUES($1,$2,now()-interval '1 minute',2,$3)`, id, project, run)
			head, branch := strings.Repeat("a", 40), "fleet/"+sid
			url := "https://github.com/" + repo + "/pull/42"
			if tc.retained != "" {
				proof := deliveryMergedPR{Repo: repo, Number: 42, URL: url, Branch: branch, HeadSHA: head, Stage: tc.retained}
				if tc.other {
					proof.Number, proof.URL, proof.Branch = 41, "https://github.com/"+repo+"/pull/41", "fleet/"+newID()
				}
				raw := jsonBytes(deliverySnapPR{deliveryMergedPR: proof})
				if json.Valid([]byte(tc.retained)) {
					raw = []byte(tc.retained)
					if strings.HasPrefix(tc.retained, "{") {
						raw = []byte(strings.Replace(tc.retained, "{", `{"branch":"`+proof.Branch+`",`, 1))
					}
				}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
					id, project, raw, deliveryCheckKey(id, "", proof))
			}
			ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
			numbers := []int64{42}
			if tc.second {
				numbers = append(numbers, 43)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				for _, number := range numbers {
					if err := audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: &run, Number: number, State: "OPEN", IsDraft: true,
						Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("release"),
					}, auditExtra{ProjectID: ptr(project)}); err != nil {
						return err
					}
				}
				for turn := range deliveryRecoveryTurnLimit {
					if !tc.spent {
						break
					}
					// Every earlier turn met a different diagnostic, so no ladder ever ran out.
					if err := audit(q, "task:"+id, "delivery-recovery-admission", nil, deliveryRecoveryAdmission{
						Change:      deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "42"}}.key(),
						Fingerprint: fmt.Sprint("invented-", turn),
					}, auditExtra{ProjectID: ptr(project)}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			read := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
				if projectID == project && tool == "delivery_required_branch" && tc.closed {
					return jsonBytes(doc{"name": branch}), nil
				}
				number, _ := strconv.ParseInt(args["number"], 10, 64)
				if projectID != project || tool != "pull_get" || !slices.Contains(numbers, number) {
					t.Fatalf("unexpected forge read %s/%s: %v", projectID, tool, args)
				}
				pr := ghPull{Number: number, Draft: true, State: "open", URL: url}
				if tc.closed {
					pr.State = "closed"
				}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "release"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			}
			// refused: the lowest rung a later pass tried and could not route, or -1.
			observed := func() (admissions, refused, placement int, problem string) {
				t.Helper()
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
					(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission'),
					coalesce((SELECT min((value->>'rung')::int) FROM audit_log WHERE target='task:'||$1 AND field=$3),-1),
					(SELECT turns FROM task_recovery WHERE task_id=$1),
					coalesce((SELECT data->>'code' FROM problem WHERE cause=$2 AND state='open'),'')`,
					id, taskRecoveryCause(id, deliveryRecoveryCause), string(deliveryRoute)).Scan(&admissions, &refused, &placement, &problem); err != nil {
					t.Fatal(err)
				}
				return
			}
			for range 2 {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
			}
			admissions, refused, placement, problem := observed()
			if admissions != tc.want || refused != -1 || placement != 2 || problem != string(tc.problem) {
				t.Fatalf("delivery admissions = %d, refused rung = %d, placement turns = %d, problem = %q, want %d, -1, 2 and %q",
					admissions, refused, placement, problem, tc.want, tc.problem)
			}
			if tc.problem != "" {
				// A raised Problem is written once: later passes with the same facts leave its row alone.
				written := func() (version string) {
					t.Helper()
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT xmin::text FROM problem WHERE cause=$1`,
						taskRecoveryCause(id, deliveryRecoveryCause)).Scan(&version); err != nil {
						t.Fatal(err)
					}
					return
				}
				first := written()
				for range 3 {
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
				}
				if again := written(); again != first {
					t.Fatalf("repeated passes rewrote the Problem: row version %s, then %s", first, again)
				}
			}
			if tc.repaired {
				proof := deliveryMergedPR{Repo: repo, Number: 42, URL: url, Branch: branch, HeadSHA: head, Stage: string(contract.DeliveryStageMerged)}
				lifecycleSQL(t, e, `UPDATE task_delivery_result SET proof=$2 WHERE task_id=$1`, id, jsonBytes(deliverySnapPR{deliveryMergedPR: proof}))
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
				if admissions, _, _, problem := observed(); admissions != 0 || problem != "" {
					t.Fatalf("after the record became readable: admissions = %d, problem = %q, want none", admissions, problem)
				}
			}
			if tc.second {
				return // A record that names no change raises nothing when the task has two; each is judged by its own observation.
			}
			if tc.want != 1 {
				return
			}
			// The admitted turn ended and left the same diagnostic: the same-session rung is not admitted again,
			// and the later rungs have no route in this fixture.
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()
				WHERE task_id=$1 AND ended_at IS NULL`, id)
			for range 2 {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
			}
			admissions, refused, placement, problem = observed()
			if admissions != 1 || refused != int(deliveryOtherHost) || placement != 2 || problem != string(deliveryRoute) {
				t.Fatalf("after the ended turn: admissions = %d, lowest refused rung = %d, placement turns = %d, problem = %q, want 1, %d, 2 and %q",
					admissions, refused, placement, problem, deliveryOtherHost, deliveryRoute)
			}
			// Later passes refuse the same rungs for the same reasons and record nothing more.
			refusals := func() (n int) {
				t.Helper()
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field=$2`,
					id, string(deliveryRoute)).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			recorded := refusals()
			for range 3 {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
			}
			if again := refusals(); recorded != int(deliveryPerson-deliveryOtherHost) || again != recorded {
				t.Fatalf("route refusals = %d, then %d after three more passes, want %d both times",
					recorded, again, deliveryPerson-deliveryOtherHost)
			}
		})
	}
}

func TestWorkerDoneRejectsIncompletePublishedChange(t *testing.T) {
	e := openTestCoordinator(t, false)
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, provider, repo, facts string
		draft                       bool
		want                        deliveryRecoveryCode
	}{
		{"draft", "github", githubPublicRepo, "{}", true, deliveryDraft},
		{"required check", "github", githubPublicRepo, `{"statusCheckRollup":[{"name":"go","status":"completed","conclusion":"failure"}]}`, false, deliveryCheckFailed},
		{"failed pipeline", "gitlab", "invented/repo", `{"headPipeline":{"sha":"` + head + `","status":"failed"}}`, false, deliveryCheckFailed},
		{"advisory failure leaves missing review", "github", githubPublicRepo, `{"statusCheckRollup":[{"name":"advisory","status":"completed","conclusion":"failure"}]}`, false, deliveryReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "running")
			for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
				lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				record := contract.PublishingHostRecord{
					ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 42, State: "OPEN",
					IsDraft: tc.draft, Provider: tc.provider, Repo: tc.repo, Branch: "fleet/" + sid,
					HeadSha: head, Result: json.RawMessage(tc.facts),
				}
				if err := audit(q, "publishing:"+tc.repo, "status", nil, record, auditExtra{ProjectID: ptr("specq")}); err != nil {
					return err
				}
				if tc.draft {
					return nil
				}
				record.Result = json.RawMessage(`{}`)
				return audit(q, "publishing:"+tc.repo, "request_merge", nil, record, auditExtra{ProjectID: ptr("specq")})
			}); err != nil {
				t.Fatal(err)
			}
			got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
			if got.Action != "rejected" || deref(got.Code) != string(tc.want) {
				t.Fatalf("worker_done = %+v, want rejection %s", got, tc.want)
			}
		})
	}
}

func TestGitLabDeliveryRecoveryObservesTargetAndPipeline(t *testing.T) {
	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "gitlab"}, worker: db.DeliveryCIWorkersRow{
		Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2",
	}}
	for _, tc := range []struct {
		mergeState, pipeline, target string
		want                         deliveryRecoveryCode
		bad                          bool
	}{
		{"need_rebase", "failed", "release/v2", deliveryRebase, false},
		{"ci_must_pass", "failed", "release/v2", deliveryCheckFailed, false},
		{"ci_still_running", "running", "release/v2", "", false},
		{"ci_still_running", "success", "release/v2", "", false}, // a merge train pipeline runs beside the head pipeline
		{"mergeable", "success", "release/v2", "", false},
		{"mergeable", "success", "main", "", true},
	} {
		t.Run(tc.mergeState+"/"+tc.target, func(t *testing.T) {
			read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_mr":
					return jsonBytes(glMR{IID: 42, SHA: head, State: "opened", SourceProjectID: 1, TargetProjectID: 1,
						SourceBranch: target.worker.Branch, TargetBranch: tc.target, DetailedMergeStatus: tc.mergeState, MergeWhenPipelineSucceeds: true,
						HeadPipeline: &glMRPipeline{ID: 3, SHA: head, Status: tc.pipeline}}), nil
				case "pipeline_jobs":
					return []byte(`[{"id":6,"name":"optional","status":"failed","allow_failure":true},{"id":7,"name":"unit","status":"failed"}]`), nil
				case "job_log":
					if fields["job_id"] != "7" {
						t.Fatalf("requested the advisory job: %v", fields)
					}
					return []byte(`{"text":"preamble\nerror: invented fixture\nERROR: Job failed"}`), nil
				default:
					t.Fatalf("unexpected read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitLabRecovery(t.Context(), target, read)
			if (err != nil) != tc.bad || got.work(true).code != tc.want && !tc.bad {
				t.Fatalf("observation %+v, error %v, want %s", got, err, tc.want)
			}
			if tc.want == deliveryCheckFailed && (got.check != "unit" || got.firstLine != "error: invented fixture") {
				t.Fatalf("wrong failure fingerprint facts: %+v", got)
			}
		})
	}
}

func TestDeliveryRecoveryRefusalsHaveAnAuthorizedControl(t *testing.T) {
	for code, route := range deliveryProblemRoutes {
		if route.control == "" {
			t.Errorf("%s leaves no next action", code)
		}
		if !route.person {
			switch code {
			case deliveryHeld, deliveryVeto, deliveryDecision, deliveryReplyPending:
				// An existing release, resume, decision or reply owns the task.
			default:
				t.Errorf("%s has neither an existing authorized control nor a person", code)
			}
		}
	}
}

func TestDeliveryRecoveryExhaustionRoutesToPerson(t *testing.T) {
	e := openTestCoordinator(t, false)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", id)
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delivery"},
		worker: db.DeliveryCIWorkersRow{TaskID: &id, SessionID: &sid, ExecutionID: run, Number: "42"}}
	for range 2 {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, id)
			if err != nil {
				return err
			}
			return deliveryRecoveryProblem(q, task, target, strings.Repeat("a", 40), deliveryExhausted,
				"The same required check failed after every eligible recovery turn")
		}); err != nil {
			t.Fatal(err)
		}
	}
	problem := assertTaskRecoveryProblem(t, e, id, deliveryRecoveryCause, "The same required check failed")
	var questions, ownerQuestions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM question WHERE task_id=$1 AND state='open'),
		(SELECT count(*) FROM question qq JOIN problem p ON p.question_id=qq.id
		 WHERE p.id=$2 AND qq.state='open' AND qq.addressed_to=$3)`, id, problem, testOwnerEmail).Scan(&questions, &ownerQuestions); err != nil {
		t.Fatal(err)
	}
	if questions != 1 || ownerQuestions != 1 {
		t.Fatalf("open questions = %d, addressed to owner = %d", questions, ownerQuestions)
	}
}

func TestGitHubDeliveryRecoveryReadsOnlyRequiredCurrentHead(t *testing.T) {
	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Slug: "invented/delivery"},
		worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2"},
	}
	pr := ghPull{Number: 42, State: "open", MergeState: "blocked"}
	pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = target.ref.Slug, target.worker.Branch, head
	pr.Base.Ref = target.worker.BaseBranch
	read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
		switch tool {
		case "pull_get":
			return jsonBytes(pr), nil
		case "delivery_required_checks":
			return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint","integration_id":19}]}}]`), nil
		case "delivery_required_branch":
			return []byte(`{"name":"release/v2"}`), nil
		case "delivery_check_runs":
			return jsonBytes(doc{"total_count": 3, "check_runs": []doc{
				{"id": 4, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "failure", "app": doc{"id": 19}},
				{"id": 5, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "success", "app": doc{"id": 12}},
				{"id": 7, "name": "optional", "head_sha": head, "status": "completed", "conclusion": "failure"},
			}}), nil
		case "delivery_check_annotations":
			if fields["id"] != "4" {
				t.Fatalf("read annotation for unrequired check: %v", fields)
			}
			return []byte(`[{"annotation_level":"warning","message":"unused"},{"annotation_level":"failure","message":"error: invented fixture"}]`), nil
		default:
			t.Fatalf("unexpected forge read %s", tool)
			return nil, nil
		}
	}
	o, err := observeGitHubRecovery(t.Context(), target, read)
	if err != nil || o.check != "lint" || o.firstLine != "error: invented fixture" || o.work(false).code != deliveryCheckFailed {
		t.Fatalf("incorrect failure observation %+v, error %v", o, err)
	}
}

func TestGitHubDeliveryRecoveryObservesMergeQueue(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Slug: "invented/delivery"},
		worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2"},
	}
	entry := func(state, entry, head string) []byte {
		e := any(nil)
		if entry != "" {
			e = doc{"state": entry}
		}
		return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
			"number": 42, "state": state, "headRefOid": head, "mergeQueueEntry": e}}}})
	}
	for _, tc := range []struct {
		name     string
		reply    []byte // the merge queue read's reply; nil: the read fails
		mqCI     bool   // the delivery pass saw the pull request in a merge group run
		queued   bool
		merged   bool
		closed   bool
		deferred bool // a push between the reads defers the pass
		// suppressed: providerPoll defers or suppresses the queue read itself (repeated 403 or 504)
		suppressed bool
		want       deliveryRecoveryCode
	}{
		{name: "queued", reply: entry("OPEN", "QUEUED", head), queued: true},
		{name: "awaiting the merge group", reply: entry("OPEN", "AWAITING_CHECKS", head), queued: true},
		{name: "mergeable entry", reply: entry("OPEN", "MERGEABLE", head), queued: true},
		{name: "locked entry", reply: entry("OPEN", "LOCKED", head), queued: true},
		{name: "dequeued after a failed group", reply: entry("OPEN", "", head), want: deliveryMerge},
		{name: "unmergeable entry", reply: entry("OPEN", "UNMERGEABLE", head), want: deliveryMerge},
		{name: "merged by the queue", reply: entry("MERGED", "", head), merged: true, closed: true},
		{name: "closed after the REST read", reply: entry("CLOSED", "", head), closed: true},
		{name: "pushed between the reads", reply: entry("OPEN", "QUEUED", other), deferred: true},
		{name: "transport failure", want: deliveryMerge},
		{name: "suppressed read", suppressed: true, want: deliveryMerge},
		{name: "suppressed read in a merge group run", suppressed: true, mqCI: true, queued: true},
		{name: "transport failure in a merge group run", mqCI: true, queued: true},
		{name: "GraphQL errors", reply: []byte(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"invented"}]}`), want: deliveryMerge},
		{name: "GraphQL errors in a merge group run", reply: []byte(`{"errors":[{"type":"RATE_LIMITED"}]}`), mqCI: true, queued: true},
		{name: "no pull request", reply: []byte(`{"data":{"repository":{"pullRequest":null}}}`), want: deliveryMerge},
		{name: "dequeued in a merge group run", reply: entry("OPEN", "", head), mqCI: true, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := ghPull{Number: 42, State: "open", MergeState: "clean"}
			pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = target.ref.Slug, target.worker.Branch, head
			pr.Base.Ref = target.worker.BaseBranch
			var asked []string
			read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "pull_get":
					return jsonBytes(pr), nil
				case "delivery_required_checks":
					return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint"}]}}]`), nil
				case "delivery_required_branch":
					return []byte(`{"name":"release/v2"}`), nil
				case "delivery_check_runs":
					return jsonBytes(doc{"total_count": 1, "check_runs": []doc{
						{"id": 4, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "success"},
					}}), nil
				case "delivery_merge_queue_entry":
					asked = append(asked, fields["number"])
					if tc.suppressed {
						return nil, errors.Join(errors.New("github delivery_merge_queue_entry: 403"),
							&providerPollDeferred{providerPollReply{status: 403}, time.Now().Add(time.Hour)})
					}
					if tc.reply == nil {
						return nil, fmt.Errorf("github delivery_merge_queue_entry: %w", errNotGranted)
					}
					return tc.reply, nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			var queue []int64
			if tc.mqCI {
				queue = []int64{41, 42}
			}
			o, err := observeDeliveryRecovery(t.Context(), target, queue, read)
			var deferred *providerPollDeferred
			if !slices.Equal(asked, []string{"42"}) || errors.As(err, &deferred) != tc.deferred || err != nil && !tc.deferred {
				t.Fatalf("merge queue reads %v, error %v, want one read of pull request 42 and deferred %v", asked, err, tc.deferred)
			}
			if tc.deferred {
				return // deliveryCIWorkerPoll writes nothing for a deferred pass
			}
			// A merge or close is decided before any work (admitDeliveryCIWorker).
			if o.queued != tc.queued || o.merged != tc.merged || o.closed != tc.closed || !tc.closed && o.work(true).code != tc.want {
				t.Fatalf("observation queued=%v merged=%v closed=%v work %q, want %v, %v, %v and %q",
					o.queued, o.merged, o.closed, o.work(true).code, tc.queued, tc.merged, tc.closed, tc.want)
			}
		})
	}
}

func TestGitHubGraphQLReadSendsVariables(t *testing.T) {
	spec := gatewayProviders["github"].Tools["delivery_merge_queue_entry"]
	if spec.CoordinatorRequires == nil || deref(spec.ServiceActor) != "coordinator" || spec.Method != "POST" || len(spec.Inject["query"]) == 0 {
		t.Fatalf("merge queue read is not a coordinator-only GraphQL query: %+v", spec)
	}
	body, err := forgeGatewayBody("github", spec, map[string]string{"owner": "invented", "repo": "delivery", "number": "42"})
	if err != nil || string(jsonBytes(body)) != `{"variables":{"owner":"invented","repo":"delivery","number":42}}` {
		t.Fatalf("GraphQL body %s, error %v", jsonBytes(body), err)
	}
	if body, _ := forgeGatewayBody("github", gatewayProviders["github"].Tools["pull_get"], map[string]string{"number": "42"}); string(jsonBytes(body)) != `{"number":"42"}` {
		t.Fatalf("REST body changed: %s", jsonBytes(body))
	}
	// One GraphQL path serves every pull request: the cached reply of one must never answer another.
	a, _ := githubReadKey("delivery_merge_queue_entry", map[string]string{"owner": "invented", "repo": "delivery", "number": "42"})
	b, _ := githubReadKey("delivery_merge_queue_entry", map[string]string{"owner": "invented", "repo": "delivery", "number": "43"})
	if a == b {
		t.Fatalf("pull requests 42 and 43 share the cache key %q", a)
	}
}

func TestGitHubReadCachesGraphQLReadsByVariables(t *testing.T) {
	e := openTestCoordinator(t, false)
	args := func(number string) map[string]string {
		return map[string]string{"owner": "taskqorg", "repo": "fleet", "number": number}
	}
	var keys []string
	for _, number := range []string{"42", "43"} {
		key, err := githubReadKey("delivery_merge_queue_entry", args(number))
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, "public "+key)
	}
	githubMu.Lock()
	for i, key := range keys {
		githubCache[key] = githubCached{at: time.Now(), body: []byte(fmt.Sprint(42 + i))}
	}
	githubMu.Unlock()
	t.Cleanup(func() {
		githubMu.Lock()
		defer githubMu.Unlock()
		for _, key := range keys {
			delete(githubCache, key)
		}
	})
	// Unkeyed in the test coordinator: each read must be answered from its own pull request's cache entry.
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for i, number := range []string{"42", "43"} {
		body, keyed, err := githubRead(ctx, e.app, "fleet", "delivery_merge_queue_entry", args(number))
		if keyed || err != nil || string(body) != fmt.Sprint(42+i) {
			t.Fatalf("read of %s = %q, keyed %v, error %v, want the cached %d", number, body, keyed, err, 42+i)
		}
	}
}
