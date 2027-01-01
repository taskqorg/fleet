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

	// The timeline of taskqorg/fleet#2594 on 2026-12-23 as GitHub answered it, with the times of Fleet's own receipts. A
	// person stopped the change and Fleet undid that a minute later.
	t.Run("who stopped it", func(t *testing.T) {
		stops2594 := `{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[
			{"__typename":"ReadyForReviewEvent","id":"RFRE_lADOVnSip88AAAABrZaaCc8AAAAJZuhF4A","createdAt":"2026-12-23T05:53:44Z","actor":{"login":"taskqorg-fleet-publisher"}},
			{"__typename":"AutoMergeEnabledEvent","id":"AMEE_lADOVnSip88AAAABrZaaCc8AAAAJZuh2cA","createdAt":"2026-12-23T05:53:52Z","actor":{"login":"taskqorg-fleet-publisher"}},
			{"__typename":"AddedToMergeQueueEvent","id":"ATMQE_lADOVnSip88AAAABrZaaCc8AAAAJZupOwg","createdAt":"2026-12-23T05:55:10Z","actor":{"login":"taskqorg-fleet-publisher"}},
			{"__typename":"RemovedFromMergeQueueEvent","id":"RFMQE_lADOVnSip88AAAABrZaaCc8AAAAJZusQww","createdAt":"2026-12-23T05:55:43Z","reason":"manual","actor":{"login":"alexkirs"}},
			{"__typename":"ConvertToDraftEvent","id":"CTDE_lADOVnSip88AAAABrZaaCc8AAAAJZuuypA","createdAt":"2026-12-23T05:56:11Z","actor":{"login":"alexkirs"}},
			{"__typename":"ReadyForReviewEvent","id":"RFRE_lADOVnSip88AAAABrZaaCc8AAAAJZu205g","createdAt":"2026-12-23T05:57:39Z","actor":{"login":"taskqorg-fleet-publisher"}},
			{"__typename":"AddedToMergeQueueEvent","id":"ATMQE_lADOVnSip88AAAABrZaaCc8AAAAJZu3gxQ","createdAt":"2026-12-23T05:57:46Z","actor":{"login":"taskqorg-fleet-publisher"}},
			{"__typename":"RemovedFromMergeQueueEvent","id":"RFMQE_lADOVnSip88AAAABrZaaCc8AAAAJZu8Hag","createdAt":"2026-12-23T05:58:37Z","reason":"merged","actor":{"login":"github-merge-queue"}}
		]}}}}}`
		note := func(id int, body, who, at string) string {
			return string(jsonBytes(doc{"id": id, "system": true, "body": body, "created_at": "2026-12-23T" + at + "Z", "author": doc{"username": who}}))
		}
		receipt := func(field, at string) db.ChangeStopHistoryRow {
			when, err := time.Parse(time.RFC3339, "2026-12-23T"+at+"Z")
			if err != nil {
				t.Fatal(err)
			}
			return db.ChangeStopHistoryRow{Field: field, At: when}
		}
		receipts := []db.ChangeStopHistoryRow{receipt("mark_ready", "05:53:46.35"), receipt("request_merge", "05:53:54.29")}
		github := forgeChange{"fleet", contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/fleet"}, 2594}
		shared := forgeChange{"other", contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/other"}, 2594}
		gitlab := forgeChange{"web", contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.test", Slug: "g/web"}, 7}
		const byPerson = "alexkirs took it out of the merge queue at 2026-12-23 05:55:43 UTC; alexkirs set it to draft at 2026-12-23 05:56:11 UTC"
		// Fleet acts through the person's account: only its receipts tell the two apart.
		oneAccount := strings.ReplaceAll(stops2594, "taskqorg-fleet-publisher", "alexkirs")
		draft, ready := note(3, "marked this merge request as **draft**", "anna", "06:00:00"), note(4, "marked this merge request as **ready**", "anna", "06:10:00")
		cancel := note(5, "canceled the automatic merge", "fleet", "06:20:00")
		converted := db.ChangeStopHistoryRow{Field: contract.ForgeDraftRebaseConverted, DraftEventID: "3"}
		laterDraft := note(6, "marked this merge request as **draft**", "anna", "06:11:00")
		for _, c := range []struct {
			name    string
			change  forgeChange
			reply   string
			history []db.ChangeStopHistoryRow
			want    string // "": nobody else stopped it
		}{
			{"GitHub", github, stops2594, receipts, byPerson},
			{"GitHub, by Fleet", github, strings.ReplaceAll(stops2594, "alexkirs", "taskqorg-fleet-publisher"), receipts, ""},
			{"GitHub, released", github, stops2594, append(receipts, receipt(forgeStopReleased, "06:00:00")), ""},
			{"GitHub, stopped again after the release", github, stops2594, append(receipts, receipt(forgeStopReleased, "05:56:00")), "alexkirs set it to draft at 2026-12-23 05:56:11 UTC"},
			{"GitHub, no account named", github, strings.ReplaceAll(stops2594, `{"login":"alexkirs"}`, "null"), receipts, "an account the forge does not name set it to draft"},
			{"one account for both", shared, oneAccount, append(receipts, receipt("mark_ready", "05:57:40.64"), receipt("request_merge", "05:57:47.95")), byPerson},
			{"one attributed draft leaves a separate stop", shared, oneAccount,
				append(slices.Clone(receipts), db.ChangeStopHistoryRow{Field: contract.ForgeDraftRebaseConverted, DraftEventID: "CTDE_lADOVnSip88AAAABrZaaCc8AAAAJZuuypA"},
					receipt("mark_ready", "05:57:40.64"), receipt("request_merge", "05:57:47.95")),
				"alexkirs took it out of the merge queue"},
			{"one account, the person started it again", shared, oneAccount, receipts, ""},
			{"GitLab", gitlab, "[" + draft + "]", nil, "anna set it to draft at 2026-12-23 06:00:00 UTC"},
			{"GitLab, ready again", gitlab, "[" + ready + "," + draft + "]", nil, ""},
			{"GitLab, Fleet draft recovery", gitlab, "[" + draft + "]", []db.ChangeStopHistoryRow{converted}, ""},
			{"GitLab, same actor then stopped it", gitlab, "[" + draft + "," + ready + "," + laterDraft + "]",
				[]db.ChangeStopHistoryRow{converted}, "anna set it to draft at 2026-12-23 06:11:00 UTC"},
			{"GitLab, by Fleet", gitlab, "[" + cancel + "]", []db.ChangeStopHistoryRow{receipt("cancel_merge_request", "06:20:01")}, ""},
			{"GitLab, a run pushed a fixup commit", gitlab, "[" + note(6, "marked this merge request as **draft** from 1a2b3c4d", "fleet", "06:00:00") + "]", nil, ""},
			{"GitLab, no receipt", gitlab, "[" + cancel + "]", nil, "fleet switched off its auto-merge"},
		} {
			events, err := forgeStopEvents(t.Context(), c.change, func(_ context.Context, tool string, _ map[string]string) ([]byte, error) {
				if tool != forgeStopTool {
					return unexpected(tool)
				}
				return []byte(c.reply), nil
			})
			if err != nil {
				t.Fatal(c.name, err)
			}
			got := ""
			if stops := humanStops(c.change, events, c.history); len(stops) > 0 {
				got = humanStopReason(c.change, stops)
			}
			if c.want == "" && got != "" || !strings.Contains(got, c.want) {
				t.Errorf("%s: %q, want %q", c.name, got, c.want)
			}
		}
	})

	// A passing fault waits for the next pass; a lasting refusal must not stop every delivery of the connection.
	t.Run("stops unread", func(t *testing.T) {
		change := forgeChange{"fleet", contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/fleet"}, 2594}
		graph := func(kind, text string) string {
			return string(jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": nil}}, "errors": []doc{{"type": kind, "message": text}}}))
		}
		for _, c := range []struct {
			name, reply string
			err         error
			passes      bool
			text        string // of the forge, for the Problem
		}{
			{"HTTP 503", "", &forgeTransientError{"github", forgeStopTool, "http-503", 503}, true, "503"},
			{"rate limit", graph("RATE_LIMITED", "API rate limit exceeded"), nil, true, "rate limit"},
			{"rate limit as 403", "", errors.New(`github delivery_stop_events: http-403 403 {"message":"You have exceeded a secondary rate limit"}`), true, "rate limit"},
			{"GitHub's own timeout", graph("", "Something went wrong while executing your query"), nil, true, "went wrong"},
			{"no installation token", "", errors.Join(errors.New("github-app-mint-failed"), errGitHubAppAuth), true, "mint-failed"},
			{"a fault nobody knows", graph("NEW", "Try later"), nil, true, "Try later"},
			{"hidden repository", graph("NOT_FOUND", "Could not resolve to a Repository"), nil, false, "Could not resolve"},
			{"missing right", graph("FORBIDDEN", "Resource not accessible by integration"), nil, false, "Resource not accessible by integration"},
			{"unknown field", `{"errors":[{"message":"Field 'reasonCode' doesn't exist on type 'AutoMergeDisabledEvent'"}]}`, nil, false, "doesn't exist"},
			{"not granted", "", errNotGranted, false, "not granted"},
		} {
			_, err := forgeStopEvents(t.Context(), change, func(context.Context, string, map[string]string) ([]byte, error) { return []byte(c.reply), c.err })
			if err == nil || forgeStopRefused(err) == c.passes || !strings.Contains(err.Error(), c.text) {
				t.Errorf("%s: %v, want it to pass %v", c.name, err, c.passes)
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
			{"failed beside a green namesake", head, "CI", "FAILURE", fact{work: deliveryCheckFailed, check: contract.DeclaredNoQueueCIJob}},
			{"skipped", head, "CI", "SKIPPED", fact{err: "no passing conclusion"}},
			{"of an older head", old, "CI", "SUCCESS", fact{err: "did not return declared CI"}},
			{"only another workflow", head, "Other", "SUCCESS", fact{}},
		} {
			t.Run(c.name, func(t *testing.T) {
				run := func(workflow, conclusion string) doc {
					return doc{"name": contract.DeclaredNoQueueCIJob, "status": "COMPLETED", "conclusion": conclusion,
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
