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
		{name: "unconfirmed", wantError: "coordinator answered mergeScopeChecked:false"},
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
				for name, reply := range map[string]contract.PublishingHostRecordReply{
					"ok:false":                  {Ok: false, MergeScopeChecked: new(true)},
					"omitted mergeScopeChecked": {Ok: true},
					"mergeScopeChecked:false":   {Ok: true, MergeScopeChecked: new(false)},
				} {
					reply := reply
					ctx.checkMergePermission = func(contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
						return reply, nil
					}
					_, err := executePublishingAction(ctx, "request_merge", publishingArgs{ExpectedHeadSha: new(strings.Repeat("a", 40))})
					if err == nil || !strings.Contains(err.Error(), "preflight unavailable") || !strings.Contains(err.Error(), name) {
						t.Fatalf("%s reply did not stop with its cause: %v", name, err)
					}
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

// A merge preflight whose acknowledgment has not settled must stop before the provider call and name the cause;
// a retry of the same request and head waits for its new journalled row, so one admission reaches the provider once.
func TestMergePreflightTimeoutThenReconciledRetry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mergeLog := filepath.Join(dir, "merge.log")
	glab := `#!/bin/sh
case "$*" in
  *"/labels?include_ancestor_groups=false&search=merge-queue") echo '[]' ;;
  *"/merge_requests/7/merge"*)
    echo merge >> ` + mergeLog + `
    case "$*" in
      *"--method PUT"*"sha=` + head + `") echo '{"iid":7,"state":"merged"}' ;;
      *) exit 2 ;;
    esac ;;
  *"/merge_requests/7")
    echo '{"iid":7,"state":"opened","web_url":"https://gitlab.example.test/invented/project/-/merge_requests/7","target_branch":"main","source_branch":"fleet/invented","sha":"` + head + `","head_pipeline":{"status":"success","sha":"` + head + `"}}' ;;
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
	merges := func() int {
		b, _ := os.ReadFile(mergeLog)
		return strings.Count(string(b), "merge")
	}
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
	args := publishingArgs{ExpectedHeadSha: new(head), RequestId: new("invented-request")}
	prev, prevSecond := mergeScopeAckWaitSeconds, replyWaitSecond
	defer func() { mergeScopeAckWaitSeconds, replyWaitSecond = prev, prevSecond }()
	replyWaitSecond = 250 * time.Millisecond // a one-second acknowledgment window passes without waiting a second

	mergeScopeAckWaitSeconds = 1
	if _, err := executePublishingAction(ctx, "request_merge", args); err == nil ||
		!strings.Contains(err.Error(), "Fleet merge permission preflight unavailable") ||
		!strings.Contains(err.Error(), "no coordinator acknowledgment within 1s") {
		t.Fatalf("an unsettled acknowledgment did not stop with its cause: %v", err)
	}
	if n := merges(); n != 0 {
		t.Fatalf("provider merge ran without an acknowledgment: %d", n)
	}
	if n := count(db, "outbox"); n != 1 {
		t.Fatalf("first attempt journalled %d rows", n)
	}
	pendingMergeScopeKey := func() string {
		var count int
		var body string
		if err := db.QueryRow("SELECT count(*), coalesce(max(body), '') FROM outbox WHERE route=?",
			contract.RoutePublishingRecord.Path).Scan(&count, &body); err != nil {
			t.Fatalf("read pending merge preflight: %v", err)
		}
		if count == 0 {
			return ""
		}
		if count != 1 {
			t.Fatalf("expected one pending publishing record, got %d", count)
		}
		var record contract.PublishingHostRecord
		if err := json.Unmarshal([]byte(body), &record); err != nil {
			t.Fatalf("decode pending merge preflight: %v", err)
		}
		if str0(record.Action) != contract.ForgeMergeScopeCheck || str0(record.CommandId) != ctx.CommandId ||
			str0(record.RequestId) != *args.RequestId || str0(record.ProjectId) != ctx.ProjectId ||
			record.Provider != ctx.Provider || record.Host != ctx.Host || record.Repo != ctx.Repo ||
			record.Number != int64(ctx.Number) || record.Branch != ctx.Branch ||
			str0(record.BaseBranch) != ctx.Base || record.HeadSha != head || str0(record.AgentToolKey) == "" {
			t.Fatalf("unexpected pending merge preflight: %+v", record)
		}
		return *record.AgentToolKey
	}
	firstKey := pendingMergeScopeKey()
	if firstKey == "" {
		t.Fatal("first attempt did not journal a merge preflight")
	}

	mergeScopeAckWaitSeconds = 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)})
	}))
	defer srv.Close()
	done := make(chan error, 1)
	retryExited := make(chan struct{})
	go func() {
		defer close(retryExited)
		_, err := executePublishingAction(ctx, "request_merge", args)
		done <- err
	}()
	defer func() { <-retryExited }()
	// The old request can still be the only row while the retry reads the provider.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(time.Duration(mergeScopeAckWaitSeconds) * replyWaitSecond)
	defer deadline.Stop()
	for key := pendingMergeScopeKey(); key == "" || key == firstKey; key = pendingMergeScopeKey() {
		select {
		case err := <-done:
			t.Fatalf("retry completed before journalling a new merge preflight: %v", err)
		case <-deadline.C:
			t.Fatal("retry did not journal a new merge preflight")
		case <-ticker.C:
		}
	}
	if n := count(db, "outbox"); n != 1 {
		t.Fatalf("retry queued a second acknowledgment: %d rows", n)
	}
	if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("reconciled retry did not merge: %v", err)
	}
	if n := merges(); n != 1 {
		t.Fatalf("provider merge ran %d times", n)
	}

	// An answered acknowledgment is spent: the next call asks again and the coordinator's duplicate-admission refusal holds.
	if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil { // the first call's own receipt
		t.Fatal(err)
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Merge request was already admitted"}`, http.StatusConflict)
	})
	mergeScopeAckWaitSeconds = 20
	again := make(chan error, 1)
	go func() {
		_, err := executePublishingAction(ctx, "request_merge", args)
		again <- err
	}()
	for i := 0; i < 400 && count(db, "outbox") == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if n := count(db, "outbox"); n != 1 {
		t.Fatalf("an answered acknowledgment was reused instead of asked again: %d rows", n)
	}
	if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
		t.Fatal(err)
	}
	if err := <-again; err == nil || !strings.Contains(err.Error(), "coordinator answered with an error") {
		t.Fatalf("a refused repeat admission did not stop with its cause: %v", err)
	}
	if n := merges(); n != 1 {
		t.Fatalf("provider merge ran again after a refused admission: %d", n)
	}
	// An acknowledgment completed only after the deadline cannot admit a provider mutation.
	mergeScopeAckWaitSeconds = 1
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(replyWaitSecond * 6 / 5) // past the one-second window
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)})
	})
	late := make(chan error, 1)
	go func() { _, err := executePublishingAction(ctx, "request_merge", args); late <- err }()
	for i := 0; i < 400 && count(db, "outbox") == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
		t.Fatal(err)
	}
	if err := <-late; err == nil || !strings.Contains(err.Error(), "no coordinator acknowledgment within 1s") {
		t.Fatalf("late admission did not time out: %v", err)
	}
	if n := merges(); n != 1 {
		t.Fatalf("late admission called provider: %d", n)
	}
	// A positive stored final read observed after the deadline is never admission.
	previousClock := mergeScopeNow
	defer func() { mergeScopeNow = previousClock }()
	baseTime, calls := time.Now(), 0
	mergeScopeNow = func() time.Time {
		calls++
		if calls == 1 {
			return baseTime
		}
		return baseTime.Add(2 * replyWaitSecond)
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)})
	})
	result := make(chan error, 1)
	go func() { _, err := executePublishingAction(ctx, "request_merge", args); result <- err }()
	for i := 0; i < 400 && count(db, "outbox") == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "response arrived after deadline") {
		t.Fatalf("late positive reply accepted: %v", err)
	}
	if n := merges(); n != 1 {
		t.Fatalf("late positive reply mutated provider: %d", n)
	}
	mergeScopeNow = previousClock
	t.Run("lost committed acknowledgement", func(t *testing.T) {
		const requestID = "invented-lost-ack"
		lostArgs := publishingArgs{ExpectedHeadSha: new(head), RequestId: new(requestID)}
		received := make(chan contract.PublishingHostRecord, 2)
		gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var record contract.PublishingHostRecord
			if err := json.NewDecoder(r.Body).Decode(&record); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(received) == 0 {
				received <- record
				// Model the coordinator's already-committed admission by
				// closing the client connection without a receipt.
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
				return
			}
			received <- record
			http.Error(w, `{"message":"Merge request was already admitted. Inspect exact-head status before retry"}`, http.StatusConflict)
		}))
		defer gate.Close()
		attempt := func(seconds int, lost bool) error {
			t.Helper()
			currentBody := func() string {
				var body string
				if err := db.QueryRow("SELECT COALESCE((SELECT body FROM outbox ORDER BY rowid DESC LIMIT 1), '')").Scan(&body); err != nil {
					t.Fatal(err)
				}
				return body
			}
			previous := currentBody()
			mergeScopeAckWaitSeconds = seconds
			finished := make(chan error, 1)
			go func() {
				_, err := executePublishingAction(ctx, "request_merge", lostArgs)
				finished <- err
			}()
			deadline := time.Now().Add(5 * time.Second) // only a bound on the journal write, not the reply window
			for body := currentBody(); body == "" || body == previous; body = currentBody() {
				if time.Now().After(deadline) {
					t.Fatal("merge preflight was not journalled")
				}
				time.Sleep(5 * time.Millisecond)
			}
			flushErr := flush(db, gate.URL, "invented-token", ctx.HostId)
			mergeErr := <-finished
			if lost && (flushErr == nil || !strings.HasSuffix(flushErr.Error(), ": EOF")) || !lost && flushErr != nil {
				t.Fatalf("outbox delivery returned %v, lost reply = %v", flushErr, lost)
			}
			return mergeErr
		}
		before := merges()
		if err := attempt(1, true); err == nil || !strings.Contains(err.Error(), "project-delivery-unconfirmed") ||
			!strings.Contains(err.Error(), "no coordinator acknowledgment") {
			t.Fatalf("lost reply did not leave a merge unconfirmed: %v", err)
		}
		var staleRow outboxRow
		if err := scanOutbox(db, func(r outboxRow) { staleRow = r }); err != nil || staleRow.n == 0 {
			t.Fatalf("cannot read the unconfirmed preflight: %+v, %v", staleRow, err)
		}
		// Expire the coordinator backoff of the lost reply instead of waiting its two seconds out.
		holdMu.Lock()
		if h, ok := holds[staleRow.retryKey()]; ok {
			h.nextAt = 0
		}
		holdMu.Unlock()
		stopMu.Lock()
		if s := stops[db]; s != nil {
			s.until = 0
		}
		stopMu.Unlock()
		if stoppedUntil(db) || retryWaiting(staleRow.retryKey()) {
			t.Fatal("coordinator backoff did not expire")
		}
		if err := attempt(5, false); err == nil || !strings.Contains(err.Error(), "project-delivery-unconfirmed") ||
			!strings.Contains(err.Error(), "Inspect exact-head status before retry") {
			t.Fatalf("duplicate admission did not require readback: %v", err)
		}
		if len(received) != 2 {
			t.Fatalf("received %d preflights, want two", len(received))
		}
		first, replay := <-received, <-received
		if str0(first.Action) != contract.ForgeMergeScopeCheck || str0(replay.Action) != contract.ForgeMergeScopeCheck ||
			str0(first.CommandId) != ctx.CommandId || str0(replay.CommandId) != ctx.CommandId ||
			str0(first.RequestId) != requestID || str0(replay.RequestId) != requestID ||
			first.HeadSha != head || replay.HeadSha != head {
			t.Fatalf("preflights did not keep command, request, and exact head: %+v, %+v", first, replay)
		}
		status, err := executePublishingAction(ctx, "status", publishingArgs{ExpectedHeadSha: new(head)})
		if err != nil || status["state"] != "OPEN" || status["headMatchesExpected"] != true {
			t.Fatalf("exact-head readback = %+v, %v; want open and matching", status, err)
		}
		if n := merges(); n != before {
			t.Fatalf("lost-ack attempt, replay or readback invoked merge: before=%d after=%d", before, n)
		}
		t.Log("lost reply and same-command replay stayed unconfirmed; status read OPEN at the expected head with zero merge calls")
		if err := flush(db, srv.URL, "invented-token", ctx.HostId); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMergePreflightLateSenderKeepsReplacementRow(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	oldBody := `{"agentToolKey":"old","action":"merge_scope_check"}`
	newBody := `{"agentToolKey":"new","action":"merge_scope_check"}`
	if _, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", contract.RoutePublishingRecord.Path, oldBody); err != nil {
		t.Fatal(err)
	}
	var oldID int64
	if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(contract.PublishingHostRecordReply{Ok: true, MergeScopeChecked: new(true)})
	}))
	defer srv.Close()
	done := make(chan error, 1)
	go func() { done <- flush(db, srv.URL, "invented-token", "fixture-host") }()
	<-started
	if _, err := db.Exec("DELETE FROM outbox WHERE rowid=?", oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", contract.RoutePublishingRecord.Path, newBody); err != nil {
		t.Fatal(err)
	}
	var newID int64
	if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&newID); err != nil {
		t.Fatal(err)
	}
	if newID != oldID {
		t.Fatalf("fixture did not reuse rowid: %d != %d", newID, oldID)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var actual string
	if err := db.QueryRow("SELECT body FROM outbox WHERE rowid=?", newID).Scan(&actual); err != nil || actual != newBody {
		t.Fatalf("replacement lost: %q %v", actual, err)
	}
}

func TestMergePreflightDeadlineIsStrict(t *testing.T) {
	deadline := time.Now()
	if !mergeScopeInTime(deadline.Add(-time.Nanosecond), deadline) || mergeScopeInTime(deadline, deadline) || mergeScopeInTime(deadline.Add(time.Nanosecond), deadline) {
		t.Fatal("admission deadline must be exclusive")
	}
}

func TestMergePreflightLateFailureKeepsReplacementRetryState(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	oldBody := `{"agentToolKey":"old","action":"merge_scope_check"}`
	newBody := `{"agentToolKey":"new","action":"merge_scope_check"}`
	if _, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", contract.RoutePublishingRecord.Path, oldBody); err != nil {
		t.Fatal(err)
	}
	var oldID int64
	if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		http.Error(w, "old request failed", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	done := make(chan error, 1)
	go func() { done <- flush(db, srv.URL, "invented-token", "fixture-host") }()
	<-started
	if _, err := db.Exec("DELETE FROM outbox WHERE rowid=?", oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", contract.RoutePublishingRecord.Path, newBody); err != nil {
		t.Fatal(err)
	}
	var newID int64
	if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&newID); err != nil || newID != oldID {
		t.Fatalf("fixture rowid: %d %v", newID, err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("old failure broke flush: %v", err)
	}
	var actual string
	var attempts int
	if err := db.QueryRow("SELECT body,attempts FROM outbox WHERE rowid=?", newID).Scan(&actual, &attempts); err != nil || actual != newBody || attempts != 0 {
		t.Fatalf("replacement corrupted: %q attempts=%d err=%v", actual, attempts, err)
	}
}

// The old preflight can leave after the scan while its lane is still waiting to
// load bodies. A replacement with the same SQLite rowid belongs to a new scan.
func TestMergePreflightReplacementBeforeBodyLoad(t *testing.T) {
	for _, tc := range []struct{ name, route string }{
		{"different endpoint", contract.RouteReceipts.Path},
		{"same endpoint different execution", contract.RoutePublishingRecord.Path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			const prefix = "pub:fixture:merge-scope:test"
			const old = `{"agentToolKey":"pub:fixture:merge-scope:test:old","executionId":"old-execution","action":"merge_scope_check"}`
			const replacement = `{"agentToolKey":"pub:fixture:merge-scope:test:new","executionId":"different-execution","action":"merge_scope_check"}`
			if err := journalOnce(db, prefix+":old", old, contract.RoutePublishingRecord.Path, ""); err != nil {
				t.Fatal(err)
			}
			var claimed []outboxRow
			if err := scanOutbox(db, func(row outboxRow) { claimed = append(claimed, row) }); err != nil {
				t.Fatal(err)
			}
			if len(claimed) != 1 {
				t.Fatalf("claimed %d rows, want one", len(claimed))
			}
			if err := dropMergeScopeAcks(db, prefix, contract.PublishingHostRecord{CommandId: new("fixture")}); err != nil {
				t.Fatal(err)
			}
			if err := journalOnce(db, prefix+":new", replacement, tc.route, ""); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&id); err != nil || id != claimed[0].n {
				t.Fatalf("replacement did not reuse claimed rowid: %d, %v", id, err)
			}
			sent := make(chan string, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent <- r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()
			pass := outboxPass{db: db, url: srv.URL, token: "invented-token", host: "fixture-host", routes: map[string]bool{}}
			if err := pass.lane(claimed); err != nil {
				t.Fatal(err)
			}
			select {
			case path := <-sent:
				t.Fatalf("stale lane sent the replacement via %q instead of yielding", path)
			default:
			}
			if err := flush(db, srv.URL, "invented-token", "fixture-host"); err != nil {
				t.Fatal(err)
			}
			select {
			case path := <-sent:
				if path != tc.route {
					t.Fatalf("fresh lane sent to %q, want %q", path, tc.route)
				}
			default:
				t.Fatal("fresh lane did not send the replacement")
			}
			if n := count(db, "outbox"); n != 0 {
				t.Fatalf("replacement remained in outbox after acknowledgement: %d", n)
			}
		})
	}
}

func TestMergePreflightCleanupKeepsEnqueuePaired(t *testing.T) {
	const prefix = "pub:fixture:merge-scope:paired"
	const oldKey, replacementKey = prefix + ":old", prefix + ":new"
	const old = `{"agentToolKey":"pub:fixture:merge-scope:paired:old","action":"merge_scope_check"}`
	const replacement = `{"agentToolKey":"pub:fixture:merge-scope:paired:new","action":"merge_scope_check"}`
	for _, mode := range []string{"at delete boundary", "parallel journal writer"} {
		t.Run(mode, func(t *testing.T) {
			db := journal(t)
			defer db.Close()
			route := contract.RoutePublishingRecord.Path
			if err := journalOnce(db, oldKey, old, route, ""); err != nil {
				t.Fatal(err)
			}

			if mode == "at delete boundary" {
				// Model an enqueue between the old cleanup's outbox and delegation
				// writes, without depending on which SQLite connection wins a lock.
				if _, err := db.Exec(`CREATE TRIGGER enqueue_during_cleanup AFTER DELETE ON outbox
					WHEN json_extract(OLD.body,'$.agentToolKey') = 'pub:fixture:merge-scope:paired:old' BEGIN
						INSERT INTO delegation_requests(id,body) VALUES(
							'pub:fixture:merge-scope:paired:new','{"agentToolKey":"pub:fixture:merge-scope:paired:new","action":"merge_scope_check"}');
						INSERT INTO outbox(route,body) VALUES(
							OLD.route,'{"agentToolKey":"pub:fixture:merge-scope:paired:new","action":"merge_scope_check"}');
					END`); err != nil {
					t.Fatal(err)
				}
				if err := dropMergeScopeAcks(db, prefix, contract.PublishingHostRecord{CommandId: new("fixture")}); err != nil {
					t.Fatal(err)
				}
			} else {
				writer, err := openJournal(filepath.Join(journalDir(db), "journal.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
				start := make(chan struct{})
				done := make(chan error, 2)
				go func() {
					<-start
					done <- dropMergeScopeAcks(db, prefix, contract.PublishingHostRecord{CommandId: new("fixture")})
				}()
				go func() { <-start; done <- journalOnce(writer, replacementKey, replacement, route, "") }()
				close(start)
				for range 2 {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			}
			var requests, queued int
			if err := db.QueryRow(`SELECT
				(SELECT count(*) FROM delegation_requests WHERE id=?),
				(SELECT count(*) FROM outbox WHERE route=? AND body=?)`, replacementKey, route, replacement).Scan(&requests, &queued); err != nil {
				t.Fatal(err)
			}
			if requests != queued || mode == "at delete boundary" && queued != 1 {
				t.Fatalf("new preflight orphaned: %d reply destinations, %d pending deliveries", requests, queued)
			}
			if err := db.QueryRow(`SELECT
				(SELECT count(*) FROM delegation_requests WHERE id=?),
				(SELECT count(*) FROM outbox WHERE route=? AND body=?)`, oldKey, route, old).Scan(&requests, &queued); err != nil {
				t.Fatal(err)
			}
			if requests != 0 || queued != 0 {
				t.Fatalf("earlier preflight retained: %d reply destinations, %d pending deliveries", requests, queued)
			}
		})
	}
}

func TestMergePreflightCleansQueuedLegacyAcknowledgment(t *testing.T) {
	db := journal(t)
	defer db.Close()

	ctx := forgeContext{
		HostId: "fixture-host", CommandId: "fixture-command", ProjectId: "fixture-project", ExecutionId: "fixture-execution",
		Journal: filepath.Join(journalDir(db), "journal.sqlite"),
	}
	ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.test", Slug: "invented/repo"}
	pr := pubView{Number: 7, HeadRefName: "fleet/invented", BaseRefName: "main", HeadRefOid: strings.Repeat("a", 40)}
	record := contract.PublishingHostRecord{
		HostId: ctx.HostId, CommandId: &ctx.CommandId, ProjectId: &ctx.ProjectId, ExecutionId: &ctx.ExecutionId,
		Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Kind: "merge_request", Branch: pr.HeadRefName,
		BaseBranch: &pr.BaseRefName, HeadSha: pr.HeadRefOid, Number: pr.Number, RequestId: new("invented-request"),
		Action: new(contract.ForgeMergeScopeCheck), Result: json.RawMessage(`{"observedAt":"2026-12-18T00:00:00Z"}`),
	}
	route := contract.RoutePublishingRecord.Path
	insert := func(rec contract.PublishingHostRecord, route string) (string, string) {
		t.Helper()
		key := "pub:" + str0(rec.CommandId) + ":" + newID()
		rec.AgentToolKey = &key
		body := enc(rec)
		if err := journalOnce(db, key, body, route, ""); err != nil {
			t.Fatal(err)
		}
		return key, body
	}
	oldKey, oldBody := insert(record, route)
	sameRepo := record
	sameRepo.Repo = "INVENTED/REPO"
	oldCasedKey, oldCasedBody := insert(sameRepo, route)
	controls := []struct {
		name, route string
		edit        func(*contract.PublishingHostRecord)
	}{
		{"different command", route, func(r *contract.PublishingHostRecord) { r.CommandId = new("fixture-command-other") }},
		{"different action", route, func(r *contract.PublishingHostRecord) { r.Action = new("record_code_review") }},
		{"different request", route, func(r *contract.PublishingHostRecord) { r.RequestId = new("other-request") }},
		{"different exact head", route, func(r *contract.PublishingHostRecord) { r.HeadSha = strings.Repeat("b", 40) }},
		{"different change number", route, func(r *contract.PublishingHostRecord) { r.Number++ }},
		{"different base", route, func(r *contract.PublishingHostRecord) { r.BaseBranch = new("stable") }},
		{"different repository", route, func(r *contract.PublishingHostRecord) { r.Repo = "invented/other" }},
		{"different route", contract.RouteReceipts.Path, func(*contract.PublishingHostRecord) {}},
	}
	type queued struct{ name, key, route, body string }
	var survivors []queued
	for _, control := range controls {
		rec := record
		control.edit(&rec)
		key, body := insert(rec, control.route)
		survivors = append(survivors, queued{control.name, key, control.route, body})
	}
	previousWait := mergeScopeAckWaitSeconds
	mergeScopeAckWaitSeconds = 0
	defer func() { mergeScopeAckWaitSeconds = previousWait }()
	if _, cause := journalPublishingAck(ctx, ref, gitlabAdapter{}, contract.ForgeMergeScopeCheck, pr, *record.RequestId, nil, nil); !strings.Contains(cause, "no coordinator acknowledgment") {
		t.Fatalf("replacement could not queue: %s", cause)
	}
	check := func(row queued, want int) {
		t.Helper()
		var replies, deliveries int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM delegation_requests WHERE id=?),
			(SELECT count(*) FROM outbox WHERE route=? AND body=?)`, row.key, row.route, row.body).Scan(&replies, &deliveries); err != nil ||
			replies != want || deliveries != want {
			t.Fatalf("%s: acknowledgments=%d deliveries=%d, want %d each: %v", row.name, replies, deliveries, want, err)
		}
	}
	check(queued{"abandoned pre-upgrade request", oldKey, route, oldBody}, 0)
	check(queued{"same repository identity", oldCasedKey, route, oldCasedBody}, 0)
	for _, row := range survivors {
		check(row, 1)
	}
	if n := count(db, "outbox"); n != len(survivors)+1 {
		t.Fatalf("pending deliveries = %d, want controls and one current preflight", n)
	}
}

// Requirement: T-FLT-1211 — a status record names only the head ref the forge reported, because the coordinator's
// republish ownership proof trusts its branch. Other actions keep the caller's branch as the fallback.
func TestStatusRecordBranchIsTheForgeHeadRef(t *testing.T) {
	db := journal(t)
	defer db.Close()
	ctx := forgeContext{
		HostId: "fixture-host", CommandId: "fixture-command", ProjectId: "fixture-project", ExecutionId: "fixture-execution",
		Journal: filepath.Join(journalDir(db), "journal.sqlite"), ReportPublishing: true, Branch: "fleet/invented-caller", Base: "main",
	}
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/repo"}
	for _, c := range []struct {
		action, head, want string
	}{
		{"status", "", ""},
		{"status", "fleet/invented-head", "fleet/invented-head"},
		{"ready", "", "fleet/invented-caller"},
	} {
		if _, err := db.Exec(`DELETE FROM outbox`); err != nil {
			t.Fatal(err)
		}
		pr := pubView{Number: 7, HeadRefName: c.head, BaseRefName: "main", HeadRefOid: strings.Repeat("a", 40), State: "OPEN"}
		if _, cause := journalPublishingAck(ctx, ref, githubAdapter{}, c.action, pr, "invented-request", M{}, nil); cause != "" {
			t.Fatalf("%s head=%q: %s", c.action, c.head, cause)
		}
		var body string
		if err := db.QueryRow(`SELECT body FROM outbox WHERE route=?`, contract.RoutePublishingRecord.Path).Scan(&body); err != nil {
			t.Fatalf("%s head=%q: %v", c.action, c.head, err)
		}
		var rec contract.PublishingHostRecord
		if err := json.Unmarshal([]byte(body), &rec); err != nil || rec.Branch != c.want {
			t.Fatalf("%s head=%q: branch=%q err=%v, want %q", c.action, c.head, rec.Branch, err, c.want)
		}
	}
}
