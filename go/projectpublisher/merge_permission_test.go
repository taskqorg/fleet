package projectpublisher

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

func TestGitHubAppForgeMergePermission(t *testing.T) {
	for _, status := range []int{401, 403, 502} {
		calls := 0
		g := github{installation: &installation{}, token: token{value: "invented", permissions: baselinePermissions}}
		g.installation.do = func(req *http.Request) (*http.Response, error) {
			t.Helper()
			calls++
			if req.Header.Get("Authorization") != "Bearer invented" {
				t.Fatal("readiness used a different identity from the merge")
			}
			code, body := 200, "[]"
			switch calls {
			case 1:
				code = status
			case 2:
				body = `[{"type":"merge_queue"}]`
			case 3:
				body = `{"data":{"repository":{"nameWithOwner":"taskqorg/fleet","ref":{"branchProtectionRule":null,"refUpdateRule":null}}}}`
			default:
				t.Fatal("unexpected request")
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		err := g.requestMerge(context.Background(), Operation{Base: "main", MergeMethod: "squash"},
			pullStatus{ID: "invented", IsMergeQueueEnabled: new(true)})
		if status == 502 {
			if err == nil || contract.IsMergePermissionError(err.Error()) || calls != 1 {
				t.Fatalf("non-permission outcome: %v (%d calls)", err, calls)
			}
			continue
		}
		if err == nil || !contract.IsMergePermissionError(err.Error()) || !strings.Contains(err.Error(), Actor) ||
			!strings.Contains(err.Error(), "required merge queue") || calls != 3 {
			t.Fatalf("App denial missing structured evidence: %v (%d calls)", err, calls)
		}
	}
	g := github{installation: &installation{do: func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{"Retry-After": {"30"}},
			Body: io.NopCloser(strings.NewReader(`{"message":"You have exceeded a secondary rate limit"}`))}, nil
	}}}
	err := g.requestMerge(context.Background(), Operation{Base: "main", MergeMethod: "squash"},
		pullStatus{ID: "invented", IsMergeQueueEnabled: new(true)})
	if err == nil || err.Error() != "publisher-provider-rate-limited" {
		t.Fatalf("GitHub App throttling was classified as a permission refusal: %v", err)
	}

	g.installation.do = func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"X-Ratelimit-Remaining": {"0"}},
			Body: io.NopCloser(strings.NewReader(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`))}, nil
	}
	err = g.requestMerge(context.Background(), Operation{Base: "main", MergeMethod: "squash"},
		pullStatus{ID: "invented", IsMergeQueueEnabled: new(true)})
	if err == nil || err.Error() != "publisher-provider-rate-limited" {
		t.Fatalf("GraphQL rate limiting in HTTP 200 lost its outcome: %v", err)
	}

}
