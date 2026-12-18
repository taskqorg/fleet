package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestGitHubCIChangedPublicationDoesNotSpendAttempt(t *testing.T) {
	testGitHubVerifiedFailureSharedAdmission(t, true)
}

func TestGitHubVerifiedFailureSharedAdmission(t *testing.T) {
	testGitHubVerifiedFailureSharedAdmission(t, false)
}

func githubCIAdmissionFixture(t *testing.T) (*testCoordEnv, string, contract.RepoRef) {
	t.Helper()
	e := openTestCoordinator(t, false)
	project := "invented-github-shared-proof"
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/repo"}
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "repos": []doc{{"remote": "https://github.com/" + ref.Slug + ".git", "forge": "github"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented test fixture."}},
	}}, e.ownerHeaders(), &doc{})
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_URL", "http://127.0.0.1:1")
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-test-token"}, e.ownerHeaders(), &ignored)
	return e, project, ref
}

func testGitHubVerifiedFailureSharedAdmission(t *testing.T, changesOnly bool) {
	e, project, ref := githubCIAdmissionFixture(t)
	for _, tc := range []struct {
		name                                                  string
		managedFirst, denied, refused, revoke, refusedManaged bool
		change                                                string
		revokedChange                                         bool
		markReady                                             bool
		restore                                               bool
	}{
		{name: "lifecycle sees new head before checks", change: "new head"},
		{name: "managed sees new head after broad failure", change: "new head", managedFirst: true},
		{name: "lifecycle sees closure in second pull read", change: "closed"},
		{name: "managed sees base move in second pull read", change: "base", managedFirst: true},
		{name: "managed sees base commit change in second pull read", change: "base SHA", managedFirst: true},
		{name: "managed sees base commit change before first dedicated pull read", change: "base SHA before probe", managedFirst: true},
		{name: "managed sees draft before first dedicated pull read", change: "draft before probe", managedFirst: true, restore: true},
		{name: "lifecycle sees draft in second pull read", change: "draft during probe", restore: true},
		{name: "authorized newer read clears the old publication fence", change: "closed", restore: true},
		{name: "managed sees another PR in second pull read", change: "other PR", managedFirst: true},
		{name: "lifecycle retains the change while its receipt turns ready", change: "new head", markReady: true},
		{name: "lifecycle sees new head and loses grant", change: "new head", revokedChange: true},
		{name: "lifecycle then managed, same-run rerun"},
		{name: "managed then lifecycle, same-run rerun", managedFirst: true},
		{name: "provider refusal leaves fallback", denied: true},
		{name: "refused lifecycle admission can recover", refused: true},
		{name: "refused managed admission can recover", refusedManaged: true},
		{name: "grant revoked during read drops proof", revoke: true},
	} {
		if (tc.change != "") != changesOnly {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
			_, pr, _ := githubCIProbeFixture()
			branch := "fleet/" + sid
			pr.Head.Ref = branch
			change := "https://github.com/" + ref.Slug + "/pull/42"
			receipt := contract.PublishingHostRecord{ProjectId: &project, SourceExecutionId: &run, Number: 42, State: "OPEN", Provider: "github",
				Host: ref.Host, Repo: ref.Slug, HeadSha: pr.Head.SHA, Branch: branch, BaseBranch: ptr("main"), Url: change, IsDraft: true}
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, receipt, auditExtra{ProjectID: &project})
			}); err != nil {
				t.Fatal(err)
			}
			failed := deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: change, Branch: branch, HeadSHA: pr.Head.SHA, Stage: string(contract.DeliveryStagePrFailed)}
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: failed}), deliveryCheckKey(id, "", failed))
			var checkID atomic.Int64
			checkID.Store(70)
			var exactReads, exactPulls atomic.Int32
			var revoked, omitProofLink, allowCurrent, omitDraft atomic.Bool
			newHead := strings.Repeat("d", 40)
			read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
				if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
					*at = time.Now()
				}
				check := checkID.Load()
				job := check - 65
				jobURL := "https://github.com/" + ref.Slug + "/actions/runs/12/job/" + strconv.FormatInt(job, 10)
				switch tool {
				case "pull_get":
					return jsonBytes(doc{"id": pr.ID, "number": pr.Number, "state": "open", "head": pr.Head, "base": pr.Base,
						"draft": false, "mergeable": true, "mergeable_state": "clean"}), nil
				case "delivery_required_checks":
					return jsonBytes([]doc{{"type": "required_status_checks", "parameters": doc{"required_status_checks": []doc{{"context": "go", "integration_id": 5}}}}}), nil
				case "delivery_required_branch":
					return jsonBytes(doc{"name": "main"}), nil
				case "delivery_check_runs":
					var links []githubCIPR
					if !omitProofLink.Load() {
						links = []githubCIPR{pr}
					}
					return jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": check, "name": "go", "head_sha": pr.Head.SHA, "status": "completed", "conclusion": "failure",
						"details_url": jobURL, "html_url": jobURL, "app": doc{"id": 5, "slug": "github-actions"}, "pull_requests": links}}}), nil
				case "delivery_check_annotations":
					return []byte("[]"), nil
				case "run_jobs":
					return jsonBytes(doc{"total_count": 1, "jobs": []doc{{"id": job, "run_id": 12, "head_sha": pr.Head.SHA,
						"status": "completed", "conclusion": "failure", "check_run_url": "https://api.github.com/repos/" + ref.Slug + "/check-runs/" + strconv.FormatInt(check, 10)}}}), nil
				case "delivery_job_excerpt":
					return jsonBytes(doc{}), nil // coverage for proof identity does not require a log excerpt
				default:
					t.Errorf("unexpected provider tool %s with %v", tool, args)
					return nil, fail(400, "unexpected mock tool")
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tool := path.Base(r.URL.Path)
				w.Header().Set("X-Fleet-Call-Id", newID())
				w.Header().Set("Content-Type", "application/json")
				if tool == "pull_get" && tc.change != "" && !allowCurrent.Load() {
					pull := exactPulls.Add(1)
					changed := pr
					switch {
					case tc.change == "new head":
						changed.Head.SHA = newHead
					case tc.change == "closed" && pull >= 2:
						changed.State = "closed"
					case tc.change == "base" && pull >= 2:
						changed.Base.Ref = "release"
					case tc.change == "base SHA before probe" || tc.change == "base SHA" && pull >= 2:
						changed.Base.SHA = strings.Repeat("e", 40)
					case tc.change == "draft before probe" || tc.change == "draft during probe" && pull >= 2:
						changed.Draft = ptr(true)
					case tc.change == "other PR" && pull >= 2:
						changed.ID, changed.Number = 102, 43
					}
					if tc.markReady && pull == 1 {
						ready := receipt
						ready.IsDraft = false
						if err := e.appStore.Write(r.Context(), nil, []string{GLOBAL}, func(q *Request) error {
							return audit(q, "publishing:"+ref.Slug, "mark_ready", nil, ready, auditExtra{ProjectID: &project})
						}); err != nil {
							t.Errorf("mark fixture ready during provider read: %v", err)
							w.WriteHeader(500)
							return
						}
					}
					if tc.revokedChange && revoked.CompareAndSwap(false, true) {
						e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"other-project"}}}, e.ownerHeaders(), &doc{})
					}
					body := jsonBytes(changed)
					if omitDraft.Load() {
						var fields doc
						if err := json.Unmarshal(body, &fields); err != nil {
							t.Error(err)
						}
						delete(fields, "draft")
						body = jsonBytes(fields)
					}
					_, _ = w.Write(body)
					return
				}
				if tool == "delivery_check_runs" {
					exactReads.Add(1)
					if tc.denied {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if tc.revoke && revoked.CompareAndSwap(false, true) {
						// This owner mutation would block if the proof read were made under the wake locks.
						e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"other-project"}}}, e.ownerHeaders(), &doc{})
					}
				}
				var args map[string]string
				if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
					t.Errorf("mock gateway arguments: %v", err)
					w.WriteHeader(400)
					return
				}
				body, err := read(r.Context(), tool, args)
				if err != nil {
					w.WriteHeader(400)
					return
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()
			t.Setenv("FLEET_GATEWAY_URL", server.URL)
			worker := db.DeliveryCIWorkersRow{Number: "42", Branch: branch, Head: pr.Head.SHA, BaseBranch: "main", TaskID: &id, SessionID: &sid, ProjectID: &project, ExecutionID: run}
			poll := func() {
				t.Helper()
				if err := deliveryCIWorkerPoll(e.ctx, e.app, deliveryRecoveryTarget{ref: ref, worker: worker, sole: true}, nil,
					func(ctx context.Context, _ string, tool string, args map[string]string) ([]byte, error) {
						return read(ctx, tool, args)
					}); err != nil {
					t.Fatal(err)
				}
			}
			wake := func() {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
					t.Fatal(err)
				}
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			}
			check := func(wantRuns, wantProofs int) {
				t.Helper()
				var runs, proofs int
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM execution WHERE task_id=$1 AND id<>$2 AND kind='agent_run'),
					(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND coalesce(value->>'githubCI','')<>'')`, id, run).Scan(&runs, &proofs)
				if err != nil || runs != wantRuns || proofs != wantProofs {
					var diagnostics, problems string
					_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT
						coalesce((SELECT string_agg(field||'='||value::text, ', ' ORDER BY seq) FROM audit_log WHERE target='task:'||$1 AND field LIKE '%recovery%'),''),
						coalesce((SELECT string_agg(text, ', ') FROM problem WHERE data->>'taskId'=$1),'')`, id).Scan(&diagnostics, &problems)
					t.Fatalf("runs=%d/%d proofs=%d/%d exact provider reads=%d err=%v diagnostics=%s problems=%s", runs, wantRuns, proofs, wantProofs, exactReads.Load(), err, diagnostics, problems)
				}
				if wantProofs > 0 {
					var input string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->'dispatch'->>'input','')
						FROM execution WHERE task_id=$1 AND id<>$2 AND kind='agent_run' ORDER BY seq DESC LIMIT 1`, id, run).Scan(&input); err != nil {
						t.Fatal(err)
					}
					wantJob := "/actions/runs/12/job/" + strconv.FormatInt(checkID.Load()-65, 10)
					if !strings.Contains(input, wantJob) {
						t.Fatalf("continuation input did not identify the verified job %q: %q", wantJob, input)
					}
				}
			}
			finish := func() {
				lifecycleSQL(t, e, `UPDATE execution SET observation='confirmed',state='succeeded',ended_at=now() WHERE task_id=$1 AND id<>$2`, id, run)
				lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE task_id=$1 AND execution_id IS NOT NULL`, id)
				lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, id, awaitingDeliveryProof)
			}
			if tc.change != "" {
				first, second := wake, poll
				if tc.managedFirst {
					first, second = poll, wake
				}
				first()
				check(0, 0)
				var fenced bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM audit_log
					WHERE target='task:'||$1 AND field='github-ci-publication' AND value->>'changed'='true')`, id).Scan(&fenced); err != nil || !fenced {
					t.Fatalf("confirmed change was not retained: fenced=%v err=%v", fenced, err)
				}
				second()
				check(0, 0)
				var attempts int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT turns FROM task_recovery WHERE task_id=$1),0)`, id).Scan(&attempts); err != nil || attempts != 0 {
					t.Fatalf("stale-head recovery spent %d turns: %v", attempts, err)
				}
				if strings.HasPrefix(tc.change, "draft") {
					omitDraft.Store(true)
					poll()
					check(0, 0)
				}
				if tc.revokedChange {
					return
				}
				// The new head owns its own admission after both current observations and
				// publication catch up. A stale negative for H1 is no bar to H2.
				allowCurrent.Store(true)
				if tc.restore {
					// An exact, authorized newer read of the restored publication
					// may clear the fence for the unchanged head.
					poll()
					check(1, 1)
					return
				}
				pr.Head.SHA, worker.Head, receipt.HeadSha, failed.HeadSHA = newHead, newHead, newHead, newHead
				lifecycleSQL(t, e, `UPDATE task_delivery_result SET proof=$2,verification_key=$3 WHERE task_id=$1`, id,
					jsonBytes(deliverySnapPR{deliveryMergedPR: failed}), deliveryCheckKey(id, "", failed))
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return audit(q, "publishing:"+ref.Slug, "republish_draft", nil, receipt, auditExtra{ProjectID: &project})
				}); err != nil {
					t.Fatal(err)
				}
				poll()
				check(1, 1)
				return
			}
			if tc.denied || tc.revoke {
				wake()
				check(1, 0)
				if exactReads.Load() == 0 {
					t.Fatal("the refusal fixture did not exercise the exact check read")
				}
				return
			}
			if tc.refused || tc.refusedManaged {
				lifecycleSQL(t, e, `UPDATE session SET archived_at=now() WHERE id=$1`, sid)
				first, retry := wake, poll
				if tc.refusedManaged {
					first, retry = poll, wake
				}
				first()
				check(0, 0)
				lifecycleSQL(t, e, `UPDATE session SET archived_at=NULL WHERE id=$1`, sid)
				retry()
				check(1, 1)
				return
			}
			if tc.managedFirst {
				poll()
				check(1, 1)
				finish()
				wake()
			} else {
				wake()
				check(1, 1)
				finish()
				poll()
			}
			check(1, 1)
			// Another check in the same GitHub run belongs to a rerun, and may start work.
			checkID.Store(71)
			poll()
			check(2, 2)
			finish()
			wake()
			check(2, 2)
			// A degraded later managed read can still find its own historical run-level admission.
			omitProofLink.Store(true)
			poll()
			check(2, 2)
		})
	}
}

func TestGitHubCIPublicationMergesSameMillisecondDisproofs(t *testing.T) {
	e, project, ref := githubCIAdmissionFixture(t)
	_, pr, _ := githubCIProbeFixture()
	at := time.Now().UTC().Add(-time.Second).Truncate(time.Millisecond)
	baseMove := githubCIPublication{state: githubCIChanged, observedAt: at, pullID: pr.ID, priorBaseSHA: pr.Base.SHA}
	markDraft := githubCIPublication{state: githubCIChanged, observedAt: at, pullID: pr.ID, requireReady: true}
	for _, tc := range []struct {
		name          string
		first, second githubCIPublication
	}{
		{"base then draft", baseMove, markDraft},
		{"draft then base", markDraft, baseMove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := recoveryHeadBinding{Project: project, Task: newID(), Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
				Number: pr.Number, Branch: pr.Head.Ref, Base: pr.Base.Ref, Head: pr.Head.SHA}
			var readBinding recoveryHeadBinding
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				var granted bool
				var err error
				readBinding, granted, err = githubCIFailureReadBinding(q, binding)
				if err == nil && !granted {
					t.Error("fixture has no GitHub read grant")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check := func(label string, publication githubCIPublication, wantBlocked bool) {
				t.Helper()
				var blocked bool
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					var err error
					blocked, err = githubCIPublicationBlocked(q, binding, githubCIFailureRead{
						binding: readBinding, started: at, tools: []string{"pull_get"},
						githubCIProbeResult: githubCIProbeResult{publication: publication},
					})
					return err
				}); err != nil || blocked != wantBlocked {
					t.Fatalf("%s: blocked=%v, want %v, error=%v", label, blocked, wantBlocked, err)
				}
			}
			check("first disproof", tc.first, true)
			check("second disproof in same millisecond", tc.second, true)
			check("replay first disproof", tc.first, true)
			check("replay second disproof", tc.second, true)

			current := githubCIPublication{state: githubCICurrent, observedAt: at, pullID: pr.ID, baseSHA: pr.Base.SHA, draft: ptr(false)}
			check("same-millisecond ready does not clear", current, true)
			current.observedAt = at.Add(time.Millisecond)
			current.draft = ptr(true)
			if tc.first.requireReady {
				current.draft = ptr(false)
				current.baseSHA = strings.Repeat("e", 40)
			}
			check("one requirement remains unsatisfied", current, true)
			var rows int
			var mergedRows int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), count(*) FILTER (WHERE value->>'priorBaseSha'=$2 AND value->>'requireReady'='true')
				FROM audit_log WHERE target=$1 AND field='github-ci-publication'`,
				"task:"+binding.Task, pr.Base.SHA).Scan(&rows, &mergedRows); err != nil || rows != 2 || mergedRows != 1 {
				t.Fatalf("expected one initial record and one merged record: rows=%d merged=%d error=%v", rows, mergedRows, err)
			}
			current.observedAt = at.Add(2 * time.Millisecond)
			current.baseSHA, current.draft = pr.Base.SHA, ptr(false)
			check("newer authorized ready at original base", current, false)
		})
	}
}
