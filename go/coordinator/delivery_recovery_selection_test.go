package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestInstalledDeliveryRecoverySelection(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "invented-delivery-selection"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + githubPublicRepo + ".git", "defaultBranch": "main"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery test fixture."}},
	}}, e.ownerHeaders(), &doc{})

	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,created_at='2026-12-11T12:00:00Z',result_destination='Reviewed pull request',
		completion_requirements='{"liveCheck":"Verify the installed result","acceptance":"human"}' WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	lifecycleSQL(t, e, `INSERT INTO question(id,task_id,project_id,kind,text,answer,state,class)
		VALUES($1,$2,$3,'operator_decision','Which delivery?', 'Use #41 and stop recovery on #42', 'answered','information')`, newID(), id, project)

	branch, head := "fleet/"+sid, strings.Repeat("b", 40)
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: 41, URL: fleetDeliveryPRURL(41),
		Branch: "fleet/" + newID(), HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("c", 40),
		MergedAt: "2026-12-11T12:38:44Z", DeliveredAt: "2026-12-11T12:48:56Z",
		Release: "v1.261211.54", ReleaseTarget: strings.Repeat("d", 40), ReleaseCovered: true,
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261211.54"}}}
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)`,
		branchSession(pr.Branch), id, project, testOwnerEmail)
	duplicate := deliveryMergedPR{Repo: githubPublicRepo, Number: 42, URL: fleetDeliveryPRURL(42),
		Branch: branch, HeadSHA: head, Stage: string(contract.DeliveryStagePrOpen)}
	target := deliveryRecoveryTarget{ref: fleetDeliveryRepo, worker: db.DeliveryCIWorkersRow{Number: "42"}}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, item := range []deliveryMergedPR{pr, duplicate} {
			if err := audit(q, "publishing:"+githubPublicRepo, "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(project), SourceExecutionId: &run, Provider: "github", Host: "github.com", Repo: githubPublicRepo,
				Number: item.Number, State: "OPEN", Branch: item.Branch, HeadSha: item.HeadSHA, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(project)}); err != nil {
				return err
			}
		}
		for i := range deliveryRecoveryTurnLimit {
			if err := audit(q, "task:"+id, "delivery-recovery-admission", nil, deliveryRecoveryAdmission{
				Change: target.key(), Fingerprint: fmt.Sprint(i),
			}, auditExtra{ProjectID: ptr(project)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	observedRepo := func(installed, closed bool) deliverySnapRepo {
		pr.Delivered = installed
		pr.Stage = string(contract.DeliveryStageInstalling)
		if installed {
			pr.Stage = string(contract.DeliveryStageInstalled)
		}
		open := ghPull{Number: 42, Head: ghPullHead{Ref: branch, SHA: head}, UpdatedAt: "2026-12-11T12:50:00Z"}
		observed := ghRepo{open: []ghPull{open}, openReadAt: time.Now().Add(-time.Minute)}
		if closed {
			closedPR := open
			closedPR.ClosedAt = "2026-12-11T13:00:00Z"
			observed.closed = []ghPull{closedPR}
		}
		ci := githubDeliveryFacts(observed, time.Now())
		ci.OpenListReadAt = observed.openReadAt
		return deliverySnapRepo{
			Projects: []string{project}, Delivered: []deliverySnapPR{{deliveryMergedPR: pr, SnapDelivered: installed}},
			CI: ci,
		}
	}
	save := func(repo deliverySnapRepo) {
		t.Helper()
		snap := deliverySnapshot{Repos: map[string]deliverySnapRepo{githubPublicRepo: repo}}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return q.db().DeliverySnapshotPut(q.ctx(), jsonBytes(snap))
		}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(installed, closed bool) {
		t.Helper()
		save(observedRepo(installed, closed))
	}
	var current *deliverySnapRepo
	var previous map[int64]deliveryRevision
	var duplicateReadAt time.Time
	poll := func(observedHead string) {
		t.Helper()
		deliveryCIWorkerPassWithEvidence(e.ctx, e.app, fleetDeliveryRepo, []string{project}, nil, func(ctx context.Context, _, tool string, args map[string]string) ([]byte, error) {
			if tool == "delivery_required_branch" && observedHead == "closed" {
				return jsonBytes(doc{"name": branch}), nil
			}
			if tool != "pull_get" {
				t.Fatalf("unexpected forge read %s", tool)
			}
			if observedHead == "" && args["number"] == "42" {
				return nil, errors.New("github pull_get: not granted")
			}
			p := ghPull{Number: 42, State: "open", URL: duplicate.URL, MergeState: "dirty"}
			p.Head.Ref, p.Head.SHA, p.Head.Repo.FullName, p.Base.Ref = branch, observedHead, githubPublicRepo, "main"
			if observedHead == "closed" {
				p.State, p.Head.SHA = "closed", head
			}
			if observedHead == "merged" {
				p.State, p.Head.SHA, p.MergedAt = "closed", head, ptr(pr.MergedAt)
			}
			if args["number"] == "41" {
				merged := pr.MergedAt
				p.Number, p.State, p.URL, p.MergedAt = 41, "closed", pr.URL, &merged
				p.Head.Ref, p.Head.SHA = pr.Branch, pr.HeadSHA
			}
			readAt := time.Now()
			if p.Number == 42 && !duplicateReadAt.IsZero() {
				readAt = duplicateReadAt
			}
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = readAt
			return jsonBytes(p), nil
		}, current, previous)
	}
	checkRecovery := func(wantHead string, cancelOnly bool) {
		t.Helper()
		var gotHead string
		var options []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(p.data->>'head',''),q.options
			FROM task t LEFT JOIN problem p ON p.cause=$2 AND p.state='open' AND p.data->>'change'=$3
			LEFT JOIN question q ON q.id=p.question_id AND q.state='open' WHERE t.id=$1`,
			id, taskRecoveryCause(id, deliveryRecoveryCause), target.key()).Scan(&gotHead, &options); err != nil {
			t.Fatal(err)
		}
		if gotHead != wantHead || cancelOnly && string(options) != `["Cancel the task"]` {
			t.Fatalf("open recovery Problem head %q with options %s, want head %q, cancel-only required %v", gotHead, options, wantHead, cancelOnly)
		}
	}
	match := func(candidate deliveryMergedPR, stage string) {
		t.Helper()
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			matches, err := findTaskDeliveryMatches(q, []deliveryMergedPR{pr, candidate})
			if err == nil && (len(matches) != 1 || matches[0].taskID != id || matches[0].pr.Stage != stage) {
				return fmt.Errorf("matches %+v, want task stage %s", matches, stage)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	register := func(want int, message string) {
		t.Helper()
		input := doc{"taskId": id, "deliveryRecoverySelection": doc{
			"selectedNumber": 41, "selectedHead": pr.HeadSHA, "supersededNumber": 42, "supersededHead": head,
		}}
		code, body := e.callJSON(t, "POST", "/api/ops/task_update", input, e.ownerHeaders())
		if code != want || message != "" && body["message"] != message {
			t.Fatalf("selection returned %d %v, want %d %q", code, body, want, message)
		}
	}

	snapshot(true, false)
	poll(head)
	checkRecovery(head, true) // The retained informational answer alone never authorizes a recovery change.
	match(duplicate, "ambiguous")

	snapshot(false, false)
	register(409, "The selected pull request has no matching verified installation")
	checkRecovery(head, true)

	snapshot(true, false)
	register(409, "The selected pull request needs recorded exact-head review")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "forge:"+githubPublicRepo+":"+pr.HeadSHA, "code-review", nil, doc{
			"headSha": pr.HeadSHA, "branch": pr.Branch, "provider": "github", "host": "github.com",
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	var refusal *HTTPError
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		q.person, q.agent = &Person{Email: testOwnerEmail, Owner: true}, "execution:"+run
		return recordDeliveryRecoverySelection(q, id, contract.TaskDeliveryRecoverySelection{
			SelectedNumber: 41, SelectedHead: pr.HeadSHA, SupersededNumber: 42, SupersededHead: head,
		})
	}); !errors.As(err, &refusal) || refusal.Code != 403 {
		t.Fatalf("own-revision selection returned %v, want 403", err)
	}

	snapshot(true, true)
	register(409, "The superseded revision needs a matching open delivery observation")
	snapshot(true, false)
	lifecycleSQL(t, e, "UPDATE task SET result_destination='Reviewed pull request in owner/other-repo' WHERE id=$1", id)
	register(409, "The selected pull request has no matching verified installation")
	lifecycleSQL(t, e, "UPDATE task SET result_destination='Reviewed pull request in ``' WHERE id=$1", id)
	register(409, "The selected pull request has no matching verified installation")
	lifecycleSQL(t, e, "UPDATE task SET result_destination='Reviewed pull request in TASKQORG/FLEET' WHERE id=$1", id)
	register(200, "")
	poll(head)
	checkRecovery("", false)
	failed := observedRepo(true, false)
	failed.Problem = "invented failure reading the previous repository list"
	save(failed)
	fresh := observedRepo(true, false)
	current = &fresh // Recovery runs before saving the first good repository snapshot.
	poll("")
	checkRecovery("", false)
	save(fresh)
	current = nil
	match(duplicate, string(contract.DeliveryStageInstalled))
	snapshot(true, true)
	poll("")
	checkRecovery(head, false) // A newer closure removes the retained-open fallback.
	snapshot(true, false)      // A partial poll must fence off the older good snapshot.
	priorRepo := deliveryRepo{projects: []string{project}, delivered: []deliveryMergedPR{pr}, ci: observedRepo(true, false).CI}
	partial := priorRepo
	partial.problem = "invented workflow read failure"
	closedAt := time.Now().Add(-time.Second)
	closure := fleetPartialRecoveryEvidence(&partial, &priorRepo, ghRepo{
		closed: []ghPull{{Number: 42, Head: ghPullHead{Ref: branch, SHA: head}}}, closedReadAt: closedAt,
	})
	if revision := partial.ci.Changes[42]; !revision.Closed || !revision.ObservedAt.Equal(closedAt) {
		t.Fatalf("partial repository lost its observed closure: %+v", revision)
	}
	current = &closure
	poll("")
	checkRecovery(head, false) // A denied individual read cannot reuse the older good snapshot.
	duplicateReadAt = closedAt.Add(-time.Second)
	poll(head)
	checkRecovery(head, false) // An older individual open observation cannot clear the Problem either.
	duplicateReadAt = time.Time{}
	changed := duplicate
	changed.HeadSHA = strings.Repeat("e", 40)
	partial = priorRepo
	partial.problem = "invented workflow read failure"
	newer := fleetPartialRecoveryEvidence(&partial, &priorRepo, ghRepo{
		open:       []ghPull{{Number: 42, Head: ghPullHead{Ref: branch, SHA: changed.HeadSHA}}},
		openReadAt: time.Now(), closedReadAt: time.Now(),
	})
	current = &newer
	poll("")
	checkRecovery(head, false) // A newer list revision also fences off the older matching open head.
	duplicateReadAt = newer.CI.Changes[42].ObservedAt.Add(-time.Second)
	poll(head)
	checkRecovery(head, false) // A successful cached read also leaves the newer revision in control.
	duplicateReadAt = time.Time{}
	current = nil
	snapshot(true, false)
	poll(head)
	checkRecovery("", false)
	var answered string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answer FROM question WHERE task_id=$1 AND class='information'
		AND state='answered'`, id).Scan(&answered); err != nil || answered != "Use #41 and stop recovery on #42" {
		t.Fatalf("retained answer %q, err %v", answered, err)
	}
	var accepted *time.Time
	var req []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_at, completion_requirements FROM task WHERE id=$1", id).
		Scan(&accepted, &req); err != nil || accepted != nil || !json.Valid(req) ||
		!strings.Contains(string(req), `"Verify the installed result"`) || !strings.Contains(string(req), `"human"`) {
		t.Fatalf("selection changed result requirements or acceptance: %v %s %v", accepted, req, err)
	}

	fresh = observedRepo(true, false)
	fresh.Items = []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Url: duplicate.URL,
		Stage: contract.DeliveryStagePrOpen, Branch: &branch, HeadSha: &head}}
	current = &fresh
	poll(changed.HeadSHA)
	checkRecovery(changed.HeadSHA, false)
	checkCompeting := func() {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			state := (deliverySnapshot{Repos: map[string]deliverySnapRepo{githubPublicRepo: fresh}}).state()
			if err := observeTaskDeliveries(q, state.repos); err != nil {
				return err
			}
			proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
			if err != nil {
				return err
			}
			if stage := jsonPathString(proof.Proof, "stage"); stage != "ambiguous" {
				return fmt.Errorf("delivery correlated as %q with a competing revision", stage)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkCompeting()
	poll("merged") // A confirmed merge of the same head also competes before the list catches up.
	checkCompeting()
	fresh.Items = nil // The open list can drop the PR before the merge list contains it.
	checkCompeting()

	snapshot(false, false)
	match(duplicate, "ambiguous")

	fresh = observedRepo(true, false)
	current = &fresh
	poll("closed") // The individual close arrives after the cached open list.
	save(fresh)
	register(409, "The superseded revision needs a matching open delivery observation")
	previous = fresh.CI.Changes
	stale := observedRepo(true, false)
	current = &stale
	poll("") // The same cached open list returns, and the individual read is denied.
	save(stale)
	register(409, "The superseded revision needs a matching open delivery observation")
}
