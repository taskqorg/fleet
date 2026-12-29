package projectpublisher

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A short provider fault must not read as a revoked App, which stops publishing; a 401 on the App JWT or a token is a refusal.
func faultIsNotRefusal(t *testing.T) {
	for _, m := range []string{"publisher-provider-unavailable", "publisher-provider-rate-limited", "publisher-provider-reply-invalid",
		"publisher-provider-http-408", "publisher-provider-http-429", "publisher-provider-http-503"} {
		if !transientProviderError(errors.New(m)) {
			t.Errorf("%s must be inconclusive", m)
		}
	}
	for _, m := range []string{"publisher-provider-http-401", "publisher-provider-http-404"} {
		if transientProviderError(errors.New(m)) {
			t.Errorf("%s must not be inconclusive", m)
		}
	}
	if got := refusalOr(errors.New("publisher-provider-http-401"), "publisher-app-identity-unverified"); got.Error() != "publisher-installation-binding-unverified" {
		t.Errorf("401 = %v, want the refusal reason", got)
	}
	if got := refusalOr(errors.New("publisher-provider-http-503"), "publisher-repository-token-unverified"); got.Error() != "publisher-provider-http-503" {
		t.Errorf("503 = %v, want the transient reason kept", got)
	}
	if got := refusalOr(nil, "publisher-app-identity-unverified"); got.Error() != "publisher-app-identity-unverified" {
		t.Errorf("mismatch = %v, want the unverified reason", got)
	}
	if !InconclusiveReason("publisher-provider-rate-limited") || InconclusiveReason("publisher-app-visibility-unverified") {
		t.Error("InconclusiveReason misclassifies")
	}
	// The publisher asks once, for Fleet's repository alone, and refuses a token that opens anything else.
	fleet, other := fmt.Sprintf(`{"id":%d,"full_name":%q}`, RepoID, Repo), `{"id":7,"full_name":"invented/other"}`
	for _, c := range []struct {
		status             int
		repositories, want string
	}{
		{201, `[` + fleet + `]`, ""},
		{201, `[` + fleet + `,` + other + `]`, "publisher-repository-scope-unverified"},
		{201, `[` + other + `]`, "publisher-repository-scope-unverified"},
		{201, `null`, "publisher-repository-scope-unverified"},
		{422, `null`, "publisher-repository-token-unverified"},
		{502, `null`, "publisher-provider-http-502"},
	} {
		now, calls := time.Now(), 0
		i := installation{id: 9, do: func(r *http.Request) (*http.Response, error) {
			var asked struct {
				Repositories []int64 `json:"repository_ids"`
			}
			if calls++; json.NewDecoder(r.Body).Decode(&asked) != nil || fmt.Sprint(asked.Repositories) != fmt.Sprint([]int64{RepoID}) {
				t.Errorf("asked for the repositories %v", asked.Repositories)
			}
			body := fmt.Sprintf(`{"token":"invented","expires_at":%q,"permissions":{"contents":"write"},"repositories":%s}`, now.Add(time.Hour).Format(time.RFC3339), c.repositories)
			return &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}}
		reason := ""
		issued, err := i.mint(t.Context(), "invented", now, map[string]string{"contents": "write"})
		if err != nil {
			reason = err.Error()
		}
		if reason != c.want || (issued.value == "") != (c.want != "") || calls != 1 {
			t.Errorf("HTTP %d with %s: %q after %d calls, want %q", c.status, c.repositories, reason, calls, c.want)
		}
	}
}
