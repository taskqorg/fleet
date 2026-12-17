package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestP3980F3ExactConfirmation(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, e.ownerHeaders(), &ignored)
	mode := ""
	activeTask := ""
	var mutationErr chan error
	mutated := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var b, h string
		pubMu.Lock()
		for _, v := range pubRecords {
			if v.ProjectId == project && v.Number == 42 {
				b = deref(v.Branch)
				h = deref(v.HeadSha)
			}
		}
		pubMu.Unlock()
		if mode == "moved" {
			h = strings.Repeat("f", 40)
		}
		w.Header().Set("X-Fleet-Call-Id", "p3980")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/delivery_check_runs"):
			if (mode == "revoke" || mode == "proof_changed") && !mutated {
				mutated = true
				err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					if mode == "proof_changed" {
						_, err := q.tx.Exec(q.ctx(), `UPDATE task_delivery_result SET proof=jsonb_set(proof,'{fixtureVersion}','1'::jsonb) WHERE task_id=$1`, activeTask)
						return err
					}
					c, err := apiConnectionMaybe(q, "connection:github")
					if err != nil {
						return err
					}
					if c == nil {
						return fmt.Errorf("missing fixture connection")
					}
					c.Tools = slices.DeleteFunc(c.Tools, func(name string) bool { return name == "pull_get" })
					return apiConnectionPut(q, *c)
				})
				mutationErr <- err
			}
			if mode == "failed" {
				fmt.Fprintf(w, `{"total_count":2,"check_runs":[{"id":1,"name":"go","head_sha":"%s","status":"completed","conclusion":"failure"},{"id":2,"name":"app","head_sha":"%s","status":"in_progress"}]}`, h, h)
				return
			}
			fmt.Fprintf(w, `{"total_count":2,"check_runs":[{"id":1,"name":"go","head_sha":"%s","status":"in_progress"},{"id":2,"name":"app","head_sha":"%s","status":"in_progress"}]}`, h, h)
		case strings.HasSuffix(r.URL.Path, "/workflow_runs_sha"):
			fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		default:
			fmt.Fprintf(w, `{"number":42,"state":"open","head":{"sha":"%s","ref":"%s","repo":{"full_name":"taskqorg/fleet"}},"base":{"ref":"main","repo":{"full_name":"taskqorg/fleet"}}}`, h, b)
		}
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	for _, tc := range []struct {
		name, mode  string
		wantPending bool
	}{{"overlap-old-A-arrives-after-B", "ok", true}, {"provider-unavailable", "unavailable", false}, {"head-moved", "moved", false}, {"exact-head-CI-failed", "failed", false}, {"proof-changes-during-read", "proof_changed", false}, {"connection-revoked-during-read", "revoke", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mode = tc.mode
			id, sid, run := newID(), newID(), newID()
			activeTask = id
			mutated = false
			mutationErr = make(chan error, 1)
			lifecycleTask(t, e, id, sid, run, "succeeded")
			now := time.Now().UTC().Truncate(time.Microsecond)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof (project delivery observer)' WHERE id=$1`, id, project)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1`, run, project, now.Add(-time.Minute))
			old := installedRecoveryTestPR(sid, now.Add(-time.Hour))
			old.Delivered = false
			old.Stage = "pr_failed"
			old.MergedAt = ""
			old.MergeSHA = ""
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				return retainTaskDelivery(q, task, old)
			}); err != nil {
				t.Fatal(err)
			}
			branch, oldHead, newHead := old.Branch, old.HeadSHA, strings.Repeat("c", 40)
			deliveryMu.Lock()
			savedDelivery := deliveryLast
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{githubPublicRepo: {projects: []string{project}, ci: deliveryEvidence{OpenListReadAt: now.Add(-5 * time.Second), ReadAt: now.Add(-5 * time.Second)}, items: []contract.DeliveryItem{{Repo: githubPublicRepo, Number: 42, Branch: &branch, HeadSha: &oldHead, Stage: contract.DeliveryStagePrFailed}}}}}
			deliveryMu.Unlock()
			pubMu.Lock()
			savedPub := pubRecords
			pubRecords = map[string]cachedPublishingRecord{"overlap": {PublishingRecord: contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProviderGithub, Repo: githubPublicRepo, Host: "github.com", Number: 42, Branch: &branch, BaseBranch: ptr("main"), HeadSha: &newHead, State: ptr("OPEN"), Stage: string(contract.DeliveryStageMqWait), SourceExecutionId: &run}, observedAt: now.Add(-30 * time.Second)}}
			pubMu.Unlock()
			defer func() {
				deliveryMu.Lock()
				deliveryLast = savedDelivery
				deliveryMu.Unlock()
				pubMu.Lock()
				pubRecords = savedPub
				pubMu.Unlock()
			}()
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeTask(q, id) }); err != nil {
				t.Fatal(err)
			}
			runLifecycleWake(t, e, "task:"+id, now.Add(time.Second))
			if tc.mode == "proof_changed" || tc.mode == "revoke" {
				select {
				case err := <-mutationErr:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("mutation during provider call did not occur")
				}
			}
			var wait *string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wait_reason FROM task_wake WHERE id=$1`, "task:"+id).Scan(&wait); err != nil {
				t.Fatal(err)
			}
			if tc.wantPending && deref(wait) != "delivery in progress" {
				t.Fatalf("fresh B not confirmed; wait=%q", deref(wait))
			}
			if !tc.wantPending {
				var reason string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(id, "delivery")).Scan(&reason); err != nil || !(strings.Contains(reason, "could not be confirmed") || tc.mode == "revoke" && strings.Contains(reason, "status is unknown")) {
					t.Fatalf("not fail-closed: reason=%q err=%v", reason, err)
				}
			}
		})
	}
}

func TestP3980F3GitLabExactConfirmation(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "gitlab", "provider": "gitlab"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "gitlab", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "gitlab", "value": "invented-token"}, e.ownerHeaders(), &ignored)
	head, branch := strings.Repeat("c", 40), "fleet/fixture"
	mode := "ok"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fleet-Call-Id", "gitlab-f3")
		w.Header().Set("Content-Type", "application/json")
		actual := head
		if mode == "moved" {
			actual = strings.Repeat("d", 40)
		}
		source := int64(10)
		if mode == "fork" {
			source = 11
		}
		host, pipelineHead, pipelineID := "gitlab.example", actual, 1
		switch mode {
		case "mirrored forge":
			host = "mirror.example"
		case "old pipeline":
			pipelineHead = strings.Repeat("a", 40)
		case "invalid pipeline":
			pipelineID = 0
		case "missing pipeline":
			fmt.Fprintf(w, `{"iid":42,"web_url":"https://%s/group/repo/-/merge_requests/42","state":"opened","sha":"%s","source_branch":"%s","target_branch":"main","source_project_id":%d,"target_project_id":10,"detailed_merge_status":"ci_still_running"}`, host, actual, branch, source)
			return
		}
		fmt.Fprintf(w, `{"iid":42,"web_url":"https://%s/group/repo/-/merge_requests/42","state":"opened","sha":"%s","source_branch":"%s","target_branch":"main","source_project_id":%d,"target_project_id":10,"detailed_merge_status":"ci_still_running","head_pipeline":{"id":%d,"sha":"%s","status":"running"}}`, host, actual, branch, source, pipelineID, pipelineHead)
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	b := recoveryHeadBinding{Project: project, Task: "fixture", Provider: "gitlab", Host: "gitlab.example", Repo: "group/repo", Number: 42, Branch: branch, Base: "main", Head: head, Connection: "gitlab"}
	for _, tc := range []struct {
		name string
		want bool
	}{{"ok", true}, {"moved", false}, {"fork", false}, {"mirrored forge", false}, {"missing pipeline", false}, {"old pipeline", false}, {"invalid pipeline", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mode = tc.name
			out := confirmRecoveryHead(e.ctx, e.app, b)
			if out.Matches != tc.want {
				t.Fatalf("matches=%v want=%v tools=%v", out.Matches, tc.want, out.UsedTools)
			}
		})
	}
}

func TestP3980F6PollSuccessorTarget(t *testing.T) {
	e := openTestCoordinator(t, false)
	const repo = "taskqorg/recovery-fixture"
	const target = "release/next"
	forges := []struct {
		provider, host, requestPath, connection string
	}{
		{"github", "github.com", "/pull/42", "github"},
		{"gitlab", "gitlab.example.com", "/-/merge_requests/42", "fixture-gitlab"},
	}
	project := installedRecoveryTestProject(t, e,
		doc{"remote": "https://github.com/" + repo + ".git"},
		doc{"remote": "https://gitlab.example.com/" + repo + ".git", "forge": "gitlab", "connection": "fixture-gitlab"})
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	for _, forge := range forges {
		var ignored doc
		e.opInto(t, "connections_create", doc{"name": forge.connection, "provider": forge.provider}, e.ownerHeaders(), &ignored)
		e.opInto(t, "connections_set_access", doc{"connection": forge.connection, "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
		e.opInto(t, "connections_key_add", doc{"connection": forge.connection, "value": "invented-token-" + forge.provider}, e.ownerHeaders(), &ignored)
	}
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2 WHERE id=$1`, id, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sid, project)
	now := time.Now().UTC()
	head := strings.Repeat("c", 40)

	for _, forge := range forges {
		t.Run(forge.provider, func(t *testing.T) {
			old := installedRecoveryTestPR(sid, now.Add(-time.Hour))
			old.Repo = repo
			old.URL = "https://" + forge.host + "/" + repo + forge.requestPath
			old.Delivered, old.MergedAt, old.MergeSHA, old.Stage = false, "", "", "pr_failed"
			proof := db.TaskDeliveryResult{TaskID: id, ProjectID: &project, StageSince: now.Add(-time.Minute)}
			repoKey := deliveryBlocker{Provider: forge.provider, Host: forge.host, Repo: repo}.repositoryKey()
			if forge.provider == "gitlab" {
				t.Run("missing required mrs_merged grant", func(t *testing.T) {
					t.Setenv("FLEET_GATEWAY_URL", "http://127.0.0.1:1")
					swapDelivery(t, map[string]*deliveryRepo{repoKey: {projects: []string{project}, ci: deliveryEvidence{OpenListReadAt: now, ReadAt: now}, items: []contract.DeliveryItem{{Repo: repo, Number: old.Number, Branch: &old.Branch, BaseBranch: ptr(target), HeadSha: &head, Stage: contract.DeliveryStagePrCi}}}}, nil)
					err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
						c, err := apiConnectionMaybe(q, "connection:"+forge.connection)
						if err != nil {
							return err
						}
						if c == nil {
							return fmt.Errorf("missing GitLab connection")
						}
						c.Tools = slices.DeleteFunc(c.Tools, func(name string) bool { return name == "mrs_merged" })
						return apiConnectionPut(q, *c)
					})
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
							c, err := apiConnectionMaybe(q, "connection:"+forge.connection)
							if err != nil {
								return err
							}
							c.Tools = append(c.Tools, "mrs_merged")
							return apiConnectionPut(q, *c)
						}); err != nil {
							t.Error(err)
						}
					}()
					err = e.appStore.Read(e.ctx, nil, func(q *Request) error {
						task, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						binding, found, err := recoveryPendingCandidate(q, task, proof, old, now)
						if err != nil {
							return err
						}
						if !found || binding != (recoveryHeadBinding{}) {
							return fmt.Errorf("missing grant unexpectedly admitted: found=%v binding=%+v", found, binding)
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				})
			}
			for _, tc := range []struct {
				name, pollTarget, readTarget string
				bound, matches               bool
			}{
				{"matching target", target, target, true, true},
				{"missing poll target", "", target, false, false},
				{"changed target", target, "release/other", true, false},
				{"missing read target", target, "", true, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("X-Fleet-Call-Id", "p3980-f6")
						w.Header().Set("Content-Type", "application/json")
						switch {
						case strings.HasSuffix(r.URL.Path, "/delivery_mr"):
							fmt.Fprintf(w, `{"iid":42,"web_url":%q,"state":"opened","sha":%q,"source_branch":%q,"target_branch":%q,"source_project_id":10,"target_project_id":10,"detailed_merge_status":"ci_still_running","head_pipeline":{"id":1,"sha":%q,"status":"running"}}`, old.URL, head, old.Branch, tc.readTarget, head)
						case strings.HasSuffix(r.URL.Path, "/pull_get"):
							fmt.Fprintf(w, `{"number":42,"state":"open","head":{"sha":%q,"ref":%q,"repo":{"full_name":%q}},"base":{"ref":%q,"repo":{"full_name":%q}}}`, head, old.Branch, repo, tc.readTarget, repo)
						case strings.HasSuffix(r.URL.Path, "/delivery_required_checks"):
							fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"go"}]}}]`)
						case strings.HasSuffix(r.URL.Path, "/delivery_required_branch"):
							fmt.Fprintf(w, `{"name":%q}`, target)
						case strings.HasSuffix(r.URL.Path, "/delivery_check_runs"):
							fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":1,"name":"go","head_sha":%q,"status":"in_progress"}]}`, head)
						default:
							http.NotFound(w, r)
						}
					}))
					defer server.Close()
					t.Setenv("FLEET_GATEWAY_URL", server.URL)
					swapDelivery(t, map[string]*deliveryRepo{repoKey: {
						projects: []string{project},
						ci:       deliveryEvidence{OpenListReadAt: now, ReadAt: now},
						items: []contract.DeliveryItem{{
							Repo: repo, Number: old.Number, Branch: &old.Branch, BaseBranch: optStr(tc.pollTarget),
							HeadSha: &head, Stage: contract.DeliveryStagePrCi,
						}},
					}}, nil)

					var binding recoveryHeadBinding
					var found bool
					err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
						task, err := taskLoad(q, id)
						if err != nil {
							return err
						}
						binding, found, err = recoveryPendingCandidate(q, task, proof, old, now)
						return err
					})
					if err != nil || !found {
						t.Fatalf("poll successor found=%t, err=%v", found, err)
					}
					if !tc.bound {
						if binding != (recoveryHeadBinding{}) {
							t.Fatalf("missing poll target yielded a confirmation binding: %+v", binding)
						}
						return
					}
					if binding.Base != target || binding.Head != head || binding.Host != forge.host || binding.Provider != forge.provider || binding.Connection != forge.connection {
						t.Fatalf("confirmation binding lost the poll target or change identity: %+v", binding)
					}
					if result := confirmRecoveryHead(e.ctx, e.app, binding); result.Matches != tc.matches {
						t.Fatalf("confirmation matched=%t, want %t; reads=%v", result.Matches, tc.matches, result.UsedTools)
					}
				})
			}
		})
	}
}
