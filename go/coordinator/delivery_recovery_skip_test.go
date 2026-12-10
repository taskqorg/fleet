package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestDeliveryRecoverySkipPaths(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delivery"}
	for _, tc := range []struct {
		name, cause string
	}{
		{"no managed binding", "missing-binding"},
		{"binding query fails", "binding-read-error"},
		{"binding query fails with retained proof", "binding-read-error"},
		{"binding query fails with retained exact head", "binding-read-error"},
		{"keyless branch link", "missing-recovery-key"},
		{"keyless retained proof", "missing-recovery-key"},
		{"keyless proof written after newer forge read", "missing-recovery-key"},
		{"keyless managed binding", "missing-recovery-key"},
		{"pending before read", "task-work-pending"},
		{"pending-work query fails", "recovery-error"},
		{"pending after read", "task-work-pending"},
		{"provider deferral", "forge-read-deferred"},
		{"provider deferral after confirmed closure", "forge-closed"},
		{"reopened with older cached checks", "observation-before-worker-ended"},
		{"reopened in newer repository list", "forge-observation-superseded"},
		{"task removed", "task-missing"},
		{"task moved", "binding-project-changed"},
		{"task paused", "task-ineligible-state"},
		{"forge merged", "forge-merged"},
		{"merged publishing receipt", "forge-merged"},
		{"keyless closed publishing receipt", "forge-closed"},
		{"newer open proof after closed receipt", "missing-recovery-key"},
		{"proof past merge", "retained-past-merge"},
		{"checks running", "forge-work-in-progress"},
		{"failed check with another still running", "forge-work-in-progress"},
		{"merge queued", "forge-work-in-progress"},
		{"forge activity is unknown", "forge-activity-unknown"},
		{"old observation", "observation-before-worker-ended"},
		{"review already running", "exact-head-review-in-progress"},
		{"existing authority Problem", "merge-authority-problem"},
		{"owned CI rerun", "publishing-ci-owns-head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting', wait_reason=$3 WHERE id=$1", task, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", session, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			head, branch := strings.Repeat("a", 40), "fleet/"+session
			target := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{
				ProjectID: ptr(project), TaskID: &task, SessionID: &session, ExecutionID: run,
				Number: "42", Head: head, Branch: branch, BaseBranch: "main",
			}}
			observation := deliveryRecoveryObservation{head: head, readAt: time.Now()}
			startWork := func() {
				lifecycleSQL(t, e, "UPDATE execution SET state='running', ended_at=NULL WHERE id=$1", run)
			}
			read := func(ctx context.Context, project, tool string, args map[string]string) ([]byte, error) {
				t.Fatalf("unexpected forge read %s", tool)
				return nil, nil
			}
			if strings.HasPrefix(tc.name, "binding query fails") {
				lifecycleSQL(t, e, "ALTER TABLE execution RENAME COLUMN tombstoned_at TO invented_unreadable_tombstoned_at")
				defer lifecycleSQL(t, e, "ALTER TABLE execution RENAME COLUMN invented_unreadable_tombstoned_at TO tombstoned_at")
			}
			switch tc.name {
			case "pending-work query fails":
				lifecycleSQL(t, e, "ALTER TABLE queued_message RENAME COLUMN tombstoned_at TO invented_unreadable_tombstoned_at")
				defer lifecycleSQL(t, e, "ALTER TABLE queued_message RENAME COLUMN invented_unreadable_tombstoned_at TO tombstoned_at")
			case "pending before read":
				startWork()
			case "pending after read":
				observation.draft = true
			case "provider deferral", "provider deferral after confirmed closure":
				read = func(context.Context, string, string, map[string]string) ([]byte, error) {
					return nil, &providerPollDeferred{until: time.Now().Add(time.Minute)}
				}
			case "reopened with older cached checks", "reopened in newer repository list":
				read = func(ctx context.Context, _, tool string, args map[string]string) ([]byte, error) {
					switch tool {
					case "pull_get":
						*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now().Add(time.Second)
						if tc.name == "reopened in newer repository list" {
							*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now().Add(-2 * time.Minute)
						}
						pr := ghPull{Number: 42, State: "open"}
						pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = branch, head, ref.Slug, "main"
						return jsonBytes(pr), nil
					case "delivery_required_checks":
						return []byte(`[]`), nil
					case "delivery_required_branch":
						return jsonBytes(doc{"name": args["ref"]}), nil
					case "delivery_check_runs":
						*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now().Add(-time.Minute)
						return []byte(`{"total_count":0,"check_runs":[]}`), nil
					case "commit_status":
						return jsonBytes(doc{"sha": head, "total_count": 0, "statuses": []doc{}}), nil
					case "delivery_merge_queue_entry":
						*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now().Add(-time.Minute)
						return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
							"number": 42, "headRefOid": head, "state": "CLOSED", "mergeQueueEntry": nil,
						}}}}), nil
					default:
						t.Fatalf("unexpected forge read %s", tool)
						return nil, nil
					}
				}
			case "task removed":
				task = newID()
			case "task moved":
				lifecycleSQL(t, e, "UPDATE task SET project_id='fleet' WHERE id=$1", task)
			case "task paused":
				lifecycleSQL(t, e, "UPDATE task SET state='paused' WHERE id=$1", task)
			case "forge merged":
				observation.merged = true
			case "proof past merge":
				pr := deliveryMergedPR{Repo: ref.Slug, Number: 42, Branch: branch, HeadSHA: head,
					URL: "https://github.com/" + ref.Slug + "/pull/42", Stage: string(contract.DeliveryStageMerged)}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4)`, task, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(task, "", pr))
			case "keyless retained proof", "keyless proof written after newer forge read", "binding query fails with retained proof":
				pr := deliveryMergedPR{Repo: ref.Slug, Number: 42, Branch: branch, HeadSHA: head,
					URL: publishingGCURL(ref, 42), HeadObservedAt: time.Now().Add(-time.Minute), Stage: string(contract.DeliveryStagePrOpen)}
				if tc.name == "keyless proof written after newer forge read" {
					head = strings.Repeat("d", 40)
					newer := deliveryRecoveryObservation{head: head, running: true, readAt: time.Now()}
					if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
						return admitDeliveryCIWorker(q, target, newer, nil)
					}); err != nil {
						t.Fatal(err)
					}
				}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4)`, task, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr}), deliveryCheckKey(task, "", pr))
			case "checks running":
				observation.running = true
			case "failed check with another still running":
				observation.check, observation.running = "go", true
			case "merge queued":
				observation.queued = true
			case "forge activity is unknown":
				observation.activityUnknown = true
			case "old observation":
				observation.readAt = time.Now().Add(-time.Hour)
			case "review already running":
				parent, reviewer := newID(), newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,session_id,project_id)
					VALUES($1,'agent_run','succeeded',$2,$3)`, parent, session, project)
				lifecycleSQL(t, e, `INSERT INTO session(id,project_id,created_by_execution_id,payload)
					VALUES($1,$2,$3,'{"role":"reviewer","access":"read"}')`, reviewer, project, parent)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,session_id,project_id,data)
					VALUES($1,'agent_run','running',$2,$3,$4)`, newID(), reviewer, project, jsonBytes(doc{
					"dispatch": doc{"input": "Review " + head},
				}))
			case "existing authority Problem":
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if err := audit(q, "forge:"+ref.Slug+":"+head, "code-review", nil, doc{
						"headSha": head, "branch": branch, "host": ref.Host, "provider": ref.Provider,
					}, auditExtra{ProjectID: ptr(project)}); err != nil {
						return err
					}
					return problemRaise(q, "delivery", Problem{Cause: mergePermissionTarget(ref, "main").cause(project),
						ProjectID: project, Text: "Invented merge authority Problem"})
				}); err != nil {
					t.Fatal(err)
				}
			case "owned CI rerun":
				observation.check = "go"
				lifecycleSQL(t, e, `INSERT INTO publishing_ci_recovery
					(id,project_id,round_key,repo,number,head_sha,run_number,original_attempt,source_execution_id,state,payload)
					VALUES($1,$2,$3,$4,42,$5,1,1,$6,'queued','{}')`, newID(), project,
					ciRecoveryRoundKey(ref.Host, ref.Slug, "42", head), ref.Slug, head, run)
			}
			item := contract.DeliveryItem{Number: 42, Repo: ref.Slug, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStagePrOpen}
			terminalReceipt := tc.name == "merged publishing receipt" || tc.name == "keyless closed publishing receipt"
			reopenedReceipt := tc.name == "newer open proof after closed receipt"
			retain := func(q *Request, seen time.Time) error {
				current, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, current, deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: publishingGCURL(ref, 42), Branch: branch,
					HeadSHA: head, HeadObservedAt: seen, Stage: string(contract.DeliveryStagePrOpen)})
			}
			if reopenedReceipt {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return retain(q, time.Now().Add(-time.Minute))
				}); err != nil {
					t.Fatal(err)
				}
			}
			if terminalReceipt || reopenedReceipt || tc.name == "keyless managed binding" || tc.name == "provider deferral after confirmed closure" || tc.name == "reopened with older cached checks" || tc.name == "reopened in newer repository list" {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					state := "OPEN"
					switch tc.name {
					case "merged publishing receipt":
						state = "MERGED"
					case "keyless closed publishing receipt", "newer open proof after closed receipt":
						state = "CLOSED"
					}
					return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: &run, Number: 42, State: state,
						Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
					}, auditExtra{ProjectID: ptr(project)})
				}); err != nil {
					t.Fatal(err)
				}
				if !terminalReceipt && !reopenedReceipt {
					head = strings.Repeat("c", 40)
				}
			}
			if tc.name == "pending after read" {
				read = func(ctx context.Context, _ string, tool string, _ map[string]string) ([]byte, error) {
					if tool != "pull_get" {
						return nil, errors.New("invented unavailable draft check")
					}
					startWork()
					pr := ghPull{Number: 42, Draft: true, State: "open"}
					pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
					*ctx.Value(forgeReadAtKey{}).(*time.Time) = observation.readAt
					return jsonBytes(pr), nil
				}
			}
			var retainedOpen deliveryRecoveryOpenList
			if terminalReceipt {
				oldHead, oldAt := strings.Repeat("d", 40), time.Now().Add(-time.Minute)
				proof := deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: publishingGCURL(ref, 42), Branch: branch,
					HeadSHA: oldHead, HeadObservedAt: oldAt, Stage: string(contract.DeliveryStagePrOpen)}
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4)`, task, project, jsonBytes(deliverySnapPR{deliveryMergedPR: proof}), deliveryCheckKey(task, "", proof))
				retainedOpen.Exact = map[string]deliveryRecoveryHead{
					deliveryRecoveryHeadKey(target.worker): {TaskID: task, ProjectID: project, Branch: branch, Head: oldHead, Open: true, Active: true, ReadAt: oldAt},
				}
			}
			if reopenedReceipt {
				reopenedAt := time.Now().UTC().Truncate(time.Microsecond).Add(time.Second)
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if err := retain(q, reopenedAt); err != nil {
						return err
					}
					return retain(q, reopenedAt.Add(time.Minute))
				}); err != nil {
					t.Fatal(err)
				}
				var observed time.Time
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT (proof->>'headObservedAt')::timestamptz FROM task_delivery_result WHERE task_id=$1", task).Scan(&observed); err != nil || !observed.Equal(reopenedAt) {
					t.Fatalf("stable open polls should keep the reopen timestamp %v, got %v (%v)", reopenedAt, observed, err)
				}
			}
			for range 2 {
				switch tc.name {
				case "no managed binding", "binding query fails":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{Items: []contract.DeliveryItem{item}, ReadAt: time.Now()}, read)
				case "keyless closed publishing receipt":
					retained := deliveryKeylessRecoveryPass(e.ctx, e.app, deliveryState{}, map[contract.RepoRef][]string{ref: {project}})
					if retained[project+":"+mergePermissionTarget(ref, "").repositoryKey()].ClosedHeads[42].At.IsZero() {
						t.Fatal("the keyless pass did not retain its only closure evidence")
					}
				case "newer open proof after closed receipt":
					observed := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{}, nil)
					if !slices.Contains(observed.KeylessTasks, task) {
						t.Fatal("an older closed receipt displaced newer durable open proof")
					}
				case "binding query fails with retained proof", "merged publishing receipt":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{}, read)
				case "binding query fails with retained exact head":
					open := deliveryRecoveryOpenList{Exact: map[string]deliveryRecoveryHead{
						deliveryRecoveryHeadKey(target.worker): {TaskID: task, ProjectID: project, Branch: branch, Head: head, Open: true, ReadAt: time.Now()},
					}}
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, open, read)
				case "provider deferral after confirmed closure", "reopened with older cached checks":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{
						ClosedHeads: map[int64]deliveryRecoveryIdle{42: {Head: head, At: time.Now()}},
					}, read)
				case "reopened in newer repository list":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{
						Items: []contract.DeliveryItem{item}, ReadAt: time.Now(),
					}, read)
				case "keyless branch link", "keyless managed binding":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{Items: []contract.DeliveryItem{item}, ReadAt: time.Now()}, nil)
				case "keyless retained proof", "keyless proof written after newer forge read":
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{}, nil)
				case "pending before read", "pending after read", "provider deferral":
					if err := deliveryCIWorkerPoll(e.ctx, e.app, target, deliveryRecoveryActivity{}, read, nil); err != nil {
						t.Fatal(err)
					}
				case "pending-work query fails":
					if err := deliveryCIWorkerPoll(e.ctx, e.app, target, deliveryRecoveryActivity{}, read, nil); err == nil {
						t.Fatal("the failed pending-work read was not reported")
					}
				default:
					if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
						return admitDeliveryCIWorker(q, target, observation, nil)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			count := 1
			if tc.name == "keyless proof written after newer forge read" {
				count = 2
			}
			assertDeliveryRecoverySkip(t, e, task, target.key(), head, tc.cause, count)
			if terminalReceipt {
				for range 2 {
					observed := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, retainedOpen, nil)
					key := deliveryRecoveryHeadKey(target.worker)
					if slices.Contains(observed.KeylessTasks, task) || !observed.exactSuperseded(key, retainedOpen.Exact[key]) {
						t.Fatalf("terminal receipt retained stale open activity: %+v", observed)
					}
				}
				assertDeliveryRecoverySkip(t, e, task, target.key(), head, tc.cause, 1)
			}
			if tc.name == "keyless managed binding" {
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{}, nil)
				assertDeliveryRecoverySkip(t, e, task, target.key(), head, tc.cause, 1)
			}
			if tc.name == "no managed binding" {
				cachedHead := head
				cached := item
				cached.HeadSha = &cachedHead
				cachedAt := time.Now()
				head = strings.Repeat("b", 40)
				for range 2 {
					deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{Items: []contract.DeliveryItem{item}, ReadAt: time.Now()}, read)
				}
				assertDeliveryRecoverySkip(t, e, task, target.key(), head, tc.cause, 2)
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{},
					deliveryRecoveryOpenList{Items: []contract.DeliveryItem{cached}, ReadAt: cachedAt}, read)
				assertDeliveryRecoverySkip(t, e, task, target.key(), head, tc.cause, 2)
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{Items: []contract.DeliveryItem{item}, ReadAt: time.Now()}, nil)
				assertDeliveryRecoverySkip(t, e, task, target.key(), head, "missing-recovery-key", 3)
			}
		})
	}
}

func assertDeliveryRecoverySkip(t *testing.T, e *testCoordEnv, task, change, head, cause string, want int) {
	t.Helper()
	var count int
	var gotChange, gotHead, gotCause string
	err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) OVER(), value->>'change', value->>'head', value->>'cause'
		FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-skip' ORDER BY seq DESC LIMIT 1`, task).
		Scan(&count, &gotChange, &gotHead, &gotCause)
	if err != nil || count != want || gotChange != change || gotHead != head || gotCause != cause {
		t.Fatalf("skip = (%d, %q, %q, %q), err %v, want (%d, %q, %q, %q)", count, gotChange, gotHead, gotCause, err, want, change, head, cause)
	}
}

func TestDeliveryRecoveryFreshRequestDoesNotRefreshCachedActivity(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting' WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/recovery"}
	branch, head := "fleet/"+sid, strings.Repeat("a", 40)
	worker := db.DeliveryCIWorkersRow{TaskID: &id, ProjectID: ptr(project), Number: "42", Branch: branch, BaseBranch: "main", Head: head}
	started := time.Now().UTC()
	cachedAt, freshAt := started.Add(-time.Minute), started.Add(time.Second)

	for _, tc := range []struct {
		name    string
		checkAt time.Time
		want    contract.DeliveryStage
	}{
		{name: "unreadable queue leaves activity stale", want: contract.DeliveryStagePrOpen},
		{name: "cached running check leaves activity stale", checkAt: cachedAt, want: contract.DeliveryStagePrOpen},
		{name: "fresh running check keeps duty custody", checkAt: freshAt, want: contract.DeliveryStagePrCi},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := deliveryRecoveryTarget{ref: ref, worker: worker, activeHead: head, listedAt: cachedAt}
			fact := deliveryRecoveryHead{Branch: branch, Head: head, ReadAt: cachedAt, TaskID: id,
				ProjectID: project, Open: true, Active: true, ActiveAt: cachedAt}
			read := func(ctx context.Context, _, tool string, _ map[string]string) ([]byte, error) {
				stamp := func(at time.Time) { *ctx.Value(forgeReadAtKey{}).(*time.Time) = at }
				switch tool {
				case "pull_get":
					stamp(freshAt)
					pr := ghPull{Number: 42, State: "open"}
					pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = branch, head, ref.Slug, "main"
					return jsonBytes(pr), nil
				case "delivery_required_checks":
					return []byte("[]"), nil
				case "delivery_required_branch":
					return []byte(`{"name":"main"}`), nil
				case "delivery_check_runs":
					if tc.checkAt.IsZero() {
						stamp(freshAt)
						return []byte(`{"total_count":0,"check_runs":[]}`), nil
					}
					stamp(tc.checkAt)
					return jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": 1, "head_sha": head, "status": "in_progress"}}}), nil
				case "commit_status":
					stamp(freshAt)
					return jsonBytes(doc{"sha": head, "total_count": 0, "statuses": []doc{}}), nil
				case "delivery_merge_queue_entry":
					return nil, errors.New("invented queue read failure")
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			if err := deliveryCIWorkerPoll(e.ctx, e.app, target, deliveryRecoveryActivity{}, read,
				func(o deliveryRecoveryObservation, readErr error) { fact = fact.observed(worker, o, readErr) }); err != nil {
				t.Fatal(err)
			}
			if !fact.ReadAt.Equal(freshAt) || !fact.Active {
				t.Fatalf("fresh request should preserve last known active fence: %+v", fact)
			}
			list := deliveryRecoveryOpenList{Exact: map[string]deliveryRecoveryHead{deliveryRecoveryHeadKey(worker): fact}}
			repo := &deliveryRepo{problem: "invented partial repository poll", pollStartedAt: started, recoveryList: &list}
			if got := recoveryForgeStage(repo, id, 42, branch, head, cachedAt, cachedAt, contract.DeliveryStagePrOpen, false, false); got != tc.want {
				t.Fatalf("duty stage = %q, want %q (activity observed %v)", got, tc.want, fact.ActiveAt)
			}
			if got := recoveryForgeStage(repo, id, 42, branch, head, cachedAt, cachedAt, contract.DeliveryStagePrOpen, false, true); got != contract.DeliveryStagePrCi {
				t.Fatalf("operator lost the last known active fence: %q", got)
			}
		})
	}
}

func TestGitHubDeliveryRecoveryPartialWorkflowActivityUsesActualReadTime(t *testing.T) {
	started := time.Now().UTC()
	branch, head := "fleet/invented", strings.Repeat("a", 40)
	run := ghRun{Branch: branch, HeadSHA: head, Event: "pull_request"}
	item := contract.DeliveryItem{Number: 42, Branch: &branch}
	if cached := githubRecoveryActivitySince([]ghRun{run}, nil, started.Add(-time.Second), time.Time{}, started); cached.active(item, head) {
		t.Fatal("cached workflows cannot hold duty custody after a failed poll")
	}
	if fresh := githubRecoveryActivitySince(nil, []ghRun{run}, time.Time{}, started.Add(time.Second), started); !fresh.active(item, head) {
		t.Fatal("a successful current workflow read still holds duty custody")
	}
}

func TestDeliveryRecoveryAuditsOpenListAfterLaterPollFailure(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", id, project)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			branch, head := "fleet/"+sid, strings.Repeat("a", 40)
			ref := contract.RepoRef{Provider: provider, Slug: "invented/partial-poll"}
			var pulls []ghPull
			var mrs []glMR
			var open deliveryRepoRead
			var reply []byte
			if provider == "github" {
				ref.Host = "github.com"
				pr := ghPull{Number: 7, State: "open"}
				pr.Head.Ref, pr.Head.SHA = branch, head
				open = deliveryRepoRead{"pulls_open", &pulls}
				reply = jsonBytes([]ghPull{pr})
			} else {
				ref.Host = "gitlab.invented.invalid"
				open = deliveryRepoRead{"mrs_open", &mrs}
				reply = jsonBytes([]glMR{{IID: 7, State: "opened", SourceBranch: branch, SHA: head}})
			}
			laterErr := errors.New("invented later read failure")
			openAt, listed, err := pollDeliveryRepo(e.ctx, []deliveryRepoRead{open, {"later", new(any)}},
				func(_ context.Context, tool string) ([]byte, error) {
					if tool == open.tool {
						return reply, nil
					}
					return nil, laterErr
				})
			if !listed || !errors.Is(err, laterErr) {
				t.Fatalf("partial poll = (listed=%v, %v)", listed, err)
			}
			var items []contract.DeliveryItem
			if provider == "github" {
				items, _, _ = deliveryStagesWithMerged(project, ref.Slug, ghRepo{open: pulls}, taskDeliveryRollout{}, time.Now())
			} else {
				items, _ = gitlabDeliveryStages(project, ref.Host, ref.Slug, glRepo{open: mrs}, time.Now())
			}
			openList := deliveryRecoveryOpenList{Items: items, ReadAt: openAt}
			unbound := func(context.Context, string, string, map[string]string) ([]byte, error) {
				t.Fatal("branch-only task has no managed binding to read")
				return nil, nil
			}
			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, openList, unbound)
			// The task starts waiting after the partial pass. A restart and failed
			// first read still leave recovery the preceding open-list observation.
			key := mergePermissionTarget(ref, "").repositoryKey()
			snap := snapshotOf(deliveryState{repos: map[string]*deliveryRepo{
				key: {recoveryList: &openList, projects: []string{project}, problem: laterErr.Error()},
			}})
			var restored deliverySnapshot
			if err := json.Unmarshal(jsonBytes(snap), &restored); err != nil {
				t.Fatal(err)
			}
			lifecycleSQL(t, e, "UPDATE task SET state='waiting' WHERE id=$1", id)
			openList = restored.state().repos[key].recoveryOpenList()
			// The next bounded page omits the earlier request but cannot prove closure.
			later := []contract.DeliveryItem{{Number: 8, Stage: contract.DeliveryStagePrOpen}}
			openList = openList.withItems(later, time.Now(), false, nil)
			if !openList.itemReadAt(7).Equal(openAt) {
				t.Fatal("retained open request inherited the newer page's timestamp")
			}
			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, openList, unbound)
			change := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "7"}}.key()
			assertDeliveryRecoverySkip(t, e, id, change, head, "missing-binding", 1)
			full := openList.withItems(later, time.Now(), true, nil)
			if len(full.Items) != 2 {
				t.Fatal("a complete page removed an omitted branch before its exact read")
			}
			exactHead := head
			activity := deliveryRecoveryActivity{observeBranch: func(ctx context.Context, _ string, tool string, _ map[string]string) ([]byte, error) {
				*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now()
				if provider == "github" && tool == "pull_get" {
					pr := ghPull{Number: 7, State: "closed"}
					pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName = branch, exactHead, ref.Slug
					return jsonBytes(pr), nil
				}
				if provider == "gitlab" && tool == "delivery_mr" {
					return jsonBytes(glMR{IID: 7, State: "closed", SourceProjectID: 1, TargetProjectID: 1, SourceBranch: branch, SHA: head}), nil
				}
				t.Fatalf("unexpected exact closure read %s", tool)
				return nil, nil
			}}
			closed := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, activity, full, unbound)
			if !closed.supersededByClosure(7, openAt) {
				t.Fatal("exact branch-only closure was not retained after a complete omission")
			}
			assertDeliveryRecoverySkip(t, e, id, change, head, "forge-closed", 2)
			if provider == "github" {
				exactHead = strings.Repeat("b", 40)
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, activity, full, nil)
				assertDeliveryRecoverySkip(t, e, id, change, exactHead, "forge-closed", 3)
				closedHead := strings.Repeat("c", 40)
				merged := contract.DeliveryItem{Number: 7, HeadSha: &closedHead, Branch: &branch, Stage: contract.DeliveryStageMerged}
				terminalReadAt := time.Now()
				terminal := ghPull{Number: 7, State: "closed"}
				terminal.Head.Ref, terminal.Head.SHA = branch, closedHead
				stillOpen := terminal
				stillOpen.State, stillOpen.Head.SHA = "open", head
				facts := githubDeliveryFacts(ghRepo{open: []ghPull{stillOpen}, closed: []ghPull{terminal},
					openReadAt: openAt, closedReadAt: terminalReadAt}, terminalReadAt.Add(time.Second))
				listedClosed := openList.withItems(append(later, merged), openAt, true, facts.Changes)
				if !listedClosed.ClosedHeads[7].At.Equal(terminalReadAt) {
					t.Fatal("terminal observation inherited the open-list timestamp")
				}
				deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, listedClosed, unbound)
				assertDeliveryRecoverySkip(t, e, id, change, closedHead, "forge-closed", 4)
			}
		})
	}
}

func TestDeliveryRecoveryRetainsExactHeadWithoutAnotherAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting' WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/recovery-head"}
	head, other, branch := strings.Repeat("a", 40), strings.Repeat("b", 40), "fleet/"+sid
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &run, Number: 7, State: "OPEN",
			Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	observe := func(ctx context.Context, _ string, tool string, _ map[string]string) ([]byte, error) {
		if tool != "pull_get" {
			return nil, &providerPollDeferred{until: time.Now().Add(time.Minute)}
		}
		pr := ghPull{Number: 7, State: "open"}
		pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = branch, head, ref.Slug, "main"
		*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now()
		return jsonBytes(pr), nil
	}
	items := []contract.DeliveryItem{{Number: 7, Stage: contract.DeliveryStagePrOpen, Branch: &branch, HeadSha: &head}}
	open := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{Items: items, ReadAt: time.Now()}, observe)
	active := open.Exact[id+":7"]
	active.Active = true
	open.Exact[id+":7"] = active
	items[0].HeadSha = &other
	open = deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, open.withItems(items, time.Now(), true, nil), observe)
	if fact := open.Exact[id+":7"]; !fact.Active || fact.Head != head {
		t.Fatalf("deferred activity read erased last confirmed activity: %+v", fact)
	}
	change := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "7"}}.key()
	assertDeliveryRecoverySkip(t, e, id, change, head, "forge-read-deferred", 1)
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, open, nil)
	assertDeliveryRecoverySkip(t, e, id, change, head, "missing-recovery-key", 2)
}

func TestDeliveryRecoverySkipKeepsNewerHeadThanDelayedReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting' WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delayed-receipt"}
	older, head, branch := strings.Repeat("a", 40), strings.Repeat("b", 40), "fleet/"+sid
	seen := time.Now().Add(-time.Minute)
	target := deliveryRecoveryTarget{ref: ref, listedHead: head, listedAt: seen,
		worker: db.DeliveryCIWorkersRow{TaskID: &id, ProjectID: ptr(project), Number: "7"}}
	if err := target.skipPass(e.ctx, e.app, "", "forge-read-deferred"); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		earlier := contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &run, Number: 7, State: "OPEN", Provider: ref.Provider,
			Host: ref.Host, Repo: ref.Slug, HeadSha: older, Branch: branch, Result: jsonBytes(doc{"observedAt": seen.Add(-time.Second).Format(time.RFC3339Nano)}),
		}
		current := earlier
		current.HeadSha, current.Result = head, jsonBytes(doc{"observedAt": seen.Format(time.RFC3339Nano)})
		for _, record := range []contract.PublishingHostRecord{current, earlier} {
			if err := audit(q, "publishing:"+ref.Slug, "status", nil, record, auditExtra{ProjectID: ptr(project)}); err != nil {
				return err
			}
		}
		earlier.State = "CLOSED"
		return audit(q, "publishing:"+ref.Slug, "status", nil, earlier, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		workers, err := q.db().DeliveryCIWorkers(q.ctx(), db.DeliveryCIWorkersParams{
			Repo: ref.Slug, Provider: ref.Provider, Host: ref.Host, Projects: []string{project},
		})
		if err == nil && (len(workers) != 1 || workers[0].Head != head) {
			t.Fatalf("delayed receipts displaced the current open binding: %+v", workers)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, deliveryRecoveryOpenList{}, nil)
	}
	assertDeliveryRecoverySkip(t, e, id, target.key(), head, "missing-recovery-key", 2)
}

func TestDeliveryRecoveryKeepsKeylessBranchEvidenceAcrossPasses(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2 WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.invented.invalid", Slug: "invented/retired-key"}
	branch, head := "fleet/"+sid, strings.Repeat("a", 40)
	open := deliveryRecoveryOpenList{ReadAt: time.Now(), Items: []contract.DeliveryItem{{
		Number: 7, Stage: contract.DeliveryStagePrOpen, Branch: &branch, HeadSha: &head,
	}}}
	key := mergePermissionTarget(ref, "").repositoryKey()
	previous := deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, recoveryList: &open}}}
	configured := map[contract.RepoRef][]string{ref: {project}}
	retained := deliveryKeylessRecoveryPass(e.ctx, e.app, previous, configured)
	var restored deliverySnapshot
	if err := json.Unmarshal(jsonBytes(snapshotOf(deliveryState{keyless: retained})), &restored); err != nil {
		t.Fatal(err)
	}
	unbound := func(context.Context, string, string, map[string]string) ([]byte, error) {
		t.Fatal("branch-only task has no managed binding to read")
		return nil, nil
	}
	_, afterFailedRead := deliveryRecoveryWithoutOpenList(e.ctx, e.app, restored.state(), ref, []string{project}, deliveryRecoveryOpenList{}, unbound)
	lifecycleSQL(t, e, "UPDATE task SET state='waiting' WHERE id=$1", id)
	change := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "7"}}.key()
	_, secondFailedRead := deliveryRecoveryWithoutOpenList(e.ctx, e.app, deliveryState{keyless: afterFailedRead}, ref, []string{project}, deliveryRecoveryOpenList{}, unbound)
	assertDeliveryRecoverySkip(t, e, id, change, head, "missing-binding", 1)
	deliveryKeylessRecoveryPass(e.ctx, e.app, deliveryState{keyless: secondFailedRead, repos: map[string]*deliveryRepo{
		key: {projects: []string{project}, problem: "invented failure after key restoration"},
	}}, configured)
	assertDeliveryRecoverySkip(t, e, id, change, head, "missing-recovery-key", 2)
	later := []contract.DeliveryItem{{Number: 8, Stage: contract.DeliveryStagePrOpen}}
	next := deliveryRecoveryWithOpenList(restored.state(), ref, []string{project}, deliveryRecoveryOpenList{}, later, time.Now(), false, nil)
	if len(next.Items) != 2 || !next.itemReadAt(7).Equal(open.ReadAt) {
		t.Fatalf("first incomplete list lost its earlier project observation: %+v", next)
	}
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, next, unbound)
	assertDeliveryRecoverySkip(t, e, id, change, head, "missing-binding", 3)
}

func TestDeliveryRecoveryOperatorControl(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	for _, tc := range []struct {
		name          string
		action        string
		stage         contract.DeliveryStage
		pending       bool
		held          bool
		failedRead    bool
		exactFailed   bool
		exactBusy     bool
		keyless       bool
		keylessList   bool
		partial       bool
		partialBusy   bool
		lostKeyBusy   bool
		publicBusy    bool
		externalBusy  bool
		unmanaged     bool
		newerBusy     bool
		replacedQueue bool
	}{
		{name: "fail idle open request", stage: contract.DeliveryStagePrOpen, action: "fail"},
		{name: "retry idle open request", stage: contract.DeliveryStagePrOpen, action: "retry"},
		{name: "open request with pending work", stage: contract.DeliveryStagePrOpen, pending: true},
		{name: "unreadable forge after active CI", stage: contract.DeliveryStagePrCi, failedRead: true},
		{name: "unreadable exact CI after idle list", stage: contract.DeliveryStagePrOpen, action: "fail", exactFailed: true},
		{name: "running exact CI after idle list", stage: contract.DeliveryStagePrOpen, exactBusy: true},
		{name: "running exact CI on newer head", stage: contract.DeliveryStagePrOpen, exactBusy: true, newerBusy: true},
		{name: "queued merge", stage: contract.DeliveryStageMqWait},
		{name: "fail after replaced queue head is idle", stage: contract.DeliveryStageMqCi, replacedQueue: true, action: "fail"},
		{name: "retry after replaced queue head is idle", stage: contract.DeliveryStageMqCi, replacedQueue: true, action: "retry"},
		{name: "keyless after idle list", stage: contract.DeliveryStagePrOpen, action: "fail", keyless: true},
		{name: "key restored but first read fails", stage: contract.DeliveryStagePrOpen, action: "fail", keylessList: true},
		{name: "branch-only partial list without retained proof", stage: contract.DeliveryStagePrOpen, action: "fail", partial: true},
		{name: "branch-only active workflow during partial poll", stage: contract.DeliveryStagePrOpen, partial: true, partialBusy: true},
		{name: "branch-only active workflow after key loss", stage: contract.DeliveryStagePrOpen, partial: true, partialBusy: true, lostKeyBusy: true},
		{name: "branch-only public workflow during partial poll", stage: contract.DeliveryStagePrOpen, partial: true, partialBusy: true, publicBusy: true},
		{name: "branch-only external check with no Actions workflow", stage: contract.DeliveryStagePrOpen, partial: true, partialBusy: true, externalBusy: true},
		{name: "branch-only open list without exact idle proof", stage: contract.DeliveryStagePrOpen, action: "fail", unmanaged: true},
		{name: "branch-only failed CI without exact idle proof", stage: contract.DeliveryStagePrFailed, action: "fail", unmanaged: true},
		{name: "retained failed queue without exact idle proof", stage: contract.DeliveryStageMqFailed, action: "fail"},
		{name: "installing result", stage: contract.DeliveryStageInstalling},
		{name: "held open request with unreadable forge", stage: contract.DeliveryStagePrOpen, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			state := "succeeded"
			if tc.pending {
				state = "running"
			}
			lifecycleTask(t, e, id, sid, run, state)
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting', wait_reason=$3 WHERE id=$1", id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			if tc.held {
				lifecycleSQL(t, e, "UPDATE task SET held_by=$2 WHERE id=$1", id, testOwnerEmail)
			}
			if tc.stage == contract.DeliveryStageInstalling {
				lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"liveCheck":"Verify the installed result"}'
					WHERE id=$1`, id)
			}
			pr := installedRecoveryTestPR(sid, time.Now())
			pr.Stage, pr.Delivered = string(tc.stage), tc.stage == contract.DeliveryStageInstalling
			pr.DeliveredAt, pr.InstalledOn = "", nil
			if !tc.partial && !tc.unmanaged && !tc.keylessList {
				lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
					VALUES($1,$2,$3,$4)`, id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered}), deliveryCheckKey(id, "", pr))
			}
			if tc.failedRead || tc.exactBusy || tc.keyless || tc.keylessList || tc.partial || tc.unmanaged || tc.replacedQueue || tc.action == "retry" {
				repo := &deliveryRepo{projects: []string{project}, checkedAt: time.Now()}
				state := deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: repo}}
				if tc.failedRead {
					repo.problem = "Invented forge outage"
				}
				if tc.exactBusy {
					activeHead := pr.HeadSHA
					if tc.newerBusy {
						activeHead = strings.Repeat("c", 40)
					}
					repo.recoveryList = &deliveryRecoveryOpenList{Exact: map[string]deliveryRecoveryHead{
						id + ":42": {TaskID: id, Branch: pr.Branch, Head: activeHead, Busy: true, Active: true, ReadAt: time.Now()},
					}}
				}
				if tc.action == "retry" {
					repo.recoveryList = &deliveryRecoveryOpenList{Exact: map[string]deliveryRecoveryHead{
						id + ":42": {TaskID: id, Head: pr.HeadSHA, Branch: pr.Branch, IdleAt: time.Now(), ReadAt: time.Now()},
					}}
				}
				if tc.replacedQueue {
					listedAt := time.Now().Add(-time.Minute)
					newHead := strings.Repeat("d", 40)
					repo.recoveryList = &deliveryRecoveryOpenList{
						Items:  []contract.DeliveryItem{{Repo: pr.Repo, Number: pr.Number, Branch: &pr.Branch, HeadSha: &pr.HeadSHA, Stage: tc.stage}},
						ReadAt: listedAt, ActiveHeads: map[int64]string{pr.Number: pr.HeadSHA},
						Exact: map[string]deliveryRecoveryHead{
							id + ":42": {TaskID: id, Branch: pr.Branch, Head: newHead, Open: true, IdleAt: time.Now(), ReadAt: time.Now()},
						},
					}
				}
				if tc.keyless {
					state = deliveryState{keyless: map[string]deliveryRecoveryOpenList{
						project + ":" + githubPublicRepo: {KeylessTasks: []string{id}},
					}}
				}
				if tc.keylessList {
					repo.problem = "Invented unreadable forge after key restoration"
					state.keyless = map[string]deliveryRecoveryOpenList{
						project + ":" + githubPublicRepo: {ReadAt: time.Now(), Items: []contract.DeliveryItem{{
							Number: pr.Number, Branch: &pr.Branch, HeadSha: &pr.HeadSHA, Stage: tc.stage, Repo: pr.Repo,
						}}},
					}
				}
				if tc.partial {
					repo.problem = "Invented CI read failure after open list"
					repo.recoveryList = &deliveryRecoveryOpenList{ReadAt: time.Now(), Items: []contract.DeliveryItem{{
						Number: pr.Number, Branch: &pr.Branch, HeadSha: &pr.HeadSHA, BaseBranch: ptr("main"), Stage: contract.DeliveryStagePrOpen, Repo: pr.Repo,
					}}}
					if tc.partialBusy {
						items := repo.recoveryList.Items
						ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: pr.Repo}
						unbound := func(context.Context, string, string, map[string]string) ([]byte, error) {
							t.Fatal("branch-only change has no managed binding to read")
							return nil, nil
						}
						runs := []ghRun{{Branch: pr.Branch, HeadSHA: pr.HeadSHA, Event: "workflow_dispatch", Status: "queued"}}
						var recoveryRead deliveryRecoveryRead = unbound
						if tc.publicBusy {
							recoveryRead = nil
						}
						activity, later := githubRecoveryActivity(runs), deliveryRecoveryActivity{}
						listedAt := time.Now()
						if tc.externalBusy {
							exactHead := strings.Repeat("b", 40)
							listedAt = repo.recoveryList.ReadAt
							activity = deliveryRecoveryActivity{observeBranch: func(ctx context.Context, _ string, tool string, _ map[string]string) ([]byte, error) {
								switch tool {
								case "pull_get":
									*ctx.Value(forgeReadAtKey{}).(*time.Time) = time.Now()
									observed := ghPull{Number: pr.Number, State: "open"}
									observed.Head.Ref, observed.Head.SHA, observed.Head.Repo.FullName, observed.Base.Ref = pr.Branch, exactHead, pr.Repo, "main"
									return jsonBytes(observed), nil
								case "delivery_check_runs":
									return jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": 1, "name": "external", "head_sha": exactHead, "status": "in_progress"}}}), nil
								case "commit_status":
									return jsonBytes(doc{"sha": exactHead, "total_count": 0, "statuses": []doc{}}), nil
								default:
									t.Fatalf("unexpected branch read %s", tool)
									return nil, nil
								}
							}}
							later.observeBranch = func(context.Context, string, string, map[string]string) ([]byte, error) {
								return nil, errors.New("invented failed partial read")
							}
						}
						first := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, activity, *repo.recoveryList, recoveryRead)
						second := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, later, first.withItems(items, listedAt, true, nil), unbound)
						if tc.externalBusy {
							second, _ = deliveryRecoveryWithoutOpenList(e.ctx, e.app, deliveryState{}, ref, []string{project}, second, unbound)
							change := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{Number: "42"}}.key()
							assertDeliveryRecoverySkip(t, e, id, change, strings.Repeat("b", 40), "missing-binding", 1)
						}
						if tc.externalBusy && !second.Exact[id+":42"].Active || !tc.externalBusy && second.ActiveHeads[pr.Number] != pr.HeadSHA {
							t.Fatal("a second partial poll erased known activity")
						}
						confirmedIdle := deliveryRecoveryActivity{confirmIdle: func(context.Context, contract.DeliveryItem, bool) deliveryActivityEnd {
							return deliveryActivityEnd{idleAt: time.Now()}
						}}
						complete := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, confirmedIdle, second, unbound)
						if len(complete.ActiveHeads) != 0 {
							t.Fatal("a complete idle poll retained superseded activity")
						}
						if tc.lostKeyBusy {
							state = deliveryState{keyless: deliveryKeylessRecoveryPass(e.ctx, e.app, deliveryState{repos: map[string]*deliveryRepo{
								githubPublicRepo: {projects: []string{project}, recoveryList: &second},
							}}, map[contract.RepoRef][]string{ref: {project}})}
						} else {
							repo.recoveryList = &second
						}
					}
				}
				if tc.unmanaged {
					repo.items = []contract.DeliveryItem{{
						Number: pr.Number, Branch: &pr.Branch, HeadSha: &pr.HeadSHA, Stage: tc.stage, Repo: pr.Repo,
					}}
					repo.ci.OpenListReadAt = time.Now()
				}
				deliveryMu.Lock()
				previous := deliveryLast
				deliveryLast = state
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
			}
			target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: pr.Repo},
				worker: db.DeliveryCIWorkersRow{TaskID: &id, SessionID: &sid, ExecutionID: run, Number: "42", ProjectID: &project, Head: pr.HeadSHA}}
			if tc.held || tc.exactFailed {
				unread := func(context.Context, string, string, map[string]string) ([]byte, error) {
					return nil, errors.New("invented forge refusal")
				}
				if err := deliveryCIWorkerPoll(e.ctx, e.app, target, deliveryRecoveryActivity{}, unread, nil); err != nil {
					t.Fatal(err)
				}
			}
			err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if tc.held || tc.exactFailed {
					return nil // The normal poll raised the Problem above.
				}
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if !tc.held && !tc.keylessList && !tc.lostKeyBusy {
					duty := recoveryControlReady(q, task, db.TaskAcceptanceExecutionRow{}, deliveryRecoveryCause, "fail", false, false)
					if duty == nil || !tc.pending && !errors.Is(duty, errRecoveryDeliveryPending) {
						t.Fatalf("duty fail = %v, want refusal", duty)
					}
				}
				if tc.failedRead {
					if err := recoveryControlReady(q, task, db.TaskAcceptanceExecutionRow{}, deliveryRecoveryCause, "fail", false, true); !errors.Is(err, errRecoveryDeliveryPending) {
						t.Fatalf("operator Fail during a forge outage with last-known active CI = %v, want delivery refusal", err)
					}
				}
				return deliveryRecoveryProblem(q, task, target, pr.HeadSHA, deliveryExhausted, "Invented stalled change")
			})
			if err != nil {
				t.Fatal(err)
			}
			wantText := "Invented stalled change"
			if tc.held {
				wantText = "The task is Held"
			} else if tc.exactFailed {
				wantText = "invented forge refusal"
			}
			problem := assertTaskRecoveryProblem(t, e, id, deliveryRecoveryCause, wantText)
			if tc.pending || tc.held || tc.exactBusy || tc.failedRead || tc.stage == contract.DeliveryStageMqWait || tc.stage == contract.DeliveryStageInstalling {
				var text, holder string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.text, q.addressed_to FROM problem p
					JOIN question q ON q.id=p.question_id AND q.state='open' WHERE p.id=$1`, problem).Scan(&text, &holder)
				if err != nil || holder != testOwnerEmail || !strings.Contains(text, "No operator recovery control is eligible") {
					t.Fatalf("owner decision = (%q, %q, %v)", text, holder, err)
				}
				if tc.held {
					var heldBy string
					if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT held_by FROM task WHERE id=$1", id).Scan(&heldBy); err != nil || heldBy != testOwnerEmail {
						t.Fatalf("owner decision changed the Hold: %q (%v)", heldBy, err)
					}
				}
				return
			}
			var view contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &view)
			if view.Recovery == nil {
				t.Fatal("authorized operator cannot read recovery controls")
			}
			if tc.partialBusy {
				for _, action := range view.Recovery.Actions {
					if (action.Action == "retry" || action.Action == "fail") && action.Status != "needs_evidence" {
						t.Fatalf("branch-only active workflow controls = %+v", view.Recovery.Actions)
					}
				}
				code, _ := e.callJSON(t, "POST", "/api/ops/problem_recover",
					doc{"id": problem, "action": "fail", "reason": "Fail while forge work is active"}, e.ownerHeaders())
				if code != 409 {
					t.Fatalf("fail during a branch-only active workflow = %d, want 409", code)
				}
				return
			}
			if tc.exactFailed || tc.exactBusy || tc.keyless || tc.keylessList || tc.partial || tc.unmanaged {
				for _, action := range view.Recovery.Actions {
					if action.Action == "retry" && action.Status != "needs_evidence" {
						t.Fatalf("retry with unreadable forge = %+v, want needs_evidence", action)
					}
				}
				code, _ := e.callJSON(t, "POST", "/api/ops/problem_recover",
					doc{"id": problem, "action": "retry", "reason": "Retry while the forge is unreadable"}, e.ownerHeaders())
				if code != 409 {
					t.Fatalf("retry with unreadable forge = %d, want 409", code)
				}
			}
			for _, action := range view.Recovery.Actions {
				if action.Action == tc.action && action.Status == "eligible" {
					var reply contract.ProblemRecoverReply
					e.opInto(t, "problem_recover", doc{"id": problem, "action": tc.action, "reason": "Recover the idle task"}, e.ownerHeaders(), &reply)
					if reply.Problem.State != "closed" || tc.action == "retry" && reply.ExecutionId == nil {
						t.Fatalf("%s did not resolve the Problem: %+v", tc.action, reply)
					}
					return
				}
			}
			t.Fatalf("authorized operator cannot %s the idle task: %+v", tc.action, view.Recovery.Actions)
		})
	}
}

func TestDeliveryRecoveryControlsUseActivityAfterStageSelection(t *testing.T) {
	head, branch := strings.Repeat("a", 40), "fleet/invented"
	listedAt := time.Now()
	item := contract.DeliveryItem{Number: 42, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStagePrCi}
	open := deliveryRecoveryOpenList{Items: []contract.DeliveryItem{item}, ReadAt: listedAt, ActiveHeads: map[int64]string{42: head}}
	repo := &deliveryRepo{recoveryList: &open}
	for _, stage := range []contract.DeliveryStage{contract.DeliveryStagePrOpen, contract.DeliveryStagePrFailed} {
		if got := recoveryForgeStage(repo, "invented", 42, branch, head, listedAt.Add(time.Second), listedAt, stage, false, false); got != contract.DeliveryStagePrCi {
			t.Fatalf("publishing stage %s overrode confirmed activity: %s", stage, got)
		}
	}
	next := open.withItems(nil, listedAt.Add(time.Second), false, nil)
	next = next.withActivity(t.Context(), deliveryRecoveryActivity{confirmIdle: func(context.Context, contract.DeliveryItem, bool) deliveryActivityEnd {
		return deliveryActivityEnd{idleAt: listedAt.Add(2 * time.Second)}
	}})
	repo.recoveryList = &next
	if len(next.Items) != 1 || next.Items[0].Stage != contract.DeliveryStagePrCi {
		t.Fatalf("the bounded poll changed the underlying sample: %+v", next.Items)
	}
	if got := recoveryForgeStage(repo, "invented", 42, branch, head, next.itemReadAt(42), listedAt, next.Items[0].Stage, false, false); got != contract.DeliveryStagePrOpen {
		t.Fatalf("exact newer idle observation left Fail blocked: %s", got)
	}
	next.Exact = map[string]deliveryRecoveryHead{"invented:42": {Head: head, Branch: branch, IdleAt: listedAt.Add(2 * time.Second)}}
	if got := recoveryForgeStage(repo, "invented", 42, branch, head, next.itemReadAt(42), listedAt, next.Items[0].Stage, true, true); got != contract.DeliveryStagePrOpen {
		t.Fatalf("exact newer idle observation left Retry blocked: %s", got)
	}
	e := openTestCoordinator(t, false)
	const project = "specq"
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting' WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	branch = "fleet/" + sid
	next.Items[0].Repo = githubPublicRepo
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {recoveryList: &next, projects: []string{project}}}}
	deliveryMu.Unlock()
	pubMu.Lock()
	previousRecords := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"fixture": {
		observedAt: listedAt.Add(3 * time.Second), PublishingRecord: contract.PublishingRecord{
			Repo: githubPublicRepo, Provider: contract.PublishingProviderGithub, Host: "github.com", Number: 42, Branch: &branch,
			HeadSha: &head, SourceExecutionId: &run, ProjectId: project, Stage: string(contract.DeliveryStagePrOpen), State: ptr("OPEN"),
		},
	}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = previousRecords
		pubMu.Unlock()
	})
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		scope := &recoveryDeliveryScope{project: project, taskID: id, repositories: map[string]bool{"github.com/" + githubPublicRepo: true}}
		got, err := selectTaskDeliveryStages(q, []string{id}, true, scope)
		if err == nil && got[id] != contract.DeliveryStagePrOpen {
			t.Fatalf("generic receipt made stale CI block Fail again: %q", got[id])
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryRecoveryPreservesClosureThroughOmissionsAndKeyLoss(t *testing.T) {
	e := openTestCoordinator(t, false)
	const repo = "invented/recovery"
	const host = "gitlab.invented.invalid"
	project := installedRecoveryTestProject(t, e, doc{"remote": "https://" + host + "/" + repo + ".git", "host": host, "forge": "gitlab"})
	ref := contract.RepoRef{Provider: "gitlab", Host: host, Slug: repo}
	key := mergePermissionTarget(ref, "").repositoryKey()
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting' WHERE id=$1", id, project)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	branch, head := "fleet/"+sid, strings.Repeat("a", 40)
	seen := time.Now().Add(-2 * time.Minute)
	closedAt := seen.Add(time.Second)
	request := contract.DeliveryItem{Number: 42, Repo: repo, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStageMqCi}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &run, Number: 42, State: "opened", Provider: ref.Provider,
			Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
			Result: jsonBytes(doc{"observedAt": seen.Format(time.RFC3339Nano)}),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	listed := deliveryRecoveryOpenList{ReadAt: seen}
	// The first complete open list omitted the managed change. Its exact read
	// confirms closure even though no activity item is left to confirm.
	closed := deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, deliveryRecoveryActivity{}, listed.withItems(nil, seen, true, nil),
		func(ctx context.Context, _ string, tool string, _ map[string]string) ([]byte, error) {
			if tool != "delivery_mr" {
				t.Fatalf("closed MR performed another forge read: %s", tool)
			}
			*ctx.Value(forgeReadAtKey{}).(*time.Time) = closedAt
			return jsonBytes(glMR{IID: 42, SHA: head, State: "closed", SourceProjectID: 1, TargetProjectID: 1,
				SourceBranch: branch, TargetBranch: "main"}), nil
		})
	if !closed.supersededByClosure(42, seen) {
		t.Fatal("managed exact read did not retain closure")
	}
	complete := closed.withItems([]contract.DeliveryItem{}, seen.Add(2*time.Second), true, nil)
	bounded := complete.withItems([]contract.DeliveryItem{}, seen.Add(3*time.Second), false, nil)
	proof := deliveryMergedPR{Repo: repo, Number: 42, URL: publishingGCURL(ref, 42), Branch: branch,
		HeadSHA: head, HeadObservedAt: seen, Stage: string(contract.DeliveryStageMqCi)}
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id, project_id, proof, verification_key, stage_since)
		VALUES ($1, $2, $3, $4, now())`, id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: proof}), deliveryCheckKey(id, "", proof))
	keyless := deliveryKeylessRecoveryPass(e.ctx, e.app, deliveryState{repos: map[string]*deliveryRepo{
		key: {projects: []string{project}, recoveryList: &bounded},
	}}, map[contract.RepoRef][]string{ref: {project}})
	assertDeliveryRecoverySkip(t, e, id, "gitlab:"+host+"/"+repo+"#42", head, "forge-closed", 2)
	if slices.Contains(keyless[project+":"+key].KeylessTasks, id) {
		t.Fatal("stale open publisher receipt became keyless work after confirmed closure")
	}
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	previousRecords := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"fixture": {
		observedAt: seen, PublishingRecord: contract.PublishingRecord{
			ProjectId: project, Repo: repo, Provider: contract.PublishingProviderGitlab, Host: host, Number: 42,
			Branch: &branch, HeadSha: &head, SourceExecutionId: &run, Stage: string(contract.DeliveryStageMqCi), State: ptr("opened"),
		},
	}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = previousRecords
		pubMu.Unlock()
	})
	t.Run("newer exact active read after complete omission", func(t *testing.T) {
		open := deliveryRecoveryOpenList{Exact: map[string]deliveryRecoveryHead{
			id + ":42": {TaskID: id, ProjectID: project, Branch: branch, Head: head, ReadAt: seen.Add(time.Second), Open: true, Active: true, Busy: true},
		}}
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, recoveryList: &open,
			ci: deliveryEvidence{OpenListReadAt: seen, OpenListComplete: true}}}}
		deliveryMu.Unlock()
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			pending, err := recoveryDeliveryActionPending(q, db.Task{ID: id, ProjectID: ptr(project)}, false)
			if !pending && err == nil {
				t.Fatal("a newer active exact read lost the Fail fence after complete omission")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct {
		name  string
		state deliveryState
		want  contract.DeliveryStage
	}{
		{name: "complete then bounded omission", state: deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, recoveryList: &bounded}}}},
		{name: "recovery key loss", state: deliveryState{keyless: keyless}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveryMu.Lock()
			deliveryLast = tc.state
			deliveryMu.Unlock()
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				scope := &recoveryDeliveryScope{project: project, taskID: id, repositories: map[string]bool{host + "/" + repo: true},
					retainedRepo: key, retainedNumber: 42, retainedBranch: branch, retainedHead: head, retainedStage: contract.DeliveryStageMqCi, retainedOpenSince: seen}
				got, err := selectTaskDeliveryStages(q, []string{id}, true, scope)
				if err == nil && got[id] != tc.want {
					t.Fatalf("confirmed closure left stale queue evidence: %q", got[id])
				}
				if err == nil {
					stage, stageErr := pendingRecoveryDeliveryStageFor(q, db.Task{ID: id, ProjectID: ptr(project)}, false)
					if stageErr != nil || stage != "" {
						t.Fatalf("a late proof write superseded confirmed closure: %q (%v)", stage, stageErr)
					}
					pending, checkErr := recoveryDeliveryActionPending(q, db.Task{ID: id, ProjectID: ptr(project)}, true)
					if checkErr == nil && pending {
						t.Fatal("closed request still blocks the Retry control")
					}
					return checkErr
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	request.Stage = contract.DeliveryStagePrOpen
	reopened := bounded.withItems([]contract.DeliveryItem{request}, seen.Add(4*time.Second), true, nil)
	if len(reopened.ClosedHeads) != 0 {
		t.Fatalf("newer open observation left a stale closure: %+v", reopened.ClosedHeads)
	}
}

func TestDeliveryRecoveryClearsOnlyItsObsoleteOwnerDecision(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run, predecessor := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2, state='waiting', wait_reason=$3 WHERE id=$1", id, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
	lifecycleSQL(t, e, "INSERT INTO task(id, title, state, project_id) VALUES($1,'Invented prerequisite','waiting',$2)", predecessor, project)
	lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id, depends_on_task_id, kind, project_id) VALUES($1,$2,'blocks',$3)", id, predecessor, project)
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delivery"}, worker: db.DeliveryCIWorkersRow{
		TaskID: &id, ProjectID: &project, SessionID: &sid, ExecutionID: run, Number: "42",
	}}
	pass := func(merged bool) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			o := deliveryRecoveryObservation{head: strings.Repeat("a", 40), draft: true, merged: merged, readAt: time.Now()}
			return admitDeliveryCIWorker(q, target, o, nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	lifecycleSQL(t, e, "UPDATE task SET held_by=$2 WHERE id=$1", id, testOwnerEmail)
	pass(false)
	problem := assertTaskRecoveryProblem(t, e, id, deliveryRecoveryCause, "No operator recovery control is eligible")
	var ownerDecision string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT question_id FROM problem WHERE id=$1", problem).Scan(&ownerDecision); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, "UPDATE task SET held_by=NULL WHERE id=$1", id)
	pass(false)
	var updatedText, retainedDecision string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text, question_id FROM problem WHERE id=$1", problem).Scan(&updatedText, &retainedDecision); err != nil ||
		!strings.Contains(updatedText, "unresolved dependency") || retainedDecision != ownerDecision {
		t.Fatalf("Problem did not refresh its blocker and keep the owner decision: %q, %s (%v)", updatedText, retainedDecision, err)
	}
	other := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,asked_by,addressed_to,data)
		VALUES($1,'operator_decision',$2,$3,'Invented independent decision','open',$4,$4,'{}')`, other, project, id, testOwnerEmail)
	lifecycleSQL(t, e, "UPDATE problem SET question_id=$2 WHERE id=$1", problem, other)
	pass(false)
	pass(false)
	assertDeliveryRecoverySkip(t, e, id, target.key(), strings.Repeat("a", 40), "independent-decision-pending", 1)
	lifecycleSQL(t, e, "UPDATE problem SET question_id=$2 WHERE id=$1", problem, ownerDecision)
	lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", predecessor)
	pass(false)
	pass(false)
	assertDeliveryRecoverySkip(t, e, id, target.key(), strings.Repeat("a", 40), "owner-decision-pending", 2)
	var generatedState, otherState string
	states := func() {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state::text FROM question WHERE id=$1), (SELECT state::text FROM question WHERE id=$2)`,
			ownerDecision, other).Scan(&generatedState, &otherState); err != nil {
			t.Fatal(err)
		}
	}
	states()
	if generatedState != "open" || otherState != "open" {
		t.Fatalf("decisions with an independent blocker = %s and %s", generatedState, otherState)
	}
	lifecycleSQL(t, e, "UPDATE question SET state='answered', answer='Resolved', answered_at=now() WHERE id=$1", other)
	pass(false)
	states()
	if generatedState != "withdrawn" || otherState != "answered" {
		t.Fatalf("decisions after prerequisite cleared = %s and %s", generatedState, otherState)
	}
	var view contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &view)
	if view.Recovery == nil || !slices.ContainsFunc(view.Recovery.Actions, func(action contract.ProblemRecoveryAction) bool {
		return action.Action == "fail" && action.Status == "eligible"
	}) {
		t.Fatalf("operator controls after owner decision withdrawal = %+v", view.Recovery)
	}
	lifecycleSQL(t, e, "UPDATE task SET state='waiting' WHERE id=$1", predecessor)
	pass(false)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT question_id FROM problem WHERE id=$1", problem).Scan(&ownerDecision); err != nil {
		t.Fatal(err)
	}
	firstChange := target
	target.worker.Number = "43"
	pass(false)
	assertDeliveryRecoverySkip(t, e, id, target.key(), strings.Repeat("a", 40), "another-change-problem", 3)
	pass(true)
	states()
	if generatedState != "open" {
		t.Fatalf("merge of the other change withdrew the owner decision: %s", generatedState)
	}
	target = firstChange
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		pr := deliveryMergedPR{Repo: target.ref.Slug, Number: 42, URL: publishingGCURL(target.ref, 42),
			HeadSHA: strings.Repeat("a", 40), Stage: "closed"}
		return retainTaskDelivery(q, task, pr)
	}); err != nil {
		t.Fatal(err)
	}
	states()
	if generatedState != "withdrawn" || otherState != "answered" {
		t.Fatalf("closure left the generated and independent decisions %s and %s", generatedState, otherState)
	}
	var problemState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE id=$1", problem).Scan(&problemState); err != nil || problemState != "closed" {
		t.Fatalf("Problem after merge = %q (%v)", problemState, err)
	}
}
