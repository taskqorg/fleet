package main

import (
	"strings"
	"testing"
)

// requirement: T-FLT-51 exposes the same repository-scoped ci_logs tool on both MCP servers.
// risk: a caller overrides the repository or selects a job without valid identity and head fences.
func TestCILogsMCPBoundary(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for name, call := range map[string]func(string, any, any) (any, error){
		"forge": forgeCall, "publishing": publishingCall,
	} {
		t.Run(name, func(t *testing.T) {
			for _, args := range []M{
				{"jobId": 1},
				{"jobId": 0, "expectedHeadSha": sha},
				{"jobId": 1.5, "expectedHeadSha": sha},
				{"jobId": "1", "expectedHeadSha": sha},
				{"jobId": 1, "expectedHeadSha": strings.ToUpper(sha)},
				{"jobId": 1, "expectedHeadSha": sha, "repo": "other/project"},
			} {
				if _, err := call("ci_logs", args, M{}); err == nil || !strings.HasPrefix(err.Error(), "ci_logs requires") {
					t.Fatalf("invalid arguments %v: %v", args, err)
				}
			}
			ctx := M{"repo": "invented/project", "repositories": "other/project", "branch": "fleet/fixture", "sessionBranch": "fleet/fixture", "prefix": "fleet", "readOnly": true}
			if _, err := call("ci_logs", M{"jobId": 1, "expectedHeadSha": sha}, ctx); err == nil || err.Error() != "publication authority unavailable" {
				t.Fatalf("ungranted repository: %v", err)
			}
			ctx["repositories"] = "invented/project"
			ctx["sessionBranch"] = "fleet/another-session"
			if _, err := call("ci_logs", M{"jobId": 1, "expectedHeadSha": sha}, ctx); err == nil || err.Error() != "ci_logs requires a granted execution branch" {
				t.Fatalf("another session's branch: %v", err)
			}
		})
	}
}
