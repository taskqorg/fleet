package cidiagnostics

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"fleet/contract"
)

// requirement: T-FLT-140 reports missing traces and scan cuts explicitly, with bounded sanitized evidence.
// risk: workers mistake a transport failure for a complete tail or a cut leaks a credential.
func TestCILogsPartialTraceAndRedaction(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		got := readCIFixture(t, "gitlab", http.StatusNotFound, strings.NewReader(ciFixtureToken), "")
		if got.ScanStatus != "missing" || got.Tail != nil || got.Excerpt != "" || !got.Truncated || str0(got.Stage) != "test" {
			t.Fatal("missing trace lost the stage or claimed log coverage")
		}
	})
	t.Run("small reads and window cuts", func(t *testing.T) {
		const tokenCut = 11
		secret := ciFixtureToken[:tokenCut] + "\x1b[31m\n\t" + ciFixtureToken[tokenCut:]
		trace := "panic: boundary failure\n" + strings.Repeat("x", 760) + secret + "\n" +
			strings.Repeat("x", 12000) + " error[E0425]: marker inside oversized line\n" +
			strings.Repeat("é", 2039) + ciFixtureToken + " final\n"
		got := readCIFixture(t, "gitlab", http.StatusOK, ciShortReader{strings.NewReader(trace)}, "")
		if !got.Truncated || got.ScanStatus != "complete" || len(got.Windows) == 0 || !utf8.ValidString(got.Excerpt) ||
			!strings.Contains(got.Excerpt, "marker inside oversized line") || !strings.HasSuffix(ciWindowText(got, got.Tail), "[REDACTED] final\n") ||
			strings.Contains(got.Excerpt, ciFixtureToken[:tokenCut]) || strings.Contains(got.Excerpt, ciFixtureToken[tokenCut:]) {
			t.Fatal("oversized line, chunk redaction, UTF-8 or window cut failed")
		}
	})
	t.Run("interrupted after credential prefix and partial control", func(t *testing.T) {
		got := readCIFixture(t, "gitlab", http.StatusOK, ciInterruptedReader{"last observed line\npanic: " + ciFixtureToken[:12] + "\x1b[3"}, "")
		if got.ScanStatus != "interrupted" || !got.Truncated || got.Tail == nil ||
			strings.Contains(got.Excerpt, ciFixtureToken[:12]) || !strings.Contains(got.Excerpt, "panic: [REDACTED]") {
			t.Fatalf("interrupted scan retained unsafe text or claimed EOF: %s", enc(got))
		}
	})
	t.Run("scan cap and cut credential", func(t *testing.T) {
		prefix := " final observed part: " + ciFixtureToken[:8]
		raw := strings.Repeat("x", ciLogScanLimit-len(prefix)) + prefix + ciFixtureToken[8:] + " unread bytes"
		log := strings.NewReader(raw)
		got := readCIFixture(t, "gitlab", http.StatusOK, log, "")
		if got.ScanStatus != "scan_limit" || !got.Truncated || got.ScannedBytes != ciLogScanLimit ||
			log.Len() != len(raw)-(ciLogScanLimit+1) || strings.Contains(got.Excerpt, ciFixtureToken[:8]) ||
			!strings.HasSuffix(ciWindowText(got, got.Tail), "[REDACTED]") {
			t.Fatal("read cap, cut redaction or available tail was incorrect")
		}
	})
	t.Run("encoded payload", func(t *testing.T) {
		rows := strings.Repeat("panic: "+strings.Repeat("\\\"", 300)+"\nline\nline\nline\n", 40)
		got := readCIFixture(t, "gitlab", http.StatusOK, strings.NewReader(rows+"tail end\n"), "")
		if len(enc(got)) > ciLogLimit || !got.Truncated || got.OmittedWindows == 0 ||
			!strings.HasSuffix(ciWindowText(got, got.Tail), "tail end\n") || len(got.Windows) < 2 {
			t.Fatalf("encoded reply budget lost tail or windows: bytes=%d windows=%d", len(enc(got)), len(got.Windows))
		}
	})
}

// requirement: T-FLT-140 never follows a cross-origin or second redirect and suppresses provider errors.
// risk: a trace redirect reaches an unauthorized origin or leaks provider credentials through an error.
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
