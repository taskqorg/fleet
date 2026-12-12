package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"fleet/githubapp"
)

var githubReadRepositoryPermissions = [...]string{
	"metadata", "contents", "pull_requests", "checks", "actions", "statuses",
}

func validGitHubReadPermissions(permissions map[string]string) bool {
	expectedCount := len(githubReadRepositoryPermissions)
	if access, granted := permissions["organization_self_hosted_runners"]; granted {
		if access != "read" {
			return false
		}
		expectedCount++
	}
	if len(permissions) != expectedCount {
		return false
	}
	for _, permission := range githubReadRepositoryPermissions {
		if permissions[permission] != "read" {
			return false
		}
	}
	return true
}

type githubAppToken struct {
	Value       string            `json:"token"`
	ExpiresAt   time.Time         `json:"expires_at"`
	Permissions map[string]string `json:"permissions"`
}

type githubAppInstallation struct {
	credential *githubapp.Credential
	mu         sync.Mutex
	cached     *githubAppToken
	refresh    *githubAppRefresh
}

type githubAppRefresh struct {
	done    chan struct{}
	failure *answer
}

func (i *githubAppInstallation) invalidate(rejected *githubAppToken) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cached == rejected {
		i.cached = nil
	}
}

// A caller can leave while another caller is minting. Concurrent 401s
// invalidate only the token generation that each read actually carried.
func (i *githubAppInstallation) token(ctx context.Context, mint func() (*githubAppToken, *answer)) (*githubAppToken, *answer) {
	for {
		if ctx.Err() != nil {
			return nil, refusal(499, "error", "caller-cancelled", "the caller cancelled the GitHub read")
		}
		i.mu.Lock()
		if t := i.cached; t != nil && time.Until(t.ExpiresAt) > 2*time.Minute {
			i.mu.Unlock()
			return t, nil
		}
		if refresh := i.refresh; refresh != nil {
			i.mu.Unlock()
			select {
			case <-refresh.done:
				if refresh.failure == nil || refresh.failure.status == 499 {
					continue
				}
				failure := *refresh.failure
				return nil, &failure
			case <-ctx.Done():
				return nil, refusal(499, "error", "caller-cancelled", "the caller cancelled the GitHub read")
			}
		}
		refresh := &githubAppRefresh{done: make(chan struct{})}
		i.refresh = refresh
		i.mu.Unlock()

		t, failure := mint()
		i.mu.Lock()
		// The caller may add retry metadata to its answer. Waiters read this copy.
		if failure != nil {
			copy := *failure
			refresh.failure = &copy
		}
		i.cached = t
		close(refresh.done)
		i.refresh = nil
		i.mu.Unlock()
		return t, failure
	}
}

func (g *gateway) mintGitHubAppToken(ctx context.Context, p provider, i *githubAppInstallation, id string, at int64) (*githubAppToken, *answer) {
	const mintFailed = "github-app-mint-failed"
	jwt, err := i.credential.JWT(time.Now())
	if err != nil {
		return nil, githubAppFailure(id, at, 502, mintFailed, "Signing the GitHub App JWT failed")
	}
	// Ask GitHub for the installation's actual permissions. Requesting a reduced
	// set would let a misconfigured write App pass the equality check.
	url := p.BaseUrl + "/app/installations/" + i.credential.InstallationID + "/access_tokens"
	response, data, err := g.send(ctx, http.MethodPost, url, "", jwt, body{}, map[string]string{
		"Accept": "application/vnd.github+json", "User-Agent": "fleet-gateway", "X-GitHub-Api-Version": "2022-11-28",
	})
	switch {
	case ctx.Err() != nil:
		return nil, refusal(499, "error", "caller-cancelled", "the caller cancelled the GitHub read")
	case err != nil:
		return nil, githubAppFailure(id, at, 502, mintFailed, "GitHub did not return a complete installation token response")
	case response.StatusCode != http.StatusCreated:
		return nil, githubAppFailure(id, at, response.StatusCode, mintFailed, fmt.Sprintf("GitHub refused the installation token request with HTTP %d", response.StatusCode))
	}
	var t githubAppToken
	if json.Unmarshal(data, &t) != nil || t.Value == "" || strings.ContainsAny(t.Value, " \t\r\n") || !t.ExpiresAt.After(time.Now()) {
		return nil, githubAppFailure(id, at, 502, mintFailed, "GitHub returned an invalid or expired installation token")
	}
	if !validGitHubReadPermissions(t.Permissions) {
		return nil, githubAppFailure(id, at, 502, "github-app-permission-mismatch", "GitHub installation token permissions must include read access to actions, checks, contents, metadata, pull requests and commit statuses. The only additional permission allowed is organization self-hosted runners with read access.")
	}
	return &t, nil
}

func githubAppFailure(id string, at int64, status int, code, message string) *answer {
	a := refusal(502, "error", code, message)
	a.key, a.attemptedAt, a.problem, a.problemStatus = id, at, &message, status
	return a
}
