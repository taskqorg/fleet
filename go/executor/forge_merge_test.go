package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The managed route must keep the exact head, CI, review and permission fences
// when the declared Lead Assistant target cannot read GitHub branch rules.
func TestGitHubDeclaredNoQueueMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const head = "8e2b58389701d06726bd716f568a0cef73d5476f"
	const ci = `{"__typename":"CheckRun","name":"check","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS"}`
	const review = `{"__typename":"StatusContext","context":"code-review","state":"SUCCESS"}`
	for _, tc := range []struct {
		name, project, checks, rules, rulesFail, merge, wantError    string
		oldCoordinator, denyWrite, stale, queueEnabled, queueUnknown bool
	}{
		{name: "declared", project: "lead-assistant", checks: ci + "," + review, merge: "mergePullRequest"},
		{name: "unknown policy", project: "another-project", checks: ci + "," + review, wantError: "merge queue policy unavailable"},
		{name: "ordinary 403 on branch rules", project: "another-project", checks: ci + "," + review, rulesFail: "Resource not accessible by integration", wantError: "merge queue policy unavailable"},
		// An undeclared private repository on a plan without rulesets stays fail-closed: nothing else would enforce CI.
		{name: "undeclared plan without rulesets", project: "another-project", checks: ci + "," + review, rulesFail: "Upgrade to GitHub Pro or make this repository public to enable this feature.", wantError: "merge queue policy unavailable"},
		{name: "queue", project: "another-project", checks: ci + "," + review, rules: `[{"type":"merge_queue"}]`, merge: "enqueuePullRequest"},
		{name: "declaration contradicted by GitHub", project: "lead-assistant", checks: ci + "," + review, queueEnabled: true, wantError: "has not confirmed the declared no-queue policy"},
		{name: "queue unreadable", project: "lead-assistant", checks: ci + "," + review, queueUnknown: true, wantError: "has not confirmed the declared no-queue policy"},
		{name: "failed CI", project: "lead-assistant", checks: strings.Replace(ci, "SUCCESS", "FAILURE", 1) + "," + review, wantError: "CI / check"},
		{name: "missing CI", project: "lead-assistant", checks: review, wantError: "CI / check"},
		{name: "missing review", project: "lead-assistant", checks: ci, wantError: "code-review"},
		{name: "unknown permission", project: "lead-assistant", checks: ci + "," + review, denyWrite: true, wantError: "forge-repository-push-unready"},
		{name: "coordinator without declaration", project: "lead-assistant", checks: ci + "," + review, oldCoordinator: true, wantError: "no-queue admission unavailable"},
		{name: "head moved", project: "lead-assistant", checks: ci + "," + review, stale: true, wantError: "head changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "taskqorg/lead-assistant"
			ctx := forgeContext{
				Provider: "github", Host: "github.com", Repo: repo, Repositories: repo,
				Base: "main", Branch: "fleet/invented", Number: 3, AutoMerge: true, MergeMethod: "squash",
				HostId: "fixture-host", ProjectId: tc.project, CommandId: "fixture-command", ExecutionId: "fixture-execution",
				Store: dir, Home: dir, CredentialHome: dir, Journal: t.TempDir(), SkipWorktreeHead: true,
			}
			admission := `{"ok":true,"mergeScopeChecked":true}`
			if !tc.oldCoordinator && tc.project == "lead-assistant" {
				admission = `{"ok":true,"mergeScopeChecked":true,"mergeQueuePolicy":"none"}`
			}
			ctx.checkMergePermission = func(rec contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
				if rec.HeadSha != head || rec.Repo != repo || rec.Branch != ctx.Branch || rec.Number != ctx.Number {
					t.Fatalf("unbound admission: %+v", rec)
				}
				return typedRaw[contract.PublishingHostRecordReply]([]byte(admission)), nil
			}
			push := `"push":true`
			if tc.denyWrite {
				push = ""
			}
			providerHead := head
			if tc.stale {
				providerHead = strings.Repeat("b", 40)
			}
			queue := "false"
			if tc.queueEnabled {
				queue = "true"
			}
			if tc.queueUnknown {
				queue = "null"
			}
			rules := "echo 'gh: HTTP 403' >&2; exit 1"
			if tc.rules != "" {
				rules = "echo '" + tc.rules + "'"
			}
			if tc.rulesFail != "" {
				rules = `echo '{"message":"` + tc.rulesFail + `","status":"403"}'; echo 'gh: ` + tc.rulesFail + ` (HTTP 403)' >&2; exit 1`
			}
			mutated := filepath.Join(ctx.Journal, "mutation")
			rulesRead := filepath.Join(ctx.Journal, "rules")
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "pr view "*) echo '{"id":"PR_fixture","number":3,"state":"OPEN","baseRefName":"main","headRefName":"fleet/invented","headRefOid":"%s","isCrossRepository":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","statusCheckRollup":[%s]}' ;;
  *"query=mutation"*)
    printf '%%s' "$*" > %q
    echo '{"data":{"%s":{"pullRequest":{"state":"MERGED","headRefOid":"%s"}}}}' ;;
  *"/rules/branches/main") : > %q; %s ;;
  *"repos/%s") echo '{"full_name":"%s","permissions":{%s}}' ;;
  *" user") echo '{"login":"invented-bot"}' ;;
  *" graphql "*) echo '{"data":{"repository":{"pullRequest":{"id":"PR_fixture","headRefOid":"%s","baseRefName":"main","isMergeQueueEnabled":%s}}}}' ;;
  *) exit 2 ;;
esac
`, providerHead, tc.checks, mutated, tc.merge, head, rulesRead, rules, repo, repo, push, head, queue)
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			result, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(head)})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %+v, %v", tc.wantError, result, err)
				}
				if _, err := os.Stat(mutated); !os.IsNotExist(err) {
					t.Fatalf("refusal reached a merge mutation: %v", err)
				}
			} else {
				args, readErr := os.ReadFile(mutated)
				if err != nil || readErr != nil || result["headSha"] != head || !strings.Contains(string(args), tc.merge) ||
					!strings.Contains(string(args), "expectedHeadOid:$head") || !strings.Contains(string(args), "head="+head) {
					t.Fatalf("wrong exact-head mutation: %+v, %v, %s, %v", result, err, args, readErr)
				}
				if tc.project == "lead-assistant" && (result["state"] != "MERGED" || result["autoMergeEnabled"] != false ||
					!strings.Contains(string(args), "method=SQUASH")) {
					t.Fatalf("wrong direct merge receipt: %+v, %s", result, args)
				}
			}
			if tc.project == "lead-assistant" {
				if _, err := os.Stat(rulesRead); !os.IsNotExist(err) {
					t.Fatalf("declared route read REST branch rules: %v", err)
				}
			}
		})
	}
}

// Exercise the native worker's journal and outbox with invented forge and coordinator replies.
func TestLegacyGitLabAutoMergeReceivesAdmission(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const glab = `#!/bin/sh
case "$*" in
  *"/labels?include_ancestor_groups=false&search=merge-queue") echo '[]' ;;
  *"/merge_requests/7/merge"*)
    case "$*" in
      *"--method PUT"*"sha=` + head + `") echo '{"iid":7,"state":"merged"}' ;;
      *) exit 2 ;;
    esac ;;
  *"/merge_requests/7")
    echo '{"iid":7,"state":"opened","target_branch":"main","source_branch":"fleet/invented","sha":"` + head + `","head_pipeline":{"status":"success","sha":"` + head + `"}}' ;;
  *"/statuses")
    echo '[{"name":"code-review","status":"success","sha":"` + head + `"}]' ;;
  *) exit 2 ;;
esac
`
	for name, body := range map[string]string{"glab": glab, "config.yml": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, problemCode, wantError string
		checked                      bool
	}{
		{name: "admitted", checked: true},
		{name: "held", checked: true, problemCode: "P-1", wantError: "merge is waiting for P-1"},
		{name: "unconfirmed", wantError: "Fleet merge permission preflight unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			ctx := forgeContext{
				Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project",
				Repositories: "gitlab.example.test/invented/project",
				Base:         "main", Branch: "fleet/invented", Number: 7, AutoMerge: true, MergeMethod: "squash",
				HostId: "fixture-host", ProjectId: "fixture-project", CommandId: "fixture-command", ExecutionId: "fixture-execution",
				Store: dir, Home: dir, CredentialHome: dir, Journal: filepath.Join(journalDir(db), "journal.sqlite"),
				SkipWorktreeHead: true, ReportPublishing: true,
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rec contract.PublishingHostRecord
				decoder := json.NewDecoder(r.Body)
				decoder.DisallowUnknownFields()
				if r.URL.Path != contract.RoutePublishingRecord.Path || decoder.Decode(&rec) != nil ||
					str0(rec.Action) != contract.ForgeMergeScopeCheck || rec.HeadSha != head ||
					rec.Branch != ctx.Branch || str0(rec.BaseBranch) != ctx.Base || rec.Number != ctx.Number {
					t.Errorf("unexpected admission request: %+v", rec)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{
					Ok: true, MergeScopeChecked: new(tc.checked), ProblemCode: optStr(tc.problemCode),
				})
			}))
			defer srv.Close()
			type result struct {
				value M
				err   error
			}
			done := make(chan result, 1)
			go func() {
				v, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(head)})
				done <- result{v, err}
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.After(5 * time.Second)
			for count(db, "outbox") == 0 {
				select {
				case r := <-done:
					t.Fatalf("merge ended before asking for admission: %v", r.err)
				case <-deadline:
					t.Fatal("executor did not journal merge admission")
				case <-ticker.C:
				}
			}
			if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if tc.wantError != "" {
				if got.err == nil || !strings.Contains(got.err.Error(), tc.wantError) {
					t.Fatalf("merge did not stop at preflight: %+v, %v", got.value, got.err)
				}
			} else if got.err != nil || got.value["requested"] != true || got.value["headSha"] != head {
				t.Fatalf("admitted GitLab merge did not reach the provider: %+v, %v", got.value, got.err)
			}
		})
	}
}

// Invented provider responses exercise the same host credential route used by
// readiness and merge. No network or real credential store is needed.
func TestForgeMergePermissionAdapters(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	for _, config := range []string{"hosts.yml", "config.yml"} {
		if err := os.WriteFile(filepath.Join(dir, config), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const gitHub = `
case "$*" in
  "auth token "*) exit 1 ;;
  *"query=mutation"*) %s; exit 1 ;;
  *" api "*) exit 2 ;;
  *" rules/branches/"*) exit 2 ;;
  *"repos/invented/project/rules/branches/main") echo '[{"type":"pull_request"}]' ;;
  *"repos/invented/project") echo '{"full_name":"invented/project","permissions":{"push":false}}' ;;
  *" user") echo '{"login":"invented-github-bot"}' ;;
  *" graphql "*) echo '{"data":{"repository":{"nameWithOwner":"invented/project","ref":{"branchProtectionRule":null,"refUpdateRule":null}}}}' ;;
  *) exit 2 ;;
esac
`
	const gitLab = `
case "$*" in
  "config get token "*) exit 1 ;;
  *"/labels?include_ancestor_groups=false&search=merge-queue") echo '[]' ;;
  *"/merge_requests/7/merge"*) printf 'HTTP/1.1 %d Refused\r\nContent-Length: 0\r\n\r\n'; exit 1 ;;
  *"/merge_requests/7") echo '{"iid":7,"web_url":"https://gitlab.example.test/invented/project/-/merge_requests/7","state":"opened","target_branch":"main","source_branch":"fleet/invented","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}' ;;
  *"projects/invented%%2Fproject") echo '{"path_with_namespace":"invented/project","permissions":{"project_access":{"access_level":30}}%s}' ;;
  *"repository/branches/main") echo '{"name":"main","protected":true,"can_push":false}' ;;
  *"protected_branches?per_page=100") echo '%s' ;;
  *"personal_access_tokens/self") echo '{"scopes":["%s"]}' ;;
  *" user") echo '{"id":17,"username":"invented-gitlab-bot"}' ;;
  *) exit 2 ;;
esac
`
	const maintainer = `[{"name":"main","merge_access_levels":[{"access_level":40}],"push_access_levels":[{"access_level":0}]}]`
	for _, provider := range []struct {
		name, host, cli, actor, rule string
	}{
		{"github", "github.com", "gh", "invented-github-bot", "write access"},
		{"gitlab", "gitlab.example.test", "glab", "invented-gitlab-bot", "Maintainer (40)"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			t.Setenv("FLEET_FORGE_REPOSITORIES", provider.host+"/invented/project")
			ref := contract.RepoRef{Provider: provider.name, Host: provider.host, Slug: "invented/project"}
			ctx := forgeContext{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Base: "main", Branch: "fleet/invented",
				Store: dir, Home: dir, CredentialHome: dir}
			remote := "https://" + ref.Host + "/" + ref.Slug
			repo := contract.ProjectRepo{Remote: &remote, Forge: &ref.Provider, Host: &ref.Host}
			write := func(status int, rules, tokenScope string) {
				t.Helper()
				mutation := fmt.Sprintf("echo 'HTTP %d: refused' >&2", status)
				if tokenScope == "throttle" {
					mutation = "echo 'HTTP 403: exceeded a secondary rate limit' >&2"
				}
				if tokenScope == "graphql-throttle" {
					mutation = `printf 'HTTP/1.1 200 OK\r\nX-RateLimit-Remaining: 0\r\n\r\n{"errors":[{"type":"RATE_LIMITED","message":"rate limit exceeded"}]}\n'`
				}
				body := fmt.Sprintf(gitHub, mutation)
				if provider.name == "gitlab" {
					body = fmt.Sprintf(gitLab, status, "", rules, tokenScope)
				}
				if err := os.WriteFile(filepath.Join(dir, provider.cli), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, status := range []int{401, 403, 502} {
				write(status, maintainer, "api")
				if got := forgeReadinessChecks(repo, "fixture-host")[0]; got.Status != contract.CheckStatusFailed ||
					!strings.Contains(str0(got.Reason), provider.actor) || !strings.Contains(str0(got.Reason), provider.rule) {
					t.Fatalf("readiness missed the actor's insufficient authority: %+v, %q", got, str0(got.Reason))
				}
				pr := pubView{NodeID: "invented", Number: 7, BaseRefName: "main", HeadRefOid: strings.Repeat("a", 40)}
				err := adapterFor(ref).requestMerge(ctx, &pr, "squash")
				if err == nil || contract.IsMergePermissionError(err.Error()) != (status != 502) {
					t.Fatalf("HTTP %d classification: %v", status, err)
				}
				if status != 502 && (!strings.Contains(err.Error(), provider.actor) || !strings.Contains(err.Error(), provider.rule)) {
					t.Fatalf("HTTP %d lost actor or branch rule: %v", status, err)
				}
			}
			if provider.name == "github" {
				for _, throttle := range []string{"throttle", "graphql-throttle"} {
					write(403, maintainer, throttle)
					err := adapterFor(ref).requestMerge(ctx, &pubView{NodeID: "invented", Number: 7,
						BaseRefName: "main", HeadRefOid: strings.Repeat("a", 40)}, "squash")
					if err == nil || err.Error() != "project-forge-provider-rate-limited" {
						t.Fatalf("%s misclassified: %v", throttle, err)
					}
				}
			}
			if provider.name == "gitlab" {
				ctx.Repositories, ctx.Journal = provider.host+"/invented/project", dir
				ctx.Number, ctx.HostId, ctx.CommandId, ctx.ProjectId = 7, "fixture-host", "fixture-command", "fixture-project"
				ctx.Branch = ""
				ctx.SkipWorktreeHead, ctx.AutoMerge, ctx.MergeMethod = true, true, "squash"
				ctx.checkMergePermission = func(rec contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
					if str0(rec.Action) != contract.ForgeMergeScopeCheck || str0(rec.BaseBranch) != "main" || rec.Number != 7 || rec.Branch != "fleet/invented" {
						t.Fatalf("unbound merge preflight: %+v", rec)
					}
					return contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true), ProblemCode: new("P-1")}, nil
				}
				_, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(strings.Repeat("a", 40))})
				if err == nil || !strings.Contains(err.Error(), "merge is waiting for P-1") {
					t.Fatalf("dispatched host job did not stop at the permission hold: %v", err)
				}
				ctx.checkMergePermission = func(contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
					return contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)}, nil
				}
				write(403, maintainer, "api")
				result, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(strings.Repeat("a", 40))})
				if err == nil || !contract.IsMergePermissionError(err.Error()) || result["branch"] != "fleet/invented" {
					t.Fatalf("number-only refusal lost the live branch: %+v, %v", result, err)
				}
				// An unresolved group exception cannot establish a refusal.
				write(401, `[{"name":"main","merge_access_levels":[{"group_id":8},{"access_level":40}],"push_access_levels":[]}]`, "api")
				if got := forgeReadinessChecks(repo, "fixture-host")[0]; got.Status != contract.CheckStatusUnknown ||
					!strings.Contains(str0(got.Reason), "eligibility") {
					t.Fatalf("unreadable group access was treated as definite: %q", str0(got.Reason))
				}
				// A wildcard grants this actor a more permissive role across pages.
				write(401, maintainer+"\n"+`[{"name":"m*","merge_access_levels":[{"access_level":30}],"push_access_levels":[]}]`, "api")
				if got := forgeReadinessChecks(repo, "fixture-host")[0]; got.Status != contract.CheckStatusOk {
					t.Fatalf("matching wildcard did not grant access: %q", str0(got.Reason))
				}
				write(401, `[{"name":"main","merge_access_levels":[{"access_level":30}],"push_access_levels":[]}]`, "read_api")
				if got := forgeReadinessChecks(repo, "fixture-host")[0]; got.Status != contract.CheckStatusFailed ||
					!strings.Contains(str0(got.Reason), "api write scope") {
					t.Fatalf("read-only GitLab token reported ready: %q", str0(got.Reason))
				}
			}
		})
	}
	t.Run("GitLab pipeline policy", func(t *testing.T) {
		remote, provider, host := "https://gitlab.example.test/invented/project", "gitlab", "gitlab.example.test"
		t.Setenv("FLEET_FORGE_REPOSITORIES", host+"/invented/project")
		repo := contract.ProjectRepo{Remote: &remote, Forge: &provider, Host: &host}
		for _, tc := range []struct {
			policy string
			want   contract.CheckStatus
		}{
			{`,"only_allow_merge_if_pipeline_succeeds":false,"allow_merge_on_skipped_pipeline":false`, contract.CheckStatusFailed},
			{`,"only_allow_merge_if_pipeline_succeeds":true,"allow_merge_on_skipped_pipeline":true`, contract.CheckStatusFailed},
			{`,"only_allow_merge_if_pipeline_succeeds":true,"allow_merge_on_skipped_pipeline":false`, contract.CheckStatusOk},
			{"", contract.CheckStatusUnknown},
		} {
			fixture := fmt.Sprintf(gitLab, 401, tc.policy, maintainer, "api")
			if err := os.WriteFile(filepath.Join(dir, "glab"), []byte("#!/bin/sh\n"+fixture), 0o700); err != nil {
				t.Fatal(err)
			}
			checks := forgeReadinessChecks(repo, "fixture-host")
			if len(checks) != 2 || checks[1].Check != "forge-pipeline" || checks[1].Status != tc.want {
				t.Fatalf("pipeline readiness for %s: %+v, want %s", tc.policy, checks, tc.want)
			}
		}
	})

}
