package projectpublisher

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

func TestCloseManagedPR(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		t.Run(provider, func(t *testing.T) {
			for _, tc := range []struct {
				name, state, branch, defaultBranch string
				protected, absent, fork, moved     bool
				deleteFails                        bool
				wantErr                            string
				writes                             []string
			}{
				{name: "open", writes: []string{"close", "delete", "comment"}},
				{name: "already closed", state: "closed"},
				{name: "already closed and deleted", state: "closed", absent: true},
				{name: "branch already deleted", absent: true, writes: []string{"close", "comment"}},
				{name: "protected", protected: true, wantErr: "protection"},
				{name: "non-managed", branch: "fleet-other/work", wantErr: "managed branch"},
				{name: "default", defaultBranch: "fleet/work", wantErr: "non-default"},
				{name: "merged", state: "merged", wantErr: "unmerged"},
				{name: "fork", fork: true, wantErr: "binding"},
				{name: "moved head", moved: true, wantErr: "head changed"},
				{name: "partial completion", deleteFails: true, wantErr: "closed the request", writes: []string{"close", "delete"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ref := contract.RepoRef{Provider: provider, Host: provider + ".example", Slug: "invented/project"}
					op := Operation{
						Action: ClosePR, Number: 42, Branch: "fleet/work", Prefix: "fleet", Base: "main",
						Head: strings.Repeat("a", 40), Body: "Invented closing comment",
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
					absent := tc.absent
					var writes []string
					api := func(method, path string, payload, out any) error {
						switch {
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
								if state != open || payload.(map[string]string)[closeBody] != expected {
									t.Fatalf("invalid close in state %q: %+v", state, payload)
								}
								state = "closed"
								writes = append(writes, "close")
							}
							sourceID := 12
							if tc.fork {
								sourceID = 13
							}
							prefix := "https://" + ref.Host + "/" + ref.Slug
							if provider == "gitlab" {
								return closeTestJSON(out, map[string]any{"iid": 42, "web_url": prefix + "/-/merge_requests/42",
									"state": state, "source_project_id": sourceID, "target_project_id": 12,
									"source_branch": op.Branch, "target_branch": op.Base, "sha": op.Head})
							}
							ghState := state
							if state == "merged" {
								ghState = "closed"
							}
							return closeTestJSON(out, map[string]any{"number": 42, "html_url": prefix + "/pull/42",
								"state": ghState, "merged": state == "merged",
								"head": map[string]any{"ref": op.Branch, "sha": op.Head, "repo": map[string]any{"id": sourceID}},
								"base": map[string]any{"ref": op.Base, "repo": map[string]any{"id": 12}}})
						case method == http.MethodGet && path == repo+branch+url.PathEscape(op.Branch):
							if absent {
								return errors.New("publisher-provider-http-404")
							}
							head := op.Head
							if tc.moved {
								head = strings.Repeat("b", 40)
							}
							return closeTestJSON(out, map[string]any{"name": op.Branch, "protected": tc.protected,
								"commit": map[string]any{"id": head, "sha": head}})
						case method == http.MethodPost && path == repo+comment:
							if state != "closed" || !absent || payload.(map[string]string)["body"] != op.Body {
								t.Fatal("closing comment is out of order or does not match")
							}
							writes = append(writes, "comment")
							return nil
						default:
							t.Fatalf("unexpected provider call %s %s", method, path)
							return nil
						}
					}
					deleteBranch := func(branch, head string) error {
						if state != "closed" || absent || branch != op.Branch || head != op.Head {
							t.Fatalf("unexpected deletion for %s at %s in state %s", branch, head, state)
						}
						writes = append(writes, "delete")
						if tc.deleteFails {
							return errors.New("invented provider refusal")
						}
						absent = true
						return nil
					}
					out, err := CloseManagedPR(ref, op, api, deleteBranch)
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
					if tc.wantErr == "" {
						out, err := CloseManagedPR(ref, op, api, deleteBranch)
						if err != nil || out["alreadyClosed"] != true || !slices.Equal(writes, tc.writes) {
							t.Fatalf("replay changed provider state: %+v, %v, writes = %v", out, err, writes)
						}
					}
				})
			}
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
