package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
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
				default:
					t.Fatalf("unexpected read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitLabRecovery(t.Context(), target, read)
			if (err != nil) != tc.bad || got.work(true).code != tc.want && !tc.bad {
				t.Fatalf("observation %+v, error %v, want %s", got, err, tc.want)
			}
			if tc.want == deliveryCheckFailed && (got.check != "unit" || got.failedJob != (deliveryFailedCIJob{id: 7, run: 3})) {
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
			case deliveryHeld, deliveryVeto, deliveryDecision, deliveryReplyPending, deliveryCheckCancelled:
				// An existing control or Problems duty owns recovery.
			default:
				t.Errorf("%s has neither an existing authorized control nor a person", code)
			}
		}
	}
}

// An exhausted delivery with only a cancellation option must stay with Problems duty.
func TestRecoveryCardContractExhaustedDelivery(t *testing.T) {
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
	var questions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, id).Scan(&questions); err != nil {
		t.Fatal(err)
	}
	if questions != 0 {
		t.Fatalf("zero-control delivery fixture produced %d open cards", questions)
	}
	var fault string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'cardFault' FROM problem WHERE id=$1 AND state='open'`, problem).Scan(&fault); err != nil {
		t.Fatal(err)
	}
	if fault != "no_eligible_controls" {
		t.Fatalf("expected Fleet fault on the existing Problem, got %q", fault)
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

func TestDeclaredNoQueueDeliveryReadsExactHeadCI(t *testing.T) {
	head, stale := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, project, checkHead, conclusion, app, workflow string
		want                                                deliveryRecoveryCode
		wantError                                           string
	}{
		{name: "declared", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "github-actions", workflow: "CI", want: deliveryMerge},
		{name: "failed required check and green namesake", project: "lead-assistant", checkHead: head, conclusion: "FAILURE", app: "github-actions", workflow: "CI", want: deliveryCheckFailed},
		{name: "stale check", project: "lead-assistant", checkHead: stale, conclusion: "SUCCESS", app: "github-actions", workflow: "CI", wantError: "did not return declared CI"},
		{name: "skipped check", project: "lead-assistant", checkHead: head, conclusion: "SKIPPED", app: "github-actions", workflow: "CI", wantError: "no passing conclusion"},
		{name: "wrong app", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "invented-app", workflow: "CI", wantError: "missing on the pull request head"},
		{name: "wrong workflow", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "github-actions", workflow: "Other", wantError: "missing on the pull request head"},
		{name: "unknown declaration", project: "another-project", checkHead: head, conclusion: "success", wantError: "HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := deliveryRecoveryTarget{
				ref:    contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/lead-assistant"},
				worker: db.DeliveryCIWorkersRow{ProjectID: &tc.project, BaseBranch: "main", Number: "3"},
			}
			rulesReads := 0
			read := func(_ context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_required_checks":
					rulesReads++
					return nil, errors.New("HTTP 403")
				case "delivery_declared_ci":
					if fields["number"] != target.worker.Number {
						t.Fatalf("check runs requested for %q", fields["number"])
					}
					check := func(app, workflow, id, conclusion string) doc {
						return doc{"name": "check", "status": "COMPLETED", "conclusion": conclusion,
							"checkSuite": doc{"app": doc{"slug": app}, "workflowRun": doc{"workflow": doc{"id": id, "name": workflow}}}}
					}
					contexts := doc{"pageInfo": doc{"hasNextPage": false}, "nodes": []doc{
						check(tc.app, tc.workflow, "invented-required", tc.conclusion),
						check("github-actions", "Optional", "invented-optional", "SUCCESS"),
					}}
					commit := doc{"oid": tc.checkHead, "statusCheckRollup": doc{"contexts": contexts}}
					pr := doc{"number": 3, "baseRefName": "main", "headRefOid": head,
						"commits": doc{"nodes": []doc{{"commit": commit}}}}
					return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": pr}}}), nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitHubRecoveryChecks(t.Context(), target, read, deliveryRecoveryObservation{head: head})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
			} else if err != nil || got.work(true).code != tc.want {
				t.Fatalf("work = %+v, error = %v, want %s", got.work(true), err, tc.want)
			}
			if (rulesReads == 0) != (tc.project == "lead-assistant") {
				t.Fatalf("branch rules read %d times for project %s", rulesReads, tc.project)
			}
		})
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
							&providerPollDeferred{providerPollReply: providerPollReply{status: 403}, until: time.Now().Add(time.Hour)})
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

// Seed the shape retained by coordinators that offered Cancel on an exhausted delivery.
func legacyDeliveryCancelCard(q *Request, task db.Task, target deliveryRecoveryTarget, head string, code deliveryRecoveryCode, reason string) error {
	if err := deliveryRecoveryProblem(q, task, target, head, code, reason); err != nil {
		return err
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(task.ID, deliveryRecoveryCause))
	if err != nil {
		return err
	}
	_, err = createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: p.Text, AskedBy: ptr("fleet"),
		TaskID: task.ID, ProjectID: deref(task.ProjectID), DirectToOwner: true,
		Options: jsonBytes([]string{closedChangeCancel}),
		Data:    jsonBytes(workStallDecision{ProblemID: p.ID, Escalation: "authority", Actions: []string{closedActionCancel}}),
	}, ownerEmail(q))
	return err
}

func TestCancelledTaskRetiresDeliveryRecoveryDecisions(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	head := strings.Repeat("a", 40)

	// 1. Live cancellation path: Fleet-generated delivery recovery card on an active task,
	// alongside genuine owner choices and a held task's delivery recovery card.
	cancelID, cancelSID, cancelRun := newID(), newID(), newID()
	lifecycleTask(t, e, cancelID, cancelSID, cancelRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", cancelID)

	heldID, heldSID, heldRun := newID(), newID(), newID()
	lifecycleTask(t, e, heldID, heldSID, heldRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq', state='paused', held_by=$2, held_by_name='Owner' WHERE id=$1", heldID, testOwnerEmail)

	targetOf := func(taskID, sid, run, num string) deliveryRecoveryTarget {
		return deliveryRecoveryTarget{
			ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delivery"},
			worker: db.DeliveryCIWorkersRow{
				TaskID: &taskID, SessionID: &sid, ExecutionID: run, ProjectID: ptr("specq"),
				Number: num, Branch: "fleet/" + sid, BaseBranch: "main",
			},
		}
	}
	cancelTarget := targetOf(cancelID, cancelSID, cancelRun, "42")
	heldTarget := targetOf(heldID, heldSID, heldRun, "43")

	for _, tc := range []struct {
		id     string
		target deliveryRecoveryTarget
	}{{cancelID, cancelTarget}, {heldID, heldTarget}} {
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, tc.id)
			if err != nil {
				return err
			}
			return legacyDeliveryCancelCard(q, task, tc.target, head, deliveryRoute, "The change is still a draft. Fleet has no remaining eligible recovery route")
		}); err != nil {
			t.Fatal(err)
		}
	}

	var cancelProblemID, cancelCardID, heldCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(cancelID, deliveryRecoveryCause)).Scan(&cancelProblemID, &cancelCardID); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(heldID, deliveryRecoveryCause)).Scan(&heldCardID); err != nil {
		t.Fatal(err)
	}

	// Every open card bound to the cancelled task is withdrawn, including owner choices and acceptance.
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,task_id,session_id,project_id,text,asked_by,data) VALUES
		('delivery-cancel-product','operator_decision',$1,NULL,'specq','Choose product direction','fleet','{"escalation":"product"}'),
		('delivery-cancel-authority','operator_decision',$1,NULL,'specq','Approve unrelated authority grant','fleet','{"escalation":"authority"}'),
		('delivery-cancel-bot-escalated','operator_decision',$1,$2,'specq','Bot escalated delivery issue','execution:bot-run',jsonb_build_object('problemId',$3::text,'escalation','only-you')),
		('delivery-cancel-acceptance','acceptance',$1,NULL,'specq','Review retained work','fleet','{}')`,
		cancelID, cancelSID, cancelProblemID)

	var detail contract.TaskDetail
	e.opInto(t, "task_cancel", doc{"taskId": cancelID}, h, &detail)
	if detail.State != "cancelled" {
		t.Fatalf("cancelled task state = %q, want cancelled", detail.State)
	}

	checkQuestion := func(id, wantState string, wantAudit int) {
		t.Helper()
		var state string
		var withdrawalReason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(data->'withdrawal'->>'reason','') FROM question WHERE id=$1`, id).
			Scan(&state, &withdrawalReason); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if state != wantState {
			t.Fatalf("%s: state = %q, want %q", id, state, wantState)
		}
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log a JOIN question q ON a.target='question:'||q.id
			WHERE q.id=$1 AND a.field='state' AND a.value='"withdrawn"'
			  AND a.payload->>'reason'=q.data->'withdrawal'->>'reason' AND q.data->'withdrawal'->>'actor'=a.actor`, id).Scan(&n); err != nil {
			t.Fatalf("%s audit query: %v", id, err)
		}
		if n != wantAudit {
			t.Fatalf("%s: withdrawal audit count = %d, want %d", id, n, wantAudit)
		}
		if wantAudit > 0 && (!strings.HasPrefix(withdrawalReason, "Task ") || !strings.HasSuffix(withdrawalReason, " cancelled")) {
			t.Fatalf("%s: withdrawal reason = %q", id, withdrawalReason)
		}
	}

	checkQuestion(cancelCardID, "withdrawn", 1)
	checkQuestion(heldCardID, "open", 0)
	for _, retired := range []string{
		"delivery-cancel-product",
		"delivery-cancel-authority",
		"delivery-cancel-bot-escalated",
		"delivery-cancel-acceptance",
	} {
		checkQuestion(retired, "withdrawn", 1)
	}

	var cancelProblemState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id=$1`, cancelProblemID).Scan(&cancelProblemState); err != nil {
		t.Fatal(err)
	}
	if cancelProblemState != "closed" {
		t.Fatalf("cancelled task delivery recovery problem state = %q, want closed", cancelProblemState)
	}

	// 2. Re-creation is prevented for cancelled tasks across delivery recovery and problem watchdog.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, cancelID)
		if err != nil {
			return err
		}
		if err := deliveryRecoveryProblem(q, task, cancelTarget, head, deliveryRoute, "Still draft"); err != nil {
			return err
		}
		return admitDeliveryCIWorker(q, cancelTarget, deliveryRecoveryObservation{
			head: head, url: "https://github.com/invented/delivery/pull/42", draft: true, readAt: time.Now(),
		}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	var recreated int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(cancelID, deliveryRecoveryCause)).Scan(&recreated); err != nil || recreated != 0 {
		t.Fatalf("delivery recovery problem recreated on cancelled task: count=%d err=%v", recreated, err)
	}

	// Even if a delivery-nonconvergence problem on a cancelled task remained open with a withdrawn question,
	// problemsWatch must not re-create the delivery recovery card or emit a grouped owner alert,
	// and auditTaskLifecycle must close the obsolete Problem.
	orphanTaskID, orphanSID, orphanRun := newID(), newID(), newID()
	lifecycleTask(t, e, orphanTaskID, orphanSID, orphanRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", orphanTaskID)
	orphanTarget := targetOf(orphanTaskID, orphanSID, orphanRun, "44")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, orphanTaskID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, orphanTarget, head, deliveryRoute, "No eligible route")
	}); err != nil {
		t.Fatal(err)
	}
	var orphanProblemID, orphanCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(orphanTaskID, deliveryRecoveryCause)).Scan(&orphanProblemID, &orphanCardID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, orphanCardID)

	// 2a. Watchdog straddling cancellation: while a concurrent transaction locks the task row (in-flight cancel)
	// and after it commits state='cancelled', neither escalateCriticalProblem nor reconcileUnavailableReaders
	// may recreate the card or emit a grouped reader-watch alert.
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='stopped-duty-bot', opened_at=now()-interval '2 hours' WHERE id=$1`, orphanProblemID)
	var staleProblem db.Problem
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
		staleProblem, err = q.db().ProblemGet(q.ctx(), orphanProblemID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var groupedBefore, readerWatchBefore int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL),
		(SELECT count(*) FROM problem WHERE state='open' AND source='reader-watch')`).
		Scan(&groupedBefore, &readerWatchBefore); err != nil {
		t.Fatal(err)
	}
	assertWatchdogQuiet := func(phase string) {
		t.Helper()
		var orphanOpenQuestions, groupedAfter, readerWatchAfter int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM question WHERE task_id=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL),
			(SELECT count(*) FROM problem WHERE state='open' AND source='reader-watch')`, orphanTaskID).
			Scan(&orphanOpenQuestions, &groupedAfter, &readerWatchAfter); err != nil ||
			orphanOpenQuestions != 0 || groupedAfter != groupedBefore || readerWatchAfter != readerWatchBefore {
			t.Fatalf("%s: recreated card or grouped alert on cancelled task: taskOpen=%d grouped=%d->%d readerWatch=%d->%d err=%v",
				phase, orphanOpenQuestions, groupedBefore, groupedAfter, readerWatchBefore, readerWatchAfter, err)
		}
	}
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE`, orphanTaskID); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		if _, err := reconcileUnavailableReaders(q, time.Now()); err != nil {
			return err
		}
		return escalateCriticalProblem(q, staleProblem)
	}); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatalf("watchdog under concurrent task lock: %v", err)
	}
	// Check immediately after the locked pass, before cancellation commits or any later cleanup pass runs.
	assertWatchdogQuiet("under concurrent task lock")
	if _, err := tx.Exec(e.ctx, `UPDATE task SET state='cancelled' WHERE id=$1`, orphanTaskID); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		return escalateCriticalProblem(q, staleProblem)
	}); err != nil {
		t.Fatalf("escalateCriticalProblem after task cancelled: %v", err)
	}
	assertWatchdogQuiet("after cancellation commit")
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	assertWatchdogQuiet("after problemsWatch")

	// 2a-ii. Busy active task must not cause reconcileUnavailableReaders to close an existing reader-watch alert.
	busyID, busySID, busyRun := newID(), newID(), newID()
	lifecycleTask(t, e, busyID, busySID, busyRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", busyID)
	busyTarget := targetOf(busyID, busySID, busyRun, "47")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, busyID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, busyTarget, head, deliveryRoute, "No eligible route")
	}); err != nil {
		t.Fatal(err)
	}
	var busyProblemID, busyCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(busyID, deliveryRecoveryCause)).Scan(&busyProblemID, &busyCardID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, busyCardID)
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='stopped-duty-bot', opened_at=now()-interval '2 hours' WHERE id=$1`, busyProblemID)
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	var alertID, alertQuestionID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, coalesce(question_id,'') FROM problem WHERE cause='problem:reader-unavailable:stopped' AND state='open'`).
		Scan(&alertID, &alertQuestionID); err != nil || alertQuestionID != "" {
		t.Fatalf("expected open reader-watch Problem with no owner question (D4): id=%q q=%q err=%v", alertID, alertQuestionID, err)
	}
	busyTx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busyTx.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE`, busyID); err != nil {
		_ = busyTx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		_ = busyTx.Rollback(e.ctx)
		t.Fatal(err)
	}
	_ = busyTx.Rollback(e.ctx)
	var alertState string
	var deferredOpenQuestions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM problem WHERE id=$1),
		(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL AND data->>'problemId'=$1)`, alertID).
		Scan(&alertState, &deferredOpenQuestions); err != nil || alertState != "open" || deferredOpenQuestions != 0 {
		t.Fatalf("deferred reader-watch alert closed or escalated while task locked: state=%q openQ=%d err=%v", alertState, deferredOpenQuestions, err)
	}

	// 2b. Live task_cancel also closes a delivery-nonconvergence Problem whose Fleet card was withdrawn earlier.
	preWithdrawnID, preWithdrawnSID, preWithdrawnRun := newID(), newID(), newID()
	lifecycleTask(t, e, preWithdrawnID, preWithdrawnSID, preWithdrawnRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", preWithdrawnID)
	preTarget := targetOf(preWithdrawnID, preWithdrawnSID, preWithdrawnRun, "46")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, preWithdrawnID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, preTarget, head, deliveryRoute, "No eligible route")
	}); err != nil {
		t.Fatal(err)
	}
	var preProblemID, preCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(preWithdrawnID, deliveryRecoveryCause)).Scan(&preProblemID, &preCardID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, preCardID)
	e.opInto(t, "task_cancel", doc{"taskId": preWithdrawnID}, h, &detail)
	var preProblemState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id=$1`, preProblemID).Scan(&preProblemState); err != nil {
		t.Fatal(err)
	}
	if preProblemState != "closed" {
		t.Fatalf("task_cancel left delivery-nonconvergence problem with previously withdrawn card %q, want closed", preProblemState)
	}

	// 2c. Live task_cancel also retires an open Fleet-generated closed-change delivery recovery card.
	closedTaskID, closedSID, closedRun := newID(), newID(), newID()
	lifecycleTask(t, e, closedTaskID, closedSID, closedRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", closedTaskID)
	closedTarget := targetOf(closedTaskID, closedSID, closedRun, "48")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, closedTaskID)
		if err != nil {
			return err
		}
		if err := deliveryRecoveryProblem(q, task, closedTarget, head, deliveryClosed, "The forge closed this published change without a merge"); err != nil {
			return err
		}
		p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(task.ID, deliveryRecoveryCause))
		if err != nil {
			return err
		}
		options, decision := closedChangeQuestionSpec(p, closedTarget, deliveryRecoveryObservation{}, head, false)
		_, err = createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: p.Text, AskedBy: ptr("fleet"),
			TaskID: task.ID, ProjectID: deref(task.ProjectID), DirectToOwner: true,
			Options: jsonBytes(options), Data: jsonBytes(decision),
		}, ownerEmail(q))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var closedProblemID, closedCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(closedTaskID, deliveryRecoveryCause)).Scan(&closedProblemID, &closedCardID); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_cancel", doc{"taskId": closedTaskID}, h, &detail)
	checkQuestion(closedCardID, "withdrawn", 1)
	var closedProblemState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id=$1`, closedProblemID).Scan(&closedProblemState); err != nil {
		t.Fatal(err)
	}
	if closedProblemState != "closed" {
		t.Fatalf("task_cancel left closed-change delivery recovery problem %q, want closed", closedProblemState)
	}

	// 3. Existing stale cards on already-cancelled tasks are reconciled by auditTaskLifecycle (Canary shape),
	// and pre-existing cancelled-task Problems with previously withdrawn Fleet cards are also closed.
	staleID, staleSID, staleRun := newID(), newID(), newID()
	lifecycleTask(t, e, staleID, staleSID, staleRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", staleID)
	staleTarget := targetOf(staleID, staleSID, staleRun, "45")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, staleID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, staleTarget, head, deliveryRoute, "The change is still a draft. Fleet has no remaining eligible recovery route")
	}); err != nil {
		t.Fatal(err)
	}
	var staleProblemID, staleCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(staleID, deliveryRecoveryCause)).Scan(&staleProblemID, &staleCardID); err != nil {
		t.Fatal(err)
	}
	// Simulate pre-existing cancelled task with open delivery recovery card (exact Canary fixture shape).
	lifecycleSQL(t, e, `UPDATE task SET state='cancelled' WHERE id=$1`, staleID)

	for range 2 {
		if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	checkQuestion(staleCardID, "withdrawn", 1)
	var staleProblemState, orphanProblemState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM problem WHERE id=$1),
		(SELECT state FROM problem WHERE id=$2)`, staleProblemID, orphanProblemID).
		Scan(&staleProblemState, &orphanProblemState); err != nil {
		t.Fatal(err)
	}
	if staleProblemState != "closed" || orphanProblemState != "closed" {
		t.Fatalf("reconciled delivery recovery problem states = (%q, %q), want (closed, closed)", staleProblemState, orphanProblemState)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	checkQuestion(staleCardID, "withdrawn", 1)
	checkQuestion(heldCardID, "open", 0)

	// The same audit retires cards stranded on tasks completed before this rule.
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, heldID)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var openTerminal int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question q JOIN task t ON t.id=q.task_id
		WHERE q.state='open' AND t.state IN ('completed','cancelled')`).Scan(&openTerminal); err != nil || openTerminal != 0 {
		t.Fatalf("terminal tasks retain %d open questions: %v", openTerminal, err)
	}
}

func TestForgeBaseState(t *testing.T) {
	head := strings.Repeat("a", 40)
	readAt := time.Date(2026, 12, 10, 9, 12, 0, 0, time.UTC)
	cases := []struct {
		name         string
		provider     string
		mergeable    string
		mergeState   string
		hasConflicts bool
		want         baseStateClass
	}{
		// GitHub values
		{"github dirty", "github", "", "dirty", false, baseStateConflict},
		{"github DIRTY with CONFLICTING", "github", "CONFLICTING", "DIRTY", false, baseStateConflict},
		{"github mergeable false with draft", "github", "false", "draft", false, baseStateConflict},
		{"github CONFLICTING with DRAFT", "github", "CONFLICTING", "DRAFT", false, baseStateConflict},
		{"github behind", "github", "true", "behind", false, baseStateBehind},
		{"github BEHIND null mergeable", "github", "", "BEHIND", false, baseStateBehind},
		{"github clean", "github", "true", "clean", false, baseStateCurrent},
		{"github MERGEABLE CLEAN", "github", "MERGEABLE", "CLEAN", false, baseStateCurrent},
		{"github draft mergeable true", "github", "true", "draft", false, baseStateCurrent},
		{"github draft mergeable null", "github", "", "draft", false, baseStateUnknown},
		{"github clean mergeable null", "github", "", "clean", false, baseStateUnknown},
		{"github unknown state", "github", "MERGEABLE", "UNKNOWN", false, baseStateUnknown},
		{"github unknown mergeable", "github", "UNKNOWN", "CLEAN", false, baseStateUnknown},
		{"github both empty", "github", "", "", false, baseStateUnknown},
		// GitLab values
		{"gitlab need_rebase", "gitlab", "", "need_rebase", false, baseStateBehind},
		{"gitlab conflict", "gitlab", "", "conflict", false, baseStateConflict},
		{"gitlab has_conflicts on draft", "gitlab", "", "draft_status", true, baseStateConflict},
		{"gitlab has_conflicts while checking", "gitlab", "", "checking", true, baseStateConflict},
		{"gitlab checking", "gitlab", "", "checking", false, baseStateUnknown},
		{"gitlab unchecked", "gitlab", "", "unchecked", false, baseStateUnknown},
		{"gitlab preparing", "gitlab", "", "preparing", false, baseStateUnknown},
		{"gitlab mergeable", "gitlab", "", "mergeable", false, baseStateCurrent},
		{"gitlab draft_status clean", "gitlab", "", "draft_status", false, baseStateCurrent},
		// Unknown provider
		{"unknown provider", "other", "false", "dirty", true, baseStateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := forgeBaseState(tc.provider, tc.mergeable, tc.mergeState, tc.hasConflicts, head, readAt)
			if got.Class != tc.want || got.Head != head || !got.ReadAt.Equal(readAt) {
				t.Fatalf("forgeBaseState(%q,%q,%q,%v) = %+v, want class %q head %q readAt %v",
					tc.provider, tc.mergeable, tc.mergeState, tc.hasConflicts, got, tc.want, head, readAt)
			}
			// Unknown is never shown as conflict or as clean.
			if tc.want == baseStateUnknown {
				if advice := formatBaseAdvice(got, "main", true); advice != "" {
					t.Fatalf("unknown base state produced advice: %q", advice)
				}
			}
		})
	}

	conflict := forgeBaseState("github", "CONFLICTING", "DIRTY", false, "abc1234"+strings.Repeat("0", 33), readAt)
	advice := formatBaseAdvice(conflict, "main", false)
	for _, want := range []string{
		"base: conflicts with main",
		"forge: DIRTY",
		"read 09:12 UTC for head abc1234",
		"A review of this head will be invalidated by the rebase you need.",
		"Rebase before the next review request.",
	} {
		if !strings.Contains(advice, want) {
			t.Fatalf("conflict advice %q missing %q", advice, want)
		}
	}

	behind := forgeBaseState("github", "MERGEABLE", "BEHIND", false, "abc1234"+strings.Repeat("0", 33), readAt)
	if got := formatBaseAdvice(behind, "main", false); got != "" {
		t.Fatalf("behind without up-to-date requirement gave advice: %q", got)
	}
	behindAdvice := formatBaseAdvice(behind, "main", true)
	if !strings.Contains(behindAdvice, "base: behind main") || !strings.Contains(behindAdvice, "Rebase before mark_ready.") {
		t.Fatalf("behind advice = %q", behindAdvice)
	}
}

func TestDeliveryRecoveryDraftConflictAndFingerprint(t *testing.T) {
	deliveryBaseMu.Lock()
	savedBaseObs := deliveryBaseObs
	deliveryBaseObs = map[string]cachedBaseObservation{}
	deliveryBaseMu.Unlock()
	t.Cleanup(func() {
		deliveryBaseMu.Lock()
		deliveryBaseObs = savedBaseObs
		deliveryBaseMu.Unlock()
	})
	head1 := strings.Repeat("a", 40)
	head2 := strings.Repeat("b", 40)
	readAt := time.Date(2026, 12, 10, 9, 12, 0, 0, time.UTC)

	// GitHub draft + dirty yields deliveryRebase with conflict advice.
	ghTarget := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo},
		worker: db.DeliveryCIWorkersRow{
			Number: "1856", Branch: "fleet/draft-conflict", BaseBranch: "main", ProjectID: ptr("fleet"),
		},
	}
	ghRead := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
		if tool != "pull_get" {
			t.Fatalf("unexpected forge read %s", tool)
		}
		if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok && at != nil {
			*at = readAt
		}
		pr := ghPull{Number: 1856, State: "open", Draft: true, Mergeable: ptr(false), MergeState: "dirty", URL: "https://github.com/taskqorg/fleet/pull/1856"}
		pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = githubPublicRepo, ghTarget.worker.Branch, head1
		pr.Base.Ref = "main"
		return jsonBytes(pr), nil
	}
	obs, err := observeGitHubRecovery(t.Context(), ghTarget, ghRead)
	if err != nil {
		t.Fatalf("observeGitHubRecovery: %v", err)
	}
	w := obs.work(false)
	if w.code != deliveryRebase || !strings.Contains(w.evidence, "draft; base: conflicts with main") {
		t.Fatalf("draft+dirty work = %+v, want deliveryRebase with draft conflict advice", w)
	}

	obs.base = forgeBaseState("github", "true", "behind", false, head1, readAt)
	if w := obs.work(false); w.code != deliveryRebase || !strings.Contains(w.evidence, "draft; base: behind main") {
		t.Fatalf("managed draft+behind work = %+v, want deliveryRebase", w)
	}

	obs.base = forgeBaseState("github", "true", "draft", false, head1, readAt)
	work := obs.work(false)
	oldDraft := deliveryRecoveryAdmission{Fingerprint: obs.fingerprint(work.code), Rung: deliveryStrongerClass}
	obs.head = head2
	if got := nextDeliveryRung(oldDraft, obs.fingerprint(work.code)); got != deliverySameSession {
		t.Fatalf("managed draft on a new head inherited an exhausted ladder: rung %d", got)
	}

	// GitLab draft + has_conflicts yields deliveryRebase.
	glTarget := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.com", Slug: "invented/repo"},
		worker: db.DeliveryCIWorkersRow{
			Number: "42", Branch: "fleet/gl-draft", BaseBranch: "main", ProjectID: ptr("specq"),
		},
	}
	glRead := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
		if tool != "delivery_mr" {
			t.Fatalf("unexpected forge read %s", tool)
		}
		if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok && at != nil {
			*at = readAt
		}
		return jsonBytes(glMR{
			IID: 42, SHA: head1, State: "opened", Draft: true, HasConflicts: true,
			DetailedMergeStatus: "draft_status", SourceProjectID: 1, TargetProjectID: 1,
			SourceBranch: glTarget.worker.Branch, TargetBranch: "main",
		}), nil
	}
	glObs, err := observeGitLabRecovery(t.Context(), glTarget, glRead)
	if err != nil {
		t.Fatalf("observeGitLabRecovery: %v", err)
	}
	glWork := glObs.work(false)
	if glWork.code != deliveryRebase || !strings.Contains(glWork.evidence, "draft; base: conflicts with main") {
		t.Fatalf("gitlab draft+conflict work = %+v, want deliveryRebase", glWork)
	}

	// Fingerprint: behind/dirty flip on the same head keeps the same fingerprint (does not reset rung);
	// a new head changes the fingerprint (resets rung).
	behindSameHead := deliveryRecoveryObservation{head: head1, mergeState: "behind", base: forgeBaseState("github", "true", "behind", false, head1, readAt)}
	dirtySameHead := deliveryRecoveryObservation{head: head1, mergeState: "dirty", base: forgeBaseState("github", "false", "dirty", false, head1, readAt)}
	dirtyNewHead := deliveryRecoveryObservation{head: head2, mergeState: "dirty", base: forgeBaseState("github", "false", "dirty", false, head2, readAt)}
	fpBehind := behindSameHead.fingerprint(deliveryRebase)
	fpDirty := dirtySameHead.fingerprint(deliveryRebase)
	fpNewHead := dirtyNewHead.fingerprint(deliveryRebase)
	if fpBehind != fpDirty {
		t.Fatalf("behind/dirty flip on same head changed fingerprint: %q vs %q", fpBehind, fpDirty)
	}
	if fpDirty == fpNewHead {
		t.Fatalf("new head kept same fingerprint: %q", fpNewHead)
	}
	prev := deliveryRecoveryAdmission{Fingerprint: fpBehind, Rung: deliveryOtherHost}
	if got := nextDeliveryRung(prev, fpDirty); got != deliveryStrongerClass {
		t.Fatalf("behind->dirty flip on same head landed on rung %d, want %d", got, deliveryStrongerClass)
	}
	if got := nextDeliveryRung(prev, fpNewHead); got != deliverySameSession {
		t.Fatalf("new head landed on rung %d, want %d", got, deliverySameSession)
	}

	// Mixed deploy: legacy fingerprint from older coordinator does not reset the rung counter on the same head
	// (even across a behind -> dirty flip or a same-head republish), and resets to rung 0 once a new head is pushed.
	e := openTestCoordinator(t, false)
	taskID, sid, runID := newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, runID, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", taskID)
	changeKey := "github:github.com/invented/repo#99"
	branch := "fleet/" + sid
	legacyFP := legacyRebaseFingerprint("behind")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := audit(q, "publishing:invented/repo", "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr("specq"), SourceExecutionId: &runID, Number: 99, State: "OPEN",
			IsDraft: true, Provider: "github", Host: "github.com", Repo: "invented/repo",
			Branch: branch, HeadSha: head1,
		}, auditExtra{ProjectID: ptr("specq")}); err != nil {
			return err
		}
		return audit(q, "task:"+taskID, "delivery-recovery-admission", nil, deliveryRecoveryAdmission{
			Change: changeKey, Fingerprint: legacyFP, Rung: deliveryOtherHost, ExecutionID: runID,
		}, auditExtra{ProjectID: ptr("specq")})
	}); err != nil {
		t.Fatal(err)
	}
	resolveMixedRung := func(observedHead, fp, mergeState string) deliveryRecoveryRung {
		t.Helper()
		var got deliveryRecoveryRung
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			latestRow, err := q.db().DeliveryRecoveryLatest(q.ctx(), db.DeliveryRecoveryLatestParams{
				Repo: "invented/repo", Branch: branch, Head: observedHead, TaskTarget: "task:" + taskID, Change: changeKey,
			})
			if err != nil {
				return err
			}
			var prev deliveryRecoveryAdmission
			if !latestRow.HeadChangedAfter {
				var latest deliveryRecoveryAdmission
				if err := json.Unmarshal(latestRow.Value, &latest); err != nil {
					return err
				}
				if matchesLegacyRebaseFingerprint(latest.Fingerprint, mergeState) {
					prev = latest
					prev.Fingerprint = fp
				}
			}
			got = nextDeliveryRung(prev, fp)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := resolveMixedRung(head1, fpDirty, "dirty"); got != deliveryStrongerClass {
		t.Fatalf("mixed deploy same-head behind->dirty rung = %d, want %d (must not reset)", got, deliveryStrongerClass)
	}
	// Observing a new head before its publish_draft receipt arrives MUST already reset the rung.
	if got := resolveMixedRung(head2, fpNewHead, "dirty"); got != deliverySameSession {
		t.Fatalf("mixed deploy observed new head before publish receipt rung = %d, want %d (must reset)", got, deliverySameSession)
	}
	// A same-head publish_draft after the legacy admission must NOT reset the rung.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:invented/repo", "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr("specq"), SourceExecutionId: &runID, Number: 99, State: "OPEN",
			IsDraft: true, Provider: "github", Host: "github.com", Repo: "invented/repo",
			Branch: branch, HeadSha: head1,
		}, auditExtra{ProjectID: ptr("specq")})
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveMixedRung(head1, fpDirty, "dirty"); got != deliveryStrongerClass {
		t.Fatalf("mixed deploy after same-head publish_draft rung = %d, want %d (must not reset)", got, deliveryStrongerClass)
	}
	// Pushing a new head after the legacy admission MUST reset the rung to deliverySameSession.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:invented/repo", "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr("specq"), SourceExecutionId: &runID, Number: 99, State: "OPEN",
			IsDraft: true, Provider: "github", Host: "github.com", Repo: "invented/repo",
			Branch: branch, HeadSha: head2,
		}, auditExtra{ProjectID: ptr("specq")})
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveMixedRung(head2, fpNewHead, "dirty"); got != deliverySameSession {
		t.Fatalf("mixed deploy after new head push rung = %d, want %d (must reset)", got, deliverySameSession)
	}
	// Delayed-receipt case: latest publishing receipt is still head2, while the legacy recovery turn's
	// dispatch input already recorded an isolated head3 before any head3 publishing receipt arrived.
	// Observing head3 again preserves the rung; observing head2 resets it.
	head3 := strings.Repeat("5", 40)
	fpHead3 := (deliveryRecoveryObservation{head: head3, mergeState: "dirty", base: forgeBaseState("github", "false", "dirty", false, head3, readAt)}).fingerprint(deliveryRebase)
	delayedRun := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,data)
		VALUES($1,'agent_run','succeeded','confirmed','specq',$2,$3,$4,now(),$5)`,
		delayedRun, taskID, sid, testOwnerEmail, jsonBytes(doc{"dispatch": doc{
			"input": fmt.Sprintf("Fleet delivery recovery for https://github.com/invented/repo/pull/99 at %s targeting main.", head3),
		}}))
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "task:"+taskID, "delivery-recovery-admission", nil, deliveryRecoveryAdmission{
			Change: changeKey, Fingerprint: legacyFP, Rung: deliveryOtherHost, ExecutionID: delayedRun,
		}, auditExtra{ProjectID: ptr("specq")})
	}); err != nil {
		t.Fatal(err)
	}
	if got := resolveMixedRung(head3, fpHead3, "dirty"); got != deliveryStrongerClass {
		t.Fatalf("mixed deploy delayed-receipt same observed head rung = %d, want %d (must not reset)", got, deliveryStrongerClass)
	}
	if got := resolveMixedRung(head2, fpNewHead, "dirty"); got != deliverySameSession {
		t.Fatalf("mixed deploy delayed-receipt different head rung = %d, want %d (must reset)", got, deliverySameSession)
	}
}

func TestWorkerDoneConflictAdviceBeforeReviewAndAccepted(t *testing.T) {
	e := openTestCoordinator(t, false)
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name  string
		draft bool
	}{
		{"ready PR without review", false},
		{"draft PR", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "running")
			for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
				lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				record := contract.PublishingHostRecord{
					ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 1856, State: "OPEN",
					IsDraft: tc.draft, Provider: "github", Host: "github.com", Repo: githubPublicRepo,
					Branch: "fleet/" + sid, BaseBranch: ptr("main"), HeadSha: head,
					Mergeable: ptr("CONFLICTING"),
					Result:    json.RawMessage(`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","observedAt":"2026-12-10T09:12:00Z"}`),
				}
				return audit(q, "publishing:"+githubPublicRepo, "status", nil, record, auditExtra{ProjectID: ptr("specq")})
			}); err != nil {
				t.Fatal(err)
			}
			got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
			if got.Action != "accepted" {
				t.Fatalf("worker_done = %+v, want accepted (advice only, never a gate)", got)
			}
			reason := deref(got.Reason)
			if !strings.Contains(reason, "base: conflicts with main") || !strings.Contains(reason, "Rebase before the next review request.") {
				t.Fatalf("worker_done reason = %q, want base-conflict advice", reason)
			}
			if strings.Contains(reason, "Request the project's review") {
				t.Fatalf("worker_done gave review advice instead of conflict advice: %q", reason)
			}
		})
	}

	t.Run("newer UNKNOWN overrides older DIRTY", func(t *testing.T) {
		id, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, run, "running")
		for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
			lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			dirty := contract.PublishingHostRecord{
				ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 1857, State: "OPEN",
				IsDraft: true, Provider: "github", Host: "github.com", Repo: githubPublicRepo,
				Branch: "fleet/" + sid, BaseBranch: ptr("main"), HeadSha: head,
				Mergeable: ptr("CONFLICTING"),
				Result:    json.RawMessage(`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","observedAt":"2026-12-10T09:12:00Z"}`),
			}
			if err := audit(q, "publishing:"+githubPublicRepo, "status", nil, dirty, auditExtra{ProjectID: ptr("specq")}); err != nil {
				return err
			}
			unknown := dirty
			unknown.Mergeable = ptr("UNKNOWN")
			unknown.Result = json.RawMessage(`{"mergeable":"UNKNOWN","mergeStateStatus":"UNKNOWN","observedAt":"2026-12-10T09:14:00Z"}`)
			return audit(q, "publishing:"+githubPublicRepo, "status", nil, unknown, auditExtra{ProjectID: ptr("specq")})
		}); err != nil {
			t.Fatal(err)
		}
		got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
		if got.Action != "rejected" || deref(got.Code) != string(deliveryDraft) {
			t.Fatalf("worker_done after DIRTY->UNKNOWN = %+v, want normal draft rejection (not stale conflict)", got)
		}
	})

	t.Run("base-only receipt does not displace earlier failed pipeline", func(t *testing.T) {
		id, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, run, "running")
		for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
			lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			first := contract.PublishingHostRecord{
				ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 1858, State: "OPEN",
				IsDraft: false, Provider: "gitlab", Host: "gitlab.example.com", Repo: "invented/repo",
				Branch: "fleet/" + sid, BaseBranch: ptr("main"), HeadSha: head,
				Result: json.RawMessage(`{"headPipeline":{"sha":"` + head + `","status":"failed"},"observedAt":"2026-12-10T09:10:00Z"}`),
			}
			if err := audit(q, "publishing:invented/repo", "status", nil, first, auditExtra{ProjectID: ptr("specq")}); err != nil {
				return err
			}
			second := first
			second.Result = json.RawMessage(`{"mergeStateStatus":"ci_must_pass","has_conflicts":false,"observedAt":"2026-12-10T09:12:00Z"}`)
			return audit(q, "publishing:invented/repo", "status", nil, second, auditExtra{ProjectID: ptr("specq")})
		}); err != nil {
			t.Fatal(err)
		}
		got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
		if got.Action != "rejected" || deref(got.Code) != string(deliveryCheckFailed) {
			t.Fatalf("worker_done after base-only receipt = %+v, want deliveryCheckFailed", got)
		}
	})

	for _, draft := range []bool{false, true} {
		name := "ready"
		if draft {
			name = "draft"
		}
		t.Run("conflict does not bypass failed required check ("+name+")", func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "running")
			for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
				lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
			}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				rec := contract.PublishingHostRecord{
					ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 1859, State: "OPEN",
					IsDraft: draft, Provider: "github", Host: "github.com", Repo: githubPublicRepo,
					Branch: "fleet/" + sid, BaseBranch: ptr("main"), HeadSha: head,
					Mergeable: ptr("CONFLICTING"),
					Result:    json.RawMessage(`{"mergeable":"CONFLICTING","mergeStateStatus":"DIRTY","statusCheckRollup":[{"name":"go","status":"completed","conclusion":"failure"}],"observedAt":"2026-12-10T09:12:00Z"}`),
				}
				return audit(q, "publishing:"+githubPublicRepo, "status", nil, rec, auditExtra{ProjectID: ptr("specq")})
			}); err != nil {
				t.Fatal(err)
			}
			got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
			if got.Action != "rejected" || deref(got.Code) != string(deliveryCheckFailed) ||
				!strings.Contains(deref(got.Reason), "base: conflicts with main") {
				t.Fatalf("worker_done with conflict+failed CI (draft=%v) = %+v, want deliveryCheckFailed with base-conflict line", draft, got)
			}
		})
	}

	t.Run("newer checking without has_conflicts clears older conflict while keeping failed pipeline", func(t *testing.T) {
		id, sid, run := newID(), newID(), newID()
		lifecycleTask(t, e, id, sid, run, "running")
		for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
			lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='specq' WHERE id=$1", pair.id)
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			first := contract.PublishingHostRecord{
				ProjectId: ptr("specq"), SourceExecutionId: &run, Number: 1860, State: "OPEN",
				IsDraft: true, Provider: "gitlab", Host: "gitlab.example.com", Repo: "invented/repo",
				Branch: "fleet/" + sid, BaseBranch: ptr("main"), HeadSha: head,
				Result: json.RawMessage(`{"has_conflicts":true,"mergeStateStatus":"conflict","headPipeline":{"sha":"` + head + `","status":"failed"},"observedAt":"2026-12-10T09:10:00Z"}`),
			}
			if err := audit(q, "publishing:invented/repo", "status", nil, first, auditExtra{ProjectID: ptr("specq")}); err != nil {
				return err
			}
			second := first
			second.Result = json.RawMessage(`{"mergeStateStatus":"checking","observedAt":"2026-12-10T09:12:00Z"}`)
			return audit(q, "publishing:invented/repo", "status", nil, second, auditExtra{ProjectID: ptr("specq")})
		}); err != nil {
			t.Fatal(err)
		}
		got := reportAsFixtureWorker(t, e, run, doc{"outcome": "succeeded"})
		if got.Action != "rejected" || deref(got.Code) != string(deliveryCheckFailed) ||
			strings.Contains(deref(got.Reason), "base: conflicts") {
			t.Fatalf("worker_done after conflict->checking(no has_conflicts) = %+v, want deliveryCheckFailed without stale conflict", got)
		}
	})
}

func TestPR1856TimelineReplay(t *testing.T) {
	// Replay of #1856: draft PR published without mergeability via publishingRecordRoute, Review #1 requested
	// via session_start, Run 1 completes, deliveryCIWorkerPoll observes DIRTY/CONFLICTING on draft head 1 and
	// admits Run 2 with the base-conflict warning before any second review request can be made.
	deliveryBaseMu.Lock()
	savedBaseObs := deliveryBaseObs
	deliveryBaseObs = map[string]cachedBaseObservation{}
	deliveryBaseMu.Unlock()
	t.Cleanup(func() {
		deliveryBaseMu.Lock()
		deliveryBaseObs = savedBaseObs
		deliveryBaseMu.Unlock()
	})
	pubMu.Lock()
	savedPub := pubRecords
	pubRecords = map[string]cachedPublishingRecord{}
	pubMu.Unlock()
	t.Cleanup(func() {
		pubMu.Lock()
		pubRecords = savedPub
		pubMu.Unlock()
	})

	e := openTestCoordinator(t, false)
	const host = "pr1856-host"
	hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "pr-1856-project", "id": "fleet", "content": doc{
		"settings": doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"},
			"execution":    doc{"forge": true, "profiles": []string{"coding-worker"}},
			"roles":        doc{"reviewer": codexReviewProfile},
			"environments": []doc{{"hostId": host, "checkoutPath": "/tmp/invented"}},
			"repos":        []doc{{"id": "fleet", "remote": "https://github.com/taskqorg/fleet", "defaultBranch": "main"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented fixture."}},
	}}, e.ownerHeaders(), &proj)
	if code, body := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
		Load: testPlacementLoad(), Capabilities: []string{string(contract.CapabilityStartAccessV1), contract.ReviewHarnessCapabilitiesV1, "codex", "git"},
	}, hostHeaders); code != 200 {
		t.Fatalf("host observation: %d %v", code, body)
	}
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
		VALUES ('pr1856-account','pr1856-account','codex',$1,'all',$2)`, testOwnerEmail, jsonBytes(doc{
		"bindings": []doc{{"hostId": host, "binding": "pr1856-login", "readiness": "ready", "models": []string{"gpt-6.2-sol"}}},
		"take":     doc{"projects": []string{"fleet"}},
	}))
	reading := newID()
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,account_id,host_id,data) VALUES ($1,'agent_run','succeeded','pr1856-account',$2,'{}')`, reading, host)
	lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,delta,type,event_seq,updated_at,payload) VALUES ($1,$2,false,'limit_reading',1,now(),$3)`,
		newID(), reading, jsonBytes(doc{"data": doc{"readings": []doc{{"period": "weekly", "pct": 10, "resetsAt": nowMs() + 3600000}}}}))

	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "running")
	for _, pair := range []struct{ table, id string }{{"task", id}, {"session", sid}, {"execution", run}} {
		lifecycleSQL(t, e, "UPDATE "+pair.table+" SET project_id='fleet' WHERE id=$1", pair.id)
	}
	lifecycleSQL(t, e, `UPDATE session SET payload = coalesce(payload,'{}'::jsonb) || '{"access":"write","branch":true,"agentConfig":{"id":"coding-worker","harness":"codex"}}'::jsonb WHERE id=$1`, sid)
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, run, host)
	branch := "fleet/" + sid
	publishedHead := strings.Repeat("1", 40)

	// Step 1: Head 1 published as draft without mergeability fields through the real publishingRecordRoute.
	readAt := time.Date(2026, 12, 10, 7, 50, 0, 0, time.UTC)
	hostReq := &Request{app: e.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
	if _, err := publishingRecordRoute(hostReq, &contract.PublishingHostRecord{
		HostId: host, ExecutionId: &run, Action: ptr("publish_draft"), ProjectId: ptr("fleet"),
		SourceExecutionId: &run, Number: 1856, State: "OPEN", IsDraft: true,
		Provider: "github", Host: "github.com", Repo: githubPublicRepo, Kind: "pull_request",
		Title: "PR 1856", Url: "https://github.com/taskqorg/fleet/pull/1856",
		Branch: branch, BaseBranch: ptr("main"), HeadSha: publishedHead,
		Result: json.RawMessage(`{"observedAt":"2026-12-10T07:49:00Z"}`),
	}); err != nil {
		t.Fatalf("publishingRecordRoute(publish_draft): %v", err)
	}

	// Step 2: Run 1 requests Review #1 for head 1 through session_start (real review-request path).
	var reviewStart contract.SessionStartReply
	e.opInto(t, "session_start", doc{
		"requestId": "pr-1856-review-1", "projectId": "fleet", "role": "reviewer",
		"access": "read", "branch": false, "reviewHeadSha": publishedHead, "reviewBranch": branch,
		"callerSessionId": sid, "callerExecutionId": run,
	}, e.ownerHeaders(), &reviewStart)
	if reviewStart.SessionId == "" {
		t.Fatal("Review #1 session_start did not create a reviewer session")
	}

	// Run 1 finishes; deliveryCIWorkerPoll now runs when the task has no pending work.
	lifecycleSQL(t, e, "UPDATE execution SET state='succeeded', ended_at=$2 WHERE id=$1", run, readAt.Add(-time.Minute))

	// Step 3: deliveryCIWorkerPoll runs the real poll path (observeGitHubRecovery + admitDeliveryCIWorker)
	// on draft + dirty head 1 (as at ~07:50 UTC on #1856) and admits Run 2 with the base-conflict line.
	ghTarget := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo},
		worker: db.DeliveryCIWorkersRow{
			Number: "1856", Branch: branch, BaseBranch: "main", ProjectID: ptr("fleet"),
			TaskID: &id, SessionID: &sid, ExecutionID: run,
		},
		sole: true,
	}
	pollRead := func(ctx context.Context, project, tool string, fields map[string]string) ([]byte, error) {
		if tool != "pull_get" {
			t.Fatalf("unexpected forge read %s", tool)
		}
		if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok && at != nil {
			*at = readAt
		}
		pr := ghPull{Number: 1856, State: "open", Draft: true, Mergeable: ptr(false), MergeState: "dirty", URL: "https://github.com/taskqorg/fleet/pull/1856"}
		pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = githubPublicRepo, branch, publishedHead
		pr.Base.Ref = "main"
		return jsonBytes(pr), nil
	}

	previousStore := spanStore
	spanStore = &obs.ClickHouse{}
	t.Cleanup(func() { spanStore = previousStore })
	ctx, parent := obs.Start(e.ctx, "independent.ci.parent", obs.KindInternal)
	seen := map[string]int{}
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "delivery.recovery.readiness" || s.Name == "delivery.recovery.submit-rung" {
			if s.TraceID != parent.TraceID || s.ParentSpanID != parent.SpanID || len(s.Attrs) != 0 {
				t.Errorf("span lost parent or leaked payload: %+v", s)
			}
			seen[s.Name]++
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	if err := deliveryCIWorkerPoll(ctx, e.app, ghTarget, nil, pollRead); err != nil {
		t.Fatalf("deliveryCIWorkerPoll: %v", err)
	}
	if seen["delivery.recovery.readiness"] == 0 || seen["delivery.recovery.submit-rung"] == 0 {
		t.Fatalf("missing admission spans: %+v", seen)
	}

	// Verify the poll actually admitted a continuation turn carrying the base-conflict line before Review #2.
	var admittedID, admittedInput string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT id, coalesce(data->'dispatch'->>'input', '') FROM execution
		 WHERE session_id=$1 AND id<>$2 AND kind='agent_run' ORDER BY started_at DESC LIMIT 1`,
		sid, run).Scan(&admittedID, &admittedInput); err != nil {
		t.Fatalf("expected deliveryCIWorkerPoll to admit a recovery turn: %v", err)
	}
	if !strings.Contains(admittedInput, "draft; base: conflicts with main") ||
		!strings.Contains(admittedInput, "Omit artifactId. Start independent review on the confirmed pushed head") {
		t.Fatalf("admitted recovery turn input = %q, want draft base-conflict advice before second review request", admittedInput)
	}

	// Step 4: publishing_status on head 1 surfaces the base-conflict line from the real records (no manual seeding).
	var statusReply contract.PublishingStatusReply
	e.opInto(t, "publishing_status", doc{"projectId": "fleet", "branch": branch}, e.ownerHeaders(), &statusReply)
	if !strings.Contains(deref(statusReply.Advice), "base: conflicts with main") {
		t.Fatalf("publishing_status advice on head 1 = %q, want base-conflict line", deref(statusReply.Advice))
	}

	// Step 5: The admitted continuation turn calling worker_done on head 1 receives the base-conflict line (accepted).
	lifecycleSQL(t, e, "UPDATE execution SET state='running', host_id=$2 WHERE id=$1", admittedID, host)
	doneReply := reportAsFixtureWorker(t, e, admittedID, doc{"outcome": "succeeded"})
	if doneReply.Action != "accepted" || !strings.Contains(deref(doneReply.Reason), "base: conflicts with main") {
		t.Fatalf("worker_done on admitted turn = %+v, want accepted with base-conflict line before second review request", doneReply)
	}

	// The rebased candidate becomes eligible for exact-head review after the push receipt.
	unknownHead := strings.Repeat("9", 40)
	reviewRequest := &contract.SessionStartRequest{
		ReviewHeadSha: &unknownHead, ReviewBranch: &branch, CallerSessionId: &sid, CallerExecutionId: &admittedID,
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		if _, _, err := sessionReviewHead(q, reviewRequest, "fleet", true); err == nil || !strings.Contains(err.Error(), "was not pushed") {
			t.Fatalf("unpublished candidate admitted to pushed-head review: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := publishingRecordRoute(hostReq, &contract.PublishingHostRecord{
		HostId: host, ExecutionId: &admittedID, Action: ptr("republish_draft"), ProjectId: ptr("fleet"),
		SourceExecutionId: &admittedID, Number: 1856, State: "OPEN", IsDraft: true,
		Provider: "github", Host: "github.com", Repo: githubPublicRepo, Kind: "pull_request",
		Title: "PR 1856", Url: "https://github.com/taskqorg/fleet/pull/1856",
		Branch: branch, BaseBranch: ptr("main"), HeadSha: unknownHead,
		Result: json.RawMessage(`{"observedAt":"2026-12-10T08:00:00Z","draftRebase":true}`),
	}); err != nil {
		t.Fatalf("publishingRecordRoute(unknown head): %v", err)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		if got, _, err := sessionReviewHead(q, reviewRequest, "fleet", true); err != nil || got != unknownHead {
			t.Fatalf("rebased head did not qualify for exact-head review: %s, %v", got, err)
		}
		blocked, err := q.db().TaskHasOpenBlockingQuestion(q.ctx(), &id)
		if err != nil || blocked {
			t.Fatalf("draft recovery opened a blocking question: %t, %v", blocked, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An open draft receipt without mergeability fields still reports base: unknown.
	var unknownReply contract.PublishingStatusReply
	e.opInto(t, "publishing_status", doc{"projectId": "fleet", "branch": branch}, e.ownerHeaders(), &unknownReply)
	if !strings.Contains(deref(unknownReply.Advice), "base: unknown") {
		t.Fatalf("publishing_status advice without base record = %q, want base: unknown", deref(unknownReply.Advice))
	}

	// Step 7: PR #1856 has a draft receipt without mergeability fields for unknownHead; if the cache
	// (or another SQL receipt) reports a conflict for PR #1857 on the same branch and head,
	// headBaseAdvice without a PR number MUST return base: unknown instead of PR #1857's conflict.
	recordDeliveryBaseObservation("fleet", "github", "github.com", githubPublicRepo, 1857, branch, "main",
		forgeBaseState("github", "CONFLICTING", "DIRTY", false, unknownHead, readAt.Add(2*time.Minute)))
	var ambigAdvice string
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		var err error
		ambigAdvice, err = headBaseAdvice(q, "fleet", "github", "github.com", githubPublicRepo, branch, "", unknownHead, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ambigAdvice, "base: unknown") || strings.Contains(ambigAdvice, "base: conflicts") {
		t.Fatalf("headBaseAdvice with receipt for #1856 (no base fields) + cache conflict for #1857 = %q, want base: unknown", ambigAdvice)
	}
	// Also verify SQL-only ambiguity: #1856 has a receipt without base fields, #1857 has a receipt with conflict.
	if _, err := publishingRecordRoute(hostReq, &contract.PublishingHostRecord{
		HostId: host, ExecutionId: &admittedID, Action: ptr("status"), ProjectId: ptr("fleet"),
		SourceExecutionId: &admittedID, Number: 1857, State: "OPEN", IsDraft: true,
		Provider: "github", Host: "github.com", Repo: githubPublicRepo, Kind: "pull_request",
		Title: "PR 1857", Url: "https://github.com/taskqorg/fleet/pull/1857",
		Branch: branch, BaseBranch: ptr("main"), HeadSha: unknownHead,
		Mergeable: ptr("CONFLICTING"),
		Result:    json.RawMessage(`{"mergeStateStatus":"DIRTY","observedAt":"2026-12-10T08:05:00Z"}`),
	}); err != nil {
		t.Fatalf("publishingRecordRoute(#1857 conflict): %v", err)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		var err error
		ambigAdvice, err = headBaseAdvice(q, "fleet", "github", "github.com", githubPublicRepo, branch, "", unknownHead, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ambigAdvice, "base: unknown") || strings.Contains(ambigAdvice, "base: conflicts") {
		t.Fatalf("headBaseAdvice with SQL receipt for #1856 (no base fields) + SQL conflict for #1857 = %q, want base: unknown", ambigAdvice)
	}
}

func TestDeliveryRecoveryTransient503AndStaleCardRetirement(t *testing.T) {
	t.Run("classifies transient availability vs real authority failures", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			code      string
			status    int
			transient bool
		}{
			{"http-503", "http-503", 503, true},
			{"provider-503", "provider-503", 503, true},
			{"edge-503", "edge-503", 503, true},
			{"edge-522", "edge-522", 522, true},
			{"http-502", "http-502", 502, true},
			{"provider-500", "provider-500", 500, true},
			{"http-504", "http-504", 504, true},
			{"http-429", "http-429", 429, true},
			{"http-408", "http-408", 408, true},
			{"http-522", "http-522", 522, true},
			{"provider-timeout", "provider-timeout", 504, true},
			{"provider-unreachable", "provider-unreachable", 502, true},
			{"draining", "draining", 503, true},
			{"all-keys-cooling-down", "all-keys-cooling-down", 503, true},
			{"no-usable-key 503 is authority", "no-usable-key", 503, false},
			{"key-disabled-401 502 is authority", "key-disabled-401", 502, false},
			{"unknown-tool is authority", "unknown-tool", 403, false},
			{"http-401 is authority", "http-401", 401, false},
			{"http-403 is authority", "http-403", 403, false},
			{"provider-403 is authority", "provider-403", 403, false},
			{"http-404 is authority", "http-404", 404, false},
			{"http-400 is permanent", "http-400", 400, false},
			{"access-missing 503 is authority", "access-missing", 503, false},
		} {
			if got := isTransientForgeGatewayFailure(tc.code, tc.status); got != tc.transient {
				t.Errorf("%s (%s/%d): got transient=%v, want %v", tc.name, tc.code, tc.status, got, tc.transient)
			}
		}
		if !isTransientForgeReadError(&forgeTransientError{provider: "github", tool: "pull_get", code: "http-503", status: 503}) {
			t.Fatal("forgeTransientError must be classified transient")
		}
		if !isTransientForgeReadError(fail(503, "service unavailable")) {
			t.Fatal("HTTPError 503 must be classified transient")
		}
		if isTransientForgeReadError(fail(403, "forbidden")) {
			t.Fatal("HTTPError 403 must not be classified transient")
		}
		if isTransientForgeReadError(errors.New("github pull_get: no-usable-key 503")) {
			t.Fatal("plain no-usable-key error must not be classified transient")
		}
		if !isTransientDeliveryObservationReason("github pull_get: http-503 503") ||
			!isTransientDeliveryObservationReason("github pull_get: edge-503 503") ||
			!isTransientDeliveryObservationReason("github pull_get: unreachable 0") {
			t.Fatal("transient 503 and unreachable observation reasons must be recognized")
		}
		if isTransientDeliveryObservationReason("github delivery_check_runs: http-403 403") ||
			isTransientDeliveryObservationReason("github pull_get: no-usable-key 503") ||
			isTransientDeliveryObservationReason("github delivery_check_runs: not granted: connection github lacks it (connections_set_tools)\ngithub workflow_runs_sha: edge-503 503") {
			t.Fatal("real authority observation reasons (including joined grant + 503) must not be classified transient")
		}
		// A joined error containing an authority refusal must not be masked by a transient fallback or cooldown.
		if isTransientForgeReadError(errors.Join(
			fmt.Errorf("github delivery_check_runs: http-403 403"),
			&forgeTransientError{provider: "github", tool: "workflow_runs_sha", code: "edge-503", status: 503},
		)) {
			t.Fatal("joined error with http-403 must not be classified transient")
		}
		if isDeferredDeliveryReadError(errors.Join(
			fmt.Errorf("github delivery_check_runs: http-403 403"),
			&providerPollDeferred{providerPollReply: providerPollReply{status: 504}, until: time.Now().Add(time.Minute), cause: errors.New("github workflow_runs_sha: http-504 504")},
		)) {
			t.Fatal("joined error with http-403 + newly-entered fallback cooldown must not be deferred")
		}
		if isDeferredDeliveryReadError(errors.Join(
			fmt.Errorf("github delivery_check_runs: http-403 403"),
			&providerPollDeferred{providerPollReply: providerPollReply{status: 504}, until: time.Now().Add(time.Minute)},
		)) {
			t.Fatal("joined error with http-403 + bare active fallback cooldown must not be deferred")
		}
		if !isDeferredDeliveryReadError(&providerPollDeferred{
			providerPollReply: providerPollReply{status: 504},
			until:             time.Now().Add(time.Minute),
			cause:             errors.New("github pull_get: http-504 504"),
		}) {
			t.Fatal("single providerPollDeferred error must be deferred")
		}
		if !isTransientForgeReadError(errors.Join(
			&forgeTransientError{provider: "github", tool: "delivery_check_runs", code: "http-503", status: 503},
			&forgeTransientError{provider: "github", tool: "workflow_runs_sha", code: "edge-503", status: 503},
		)) {
			t.Fatal("joined error with only transient failures must be classified transient")
		}
		// Exercise real GatewayCall wire classification for both gateway-edge 503 (no X-Fleet-Call-Id -> edge-503)
		// and gateway-proxied 503 (with X-Fleet-Call-Id -> http-503), plus authority 503 (no-usable-key).
		for _, tc := range []struct {
			name      string
			callID    string
			fleetErr  string
			transient bool
		}{
			{"edge 503 without call id", "", "", true},
			{"gateway proxied 503", "call-1", "", true},
			{"gateway no-usable-key 503", "call-2", "no-usable-key", false},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.callID != "" {
					w.Header().Set("X-Fleet-Call-Id", tc.callID)
				}
				if tc.fleetErr != "" {
					w.Header().Set("X-Fleet-Error", tc.fleetErr)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			line := contract.GatewayCall(t.Context(), contract.GatewayTarget{URL: srv.URL, Token: "invented", Idempotent: true}, "github", "pull_get", []byte(`{}`))
			srv.Close()
			if got := isTransientForgeGatewayFailure(deref(line.ErrorCode), int(line.Status)); got != tc.transient {
				t.Fatalf("%s: GatewayCall returned code=%q status=%d -> transient=%v, want %v", tc.name, deref(line.ErrorCode), line.Status, got, tc.transient)
			}
		}
	})

	e := openTestCoordinator(t, false)
	setupFixture := func(t *testing.T, slug string, number int64) (project, repo, taskID, sid, run, branch, head string, ref contract.RepoRef) {
		t.Helper()
		project, repo = "invented-503-"+slug, "invented/"+slug
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
				"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": "main"}},
				"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented transient-503 fixture."}},
		}}, e.ownerHeaders(), &doc{})
		taskID, sid, run = newID(), newID(), newID()
		lifecycleTask(t, e, taskID, sid, run, "succeeded")
		lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof' WHERE id=$1", taskID, project)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
		lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,ended_at=now()-interval '2 minutes' WHERE id=$1", run, project)
		head, branch = strings.Repeat("b", 40), "fleet/"+sid
		ref = contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(project), SourceExecutionId: &run, Number: number, State: "OPEN", IsDraft: true,
				Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(project)})
		}); err != nil {
			t.Fatal(err)
		}
		return
	}

	t.Run("transient 503 then healthy read for open PR", func(t *testing.T) {
		project, repo, taskID, _, _, branch, head, ref := setupFixture(t, "open-pr", 1862)
		healthy := false
		read := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool != "pull_get" {
				t.Fatalf("unexpected tool %s", tool)
			}
			if !healthy {
				return nil, &forgeTransientError{provider: "github", tool: "pull_get", code: "http-503", status: 503}
			}
			pr := ghPull{Number: 1862, Draft: true, State: "open", URL: "https://github.com/" + repo + "/pull/1862"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}

		// Pass 1: transient 503 must defer without opening a Problem or owner decision card.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var openProblems, openQuestions, admissions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE task_id=$2 AND state='open'),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-recovery-admission')`,
			taskRecoveryCause(taskID, deliveryRecoveryCause), taskID).Scan(&openProblems, &openQuestions, &admissions); err != nil {
			t.Fatal(err)
		}
		if openProblems != 0 || openQuestions != 0 || admissions != 0 {
			t.Fatalf("after transient 503: openProblems=%d openQuestions=%d admissions=%d, want 0/0/0", openProblems, openQuestions, admissions)
		}

		// Pass 2: healthy read resumes normal open-PR recovery.
		healthy = true
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE task_id=$2 AND state='open'),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-recovery-admission')`,
			taskRecoveryCause(taskID, deliveryRecoveryCause), taskID).Scan(&openProblems, &openQuestions, &admissions); err != nil {
			t.Fatal(err)
		}
		if openProblems != 0 || openQuestions != 0 || admissions != 1 {
			t.Fatalf("after healthy open PR read: openProblems=%d openQuestions=%d admissions=%d, want 0/0/1", openProblems, openQuestions, admissions)
		}
	})

	t.Run("transient 503 then healthy read for merged PR", func(t *testing.T) {
		project, repo, taskID, _, _, branch, head, ref := setupFixture(t, "merged-pr", 1866)
		healthy := false
		read := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool != "pull_get" {
				t.Fatalf("unexpected tool %s", tool)
			}
			if !healthy {
				return nil, &forgeTransientError{provider: "github", tool: "pull_get", code: "provider-503", status: 503}
			}
			pr := ghPull{Number: 1866, State: "closed", MergedAt: ptr("2026-12-10T13:39:01Z"), URL: "https://github.com/" + repo + "/pull/1866"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}

		// Pass 1: transient 503 must defer without opening a Problem or owner decision card.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var openProblems, openQuestions, admissions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE task_id=$2 AND state='open'),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-recovery-admission')`,
			taskRecoveryCause(taskID, deliveryRecoveryCause), taskID).Scan(&openProblems, &openQuestions, &admissions); err != nil {
			t.Fatal(err)
		}
		if openProblems != 0 || openQuestions != 0 || admissions != 0 {
			t.Fatalf("after transient 503 on merged PR: openProblems=%d openQuestions=%d admissions=%d, want 0/0/0", openProblems, openQuestions, admissions)
		}

		// Pass 2: healthy merged read leaves no problem, no question, and no recovery admission.
		healthy = true
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE task_id=$2 AND state='open'),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-recovery-admission')`,
			taskRecoveryCause(taskID, deliveryRecoveryCause), taskID).Scan(&openProblems, &openQuestions, &admissions); err != nil {
			t.Fatal(err)
		}
		if openProblems != 0 || openQuestions != 0 || admissions != 0 {
			t.Fatalf("after healthy merged PR read: openProblems=%d openQuestions=%d admissions=%d, want 0/0/0", openProblems, openQuestions, admissions)
		}
	})

	t.Run("retires stale observation card on healthy open PR and already-closed Problem on merged PR", func(t *testing.T) {
		seedStaleCard := func(t *testing.T, project, taskID, changeKey, problemState string) (pid, qid string) {
			t.Helper()
			pid, qid = newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
				VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5,$6)`,
				qid, project, taskID,
				"T-TEST · "+changeKey+". github pull_get: http-503 503. A project operator can restore the forge observation and retry the task.",
				testOwnerEmail, `{"problemId":"`+pid+`","escalation":"authority"}`)
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
				VALUES($1,$2,$3,'task-recovery',$4,$5,$6,$7)`,
				pid, taskRecoveryCause(taskID, deliveryRecoveryCause), project, problemState,
				"T-TEST · "+changeKey+". github pull_get: http-503 503.",
				`{"code":"delivery-observation-unavailable","change":"`+changeKey+`","taskId":"`+taskID+`"}`, qid)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='question' WHERE id=$1`, taskID)
			return
		}

		// Open PR with open stale Problem + open Question (matches T-FLT-789 / Q-FLT-1385).
		projectOpen, repoOpen, taskOpen, _, _, branchOpen, headOpen, refOpen := setupFixture(t, "stale-open", 1862)
		changeOpen := "github:github.com/" + repoOpen + "#1862"
		pidOpen, qidOpen := seedStaleCard(t, projectOpen, taskOpen, changeOpen, "open")
		readOpen := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1862, Draft: true, State: "open", URL: "https://github.com/" + repoOpen + "/pull/1862"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headOpen, branchOpen, repoOpen, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refOpen, []string{projectOpen}, nil, readOpen)
		var qState, pState, auditReason string
		var admissions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			(SELECT state::text FROM problem WHERE id=$2),
			coalesce((SELECT payload->>'reason' FROM audit_log WHERE target='question:'||$1 AND field='state' ORDER BY seq DESC LIMIT 1),''),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$3 AND field='delivery-recovery-admission')`,
			qidOpen, pidOpen, taskOpen).Scan(&qState, &pState, &auditReason, &admissions); err != nil {
			t.Fatal(err)
		}
		if qState != "withdrawn" || pState != "closed" || auditReason == "" || admissions != 1 {
			t.Fatalf("stale open-PR card: qState=%q pState=%q auditReason=%q admissions=%d, want withdrawn/closed/non-empty/1",
				qState, pState, auditReason, admissions)
		}

		// Merged PR with ALREADY-CLOSED Problem + orphaned open Question (matches T-FLT-797 / P-1926 / Q-FLT-1386).
		projectMerged, repoMerged, taskMerged, _, _, branchMerged, headMerged, refMerged := setupFixture(t, "stale-merged", 1866)
		changeMerged := "github:github.com/" + repoMerged + "#1866"
		_, qidMerged := seedStaleCard(t, projectMerged, taskMerged, changeMerged, "closed")
		readMerged := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1866, State: "closed", MergedAt: ptr("2026-12-10T13:39:01Z"), URL: "https://github.com/" + repoMerged + "/pull/1866"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headMerged, branchMerged, repoMerged, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refMerged, []string{projectMerged}, nil, readMerged)
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			coalesce((SELECT payload->>'reason' FROM audit_log WHERE target='question:'||$1 AND field='state' ORDER BY seq DESC LIMIT 1),'')`,
			qidMerged).Scan(&qState, &auditReason); err != nil {
			t.Fatal(err)
		}
		if qState != "withdrawn" || auditReason == "" {
			t.Fatalf("stale merged-PR orphaned card: qState=%q auditReason=%q, want withdrawn/non-empty", qState, auditReason)
		}
	})

	t.Run("preserves real forge authority failures, holds, and non-observation cards", func(t *testing.T) {
		// 1. A real 403 stays visible to Problems duty without a Cancel-only card.
		projectAuth, _, taskAuth, _, _, _, _, refAuth := setupFixture(t, "real-403", 1871)
		read403 := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			return nil, fmt.Errorf("github pull_get: http-403 403")
		}
		deliveryCIWorkerPass(e.ctx, e.app, refAuth, []string{projectAuth}, nil, read403)
		var code, qState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			coalesce((SELECT data->>'code' FROM problem WHERE cause=$1 AND state='open'),''),
			coalesce((SELECT state::text FROM question WHERE task_id=$2 AND state='open' LIMIT 1),'')`,
			taskRecoveryCause(taskAuth, deliveryRecoveryCause), taskAuth).Scan(&code, &qState); err != nil {
			t.Fatal(err)
		}
		if code != string(deliveryUnread) || qState != "" {
			t.Fatalf("real 403 failure: problem code=%q question=%q, want %q and no card", code, qState, deliveryUnread)
		}

		// 2. Held task preserves hold and does not retire/admit on open PR read.
		projectHeld, repoHeld, taskHeld, _, _, branchHeld, headHeld, refHeld := setupFixture(t, "held-task", 1872)
		lifecycleSQL(t, e, `UPDATE task SET held_by=$2 WHERE id=$1`, taskHeld, testOwnerEmail)
		readHeld := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1872, Draft: true, State: "open", URL: "https://github.com/" + repoHeld + "/pull/1872"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headHeld, branchHeld, repoHeld, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refHeld, []string{projectHeld}, nil, readHeld)
		var heldCode string
		var heldAdmissions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			coalesce((SELECT data->>'code' FROM problem WHERE cause=$1 AND state='open'),''),
			(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-recovery-admission')`,
			taskRecoveryCause(taskHeld, deliveryRecoveryCause), taskHeld).Scan(&heldCode, &heldAdmissions); err != nil {
			t.Fatal(err)
		}
		if heldCode != string(deliveryHeld) || heldAdmissions != 0 {
			t.Fatalf("held task: problem code=%q admissions=%d, want %q/0", heldCode, heldAdmissions, deliveryHeld)
		}

		// 3. Unrelated delivery-authority decision card is NOT retired by a healthy open PR read.
		projectUnrel, repoUnrel, taskUnrel, _, _, branchUnrel, headUnrel, refUnrel := setupFixture(t, "unrelated-card", 1873)
		changeUnrel := "github:github.com/" + repoUnrel + "#1873"
		pidUnrel, qidUnrel := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
			VALUES($1,$2,$3,'operator_decision','open','Authority decision','fleet',$4,$5)`,
			qidUnrel, projectUnrel, taskUnrel, testOwnerEmail, `{"problemId":"`+pidUnrel+`","escalation":"authority"}`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
			VALUES($1,$2,$3,'task-recovery','open','Authority problem',$4,$5)`,
			pidUnrel, taskRecoveryCause(taskUnrel, deliveryRecoveryCause), projectUnrel,
			`{"code":"delivery-authority","change":"`+changeUnrel+`","taskId":"`+taskUnrel+`"}`, qidUnrel)
		readUnrel := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1873, Draft: true, State: "open", URL: "https://github.com/" + repoUnrel + "/pull/1873"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headUnrel, branchUnrel, repoUnrel, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refUnrel, []string{projectUnrel}, nil, readUnrel)
		var unrelQState, unrelPState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			(SELECT state::text FROM problem WHERE id=$2)`, qidUnrel, pidUnrel).Scan(&unrelQState, &unrelPState); err != nil {
			t.Fatal(err)
		}
		if unrelQState != "open" || unrelPState != "open" {
			t.Fatalf("unrelated delivery-authority card: qState=%q pState=%q, want open/open", unrelQState, unrelPState)
		}

		// 4. Real 403 Checks API card stored under delivery-observation-unavailable is NOT retired when a later draft PR read succeeds.
		projectChecks403, repoChecks403, taskChecks403, _, _, branchChecks403, headChecks403, refChecks403 := setupFixture(t, "checks-403-draft", 1874)
		changeChecks403 := "github:github.com/" + repoChecks403 + "#1874"
		pidChecks403, qidChecks403 := newID(), newID()
		textChecks403 := "T-TEST · " + changeChecks403 + ". github delivery_check_runs: http-403 403."
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
			VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5,$6)`,
			qidChecks403, projectChecks403, taskChecks403, textChecks403, testOwnerEmail, `{"problemId":"`+pidChecks403+`","escalation":"authority"}`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
			VALUES($1,$2,$3,'task-recovery','open',$4,$5,$6)`,
			pidChecks403, taskRecoveryCause(taskChecks403, deliveryRecoveryCause), projectChecks403, textChecks403,
			`{"code":"delivery-observation-unavailable","change":"`+changeChecks403+`","reason":"github delivery_check_runs: http-403 403","taskId":"`+taskChecks403+`"}`, qidChecks403)
		readDraftAfter403 := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1874, Draft: true, State: "open", URL: "https://github.com/" + repoChecks403 + "/pull/1874"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headChecks403, branchChecks403, repoChecks403, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refChecks403, []string{projectChecks403}, nil, readDraftAfter403)
		var c403QState, c403PState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			(SELECT state::text FROM problem WHERE id=$2)`, qidChecks403, pidChecks403).Scan(&c403QState, &c403PState); err != nil {
			t.Fatal(err)
		}
		if c403QState != "open" || c403PState != "open" {
			t.Fatalf("real 403 delivery-observation-unavailable card retired by draft read: qState=%q pState=%q, want open/open", c403QState, c403PState)
		}

		// 5. Retained merge proof + failed current read (403) leaves BOTH the open Problem and Question open.
		projectRetainedFail, repoRetainedFail, taskRetainedFail, _, _, branchRetainedFail, headRetainedFail, refRetainedFail := setupFixture(t, "retained-fail", 1875)
		changeRetainedFail := "github:github.com/" + repoRetainedFail + "#1875"
		pidRetainedFail, qidRetainedFail := newID(), newID()
		textRetainedFail := "T-TEST · " + changeRetainedFail + ". github pull_get: http-503 503."
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
			VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5,$6)`,
			qidRetainedFail, projectRetainedFail, taskRetainedFail, textRetainedFail, testOwnerEmail, `{"problemId":"`+pidRetainedFail+`","escalation":"authority"}`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
			VALUES($1,$2,$3,'task-recovery','open',$4,$5,$6)`,
			pidRetainedFail, taskRecoveryCause(taskRetainedFail, deliveryRecoveryCause), projectRetainedFail, textRetainedFail,
			`{"code":"delivery-observation-unavailable","change":"`+changeRetainedFail+`","reason":"github pull_get: http-503 503","taskId":"`+taskRetainedFail+`"}`, qidRetainedFail)
		retainedProof := deliveryMergedPR{Repo: repoRetainedFail, Number: 1875, URL: "https://github.com/" + repoRetainedFail + "/pull/1875", Branch: branchRetainedFail, HeadSHA: headRetainedFail, Stage: string(contract.DeliveryStageMerged)}
		lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
			taskRetainedFail, projectRetainedFail, jsonBytes(deliverySnapPR{deliveryMergedPR: retainedProof}), deliveryCheckKey(taskRetainedFail, "", retainedProof))
		deliveryCIWorkerPass(e.ctx, e.app, refRetainedFail, []string{projectRetainedFail}, nil, read403)
		var rfQState, rfPState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			(SELECT state::text FROM problem WHERE id=$2)`, qidRetainedFail, pidRetainedFail).Scan(&rfQState, &rfPState); err != nil {
			t.Fatal(err)
		}
		if rfQState != "open" || rfPState != "open" {
			t.Fatalf("retained merge proof with failing 403 read mutated card/problem: qState=%q pState=%q, want open/open", rfQState, rfPState)
		}

		// 6. Change whose latest publishing receipt already recorded MERGED retires its orphaned transient observation card (including legacy unreachable).
		projectRecMerged, repoRecMerged, taskRecMerged, _, runRecMerged, branchRecMerged, headRecMerged, refRecMerged := setupFixture(t, "recorded-merged", 1876)
		changeRecMerged := "github:github.com/" + repoRecMerged + "#1876"
		pidRecMerged, qidRecMerged := newID(), newID()
		textRecMerged := "T-TEST · " + changeRecMerged + ". github pull_get: unreachable 0."
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
			VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5,$6)`,
			qidRecMerged, projectRecMerged, taskRecMerged, textRecMerged, testOwnerEmail, `{"problemId":"`+pidRecMerged+`","escalation":"authority"}`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
			VALUES($1,$2,$3,'task-recovery','closed',$4,$5,$6)`,
			pidRecMerged, taskRecoveryCause(taskRecMerged, deliveryRecoveryCause), projectRecMerged, textRecMerged,
			`{"code":"delivery-observation-unavailable","change":"`+changeRecMerged+`","reason":"github pull_get: unreachable 0","taskId":"`+taskRecMerged+`"}`, qidRecMerged)
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+repoRecMerged, "status", nil, contract.PublishingHostRecord{
				ProjectId: ptr(projectRecMerged), SourceExecutionId: &runRecMerged, Number: 1876, State: "MERGED",
				Provider: refRecMerged.Provider, Host: refRecMerged.Host, Repo: repoRecMerged, HeadSha: headRecMerged, Branch: branchRecMerged, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(projectRecMerged)})
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, refRecMerged, []string{projectRecMerged}, nil, func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			t.Fatalf("unexpected forge read %s for already-merged receipt", tool)
			return nil, nil
		})
		var rmQState, rmReason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			coalesce((SELECT payload->>'reason' FROM audit_log WHERE target='question:'||$1 AND field='state' ORDER BY seq DESC LIMIT 1),'')`,
			qidRecMerged).Scan(&rmQState, &rmReason); err != nil {
			t.Fatal(err)
		}
		if rmQState != "withdrawn" || rmReason == "" {
			t.Fatalf("already-merged receipt orphaned card: qState=%q reason=%q, want withdrawn/non-empty", rmQState, rmReason)
		}

		// 7. A merged PR read does NOT close a same-change Checks API 403 authority Problem (which would orphan its open Question).
		projectMerged403, repoMerged403, taskMerged403, _, _, branchMerged403, headMerged403, refMerged403 := setupFixture(t, "merged-checks-403", 1877)
		changeMerged403 := "github:github.com/" + repoMerged403 + "#1877"
		pidMerged403, qidMerged403 := newID(), newID()
		textMerged403 := "T-TEST · " + changeMerged403 + ". github delivery_check_runs: http-403 403."
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,addressed_to,data)
			VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5,$6)`,
			qidMerged403, projectMerged403, taskMerged403, textMerged403, testOwnerEmail, `{"problemId":"`+pidMerged403+`","escalation":"authority"}`)
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,project_id,source,state,text,data,question_id)
			VALUES($1,$2,$3,'task-recovery','open',$4,$5,$6)`,
			pidMerged403, taskRecoveryCause(taskMerged403, deliveryRecoveryCause), projectMerged403, textMerged403,
			`{"code":"delivery-observation-unavailable","change":"`+changeMerged403+`","reason":"github delivery_check_runs: http-403 403","taskId":"`+taskMerged403+`"}`, qidMerged403)
		readMerged403 := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			pr := ghPull{Number: 1877, State: "closed", MergedAt: ptr("2026-12-10T13:39:01Z"), URL: "https://github.com/" + repoMerged403 + "/pull/1877"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = headMerged403, branchMerged403, repoMerged403, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		deliveryCIWorkerPass(e.ctx, e.app, refMerged403, []string{projectMerged403}, nil, readMerged403)
		var m403QState, m403PState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1),
			(SELECT state::text FROM problem WHERE id=$2)`, qidMerged403, pidMerged403).Scan(&m403QState, &m403PState); err != nil {
			t.Fatal(err)
		}
		if m403QState != "open" || m403PState != "open" {
			t.Fatalf("merged PR read closed/orphaned Checks API 403 authority card: qState=%q pState=%q, want open/open", m403QState, m403PState)
		}
	})
}

// GitHub answers the rules read of a private repository on a plan without rulesets with a 403 that names the plan.
// That repository enforces no required checks; every other 403 stays a failed read.
func TestGitHubRulesPlanUnavailableMeansNoRules(t *testing.T) {
	plan := `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature.","status":"403"}`
	line := func(status int64, code, output string) contract.CallLine {
		return contract.CallLine{CallId: "invented-call", Status: status, Outcome: contract.CallOutcomeError, ErrorCode: &code, Output: json.RawMessage(output)}
	}
	for _, tc := range []struct {
		name, provider, tool string
		line                 contract.CallLine
		want                 bool
	}{
		{"plan without rulesets", "github", "delivery_required_checks", line(403, "http-403", plan), true},
		{"ordinary 403", "github", "delivery_required_checks", line(403, "http-403", `{"message":"Resource not accessible by integration"}`), false},
		{"rate limit 403", "github", "delivery_required_checks", line(403, "http-403", `{"message":"API rate limit exceeded"}`), false},
		{"plan text on another status", "github", "delivery_required_checks", line(404, "http-404", plan), false},
		{"gateway refusal", "github", "delivery_required_checks", line(403, "not-granted", plan), false},
		{"no gateway call", "github", "delivery_required_checks", contract.CallLine{Status: 403, ErrorCode: new("http-403"), Output: json.RawMessage(plan)}, false},
		{"another read", "github", "pull_get", line(403, "http-403", plan), false},
		{"another provider", "gitlab", "delivery_required_checks", line(403, "http-403", plan), false},
	} {
		if got := githubRulesPlanUnavailable(tc.provider, tc.tool, tc.line); got != tc.want {
			t.Errorf("%s: plan-unavailable = %v, want %v", tc.name, got, tc.want)
		}
	}

	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/private"},
		worker: db.DeliveryCIWorkersRow{Number: "7", Branch: "fleet/topic", BaseBranch: "main"},
	}
	for _, tc := range []struct {
		name      string
		rules     func() ([]byte, error)
		wantError string
	}{
		// readForgeGateway answers the plan 403 as this empty rule set.
		{name: "plan without rulesets", rules: func() ([]byte, error) { return []byte("[]"), nil }},
		{name: "ordinary 403", rules: func() ([]byte, error) { return nil, errors.New("github delivery_required_checks: http-403 403") }, wantError: "http-403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, tool string, _ map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_required_checks":
					return tc.rules()
				case "delivery_required_branch":
					return []byte(`{"name":"main","protection":{"required_status_checks":{"contexts":[]}}}`), nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitHubRecoveryChecks(t.Context(), target, read, deliveryRecoveryObservation{head: head})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || got.check != "" || got.running || len(got.cancelledChecks) != 0 {
				t.Fatalf("no required checks observed as %+v, error %v", got, err)
			}
		})
	}
}

// The plan 403 settles the read's poll: its backoff ends instead of growing into an hourly Problem.
func TestGitHubRulesPlanUnavailableSettlesProviderPoll(t *testing.T) {
	e := openTestCoordinator(t, false)
	target := providerPollTarget{project: "invented", provider: "github", resource: "github.com/invented/private", route: "github", endpoint: "delivery_required_checks"}
	for _, tc := range []struct {
		name       string
		reply      providerPollReply
		fetchErr   error
		wantRows   int
		wantStreak int
	}{
		{name: "ordinary 403", reply: providerPollReply{status: 403}, fetchErr: errors.New("github delivery_required_checks: http-403 403"), wantRows: 1, wantStreak: 2},
		{name: "plan without rulesets", reply: providerPollReply{status: 403, skipReason: "rules-plan-unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.ownerStore.pool.Exec(e.ctx, `
				INSERT INTO provider_poll_backoff (id, status, streak, skip_reason, retry_at) VALUES ($1, 403, 1, '', NULL)
				ON CONFLICT (id) DO UPDATE SET status=403, streak=1, skip_reason='', retry_at=NULL
			`, target.cause()); err != nil {
				t.Fatal(err)
			}
			body, err := providerPoll(e.ctx, e.app, target, func() ([]byte, providerPollReply, error) {
				if tc.fetchErr != nil {
					return nil, tc.reply, tc.fetchErr
				}
				return []byte("[]"), tc.reply, nil
			})
			if (tc.fetchErr == nil) != (err == nil) || tc.fetchErr == nil && string(body) != "[]" {
				t.Fatalf("poll = %s, %v", body, err)
			}
			var rows, streak int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(streak), 0) FROM provider_poll_backoff WHERE id=$1`, target.cause()).Scan(&rows, &streak); err != nil {
				t.Fatal(err)
			}
			if rows != tc.wantRows || streak != tc.wantStreak {
				t.Fatalf("backoff rows %d streak %d, want %d and %d", rows, streak, tc.wantRows, tc.wantStreak)
			}
		})
	}
}
