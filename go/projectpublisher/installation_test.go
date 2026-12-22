package projectpublisher

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const baselineFixture = `{"contents":"write","pull_requests":"write","statuses":"write","checks":"read","metadata":"read"}`
const workflowFixture = `{"contents":"write","pull_requests":"write","statuses":"write","checks":"read","metadata":"read","workflows":"write"}`
const privateFixture = `<html><body><main><style>.footer { display: none; }</style><div class="container-sm"><div class="Box"><div></div><h3 class="f2 text-normal lh-condensed mb-2">` + Slug + `</h3><p class="tmp-mb-3 lh-condensed"><svg class="octicon-lock" aria-hidden="true"></svg>` + Slug + ` is a private GitHub App.</p><div><div><a href="https://docs.github.com/apps/building-integrations/setting-up-and-registering-github-apps/">Learn more about GitHub Apps</a></div></div></div></div></main></body></html>`

// testAppKey: one App signing key per test binary; generating a 2048-bit key took up to a second each time.
var testAppKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

func TestBindingAndScopeStayFailClosed(t *testing.T) {
	key, err := testAppKey()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, binding, inventory, operational string
		mints                                 int
		allow                                 bool
	}{
		{name: "baseline", binding: baselineFixture, mints: 2, allow: true},
		{name: "workflow write", binding: workflowFixture, mints: 2, allow: true},
		{name: "wrong app", binding: workflowFixture},
		{name: "wrong slug", binding: workflowFixture},
		{name: "wrong installation", binding: workflowFixture},
		{name: "suspended installation", binding: workflowFixture},
		{name: "all repositories", binding: workflowFixture},
		{name: "missing baseline permissions", binding: `{"contents":"write","workflows":"write"}`},
		{name: "wrong baseline level", binding: strings.Replace(workflowFixture, `"checks":"read"`, `"checks":"write"`, 1)},
		{name: "wrong workflows level", binding: strings.Replace(workflowFixture, `"workflows":"write"`, `"workflows":"read"`, 1)},
		{name: "extra permission", binding: strings.TrimSuffix(workflowFixture, "}") + `,"actions":"read"}`},
		{name: "inventory adds workflows", binding: workflowFixture, inventory: workflowFixture, mints: 1},
		{name: "inventory drops baseline permissions", binding: workflowFixture, inventory: `{}`, mints: 1},
		{name: "operational token drops workflows", binding: workflowFixture, operational: baselineFixture, mints: 2},
		{name: "operational token adds workflows", binding: baselineFixture, operational: workflowFixture, mints: 2},
		{name: "extra repository", binding: workflowFixture, mints: 1},
		{name: "wrong repo id", binding: workflowFixture, mints: 1},
		{name: "wrong repo name", binding: workflowFixture, mints: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mintCount := 0
			var baseline, expected map[string]string
			if err := json.Unmarshal([]byte(baselineFixture), &baseline); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.binding), &expected); err != nil {
				t.Fatal(err)
			}
			reply := func(status int, body string) *http.Response {
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
			}
			i := &installation{app: 123, id: 456, key: key, do: func(r *http.Request) (*http.Response, error) {
				switch r.Method + " " + r.URL.Path {
				case "GET /app":
					id := 123
					slug := Slug
					if tc.name == "wrong app" {
						id = 124
					}
					if tc.name == "wrong slug" {
						slug = "other"
					}
					return reply(200, fmt.Sprintf(`{"id":%d,"slug":%q,"owner":{"login":"taskqorg"}}`, id, slug)), nil
				case "GET /apps/" + Slug:
					v := reply(200, privateFixture)
					v.Header = http.Header{"Content-Type": []string{"text/html"}}
					return v, nil
				case "GET " + repoPath + "/installation":
					id := 456
					selection := "selected"
					suspended := "null"
					if tc.name == "wrong installation" {
						id = 457
					}
					if tc.name == "all repositories" {
						selection = "all"
					}
					if tc.name == "suspended installation" {
						suspended = `"2026-01-01T00:00:00Z"`
					}
					return reply(200, fmt.Sprintf(`{"id":%d,"app_id":123,"app_slug":%q,"repository_selection":%q,"permissions":%s,"suspended_at":%s}`, id, Slug, selection, tc.binding, suspended)), nil
				case "POST /app/installations/456/access_tokens":
					mintCount++
					var input struct {
						RepositoryIDs []int64           `json:"repository_ids"`
						Permissions   map[string]string `json:"permissions"`
					}
					var repoIDs []int64
					want := baseline
					defaultResponse := baselineFixture
					response := tc.inventory
					if mintCount == 2 {
						repoIDs = []int64{RepoID}
						want = expected
						defaultResponse = tc.binding
						response = tc.operational
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil ||
						!maps.Equal(input.Permissions, want) || !slices.Equal(input.RepositoryIDs, repoIDs) {
						t.Fatalf("token %d not requested with exact scope: %+v, %v", mintCount, input, err)
					}
					if response == "" {
						response = defaultResponse
					}
					return reply(200, fmt.Sprintf(`{"token":"t","expires_at":%q,"permissions":%s}`, time.Now().UTC().Add(45*time.Minute).Format(time.RFC3339), response)), nil
				case "GET /installation/repositories":
					count, id, name := 1, RepoID, Repo
					if tc.name == "extra repository" {
						count = 2
					}
					if tc.name == "wrong repo id" {
						id++
					}
					if tc.name == "wrong repo name" {
						name = "taskqorg/other"
					}
					return reply(200, fmt.Sprintf(`{"total_count":%d,"repositories":[{"id":%d,"full_name":%q}]}`, count, id, name)), nil
				case "DELETE /installation/token":
					return reply(204, ``), nil
				default:
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
					return nil, nil
				}
			}}
			token, err := i.acquire(context.Background(), time.Now())
			if (err == nil) != tc.allow || (tc.allow && !maps.Equal(token.permissions, expected)) {
				t.Fatalf("allow=%t, verified permissions=%v, err=%v", tc.allow, token.permissions, err)
			}
			if mintCount != tc.mints {
				t.Fatalf("minted %d tokens, want %d", mintCount, tc.mints)
			}
		})
	}
}
