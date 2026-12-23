package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

// Own test O6: Git credentials go only to a granted repository, and a run starts, reviews and pushes only the commit
// and repository that were asked for.
func TestCommitBoundary(t *testing.T) {
	t.Run("repository", credentialsOnlyForGrantedRepository)
	t.Run("publishing route", publishingRouteSurvivesShortFault)
	t.Run("lease", gitlabRebaseKeepsNewerHead)
	t.Run("review commit", reviewReadsThePushedCommit)
	t.Run("start origin", startNeedsItsRepository)
}

func credentialsOnlyForGrantedRepository(t *testing.T) {
	for _, remote := range []string{"https://evil.test/o/r", "https://github.com@evil.test/o/r", "https://github.com/o/r?redirect=x",
		"https://github.com/o/r/extra", "file:///tmp/repo", "https://github.com/../repo", "https://user@github.com/o/r"} {
		if forgeRepo(remote) != "" {
			t.Errorf("accepted %s", remote)
		}
	}
	if forgeRepo("https://github.com/invented/project.git") != "invented/project" {
		t.Error("a valid remote was refused")
	}
	gitlab, ok := contract.ParseRepoRemote("git@gitlab.example.com:group/app.git", "gitlab", "")
	if !ok {
		t.Fatal("GitLab remote refused")
	}
	for grant, want := range map[string]bool{
		"gitlab.example.com/group/app": true, "gitlab.example.com/group/*": true, "gitlab.other.com/group/app": false,
		"gitlab.other.com/group/*": false, "gitlab.example.com/gro/*": false, "gitlab.example.com/*": false,
	} {
		if contract.ForgeRepoGranted(grant, gitlab) != want {
			t.Errorf("grant %s covers the repository = %t", grant, !want)
		}
	}
	sha := strings.Repeat("a", 40)
	ctx := func(repositories, session string) M {
		return M{"repo": "invented/project", "repositories": repositories, "branch": "fleet/fixture", "sessionBranch": session, "prefix": "fleet", "readOnly": true}
	}
	for name, call := range map[string]func(string, any, any) (any, error){"forge": forgeCall, "publishing": publishingCall} {
		for _, tc := range []struct {
			name, want string
			args, ctx  M
		}{
			{"repository override", "ci_logs requires", M{"jobId": 1, "expectedHeadSha": sha, "repo": "other/project"}, ctx("invented/project", "fleet/fixture")},
			{"repository without a grant", "publication authority unavailable", M{"jobId": 1, "expectedHeadSha": sha}, ctx("other/project", "fleet/fixture")},
			{"branch of another session", "ci_logs requires a granted execution branch", M{"jobId": 1, "expectedHeadSha": sha}, ctx("invented/project", "fleet/another")},
		} {
			if _, err := call("ci_logs", tc.args, tc.ctx); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("%s, %s: %v", name, tc.name, err)
			}
		}
	}
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "remote.https://github.com/invented/project.git.url", "https://example.test/other.git")
	if err := checkCleanTransportConfig(forgeContext{Workdir: dir, Home: dir}); err == nil {
		t.Error("the Git configuration of the checkout redirects a push")
	}
}

const (
	hPassed  = contract.ReadinessProbeStatePassed
	hUnknown = contract.ReadinessProbeStateUnknown
	hFailed  = contract.ReadinessProbeStateFailed
)

// A short provider fault keeps the publishing route, so work is still placed; a refusal removes it at once.
func publishingRouteSurvivesShortFault(t *testing.T) {
	const fault, refusal = "publisher-provider-http-502", "publisher-installation-binding-unverified"
	type probe struct {
		at     time.Duration
		reason string // empty: ready
		want   contract.ReadinessProbeState
	}
	for name, probes := range map[string][]probe{
		"never passed": {{0, fault, hUnknown}},
		"short fault": {{0, "", hPassed}, {4 * time.Minute, fault, hPassed}, {5 * time.Minute, fault, hUnknown},
			{7 * time.Minute, "", hPassed}, {8 * time.Minute, fault, hPassed}},
		"refusal":       {{0, "", hPassed}, {time.Minute, refusal, hFailed}, {2 * time.Minute, fault, hUnknown}},
		"rate limit":    {{0, "", hPassed}, {time.Minute, "publisher-provider-rate-limited", hPassed}},
		"access lost":   {{0, "", hPassed}, {time.Minute, "publisher-provider-http-404", hFailed}},
		"service fault": {{0, "", hPassed}, {time.Minute, appServiceUnavailable, hPassed}, {6 * time.Minute, appServiceUnavailable, hFailed}},
	} {
		appRoutePassedAt, appServiceDownSince = map[string]time.Time{}, map[string]time.Time{}
		start := time.Unix(1_800_000_000, 0)
		for _, p := range probes {
			state := appProbeState(projectpublisher.Readiness{Ready: p.reason == "", Reason: p.reason})
			if got := forgeLoginHold("k", projectpublisher.Mode, state, p.reason, start.Add(p.at)); got != p.want {
				t.Errorf("%s at %s: %q, want %q", name, p.at, got, p.want)
			}
		}
	}
}

func gitlabRebaseKeepsNewerHead(t *testing.T) {
	expected, rebased, newer := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	bin, work, credentials := t.TempDir(), t.TempDir(), t.TempDir()
	pushed := filepath.Join(work, "pushed")
	for name, script := range map[string]string{
		"git": `case "$1 $2" in
"config "*) exit 1 ;;
"symbolic-ref "*|"rev-parse --abbrev-ref") echo fleet/fixture; exit 0 ;;
"rev-parse "*) echo ` + rebased + `; exit 0 ;;
esac
for arg; do [ "$arg" != push ] || touch '` + pushed + `'; done
`,
		"glab": `[ "$1 $2" != "auth status" ] || exit 0
echo '[{"iid":131,"web_url":"https://gitlab.example.com/group/app/-/merge_requests/131","state":"opened","source_branch":"fleet/fixture","target_branch":"main","sha":"` + newer + `","draft":false}]'
`,
	} {
		noErr(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o700))
	}
	mustWriteCleanup(t, filepath.Join(credentials, "glab-cli", "config.yml"), "hosts: {}\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.example.com/group/app")
	t.Chdir(work)
	_, err := publishingCall("publish_draft", M{"requestId": "r1", "title": "rebased", "body": "rebased", "expectedHeadSha": rebased,
		"expectedRemoteHeadSha": expected, "number": 131, "artifactId": "art_1"}, forgeContext{
		Repositories: "gitlab.example.com/group/app", CredentialHome: credentials, Store: credentials, GlabStore: filepath.Join(credentials, "glab-cli"),
		Workdir: work, Repo: "group/app", Provider: "gitlab", Host: "gitlab.example.com", Remote: "https://gitlab.example.com/group/app.git",
		Branch: "fleet/fixture", SessionBranch: "fleet/fixture", Prefix: "fleet", Base: "main", MergeMethod: "merge"})
	if err == nil || !strings.Contains(err.Error(), "stale remote lease") || exists(pushed) {
		t.Fatalf("a rebase over a newer remote commit: %v, pushed %t", err, exists(pushed))
	}
}

func reviewReadsThePushedCommit(t *testing.T) {
	top := fixtureRepo(t)
	root := filepath.Dir(top)
	remote, writer := filepath.Join(t.TempDir(), "remote"), filepath.Join(t.TempDir(), "writer")
	runGit(t, top, "clone", "-q", "--bare", top, remote)
	runGit(t, top, "remote", "add", "origin", remote)
	runGit(t, top, "clone", "-q", remote, writer)
	// The change: a text file its own branch marks as not shown, a submodule its own branch ignores, and a binary file.
	mustWriteCleanup(t, filepath.Join(writer, "tracked"), "under review")
	mustWriteCleanup(t, filepath.Join(writer, ".gitattributes"), "tracked -diff\n")
	mustWriteCleanup(t, filepath.Join(writer, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n\tignore = all\n")
	mustWriteCleanup(t, filepath.Join(writer, "image"), "\x00\x01")
	runGit(t, writer, "add", ".")
	runGit(t, writer, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("d", 40)+",sub")
	runGit(t, writer, "commit", "-qm", "the change under review")
	runGit(t, writer, "push", "-q", "origin", "HEAD:refs/heads/fleet/writer")
	head := runGit(t, writer, "rev-parse", "HEAD")
	review := func(dir, sha string) (string, error) {
		w, _, _, _, err := worktree(dir, "reviewer", top, true, []string{root}, nil, proj(M{"worktree": M{"baseRef": sha}}), "", false, true, false)
		return w, err
	}
	w, err := review(t.TempDir(), head)
	if err != nil || runGit(t, w, "rev-parse", "HEAD") != head {
		t.Fatalf("the reviewer does not read the pushed commit: %v", err)
	}
	// A reviewer without a shell gets the whole change of exactly that commit as a file, whatever Git state the worktrees
	// of this host share.
	input := t.TempDir()
	staged := func() string {
		t.Helper()
		text, err := stageReviewChange(w, input, "main", head)
		noErr(t, err)
		diff, err := os.ReadFile(filepath.Join(input, "review-change", head+".diff"))
		noErr(t, err)
		if !strings.Contains(text, head) {
			t.Errorf("the launch context does not name the head: %s", text)
		}
		return string(diff)
	}
	whole := staged()
	for _, want := range []string{"+under review", "+Subproject commit " + strings.Repeat("d", 40), "Binary files /dev/null and b/image differ"} {
		if !strings.Contains(whole, want) {
			t.Errorf("the staged change lacks %q:\n%s", want, whole)
		}
	}
	for _, args := range [][]string{
		{"config", "diff.ignoreSubmodules", "all"}, {"config", "submodule.sub.ignore", "all"},
		{"config", "diff.context", "0"}, {"config", "diff.orderFile", "/dev/null"}, {"config", "diff.noprefix", "true"},
		{"config", "core.attributesFile", filepath.Join(top, ".git", "info", "attributes")},
		{"replace", "refs/remotes/origin/main:tracked", head + ":tracked"},
	} {
		runGit(t, top, args...)
		if got := staged(); got != whole {
			t.Errorf("git %v changed the staged change:\n%s", args, got)
		}
	}
	mustWriteCleanup(t, filepath.Join(top, ".git", "info", "attributes"), "* -diff\n")
	mustWriteCleanup(t, filepath.Join(top, ".git", "info", "grafts"), runGit(t, top, "rev-parse", "origin/main")+" "+head+"\n")
	if got := staged(); got != whole {
		t.Errorf("shared attributes or grafts changed the staged change:\n%s", got)
	}
	noErr(t, os.Remove(filepath.Join(top, ".git", "info", "grafts")))
	if _, err := stageReviewChange(top, input, "main", head); err == nil {
		t.Error("a change was staged for a checkout at another commit")
	}
	if _, err := stageReviewChange(top, input, "main", runGit(t, top, "rev-parse", "HEAD")); err == nil || !strings.Contains(err.Error(), "review-change-unavailable: the head") {
		t.Errorf("a head without a change of its own: %v", err)
	}
	if _, err := review(t.TempDir(), strings.Repeat("e", 40)); err == nil || !strings.Contains(err.Error(), "review-head-unreachable") {
		t.Errorf("review of a commit that was not pushed: %v", err)
	}
	// A review with a repository of its own: another repository with the same commit is no substitute, nor is a kept
	// checkout that moved.
	const wanted = "https://github.com/fixture/alpha.git"
	project := proj(M{"repos": []M{{"id": "alpha", "remote": wanted}}, "integration": M{"staleBaseDays": 0}, "worktree": M{"baseRef": head},
		"environments": []M{{"hostId": "h", "repo": "alpha", "checkoutPath": top}}})
	runGit(t, top, "config", "--local", "protocol.https.allow", "never") // no network
	dir := t.TempDir()
	scoped := func(origin string) (string, error) {
		runGit(t, top, "remote", "set-url", "origin", origin)
		w, _, _, _, err := worktree(dir, "scoped", top, true, []string{root}, nil, project, "h", true, true, false)
		return w, err
	}
	if _, err := scoped("https://github.com/fixture/bravo.git"); err == nil || !strings.Contains(err.Error(), "checkout origin does not match") {
		t.Errorf("review in another repository: %v", err)
	}
	w, err = scoped(wanted)
	noErr(t, err)
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "another commit")
	if _, err := scoped(wanted); err == nil || !strings.Contains(err.Error(), "differs from the requested commit") {
		t.Errorf("a kept review checkout at another commit: %v", err)
	}
}

func startNeedsItsRepository(t *testing.T) {
	const wanted, other = "https://forge.example.invalid/synthetic/alpha.git", "https://forge.example.invalid/synthetic/bravo.git"
	project := M{"repos": []M{{"remote": wanted, "forge": "gitlab"}}}
	yes := true
	for name, p := range map[string]M{"no repository": {}, "local path": {"repos": []M{{"remote": "/local/not-a-forge"}}},
		"two repositories": {"repos": []M{{"remote": wanted, "forge": "gitlab"}, {"remote": wanted, "forge": "gitlab"}}}} {
		if ref, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: &yes}, proj(p)); err == nil {
			t.Errorf("%s: start bound to %v", name, ref)
		}
	}
	want, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: &yes}, proj(project))
	if err != nil || want == nil || want.Slug != "synthetic/alpha" {
		t.Fatal(want, err)
	}
	a := fixtureRepo(t)
	b := filepath.Join(filepath.Dir(a), "bravo")
	runGit(t, a, "clone", "-q", a, b)
	runGit(t, a, "remote", "add", "origin", wanted)
	runGit(t, b, "remote", "set-url", "origin", other)
	for _, repo := range []string{a, b} { // no network
		runGit(t, repo, "config", "--local", "protocol.https.allow", "never")
	}
	prepare := func(dir, checkout string) error {
		_, _, _, _, err := worktreeWithCheckoutOrigin(dir, "writer", checkout, true, []string{filepath.Dir(a)}, nil, proj(project), "", true, false, false, want)
		return err
	}
	if err := prepare(t.TempDir(), b); err == nil || !strings.Contains(err.Error(), "checkout origin does not match") {
		t.Errorf("start in the checkout of another repository: %v", err)
	}
	dir := t.TempDir()
	noErr(t, prepare(dir, a))
	runGit(t, b, "remote", "set-url", "origin", wanted) // the same origin and commit, another checkout
	if err := prepare(dir, b); err == nil || !strings.Contains(err.Error(), "different Git checkout") {
		t.Errorf("a kept worktree of another checkout was reused: %v", err)
	}
}
