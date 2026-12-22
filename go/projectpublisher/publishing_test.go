package projectpublisher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Own test O6: publishing never overwrites, deletes or merges a commit that it was not given.
func TestPublishing(t *testing.T) {
	t.Run("close", closeDeletesOnlyItsBranch)
	t.Run("lease and merge head", leaseAndMergeHead)
	t.Run("review before ready", readyNeedsReviewOfHead)
	t.Run("provider fault", faultIsNotRefusal)
}

// A review is recorded only for the current head of the PR, and only a passing review by the publisher makes it ready.
func readyNeedsReviewOfHead(t *testing.T) {
	const branch = "fleet/invented-session"
	head := strings.Repeat("a", 40)
	repository := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo)
	now := time.Now()
	statuses, writes := "[]", []string{}
	g := github{token: token{value: "invented", verified: now, expires: now.Add(time.Hour)}}
	g.installation = &installation{cached: g.token, do: func(r *http.Request) (*http.Response, error) {
		body := "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET " + repoPath + "/pulls/42":
			body = fmt.Sprintf(`{"node_id":"PR_fixture","number":42,"html_url":"https://github.com/%s/pull/42","draft":true,"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"ref":"main","repo":%s}}`,
				Repo, Actor, head, branch, repository, repository)
		case "GET " + repoPath + "/commits/" + head + "/statuses":
			body = statuses
		case "POST " + repoPath + "/statuses/" + head:
			writes = append(writes, "review")
			statuses = fmt.Sprintf(`[{"context":"code-review","state":"success","description":"Pass","creator":{"login":%q}}]`, Actor)
		case "POST /graphql":
			query, _ := io.ReadAll(r.Body)
			body = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":%q,"state":"OPEN","isDraft":true}}}}`, head)
			if strings.Contains(string(query), "markPullRequestReadyForReview") {
				writes, body = append(writes, "ready"), `{"data":{}}`
			}
		default:
			writes = append(writes, r.Method+" "+r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	ready := Operation{Action: "mark_ready", Branch: branch, Number: 42, Base: "main"}
	review := Operation{Action: "record_code_review", Branch: branch, Number: 42, Base: "main", Head: strings.Repeat("b", 40), Description: "Pass"}
	for name, reviews := range map[string]string{
		"no review":               "[]",
		"failed review":           fmt.Sprintf(`[{"context":"code-review","state":"failure","creator":{"login":%q}}]`, Actor),
		"review by someone else":  `[{"context":"code-review","state":"success","creator":{"login":"invented-person"}}]`,
		"older Pass, then failed": fmt.Sprintf(`[{"context":"code-review","state":"failure","creator":{"login":%q}},{"context":"code-review","state":"success","creator":{"login":%q}}]`, Actor, Actor),
	} {
		statuses = reviews
		if _, err := g.publication(t.Context(), ready); err == nil || !strings.Contains(err.Error(), "independent Pass") {
			t.Errorf("%s: marked ready: %v", name, err)
		}
	}
	if _, err := g.publication(t.Context(), review); err == nil || len(writes) != 0 {
		t.Fatalf("a review of another commit was recorded: %v, writes %v", err, writes)
	}
	review.Head = head
	for _, op := range []Operation{review, ready} {
		if _, err := g.publication(t.Context(), op); err != nil {
			t.Fatalf("%s: %v", op.Action, err)
		}
	}
	if fmt.Sprint(writes) != "[review ready]" {
		t.Fatalf("writes %v", writes)
	}
}

// A rebase is pushed once and only over the head that the caller saw; every merge request carries the exact head.
func leaseAndMergeHead(t *testing.T) {
	const branch = "fleet/invented-session"
	before, after := strings.Repeat("a", 40), strings.Repeat("b", 40)
	head := before
	repository := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo)
	now := time.Now()
	g := github{token: token{value: "invented", verified: now, expires: now.Add(time.Hour)}}
	g.installation = &installation{cached: g.token, do: func(r *http.Request) (*http.Response, error) {
		body := "[]"
		switch r.Method + " " + r.URL.Path {
		case "GET " + repoPath + "/pulls/42":
			body = fmt.Sprintf(`{"node_id":"PR_fixture","number":42,"html_url":"https://github.com/%s/pull/42","draft":true,"state":"open","user":{"login":%q},"head":{"sha":%q,"ref":%q,"repo":%s},"base":{"ref":"main","repo":%s}}`,
				Repo, Actor, head, branch, repository, repository)
		case "GET " + repoPath + "/git/ref/heads/" + branch:
			body = fmt.Sprintf(`{"ref":"refs/heads/%s","object":{"sha":%q,"type":"commit"}}`, branch, head)
		case "POST /graphql":
			body = fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":%q,"state":"OPEN","isDraft":true,"isMergeQueueEnabled":true,"mergeStateStatus":"CLEAN"}}}}`, head)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	pushes := 0
	push := func(context.Context) error { pushes++; head = after; return nil }
	op := Operation{Action: RepublishDraft, Branch: branch, Number: 42, Base: "main", Head: after, Lease: strings.Repeat("c", 40), DraftOnly: true}
	if _, err := g.republish(t.Context(), op, push); err == nil || !strings.Contains(err.Error(), "stale remote lease") || pushes != 0 {
		t.Fatalf("a stale lease reached Git: %v, pushes %d", err, pushes)
	}
	op.Lease = before
	if out, err := g.republish(t.Context(), op, push); err != nil || out["headSha"] != after || pushes != 1 {
		t.Fatalf("rebase: %v, %v, pushes %d", out, err, pushes)
	}
	op.RecoverDraftReceipt = true
	if _, err := g.republish(t.Context(), op, push); err != nil || pushes != 1 {
		t.Fatalf("a completed rebase was pushed again: %v, pushes %d", err, pushes)
	}
	for _, state := range []string{"CLEAN", "BLOCKED"} {
		for _, queue := range []bool{true, false} {
			query, args := GitHubMergeMutation("PR_fixture", after, "squash", state, queue)
			if args["head"] != after || !strings.Contains(query, "expectedHeadOid:$head") {
				data, _ := json.Marshal(args)
				t.Errorf("%s, queue %v: the merge lost its exact head: %s %s", state, queue, query, data)
			}
		}
	}
}
