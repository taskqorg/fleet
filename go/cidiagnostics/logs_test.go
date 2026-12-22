package cidiagnostics

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

// Logic check L11, CI logs: the forge token never leaves a job log, also when the terminal wraps it or the scan ends in it.
func TestSanitizeText(t *testing.T) {
	for _, c := range []struct {
		name, text string
		cut        bool
	}{
		{"whole", "panic: " + ciFixtureToken + " end", false},
		{"wrapped by the terminal", "panic: " + ciFixtureToken[:11] + "\x1b[31m\n\t" + ciFixtureToken[11:] + " end", false},
		{"cut at the scan border", "panic: " + ciFixtureToken[:11], true},
	} {
		if got := SanitizeText(c.text, ciFixtureToken, c.cut); strings.Contains(got, ciFixtureToken[:11]) || strings.Contains(got, ciFixtureToken[11:]) || !strings.HasPrefix(got, "panic: ") {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

// Own test O1: the provider token never follows a redirect to a foreign host and never shows in an error.
func TestCILogsUnsafeDownloads(t *testing.T) {
	for _, location := range []string{
		"https://127.0.0.1/log", "https://productionresultssa0.blob.core.windows.net.evil.test/log",
		"https://invented:pass@pipelines.actions.githubusercontent.com/download",
		"http://pipelines.actions.githubusercontent.com/download", "https://pipelines.actions.githubusercontent.com:8080/download",
		"https://arbitrary.blob.core.windows.net/log",
	} {
		t.Run(location, func(t *testing.T) {
			ref := contract.RepoRef{Provider: "github", Host: "github.com"}
			calls := 0
			raw, status := downloadCITrace(func(_ string, auth bool) (*http.Response, error) {
				calls++
				if !auth {
					t.Fatal("followed an unsafe signed download")
				}
				resp := ciTestResponse(http.StatusFound, strings.NewReader(ciFixtureToken))
				resp.Header = http.Header{"Location": {location}}
				return resp, nil
			}, "bound job", ref)
			if calls != 1 || len(raw) != 0 || status != "unsupported_redirect" {
				t.Fatal("unsafe redirect did not fail closed")
			}
		})
	}
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/project"}
	calls := 0
	raw, status := downloadCITrace(func(_ string, auth bool) (*http.Response, error) {
		calls++
		if auth != (calls == 1) || calls > 2 {
			t.Fatal("followed a second redirect or passed authentication to storage")
		}
		resp := ciTestResponse(http.StatusFound, strings.NewReader(ciFixtureToken))
		resp.Header = http.Header{"Location": {"https://productionresultssa0.blob.core.windows.net/log?signed=invented"}}
		return resp, nil
	}, "bound job", ref)
	if calls != 2 || len(raw) != 0 || status != "unsupported_redirect" {
		t.Fatal("second redirect was not rejected")
	}
	got, err := Read(ref, "fleet/fixture", contract.PublishingCILogsRequest{
		ExpectedHeadSha: strings.Repeat("a", 40), JobId: 7,
	}, ciFixtureToken, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("provider error echoes " + ciFixtureToken)
	})
	if got.Excerpt != "" || err == nil || strings.Contains(err.Error(), ciFixtureToken) {
		t.Fatal("provider diagnostic escaped the boundary")
	}
}

const ciFixtureToken = "invented-mediator-credential-value"

func readCIFixture(t *testing.T, provider string, traceStatus int, trace io.Reader, annotations string) contract.PublishingCILogsReply {
	t.Helper()
	sha := strings.Repeat("a", 40)
	ref := contract.RepoRef{Provider: provider, Host: "gitlab.example.test", Slug: "invented/project"}
	if provider == "github" {
		ref.Host = "github.com"
	}
	const ghBase = "https://api.github.com/repos/invented/project"
	do := func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		var body string
		switch {
		case strings.HasSuffix(path, "/jobs/7") && provider == "gitlab":
			body = fmt.Sprintf(`{"id":7,"name":"Tests","ref":"fleet/fixture","stage":"test","failure_reason":"script_failure","pipeline":{"id":24,"sha":%q},"commit":{"id":%q},"status":"failed"}`, sha, sha)
		case strings.HasSuffix(path, "/actions/jobs/7"):
			body = fmt.Sprintf(`{"id":7,"name":"Go","run_id":9,"run_attempt":2,"run_url":%q,"check_run_url":%q,"head_sha":%q,
				"status":"completed","conclusion":"failure","steps":[{"number":1,"name":"Checkout","conclusion":"success"},
				{"number":6,"name":"Run tests","conclusion":"failure"}]}`, ghBase+"/actions/runs/9", ghBase+"/check-runs/16", sha)
		case strings.HasSuffix(path, "/actions/runs/9"):
			body = fmt.Sprintf(`{"id":9,"head_sha":%q,"head_branch":"fleet/fixture","head_repository":{"full_name":"invented/project"}}`, sha)
		case strings.HasSuffix(path, "/branches/fleet/fixture"):
			body = fmt.Sprintf(`{"name":"fleet/fixture","commit":{"id":%q,"sha":%q}}`, sha, sha)
		case strings.HasSuffix(path, "/trace"), strings.HasSuffix(path, "/logs"):
			return ciTestResponse(traceStatus, trace), nil
		case req.URL.String() == ghBase+"/check-runs/16/annotations?per_page=30" && annotations != "":
			body = annotations
		default:
			t.Fatal("unexpected CI request")
		}
		return ciTestResponse(http.StatusOK, strings.NewReader(body)), nil
	}
	got, err := Read(ref, "fleet/fixture", contract.PublishingCILogsRequest{ExpectedHeadSha: sha, JobId: 7}, ciFixtureToken, do)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
	return got
}

func ciTestResponse(status int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(body)}
}

func ciWindowText(reply contract.PublishingCILogsReply, window *contract.PublishingCIWindow) string {
	if window == nil {
		return ""
	}
	return reply.Excerpt[window.StartByte:window.EndByte]
}

type ciShortReader struct{ io.Reader }

func (r ciShortReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(3, len(p))])
}

type ciInterruptedReader struct{ text string }

func (r ciInterruptedReader) Read(p []byte) (int, error) {
	return copy(p, r.text), io.ErrUnexpectedEOF
}

func str0(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
