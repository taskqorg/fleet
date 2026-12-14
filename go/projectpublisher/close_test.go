package projectpublisher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"fleet/contract"
)

func TestCloseManagedPR(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			for _, tc := range []struct {
				name, state, branch, defaultBranch                                      string
				protected, absent, fork, moved, keepBranch                              bool
				deleteFails, ambiguous, wrongActor, commentLost                         bool
				resume, moveOnResume, protectAfter, vanishBeforeClose, vanishAfterClose bool
				wantErr                                                                 string
				writes                                                                  []string
			}{
				{name: "open", writes: []string{"close", "delete", "comment"}},
				{name: "open keep branch", keepBranch: true, writes: []string{"close", "comment"}},
				{name: "already closed", state: "closed"},
				{name: "already closed and deleted", state: "closed", absent: true},
				{name: "open request missing its source branch", absent: true, wantErr: "source branch is absent"},
				{name: "source disappears before closure", vanishBeforeClose: true, wantErr: "source branch is absent"},
				{name: "source already absent after confirmed closure", vanishAfterClose: true, writes: []string{"close", "comment"}},
				{name: "protected", protected: true, wantErr: "protection"},
				{name: "non-managed", branch: "fleet-other/work", wantErr: "managed branch"},
				{name: "default", defaultBranch: "fleet/work", wantErr: "non-default"},
				{name: "merged", state: "merged", wantErr: "unmerged"},
				{name: "fork", fork: true, wantErr: "binding"},
				{name: "moved head", moved: true, wantErr: "head changed"},
				{name: "partial completion", deleteFails: true, resume: true, wantErr: "closed the request", writes: []string{"close", "delete"}},
				{name: "head moves before retry", deleteFails: true, resume: true, moveOnResume: true, wantErr: "closed the request", writes: []string{"close", "delete"}},
				{name: "ambiguous close", ambiguous: true, wantErr: "could not be attributed", writes: []string{"close"}},
				{name: "unconfirmed comment", commentLost: true, wantErr: "comment is unconfirmed", writes: []string{"close", "delete", "comment"}},
				{name: "foreign closing actor", wrongActor: true, wantErr: "closure actor", writes: []string{"close"}},
				{name: "branch becomes protected after close", protectAfter: true, wantErr: "protection", writes: []string{"close"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ref := contract.RepoRef{Provider: provider, Host: provider + ".example", Slug: "invented/project"}
					op := Operation{
						Action: ClosePR, Number: 42, Branch: "fleet/work", Prefix: "fleet", Base: "main",
						Head: strings.Repeat("a", 40), Body: "Invented closing comment", KeepBranch: tc.keepBranch,
					}
					if tc.branch != "" {
						op.Branch = tc.branch
					}
					repo := "/repos/" + ref.Slug
					request, branch, comment := "/pulls/42", "/branches/", "/issues/42/comments"
					closeMethod, closeBody := http.MethodPatch, "state"
					open := "open"
					if provider == "gitlab" {
						repo = "/projects/" + url.PathEscape(ref.Slug)
						request, branch, comment = "/merge_requests/42", "/repository/branches/", "/merge_requests/42/notes"
						closeMethod, closeBody, open = http.MethodPut, "state_event", "opened"
					}

					state := tc.state
					if state == "" {
						state = open
					}
					absent, moved, deleteFails := tc.absent, tc.moved, tc.deleteFails
					closeReads := 0
					const closedAt = "2026-12-07T21:00:00Z"
					const actor = "invented-fleet"
					closedBy := actor
					if tc.wrongActor {
						closedBy = "invented-other"
					}
					retirement := contract.PublishingRetirementReply{State: "new"}
					checkpoint := func(req contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error) {
						switch req.Checkpoint {
						case "lookup":
						case "begin":
							if retirement.State != "new" || state != open || req.ProviderRepositoryId == nil || *req.ProviderRepositoryId != 12 {
								t.Fatalf("invalid retirement intent: %+v", req)
							}
							retirement.State, retirement.ProviderRepositoryId = "closing", req.ProviderRepositoryId
							if tc.vanishBeforeClose {
								absent = true
							}
						case "preclose":
							if !tc.keepBranch || retirement.State != "closing" {
								t.Fatalf("unexpected preclose: %+v", req)
							}
						case "confirm":
							if retirement.State != "closing" || req.ClosedAt == nil || *req.ClosedAt != closedAt || req.ClosedBy == nil || *req.ClosedBy != actor {
								t.Fatalf("invalid closure confirmation: %+v", req)
							}
							retirement.State, retirement.ClosedAt, retirement.ClosedBy = "closed", req.ClosedAt, req.ClosedBy
						case "finish":
							if retirement.State != "closed" || (!tc.keepBranch && !absent) || (tc.keepBranch && absent) {
								t.Fatalf("invalid finish state=%s absent=%v keepBranch=%v", retirement.State, absent, tc.keepBranch)
							}
							retirement.State = "done"
							retirement.Reason = textPointer("close_pr removed the branch; the requested closing comment is unconfirmed")
						case "comment_confirmed":
							if retirement.State != "done" || retirement.Reason == nil {
								t.Fatal("confirmed comment without a durable pending outcome")
							}
							retirement.Reason = nil
						case "block":
							retirement.State, retirement.Reason = "blocked", req.Reason
						default:
							t.Fatalf("unexpected checkpoint: %+v", req)
						}
						return retirement, nil
					}
					var writes []string
					api := func(_ context.Context, method, path string, payload, out any) error {
						switch {
						case method == http.MethodGet && path == "/user":
							return closeTestJSON(out, map[string]any{"login": actor, "username": actor})
						case method == http.MethodPost && path == "/graphql":
							return closeTestJSON(out, map[string]any{"data": map[string]any{"node": map[string]any{
								"id": "invented-node", "timelineItems": map[string]any{"nodes": []any{
									map[string]any{"__typename": "ClosedEvent", "createdAt": closedAt, "actor": map[string]any{"login": closedBy}},
								}},
							}}})
						case method == http.MethodGet && path == repo:
							defaultBranch := tc.defaultBranch
							if defaultBranch == "" {
								defaultBranch = "main"
							}
							return closeTestJSON(out, map[string]any{"id": 12, "default_branch": defaultBranch})
						case path == repo+request && (method == http.MethodGet || method == closeMethod):
							if method == closeMethod {
								expected := "closed"
								if provider == "gitlab" {
									expected = "close"
								}
								if state != open || retirement.State != "closing" || payload.(map[string]string)[closeBody] != expected {
									t.Fatalf("invalid close in state %q: %+v", state, payload)
								}
								state = "closed"
								if tc.vanishAfterClose {
									absent = true
								}
								writes = append(writes, "close")
								if tc.ambiguous {
									return errors.New("invented lost close response")
								}
							} else if state == "closed" {
								closeReads++
							}
							var closureTime any
							if state == "closed" {
								closureTime = closedAt
							}
							sourceID := 12
							if tc.fork {
								sourceID = 13
							}
							prefix := "https://" + ref.Host + "/" + ref.Slug
							if provider == "gitlab" {
								return closeTestJSON(out, map[string]any{"iid": 42, "web_url": prefix + "/-/merge_requests/42",
									"state": state, "source_project_id": sourceID, "target_project_id": 12,
									"source_branch": op.Branch, "target_branch": op.Base, "sha": op.Head, "closed_at": closureTime,
									"closed_by": map[string]any{"username": closedBy}})
							}
							ghState := state
							if state == "merged" {
								ghState = "closed"
							}
							return closeTestJSON(out, map[string]any{"number": 42, "html_url": prefix + "/pull/42",
								"state": ghState, "merged": state == "merged", "node_id": "invented-node", "closed_at": closureTime,
								"head": map[string]any{"ref": op.Branch, "sha": op.Head, "repo": map[string]any{"id": sourceID}},
								"base": map[string]any{"ref": op.Base, "repo": map[string]any{"id": 12}}})
						case method == http.MethodGet && path == repo+branch+url.PathEscape(op.Branch):
							if absent {
								return errors.New("publisher-provider-http-404")
							}
							head := op.Head
							if moved {
								head = strings.Repeat("b", 40)
							}
							return closeTestJSON(out, map[string]any{"name": op.Branch, "protected": tc.protected || (tc.protectAfter && state == "closed"),
								"commit": map[string]any{"id": head, "sha": head}})
						case method == http.MethodPost && path == repo+comment:
							if state != "closed" || (!tc.keepBranch && !absent) || (tc.keepBranch && absent) || payload.(map[string]string)["body"] != op.Body {
								t.Fatal("closing comment is out of order or does not match")
							}
							writes = append(writes, "comment")
							if tc.commentLost {
								return errors.New("invented lost comment response")
							}
							return nil
						default:
							t.Fatalf("unexpected provider call %s %s", method, path)
							return nil
						}
					}
					deleteBranch := func(branch, head string) error {
						if state != "closed" || retirement.State != "closed" || absent || branch != op.Branch || head != op.Head {
							t.Fatalf("unexpected deletion for %s at %s in state %s", branch, head, state)
						}
						writes = append(writes, "delete")
						if deleteFails {
							return errors.New("invented provider refusal")
						}
						absent = true
						return nil
					}
					run := func() (map[string]any, error) {
						return RunRetirement(ref, op, func(step Operation) (RetirementObservation, error) {
							return ManagedRetirementStep(t.Context(), ref, step, api, "", deleteBranch)
						}, checkpoint)
					}
					out, err := run()
					if tc.wantErr != "" {
						if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
							t.Fatalf("expected %q, got %v", tc.wantErr, err)
						}
					} else if err != nil || out["state"] != "CLOSED" || out["alreadyClosed"] != (tc.state == "closed") || out["branchAbsent"] != absent {
						t.Fatalf("result = %+v, %v", out, err)
					}
					if !slices.Equal(writes, tc.writes) {
						t.Fatalf("writes = %v, want %v", writes, tc.writes)
					}
					if tc.resume {
						deleteFails, moved = false, tc.moveOnResume
						out, err := run()
						if tc.moveOnResume {
							if err == nil || !strings.Contains(err.Error(), "head changed") || absent ||
								retirement.State != "blocked" || !slices.Equal(writes, tc.writes) {
								t.Fatalf("retry with moved head: result %+v, error %v, state %s, writes %v", out, err, retirement.State, writes)
							}
						} else if err != nil || !absent || !slices.Equal(writes, []string{"close", "delete", "delete", "comment"}) {
							t.Fatalf("retry did not finish the same retirement: result %+v, error %v, writes %v", out, err, writes)
						}
					}
					if tc.ambiguous {
						if closeReads == 0 || retirement.State != "blocked" {
							t.Fatal("lost close response was not reconciled and blocked")
						}
						_, err := run()
						if err == nil || absent || !slices.Equal(writes, tc.writes) {
							t.Fatalf("ambiguous close replay had effects: error %v, writes %v", err, writes)
						}
						retirement = contract.PublishingRetirementReply{State: "new"}
						out, err := run()
						if err != nil || out["alreadyClosed"] != true || absent || !slices.Equal(writes, tc.writes) {
							t.Fatalf("fresh call against an ambiguous closure had effects: result %+v, error %v, writes %v", out, err, writes)
						}
					}
					if tc.commentLost {
						_, err := run()
						if err == nil || !strings.Contains(err.Error(), "comment is unconfirmed") || !slices.Equal(writes, tc.writes) {
							t.Fatalf("lost comment response replay: error %v, writes %v", err, writes)
						}
					}
					if tc.wantErr == "" {
						out, err := run()
						if err != nil || out["alreadyClosed"] != true || !slices.Equal(writes, tc.writes) {
							t.Fatalf("replay changed provider state: %+v, %v, writes = %v", out, err, writes)
						}
					}
				})
			}
		})
	}
}

type retirementTestDeadline struct {
	context.Context
	at time.Time
}

func (c retirementTestDeadline) Deadline() (time.Time, bool) { return c.at, true }

func TestCloseManagedPRGitHubAppAttribution(t *testing.T) {
	ref := contract.RepoRef{Provider: "github", Host: Host, Slug: Repo}
	op := Operation{
		Action: ClosePR, RetirementStep: RetireClose, Number: 42, Branch: "fleet/work", Prefix: "fleet",
		Base: "main", Head: strings.Repeat("a", 40), ProviderRepositoryID: RepoID,
	}
	const closedAt = "2026-12-11T03:51:55Z"
	for _, tc := range []struct {
		name, actorType, actorLogin, wantErr                                      string
		actorAppears, late, delayedCancellation, moved, changedClosure, wrongNode bool
	}{
		{name: "current exact closure", actorType: "Bot", actorLogin: Actor},
		{name: "same second reclosure by another actor", actorType: "Bot", actorLogin: "invented-other[bot]", wantErr: "closure actor differs"},
		{name: "unexpected actor type", actorType: "User", actorLogin: Actor, wantErr: "closure actor differs"},
		{name: "actor appears on read-only recheck", actorType: "Bot", actorLogin: Actor, actorAppears: true},
		{name: "response arrives after the readback window", actorType: "Bot", actorLogin: Actor, late: true, wantErr: "current closure actor is unavailable"},
		{name: "response arrives before deadline cancellation is registered", actorType: "Bot", actorLogin: Actor, delayedCancellation: true, wantErr: "current closure actor is unavailable"},
		{name: "missing actor", wantErr: "current closure actor is unavailable"},
		{name: "changed closure time", actorType: "Bot", actorLogin: Actor, changedClosure: true, wantErr: "pull request binding changed"},
		{name: "wrong PR node", actorType: "Bot", actorLogin: Actor, wrongNode: true, wantErr: "pull request binding changed"},
		{name: "head changed during attribution", actorType: "Bot", actorLogin: Actor, moved: true, wantErr: "pull request binding changed"},
	} {
		check := func(t *testing.T) {
			state := "open"
			closeWrites, actorReads := 0, 0
			api := func(callCtx context.Context, method, path string, payload, out any) error {
				switch {
				case method == http.MethodGet && path == "/repos/"+Repo:
					return closeTestJSON(out, map[string]any{"id": RepoID, "default_branch": "main"})
				case method == http.MethodGet && path == "/repos/"+Repo+"/branches/"+url.PathEscape(op.Branch):
					return closeTestJSON(out, map[string]any{"name": op.Branch, "protected": false, "commit": map[string]any{"sha": op.Head}})
				case path == "/repos/"+Repo+"/pulls/42" && (method == http.MethodGet || method == http.MethodPatch):
					if method == http.MethodPatch {
						closeWrites++
						state = "closed"
					}
					var at any
					if state == "closed" {
						at = closedAt
					}
					prHead := op.Head
					if tc.moved && actorReads != 0 {
						prHead = strings.Repeat("b", 40)
					}
					return closeTestJSON(out, map[string]any{
						"number": 42, "html_url": "https://" + Host + "/" + Repo + "/pull/42",
						"state": state, "merged": false, "node_id": "invented-node", "closed_at": at,
						"head": map[string]any{"ref": op.Branch, "sha": prHead, "repo": map[string]any{"id": RepoID}},
						"base": map[string]any{"ref": op.Base, "repo": map[string]any{"id": RepoID}},
					})
				case method == http.MethodGet && path == "/repos/"+Repo+"/issues/42":
					actorReads++
					if _, ok := callCtx.Deadline(); !ok {
						t.Fatal("closer read must use the readback deadline")
					}
					if tc.late {
						time.Sleep(11 * time.Second)
						if !errors.Is(callCtx.Err(), context.DeadlineExceeded) {
							t.Fatal("late provider read outlived its deadline without cancellation")
						}
					}
					if tc.delayedCancellation {
						time.Sleep(2 * time.Second)
						if callCtx.Err() != nil {
							t.Fatal("fixture must return after the deadline and before cancellation")
						}
					}
					issueURL := "https://" + Host + "/" + Repo + "/pull/42"
					node := "invented-node"
					if tc.wrongNode {
						node = "invented-other-node"
					}
					at := closedAt
					if tc.changedClosure {
						at = "2026-12-11T03:51:56Z"
					}
					var closer any
					if tc.actorLogin != "" && (!tc.actorAppears || actorReads > 1) {
						closer = map[string]any{"type": tc.actorType, "login": tc.actorLogin}
					}
					return closeTestJSON(out, map[string]any{
						"number": 42, "node_id": node, "state": "closed", "html_url": issueURL, "closed_at": at,
						"closed_by": closer, "pull_request": map[string]any{"html_url": issueURL, "merged_at": nil},
					})
				default:
					t.Fatalf("unexpected provider call %s %s", method, path)
					return nil
				}
			}
			ctx := t.Context()
			if tc.delayedCancellation {
				// Model the deadline passing before the context's timer callback runs.
				ctx = retirementTestDeadline{Context: ctx, at: time.Now().Add(time.Second)}
			}
			obs, err := ManagedRetirementStep(ctx, ref, op, api, Actor, nil)
			if closeWrites != 1 || (tc.actorAppears && actorReads != 2) {
				t.Fatalf("close writes = %d, closer reads = %d", closeWrites, actorReads)
			}
			if tc.wantErr != "" {
				if obs != (RetirementObservation{}) || err == nil || !strings.HasPrefix(err.Error(), RetirementFence) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected retirement fence error, got obs=%+v err=%v", obs, err)
				}
				return
			}
			if err != nil || obs.ClosedBy != Actor || obs.ClosedAt != closedAt || obs.ProviderRepositoryID != RepoID {
				t.Fatalf("expected ClosedBy=%q, got obs=%+v err=%v", Actor, obs, err)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, check)
		})
	}
}

func closeTestJSON(out, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
