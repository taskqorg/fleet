package cidiagnostics

import (
	"errors"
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

func ciTestResponse(status int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(body)}
}
