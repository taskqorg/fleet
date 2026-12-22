package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

// An initial draft can carry a pending pack through the adapter without opening
// the source journal to stage another pack or adding the existing-PR arguments.
func TestRemoteInitialDraftPackResume(t *testing.T) {
	head, request, pack, title, body := strings.Repeat("a", 40), "invented-draft", newID(), "fixture", ""
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	ctx := forgeContext{ProjectId: "fleet", HostId: "invented-remote", ExecutionId: "invented-execution",
		Repositories: projectpublisher.Repo, SkipWorktreeHead: true,
		openPublishingPack: func() (io.ReadCloser, error) {
			t.Fatal("resuming a remote draft must not open a local pack")
			return nil, nil
		}}
	calls := 0
	ctx.requestAppPublishing = func(r contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
		if r.Action != "publish_draft" || str0(r.RequestId) != request || str0(r.PackArtifactId) != pack ||
			str0(r.ExpectedHeadSha) != head || r.Number != nil || r.Lease != nil {
			t.Fatalf("initial draft lost its request binding: %+v", r)
		}
		calls++
		if calls == 1 {
			return contract.PublishingAppReply{Result: json.RawMessage(`{"state":"pack_pending"}`)}, nil
		}
		return contract.PublishingAppReply{Result: json.RawMessage(fmt.Sprintf(`{"number":42,"headSha":%q}`, head))}, nil
	}
	args := publishingArgs{Title: &title, Body: &body, RequestId: &request, PackArtifactId: &pack, ExpectedHeadSha: &head}
	pending, err := appPublishing(ctx, ref, "publish_draft", args)
	if err != nil || pending["state"] != projectpublisher.PackPending || pending["packArtifactId"] != pack ||
		pending["requestId"] != request || pending["expectedHeadSha"] != head {
		t.Fatalf("pending draft lost its continuation: %v %v", pending, err)
	}
	resumed, err := appPublishing(ctx, ref, "publish_draft", args)
	if err != nil || resumed["headSha"] != head || calls != 2 {
		t.Fatalf("stored pack did not resume: %v %v (calls %d)", resumed, err, calls)
	}
}

// Requirement: publication stays in the configured GitHub repository; risk: an input URL redirects credentials.
func TestForgeRepositoryBoundary(t *testing.T) {
	for _, remote := range []string{"https://evil.test/o/r", "https://github.com@evil.test/o/r", "https://github.com/o/r?redirect=x", "https://github.com/o/r/extra", "file:///tmp/repo", "https://github.com/../repo", "https://user@github.com/o/r"} {
		if forgeRepo(remote) != "" {
			t.Fatalf("accepted %s", remote)
		}
	}
	if forgeRepo("https://github.com/invented/project.git") != "invented/project" {
		t.Fatal("valid project refused")
	}
	_, err := forgeCall("publish_draft", M{"title": "diagnostic", "body": "fixture"}, M{"repo": "invented/project", "branch": "fleet/fixture", "prefix": "fleet", "repositories": "other/project"})
	if err == nil {
		t.Fatal("ungranted repository accepted")
	}
}

// Requirement: missing managed tools prevent launch; risk: service PATH is mistaken for usable managed execution.
func TestCodingToolMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if codingTool("node", t.TempDir()) == nil {
		t.Fatal("missing node accepted")
	}
	if codingTool("arbitrary-shell", t.TempDir()) == nil {
		t.Fatal("unknown tool accepted")
	}
}

// requirement: push credentials and leased updates stay bound to the granted transport.
// risk: a URL named as a local remote redirects the push.
func TestForgeRejectsURLNamedRemote(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "remote.https://github.com/invented/project.git.url", "https://example.test/other.git"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := checkCleanTransportConfig(forgeContext{Workdir: dir, Home: dir}); err == nil {
		t.Fatal("accepted local remote override for a granted URL")
	}
}

// Requirement: readiness must release a hung external command; risk: a probe blocks dispatch forever.
func TestCodingProbeHung(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	if _, err := boundedOutput(c, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("hung probe did not release")
	}
}

// Requirement: T-FLT-34 — coding-worker profile ships the code-review skill and injects it into Codex developer_instructions.
// Risk: managed coding-worker runs lack /code-review or try running sandboxed nested `codex review` and stall before posting status.
func TestCodingWorkerIncludesCodeReviewSkill(t *testing.T) {
	profileBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "agents", "coding-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	skillBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "skills", "code-review", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	var raw M
	if err := json.Unmarshal(profileBytes, &raw); err != nil {
		t.Fatal(err)
	}
	skills := []any{M{"id": "code-review", "text": string(skillBytes)}}
	ev, _, err := profilePrepare(raw, "acc-1", skills)
	if err != nil {
		t.Fatal(err)
	}
	applied := typed[struct {
		Applied struct {
			Instructions string `json:"instructions"`
		} `json:"applied"`
	}](ev).Applied.Instructions
	if !strings.Contains(applied, "# Skill: code-review") || !strings.Contains(applied, "origin/<base>...HEAD") || !strings.Contains(applied, "artifact_save") {
		t.Fatalf("coding-worker developer_instructions missing code-review skill content: %s", applied)
	}
	if !strings.Contains(string(profileBytes), `"code-review"`) {
		t.Fatalf("coding-worker.json missing code-review in skills")
	}
}

// Requirement: T-FLT-29 — ParseRepoRemote and ParseForgeRepoEntry detect GitHub and self-hosted GitLab (including nested subgroups) while rejecting mismatched or malformed hosts.
// Risk: an untrusted remote or mismatched host hint redirects credentials or rejects valid self-hosted GitLab repositories.
func TestPublishingProviderDetectionAndBoundary(t *testing.T) {
	ref, ok := contract.ParseRepoRemote("git@gitlab.ufobe.com:gradus/cyprusbz.git", "gitlab", "")
	if !ok || ref.Provider != "gitlab" || ref.Host != "gitlab.ufobe.com" || ref.Slug != "gradus/cyprusbz" {
		t.Fatalf("unexpected self-hosted gitlab ref: %+v ok=%v", ref, ok)
	}
	subRef, ok := contract.ParseRepoRemote("https://gitlab.example.com/org/team/app.git", "", "")
	if !ok || subRef.Provider != "gitlab" || subRef.Host != "gitlab.example.com" || subRef.Slug != "org/team/app" {
		t.Fatalf("unexpected subgroup gitlab ref: %+v ok=%v", subRef, ok)
	}
	// Explicit forge: gitlab works even when hostname does not start with "gitlab."
	customRef, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "gitlab", "code.internal.corp")
	if !ok || customRef.Provider != "gitlab" || customRef.Host != "code.internal.corp" || customRef.Slug != "platform/svc" {
		t.Fatalf("unexpected explicit gitlab host ref: %+v ok=%v", customRef, ok)
	}
	if _, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "gitlab", "other.corp"); ok {
		t.Fatal("mismatched host hint accepted")
	}
	if _, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "", ""); ok {
		t.Fatal("ambiguous non-github/non-gitlab host accepted without explicit forge")
	}
	if !contract.ForgeRepoGranted("gitlab.ufobe.com/gradus/cyprusbz,taskqorg/fleet", ref) {
		t.Fatal("expected granted self-hosted gitlab repo")
	}
	if contract.ForgeRepoGranted("gitlab.other.com/gradus/cyprusbz", ref) {
		t.Fatal("grant on wrong host accepted")
	}
	// A group grant covers today's and future projects of the group, on its host only.
	if !contract.ForgeRepoGranted("gitlab.ufobe.com/gradus/*", ref) {
		t.Fatal("group grant did not cover a project of the group")
	}
	if contract.ForgeRepoGranted("gitlab.other.com/gradus/*", ref) || contract.ForgeRepoGranted("gitlab.ufobe.com/grad/*", ref) {
		t.Fatal("group grant on wrong host or group accepted")
	}
	if _, _, ok := contract.ParseForgeRepoEntry("gitlab.ufobe.com/*"); ok {
		t.Fatal("host-wide grant accepted")
	}
}

// Requirement: P-71 reports provider-confirmed absence through both status tools.
// Risk: empty branches look like transport failures, or a failed lookup looks unpublished.
func TestPublishingBranchStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, file := range []string{"hosts.yml", "config.yml"} {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const branch = "fleet/fixture"
	sha := strings.Repeat("a", 40)
	moved := strings.Repeat("b", 40)
	const noPR = "echo 'no pull requests found for branch \"fleet/fixture\"' >&2; exit 1"
	const denied = "echo 'HTTP 403' >&2; exit 1"
	for _, provider := range []struct {
		name, host, cli, endpoint, absentLookup, existing, state string
	}{
		{"github", "github.com", "gh", "repos/invented/project/pulls?state=all&head=invented%3Afleet%2Ffixture", noPR,
			fmt.Sprintf(`{"number":17,"url":"https://github.com/invented/project/pull/17","state":"MERGED","headRefName":%q,"headRefOid":%q,"statusCheckRollup":[]}`, branch, sha), "MERGED"},
		{"gitlab", "gitlab.example.test", "glab", "projects/invented%2Fproject/merge_requests?state=opened&source_branch=fleet%2Ffixture", ":",
			fmt.Sprintf(`[{"iid":17,"web_url":"https://gitlab.example.test/invented/project/-/merge_requests/17","state":"opened","source_branch":%q,"sha":%q,"head_pipeline":{"id":42,"status":"success"}}]`, branch, sha), "OPEN"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			ctx := M{"provider": provider.name, "host": provider.host, "repo": "invented/project",
				"repositories": provider.host + "/invented/project", "branch": branch, "store": dir, "skipWorktreeHead": true}
			const empty = "echo '[]'"
			const invalid = "echo 'null'"
			const readError = "project-delivery-unconfirmed: HTTP 403"
			existing := "echo '" + provider.existing + "'"
			type statusCase struct {
				name, prView, list, allList, state, wantError string
			}
			cases := []statusCase{
				{"unpublished", provider.absentLookup, empty, empty, "UNPUBLISHED", ""},
				{"existing", existing, existing, "exit 2", provider.state, ""},
				{"provider error", denied, denied, "exit 2", "", readError},
				{"malformed list", provider.absentLookup, invalid, "exit 2", "", "invalid forge response"},
			}
			if provider.name == "github" {
				cases = append(cases,
					statusCase{"failed confirmation", noPR, denied, "exit 2", "", readError},
					statusCase{"disagreement", noPR, "echo '[{}]'", "exit 2", "", "project-status-read-failed"},
					statusCase{"malformed view", "echo '{}'", empty, "exit 2", "", "invalid forge response"})
			} else {
				cases = append(cases,
					statusCase{"failed confirmation", ":", empty, denied, "", readError},
					statusCase{"malformed confirmation", ":", empty, invalid, "", "invalid forge response"},
					statusCase{"invalid merge request", ":", "echo '[null]'", "exit 2", "", "invalid forge response"})
				for _, state := range []string{"merged", "closed", "locked"} {
					allList := strings.Replace(existing, `"state":"opened"`, `"state":"`+state+`"`, 1)
					cases = append(cases, statusCase{state, ":", empty, allList, strings.ToUpper(state), ""})
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = pr ] && [ "$2" = view ] && [ "$3" = %q ]; then
  %s
  exit 0
fi
case "$4" in
  %q) %s ;;
  %q) %s ;;
  */statuses) echo '[]' ;;
  *) exit 2 ;;
esac
`, branch, tc.prView, provider.endpoint, tc.list, strings.Replace(provider.endpoint, "state=opened", "state=all", 1), tc.allList)
					if err := os.WriteFile(filepath.Join(dir, provider.cli), []byte(script), 0o755); err != nil {
						t.Fatal(err)
					}
					for _, call := range []struct {
						name string
						run  func(string, any, any) (any, error)
						args M
					}{
						{"status", publishingCall, M{"expectedHeadSha": sha}},
						{"delivery", forgeCall, M{"action": "status"}},
					} {
						reply, err := call.run(call.name, call.args, ctx)
						if tc.wantError != "" {
							if err == nil || !strings.HasPrefix(err.Error(), tc.wantError) {
								t.Fatalf("%s: wanted %q, got %v, %v", call.name, tc.wantError, reply, err)
							}
							continue
						}
						if err != nil {
							t.Fatalf("%s: %v", call.name, err)
						}
						content := reply.(M)["content"].([]any)[0].(M)["text"].(string)
						got := decM(content)
						if got["state"] != tc.state || got["provider"] != provider.name || got["host"] != provider.host || got["repo"] != ctx["repo"] {
							t.Fatalf("%s: unexpected status %s", call.name, content)
						}
						published := tc.state != "UNPUBLISHED"
						if !published && (got["published"] != false || got["branch"] != branch || got["headRefOid"] != nil || got["number"] != nil) {
							t.Fatalf("%s: unexpected unpublished status %s", call.name, content)
						}
						if published && (got["headRefOid"] != sha || got["number"] != json.Number("17") || got["statusCheckRollup"] == nil) {
							t.Fatalf("%s: missing existing facts in %s", call.name, content)
						}
						if call.name == "status" && (got["expectedHeadSha"] != sha || got["headMatchesExpected"] != published) {
							t.Fatalf("%s: unexpected head comparison %s", call.name, content)
						}
					}
					if tc.state != "" && tc.state != "UNPUBLISHED" {
						got, err := executePublishingAction(typed[forgeContext](ctx), "status", publishingArgs{ExpectedHeadSha: &moved})
						if err != nil || got["headMatchesExpected"] != false {
							t.Fatalf("moved head matched: %v, %v", got, err)
						}
					}
				})
			}
		})
	}
}

// Requirement: the GitLab token comes from `glab config get token --host`; risk: glab 1.112 reads -h as --help, so the
// usage text became the token and every host lost GitLab publishing (2026-11-26).
func TestGlabCredentialUsesHostFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = -h ] && { echo 'USAGE glab config get <key> [--flags]'; exit 0; }; done\n" +
		"[ \"$5\" = gitlab.example.com ] && [ \"$4\" = --host ] && echo glpat-fixture\n"
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if got := forgeCredential(forgeContext{Provider: "gitlab", Host: "gitlab.example.com", Store: t.TempDir()}, "gitlab", "gitlab.example.com"); got != "glpat-fixture" {
		t.Fatalf("token %q", got)
	}
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte("#!/bin/sh\necho 'USAGE glab config get <key>'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := forgeCredential(forgeContext{Provider: "gitlab", Host: "gitlab.example.com", Store: t.TempDir()}, "gitlab", "gitlab.example.com"); got != "" {
		t.Fatalf("usage text taken as token %q", got)
	}
}

// Requirement: gitlabAdapter.requestMerge omits merge_when_pipeline_succeeds when the head pipeline is already
// terminal or absent, and sends it only when the pipeline is actively running/pending. Risk: GitLab rejects
// merging a green MR with 405/422 when merge_when_pipeline_succeeds=true is hardcoded (FLT-70).
func TestGitlabRequestMergePipelineStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	logFile := filepath.Join(bin, "glab.args")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"/labels?include_ancestor_groups=false&search=merge-queue") echo '[{"name":"Merge-Queue"},{"name":"merge-queue-hold"}]' ;;
  *"/merge_requests/46/merge "*) printf '%%s\n' "$*" > %q; echo '{"iid":46,"state":"merged"}' ;;
  *) exit 2 ;;
esac
`, logFile)
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	ctx := forgeContext{
		Provider: "gitlab",
		Host:     "gitlab.ufobe.com",
		Repo:     "gradus/dam",
		Store:    t.TempDir(),
	}
	a := gitlabAdapter{host: "gitlab.ufobe.com"}

	for _, status := range []string{"success", "", "manual", "skipped"} {
		pr := pubView{Number: 46, HeadRefOid: "deadbeef", ChecksState: status}
		if err := a.requestMerge(ctx, &pr, "merge"); err != nil {
			t.Fatalf("status=%q: %v", status, err)
		}
		got, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		line := string(got)
		if strings.Contains(line, "merge_when_pipeline_succeeds") {
			t.Fatalf("status=%q unexpectedly set merge_when_pipeline_succeeds: %s", status, line)
		}
		if !strings.Contains(line, "squash=false") || !strings.Contains(line, "sha=deadbeef") {
			t.Fatalf("status=%q missing merge flags: %s", status, line)
		}
	}

	for _, status := range []string{"running", "pending", "created", "preparing"} {
		pr := pubView{Number: 46, HeadRefOid: "deadbeef", ChecksState: status}
		if err := a.requestMerge(ctx, &pr, "squash"); err != nil {
			t.Fatalf("status=%q: %v", status, err)
		}
		got, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		line := string(got)
		if !strings.Contains(line, "merge_when_pipeline_succeeds=true") || !strings.Contains(line, "squash=true") {
			t.Fatalf("status=%q expected merge_when_pipeline_succeeds=true and squash=true, got: %s", status, line)
		}
	}
}

// Requirement: admission uses only the exact project label, and status and cancellation
// follow the live MR label. Risk: issuing a direct merge or displaying stale queue membership.
func TestGitlabExternalMergeQueue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	state := filepath.Join(dir, "queued")
	mutations := filepath.Join(dir, "mutations")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *" --paginate projects/invented%%2Fproject/labels?include_ancestor_groups=false&search=merge-queue")
    printf '%%s\n' '[{"name":"merge-queue-hold"}]' '[{"name":"merge-queue"}]' ;;
  *" --method PUT "*"projects/invented%%2Fproject/merge_requests/7 -f add_labels=merge-queue")
    echo add >> %q; echo queued > %q ;;
  *" --method PUT "*"projects/invented%%2Fproject/merge_requests/7 -f remove_labels=merge-queue")
    echo remove >> %q; : > %q ;;
  *"projects/invented%%2Fproject/merge_requests/7")
    labels='"merge-queue-hold"'
    if [ -s %q ]; then labels='"merge-queue-hold","merge-queue"'; fi
    printf '{"iid":7,"web_url":"https://gitlab.example.test/invented/project/-/merge_requests/7","state":"opened","source_branch":"fleet/invented","target_branch":"main","sha":"%s","labels":[%%s]}\n' "$labels" ;;
  *"/statuses") echo '[]' ;;
  *" --method "*) echo unexpected >> %q; exit 2 ;;
  *) exit 2 ;;
esac
`, mutations, state, mutations, state, state, head, mutations)
	if err := os.WriteFile(filepath.Join(dir, "glab"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := forgeContext{
		Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project",
		Repositories: "gitlab.example.test/invented/project", Store: dir,
		Branch: "fleet/invented", Base: "main", Number: 7, SkipWorktreeHead: true,
		AutoMerge: true, MergeMethod: "squash",
	}
	call := func(action string) M {
		t.Helper()
		result, err := executePublishingAction(ctx, action, publishingArgs{ExpectedHeadSha: new(head)})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return result
	}
	if got := call("request_merge"); got["mergeQueued"] != true {
		t.Fatalf("receipt did not report queued: %v", got)
	}
	if got := call("status"); got["mergeQueued"] != true || got["autoMergeRequest"] == nil || got["headMatchesExpected"] != true {
		t.Fatalf("status did not report queued at the reviewed head: %v", got)
	}
	t.Setenv("FLEET_FORGE_CONFIG_DIR", dir)
	t.Setenv("FLEET_FORGE_REPOSITORIES", ctx.Repositories)
	e, _ := scriptExecutor(t)
	number := int64(ctx.Number)
	payload := contract.PublishingCommandPayload{
		Action: "cancel_merge_request", ProjectId: "invented", RequestId: "invented-cancel",
		Provider: ctx.Provider, Host: ctx.Host, Repo: ctx.Repo, BaseBranch: ctx.Base,
		Branch: &ctx.Branch, Number: &number, ExpectedHeadSha: new(head),
	}
	if err := e.run(M{"id": "gitlab-cancel", "executionId": "gitlab-host-job", "kind": "publishing", "payload": payload}); err != nil {
		t.Fatal(err)
	}
	var encoded string
	if err := e.db.QueryRow("SELECT body FROM outbox WHERE route=?", contract.RoutePublishingRecord.Path).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	var receipt contract.PublishingHostRecord
	if err := json.Unmarshal([]byte(encoded), &receipt); err != nil || receipt.Error != nil ||
		receipt.Number != number || receipt.HeadSha != head || receipt.AutoMergeEnabled == nil || *receipt.AutoMergeEnabled {
		t.Fatalf("dispatched cancellation did not record inactive auto-merge on the exact head: %+v (%v)", receipt, err)
	}
	if got := call("status"); got["mergeQueued"] == true || got["autoMergeRequest"] != nil {
		t.Fatalf("status reported queued after label removal: %v", got)
	}
	if got := call("cancel_merge_request"); got["alreadyInactive"] != true {
		t.Fatalf("request without the queue label was not inactive: %v", got)
	}
	if raw, err := os.ReadFile(mutations); err != nil || string(raw) != "add\nremove\n" {
		t.Fatalf("expected only add_labels and remove_labels, got %q (%v)", raw, err)
	}
}

// Requirement: forgeSanitizeErr skips glab deprecation warnings (and forgeCommand uses GLAB_NO_PROMPT)
// so warning lines cannot hide real API errors, and forgeLoginCheck rejects read-only GitLab PATs (FLT-70).
func TestGlabErrorSanitizeAndLoginScopeCheck(t *testing.T) {
	if err := forgeSanitizeErr(
		"project-delivery-unconfirmed",
		"DEPRECATION WARNING: The environment variable NO_PROMPT has been deprecated.\nglab: 403 Forbidden (HTTP 403)\n",
		errors.New("exit status 1"),
	); err == nil || strings.Contains(err.Error(), "DEPRECATION WARNING") || !strings.Contains(err.Error(), "403 Forbidden") {
		t.Fatalf("got %v, want real error line instead of deprecation warning", err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	store := t.TempDir()
	glabDir := filepath.Join(store, "glab")
	if err := os.MkdirAll(glabDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(glabDir, "config.yml"), []byte("hosts:\n  gitlab.ufobe.com:\n    token: glpat-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_FORGE_CONFIG_DIR", store)
	t.Setenv("PATH", bin)

	// read_api-only token answers `user` but lacks `api` scope in `personal_access_tokens/self`.
	readOnlyScript := "#!/bin/sh\n" +
		"if [ -n \"$NO_PROMPT\" ] || [ \"$GLAB_NO_PROMPT\" != 1 ]; then exit 2; fi\n" +
		"case \"$*\" in\n" +
		"  *\"config get token\"*) echo glpat-test;;\n" +
		"  *\" user\"*) echo '{\"username\":\"fleet-gradus\"}';;\n" +
		"  *\"personal_access_tokens/self\"*) echo '{\"active\":true,\"scopes\":[\"read_api\"]}';;\n" +
		"  *) exit 1;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(readOnlyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if forgeLoginCheck("gitlab", "gitlab.ufobe.com") {
		t.Fatal("forgeLoginCheck returned true for read_api-only token")
	}

	// api-scoped active token succeeds and passes GLAB_NO_PROMPT=1 (without deprecated NO_PROMPT).
	apiScript := strings.ReplaceAll(readOnlyScript, `"read_api"`, `"api","read_repository"`)
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(apiScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if !forgeLoginCheck("gitlab", "gitlab.ufobe.com") {
		t.Fatal("forgeLoginCheck returned false for active api-scoped token")
	}
}

// App operations use the same publishing result journal as the legacy host jobs. A branch-only operation must
// retain the provider's PR number so the coordinator can attach the observation to the request and task.
func TestPublishingAppHostJobRecord(t *testing.T) {
	for _, action := range []string{"mark_ready", "cancel_merge_request"} {
		t.Run(action, func(t *testing.T) {
			var number *int64
			if action == "cancel_merge_request" {
				n := int64(42)
				number = &n
			}

			t.Setenv("FLEET_FORGE_REPOSITORIES", projectpublisher.Repo)
			e, _ := scriptExecutor(t)
			e.host = projectpublisher.Executor
			const branch = "fleet/invented-host-job"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != contract.RoutePublishingApp.Path {
					t.Errorf("unexpected broker request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var req contract.PublishingAppRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Action != action || req.CommandId != "app-job" || req.Number != nil {
					t.Errorf("invalid App host request: %+v %v", req, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintln(w, `{"result":{"number":42,"url":"https://github.com/taskqorg/fleet/pull/42","branch":"fleet/invented-host-job","isDraft":false}}`)
			}))
			defer server.Close()
			e.url = server.URL
			p := contract.PublishingCommandPayload{Action: action, Number: number, ProjectId: "fleet", Provider: "github", Host: "github.com", Repo: projectpublisher.Repo,
				RequestId: "invented-request", BaseBranch: "main", Prefix: optStr("fleet"), Branch: optStr(branch), MergeMethod: "squash"}
			if err := e.run(M{"id": "app-job", "executionId": "app-host-execution", "kind": "publishing", "payload": p}); err != nil {
				t.Fatal(err)
			}
			var encoded string
			if err := e.db.QueryRow("SELECT body FROM outbox WHERE route=?", contract.RoutePublishingRecord.Path).Scan(&encoded); err != nil {
				t.Fatal(err)
			}
			var rec contract.PublishingHostRecord
			if err := json.Unmarshal([]byte(encoded), &rec); err != nil || rec.Number != 42 || rec.Branch != branch || rec.Error != nil {
				t.Fatalf("publishing observation lost the App request number: %+v, %v", rec, err)
			}
		})
	}
}

// The normal project-publishing tools receive the App result through the executor journal. The result
// is an object carried as json.RawMessage and must survive delivery and the journal wait intact.
func TestPublishingAppMCPJournalResult(t *testing.T) {
	journalPath := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != contract.RoutePublishingApp.Path {
			t.Errorf("unexpected publisher journal request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"result":{"state":"OPEN","number":42,"isDraft":false}}`)
	}))
	defer server.Close()
	ctx := forgeContext{Journal: journalPath, ExecutionId: "app-source-run", CommandId: "app-start-command", HostId: projectpublisher.Executor}
	req := contract.PublishingAppRequest{HostId: ctx.HostId, ExecutionId: ctx.ExecutionId, CommandId: ctx.CommandId,
		AgentToolKey: "invented-app-status-request", Action: "status"}
	if err := journalOnce(db, req.AgentToolKey, enc(req), contract.RoutePublishingApp.Path, ctx.ExecutionId); err != nil {
		t.Fatal(err)
	}
	if err := flush(db, server.URL, "invented-token", ctx.HostId); err != nil {
		t.Fatal(err)
	}
	got, err := appJournalRequest(ctx, req)
	pr := typedRaw[forgePRView](got.Result)
	if err != nil || pr.Number != 42 || pr.State != "OPEN" || pr.IsDraft {
		t.Fatalf("MCP journal dropped provider status: result=%s err=%v", got.Result, err)
	}
}

func TestGitLabRepublishDraftAfterRebase(t *testing.T) {
	oldSHA := strings.Repeat("a", 40)
	newSHA := strings.Repeat("b", 40)
	wrongSHA := strings.Repeat("c", 40)
	binDir := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "remote_sha")
	if err := os.WriteFile(stateFile, []byte(oldSHA), 0o600); err != nil {
		t.Fatal(err)
	}
	pushModeFile := filepath.Join(t.TempDir(), "push_mode")
	if err := os.WriteFile(pushModeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "config" ]; then
  exit 1
fi
if [ "$1" = "symbolic-ref" ] || ([ "$1" = "rev-parse" ] && [ "$2" = "--abbrev-ref" ]); then
  echo "fleet/t-cbz-145"
  exit 0
fi
if [ "$1" = "rev-parse" ]; then
  echo "%s"
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "push" ]; then
    mode=$(cat "%s")
    if [ "$mode" = "protected" ]; then
      echo "remote: GitLab: You are not allowed to force push code to a protected branch on this project."
      exit 1
    fi
    echo "%s" > "%s"
    exit 0
  fi
done
exit 0
`, newSHA, pushModeFile, newSHA, stateFile)
	glabScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo "Logged in to gitlab.ufobe.com as fleet-bot"
  exit 0
fi
sha=$(cat "%s")
printf '[{"iid":131,"web_url":"https://gitlab.ufobe.com/gradus/cyprusbz-next/-/merge_requests/131","state":"opened","source_branch":"fleet/t-cbz-145","target_branch":"main","sha":"%%s","draft":false}]\n' "$sha"
`, stateFile)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(gitScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "glab"), []byte(glabScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.ufobe.com/gradus/cyprusbz-next")

	workDir := t.TempDir()
	t.Chdir(workDir)
	credDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(credDir, "glab-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "glab-cli", "config.yml"), []byte("hosts: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := forgeContext{
		Repositories:   "gitlab.ufobe.com/gradus/cyprusbz-next",
		CredentialHome: credDir,
		Store:          credDir,
		GlabStore:      filepath.Join(credDir, "glab-cli"),
		Workdir:        workDir,
		Repo:           "gradus/cyprusbz-next",
		Provider:       "gitlab",
		Host:           "gitlab.ufobe.com",
		Remote:         "https://gitlab.ufobe.com/gradus/cyprusbz-next.git",
		Branch:         "fleet/t-cbz-145",
		SessionBranch:  "fleet/t-cbz-145",
		Prefix:         "fleet",
		Base:           "main",
		MergeMethod:    "merge",
	}
	args := M{
		"requestId":             "req-republish-1",
		"title":                 "feat: rebased change",
		"body":                  "Updated after rebase",
		"expectedHeadSha":       newSHA,
		"expectedRemoteHeadSha": oldSHA,
		"number":                131,
		"artifactId":            "art_123456",
	}
	res, err := publishingCall("publish_draft", args, ctx)
	if err != nil {
		t.Fatalf("expected GitLab rebase recovery to succeed, got: %v", err)
	}
	resMap, ok := res.(M)
	if !ok {
		t.Fatalf("expected map result, got %T", res)
	}
	content := resMap["content"].([]any)[0].(M)["text"].(string)
	if !strings.Contains(content, newSHA) || !strings.Contains(content, `"number":131`) {
		t.Fatalf("unexpected republish response: %s", content)
	}

	// Stale remote lease should be rejected.
	args["expectedRemoteHeadSha"] = wrongSHA
	if _, err := publishingCall("publish_draft", args, ctx); err == nil || !strings.Contains(err.Error(), "stale remote lease") {
		t.Fatalf("expected stale remote lease error, got: %v", err)
	}

	// Protected branch rejection should name the missing GitLab project setting.
	if err := os.WriteFile(stateFile, []byte(oldSHA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pushModeFile, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	args["expectedRemoteHeadSha"] = oldSHA
	if _, err := publishingCall("publish_draft", args, ctx); err == nil || !strings.Contains(err.Error(), "Allowed to force push") {
		t.Fatalf("expected GitLab protected branch setting error, got: %v", err)
	}
}

// Requirement: run preparation retries the repository probe once and logs why it failed, on both forges.
// Risk: one provider blip fails the run as forge-repository-auth-unready with no evidence (T-CBZ-148, 2026-12-09).
func TestRepositoryProbeRetriesOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	oldWait := forgeProbeRetryWait
	forgeProbeRetryWait = 0
	var logged strings.Builder
	log.SetOutput(&logged)
	defer func() { forgeProbeRetryWait = oldWait; log.SetOutput(os.Stderr) }()
	for _, provider := range []struct {
		cli, user, repo string
		adapter         publishingAdapter
	}{
		{"gh", `{"login":"fixture"}`, `{"full_name":"invented/project","permissions":{"push":true}}`, githubAdapter{host: "github.example.test"}},
		{"glab", `{"username":"fixture"}`, `{"path_with_namespace":"invented/project","permissions":{"project_access":{"access_level":40}}}`, gitlabAdapter{host: "gitlab.example.test"}},
	} {
		for _, failures := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s-%d", provider.cli, failures), func(t *testing.T) {
				bin := t.TempDir()
				count := filepath.Join(bin, "count")
				script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  api*user) echo '%s' ;;
  api*invented*project)
    echo x >> %q
    [ "$(wc -l < %q)" -gt %d ] && { echo '%s'; exit 0; }
    echo 'HTTP 502 Bad Gateway, sent Authorization: Bearer glpat-fixturesecret1234' >&2; exit 7 ;;
esac
`, provider.user, count, count, failures, provider.repo)
				if err := os.WriteFile(filepath.Join(bin, provider.cli), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", bin+":/usr/bin:/bin")
				logged.Reset()
				name := map[string]string{"gh": "github", "glab": "gitlab"}[provider.cli]
				actor, err := provider.adapter.verifyActorAndPush(forgeContext{Provider: name, Repo: "invented/project", Store: t.TempDir()})
				if failures == 1 && (err != nil || actor != "fixture") {
					t.Fatalf("one failed probe: actor %q, err %v, want ready", actor, err)
				}
				if failures == 2 && (err == nil || err.Error() != "forge-repository-auth-unready") {
					t.Fatalf("two failed probes: err %v, want forge-repository-auth-unready", err)
				}
				text := logged.String()
				if strings.Count(text, "exit 7") != failures || !strings.Contains(text, "HTTP 502") || strings.Contains(text, "fixturesecret") {
					t.Fatalf("log lines %q: want %d with exit code and stderr, no token", text, failures)
				}
			})
		}
	}
}

// repositoryProbeFixture: a gh stand-in on PATH whose repository probe runs body (other calls succeed silently);
// count holds one line per repository probe.
func repositoryProbeFixture(t *testing.T, body string) (forgeContext, string, *strings.Builder) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	count := filepath.Join(bin, "count")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *repos/invented/project) ;; *) exit 0 ;; esac\necho x >> %q\n%s\n", count, body)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return forgeContext{Provider: "github", Repo: "invented/project", Store: t.TempDir()}, count, &logged
}

func probeCount(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// Requirement: cancelling run preparation ends the pause before the repository probe's retry at once.
// Risk: an executor stop waits out the retry pause before preparation returns.
func TestRepositoryProbeRetryPauseCancels(t *testing.T) {
	old := forgeProbeRetryWait
	forgeProbeRetryWait = time.Minute
	defer func() { forgeProbeRetryWait = old }()
	ctx, count, logged := repositoryProbeFixture(t, "echo 'HTTP 502' >&2; exit 7")
	prepare, cancel := context.WithCancel(context.Background())
	ctx.prepare = prepare
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	_, err := repositoryProbe(ctx, "gh", "api", "repos/invented/project")
	if err == nil || time.Since(start) > 5*time.Second || probeCount(t, count) != 1 {
		t.Fatalf("cancelled pause: err %v after %s and %d probes, want a failure soon after the cancel and no retry; log %s", err, time.Since(start), probeCount(t, count), logged.String())
	}
	if _, err := repositoryProbe(ctx, "gh", "api", "repos/invented/project"); !errors.Is(err, context.Canceled) || probeCount(t, count) != 1 {
		t.Fatalf("cancelled preparation: err %v after %d probes, want context.Canceled and no new probe", err, probeCount(t, count))
	}
}

// Requirement: the repository probe and its retry stay inside the preparation deadline: no retry that cannot start
// before it, and an attempt still running at the deadline is cut there. Risk: preparation overruns its budget.
func TestRepositoryProbeRespectsPreparationDeadline(t *testing.T) {
	old := forgeProbeRetryWait
	forgeProbeRetryWait = 2 * time.Second
	defer func() { forgeProbeRetryWait = old }()
	ctx, count, _ := repositoryProbeFixture(t, "echo 'HTTP 502' >&2; exit 7")
	prepare, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx.prepare = prepare
	start := time.Now()
	if _, err := repositoryProbe(ctx, "gh", "api", "repos/invented/project"); err == nil || time.Since(start) >= time.Second || probeCount(t, count) != 1 {
		t.Fatalf("retry past the deadline: err %v after %s and %d probes, want one probe and no pause", err, time.Since(start), probeCount(t, count))
	}

	ctx, count, _ = repositoryProbeFixture(t, "sleep 30")
	prepare, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	ctx.prepare = prepare
	start = time.Now()
	if _, err := repositoryProbe(ctx, "gh", "api", "repos/invented/project"); err == nil || time.Since(start) > 5*time.Second || probeCount(t, count) != 1 {
		t.Fatalf("slow probe: err %v after %s and %d probes, want it cut at the 300 ms deadline", err, time.Since(start), probeCount(t, count))
	}
}

// Requirement: a probe's stderr is kept only up to a fixed tail, and the logged tail stays redacted even when the cap
// cuts a secret in half. Risk: a noisy probe grows executor memory, or a cut token reaches the log.
func TestRepositoryProbeStderrCappedAndRedacted(t *testing.T) {
	var buf tailBuf
	chunk := strings.Repeat("noise ", 1000)
	for range 200 {
		_, _ = buf.Write([]byte(chunk))
	}
	if len(buf.String()) != tailBufSize {
		t.Fatalf("tail after 1.2 MB: %d bytes, want %d", len(buf.String()), tailBufSize)
	}
	// A full buffer whose first line is the end of a token, cut from its "Bearer glpat-" prefix; whitespace padding
	// collapses, so the fragment would land in the logged 300 bytes unless the first line is dropped.
	fragment, end := "fixturesecret1234\n", "HTTP 502 Bad Gateway\n"
	cut := fragment + strings.Repeat(" \n", (tailBufSize-len(fragment)-len(end))/2) + end
	cut += strings.Repeat(" ", tailBufSize-len(cut))
	if len(cut) != tailBufSize {
		t.Fatalf("fixture %d bytes, want %d", len(cut), tailBufSize)
	}
	if got := probeStderrTail(cut); strings.Contains(got, "fixturesecret") || !strings.Contains(got, "HTTP 502") {
		t.Fatalf("cut secret line: tail %q, want the line dropped and the end kept", got)
	}

	old := forgeProbeRetryWait
	forgeProbeRetryWait = 0
	defer func() { forgeProbeRetryWait = old }()
	ctx, _, logged := repositoryProbeFixture(t, `i=0; while [ $i -lt 2000 ]; do echo 'noise noise noise noise noise noise noise noise noise noise noise noise' >&2; i=$((i+1)); done
echo 'HTTP 502 Bad Gateway, sent Authorization: Bearer glpat-fixturesecret1234' >&2; exit 7`)
	if _, err := repositoryProbe(ctx, "gh", "api", "repos/invented/project"); err == nil {
		t.Fatal("failing probe returned no error")
	}
	text := logged.String()
	if strings.Count(text, "exit 7") != 2 || !strings.Contains(text, "HTTP 502") || strings.Contains(text, "fixturesecret") {
		t.Fatalf("log %q: want two failures with the stderr end, no token", text)
	}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if _, tail, _ := strings.Cut(line, "stderr: "); len(tail) > 300 {
			t.Fatalf("logged tail %d bytes, want at most 300", len(tail))
		}
	}
}

// Requirement: an executor stop during the repository probe's retry pause does not cut a readiness or start command:
// run preparation passes a context without the stop's cancellation, so the retry runs and the command ends with its
// normal verdict. Risk: a normal shutdown turns into forge-repository-auth-unready, or leaves the run lost.
func TestRepositoryProbeStopDuringPauseKeepsVerdict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	old := forgeProbeRetryWait
	forgeProbeRetryWait = 300 * time.Millisecond
	defer func() { forgeProbeRetryWait = old }()
	bin := t.TempDir()
	count := filepath.Join(bin, "count")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *api*user) echo '{"login":"fixture"}' ;;
  *repos/invented/project)
    echo x >> %q
    [ "$(wc -l < %q)" -gt 1 ] && { echo '{"full_name":"invented/project","permissions":{"push":true}}'; exit 0; }
    echo 'HTTP 502' >&2; exit 7 ;;
esac
`, count, count)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	store := t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "hosts.yml"), []byte("github.example.test: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_FORGE_CONFIG_DIR", store)
	t.Setenv("FLEET_FORGE_REPOSITORIES", "github.example.test/invented/project")
	e, _ := scriptExecutor(t)
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.stopCtx = stop
	time.AfterFunc(100*time.Millisecond, cancel)
	project := M{"repos": []any{M{"remote": "https://github.example.test/invented/project.git", "forge": "github"}}, "execution": M{"forge": true}}
	if err := e.run(M{"id": "stop-ready", "executionId": "stop-ready-x", "kind": "readiness", "payload": M{"project": project}}); err != nil {
		t.Fatal(err)
	}
	if stop.Err() == nil || probeCount(t, count) < 2 { // later merge-permission reads of the repository count too
		t.Fatalf("stop during the pause: stop %v, %d probes, want the stop to land in the pause and the retry to run", stop.Err(), probeCount(t, count))
	}
	if r := lastReceipt(e, "stop-ready"); r != "completed" && r != "failed" {
		t.Fatalf("receipt %q after a stop during the pause, want the command finished", r)
	}
	rows, err := e.db.Query("SELECT body FROM outbox WHERE route='/api/hosts/events'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	forge := ""
	for rows.Next() {
		var raw string
		rows.Scan(&raw)
		for _, ev := range jArr(decM(raw), "events") {
			if jStr(ev, "type") != "readiness" {
				continue
			}
			for _, c := range jArr(ev, "data", "checks") {
				if jStr(c, "check") == "forge" {
					forge = jStr(c, "status")
				}
			}
		}
	}
	if forge != "ok" {
		t.Fatalf("forge check %q after a stop during the pause, want ok from the retry", forge)
	}
}

// Requirement: writers get the required code-review check from an independent reviewer, never from their own review (T-FLT-751).
// Risk: the shipped prompt keeps telling writers to record their own review, which Fleet now refuses, so delivery stalls.
func TestCodingWorkerRequestsIndependentReview(t *testing.T) {
	profileBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "agents", "coding-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	skillBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "skills", "code-review", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(profileBytes, &profile); err != nil {
		t.Fatal(err)
	}
	skill := string(skillBytes)
	for _, c := range []struct{ where, text, want string }{
		{"coding-worker", profile.Instructions, "Your own review never satisfies the required code-review check"},
		{"coding-worker", profile.Instructions, "session_start with role reviewer"},
		{"coding-worker", profile.Instructions, "record_code_review with expectedHeadSha, the independent reviewer's stored artifactId"},
		{"code-review skill", skill, "Fleet refuses `record_code_review` with an artifact from the writer's session"},
		{"code-review skill", skill, "`artifactId` (the independent reviewer's stored artifact ID for that head)"},
		{"coding-worker", profile.Instructions, "ask for a report with the line head_sha: <sha> and a ## Verdict section whose first line is Pass or Fail: <reason>"},
		{"coding-worker", profile.Instructions, "first call publish_draft with requestId and expectedHeadSha"},
		{"coding-worker", profile.Instructions, "session_start with role reviewer, reviewHeadSha the exact 40-character pushed head and reviewBranch your branch"},
		{"coding-worker", profile.Instructions, "tell it to review origin/<base>...HEAD in its checkout"},
		{"coding-worker", profile.Instructions, "the changed files (git diff --stat origin/<base>...HEAD)"},
		{"code-review skill", skill, "lists the changed files (`git diff --stat origin/<base>...HEAD`)"},
		{"code-review skill", skill, "A reviewer without a shell (only file-reading and search tools) cannot run `git diff`: it reads the changed files the writer listed, in its checkout, which is at the head."},
		{"code-review skill", skill, "**Request the independent review of the pushed head**"},
		{"code-review skill", skill, "`reviewHeadSha`: the exact 40-character pushed head, `reviewBranch`: your branch"},
		{"code-review skill", skill, "confirm `git rev-parse HEAD` is that head and review `origin/<base>...HEAD` there"},
		{"coding-worker", profile.Instructions, "Only a Pass verdict on the exact head sets the check."},
		{"code-review skill", skill, "Start the report with a `head_sha: <40-character head SHA>` line, then a `## Verdict` section whose first line is `Pass` or `Fail: <reason>`"},
		{"code-review skill", skill, "On `Fail`, fix the findings, commit, push with `publish_draft`, and request a review of the new head"},
	} {
		if !strings.Contains(c.text, c.want) {
			t.Errorf("%s does not say %q", c.where, c.want)
		}
	}
	if strings.Index(profile.Instructions, "call publish_draft") > strings.Index(profile.Instructions, "get an independent review of that pushed head") ||
		strings.Index(skill, "**Push the draft**") > strings.Index(skill, "**Request the independent review of the pushed head**") {
		t.Error("writers are told to request the independent review before pushing the head the reviewer must see")
	}
	if strings.Contains(profile.Instructions, "review pipeline") || strings.Contains(skill, "review pipeline") {
		t.Error("writers are sent to a review pipeline no project has; the route is session_start with reviewHeadSha")
	}
	if strings.Contains(skill, "Persist exact-SHA review evidence") {
		t.Error("code-review skill still has the writer persist its own review as the check's evidence")
	}
}

// Requirement: T-FLT-783 — coding-worker calls worker_done with outcome succeeded and delivery evidence
// after a successful publishing readback, including in turns started from a reviewer-finished notification.
// Risk: writers end their turn after publishing readback without calling worker_done, opening the
// "finished without a successful work report" Problem.
func TestCodingWorkerReportsDoneAfterPublishingReadback(t *testing.T) {
	profileBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "agents", "coding-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(profileBytes, &profile); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"after a successful publishing readback, call worker_done with outcome succeeded and the delivery evidence",
		"reviewer-finished notification",
		"For a task with Landing: wait, leave its result pending",
	} {
		if !strings.Contains(profile.Instructions, want) {
			t.Errorf("coding-worker instructions missing %q", want)
		}
	}
}
