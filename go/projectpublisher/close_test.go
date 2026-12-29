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

	"fleet/contract"
)

// close_pr deletes only the managed branch of its own pull request, and only at the commit that the caller saw.
func closeDeletesOnlyItsBranch(t *testing.T) {
	for _, tc := range []struct {
		name, state, branch, defaultBranch                           string
		protected, fork, moved, protectAfter, moveOnResume, resumeOK bool
		stranger                                                     bool
		wantErr                                                      string
		writes                                                       []string
	}{
		{name: "open", writes: []string{"close", "delete", "comment"}},
		{name: "already closed", state: "closed"},
		{name: "protected", protected: true, wantErr: "protection"},
		{name: "not managed", branch: "fleet-other/work", wantErr: "managed branch"},
		{name: "default", defaultBranch: "fleet/work", wantErr: "non-default"},
		{name: "merged", state: "merged", wantErr: "unmerged"},
		{name: "fork", fork: true, wantErr: "binding"},
		{name: "newer commit", moved: true, wantErr: "head changed"},
		{name: "closed by somebody else", stranger: true, wantErr: "closure actor differs", writes: []string{"close"}},
		{name: "protected after close", protectAfter: true, wantErr: "protection", writes: []string{"close"}},
		{name: "retry", resumeOK: true, wantErr: "closed the request", writes: []string{"close", "delete"}},
		{name: "newer commit before retry", moveOnResume: true, wantErr: "closed the request", writes: []string{"close", "delete"}},
	} {
		for _, provider := range []string{"github", "gitlab", "github app"} {
			t.Run(tc.name+" "+provider, func(t *testing.T) {
				provider, app := strings.CutSuffix(provider, " app")
				actor, appActor := "invented-fleet", ""
				if app {
					actor, appActor = Actor, Actor
				}
				closer := actor
				if tc.stranger {
					closer = "invented-person"
				}
				ref := contract.RepoRef{Provider: provider, Host: provider + ".example", Slug: "invented/project"}
				op := Operation{Action: ClosePR, Number: 42, Branch: "fleet/work", Prefix: "fleet", Base: "main",
					Head: strings.Repeat("a", 40), Body: "Invented closing comment"}
				if tc.branch != "" {
					op.Branch = tc.branch
				}
				repo, request, branch, comment := "/repos/"+ref.Slug, "/pulls/42", "/branches/", "/issues/42/comments"
				open := "open"
				if provider == "gitlab" {
					repo = "/projects/" + url.PathEscape(ref.Slug)
					request, branch, comment, open = "/merge_requests/42", "/repository/branches/", "/merge_requests/42/notes", "opened"
				}
				state := tc.state
				if state == "" {
					state = open
				}
				defaultBranch := tc.defaultBranch
				if defaultBranch == "" {
					defaultBranch = "main"
				}
				absent, moved, deleteFails := false, tc.moved, tc.resumeOK || tc.moveOnResume
				const closedAt, eventAt = "2026-12-07T21:00:00Z", "2026-12-07T21:00:01Z" // GitHub's event is often a second later
				retirement := contract.PublishingRetirementReply{State: "new"}
				checkpoint := func(req contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error) {
					switch req.Checkpoint {
					case "begin":
						retirement.State, retirement.ProviderRepositoryId = "closing", req.ProviderRepositoryId
					case "confirm":
						retirement.State, retirement.ClosedAt, retirement.ClosedBy = "closed", req.ClosedAt, req.ClosedBy
					case "finish":
						retirement.State = "done"
					case "block":
						retirement.State, retirement.Reason = "blocked", req.Reason
					}
					return retirement, nil
				}
				var writes []string
				api := func(_ context.Context, method, path string, _, out any) error {
					var closed any
					if state == "closed" {
						closed = closedAt
					}
					source := 12
					if tc.fork {
						source = 13
					}
					prefix := "https://" + ref.Host + "/" + ref.Slug
					switch {
					case path == "/user":
						return closeTestJSON(out, map[string]any{"login": actor, "username": actor})
					case path == "/graphql":
						return closeTestJSON(out, map[string]any{"data": map[string]any{"node": map[string]any{
							"id": "invented-node", "timelineItems": map[string]any{"nodes": []any{
								map[string]any{"__typename": "ClosedEvent", "createdAt": eventAt, "actor": map[string]any{"login": closer}},
							}}}}})
					case app && path == repo+"/issues/42/events?per_page=100&page=1":
						return closeTestJSON(out, []any{map[string]any{"event": "labeled"},
							map[string]any{"event": "closed", "created_at": eventAt, "actor": map[string]any{"login": closer, "type": "Bot"}}})
					case path == repo:
						return closeTestJSON(out, map[string]any{"id": 12, "default_branch": defaultBranch})
					case path == repo+request:
						if method != http.MethodGet {
							state, closed = "closed", closedAt
							writes = append(writes, "close")
						}
						if provider == "gitlab" {
							return closeTestJSON(out, map[string]any{"iid": 42, "web_url": prefix + "/-/merge_requests/42", "state": state,
								"source_project_id": source, "target_project_id": 12, "source_branch": op.Branch, "target_branch": op.Base,
								"sha": op.Head, "closed_at": closed, "closed_by": map[string]any{"username": closer}})
						}
						shown := state
						if state == "merged" {
							shown = "closed"
						}
						return closeTestJSON(out, map[string]any{"number": 42, "html_url": prefix + "/pull/42", "state": shown,
							"merged": state == "merged", "node_id": "invented-node", "closed_at": closed,
							"head": map[string]any{"ref": op.Branch, "sha": op.Head, "repo": map[string]any{"id": source}},
							"base": map[string]any{"ref": op.Base, "repo": map[string]any{"id": 12}}})
					case path == repo+branch+url.PathEscape(op.Branch):
						if absent {
							return errors.New("publisher-provider-http-404")
						}
						head := op.Head
						if moved {
							head = strings.Repeat("b", 40)
						}
						return closeTestJSON(out, map[string]any{"name": op.Branch, "protected": tc.protected || tc.protectAfter && state == "closed",
							"commit": map[string]any{"id": head, "sha": head}})
					case path == repo+comment:
						writes = append(writes, "comment")
						return nil
					}
					t.Fatalf("unexpected provider call %s %s", method, path)
					return nil
				}
				remove := func(branch, head string) error {
					if state != "closed" || branch != op.Branch || head != op.Head {
						t.Fatalf("deletion of %s at %s in state %s", branch, head, state)
					}
					writes = append(writes, "delete")
					if deleteFails {
						return errors.New("invented provider refusal")
					}
					absent = true
					return nil
				}
				run := func() error {
					_, err := RunRetirement(ref, op, func(step Operation) (RetirementObservation, error) {
						return ManagedRetirementStep(t.Context(), ref, step, api, appActor, remove)
					}, checkpoint)
					return err
				}
				if err := run(); (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				if !slices.Equal(writes, tc.writes) {
					t.Fatalf("writes = %v, want %v", writes, tc.writes)
				}
				deleteFails, moved = false, tc.moved || tc.moveOnResume
				switch err := run(); {
				case tc.resumeOK && (err != nil || !absent):
					t.Fatalf("the retry did not finish: %v, writes %v", err, writes)
				case tc.moveOnResume && (err == nil || absent):
					t.Fatalf("the retry deleted a newer commit: %v, writes %v", err, writes)
				case !tc.resumeOK && !slices.Equal(writes, tc.writes):
					t.Fatalf("a repeat changed the provider: writes %v", writes)
				}
			})
		}
	}
}

func closeTestJSON(out, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
