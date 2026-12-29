package projectpublisher

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

// The workflow file may be any version that the base branch holds. Only a pull request that changes it itself is refused.
func rerunFollowsTheWorkflowOfMain(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	head, mergeBase, merged, changed := sha("a"), sha("b"), sha("c"), sha("d")
	number, project, repoID, branch, prefix, days := int64(7), "fleet", "main", "fleet/x", "fleet", int64(0)
	for _, c := range []struct{ name, atHead, state, reason string }{
		{"a merged version, whatever the old pin says", merged, "dispatched", "provider_acknowledged"},
		{"changed by the pull request", changed, "refused", "workflow_changed_by_pull_request"},
	} {
		repo := `{"id":1,"full_name":"` + Repo + `"}`
		pull := `{"number":7,"state":"open","head":{"sha":"` + head + `","ref":"fleet/x","repo":` + repo + `},"base":{"sha":"` + sha("e") + `","ref":"main","repo":` + repo + `}}`
		run := `{"id":9,"workflow_id":3,"run_number":5,"run_attempt":1,"event":"pull_request","head_branch":"fleet/x","head_sha":"` + head + `","path":".github/workflows/ci.yml",
			"status":"completed","conclusion":"cancelled","repository":` + repo + `,"head_repository":` + repo + `,"pull_requests":[` + pull + `]}`
		file := func(blob string) string { return `{"type":"file","sha":"` + blob + `"}` }
		replies := map[string]string{
			"/pulls/7": pull, "/actions/runs/9": run, "/actions/workflows/3": `{"id":3,"path":".github/workflows/ci.yml"}`,
			"/compare/main..." + head:                                                         `{"merge_base_commit":{"sha":"` + mergeBase + `"}}`,
			"/contents/.github/workflows/ci.yml?ref=" + mergeBase:                             file(merged),
			"/contents/.github/workflows/ci.yml?ref=" + head:                                  file(c.atHead),
			"/actions/runs/9/attempts/1/jobs?per_page=100":                                    `{"total_count":1,"jobs":[{"id":4,"name":"go","run_id":9,"head_sha":"` + head + `","status":"completed","conclusion":"cancelled"}]}`,
			"/actions/workflows/3/runs?event=pull_request&head_sha=" + head + "&per_page=100": `{"total_count":1,"workflow_runs":[` + run + `]}`,
			"/branches/fleet%2Fx":                                                             `{"name":"fleet/x","commit":{"sha":"` + head + `"}}`,
		}
		posted := ""
		do := func(r *http.Request) (*http.Response, error) {
			path := strings.TrimPrefix(r.URL.String(), apiOrigin+"/repos/"+Repo)
			body, status := replies[path], http.StatusOK
			if r.Method == http.MethodPost {
				posted, status = path, http.StatusCreated
			} else if body == "" {
				t.Errorf("%s: unexpected read %s", c.name, path)
				status = http.StatusNotFound
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		old := sha("f")
		got, _ := RecoverGitHubCI(context.Background(), contract.PublishingCommandPayload{ProjectId: project, RepoId: &repoID, Repo: Repo, Number: &number,
			Prefix: &prefix, Branch: &branch, BaseBranch: "main", ExpectedHeadSha: &head, StaleBaseDays: &days,
			CiRecovery: &contract.PublishingCICommand{RunId: 9, Attempt: 1, Policy: contract.PublishingCIRerunPolicy{RepoId: repoID,
				Workflow: ".github/workflows/ci.yml", WorkflowBlobSha: &old, RequiredJobs: []string{"go"}}}},
			"token", do, func(name string) string { return name }, func([]contract.PublishingCIFailedJob) bool { return true })
		if string(got.State) != c.state || got.Reason != c.reason || (posted == "/actions/runs/9/rerun") != (c.state == "dispatched") {
			t.Errorf("%s: %s %s, posted %q", c.name, got.State, got.Reason, posted)
		}
	}
}
