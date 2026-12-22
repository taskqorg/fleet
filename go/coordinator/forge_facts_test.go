package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// Requirement: docs/designs/fleet-delivery-pipeline.md: the delivery facts are those of the exact head and the required
// checks. Risk: a forge reply is read wrongly, so a failed required check never wakes the worker, or a queued or merged
// change is worked on again.
func TestForgeRepliesToFacts(t *testing.T) {
	head, old := strings.Repeat("a", 40), strings.Repeat("b", 40)
	type fact struct {
		work                   deliveryRecoveryCode // what a reviewed change needs next
		check                  string
		queued, merged, closed bool
		err                    string // part of the error of a reply that proves nothing
	}
	check := func(t *testing.T, o deliveryRecoveryObservation, err error, want fact) {
		t.Helper()
		if want.err != "" || err != nil {
			if err == nil || want.err == "" || !strings.Contains(err.Error(), want.err) {
				t.Fatalf("error %v, want %q", err, want.err)
			}
			return
		}
		got := fact{check: o.check, queued: o.queued, merged: o.merged, closed: o.closed}
		if !o.closed { // a merge or a close is decided before any work
			got.work = o.work(true).code
		}
		if got != want {
			t.Fatalf("facts %+v, want %+v", got, want)
		}
	}
	// The change is ready for an hour and every read has just ended, so CI that never appeared is overdue.
	now := time.Now().UTC()
	ready := pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true}
	readNow := func(ctx context.Context) {
		if at, ok := ctx.Value(forgeStartedAtKey{}).(*time.Time); ok {
			*at = now.Add(-time.Second)
		}
		if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
			*at = now
		}
	}
	unexpected := func(tool string) ([]byte, error) { return nil, errors.New("unexpected read " + tool) }

	t.Run("GitLab", func(t *testing.T) {
		target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "gitlab"}, worker: db.DeliveryCIWorkersRow{
			Number: "42", Branch: "fleet/topic", BaseBranch: "release", Head: head, ReadyAt: ready, ReadyObserved: true}}
		for _, c := range []struct {
			name, mergeState, pipeline, sha, target string
			want                                    fact
		}{
			{"failed required job", "ci_must_pass", "failed", head, "release", fact{work: deliveryCheckFailed, check: "unit"}},
			{"pipeline of an older head", "mergeable", "failed", old, "release", fact{work: deliveryMerge}},
			{"behind its target", "need_rebase", "failed", head, "release", fact{work: deliveryRebase}},
			{"running", "ci_still_running", "running", head, "release", fact{}},
			{"required pipeline that never appeared", "ci_must_pass", "", "", "release", fact{work: deliveryCheckFailed}},
			{"merge train beside a green head", "ci_still_running", "success", head, "release", fact{}},
			{"merge armed", "mergeable", "success", head, "release", fact{queued: true}},
			{"another target branch", "mergeable", "success", head, "main", fact{err: "no longer matches"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				o, err := observeGitLabRecovery(t.Context(), target, func(ctx context.Context, tool string, _ map[string]string) ([]byte, error) {
					readNow(ctx)
					switch tool {
					case "delivery_mr":
						mr := glMR{IID: 42, SHA: head, State: "opened", SourceProjectID: 1, TargetProjectID: 1,
							SourceBranch: "fleet/topic", TargetBranch: c.target, DetailedMergeStatus: c.mergeState, MergeWhenPipelineSucceeds: true}
						if c.pipeline != "" {
							mr.HeadPipeline = &glMRPipeline{ID: 3, SHA: c.sha, Status: c.pipeline}
						}
						return jsonBytes(mr), nil
					case "pipeline_jobs":
						return []byte(`[{"id":6,"name":"optional","status":"failed","allow_failure":true},{"id":7,"name":"unit","status":"failed"}]`), nil
					}
					return unexpected(tool)
				})
				check(t, o, err, c.want)
			})
		}
	})

	t.Run("GitHub", func(t *testing.T) {
		target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Slug: "o/r"},
			worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/topic", BaseBranch: "release", Head: head, ReadyAt: ready, ReadyObserved: true}}
		const lint = `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint","integration_id":19}]}}]`
		run := func(id int, name, sha, conclusion string, app int) doc {
			return doc{"id": id, "name": name, "head_sha": sha, "status": "completed", "conclusion": conclusion, "app": doc{"id": app}}
		}
		green := []doc{run(4, "lint", head, "success", 19)}
		entry := func(state, queue, sha string) []byte {
			e := any(nil)
			if queue != "" {
				e = doc{"state": queue}
			}
			return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{"number": 42, "state": state, "headRefOid": sha, "mergeQueueEntry": e}}}})
		}
		idle := entry("OPEN", "", head)
		for _, c := range []struct {
			name  string
			rules string // "": the read fails
			runs  []doc
			queue []byte // nil: the read fails
			group bool   // the delivery pass saw the change in a merge group run
			want  fact
		}{
			{"failed required check beside a green namesake of another app", lint, []doc{run(4, "lint", head, "failure", 19), run(5, "lint", head, "success", 12)}, idle, false,
				fact{work: deliveryCheckFailed, check: "lint"}},
			{"failed optional check and an older head's failure", lint, append(green, run(7, "optional", head, "failure", 19), run(9, "lint", old, "failure", 19)), idle, false,
				fact{work: deliveryMerge}},
			{"required check that never appeared", lint, []doc{}, idle, false, fact{work: deliveryCheckFailed}},
			{"no required checks", "[]", nil, idle, false, fact{work: deliveryMerge}},
			{"unreadable rules", "", green, idle, false, fact{err: "http-403"}},
			{"queued", lint, green, entry("OPEN", "AWAITING_CHECKS", head), false, fact{queued: true}},
			{"dropped from the queue", lint, green, entry("OPEN", "UNMERGEABLE", head), false, fact{work: deliveryMerge}},
			{"merged by the queue", lint, green, entry("MERGED", "", head), false, fact{merged: true, closed: true}},
			{"closed since the first read", lint, green, entry("CLOSED", "", head), false, fact{closed: true}},
			{"pushed since the first read", lint, green, entry("OPEN", "QUEUED", old), false, fact{err: "Next poll"}},
			{"unreadable queue", lint, green, nil, false, fact{work: deliveryMerge}},
			{"unreadable queue in a merge group run", lint, green, nil, true, fact{queued: true}},
			{"queue read refused in a merge group run", lint, green, []byte(`{"errors":[{"type":"RATE_LIMITED"}]}`), true, fact{queued: true}},
		} {
			t.Run(c.name, func(t *testing.T) {
				var group []int64
				if c.group {
					group = []int64{41, 42}
				}
				o, err := observeDeliveryRecovery(t.Context(), target, group, func(ctx context.Context, tool string, _ map[string]string) ([]byte, error) {
					readNow(ctx)
					switch tool {
					case "pull_get":
						pr := ghPull{Number: 42, State: "open", MergeState: "clean"}
						pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA, pr.Base.Ref = "o/r", "fleet/topic", head, "release"
						if c.rules == lint && len(c.runs) == 0 {
							pr.MergeState = "blocked"
						}
						return jsonBytes(pr), nil
					case "commit_status": // read only for a required check that no run answers
						if len(c.runs) > 0 {
							return unexpected(tool)
						}
						return jsonBytes(doc{"sha": head, "total_count": 0, "statuses": []doc{}}), nil
					case "delivery_required_checks":
						if c.rules == "" {
							return nil, errors.New("http-403")
						}
						return []byte(c.rules), nil
					case "delivery_required_branch":
						return []byte(`{"name":"release"}`), nil
					case "delivery_check_runs":
						return jsonBytes(doc{"total_count": len(c.runs), "check_runs": c.runs}), nil
					case "delivery_check_annotations":
						return []byte(`[]`), nil
					case "delivery_merge_queue_entry":
						if c.queue == nil {
							return nil, errNotGranted
						}
						return c.queue, nil
					}
					return unexpected(tool)
				})
				check(t, o, err, c.want)
			})
		}

		// A private repository on a plan without rulesets answers its rules read with a 403 that names the plan: no rule.
		plan := `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature.","status":"403"}`
		for text, want := range map[string]bool{plan: true, `{"message":"Resource not accessible by integration"}`: false, `{"message":"API rate limit exceeded"}`: false} {
			line := contract.CallLine{CallId: "c", Status: 403, Outcome: contract.CallOutcomeError, ErrorCode: ptr("http-403"), Output: json.RawMessage(text)}
			if got := githubRulesPlanUnavailable("github", "delivery_required_checks", line); got != want {
				t.Errorf("403 %s: no rules %v, want %v", text, got, want)
			}
		}
	})

	// A repository that declares its CI has no queue and no readable rules: the declared check of the exact head decides.
	t.Run("declared CI", func(t *testing.T) {
		target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/lead-assistant"},
			worker: db.DeliveryCIWorkersRow{ProjectID: ptr("lead-assistant"), BaseBranch: "main", Number: "3"}}
		for _, c := range []struct {
			name, sha, workflow, conclusion string
			want                            fact
		}{
			{"passed", head, "CI", "SUCCESS", fact{work: deliveryMerge}},
			{"failed beside a green namesake", head, "CI", "FAILURE", fact{work: deliveryCheckFailed, check: contract.LeadAssistantCIJob}},
			{"skipped", head, "CI", "SKIPPED", fact{err: "no passing conclusion"}},
			{"of an older head", old, "CI", "SUCCESS", fact{err: "did not return declared CI"}},
			{"only another workflow", head, "Other", "SUCCESS", fact{}},
		} {
			t.Run(c.name, func(t *testing.T) {
				run := func(workflow, conclusion string) doc {
					return doc{"name": contract.LeadAssistantCIJob, "status": "COMPLETED", "conclusion": conclusion,
						"checkSuite": doc{"app": doc{"slug": "github-actions"}, "workflowRun": doc{"workflow": doc{"id": workflow, "name": workflow}}}}
				}
				o, err := observeGitHubRecoveryChecks(t.Context(), target, func(_ context.Context, tool string, _ map[string]string) ([]byte, error) {
					if tool != "delivery_declared_ci" {
						return unexpected(tool)
					}
					commit := doc{"oid": c.sha, "statusCheckRollup": doc{"contexts": doc{"pageInfo": doc{"hasNextPage": false},
						"nodes": []doc{run(c.workflow, c.conclusion), run("Optional", "SUCCESS")}}}}
					return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{"number": 3, "baseRefName": "main", "headRefOid": head,
						"commits": doc{"nodes": []doc{{"commit": commit}}}}}}}), nil
				}, deliveryRecoveryObservation{head: head})
				check(t, o, err, c.want)
			})
		}
	})
}
